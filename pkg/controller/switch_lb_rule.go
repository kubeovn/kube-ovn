package controller

import (
	"cmp"
	"context"
	"fmt"
	"net"
	"slices"
	"strings"

	"golang.org/x/exp/collection/set"
	"golang.org/x/exp/collection/sorted"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnnb"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

type SwitchLBRuleInfo struct {
	Name       string
	Namespace  string
	UID        string
	Subnet     string
	VPC        string
	IsRecreate bool
	Vips       []string
}

func generateSvcName(name string) string {
	return "slr-" + name
}

func NewSwitchLBRuleInfo(slr *kubeovnv1.SwitchLBRule) *SwitchLBRuleInfo {
	namespace := slr.Spec.Namespace
	if namespace == "" {
		namespace = metav1.NamespaceDefault
	}

	vips := make([]string, 0, len(slr.Spec.Ports))
	for _, port := range slr.Spec.Ports {
		vips = append(vips, util.JoinHostPort(slr.Spec.Vip, port.Port))
	}

	return &SwitchLBRuleInfo{
		Name:      slr.Name,
		Namespace: namespace,
		UID:       string(slr.UID),
		Subnet:    slr.Annotations[util.LogicalSwitchAnnotation],
		VPC:       slr.Annotations[util.LogicalRouterAnnotation],
		Vips:      vips,
	}
}

func (c *Controller) enqueueAddSwitchLBRule(obj any) {
	key := cache.MetaObjectToName(obj.(*kubeovnv1.SwitchLBRule)).String()
	klog.Infof("enqueue add SwitchLBRule %s", key)
	c.addSwitchLBRuleQueue.Add(key)
}

func (c *Controller) enqueueUpdateSwitchLBRule(oldObj, newObj any) {
	var (
		oldSlr = oldObj.(*kubeovnv1.SwitchLBRule)
		newSlr = newObj.(*kubeovnv1.SwitchLBRule)
		info   = NewSwitchLBRuleInfo(oldSlr)
	)

	if oldSlr.ResourceVersion == newSlr.ResourceVersion {
		return
	}

	if oldSlr.Spec.Namespace != newSlr.Spec.Namespace ||
		oldSlr.Spec.Vip != newSlr.Spec.Vip {
		info.IsRecreate = true
	}

	c.updateSwitchLBRuleQueue.Add(info)
}

func (c *Controller) enqueueDeleteSwitchLBRule(obj any) {
	var slr *kubeovnv1.SwitchLBRule
	switch t := obj.(type) {
	case *kubeovnv1.SwitchLBRule:
		slr = t
	case cache.DeletedFinalStateUnknown:
		s, ok := t.Obj.(*kubeovnv1.SwitchLBRule)
		if !ok {
			klog.Warningf("unexpected object type: %T", t.Obj)
			return
		}
		slr = s
	default:
		klog.Warningf("unexpected type: %T", obj)
		return
	}

	key := cache.MetaObjectToName(slr).String()
	klog.Infof("enqueue del SwitchLBRule %s", key)
	c.delSwitchLBRuleQueue.Add(NewSwitchLBRuleInfo(slr))
}

func (c *Controller) handleAddOrUpdateSwitchLBRule(key string) error {
	c.switchLBRuleKeyMutex.LockKey(key)
	defer func() { _ = c.switchLBRuleKeyMutex.UnlockKey(key) }()
	return c.handleAddOrUpdateSwitchLBRuleLocked(key)
}

func (c *Controller) handleAddOrUpdateSwitchLBRuleLocked(key string) error {
	klog.V(3).Infof("handleAddOrUpdateSwitchLBRule %s", key)

	var (
		slr                              *kubeovnv1.SwitchLBRule
		oldSvc                           *corev1.Service
		oldEps                           *corev1.Endpoints
		svcName                          string
		needToCreateSvc, needToCreateEps bool
		err                              error
	)

	if slr, err = c.switchLBRuleLister.Get(key); err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		return err
	}

	if slr.Spec.Vip == "" {
		klog.Warningf("SwitchLBRule %s has empty Vip, skipping", key)
		return nil
	}

	if err = validateSwitchLBRuleVIP(slr.Spec.Vip); err != nil {
		klog.Errorf("SwitchLBRule %s has invalid Vip, skipping: %v", key, err)
		return nil
	}

	svcName = generateSvcName(slr.Name)
	if oldSvc, err = c.servicesLister.Services(slr.Spec.Namespace).Get(svcName); err != nil {
		if k8serrors.IsNotFound(err) {
			needToCreateSvc = true
			needToCreateEps = true
		} else {
			klog.Errorf("failed to create service '%s', err: %v", svcName, err)
			return err
		}
	}

	if oldEps, err = c.config.KubeClient.CoreV1().Endpoints(slr.Spec.Namespace).Get(context.Background(), svcName, metav1.GetOptions{}); err != nil {
		if k8serrors.IsNotFound(err) {
			needToCreateEps = true
		} else {
			klog.Errorf("failed to get service endpoints '%s', err: %v", svcName, err)
			return err
		}
	}

	var (
		eps           *corev1.Endpoints
		svc           *corev1.Service
		slrForService = slr
	)

	// Clear the selector before writing user-defined endpoints. This prevents
	// EndpointSlice controller from retaining selector-generated endpoints when
	// an existing Service is repurposed for a static SwitchLBRule.
	if len(slr.Spec.Endpoints) > 0 {
		slrForService = slr.DeepCopy()
		slrForService.Spec.Selector = nil
	}

	svc = generateHeadlessService(slrForService, oldSvc)
	if needToCreateSvc {
		if _, err = c.config.KubeClient.CoreV1().Services(slr.Spec.Namespace).Create(context.Background(), svc, metav1.CreateOptions{}); err != nil {
			err = fmt.Errorf("failed to create service '%s', err: %w", svc, err)
			klog.Error(err)
			return err
		}
	} else {
		if _, err = c.config.KubeClient.CoreV1().Services(slr.Spec.Namespace).Update(context.Background(), svc, metav1.UpdateOptions{}); err != nil {
			err = fmt.Errorf("failed to update service '%s', err: %w", svc, err)
			klog.Error(err)
			return err
		}
	}

	// User-defined endpoints are used for static IPs which cannot be selected
	// from pods. Write them after the Service no longer has a selector, so the
	// Endpoints mirror produces a fresh EndpointSlice for the intended targets.
	if len(slr.Spec.Endpoints) > 0 {
		eps = generateEndpoints(slr, oldEps)
		if needToCreateEps {
			if _, err = c.config.KubeClient.CoreV1().Endpoints(slr.Spec.Namespace).Create(context.Background(), eps, metav1.CreateOptions{}); err != nil {
				err = fmt.Errorf("failed to create endpoints '%s', err: %w", eps, err)
				klog.Error(err)
				return err
			}
		} else {
			if _, err = c.config.KubeClient.CoreV1().Endpoints(slr.Spec.Namespace).Update(context.Background(), eps, metav1.UpdateOptions{}); err != nil {
				err = fmt.Errorf("failed to update endpoints '%s', err: %w", eps, err)
				klog.Error(err)
				return err
			}
		}
	}

	var (
		formatPorts string
		newSlr      = slr.DeepCopy()
	)
	newSlr.Status.Service = fmt.Sprintf("%s/%s", svc.Namespace, svc.Name)

	for _, port := range newSlr.Spec.Ports {
		protocol := port.Protocol
		if len(protocol) == 0 {
			protocol = "TCP"
		}
		formatPorts = fmt.Sprintf("%s,%d/%s", formatPorts, port.Port, protocol)
	}
	newSlr.Status.Ports = strings.TrimPrefix(formatPorts, ",")

	if _, err = c.config.KubeOvnClient.KubeovnV1().SwitchLBRules().UpdateStatus(context.Background(), newSlr, metav1.UpdateOptions{}); err != nil {
		err = fmt.Errorf("failed to update switch lb rule status, %w", err)
		klog.Error(err)
		return err
	}
	return nil
}

func (c *Controller) handleDelSwitchLBRule(info *SwitchLBRuleInfo) error {
	c.switchLBRuleKeyMutex.LockKey(info.Name)
	defer func() { _ = c.switchLBRuleKeyMutex.UnlockKey(info.Name) }()
	return c.handleDelSwitchLBRuleLocked(info)
}

func (c *Controller) handleDelSwitchLBRuleLocked(info *SwitchLBRuleInfo) error {
	klog.V(3).Infof("handleDelSwitchLBRule %s", info.Name)
	current, currentErr := c.config.KubeOvnClient.KubeovnV1().SwitchLBRules().Get(context.Background(), info.Name, metav1.GetOptions{})
	if currentErr == nil && info.UID != "" && string(current.UID) != info.UID {
		klog.Infof("skip stale delete for SwitchLBRule %s with uid %s, current uid is %s", info.Name, info.UID, current.UID)
		return nil
	}
	if currentErr != nil && !k8serrors.IsNotFound(currentErr) {
		return fmt.Errorf("get current SwitchLBRule %s before deletion: %w", info.Name, currentErr)
	}

	var (
		name  string
		lbhcs []ovnnb.LoadBalancerHealthCheck
		vips  set.Set[string]
		err   error
	)

	name = generateSvcName(info.Name)
	ownerSvc := &corev1.Service{Name: name, Namespace: info.Namespace}
	setServiceScopedLBOwner(ownerSvc, switchLBRuleLBOwnerKind, info.Name, info.UID)
	_, atomicLB := c.OVNNbClient.(resourceLoadBalancerClient)
	// Read the subnet annotation before deleting the service, so we can use it as a
	// fallback to clean up the health-check VIP when no LBHC is found (e.g. the LBHC
	// was already removed because the service was deleted before the SLR).
	subnetForVip := ""
	vpcForSlr := ""
	var liveSvc *corev1.Service
	if liveSvc, err = c.config.KubeClient.CoreV1().Services(info.Namespace).Get(context.Background(), name, metav1.GetOptions{}); err == nil {
		if owner := metav1.GetControllerOf(liveSvc); owner != nil &&
			owner.Kind == util.KindSwitchLBRule && owner.Name == info.Name &&
			info.UID != "" && string(owner.UID) != info.UID {
			klog.Infof("skip stale delete for SwitchLBRule %s because Service %s/%s belongs to uid %s", info.Name, info.Namespace, name, owner.UID)
			return nil
		}
		ownerSvc = liveSvc.DeepCopy()
		setServiceScopedLBOwner(ownerSvc, switchLBRuleLBOwnerKind, info.Name, info.UID)
		subnetForVip = liveSvc.Annotations[util.LogicalSwitchAnnotation]
		// Prefer VpcAnnotation (set by the endpoint_slice controller) but fall
		// back to LogicalRouterAnnotation (set synchronously by the SLR
		// controller) if the former hasn't been populated yet.
		if vpcForSlr = liveSvc.Annotations[util.VpcAnnotation]; vpcForSlr == "" {
			vpcForSlr = liveSvc.Annotations[util.LogicalRouterAnnotation]
		}
	} else if !k8serrors.IsNotFound(err) {
		return fmt.Errorf("get Service %s/%s before SwitchLBRule deletion: %w", info.Namespace, name, err)
	}
	// Fall back to the SLR's own annotations snapshotted at enqueue time. This keeps
	// the VIP cleanup path robust when a concurrent service-delete event races ahead
	// of the SLR delete worker and removes the service from the lister before we can
	// read its annotations.
	if subnetForVip == "" {
		subnetForVip = info.Subnet
	}
	if vpcForSlr == "" {
		vpcForSlr = info.VPC
	}
	deleteOptions := metav1.DeleteOptions{}
	if liveSvc != nil {
		deleteOptions.Preconditions = &metav1.Preconditions{
			UID:             &liveSvc.UID,
			ResourceVersion: &liveSvc.ResourceVersion,
		}
	}
	if err = c.config.KubeClient.CoreV1().Services(info.Namespace).Delete(context.Background(), name, deleteOptions); err != nil {
		if !k8serrors.IsNotFound(err) {
			klog.Errorf("failed to delete service %s, err: %v", name, err)
			return err
		}
	}
	if !atomicLB {
		if err := c.deleteLegacyVpcVIPs(vpcForSlr, info.Vips); err != nil {
			return err
		}
	}

	if lbhcs, err = c.listLoadBalancerHealthChecks(
		func(lbhc *ovnnb.LoadBalancerHealthCheck) bool {
			return slices.Contains(info.Vips, lbhc.Vip)
		},
	); err != nil && !k8serrors.IsNotFound(err) {
		klog.Errorf("failed to list load balancer health checks matched vips %s, err: %v", info.Vips, err)
		return err
	}

	vips = make(set.Set[string])
	lbhcUUIDsToDelete := set.Of[string]()

	for _, lbhc := range lbhcs {
		var lbs []ovnnb.LoadBalancer

		if lbs, err = c.listLoadBalancers(
			func(lb *ovnnb.LoadBalancer) bool {
				return slices.Contains(lb.HealthCheck, lbhc.UUID)
			},
		); err != nil && !k8serrors.IsNotFound(err) {
			klog.Errorf("failed to list load balancer matched vips %s, err: %v", lbhc.Vip, err)
			return err
		}

		belongsToOwner := false
		referencedByOtherOwner := false
		if len(lbs) == 0 && subnetForVip != "" {
			// Orphaned LBHC: no LB references it anymore (e.g. the service
			// handler already removed the LB→LBHC reference during concurrent
			// deletion). Only claim ownership when the LBHC's subnet matches
			// the SLR's own subnet, preventing cross-VPC mis-deletion.
			if lbhcSubnet := lbhc.ExternalIDs[util.SwitchLBRuleSubnet]; lbhcSubnet == subnetForVip {
				belongsToOwner = true
			}
		}
		for _, lb := range lbs {
			if !serviceOwnsScopedLB(ownerSvc, &lb) {
				referencedByOtherOwner = true
				continue
			}
			belongsToOwner = true

			if !atomicLB {
				err = c.deleteLoadBalancerHealthCheck(lb.Name, lbhc.UUID)
				if err != nil && !k8serrors.IsNotFound(err) {
					klog.Errorf("failed to delete load balancer health check %s from load balancer matched vip %s, err: %v", lbhc.Vip, lb.Name, err)
					return err
				}

				err = c.deleteLoadBalancerIPPortMapping(lb.Name, lbhc.Vip)
				if err != nil && !k8serrors.IsNotFound(err) {
					klog.Errorf("failed to delete ip port mappings %s from load balancer matched vip %s, err: %v", lbhc.Vip, lb.Name, err)
					return err
				}
			}
		}

		// Only mark the LBHC for deletion if it is no longer referenced by
		// any LB.  When other VPCs still reference the same LBHC, we must
		// keep it alive.
		if belongsToOwner && !referencedByOtherOwner {
			lbhcUUIDsToDelete.Insert(lbhc.UUID)
		}
		if belongsToOwner {
			if vip, ex := lbhc.ExternalIDs[util.SwitchLBRuleSubnet]; ex && vip != "" {
				vips[vip] = struct{}{}
			}
		}
	}

	// Fallback: if no VIP was discovered via LBHC (e.g. LBHC was already deleted
	// because the backing service was removed before the SLR), use the subnet that
	// was read from the service annotation before deletion.
	if len(vips) == 0 && subnetForVip != "" {
		klog.Infof("handleDelSwitchLBRule %s: no LBHC found for vips %v, falling back to subnet %s from service annotation", info.Name, info.Vips, subnetForVip)
		vips[subnetForVip] = struct{}{}
	}

	if !atomicLB && lbhcUUIDsToDelete.Len() > 0 {
		if err = c.deleteLoadBalancerHealthChecks(
			func(lbhc *ovnnb.LoadBalancerHealthCheck) bool {
				return lbhcUUIDsToDelete.Contains(lbhc.UUID)
			},
		); err != nil && !k8serrors.IsNotFound(err) {
			klog.Errorf("delete load balancer health checks matched vip %s, err: %v", info.Vips, err)
			return err
		}
	}
	if atomicLB {
		if err := c.deleteServiceScopedLoadBalancersWithLegacyVIPs(ownerSvc, vpcForSlr, info.Vips, slices.Collect(lbhcUUIDsToDelete.All())); err != nil {
			return err
		}
	}

	for vip := range vips {
		if lbhcs, err = c.listLoadBalancerHealthChecks(
			func(lbhc *ovnnb.LoadBalancerHealthCheck) bool {
				return lbhc.ExternalIDs[util.SwitchLBRuleSubnet] == vip
			},
		); err != nil && !k8serrors.IsNotFound(err) {
			klog.Errorf("failed to list load balancer, err: %v", err)
			return err
		}

		if len(lbhcs) == 0 {
			err = c.config.KubeOvnClient.KubeovnV1().Vips().Delete(context.Background(), vip, metav1.DeleteOptions{})
			if err != nil && !k8serrors.IsNotFound(err) {
				klog.Errorf("failed to delete vip %s for load balancer health check, err: %v", vip, err)
				return err
			}
		}
	}

	if !atomicLB {
		if err := c.deleteServiceScopedLoadBalancers(ownerSvc); err != nil {
			return err
		}
	}

	return nil
}

func (c *Controller) handleUpdateSwitchLBRule(info *SwitchLBRuleInfo) error {
	c.switchLBRuleKeyMutex.LockKey(info.Name)
	defer func() { _ = c.switchLBRuleKeyMutex.UnlockKey(info.Name) }()
	klog.V(3).Infof("handleUpdateSwitchLBRule %s", info.Name)
	if info.IsRecreate && switchLBRuleNamespaceChanged(c, info) {
		if err := c.handleDelSwitchLBRuleLocked(info); err != nil {
			klog.Errorf("failed to update switchLBRule, %s", err)
			return err
		}
	}

	if err := c.handleAddOrUpdateSwitchLBRuleLocked(info.Name); err != nil {
		klog.Errorf("failed to update switchLBRule, %s", err)
		return err
	}
	return nil
}

func switchLBRuleNamespaceChanged(c *Controller, info *SwitchLBRuleInfo) bool {
	slr, err := c.switchLBRuleLister.Get(info.Name)
	return err == nil && slr.Spec.Namespace != info.Namespace
}

func generateHeadlessService(slr *kubeovnv1.SwitchLBRule, oldSvc *corev1.Service) *corev1.Service {
	var (
		name      string
		newSvc    *corev1.Service
		ports     []corev1.ServicePort
		selectors map[string]string
	)

	if len(slr.Spec.Selector) != 0 {
		selectors = make(map[string]string, len(slr.Spec.Selector))
	}
	for _, s := range slr.Spec.Selector {
		keyValue := strings.Split(strings.TrimSpace(s), ":")
		if len(keyValue) != 2 {
			continue
		}
		selectors[strings.TrimSpace(keyValue[0])] = strings.TrimSpace(keyValue[1])
	}

	for _, port := range slr.Spec.Ports {
		ports = append(ports, corev1.ServicePort{
			Name:     port.Name,
			Protocol: corev1.Protocol(port.Protocol),
			Port:     port.Port,
			TargetPort: intstr.IntOrString{
				Type:   intstr.Int,
				IntVal: port.TargetPort,
			},
		})
	}

	name = generateSvcName(slr.Name)

	// We need to set the correct IPFamilies and IPFamilyPolicy on the service
	// If the VIP is an IPv4, the Service needs to be configured in IPv4, and the opposite for an IPv6
	// If the VIP has a mix of IPv4s and IPv6s, the Service must be DualStack, with both families set
	families, policy := getIPFamilies(slr.Spec.Vip)

	if oldSvc != nil {
		newSvc = oldSvc.DeepCopy()
		if newSvc.Annotations == nil {
			newSvc.Annotations = map[string]string{}
		}
		newSvc.Name = name
		newSvc.Namespace = slr.Spec.Namespace
		newSvc.Annotations[util.SwitchLBRuleVipsAnnotation] = slr.Spec.Vip
		newSvc.Spec.Ports = ports
		newSvc.Spec.Selector = selectors
		newSvc.Spec.SessionAffinity = corev1.ServiceAffinity(slr.Spec.SessionAffinity)
		newSvc.Spec.IPFamilies = families
		newSvc.Spec.IPFamilyPolicy = &policy
	} else {
		newSvc = &corev1.Service{
			Name:        name,
			Namespace:   slr.Spec.Namespace,
			Annotations: map[string]string{util.SwitchLBRuleVipsAnnotation: slr.Spec.Vip},
			Spec: corev1.ServiceSpec{
				Ports:           ports,
				Selector:        selectors,
				ClusterIP:       corev1.ClusterIPNone,
				Type:            corev1.ServiceTypeClusterIP,
				SessionAffinity: corev1.ServiceAffinity(slr.Spec.SessionAffinity),
				IPFamilies:      families,
				IPFamilyPolicy:  &policy,
			},
		}
	}

	// If the user supplies a VPC/subnet for the SLR, propagate it to the service
	setUserDefinedNetwork(newSvc, slr)
	setServiceScopedLBOwner(newSvc, switchLBRuleLBOwnerKind, slr.Name, string(slr.UID))

	// Set healthcheck annotation on the service if the setting is provided by the user
	setHealthCheckAnnotation(newSvc, slr)

	return newSvc
}

// setUserDefinedNetwork propagates user-defined VPC/subnet from the SLR to the Service
func setUserDefinedNetwork(service *corev1.Service, slr *kubeovnv1.SwitchLBRule) {
	if service == nil || slr == nil {
		return
	}

	vpc := slr.Annotations[util.LogicalRouterAnnotation]
	subnet := slr.Annotations[util.LogicalSwitchAnnotation]
	if service.Annotations == nil && vpc == "" && subnet == "" {
		return
	}
	if service.Annotations == nil {
		service.Annotations = make(map[string]string)
	}

	if vpc != "" {
		service.Annotations[util.LogicalRouterAnnotation] = vpc
		service.Annotations[util.VpcAnnotation] = vpc
	} else {
		delete(service.Annotations, util.LogicalRouterAnnotation)
		delete(service.Annotations, util.VpcAnnotation)
	}

	if subnet != "" {
		service.Annotations[util.LogicalSwitchAnnotation] = subnet
	} else {
		delete(service.Annotations, util.LogicalSwitchAnnotation)
	}
}

// setHealthCheckAnnotation propagates the healthcheck toggle from the SLR to the Service
// Users can choose to disable health checks on their services using this annotation
func setHealthCheckAnnotation(service *corev1.Service, slr *kubeovnv1.SwitchLBRule) {
	if service == nil || slr == nil || slr.Annotations == nil {
		return
	}

	if service.Annotations == nil {
		service.Annotations = make(map[string]string)
	}

	if healthcheck := slr.Annotations[util.ServiceHealthCheck]; healthcheck != "" {
		service.Annotations[util.ServiceHealthCheck] = healthcheck
	}
}

func generateEndpoints(slr *kubeovnv1.SwitchLBRule, oldEps *corev1.Endpoints) *corev1.Endpoints {
	var (
		name    string
		newEps  *corev1.Endpoints
		ports   []corev1.EndpointPort
		addrs   []corev1.EndpointAddress
		subsets []corev1.EndpointSubset
	)

	for _, port := range slr.Spec.Ports {
		ports = append(
			ports,
			corev1.EndpointPort{
				Name:     port.Name,
				Protocol: corev1.Protocol(port.Protocol),
				Port:     port.TargetPort,
			},
		)
	}

	for _, endpoint := range slr.Spec.Endpoints {
		addrs = append(
			addrs,
			corev1.EndpointAddress{
				IP: endpoint,
				TargetRef: &corev1.ObjectReference{
					Namespace: slr.Spec.Namespace,
				},
			},
		)
	}

	subsets = []corev1.EndpointSubset{
		{
			Addresses: addrs,
			Ports:     ports,
		},
	}

	name = generateSvcName(slr.Name)
	if oldEps != nil {
		newEps = oldEps.DeepCopy()
		newEps.Name = name
		newEps.Namespace = slr.Spec.Namespace
		newEps.Subsets = subsets
	} else {
		newEps = &corev1.Endpoints{
			Name:      name,
			Namespace: slr.Spec.Namespace,
			Subsets:   subsets,
		}
	}
	return newEps
}

func validateSwitchLBRuleVIP(vip string) error {
	parts := strings.Split(vip, ",")
	if len(parts) > 2 {
		return fmt.Errorf("vip %q must be one IP address or one IPv4 and one IPv6 address", vip)
	}
	ips := make([]string, 0, len(parts))
	for _, part := range parts {
		ip := strings.TrimSpace(part)
		if net.ParseIP(ip) == nil {
			return fmt.Errorf("vip %q contains invalid IP address %q", vip, ip)
		}
		ips = append(ips, ip)
	}
	if len(ips) == 2 && util.CheckProtocol(ips[0]) == util.CheckProtocol(ips[1]) {
		return fmt.Errorf("vip %q must contain one IPv4 and one IPv6 address", vip)
	}
	return nil
}

// getIPFamilies returns the IP families (IPv6/IPv4) for a set of IPs within a VIP
// This function is used to correctly construct the Service of a SwitchLBRule
// It also returns the corresponding IPFamilyPolicy to set in the Service
func getIPFamilies(vip string) (families []corev1.IPFamily, policy corev1.IPFamilyPolicy) {
	// Check every IP in the VIP, assess if it is an IPv6 or an IPv4
	ipFamilies := sorted.NewSet[corev1.IPFamily](cmp.Compare)
	for ip := range strings.SplitSeq(vip, ",") {
		switch util.CheckProtocol(ip) {
		case kubeovnv1.ProtocolIPv6:
			ipFamilies.Insert(corev1.IPv6Protocol)
		case kubeovnv1.ProtocolIPv4:
			ipFamilies.Insert(corev1.IPv4Protocol)
		}
	}

	policy = corev1.IPFamilyPolicySingleStack
	if ipFamilies.Len() > 1 {
		policy = corev1.IPFamilyPolicyPreferDualStack
	}
	families = slices.Sorted(ipFamilies.All())
	if families == nil {
		families = []corev1.IPFamily{}
	}
	return families, policy
}
