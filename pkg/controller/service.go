package controller

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"time"

	"golang.org/x/exp/collection/set"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"

	"github.com/kubeovn/kube-ovn/pkg/ovs"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnnb"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

type vpcService struct {
	Vips     []string
	Vpc      string
	Protocol v1.Protocol
	Svc      *v1.Service
}

type updateSvcObject struct {
	key                      string
	oldPorts                 []v1.ServicePort
	newPorts                 []v1.ServicePort
	releasedVIPIPs           []string
	previousVPC              string
	previousScopedService    *v1.Service
	oldTrafficDistribution   bool
	oldExternalLocalTemplate bool
}

type serviceVIPAddress struct {
	ip   netip.Addr
	port int32
}

// podLbSvcEnabled reports whether the per-Service forwarding Pod lifecycle must run. The Pod DNATs
// the external address to the Service ClusterIP, so it needs a ClusterIP data plane behind it:
// either the OVN load balancers (--enable-lb) or the gateway ClusterIP share DNAT.
// TODO: move the Pod LB add/update/delete lifecycle onto its own handlers and workers instead of
// gating the shared OVN LB workers, so the two data planes stop sharing event paths.
func (c *Controller) podLbSvcEnabled() bool {
	return c.config != nil && c.config.EnablePodLbSvc &&
		(c.config.EnableOvnLB || c.config.EnableGwNftableSvcClusterIP)
}

func (c *Controller) enqueueAddService(obj any) {
	svc := obj.(*v1.Service)
	key := cache.MetaObjectToName(svc).String()

	// Enqueues while the gates are on, and also when the Service still carries the finalizer the
	// feature added: such a leftover has to be drained after the gates were turned off.
	c.enqueueGwNftableLbServiceForService(svc)

	// the queue consumers only run when EnableOvnLB is set, so skip
	// enqueueing to avoid unbounded accumulation when it is not
	if c.config.EnableOvnLB {
		klog.V(3).Infof("enqueue add service %s", key)
		c.enqueueEndpointSliceService(key, svc)
	}

	if c.podLbSvcEnabled() {
		klog.V(3).Infof("enqueue add lb service %s", key)
		c.addServiceQueue.Add(key)
	}
}

func (c *Controller) enqueueDeleteService(obj any) {
	var svc *v1.Service
	switch t := obj.(type) {
	case *v1.Service:
		svc = t
	case cache.DeletedFinalStateUnknown:
		s, ok := t.Obj.(*v1.Service)
		if !ok {
			klog.Warningf("unexpected object type: %T", t.Obj)
			return
		}
		svc = s
	default:
		klog.Warningf("unexpected type: %T", obj)
		return
	}

	c.enqueueGwNftableLbServiceForService(svc)
	// Without the OVN LB data plane only the per-Service forwarding Pod is left to delete.
	if !c.config.EnableOvnLB && (!c.podLbSvcEnabled() || svc.Spec.Type != v1.ServiceTypeLoadBalancer) {
		return
	}

	klog.Infof("enqueue delete service %s/%s", svc.Namespace, svc.Name)

	ips := getVipIps(svc)
	if len(ips) != 0 {
		vpc := svc.Annotations[util.VpcAnnotation]
		if vpc == "" {
			vpc = svc.Annotations[util.LogicalRouterAnnotation]
		}
		if _, ok := c.OVNNbClient.(resourceLoadBalancerClient); ok && serviceUsesScopedLB(svc) {
			c.deleteServiceQueue.Add(&vpcService{Vpc: vpc, Svc: svc})
			return
		}
		for _, port := range svc.Spec.Ports {
			vpcSvc := &vpcService{
				Protocol: port.Protocol,
				Vpc:      vpc,
				Svc:      svc,
			}
			for _, ip := range ips {
				vpcSvc.Vips = append(vpcSvc.Vips, util.JoinHostPort(ip, port.Port))
			}
			klog.V(3).Infof("delete vpc service: %v", vpcSvc)
			c.deleteServiceQueue.Add(vpcSvc)
		}
	}
}

func (c *Controller) enqueueUpdateService(oldObj, newObj any) {
	oldSvc := oldObj.(*v1.Service)
	newSvc := newObj.(*v1.Service)
	if newSvc.ResourceVersion != oldSvc.ResourceVersion && gwNftableLbSvcChanged(oldSvc, newSvc) {
		c.enqueueGwNftableLbServiceForService(newSvc)
	}
	if !c.config.EnableOvnLB {
		// The Pod LB lifecycle still reuses this handler, but it only consumes the Service ports;
		// the OVN load balancer reconcile below is skipped.
		if c.podLbSvcEnabled() && newSvc.Spec.Type == v1.ServiceTypeLoadBalancer &&
			newSvc.ResourceVersion != oldSvc.ResourceVersion {
			c.updateServiceQueue.Add(&updateSvcObject{
				key:      cache.MetaObjectToName(newSvc).String(),
				oldPorts: oldSvc.Spec.Ports,
				newPorts: newSvc.Spec.Ports,
			})
		}
		return
	}
	if oldSvc.ResourceVersion == newSvc.ResourceVersion {
		return
	}

	oldClusterIps := getVipIps(oldSvc)
	newClusterIps := getVipIps(newSvc)

	// skip updates that touch none of the fields consumed by handleUpdateService,
	// e.g. status noise or third-party annotation churn bumping the resource version.
	// LoadBalancer services are always enqueued: their reconcile also depends on
	// status.loadBalancer.ingress and the lb-svc attachment deployment.
	//
	// The nftable LB service annotations are compared too: they are all that changes when a
	// ClusterIP Service opts in or out, so without them such a Service would never be reconciled
	// and its rules would be neither created nor released.
	if newSvc.Spec.Type != v1.ServiceTypeLoadBalancer &&
		oldSvc.DeletionTimestamp.Equal(newSvc.DeletionTimestamp) &&
		oldSvc.Annotations[util.VpcAnnotation] == newSvc.Annotations[util.VpcAnnotation] &&
		oldSvc.Annotations[util.LogicalRouterAnnotation] == newSvc.Annotations[util.LogicalRouterAnnotation] &&
		oldSvc.Annotations[util.LogicalSwitchAnnotation] == newSvc.Annotations[util.LogicalSwitchAnnotation] &&
		oldSvc.Annotations[util.SwitchLBRuleVipsAnnotation] == newSvc.Annotations[util.SwitchLBRuleVipsAnnotation] &&
		oldSvc.Annotations[util.RouterLBRuleVipsAnnotation] == newSvc.Annotations[util.RouterLBRuleVipsAnnotation] &&
		oldSvc.Annotations[util.ServiceHealthCheck] == newSvc.Annotations[util.ServiceHealthCheck] &&
		oldSvc.Annotations[util.VpcNatGatewayAnnotation] == newSvc.Annotations[util.VpcNatGatewayAnnotation] &&
		oldSvc.Annotations[util.EipAnnotation] == newSvc.Annotations[util.EipAnnotation] &&
		oldSvc.Annotations[v1.AnnotationTopologyMode] == newSvc.Annotations[v1.AnnotationTopologyMode] &&
		oldSvc.Annotations[v1.DeprecatedAnnotationTopologyAwareHints] == newSvc.Annotations[v1.DeprecatedAnnotationTopologyAwareHints] &&
		slices.Equal(oldClusterIps, newClusterIps) &&
		reflect.DeepEqual(oldSvc.Spec, newSvc.Spec) {
		return
	}

	var ipsToDel []string
	var previousScopedService *v1.Service
	// Only an ordinary Service update can release its VIPs. Rule controllers
	// manage the VIPs advertised through their generated Services.
	if !serviceUsesScopedLB(newSvc) && serviceScopedLBOwner(oldSvc).kind == serviceLBOwnerKind {
		for _, oldClusterIP := range oldClusterIps {
			if !slices.Contains(newClusterIps, oldClusterIP) {
				ipsToDel = append(ipsToDel, oldClusterIP)
			}
		}
		if serviceUsesScopedLB(oldSvc) {
			previousScopedService = oldSvc
		}
	}

	key := cache.MetaObjectToName(newSvc).String()
	klog.V(3).Infof("enqueue update service %s", key)

	updateSvc := &updateSvcObject{
		key:                      key,
		oldPorts:                 oldSvc.Spec.Ports,
		newPorts:                 newSvc.Spec.Ports,
		releasedVIPIPs:           ipsToDel,
		previousVPC:              serviceVPCName(oldSvc, c.config.ClusterRouter),
		previousScopedService:    previousScopedService,
		oldTrafficDistribution:   serviceUsesTrafficDistribution(oldSvc),
		oldExternalLocalTemplate: serviceUsesExternalLocalTemplate(oldSvc),
	}
	c.updateServiceQueue.Add(updateSvc)
	oldSpec, newSpec := oldSvc.Spec, newSvc.Spec
	oldSpec.ExternalTrafficPolicy, newSpec.ExternalTrafficPolicy = "", ""
	endpointReconcile := !reflect.DeepEqual(oldSpec, newSpec) ||
		oldSvc.Annotations[util.VpcAnnotation] != newSvc.Annotations[util.VpcAnnotation] ||
		oldSvc.Annotations[util.LogicalRouterAnnotation] != newSvc.Annotations[util.LogicalRouterAnnotation] ||
		oldSvc.Annotations[util.LogicalSwitchAnnotation] != newSvc.Annotations[util.LogicalSwitchAnnotation] ||
		oldSvc.Annotations[util.SwitchLBRuleVipsAnnotation] != newSvc.Annotations[util.SwitchLBRuleVipsAnnotation] ||
		oldSvc.Annotations[util.RouterLBRuleVipsAnnotation] != newSvc.Annotations[util.RouterLBRuleVipsAnnotation] ||
		oldSvc.Annotations[util.ServiceHealthCheck] != newSvc.Annotations[util.ServiceHealthCheck] ||
		oldSvc.Annotations[util.VpcNatGatewayAnnotation] != newSvc.Annotations[util.VpcNatGatewayAnnotation] ||
		oldSvc.Annotations[util.EipAnnotation] != newSvc.Annotations[util.EipAnnotation] ||
		oldSvc.Annotations[v1.AnnotationTopologyMode] != newSvc.Annotations[v1.AnnotationTopologyMode] ||
		oldSvc.Annotations[v1.DeprecatedAnnotationTopologyAwareHints] != newSvc.Annotations[v1.DeprecatedAnnotationTopologyAwareHints]
	if endpointReconcile && (serviceUsesScopedLB(oldSvc) || serviceUsesScopedLB(newSvc)) && c.addOrUpdateEndpointSliceQueue != nil {
		c.enqueueEndpointSliceService(cache.MetaObjectToName(newSvc).String(), oldSvc, newSvc)
	}
	if newSvc.Spec.Type == v1.ServiceTypeLoadBalancer &&
		oldSvc.Spec.ExternalTrafficPolicy != newSvc.Spec.ExternalTrafficPolicy {
		c.enqueueEndpointSliceService(cache.MetaObjectToName(newSvc).String(), oldSvc, newSvc)
	}
}

func (c *Controller) handleDeleteService(service *vpcService) error {
	key := cache.MetaObjectToName(service.Svc).String()

	c.svcKeyMutex.LockKey(key)
	defer func() { _ = c.svcKeyMutex.UnlockKey(key) }()
	klog.Infof("handle delete service %s", key)

	// SwitchLBRule and RouterLBRule deletion handlers own the complete cleanup
	// transaction for their generated Services. Waiting for that handler avoids
	// splitting scoped LB and legacy VIP cleanup across two NB transactions when
	// informer delete events race.
	if owner := serviceScopedLBOwner(service.Svc); owner.kind == switchLBRuleLBOwnerKind || owner.kind == routerLBRuleLBOwnerKind ||
		service.Svc.Annotations[util.SwitchLBRuleVipsAnnotation] != "" || service.Svc.Annotations[util.RouterLBRuleVipsAnnotation] != "" {
		if _, ok := c.OVNNbClient.(resourceLoadBalancerClient); !ok {
			return c.deleteServiceScopedLoadBalancers(service.Svc)
		}
		var vips []string
		for _, ip := range getVipIps(service.Svc) {
			for _, port := range service.Svc.Spec.Ports {
				vips = append(vips, util.JoinHostPort(ip, port.Port))
			}
		}
		return c.deleteServiceScopedLoadBalancersWithLegacyVIPs(service.Svc, service.Vpc, vips)
	}

	if c.config.EnableOvnLB {
		if err := c.deleteOvnLbServiceVips(service); err != nil {
			return err
		}
	}
	if err := c.deleteServiceScopedLoadBalancers(service.Svc); err != nil {
		return err
	}

	// The forwarding Pod is independent of the OVN LB data plane (see podLbSvcEnabled).
	if service.Svc.Spec.Type == v1.ServiceTypeLoadBalancer && c.config.EnablePodLbSvc {
		if err := c.deleteLbSvc(service.Svc); err != nil {
			klog.Errorf("failed to delete service %s, %v", service.Svc.Name, err)
			return err
		}
	}

	return nil
}

// deleteOvnLbServiceVips removes the Service VIPs from the fixed VPC load balancers. Resource-scoped
// (SwitchLBRule/RouterLBRule) load balancers are handled by deleteServiceScopedLoadBalancers.
func (c *Controller) deleteOvnLbServiceVips(service *vpcService) error {
	svcs, err := c.servicesLister.Services(v1.NamespaceAll).List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list svc, %v", err)
		return err
	}
	if _, ok := c.OVNNbClient.(resourceLoadBalancerClient); ok && serviceUsesScopedLB(service.Svc) {
		if err := c.deleteServiceLoadBalancerState(service, svcs); err != nil {
			return err
		}
		if service.Svc.Spec.Type == v1.ServiceTypeLoadBalancer && c.config.EnablePodLbSvc {
			return c.deleteLbSvc(service.Svc)
		}
		return nil
	}

	var (
		vpcLB             [2]string
		vpcLbConfig       = c.GenVpcLoadBalancer(service.Vpc)
		ignoreHealthCheck = true
		existingVpcLBs    = make(map[string]bool, 2)
	)

	switch service.Protocol {
	case v1.ProtocolTCP:
		vpcLB = [2]string{vpcLbConfig.TCPLoadBalancer, vpcLbConfig.TCPSessLoadBalancer}
	case v1.ProtocolUDP:
		vpcLB = [2]string{vpcLbConfig.UDPLoadBalancer, vpcLbConfig.UDPSessLoadBalancer}
	case v1.ProtocolSCTP:
		vpcLB = [2]string{vpcLbConfig.SctpLoadBalancer, vpcLbConfig.SctpSessLoadBalancer}
	}

	for _, vip := range service.Vips {
		ip := parseVipAddr(vip)
		found := false
		for _, svc := range svcs {
			if slices.Contains(util.ServiceClusterIPs(*svc), ip) {
				found = true
				break
			}
		}
		if found {
			continue
		}

		for _, lb := range vpcLB {
			exists, checked := existingVpcLBs[lb]
			if !checked {
				exists, err = c.OVNNbClient.LoadBalancerExists(lb)
				if err != nil {
					klog.Errorf("failed to check load balancer %s before deleting vip %s: %v", lb, vip, err)
					return err
				}
				existingVpcLBs[lb] = exists
			}
			if !exists {
				continue
			}

			if err = c.OVNNbClient.LoadBalancerDeleteIPPortMapping(lb, vip); err != nil {
				klog.Errorf("failed to delete ip port mapping for vip %s from LB %s: %v", vip, lb, err)
				return err
			}
			if err = c.OVNNbClient.LoadBalancerDeleteVip(lb, vip, ignoreHealthCheck); err != nil {
				klog.Errorf("failed to delete vip %s from LB %s: %v", vip, lb, err)
				return err
			}
		}
	}
	return nil
}

func (c *Controller) handleUpdateService(svcObject *updateSvcObject) error {
	key := svcObject.key
	namespace, name, err := cache.SplitMetaNamespaceKey(key)
	if err != nil {
		klog.Error(err)
		utilruntime.HandleError(fmt.Errorf("invalid resource key: %s", key))
		return nil
	}

	c.svcKeyMutex.LockKey(key)
	defer func() { _ = c.svcKeyMutex.UnlockKey(key) }()
	klog.Infof("handle update service %s", key)

	svc, err := c.servicesLister.Services(namespace).Get(name)
	if err != nil && !k8serrors.IsNotFound(err) {
		klog.Error(err)
		return err
	}
	if c.config.EnableOvnLB {
		if err := c.updateServiceLoadBalancers(svc, svcObject); err != nil {
			return err
		}
		// A later Service update or deletion can overtake the queued release.
		if len(svcObject.releasedVIPIPs) != 0 {
			if err := c.deleteReleasedServiceVIPs(svcObject); err != nil {
				return err
			}
		}
	}
	if svc == nil {
		return nil
	}
	return c.updatePodLbSvcWorkload(svc, svcObject, key)
}

func (c *Controller) updateServiceLoadBalancers(svc *v1.Service, update *updateSvcObject) error {
	_, atomicLBs := c.OVNNbClient.(resourceLoadBalancerClient)
	if previous := update.previousScopedService; atomicLBs && previous != nil && (svc == nil || svc.UID != previous.UID) {
		if err := c.deleteServiceScopedLoadBalancers(previous); err != nil {
			return err
		}
	}
	if svc == nil {
		return nil
	}
	scoped := serviceUsesScopedLB(svc)
	if atomicLBs && !scoped && serviceScopedLBOwner(svc).kind == serviceLBOwnerKind {
		if err := c.deleteServiceScopedLoadBalancers(svc); err != nil {
			return err
		}
	}
	if update.oldTrafficDistribution && (!serviceUsesTrafficDistribution(svc) || serviceUsesDistributedLB(svc)) && (!atomicLBs || !scoped) {
		if err := c.cleanupServiceTrafficDistributionState(svc); err != nil {
			return err
		}
	}
	if update.oldExternalLocalTemplate && !serviceUsesExternalLocalTemplate(svc) && (!atomicLBs || !scoped) {
		if err := c.cleanupServiceExternalLocalTemplateState(svc); err != nil {
			return err
		}
	}
	if scoped {
		// A priority reconcile may run before Local-to-Cluster cleanup completes.
		// Requeue after cleanup so the literal external VIP is restored even when
		// that earlier reconcile observed the old external-local template state.
		c.enqueueEndpointSliceService(update.key, svc)
		if err := c.checkServiceLBIPBelongToSubnet(svc); err != nil {
			klog.Error(err)
			return err
		}
	}

	return nil
}

func (c *Controller) deleteReleasedServiceVIPs(update *updateSvcObject) error {
	vpc, err := c.vpcsLister.Get(update.previousVPC)
	if k8serrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		klog.Error(err)
		return fmt.Errorf("get VPC %s for released Service VIP cleanup: %w", update.previousVPC, err)
	}

	vipsByProtocol := make(map[v1.Protocol]set.Set[serviceVIPAddress])
	for _, address := range update.releasedVIPIPs {
		ip, err := netip.ParseAddr(strings.TrimSpace(address))
		if err != nil {
			continue
		}
		for _, port := range update.oldPorts {
			if vipsByProtocol[port.Protocol] == nil {
				vipsByProtocol[port.Protocol] = set.Of[serviceVIPAddress]()
			}
			vipsByProtocol[port.Protocol].Insert(serviceVIPAddress{ip: ip, port: port.Port})
		}
	}
	loadBalancers := make(map[v1.Protocol][]*ovnnb.LoadBalancer, len(vipsByProtocol))
	regular, session, err := c.legacyVpcLoadBalancerNames(vpc)
	if err != nil {
		return err
	}
	for protocol := range vipsByProtocol {
		for _, name := range []string{regular[protocol], session[protocol]} {
			if name == "" {
				continue
			}
			lb, err := c.OVNNbClient.GetLoadBalancer(name, true)
			if err != nil {
				klog.Error(err)
				return fmt.Errorf("get legacy load balancer %s for released Service VIP cleanup: %w", name, err)
			}
			if lb == nil || !ovs.LoadBalancerMayBeLegacy(lb) {
				continue
			}
			if lb.Protocol == nil && protocol != v1.ProtocolTCP || lb.Protocol != nil && !strings.EqualFold(*lb.Protocol, string(protocol)) {
				continue
			}
			loadBalancers[protocol] = append(loadBalancers[protocol], lb)
		}
	}
	if len(loadBalancers) == 0 {
		return nil
	}

	// Keep the OVN snapshots from before the Service ownership check so the
	// conditional delete also detects an OVN change made after that check.
	if err := c.excludeClaimedServiceVIPs(update.previousVPC, vipsByProtocol); err != nil {
		return err
	}
	for protocol, lbs := range loadBalancers {
		released := vipsByProtocol[protocol]
		if len(released) == 0 {
			continue
		}
		for _, lb := range lbs {
			keys := releasedLoadBalancerVIPKeys(lb, released)
			if len(keys) == 0 {
				continue
			}
			if err := c.OVNNbClient.DeleteLoadBalancerVIPsIfUnchanged(lb, keys); err != nil {
				return err
			}
		}
	}
	return nil
}

// releasedLoadBalancerVIPKeys keeps OVN's original keys after matching their addresses.
func releasedLoadBalancerVIPKeys(lb *ovnnb.LoadBalancer, released set.Set[serviceVIPAddress]) []string {
	keys := set.Of[string]()
	match := func(key string) {
		endpoint, err := netip.ParseAddrPort(key)
		if err == nil && released.Contains(serviceVIPAddress{ip: endpoint.Addr(), port: int32(endpoint.Port())}) {
			keys.Insert(key)
		}
	}
	for key := range lb.Vips {
		match(key)
	}
	for key := range lb.ExternalIDs {
		if vip, ok := strings.CutPrefix(key, localExternalVIPKeyPrefix); ok {
			match(vip)
		}
	}
	return slices.Sorted(keys.All())
}

// excludeClaimedServiceVIPs keeps VIPs another Service may still use while its scoped load balancers converge.
func (c *Controller) excludeClaimedServiceVIPs(vpcName string, released map[v1.Protocol]set.Set[serviceVIPAddress]) error {
	services, err := c.servicesLister.List(labels.Everything())
	if err != nil {
		klog.Error(err)
		return fmt.Errorf("list Services for released VIP cleanup in VPC %s: %w", vpcName, err)
	}
	for _, svc := range services {
		svcVPC := serviceVPCName(svc, "")
		if svc.Spec.Type == v1.ServiceTypeExternalName || (svcVPC != "" && svcVPC != vpcName) {
			continue
		}
		ips := append(util.ServiceClusterIPs(*svc), getVipIps(svc)...)
		if svc.Spec.Type == v1.ServiceTypeLoadBalancer {
			for _, ingress := range svc.Status.LoadBalancer.Ingress {
				if ingress.IP != "" {
					ips = append(ips, ingress.IP)
				}
			}
		}
		for _, address := range ips {
			ip, err := netip.ParseAddr(strings.TrimSpace(address))
			if err != nil {
				continue
			}
			for _, port := range svc.Spec.Ports {
				released[port.Protocol].Delete(serviceVIPAddress{ip: ip, port: port.Port})
			}
		}
	}
	return nil
}

// updatePodLbSvcWorkload reconciles the forwarding Deployment/Pod of a LoadBalancer Service. It is
// independent of the OVN LB data plane: the Pod DNATs the external address to the Service
// ClusterIP, which --enable-lb or --enable-gw-nftable-svc-cluster-ip then serves.
func (c *Controller) updatePodLbSvcWorkload(svc *v1.Service, svcObject *updateSvcObject, key string) error {
	if !c.config.EnablePodLbSvc || svc.Spec.Type != v1.ServiceTypeLoadBalancer {
		return nil
	}
	changed, err := c.checkLbSvcDeploymentChanged(svc)
	if err != nil {
		klog.Errorf("failed to check deployment change for lb svc %s: %v", key, err)
		return err
	}
	// Rebuild the gateway before applying ports when its template has drifted.
	if changed {
		c.addServiceQueue.Add(key)
		return nil
	}
	klog.Infof("update loadbalancer service %s", key)
	pod, err := c.getLbSvcPod(svc.Name, svc.Namespace)
	if err != nil {
		klog.Errorf("failed to get pod for lb svc %s: %v", key, err)
		if strings.Contains(err.Error(), "not found") {
			return nil
		}
		return err
	}
	toDel := diffSvcPorts(svcObject.oldPorts, svcObject.newPorts)
	if err := c.delDnatRules(pod, toDel, svc); err != nil {
		klog.Errorf("failed to delete dnat rules, err: %v", err)
		return err
	}
	if err = c.updatePodAttachNets(pod, svc); err != nil {
		klog.Errorf("failed to update pod attachment network for lb svc %s: %v", key, err)
		return err
	}
	return nil
}

// Parse key of map, [fd00:10:96::11c9]:10665 for example
func parseVipAddr(vip string) string {
	host, _, err := net.SplitHostPort(vip)
	if err != nil {
		klog.Errorf("failed to parse vip %q: %v", vip, err)
		return ""
	}
	return host
}

func (c *Controller) handleAddService(key string) error {
	if !c.config.EnablePodLbSvc {
		return nil
	}

	namespace, name, err := cache.SplitMetaNamespaceKey(key)
	if err != nil {
		klog.Error(err)
		utilruntime.HandleError(fmt.Errorf("invalid resource key: %s", key))
		return nil
	}

	c.svcKeyMutex.LockKey(key)
	defer func() { _ = c.svcKeyMutex.UnlockKey(key) }()
	klog.Infof("handle add service %s", key)

	svc, err := c.servicesLister.Services(namespace).Get(name)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		return err
	}
	if svc.Spec.Type != v1.ServiceTypeLoadBalancer {
		return nil
	}
	// Skip non kube-ovn lb-svc.
	if _, ok := svc.Annotations[util.AttachmentProvider]; !ok {
		return nil
	}
	klog.Infof("handle add loadbalancer service %s", key)

	if err = c.validateSvc(svc); err != nil {
		c.recorder.Event(svc, v1.EventTypeWarning, "ValidateSvcFailed", err.Error())
		klog.Errorf("failed to validate lb svc %s: %v", key, err)
		return err
	}

	nad, err := c.getAttachNetworkForService(svc)
	if err != nil {
		c.recorder.Event(svc, v1.EventTypeWarning, "GetNADFailed", err.Error())
		klog.Errorf("failed to check attachment network of lb svc %s: %v", key, err)
		return err
	}

	if err = c.createLbSvcPod(svc, nad); err != nil {
		klog.Errorf("failed to create lb svc pod for %s: %v", key, err)
		return err
	}

	var pod *v1.Pod
	for {
		pod, err = c.getLbSvcPod(name, namespace)
		if err != nil {
			klog.Warningf("pod for lb svc %s is not running: %v", key, err)
			time.Sleep(time.Second)
		}
		if pod != nil {
			break
		}

		// It's important here to check existing of svc, used to break the loop.
		_, err = c.servicesLister.Services(namespace).Get(name)
		if err != nil {
			if k8serrors.IsNotFound(err) {
				return nil
			}
			klog.Error(err)
			return err
		}
	}

	loadBalancerIP, err := c.getPodAttachIP(pod, svc)
	if err != nil {
		klog.Errorf("failed to get loadBalancerIP: %v", err)
		return err
	}

	svc, err = c.servicesLister.Services(namespace).Get(name)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		return err
	}
	targetSvc := svc.DeepCopy()
	if err = c.updatePodAttachNets(pod, targetSvc); err != nil {
		klog.Errorf("failed to update pod attachment network for service %s/%s: %v", namespace, name, err)
		return err
	}

	// compatible with IPv4 and IPv6 dual stack subnet.
	var ingress []v1.LoadBalancerIngress
	for ip := range strings.SplitSeq(loadBalancerIP, ",") {
		if ip != "" && net.ParseIP(ip) != nil {
			ingress = append(ingress, v1.LoadBalancerIngress{IP: ip})
		}
	}
	targetSvc.Status.LoadBalancer.Ingress = ingress
	if !equality.Semantic.DeepEqual(svc.Status, targetSvc.Status) {
		if _, err = c.config.KubeClient.CoreV1().Services(namespace).
			UpdateStatus(context.Background(), targetSvc, metav1.UpdateOptions{}); err != nil {
			klog.Errorf("failed to update status of service %s/%s: %v", namespace, name, err)
			return err
		}
	}

	return nil
}

func getVipIps(svc *v1.Service) []string {
	if svc.Spec.Type == v1.ServiceTypeExternalName {
		return nil
	}
	var ips []string
	if vip, ok := svc.Annotations[util.SwitchLBRuleVipsAnnotation]; ok {
		for ip := range strings.SplitSeq(vip, ",") {
			if ip != "" {
				ips = append(ips, ip)
			}
		}
	} else if vip, ok := svc.Annotations[util.RouterLBRuleVipsAnnotation]; ok {
		for ip := range strings.SplitSeq(vip, ",") {
			if ip != "" {
				ips = append(ips, ip)
			}
		}
	} else {
		ips = util.ServiceClusterIPs(*svc)
		if svc.Annotations[util.ServiceExternalIPFromSubnetAnnotation] != "" {
			for _, ingress := range svc.Status.LoadBalancer.Ingress {
				if ingress.IP != "" {
					ips = append(ips, ingress.IP)
				}
			}
		}
	}
	return ips
}

func diffSvcPorts(oldPorts, newPorts []v1.ServicePort) (toDel []v1.ServicePort) {
	for _, oldPort := range oldPorts {
		found := false
		for _, newPort := range newPorts {
			if reflect.DeepEqual(oldPort, newPort) {
				found = true
				break
			}
		}
		if !found {
			toDel = append(toDel, oldPort)
		}
	}

	return toDel
}

func (c *Controller) checkServiceLBIPBelongToSubnet(svc *v1.Service) error {
	// resolve the subnet whose CIDR contains the service external IP.
	// only list subnets when there is an external IP to match against.
	desiredSubnet := ""
	if len(svc.Status.LoadBalancer.Ingress) > 0 {
		subnets, err := c.subnetsLister.List(labels.Everything())
		if err != nil {
			klog.Errorf("failed to list subnets: %v", err)
			return err
		}
		for _, subnet := range subnets {
			for _, ingress := range svc.Status.LoadBalancer.Ingress {
				// ingress entries may carry only a Hostname; skip empty IPs to
				// avoid noisy error logs from CIDRContainIP
				if ingress.IP == "" {
					continue
				}
				if util.CIDRContainIP(subnet.Spec.CIDRBlock, ingress.IP) {
					// inner break only, keep the original "last matching subnet wins" semantics
					desiredSubnet = subnet.Name
					break
				}
			}
		}
	}

	// nothing changed, skip the DeepCopy and the redundant API update to avoid
	// generating a no-op watch event on every reconcile. when no subnet matches
	// the annotation must be absent, so an explicit empty value is still removed.
	cur, ok := svc.Annotations[util.ServiceExternalIPFromSubnetAnnotation]
	if desiredSubnet == "" {
		if !ok {
			return nil
		}
	} else if cur == desiredSubnet {
		return nil
	}

	newSvc := svc.DeepCopy()
	if desiredSubnet != "" {
		if newSvc.Annotations == nil {
			newSvc.Annotations = map[string]string{}
		}
		newSvc.Annotations[util.ServiceExternalIPFromSubnetAnnotation] = desiredSubnet
	} else {
		delete(newSvc.Annotations, util.ServiceExternalIPFromSubnetAnnotation)
	}

	klog.Infof("update service %s/%s external IP subnet annotation: %q -> %q",
		svc.Namespace, svc.Name, cur, desiredSubnet)
	if _, err := c.config.KubeClient.CoreV1().Services(svc.Namespace).Update(context.TODO(), newSvc, metav1.UpdateOptions{}); err != nil {
		klog.Errorf("failed to update service %s/%s: %v", svc.Namespace, svc.Name, err)
		return err
	}

	return nil
}
