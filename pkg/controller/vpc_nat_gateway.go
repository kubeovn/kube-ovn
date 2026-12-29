package controller

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	nadv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	"golang.org/x/exp/collection/set"
	v1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/ovs"
	"github.com/kubeovn/kube-ovn/pkg/request"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

var (
	vpcNatEnabled   = "unknown"
	VpcNatCmVersion = ""
)

const (
	natGwInit             = "init"
	natGwEipAdd           = "eip-add"
	natGwEipDel           = "eip-del"
	natGwEipGarp          = "eip-garp"
	natGwDnatAdd          = "dnat-add"
	natGwDnatDel          = "dnat-del"
	natGwSnatAdd          = "snat-add"
	natGwSnatDel          = "snat-del"
	natGwEipIngressQoSAdd = "eip-ingress-qos-add"
	natGwEipIngressQoSDel = "eip-ingress-qos-del"
	QoSAdd                = "qos-add"
	QoSDel                = "qos-del"
	natGwEipEgressQoSAdd  = "eip-egress-qos-add"
	natGwEipEgressQoSDel  = "eip-egress-qos-del"
	natGwSubnetFipAdd     = "floating-ip-add"
	natGwSubnetFipDel     = "floating-ip-del"
	natGwSubnetRouteAdd   = "subnet-route-add"
	natGwSubnetRouteDel   = "subnet-route-del"

	// Share DNAT VIP state of a Service handled by the nftable LB service feature: the ClusterIPs
	// held on lo and the per-identity hairpin SNAT rules (see nft_dnat.go).
	natGwVipAddrSync   = "vip-addr-sync"
	natGwVipHairpinAdd = "vip-hairpin-add"
	natGwVipHairpinDel = "vip-hairpin-del"

	getIptablesVersion = "get-iptables-version"
)

// natGwNamespace returns the namespace where the NAT gateway StatefulSet/Pod should be created.
// If gw.Spec.Namespace is set, it is used; otherwise the controller's own namespace is used.
func (c *Controller) natGwNamespace(gw *kubeovnv1.VpcNatGateway) string {
	if gw.Spec.Namespace != "" {
		return gw.Spec.Namespace
	}
	return c.config.PodNamespace
}

// getNatGwReplicas returns the effective number of replicas for the NAT gateway.
// Defaults to 1 if not specified.
func getNatGwReplicas(gw *kubeovnv1.VpcNatGateway) int32 {
	if gw.Spec.Replicas > 0 {
		return gw.Spec.Replicas
	}
	return 1
}

// natGwNamespaceByName looks up the VpcNatGateway by name and returns natGwNamespace.
// Falls back to c.config.PodNamespace when the gw is not found (e.g., already deleted).
func (c *Controller) natGwNamespaceByName(gwName string) string {
	gw, err := c.vpcNatGatewayLister.Get(gwName)
	if err != nil {
		return c.config.PodNamespace
	}
	return c.natGwNamespace(gw)
}

func (c *Controller) resyncVpcNatGwConfig() {
	cm, err := c.configMapsLister.ConfigMaps(c.config.PodNamespace).Get(util.VpcNatGatewayConfig)
	if err != nil && !k8serrors.IsNotFound(err) {
		klog.Errorf("failed to get ovn-vpc-nat-gw-config, %v", err)
		return
	}

	if k8serrors.IsNotFound(err) || cm.Data["enable-vpc-nat-gw"] == "false" {
		if vpcNatEnabled == "false" {
			return
		}
		klog.Info("start to clean up vpc nat gateway")
		if err := c.cleanUpVpcNatGw(); err != nil {
			klog.Errorf("failed to clean up vpc nat gateway, %v", err)
			return
		}
		vpcNatEnabled = "false"
		VpcNatCmVersion = ""
		klog.Info("finish clean up vpc nat gateway")
		return
	}
	if vpcNatEnabled == "true" && VpcNatCmVersion == cm.ResourceVersion {
		return
	}
	gws, err := c.vpcNatGatewayLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to get vpc nat gateway, %v", err)
		return
	}
	reenabled := vpcNatEnabled == "false"
	vpcNatEnabled = "true"
	VpcNatCmVersion = cm.ResourceVersion
	for _, gw := range gws {
		c.addOrUpdateVpcNatGatewayQueue.Add(gw.Name)
		if reenabled && c.natGwKeepsPod(gw) {
			// Replays were dropped while disabled, and an initialized Pod raises no event that
			// queues them again.
			c.enqueueNatGwReplay(gw.Name)
		}
	}
	klog.Info("finish establishing vpc-nat-gateway")
}

// natGwKeepsPod reports whether a re-enabled gateway can still run a Pod from before it was
// disabled. Disabling leaves the Deployment of an HA gateway alone and deletes the StatefulSet of
// any other gateway, whose old Pod stays as long as that deletion is pending or fails. A new Pod
// needs no replay here: its initialization queues one.
func (c *Controller) natGwKeepsPod(gw *kubeovnv1.VpcNatGateway) bool {
	if util.IsNatGwHAMode(gw) {
		return true
	}
	pods, err := c.listNatGwPods(gw)
	if err != nil {
		klog.Error(err)
		return true
	}
	return slices.ContainsFunc(pods, func(pod *corev1.Pod) bool { return natGwPodInstanceToken(pod) != "" })
}

func (c *Controller) enqueueAddVpcNatGw(obj any) {
	gw := obj.(*kubeovnv1.VpcNatGateway)
	key := cache.MetaObjectToName(gw).String()
	if !gw.DeletionTimestamp.IsZero() {
		c.enqueueGwNftableLbServicesForNatGw(gw.Name)
		c.delVpcNatGatewayQueue.Add(key)
		return
	}
	klog.V(3).Infof("enqueue add vpc-nat-gw %s", key)
	c.addOrUpdateVpcNatGatewayQueue.Add(key)
}

func (c *Controller) enqueueAddOrUpdateVpcNatGwByName(gwName, reason string) {
	if gwName == "" || c.addOrUpdateVpcNatGatewayQueue == nil {
		return
	}
	klog.V(3).Infof("enqueue vpc-nat-gw %s from %s", gwName, reason)
	c.addOrUpdateVpcNatGatewayQueue.Add(gwName)
}

func (c *Controller) enqueueUpdateVpcNatGw(oldObj, newObj any) {
	oldGw := oldObj.(*kubeovnv1.VpcNatGateway)
	newGw := newObj.(*kubeovnv1.VpcNatGateway)
	key := cache.MetaObjectToName(newGw).String()
	if !newGw.DeletionTimestamp.IsZero() {
		c.enqueueGwNftableLbServicesForNatGw(newGw.Name)
		c.delVpcNatGatewayQueue.Add(key)
		return
	}
	klog.V(3).Infof("enqueue update vpc-nat-gw %s", key)
	c.addOrUpdateVpcNatGatewayQueue.Add(key)

	c.enqueueQoSPolicyRelease(oldGw.Spec.QoSPolicy, oldGw.Status.QoSPolicy,
		newGw.Spec.QoSPolicy, newGw.Status.QoSPolicy)
}

func (c *Controller) enqueueDeleteVpcNatGw(obj any) {
	var gw *kubeovnv1.VpcNatGateway
	switch t := obj.(type) {
	case *kubeovnv1.VpcNatGateway:
		gw = t
	case cache.DeletedFinalStateUnknown:
		g, ok := t.Obj.(*kubeovnv1.VpcNatGateway)
		if !ok {
			klog.Warningf("unexpected object type: %T", t.Obj)
			return
		}
		gw = g
	default:
		klog.Warningf("unexpected type: %T", obj)
		return
	}

	// Use "namespace/gwName" as the queue key so the delete handler knows where the STS lives.
	natGwNs := gw.Spec.Namespace
	if natGwNs == "" {
		natGwNs = c.config.PodNamespace
	}
	key := natGwNs + "/" + gw.Name
	klog.V(3).Infof("enqueue del vpc-nat-gw %s", key)
	c.delVpcNatGatewayQueue.Add(key)
	// The gateway a Service is bound to is gone: tell the Service so it releases the records,
	// the published ingress IP and its finalizer. Nothing else would wake it, since this
	// controller is only triggered by Service and EndpointSlice events.
	c.enqueueGwNftableLbServicesForNatGw(gw.Name)

	// Trigger QoS reconciliation after the informer cache drops this gateway.
	c.enqueueQoSPolicyRelease(gw.Spec.QoSPolicy, gw.Status.QoSPolicy, "", "")
}

// handleDelVpcNatGw handles NAT gateways when they've been deleted
// This function should soon not be needed anymore, due to the introduction of the finalizer
// If the finalizer is present, deletions are handled by the update workflow which will detect
// the new deletionTimestamp set on the resource.
// This is still useful for legacy NAT gateways which have not been updated with one.
func (c *Controller) handleDelVpcNatGw(key string) (retErr error) {
	// key is "namespace/gwName" as encoded by enqueueDeleteVpcNatGw.
	// Parse gwName first so we can lock by gwName — consistent with all other handlers
	// (add/update/init) that lock by gwName alone. Using the composite key here would
	// allow delete to run concurrently with a reconcile for the same gateway.
	parts := strings.SplitN(key, "/", 2)
	var stsNamespace, gwName string
	if len(parts) == 2 {
		stsNamespace, gwName = parts[0], parts[1]
	} else {
		// Fallback for legacy queue entries without namespace prefix
		stsNamespace, gwName = c.config.PodNamespace, key
	}
	eventGateway := &kubeovnv1.VpcNatGateway{Name: gwName}
	failureRecorded := false
	defer func() {
		if retErr != nil {
			if !failureRecorded {
				_ = c.recordResourceError(eventGateway, "DeleteFailed", retErr)
			}
			return
		}
		c.recordResourceEvent(eventGateway, corev1.EventTypeNormal, "DeleteSuccess",
			fmt.Sprintf("VpcNatGateway %s deleted successfully", gwName))
	}()

	c.vpcNatGwKeyMutex.LockKey(gwName)
	defer func() { _ = c.vpcNatGwKeyMutex.UnlockKey(gwName) }()
	workloadName := util.GenNatGwName(gwName)
	klog.Infof("delete vpc nat gw %s in namespace %s", workloadName, stsNamespace)

	// Keep explicit StatefulSet deletion for legacy gateways that may already have lost their
	// CR or finalizer. For current gateways this is idempotent with owner-reference garbage
	// collection. HA Deployments rely on garbage collection.
	if err := c.config.KubeClient.AppsV1().StatefulSets(stsNamespace).Delete(context.Background(),
		workloadName, metav1.DeleteOptions{}); err != nil && !k8serrors.IsNotFound(err) {
		klog.Error(err)
		return err
	}

	// Get the gateway to reconcile routes
	// It might already have been deleted. If so, the finalizer guarantees we cleaned up properly.
	gw, err := c.vpcNatGatewayLister.Get(gwName)
	if err != nil && !k8serrors.IsNotFound(err) {
		klog.Error(err)
		failureRecorded = true
		_ = c.recordResourceError(eventGateway, "GetVpcNatGatewayFailed", err)
		return err
	}

	// Gateway doesn't exist anymore, there's nothing to clean
	if k8serrors.IsNotFound(err) {
		return nil
	}
	eventGateway = gw

	// Reconcile the routes to clean up everything (policies, BFD, ...)
	// The gateway is being deleted, so no next hop is derived from its Pods and none is needed.
	// This covers the internal CIDR policies (29200/29190); the share DNAT VIP routes (29210) are
	// keyed by gateway and are released right after.
	if err := c.reconcileVpcNatGatewayOVNRoutes(gw, nil, nil); err != nil {
		klog.Error(err)
		return err
	}
	if err := c.OVNNbClient.DeleteLogicalRouterPolicies(gw.Spec.Vpc, util.NatGatewayVipPolicyPriority, natGwVipRouteExternalIDs(gw.Name)); err != nil {
		klog.Error(err)
		return err
	}

	// Remove the finalizer on the gateway to let the object get deleted
	if err := c.handleDeleteVpcNatGwFinalizer(gw); err != nil {
		klog.Errorf("failed to remove finalizer for vpc nat gateway %s: %v", gwName, err)
		return err
	}

	return nil
}

// isVpcNatGwChanged checks if VpcNatGateway spec fields have changed compared to status.
// Note: User-defined annotations (gw.Spec.Annotations) are NOT checked here because
// updating StatefulSet Pod template annotations would trigger Pod recreation.
// TODO: support hot update of runtime Pod annotations directly via patch
func isVpcNatGwChanged(gw *kubeovnv1.VpcNatGateway) bool {
	if !slices.Equal(gw.Spec.ExternalSubnets, gw.Status.ExternalSubnets) {
		return true
	}
	if !slices.Equal(gw.Spec.Selector, gw.Status.Selector) {
		return true
	}
	if !reflect.DeepEqual(gw.Spec.Tolerations, gw.Status.Tolerations) {
		return true
	}
	if !reflect.DeepEqual(gw.Spec.Affinity, gw.Status.Affinity) {
		return true
	}
	if !slices.Equal(gw.Spec.InternalSubnets, gw.Status.InternalSubnets) {
		return true
	}
	if !slices.Equal(gw.Spec.InternalCIDRs, gw.Status.InternalCIDRs) {
		return true
	}
	if gw.Spec.Replicas != gw.Status.Replicas {
		return true
	}
	return false
}

func natGwLanIPAnnotationKey(subnet *kubeovnv1.Subnet) string {
	provider := subnet.Spec.Provider
	if provider == "" {
		provider = util.OvnProvider
	}
	return fmt.Sprintf(util.IPAddressAnnotationTemplate, provider)
}

func natGwWorkloadLabelsChanged(current, desired map[string]string) bool {
	for key, value := range desired {
		if current[key] != value {
			return true
		}
	}
	return false
}

// Reconcile the spec and the controller's metadata while preserving metadata
// set by other clients.
func mergeNatGwDeployment(current, desired *v1.Deployment) *v1.Deployment {
	updated := current.DeepCopy()
	updated.Spec = desired.Spec
	delete(updated.Labels, gatewayConntrackChannelLabel)
	delete(updated.Annotations, gatewayConntrackSubnetAnnotation)
	delete(updated.Annotations, gatewayConntrackOwnerAnnotation)
	if updated.Annotations == nil {
		updated.Annotations = make(map[string]string, len(desired.Annotations))
	}
	maps.Copy(updated.Annotations, desired.Annotations)
	if updated.Labels == nil {
		updated.Labels = make(map[string]string, len(desired.Labels))
	}
	maps.Copy(updated.Labels, desired.Labels)
	return updated
}

func natGwLayer2ForwardAnnotationChanged(current, desired map[string]string) bool {
	const suffix = ".kubernetes.io/layer2_forward"
	for key, value := range current {
		if strings.HasSuffix(key, suffix) && desired[key] != value {
			return true
		}
	}
	for key, value := range desired {
		if strings.HasSuffix(key, suffix) && current[key] != value {
			return true
		}
	}
	return false
}

// handleAddOrUpdateVpcNatGw is called when a VPC NAT gateway is added or updated.
// If a VPC NAT gateway is deleted, the deletionTimestamp will be updated and this function will also be called.
func (c *Controller) handleAddOrUpdateVpcNatGw(key string) (retErr error) {
	c.vpcNatGwKeyMutex.LockKey(key)
	gw, err := c.vpcNatGatewayLister.Get(key)
	if err != nil {
		_ = c.vpcNatGwKeyMutex.UnlockKey(key)
		if k8serrors.IsNotFound(err) {
			return nil
		}
		_ = c.recordResourceError(&kubeovnv1.VpcNatGateway{Name: key}, "GetVpcNatGatewayFailed", err)
		return err
	}
	if !gw.DeletionTimestamp.IsZero() {
		_ = c.vpcNatGwKeyMutex.UnlockKey(key)
		return c.handleDelVpcNatGw(key)
	}
	defer func() { _ = c.vpcNatGwKeyMutex.UnlockKey(key) }()

	statusUpdateFailed := false
	defer func() {
		if retErr != nil && !statusUpdateFailed {
			_ = c.recordResourceError(gw, "ReconcileFailed", retErr)
		}
	}()

	if err := c.handleAddVpcNatGwFinalizer(gw); err != nil {
		klog.Errorf("failed to add vpc nat gateway finalizer for %s: %v", key, err)
		return err
	}

	klog.Infof("handle add/update vpc nat gateway %s", key)

	if vpcNatEnabled != "true" {
		return errors.New("iptables nat gw not enable")
	}

	if _, err := c.vpcsLister.Get(gw.Spec.Vpc); err != nil {
		err = fmt.Errorf("failed to get vpc '%s', err: %w", gw.Spec.Vpc, err)
		klog.Error(err)
		return err
	}
	subnet, err := c.subnetsLister.Get(gw.Spec.Subnet)
	if err != nil {
		err = fmt.Errorf("failed to get subnet '%s', err: %w", gw.Spec.Subnet, err)
		klog.Error(err)
		return err
	}

	// Read the Pods live: this gateway is reconciled on workload events only, and the Pod
	// informer cache may still lag behind such an event (see listNatGwPods).
	pods, err := c.listNatGwPods(gw)
	if err != nil {
		klog.Error(err)
		return err
	}
	// Choose between Deployment (HA mode) or StatefulSet (legacy mode)
	if util.IsNatGwHAMode(gw) {
		// HA mode: use Deployment
		needToCreate := false
		oldDeploy, err := c.config.KubeClient.AppsV1().Deployments(c.natGwNamespace(gw)).
			Get(context.Background(), util.GenNatGwName(gw.Name), metav1.GetOptions{})
		if err != nil {
			if !k8serrors.IsNotFound(err) {
				klog.Error(err)
				return err
			}
			needToCreate = true
		}

		newDeploy, err := c.genNatGwDeployment(gw)
		if err != nil {
			klog.Error(err)
			return err
		}

		// Handle Deployment creation (early return - QoS will be handled in init flow)
		if needToCreate {
			if _, err := c.config.KubeClient.AppsV1().Deployments(c.natGwNamespace(gw)).
				Create(context.Background(), newDeploy, metav1.CreateOptions{}); err != nil {
				err := fmt.Errorf("failed to create deployment '%s', err: %w", newDeploy.Name, err)
				klog.Error(err)
				return err
			}
			if err = c.patchNatGwStatus(gw, pods); err != nil {
				klog.Errorf("failed to patch nat gw deployment status for nat gw %s, %v", key, err)
				statusUpdateFailed = true
				_ = c.recordResourceError(gw, "UpdateStatusFailed", err)
				return err
			}
			c.recordResourceEvent(gw, corev1.EventTypeNormal, "WorkloadCreated",
				fmt.Sprintf("Created VpcNatGateway %s workload", gw.Name))
			return nil
		}

		// Migrate workloads created before the VpcNatGateway controller reference was introduced
		patch, needed, err := vpcNatGatewayControllerReferencePatch(oldDeploy, newDeploy, gw)
		if err != nil {
			return err
		}
		if needed {
			if oldDeploy, err = c.config.KubeClient.AppsV1().Deployments(c.natGwNamespace(gw)).Patch(context.Background(),
				oldDeploy.Name, types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
				return fmt.Errorf("failed to migrate deployment %s controller reference: %w", oldDeploy.Name, err)
			}
		}

		hashChanged := oldDeploy.Annotations[util.GenerateHashAnnotation] != newDeploy.Annotations[util.GenerateHashAnnotation]
		parametersChanged := isVpcNatGwChanged(gw)
		labelsChanged := natGwWorkloadLabelsChanged(oldDeploy.Labels, newDeploy.Labels) ||
			oldDeploy.Labels[gatewayConntrackChannelLabel] != newDeploy.Labels[gatewayConntrackChannelLabel]

		if hashChanged || parametersChanged || labelsChanged {
			if _, err := c.config.KubeClient.AppsV1().Deployments(c.natGwNamespace(gw)).
				Update(context.Background(), mergeNatGwDeployment(oldDeploy, newDeploy), metav1.UpdateOptions{}); err != nil {
				err := fmt.Errorf("failed to update deployment '%s', err: %w", newDeploy.Name, err)
				klog.Error(err)
				return err
			}
		}
	} else {
		// Legacy mode: use StatefulSet
		needToCreate := false
		oldSts, err := c.config.KubeClient.AppsV1().StatefulSets(c.natGwNamespace(gw)).
			Get(context.Background(), util.GenNatGwName(gw.Name), metav1.GetOptions{})
		if err != nil {
			if !k8serrors.IsNotFound(err) {
				klog.Error(err)
				return err
			}
			needToCreate, oldSts = true, nil
		}
		gwChanged := isVpcNatGwChanged(gw)

		newSts, err := c.genNatGwStatefulSet(gw)
		if err != nil {
			klog.Error(err)
			return err
		}

		// Handle StatefulSet creation (early return - QoS will be handled in init flow)
		if needToCreate {
			if _, err := c.config.KubeClient.AppsV1().StatefulSets(c.natGwNamespace(gw)).
				Create(context.Background(), newSts, metav1.CreateOptions{}); err != nil {
				err := fmt.Errorf("failed to create statefulset '%s', err: %w", newSts.Name, err)
				klog.Error(err)
				return err
			}
			if err = c.patchNatGwStatus(gw, pods); err != nil {
				klog.Errorf("failed to patch nat gw sts status for nat gw %s, %v", key, err)
				statusUpdateFailed = true
				_ = c.recordResourceError(gw, "UpdateStatusFailed", err)
				return err
			}
			c.recordResourceEvent(gw, corev1.EventTypeNormal, "WorkloadCreated",
				fmt.Sprintf("Created VpcNatGateway %s workload", gw.Name))
			return nil
		}

		// Migrate workloads created before the VpcNatGateway controller reference was introduced
		patch, needed, err := vpcNatGatewayControllerReferencePatch(oldSts, newSts, gw)
		if err != nil {
			return err
		}
		if needed {
			if oldSts, err = c.config.KubeClient.AppsV1().StatefulSets(c.natGwNamespace(gw)).Patch(context.Background(),
				oldSts.Name, types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
				return fmt.Errorf("failed to migrate statefulset %s controller reference: %w", oldSts.Name, err)
			}
		}

		// Handle StatefulSet update if needed. Persisting the dynamically allocated LAN IP adds
		// the IP annotation to the generated template after status has already been synchronized.
		ipAnnotation := natGwLanIPAnnotationKey(subnet)
		templateChanged := oldSts.Spec.Template.Annotations[ipAnnotation] != newSts.Spec.Template.Annotations[ipAnnotation] ||
			natGwLayer2ForwardAnnotationChanged(oldSts.Spec.Template.Annotations, newSts.Spec.Template.Annotations)
		labelsChanged := natGwWorkloadLabelsChanged(oldSts.Labels, newSts.Labels)
		// WARNING: This will update STS template directly, which triggers NAT GW Pod recreation.
		// TODO: support hot update of runtime Pod annotations directly via patch
		if gwChanged || templateChanged || labelsChanged {
			// Update the stored workload in place so that owner references and metadata set
			// by third parties survive; only the spec is owned by this controller.
			updatedSts := oldSts.DeepCopy()
			updatedSts.Spec = newSts.Spec
			if updatedSts.Labels == nil {
				updatedSts.Labels = make(map[string]string, len(newSts.Labels))
			}
			maps.Copy(updatedSts.Labels, newSts.Labels)
			if _, err := c.config.KubeClient.AppsV1().StatefulSets(c.natGwNamespace(gw)).
				Update(context.Background(), updatedSts, metav1.UpdateOptions{}); err != nil {
				err := fmt.Errorf("failed to update statefulset '%s', err: %w", newSts.Name, err)
				klog.Error(err)
				return err
			}
		}
	}

	// Reconcile BFD sessions and OVN routes for HA mode
	if util.IsNatGwHAMode(gw) {
		if err = c.reconcileNatGwHA(gw, pods); err != nil {
			return err
		}
	}

	// Handle QoS update (independent of StatefulSet/Deployment changes)
	if gw.Spec.QoSPolicy != gw.Status.QoSPolicy {
		if err = c.withNatGwQoSLock(gw.Name, func() error {
			if gw.Status.QoSPolicy != "" {
				if err = c.execNatGwQoSLocked(gw, gw.Status.QoSPolicy, QoSDel); err != nil {
					return fmt.Errorf("failed to del qos for nat gw %s: %w", gw.Name, err)
				}
			}
			// Rewrite the claim only after the rules of the previous generation are gone and
			// before the rules of the new one can exist: the new policy has to see this gateway
			// as a user from the moment its rules can be applied, while the previous policy
			// stays claimed until its rules are deleted.
			if err := c.updateCrdNatGwLabels(key, gw.Spec.QoSPolicy); err != nil {
				return fmt.Errorf("failed to update nat gw %s labels: %w", gw.Name, err)
			}
			if gw.Spec.QoSPolicy != "" {
				if err = c.execNatGwQoSLocked(gw, gw.Spec.QoSPolicy, QoSAdd); err != nil {
					return fmt.Errorf("failed to add qos for nat gw %s: %w", gw.Name, err)
				}
			}
			return nil
		}); err != nil {
			klog.Error(err)
			return err
		}
		if err = c.patchNatGwQoSStatus(key, gw.Spec.QoSPolicy); err != nil {
			klog.Errorf("failed to patch nat gw qos status for nat gw %s, %v", key, err)
			statusUpdateFailed = true
			_ = c.recordResourceError(gw, "UpdateStatusFailed", err)
			return err
		}
	}

	if err = c.patchNatGwStatus(gw, pods); err != nil {
		klog.Errorf("failed to patch nat gw status for nat gw %s, %v", key, err)
		statusUpdateFailed = true
		_ = c.recordResourceError(gw, "UpdateStatusFailed", err)
		return err
	}
	c.recordResourceEvent(gw, corev1.EventTypeNormal, "ReconcileSuccess",
		fmt.Sprintf("VpcNatGateway %s reconciled successfully", gw.Name))

	// This reconcile is the convergence point of the instance set: an instance that goes away (its
	// node is gone or cannot take it back) only produces a workload event, never a gateway init.
	// reconcileVpcNatGatewayOVNRoutes above re-points the gateway's own policy routes; the VIP routes
	// of the share DNAT Services are written by their Services alone, so tell them too or a dead
	// instance stays an ECMP next hop until an unrelated Service event arrives.
	c.enqueueGwNftableLbServicesForNatGw(gw.Name)

	return nil
}

// handleInitVpcNatGw initializes a gateway in two stages, both triggered by the same event:
// a gateway Pod has just been given its addresses.
//
//	stage 1, declarative, on the CR:  reconcile the status and, while doing so, pin a
//	                                  dynamically allocated address into spec.lanIp. The
//	                                  address is readable from the Pod annotations right away,
//	                                  so this does not wait for the Pod to run.
//	stage 2, imperative, in the Pod:  exec the gateway script and mark the Pod as initialized.
//	                                  Needs a running Pod, so it retries until then.
//
// The order matters: stage 1 closes the window in which a Pod recreation could pick a
// different address, and it must not be held up by stage 2, which legitimately fails on its
// first attempts. Both stages are idempotent: stage 1 through the preconditions of its JSON
// patch and stage 2 through the script operations. The init annotation only records completion.
//
// This is a separate work queue rather than a step of handleAddOrUpdateVpcNatGw because the
// exec takes seconds and its unit of work is a Pod instance rather than the gateway
// generation, so it needs its own back-off, and a flapping exec must not block the gateway
// reconcile. The two never interleave for one gateway because both take vpcNatGwKeyMutex.
func (c *Controller) handleInitVpcNatGw(key string) (retErr error) {
	c.vpcNatGwKeyMutex.LockKey(key)
	defer func() { _ = c.vpcNatGwKeyMutex.UnlockKey(key) }()
	klog.Infof("handle init vpc nat gateway %s", key)

	// The queue item may have waited behind a gateway update. Read from the
	// informer after taking the shared lock so initialization cannot restore the
	// object captured before it waited.
	gw, err := c.vpcNatGatewayLister.Get(key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		_ = c.recordResourceError(&kubeovnv1.VpcNatGateway{Name: key}, "GetVpcNatGatewayFailed", err)
		return err
	}
	statusUpdateFailed := false
	initWaitingForPod := false
	defer func() {
		if retErr != nil && !statusUpdateFailed && !initWaitingForPod {
			_ = c.recordResourceError(gw, "InitializeFailed", retErr)
		}
	}()

	if !gw.DeletionTimestamp.IsZero() {
		return nil
	}
	if vpcNatEnabled != "true" {
		return errors.New("iptables nat gw not enable")
	}

	// Stage 1: reconcile the status, which pins the allocated address. patchNatGwStatus is
	// reused as a whole rather than reduced to the pinning: persistNatGwLanIP is guarded by a
	// JSON patch test on status.lanIp, so the status has to be published first anyway, and
	// splitting it would duplicate that publication. It runs under the key mutex like the rest
	// of this handler: moving it out would gain nothing, since a concurrent init of the same
	// gateway has already pinned the address before starting its own exec, and it would turn
	// the guarded patch into an optimistic one that fails and retries whenever two reconciles
	// overlap.
	livePods, err := c.listNatGwPods(gw)
	if err != nil {
		klog.Error(err)
		return err
	}
	if err := c.patchNatGwStatus(gw, livePods); err != nil {
		klog.Errorf("failed to patch nat gw status for nat gw %s, %v", key, err)
		return err
	}

	// Stage 2: configure the Pods themselves.
	// subnet for vpc-nat-gw has been checked when create vpc-nat-gw

	// Read the Pods live: after a replacement the informer cache can still return the previous
	// instance together with the completion annotation it carries, which would make this handler
	// skip a Pod that is in fact not initialized yet.
	pods, err := c.listNatGwPods(gw)
	if err != nil {
		err := fmt.Errorf("failed to get nat gw %s pods: %w", gw.Name, err)
		klog.Error(err)
		return err
	}

	// A terminating Pod cannot be initialized and its replacement may not be visible yet.
	// Reporting success here would leave that replacement uninitialized until an unrelated
	// event re-runs this handler, which is what leaves a recreated gateway without any
	// data-plane state.
	initTargets := natGwInitTargets(pods)
	if natGwInitPending(gw, initTargets) {
		// The replacement Pod is not available yet. This is a retry, not a gateway failure,
		// so it is not recorded as a resource error.
		initWaitingForPod = true
		return fmt.Errorf("nat gateway %s has no live pod to initialize, will retry", key)
	}
	if len(initTargets) == 0 {
		// The gateway is being deleted: there is nothing left to initialize.
		return nil
	}

	// The init script is re-run on every reconcile: it exits early once its
	// iptables chains exist, but it first rewrites the interface configuration it
	// persists, which a restarted vpc-nat-gw container loses with its writable layer.
	// A pod that is not running yet is not skipped: the failing exec is what
	// requeues this handler, since a Pending->Running transition raises no init
	// event of its own.
	for _, pod := range initTargets {
		if !natGwPodPendingInit(pod) {
			// Already initialized on this instance. Upstream skipped these Pods, and the
			// completion mark now carries the instance identity, so a restart or replacement
			// still re-runs the command.
			continue
		}
		// During initialization, when KubeOVN is running on non primary cni mode, we need to ensure the NAT gateway interfaces
		// are properly configured. We extract the interfaces from the runtime Pod annotations (network-status).
		var interfaces []string
		if c.config.EnableNonPrimaryCNI {
			// extract external nad interface name
			externalNadNs, externalNadName, nadErr := c.getExternalSubnetNad(gw)
			if nadErr != nil {
				klog.Errorf("failed to get external subnet NAD for gateway %s: %v", gw.Name, nadErr)
				return nadErr
			}
			networkStatusAnnotations := pod.Annotations[nadv1.NetworkStatusAnnot]
			externalNadFullName := fmt.Sprintf("%s/%s", externalNadNs, externalNadName)
			externalNadIfName, err := util.GetNadInterfaceFromNetworkStatusAnnotation(networkStatusAnnotations, externalNadFullName)
			if err != nil {
				klog.Errorf("failed to extract external nad interface name from runtime Pod annotation network-status, %v", err)
				return err
			}
			// extract vpc nad interface name
			providers, err := c.getPodProviders(pod)
			if err != nil {
				klog.Errorf("failed to get providers for pod %s/%s: %v", pod.Namespace, pod.Name, err)
				return fmt.Errorf("failed to get providers for pod %s/%s: %w", pod.Namespace, pod.Name, err)
			}
			if len(providers) == 0 {
				err = fmt.Errorf("no kube-ovn providers found for pod %s/%s", pod.Namespace, pod.Name)
				klog.Error(err)
				return err
			}
			// if more than one provider exists, use the first one
			provider := providers[0]
			providerParts := strings.Split(provider, ".")
			if len(providerParts) < 2 {
				klog.Errorf("failed to format provider %s for pod %s/%s", provider, pod.Namespace, pod.Name)
				return fmt.Errorf("failed to format provider %s parts for pod %s/%s", provider, pod.Namespace, pod.Name)
			}
			vpcNadName, vpcNadNamespace := providerParts[0], providerParts[1]
			vpcNadFullName := fmt.Sprintf("%s/%s", vpcNadNamespace, vpcNadName)
			vpcNadIfName, err := util.GetNadInterfaceFromNetworkStatusAnnotation(networkStatusAnnotations, vpcNadFullName)
			if err != nil {
				klog.Errorf("failed to extract internal nad interface name from runtime Pod annotation network-status, %v", err)
				return err
			}

			klog.Infof("nat gw pod %s/%s internal nad interface %s, external nad interface %s", pod.Namespace, pod.Name, vpcNadIfName, externalNadIfName)
			interfaces = []string{
				strings.Join([]string{vpcNadIfName, externalNadIfName}, ","),
			}
		}
		if err = c.execNatGwRules(pod, natGwInit, interfaces); err != nil {
			// Check if this is a transient initialization error (e.g., first attempt before iptables chains are created)
			// The init script may fail on first run but succeed on retry after chains are established
			klog.Warningf("vpc nat gateway %s pod %s/%s init attempt failed (will retry): %v", key, pod.Namespace, pod.Name, err)
			return fmt.Errorf("failed to init vpc nat gateway, %w", err)
		}
	}
	if err = c.claimAndRestoreVpcNatGwQoS(gw); err != nil {
		return err
	}
	// if update qos success, will update nat gw status
	if gw.Spec.QoSPolicy != gw.Status.QoSPolicy {
		if err = c.patchNatGwQoSStatus(key, gw.Spec.QoSPolicy); err != nil {
			klog.Errorf("failed to patch status for nat gw %s, %v", key, err)
			statusUpdateFailed = true
			_ = c.recordResourceError(gw, "UpdateStatusFailed", err)
			return err
		}
	}

	for _, pod := range initTargets {
		instanceToken := natGwPodInstanceToken(pod)
		hasInit := pod.Annotations[util.VpcNatGatewayInitAnnotation] == "true"
		// The exec runs against the container by name, so the init command can succeed while the
		// cached Pod still reports its previous status. Record completion in that case too, and
		// let the next attempt attach the instance token once the status is observed.
		if hasInit && (instanceToken == "" ||
			pod.Annotations[util.VpcNatGatewayInitInstanceAnnotation] == instanceToken) {
			continue
		}
		patch := util.KVPatch{util.VpcNatGatewayInitAnnotation: "true"}
		if instanceToken != "" {
			patch[util.VpcNatGatewayInitInstanceAnnotation] = instanceToken
		}
		if err = util.PatchAnnotations(c.config.KubeClient.CoreV1().Pods(pod.Namespace), pod.Name, patch); err != nil {
			err := fmt.Errorf("failed to patch pod %s/%s: %w", pod.Namespace, pod.Name, err)
			klog.Error(err)
			return err
		}
	}

	c.enqueueNatGwReplay(key)
	return nil
}

// enqueueNatGwReplay re-applies the rules and the subnet routes of the gateway.
func (c *Controller) enqueueNatGwReplay(key string) {
	// A previous attempt on a replaced Pod may have left these queues in back-off, which delays
	// the data-plane restore far beyond the Pod becoming ready. Forget the failure counts so the
	// redo runs as soon as this initialization succeeded.
	c.updateVpcFloatingIPQueue.Forget(key)
	c.updateVpcDnatQueue.Forget(key)
	c.updateVpcSnatQueue.Forget(key)
	c.updateVpcSubnetQueue.Forget(key)
	c.updateVpcEipQueue.Forget(key)

	c.updateVpcFloatingIPQueue.Add(key)
	c.updateVpcDnatQueue.Add(key)
	c.updateVpcSnatQueue.Add(key)
	c.updateVpcSubnetQueue.Add(key)
	c.updateVpcEipQueue.Add(key)
}

// natGwInitTargets returns the gateway Pods the init command can be run on. A Pod that is
// terminating is excluded: its replacement takes over the same address, and the gateway is
// not initialized until that replacement has been configured.
func natGwInitTargets(pods []*corev1.Pod) []*corev1.Pod {
	targets := make([]*corev1.Pod, 0, len(pods))
	for _, pod := range pods {
		if pod.DeletionTimestamp != nil {
			continue
		}
		targets = append(targets, pod)
	}
	return targets
}

// natGwInitPending reports whether the init handler has to come back later because the
// gateway still exists but has no Pod to run the init command on. The terminating Pod is
// gone before its replacement is visible, so this gap is expected.
func natGwInitPending(gw *kubeovnv1.VpcNatGateway, targets []*corev1.Pod) bool {
	return len(targets) == 0 && gw.DeletionTimestamp.IsZero()
}

// natGwPodInstanceToken identifies the running vpc-nat-gw container instance of one Pod. A
// recreated Pod has a new UID and a restarted container a new ContainerID, and both lose the
// state the init command writes, so the token covers both. An empty token means the container
// is not running and the Pod cannot be initialized right now.
func natGwPodInstanceToken(pod *corev1.Pod) string {
	if pod.Status.Phase != corev1.PodRunning || pod.DeletionTimestamp != nil {
		return ""
	}
	for _, status := range pod.Status.ContainerStatuses {
		if status.Name == "vpc-nat-gw" && status.State.Running != nil && status.ContainerID != "" {
			return fmt.Sprintf("%x", sha256.Sum256([]byte(string(pod.UID)+"="+status.ContainerID)))
		}
	}
	return ""
}

// claimAndRestoreVpcNatGwQoS publishes the qos claim of the gateway and then re-applies its
// policy on a (re)created gateway pod, so the policy cannot be released between the two: the
// claim is written first and the rules follow.
func (c *Controller) claimAndRestoreVpcNatGwQoS(gw *kubeovnv1.VpcNatGateway) error {
	if err := c.updateCrdNatGwLabels(gw.Name, gw.Spec.QoSPolicy); err != nil {
		return fmt.Errorf("failed to update nat gw %s: %w", gw.Name, err)
	}
	return c.restoreVpcNatGwQoS(gw)
}

// restoreVpcNatGwQoS re-applies the gateway policy on a (re)created gateway pod.
// EIP policies are not part of this restore: they own a per-EIP redo credential
// (handleUpdateVpcEip) and reconcile from their own queue, so one EIP that cannot
// be applied cannot hold up the initialization of its gateway.
func (c *Controller) restoreVpcNatGwQoS(gw *kubeovnv1.VpcNatGateway) error {
	if gw.Spec.QoSPolicy == "" {
		return nil
	}
	return c.withNatGwQoSLock(gw.Name, func() error {
		if err := c.execNatGwQoSLocked(gw, gw.Spec.QoSPolicy, QoSAdd); err != nil {
			return fmt.Errorf("failed to restore QoS for nat gateway %s: %w", gw.Name, err)
		}
		return nil
	})
}

// getReplayNatGw returns the gateway of a queued replay, or nil without an error when the replay
// is obsolete: the gateway is deleted, or the feature is disabled (resyncVpcNatGwConfig queues
// the replays again once it is enabled).
func (c *Controller) getReplayNatGw(key string) (*kubeovnv1.VpcNatGateway, error) {
	gw, err := c.vpcNatGatewayLister.Get(key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil, nil
		}
		klog.Error(err)
		return nil, err
	}
	switch vpcNatEnabled {
	case "true":
		return gw, nil
	case "false":
		klog.Infof("vpc nat gateway is disabled, drop the replay of %s", key)
		return nil, nil
	default:
		return nil, errors.New("iptables nat gw not enable")
	}
}

func (c *Controller) handleUpdateVpcFloatingIP(natGwKey string) error {
	if gw, err := c.getReplayNatGw(natGwKey); gw == nil {
		return err
	}

	c.vpcNatGwKeyMutex.LockKey(natGwKey)
	defer func() { _ = c.vpcNatGwKeyMutex.UnlockKey(natGwKey) }()
	klog.Infof("handle update vpc fip %s", natGwKey)

	redoToken, err := c.natGwRedoToken(natGwKey)
	if err != nil {
		return err
	}

	fips, err := c.iptablesFipsLister.List(labels.SelectorFromSet(labels.Set{util.VpcNatGatewayNameLabel: natGwKey}))
	if err != nil {
		err := fmt.Errorf("failed to get all fips, %w", err)
		klog.Error(err)
		return err
	}

	for _, fip := range fips {
		if fip.Status.Redo != redoToken {
			klog.V(3).Infof("redo fip %s", fip.Name)
			if err = c.redoFip(fip.Name, natGwKey, redoToken); err != nil {
				klog.Errorf("failed to update eip '%s' to re-apply, %v", fip.Spec.EIP, err)
				return err
			}
		}
	}
	return nil
}

func (c *Controller) handleUpdateVpcEip(natGwKey string) error {
	if gw, err := c.getReplayNatGw(natGwKey); gw == nil {
		return err
	}

	c.vpcNatGwKeyMutex.LockKey(natGwKey)
	defer func() { _ = c.vpcNatGwKeyMutex.UnlockKey(natGwKey) }()
	klog.Infof("handle update vpc eip %s", natGwKey)

	redoToken, err := c.natGwRedoToken(natGwKey)
	if err != nil {
		return err
	}
	eips, err := c.iptablesEipsLister.List(labels.Everything())
	if err != nil {
		return fmt.Errorf("failed to get eip list: %w", err)
	}
	for _, eip := range eips {
		if eip.Spec.NatGwDp != natGwKey || !eip.DeletionTimestamp.IsZero() || eip.Status.Redo == redoToken {
			continue
		}
		klog.V(3).Infof("redo eip %s", eip.Name)
		if _, err = c.markGatewayEipNotReady(eip.Name, natGwKey, redoToken); err != nil {
			return fmt.Errorf("failed to update eip %s for re-apply: %w", eip.Name, err)
		}
	}
	return nil
}

func (c *Controller) handleUpdateVpcSnat(natGwKey string) error {
	if gw, err := c.getReplayNatGw(natGwKey); gw == nil {
		return err
	}

	c.vpcNatGwKeyMutex.LockKey(natGwKey)
	defer func() { _ = c.vpcNatGwKeyMutex.UnlockKey(natGwKey) }()
	klog.Infof("handle update vpc snat %s", natGwKey)

	redoToken, err := c.natGwRedoToken(natGwKey)
	if err != nil {
		return err
	}
	snats, err := c.iptablesSnatRulesLister.List(labels.SelectorFromSet(labels.Set{util.VpcNatGatewayNameLabel: natGwKey}))
	if err != nil {
		err = fmt.Errorf("failed to get all snats, %w", err)
		klog.Error(err)
		return err
	}
	for _, snat := range snats {
		if snat.Status.Redo != redoToken {
			klog.V(3).Infof("redo snat %s", snat.Name)
			if err = c.redoSnat(snat.Name, natGwKey, redoToken); err != nil {
				err = fmt.Errorf("failed to update eip '%s' to re-apply, %w", snat.Spec.EIP, err)
				klog.Error(err)
				return err
			}
		}
	}
	return nil
}

func (c *Controller) handleUpdateVpcDnat(natGwKey string) error {
	if gw, err := c.getReplayNatGw(natGwKey); gw == nil {
		return err
	}

	c.vpcNatGwKeyMutex.LockKey(natGwKey)
	defer func() { _ = c.vpcNatGwKeyMutex.UnlockKey(natGwKey) }()
	klog.Infof("handle update vpc dnat %s", natGwKey)

	redoToken, err := c.natGwRedoToken(natGwKey)
	if err != nil {
		return err
	}

	dnats, err := c.iptablesDnatRulesLister.List(labels.SelectorFromSet(labels.Set{util.VpcNatGatewayNameLabel: natGwKey}))
	if err != nil {
		err = fmt.Errorf("failed to get all dnats, %w", err)
		klog.Error(err)
		return err
	}
	for _, dnat := range dnats {
		// Every share object is an accounting record. This includes objects created by the old
		// implementation before the record label existed; the Service reconcile migrates them.
		if dnat.Spec.Type == kubeovnv1.DnatRuleTypeShare {
			continue
		}
		if dnat.Status.Redo != redoToken {
			klog.V(3).Infof("redo dnat %s", dnat.Name)
			if err = c.redoDnat(dnat.Name, natGwKey, redoToken); err != nil {
				err := fmt.Errorf("failed to update dnat '%s' to redo, %w", dnat.Name, err)
				klog.Error(err)
				return err
			}
		}
	}
	// Service records never redo themselves. Reconcile the Services bound to this gateway so the
	// only share-DNAT writer restores the new gateway instance.
	c.enqueueGwNftableLbServicesForNatGw(natGwKey)
	return nil
}

func (c *Controller) getIptablesVersion(pod *corev1.Pod) (version string, err error) {
	operation := getIptablesVersion
	cmd := "bash /kube-ovn/nat-gateway.sh " + operation
	klog.V(3).Info(cmd)
	stdOutput, errOutput, err := util.ExecuteCommandInContainer(c.config.KubeClient, c.config.KubeRestConfig, pod.Namespace, pod.Name, "vpc-nat-gw", []string{"/bin/bash", "-c", cmd}...)
	if err != nil {
		if len(errOutput) > 0 {
			klog.Errorf("failed to ExecuteCommandInContainer, errOutput: %v", errOutput)
		}
		if len(stdOutput) > 0 {
			klog.V(3).Infof("failed to ExecuteCommandInContainer, stdOutput: %v", stdOutput)
		}
		klog.Error(err)
		return "", err
	}

	if len(stdOutput) > 0 {
		klog.V(3).Infof("ExecuteCommandInContainer stdOutput: %v", stdOutput)
	}

	if len(errOutput) > 0 {
		klog.Errorf("failed to ExecuteCommandInContainer errOutput: %v", errOutput)
		return "", err
	}

	versionMatcher := regexp.MustCompile(`v([0-9]+(\.[0-9]+)+)`)
	match := versionMatcher.FindStringSubmatch(stdOutput)
	if match == nil {
		return "", fmt.Errorf("no iptables version found in string: %s", stdOutput)
	}
	return match[1], nil
}

func (c *Controller) handleUpdateNatGwSubnetRoute(natGwKey string) error {
	gw, err := c.getReplayNatGw(natGwKey)
	if gw == nil {
		return err
	}

	c.vpcNatGwKeyMutex.LockKey(natGwKey)
	defer func() { _ = c.vpcNatGwKeyMutex.UnlockKey(natGwKey) }()
	klog.Infof("handle update subnet route for nat gateway %s", natGwKey)

	pods, err := c.getNatGwPods(natGwKey, c.natGwNamespace(gw), false)
	if err != nil {
		err = fmt.Errorf("failed to get nat gw '%s' pods, %w", natGwKey, err)
		klog.Error(err)
		return err
	}
	// Use the first pod to read annotations (they should be consistent across pods)
	pod := pods[0]

	v4InternalGw, _, err := c.GetGwBySubnet(gw.Spec.Subnet)
	if err != nil {
		err = fmt.Errorf("failed to get gw, err: %w", err)
		klog.Error(err)
		return err
	}
	vpc, err := c.vpcsLister.Get(gw.Spec.Vpc)
	if err != nil {
		err = fmt.Errorf("failed to get vpc, err: %w", err)
		klog.Error(err)
		return err
	}

	// update route table
	var newCIDRS, oldCIDRs, toBeDelCIDRs []string
	// Map of subnet provider to CIDRs, used to generate/update runtime Pod annotations
	newProviderCIDRMap := make(map[string][]string)

	if len(vpc.Status.Subnets) > 0 {
		for _, s := range vpc.Status.Subnets {
			subnet, err := c.subnetsLister.Get(s)
			if err != nil {
				err = fmt.Errorf("failed to get subnet, err: %w", err)
				klog.Error(err)
				return err
			}
			if subnet.Spec.Vlan != "" && !subnet.Spec.U2OInterconnection {
				continue
			}
			if !isOvnSubnet(subnet) || !subnet.Status.IsValidated() {
				continue
			}
			if v4Cidr, _ := util.SplitStringIP(subnet.Spec.CIDRBlock); v4Cidr != "" {
				newCIDRS = append(newCIDRS, v4Cidr)
				// Store the provider and CIDR for later use to update runtime Pod annotations
				newProviderCIDRMap[subnet.Spec.Provider] = append(newProviderCIDRMap[subnet.Spec.Provider], v4Cidr)
			}
		}
	}
	// Get all the CIDRs that are already in the runtime Pod annotations
	for annotation, value := range pod.Annotations {
		if strings.Contains(annotation, ".kubernetes.io/vpc_cidrs") {
			var existingCIDR []string
			if err = json.Unmarshal([]byte(value), &existingCIDR); err != nil {
				klog.Error(err)
				return err
			}
			// Defense in depth: validate CIDR format before using in shell commands
			for _, cidr := range existingCIDR {
				if err = util.CheckCidrs(cidr); err != nil {
					klog.Warningf("skipping invalid CIDR %q from annotation %q: %v", cidr, annotation, err)
					continue
				}
				oldCIDRs = append(oldCIDRs, cidr)
			}
		}
	}
	for _, old := range oldCIDRs {
		if !slices.Contains(newCIDRS, old) {
			toBeDelCIDRs = append(toBeDelCIDRs, old)
		}
	}

	if len(newCIDRS) > 0 {
		var rules []string
		for _, cidr := range newCIDRS {
			if !util.CIDRContainIP(cidr, v4InternalGw) {
				rules = append(rules, fmt.Sprintf("%s,%s", cidr, v4InternalGw))
			}
		}
		if len(rules) > 0 {
			for _, p := range pods {
				if err = c.execNatGwRules(p, natGwSubnetRouteAdd, rules); err != nil {
					err = fmt.Errorf("failed to exec nat gateway rule in pod %s/%s, err: %w", p.Namespace, p.Name, err)
					klog.Error(err)
					return err
				}
			}
		}
	}

	if len(toBeDelCIDRs) > 0 {
		for _, cidr := range toBeDelCIDRs {
			for _, p := range pods {
				if err = c.execNatGwRules(p, natGwSubnetRouteDel, []string{cidr}); err != nil {
					err = fmt.Errorf("failed to exec nat gateway rule in pod %s/%s, err: %w", p.Namespace, p.Name, err)
					klog.Error(err)
					return err
				}
			}
		}
	}

	// Generate runtime Pod annotations for vpc_cidrs (one per subnet provider)
	patch := util.KVPatch{}

	// Track existing vpc_cidrs runtime Pod annotations to identify stale ones
	existingProviders := make(map[string]bool)
	for annotation := range pod.Annotations {
		if strings.Contains(annotation, ".kubernetes.io/vpc_cidrs") {
			// Extract provider name from annotation key: <provider>.kubernetes.io/vpc_cidrs
			parts := strings.Split(annotation, ".kubernetes.io/vpc_cidrs")
			if len(parts) == 2 && parts[1] == "" {
				provider := parts[0]
				existingProviders[provider] = true
			}
		}
	}

	// Add/update runtime Pod annotations for current providers
	for provider, cidrs := range newProviderCIDRMap {
		cidrBytes, err := json.Marshal(cidrs)
		if err != nil {
			klog.Errorf("marshal vpc_cidrs annotation failed %v", err)
			return err
		}
		patch[fmt.Sprintf(util.VpcCIDRsAnnotationTemplate, provider)] = string(cidrBytes)
		// Mark this provider as still active
		delete(existingProviders, provider)
	}

	// Remove stale runtime Pod annotations for providers no longer associated with the VPC
	for provider := range existingProviders {
		patch[fmt.Sprintf(util.VpcCIDRsAnnotationTemplate, provider)] = nil
		klog.V(3).Infof("Removing stale vpc_cidrs runtime annotation for provider %s from pod %s/%s", provider, pod.Namespace, pod.Name)
	}

	// Only patch if there are changes to make
	if len(patch) > 0 {
		if err = util.PatchAnnotations(c.config.KubeClient.CoreV1().Pods(pod.Namespace), pod.Name, patch); err != nil {
			err = fmt.Errorf("failed to patch pod %s/%s: %w", pod.Namespace, pod.Name, err)
			klog.Error(err)
			return err
		}
		klog.V(3).Infof("Successfully patched %d vpc_cidrs annotations on pod %s/%s", len(patch), pod.Namespace, pod.Name)
	}

	return nil
}

// natGwPodInited asks the gateway whether this Pod holds the chains the data plane needs. The
// script command's exit status is the answer, so no stderr text is interpreted here.
func (c *Controller) natGwPodInited(pod *corev1.Pod) (bool, error) {
	args := []string{"bash", "/kube-ovn/nat-gateway.sh", "check-inited"}
	_, errOutput, err := util.ExecuteCommandInContainer(c.config.KubeClient, c.config.KubeRestConfig,
		pod.Namespace, pod.Name, "vpc-nat-gw", args...)
	if err != nil {
		return false, fmt.Errorf("pod %s/%s is not initialized: %w: %s", pod.Namespace, pod.Name, err, errOutput)
	}
	return true, nil
}

func (c *Controller) execNatGwRules(pod *corev1.Pod, operation string, rules []string) error {
	if c.natGwExecHook != nil {
		return c.natGwExecHook(pod, operation, rules)
	}
	lockKey := fmt.Sprintf("nat-gw-exec:%s/%s", pod.Namespace, pod.Name)

	c.vpcNatGwExecKeyMutex.LockKey(lockKey)
	defer func() {
		_ = c.vpcNatGwExecKeyMutex.UnlockKey(lockKey)
	}()

	args := append([]string{"bash", "/kube-ovn/nat-gateway.sh", operation}, rules...)
	klog.V(3).Infof("executing NAT gateway command: %s", strings.Join(args, " "))
	stdOutput, errOutput, err := util.ExecuteCommandInContainer(c.config.KubeClient, c.config.KubeRestConfig, pod.Namespace, pod.Name, "vpc-nat-gw", args...)
	if err != nil {
		if len(errOutput) > 0 {
			klog.Errorf("NAT gateway command failed - stderr: %v", errOutput)
		}
		// The data plane just proved that this Pod is not initialized. Let that failure drive
		// convergence instead of relying on a Pod event to re-run the init command.
		// Ask the gateway itself whether it is initialized, through a command whose exit status
		// is the answer: a failing data-plane command only proves that something is wrong, and
		// its stderr is not an interface.
		if inited, checkErr := c.natGwPodInited(pod); checkErr != nil || !inited {
			if isGw, gwName := c.checkIsPodVpcNatGw(pod); isGw {
				klog.Infof("nat gateway %s needs initialization (%v), requeuing it", gwName, checkErr)
				c.initVpcNatGatewayQueue.Add(gwName)
			}
		}
		if len(stdOutput) > 0 {
			klog.Infof("NAT gateway command failed - stdout: %v", stdOutput)
		}
		klog.Errorf("NAT gateway command execution error: %v", err)
		return err
	}

	if len(stdOutput) > 0 {
		klog.V(3).Infof("NAT gateway command succeeded - stdout: %v", stdOutput)
	}

	if len(errOutput) > 0 {
		// The command exited successfully, so its stderr is diagnostic only: the gateway script
		// is responsible for reporting failures through its exit status.
		klog.Warningf("nat gateway %s command wrote to stderr: %v", operation, errOutput)
	}
	return nil
}

// execNatGwRulesInPods runs one gateway script command on every given Pod, trying all of them so
// a failing instance cannot starve the others.
func (c *Controller) execNatGwRulesInPods(pods []*corev1.Pod, operation string, rules []string) error {
	var errs []error
	for _, pod := range pods {
		if err := c.execNatGwRules(pod, operation, rules); err != nil {
			klog.Errorf("failed to run %s in nat gw pod %s/%s, err: %v", operation, pod.Namespace, pod.Name, err)
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// setNatGwAPIAccess modifies StatefulSet Pod template annotations to add an interface with API access to the NAT gateway.
// It attaches the standard externalNetwork to the gateway via a NetworkAttachmentDefinition (NAD) with a provider
// corresponding to one that is configured on a subnet part of the default VPC (the K8S apiserver runs in the default VPC).
func (c *Controller) setNatGwAPIAccess(annotations map[string]string) error {
	// Check the NetworkAttachmentDefinition provider exists, must be user-configured
	if vpcNatAPINadProvider == "" {
		return errors.New("no NetworkAttachmentDefinition provided to access apiserver, check configmap ovn-vpc-nat-config and field 'apiNadProvider'")
	}

	// Subdivide provider so we can infer the name of the NetworkAttachmentDefinition
	providerSplit := strings.Split(vpcNatAPINadProvider, ".")
	if len(providerSplit) != 3 || providerSplit[2] != util.OvnProvider {
		return fmt.Errorf("name of the provider must have syntax 'name.namespace.ovn', got %s", vpcNatAPINadProvider)
	}

	// Extract the name of the provider and its namespace
	name, namespace := providerSplit[0], providerSplit[1]

	// Craft the name of the NAD for the externalNetwork and the apiNetwork
	networkAttachments := []string{fmt.Sprintf("%s/%s", namespace, name)}
	if externalNetworkAttachment, ok := annotations[nadv1.NetworkAttachmentAnnot]; ok {
		networkAttachments = append([]string{externalNetworkAttachment}, networkAttachments...)
	}

	// Attach the NADs to the Pod by adding them to the special annotation
	annotations[nadv1.NetworkAttachmentAnnot] = strings.Join(networkAttachments, ",")

	// Set the network route to the API, so we can reach it
	return c.setNatGwAPIRoute(annotations, namespace, name)
}

// setNatGwAPIRoute modifies StatefulSet Pod template annotations to add routes for reaching the K8S API server.
func (c *Controller) setNatGwAPIRoute(annotations map[string]string, nadNamespace, nadName string) error {
	dst := os.Getenv(util.EnvKubernetesServiceHost)

	protocol := util.CheckProtocol(dst)
	if !strings.ContainsRune(dst, '/') {
		switch protocol {
		case kubeovnv1.ProtocolIPv4:
			dst += "/32"
		case kubeovnv1.ProtocolIPv6:
			dst += "/128"
		}
	}

	// Retrieve every subnet on the cluster
	subnets, err := c.subnetsLister.List(labels.Everything())
	if err != nil {
		return fmt.Errorf("failed to list subnets: %w", err)
	}

	// Retrieve the subnet connected to the NAD, this subnet should be in the VPC of the API
	apiSubnet, err := c.findSubnetByNetworkAttachmentDefinition(nadNamespace, nadName, subnets)
	if err != nil {
		return fmt.Errorf("failed to find api subnet using the nad %s/%s: %w", nadNamespace, nadName, err)
	}

	// Craft the route to reach the API from the subnet we've just retrieved
	for gw := range strings.SplitSeq(apiSubnet.Spec.Gateway, ",") {
		if util.CheckProtocol(gw) == protocol {
			routes := []request.Route{{Destination: dst, Gateway: gw}}
			buf, err := json.Marshal(routes)
			if err != nil {
				return fmt.Errorf("failed to marshal routes %+v: %w", routes, err)
			}

			annotations[fmt.Sprintf(util.RoutesAnnotationTemplate, vpcNatAPINadProvider)] = string(buf)
			break
		}
	}

	return nil
}

func (c *Controller) GetSubnetProvider(subnetName string) (string, error) {
	subnet, err := c.subnetsLister.Get(subnetName)
	if err != nil {
		return "", fmt.Errorf("failed to get subnet %s: %w", subnetName, err)
	}

	// Make sure the subnet is an OVN subnet
	if !isOvnSubnet(subnet) {
		return "", fmt.Errorf("subnet %s is not an OVN subnet", subnetName)
	}
	return subnet.Spec.Provider, nil
}

// enableNatGwExternalLayer2Forward lets an underlay NAT gateway receive
// broadcast ARP/ND requests for EIPs on its external interface. OVN forwards
// these requests through MC_UNKNOWN when broadcast flooding is disabled, so
// the external logical switch port must opt in to that multicast group.
func enableNatGwExternalLayer2Forward(annotations map[string]string, subnet *kubeovnv1.Subnet) {
	if subnet.Spec.Vlan == "" {
		return
	}

	provider := subnet.Spec.Provider
	if provider == "" {
		provider = util.OvnProvider
	}
	annotations[fmt.Sprintf(util.Layer2ForwardAnnotationTemplate, provider)] = "true"
}

// generateNatGwRoutes generates route annotations for NAT gateway pods using util.NewPodRoutes().
// This ensures routes are added to reach the VPC BFD port for BFD session establishment,
// along with routes to service CIDRs, VPC subnets, and custom user routes.
func (c *Controller) generateNatGwRoutes(
	gw *kubeovnv1.VpcNatGateway,
	bfdIP string,
	eth0SubnetProvider string,
	eth0V4Gateway, eth0V6Gateway string,
	net1SubnetProvider string,
	net1V4Gateway, net1V6Gateway string,
) (map[string]string, error) {
	routes := util.NewPodRoutes()

	// Add routes for the VPC BFD Port so the gateway can establish BFD sessions with it
	if bfdIP != "" {
		bfdIPv4, bfdIPv6 := util.SplitStringIP(bfdIP)
		routes.Add(eth0SubnetProvider, bfdIPv4, eth0V4Gateway)
		routes.Add(eth0SubnetProvider, bfdIPv6, eth0V6Gateway)
	}

	v4ClusterIPRanges := c.serviceCIDRStore.V4CIDRs()
	for _, cidr := range v4ClusterIPRanges {
		routes.Add(eth0SubnetProvider, cidr, eth0V4Gateway)
	}

	v6ClusterIPRanges := c.serviceCIDRStore.V6CIDRs()
	for _, cidr := range v6ClusterIPRanges {
		routes.Add(eth0SubnetProvider, cidr, eth0V6Gateway)
	}

	// Add routes to reach all subnets in the same VPC (might be unnecessary now as they're loaded dynamically)
	subnets, err := c.subnetsLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list subnets: %v", err)
		return nil, err
	}

	for _, subnet := range subnets {
		if subnet.Spec.Vpc != gw.Spec.Vpc || subnet.Name == gw.Spec.Subnet ||
			!isOvnSubnet(subnet) || !subnet.Status.IsValidated() ||
			(subnet.Spec.Vlan != "" && !subnet.Spec.U2OInterconnection) {
			continue
		}
		cidrV4, cidrV6 := util.SplitStringIP(subnet.Spec.CIDRBlock)
		routes.Add(eth0SubnetProvider, cidrV4, eth0V4Gateway)
		routes.Add(eth0SubnetProvider, cidrV6, eth0V6Gateway)
	}

	// Add custom user-specified routes
	for _, route := range gw.Spec.Routes {
		nexthop := route.NextHopIP
		if nexthop == "gateway" {
			if util.CheckProtocol(route.CIDR) == kubeovnv1.ProtocolIPv4 {
				nexthop = eth0V4Gateway
			} else {
				nexthop = eth0V6Gateway
			}
		}
		routes.Add(eth0SubnetProvider, route.CIDR, nexthop)
	}

	// Add default routes to the external network
	routes.Add(net1SubnetProvider, "0.0.0.0/0", net1V4Gateway)
	routes.Add(net1SubnetProvider, "::/0", net1V6Gateway)

	// Convert routes to annotations
	annotations, err := routes.ToAnnotations()
	if err != nil {
		klog.Error(err)
		return nil, err
	}

	return annotations, nil
}

func (c *Controller) genNatGwStatefulSet(gw *kubeovnv1.VpcNatGateway) (*v1.StatefulSet, error) {
	externalNadNamespace, externalNadName, err := c.getExternalSubnetNad(gw)
	if err != nil {
		klog.Errorf("failed to get gw external subnet nad: %v", err)
		return nil, err
	}

	eth0SubnetProvider, err := c.GetSubnetProvider(gw.Spec.Subnet)
	if err != nil {
		klog.Errorf("failed to get gw eth0 valid subnet provider: %v", err)
		return nil, err
	}

	// Get additional networks specified by user in VpcNatGateway CR metadata.annotations (for secondary CNI mode)
	// TODO: the EnableNonPrimaryCNI check may not be necessary, as additional NADs could also
	// be useful in primary CNI mode. Consider removing this condition in the future.
	var additionalNetworks string
	if c.config.EnableNonPrimaryCNI && gw.Annotations != nil {
		additionalNetworks = gw.Annotations[nadv1.NetworkAttachmentAnnot]
	}

	// Generate StatefulSet Pod template annotations.
	// User-defined annotations (gw.Spec.Annotations) are used as base, system annotations are set on top.
	templateAnnotations, err := util.GenNatGwPodAnnotations(gw.Spec.Annotations, gw, externalNadNamespace, externalNadName, eth0SubnetProvider, additionalNetworks, c.config.EnableNonPrimaryCNI)
	if err != nil {
		klog.Errorf("vpc nat gateway annotation generation failed: %s", err.Error())
		return nil, err
	}

	klog.V(3).Infof("%s templateAnnotations:%v", gw.Name, templateAnnotations)

	// Add an interface that can reach the API server, we need access to it to probe Kube-OVN resources
	if gw.Spec.BgpSpeaker.Enabled {
		if err := c.setNatGwAPIAccess(templateAnnotations); err != nil {
			klog.Errorf("couldn't add an API interface to the NAT gateway: %v", err)
			return nil, err
		}
	}

	// Retrieve the gateways of the subnet sitting behind the NAT gateway
	eth0V4Gateway, eth0V6Gateway, err := c.GetGwBySubnet(gw.Spec.Subnet)
	if err != nil {
		klog.Errorf("failed to get gateway ips for subnet %s: %v", gw.Spec.Subnet, err)
		return nil, err
	}

	// Get the external subnet for default routes
	net1Subnet, err := c.subnetsLister.Get(util.GetNatGwExternalNetwork(gw.Spec.ExternalSubnets))
	if err != nil {
		klog.Error(err)
		return nil, err
	}
	enableNatGwExternalLayer2Forward(templateAnnotations, net1Subnet)

	net1V4Gateway, net1V6Gateway := util.SplitStringIP(net1Subnet.Spec.Gateway)

	// Generate route annotations using the new helper function
	routeAnnotations, err := c.generateNatGwRoutes(
		gw,
		"",
		eth0SubnetProvider,
		eth0V4Gateway, eth0V6Gateway,
		net1Subnet.Spec.Provider,
		net1V4Gateway, net1V6Gateway,
	)
	if err != nil {
		klog.Error(err)
		return nil, err
	}

	// Merge route annotations into template annotations
	maps.Copy(templateAnnotations, routeAnnotations)

	// Handle NoDefaultEIP case
	if gw.Spec.NoDefaultEIP {
		klog.Infof("skipping IP allocation for NAT gateway %s (NoDefaultEIP enabled)", gw.Name)
		templateAnnotations[fmt.Sprintf(util.AllocatedAnnotationTemplate, net1Subnet.Spec.Provider)] = "true"
		// Remove default route annotations for external network when NoDefaultEIP is set
		delete(templateAnnotations, fmt.Sprintf(util.RoutesAnnotationTemplate, net1Subnet.Spec.Provider))
	}

	selectors := util.GenNatGwSelectors(gw.Spec.Selector)
	klog.V(3).Infof("prepare for vpc nat gateway pod, node selector: %v", selectors)

	labels := util.GenNatGwLabels(gw.Name)

	sts := &v1.StatefulSet{
		Name:      util.GenNatGwName(gw.Name),
		Namespace: c.natGwNamespace(gw),
		Labels:    labels,
		Spec: v1.StatefulSetSpec{
			Replicas: new(int32(1)),
			Selector: &metav1.LabelSelector{
				MatchLabels: labels,
			},
			Template: corev1.PodTemplateSpec{
				Labels:      labels,
				Annotations: templateAnnotations,
				Spec: corev1.PodSpec{
					TerminationGracePeriodSeconds: new(int64(0)),
					ImagePullSecrets:              util.GetImagePullSecrets(vpcNatImagePullSecret),
					Containers: []corev1.Container{
						{
							Name:    "vpc-nat-gw",
							Image:   vpcNatImage,
							Command: []string{"sleep", "infinity"},
							Lifecycle: &corev1.Lifecycle{
								PostStart: &corev1.LifecycleHandler{
									Exec: &corev1.ExecAction{
										Command: []string{"sh", "-c", "sysctl -w net.ipv4.ip_forward=1"},
									},
								},
							},
							ImagePullPolicy: corev1.PullIfNotPresent,
							Env: []corev1.EnvVar{
								{
									Name:  "GATEWAY_V4",
									Value: net1V4Gateway,
								},
								{
									Name:  "GATEWAY_V6",
									Value: net1V6Gateway,
								},
							},
							SecurityContext: &corev1.SecurityContext{
								Privileged:               new(true),
								AllowPrivilegeEscalation: new(true),
							},
						},
					},
					NodeSelector: selectors,
					Tolerations:  gw.Spec.Tolerations,
					Affinity:     &gw.Spec.Affinity,
				},
			},
			UpdateStrategy: v1.StatefulSetUpdateStrategy{
				Type: v1.RollingUpdateStatefulSetStrategyType,
			},
		},
	}

	// BGP speaker is enabled on this instance, add a BGP speaker to the statefulset
	if gw.Spec.BgpSpeaker.Enabled {
		// We need to connect to the K8S API to make the BGP speaker work, this implies a ServiceAccount
		sts.Spec.Template.Spec.ServiceAccountName = "vpc-nat-gw"
		sts.Spec.Template.Spec.AutomountServiceAccountToken = new(true)

		// Craft a BGP speaker container to add to our statefulset
		bgpSpeakerContainer, err := util.GenNatGwBgpSpeakerContainer(gw.Spec.BgpSpeaker, vpcNatGwBgpSpeakerImage, gw.Name)
		if err != nil {
			klog.Errorf("failed to create a BGP speaker container for gateway %s: %v", gw.Name, err)
			return nil, err
		}

		// Add our container to the list of containers in the statefulset
		sts.Spec.Template.Spec.Containers = append(sts.Spec.Template.Spec.Containers, *bgpSpeakerContainer)
	}

	// Set owner reference so that the workload will be deleted automatically when the VPC NAT gateway is deleted
	if err := util.SetControllerReference(gw, sts); err != nil {
		return nil, err
	}

	return sts, nil
}

// genNatGwDeployment generates a Deployment for HA mode NAT gateway (replicas > 1).
// It reuses most of the logic from genNatGwStatefulSet but creates a Deployment instead.
func (c *Controller) genNatGwDeployment(gw *kubeovnv1.VpcNatGateway) (*v1.Deployment, error) {
	syncEnabled := util.IsNatGwConntrackSyncEnabled(gw)
	var syncChannel gatewayConntrackChannel
	if syncEnabled {
		syncChannel = gatewayConntrackChannel{gw.Spec.Subnet, util.NatGwConntrackSyncGroup(gw), util.NatGwConntrackSyncPort(gw)}
		if err := c.validateGatewayConntrackChannel(syncChannel, gw); err != nil {
			return nil, err
		}
	}

	// Reuse all the annotation and routing logic from StatefulSet generation
	externalNadNamespace, externalNadName, err := c.getExternalSubnetNad(gw)
	if err != nil {
		klog.Errorf("failed to get gw external subnet nad: %v", err)
		return nil, err
	}

	eth0SubnetProvider, err := c.GetSubnetProvider(gw.Spec.Subnet)
	if err != nil {
		klog.Errorf("failed to get gw eth0 valid subnet provider: %v", err)
		return nil, err
	}

	var additionalNetworks string
	if c.config.EnableNonPrimaryCNI && gw.Annotations != nil {
		additionalNetworks = gw.Annotations[nadv1.NetworkAttachmentAnnot]
	}

	templateAnnotations, err := util.GenNatGwPodAnnotations(gw.Spec.Annotations, gw, externalNadNamespace, externalNadName, eth0SubnetProvider, additionalNetworks, c.config.EnableNonPrimaryCNI)
	if err != nil {
		klog.Errorf("vpc nat gateway annotation generation failed: %s", err.Error())
		return nil, err
	}

	// Get VPC and BFD port information for BFD session support
	vpc, err := c.vpcsLister.Get(gw.Spec.Vpc)
	if err != nil {
		klog.Errorf("failed to get vpc %s: %v", gw.Spec.Vpc, err)
		return nil, err
	}

	var bfdIP string
	if gw.Spec.BFD.Enabled {
		bfdIP = vpc.Status.BFDPort.IP
	}

	if gw.Spec.BgpSpeaker.Enabled {
		if err := c.setNatGwAPIAccess(templateAnnotations); err != nil {
			klog.Errorf("couldn't add an API interface to the NAT gateway: %v", err)
			return nil, err
		}
	}

	eth0V4Gateway, eth0V6Gateway, err := c.GetGwBySubnet(gw.Spec.Subnet)
	if err != nil {
		klog.Errorf("failed to get gateway ips for subnet %s: %v", gw.Spec.Subnet, err)
		return nil, err
	}

	// Get the external subnet for default routes
	net1Subnet, err := c.subnetsLister.Get(util.GetNatGwExternalNetwork(gw.Spec.ExternalSubnets))
	if err != nil {
		klog.Error(err)
		return nil, err
	}
	enableNatGwExternalLayer2Forward(templateAnnotations, net1Subnet)

	net1V4Gateway, net1V6Gateway := util.SplitStringIP(net1Subnet.Spec.Gateway)

	routeAnnotations, err := c.generateNatGwRoutes(
		gw,
		bfdIP,
		eth0SubnetProvider,
		eth0V4Gateway, eth0V6Gateway,
		net1Subnet.Spec.Provider,
		net1V4Gateway, net1V6Gateway,
	)
	if err != nil {
		klog.Error(err)
		return nil, err
	}

	// Merge route annotations into template annotations
	maps.Copy(templateAnnotations, routeAnnotations)

	// Handle NoDefaultEIP case
	if gw.Spec.NoDefaultEIP {
		klog.Infof("skipping IP allocation for NAT gateway %s (NoDefaultEIP enabled)", gw.Name)
		templateAnnotations[fmt.Sprintf(util.AllocatedAnnotationTemplate, net1Subnet.Spec.Provider)] = "true"
		// Remove default route annotations for external network when NoDefaultEIP is set
		delete(templateAnnotations, fmt.Sprintf(util.RoutesAnnotationTemplate, net1Subnet.Spec.Provider))
	}

	selectors := util.GenNatGwSelectors(gw.Spec.Selector)
	klog.V(3).Infof("prepare for vpc nat gateway pod, node selector: %v", selectors)

	labels := util.GenNatGwLabels(gw.Name)
	replicas := getNatGwReplicas(gw)

	// Create Deployment with HA configuration
	deploy := &v1.Deployment{
		Name:      util.GenNatGwName(gw.Name),
		Namespace: c.natGwNamespace(gw),
		Labels:    labels,
		Spec: v1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{
				MatchLabels: labels,
			},
			Strategy: genGatewayDeploymentStrategy(),
			Template: corev1.PodTemplateSpec{
				Labels:      labels,
				Annotations: templateAnnotations,
				Spec: corev1.PodSpec{
					TerminationGracePeriodSeconds: new(int64(0)),
					ImagePullSecrets:              util.GetImagePullSecrets(vpcNatImagePullSecret),
					Containers: []corev1.Container{
						{
							Name:    "vpc-nat-gw",
							Image:   vpcNatImage,
							Command: []string{"sleep", "infinity"},
							Lifecycle: &corev1.Lifecycle{
								PostStart: &corev1.LifecycleHandler{
									Exec: &corev1.ExecAction{
										Command: []string{"sh", "-c", "sysctl -w net.ipv4.ip_forward=1"},
									},
								},
							},
							ImagePullPolicy: corev1.PullIfNotPresent,
							Env: []corev1.EnvVar{
								{
									Name:  "GATEWAY_V4",
									Value: net1V4Gateway,
								},
								{
									Name:  "GATEWAY_V6",
									Value: net1V6Gateway,
								},
							},
							SecurityContext: &corev1.SecurityContext{
								Privileged:               new(true),
								AllowPrivilegeEscalation: new(true),
							},
						},
					},
					Volumes: []corev1.Volume{{
						Name:     "usr-local-sbin",
						EmptyDir: &corev1.EmptyDirVolumeSource{},
					}},
					NodeSelector: selectors,
					Tolerations:  gw.Spec.Tolerations,
					// Merge pod anti-affinity for HA with user-specified affinity
					Affinity: mergeGatewayAffinity(
						genGatewayPodAntiAffinity(labels, kubeovnv1.PodAntiAffinityRequired),
						&gw.Spec.Affinity,
					),
				},
			},
		},
	}

	// Set owner reference so that the workload will be deleted automatically when the VPC NAT gateway is deleted
	if err = util.SetControllerReference(gw, deploy); err != nil {
		return nil, err
	}

	// Run BFD in the gateway container to establish BFD session(s) with the VPC BFD LRP
	// Use the main kube-ovn image which contains bfdd binaries (vpc-nat-gateway image doesn't have them)
	if gw.Spec.BFD.Enabled {
		bfdContainer := genGatewayBFDDContainer(c.config.Image, bfdIP, gw.Spec.BFD.MinTX, gw.Spec.BFD.MinRX, gw.Spec.BFD.Multiplier)
		deploy.Spec.Template.Spec.Containers = append(deploy.Spec.Template.Spec.Containers, bfdContainer)
	}

	// Synchronize the conntrack entries between the replicas so that a flow NATed by one of them
	// can be translated back by any other one. Unlike bfdd, conntrackd ships in the NAT gateway
	// image, so the sidecar runs from the same image as the gateway container.
	if syncEnabled {
		syncChannel.markDeployment(deploy, gw)
		deploy.Spec.Template.Spec.Containers = append(deploy.Spec.Template.Spec.Containers,
			genGatewayConntrackdContainer(vpcNatImage, syncChannel.group, syncChannel.port))
	}

	// BGP speaker is enabled on this instance
	if gw.Spec.BgpSpeaker.Enabled {
		deploy.Spec.Template.Spec.ServiceAccountName = "vpc-nat-gw"
		deploy.Spec.Template.Spec.AutomountServiceAccountToken = new(true)

		bgpSpeakerContainer, err := util.GenNatGwBgpSpeakerContainer(gw.Spec.BgpSpeaker, vpcNatGwBgpSpeakerImage, gw.Name)
		if err != nil {
			klog.Errorf("failed to create a BGP speaker container for gateway %s: %v", gw.Name, err)
			return nil, err
		}

		deploy.Spec.Template.Spec.Containers = append(deploy.Spec.Template.Spec.Containers, *bgpSpeakerContainer)
	}

	// Generate hash for the workload to determine whether to update the existing workload or not
	// Only take the specs to prevent reloading the deployments for annotations/labels/status updates
	hash, err := util.Sha256HashObject(deploy.Spec)
	if err != nil {
		klog.Errorf("failed to hash generated deployment %s/%s: %v", deploy.Namespace, deploy.Name, err)
		return nil, err
	}

	if deploy.Annotations == nil {
		deploy.Annotations = make(map[string]string)
	}
	deploy.Annotations[util.GenerateHashAnnotation] = hash[:12]

	return deploy, nil
}

// getExternalSubnetNad returns the namespace and name of the NetworkAttachmentDefinition associated with
// an external network attached to a NAT gateway
func (c *Controller) getExternalSubnetNad(gw *kubeovnv1.VpcNatGateway) (string, string, error) {
	externalNadNamespace := c.config.PodNamespace
	// GetNatGwExternalNetwork returns the subnet name from ExternalSubnets, or "ovn-vpc-external-network" if empty
	externalSubnetName := util.GetNatGwExternalNetwork(gw.Spec.ExternalSubnets)

	externalSubnet, err := c.subnetsLister.Get(externalSubnetName)
	if err != nil {
		err = fmt.Errorf("failed to get external subnet %s for NAT gateway %s: %w", externalSubnetName, gw.Name, err)
		klog.Error(err)
		return "", "", err
	}

	// Try to parse NAD info from subnet's provider
	if name, namespace, ok := util.GetNadBySubnetProvider(externalSubnet.Spec.Provider); ok {
		return namespace, name, nil
	}

	// Provider cannot be parsed to NAD info (e.g., provider is "ovn" or empty)
	// Fall back to default NAD name which is the same as subnet name for external subnets
	klog.Warningf("subnet %s provider %q cannot be parsed to NAD info, using default NAD %s/%s",
		externalSubnetName, externalSubnet.Spec.Provider, externalNadNamespace, externalSubnetName)
	return externalNadNamespace, externalSubnetName, nil
}

func (c *Controller) cleanUpVpcNatGw() error {
	gws, err := c.vpcNatGatewayLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to get vpc nat gateway, %v", err)
		return err
	}
	for _, gw := range gws {
		natGwNs := gw.Spec.Namespace
		if natGwNs == "" {
			natGwNs = c.config.PodNamespace
		}
		c.delVpcNatGatewayQueue.Add(natGwNs + "/" + gw.Name)
	}
	return nil
}

// getNatGwPods returns the Pods a rule of the gateway has to be applied to: its running
// instances, or every Pod when allPods is set.
//
// The Pods are read live, see listNatGwPodsByName: the redo tokens that decide whether a rule
// still has to be re-applied are computed from live Pods (natGwRedoToken), so applying the rules
// to the informer cache can leave an instance the token already claims as configured without its
// rules, and no later event re-applies them.
func (c *Controller) getNatGwPods(name, namespace string, allPods bool) ([]*corev1.Pod, error) {
	pods, err := c.listNatGwPodsByName(name, namespace)
	if err != nil {
		klog.Error(err)
		return nil, err
	}

	activePods := make([]*corev1.Pod, 0, len(pods))
	for _, pod := range pods {
		if allPods || (pod.Status.Phase == corev1.PodRunning && pod.DeletionTimestamp == nil) {
			activePods = append(activePods, pod)
		}
	}

	if len(activePods) == 0 {
		time.Sleep(5 * time.Second)
		return nil, errors.New("no active pod now")
	}

	return activePods, nil
}

// natGwRedoToken identifies the running gateway container instances without
// relying on clocks. Pod UID changes on recreation and ContainerID changes on
// an in-place container restart.
//
// A Pod whose container is not running yet carries no instance to identify and is
// skipped: it cannot be configured either, and the Pod update that starts its
// container adds the instance to the token, which triggers the redo again.
func (c *Controller) natGwRedoToken(key string) (string, error) {
	gw, err := c.vpcNatGatewayLister.Get(key)
	if err != nil {
		return "", err
	}
	pods, err := c.listNatGwPods(gw)
	if err != nil {
		return "", err
	}
	instances := make([]string, 0, len(pods))
	for _, pod := range pods {
		if pod.Status.Phase != corev1.PodRunning || pod.DeletionTimestamp != nil {
			continue
		}
		var containerID string
		for _, status := range pod.Status.ContainerStatuses {
			if status.Name == "vpc-nat-gw" && status.State.Running != nil {
				containerID = status.ContainerID
				break
			}
		}
		if containerID == "" {
			klog.V(3).Infof("nat gateway pod %s/%s container is not running, skipping it", pod.Namespace, pod.Name)
			continue
		}
		instances = append(instances, string(pod.UID)+"="+containerID)
	}
	if len(instances) == 0 {
		return "", fmt.Errorf("nat gateway %s has no running pod", key)
	}
	slices.Sort(instances)
	return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(instances, ",")))), nil
}

// updateCrdNatGwLabels records the subnet, vpc and qos references of the gateway, including the
// UID claim of the policy generation it uses (ovn.kubernetes.io/qos_uid). A caller that applies
// the rules of a policy must write the claim before those rules can reach the data plane, and a
// caller that drops the reference must do so only after the rules are gone.
func (c *Controller) updateCrdNatGwLabels(key, qos string) error {
	oriGw, err := c.vpcNatGatewayLister.Get(key)
	if err != nil {
		errMsg := fmt.Errorf("failed to get vpc nat gw '%s', %w", key, err)
		klog.Error(errMsg)
		return errMsg
	}
	qosUID := ""
	if qos != "" {
		policy, err := c.qosPoliciesLister.Get(qos)
		switch {
		case err != nil && oriGw.DeletionTimestamp.IsZero():
			return fmt.Errorf("failed to get qos policy %s: %w", qos, err)
		case err != nil:
			qosUID = oriGw.Labels[util.QoSPolicyUIDLabel]
		case !policy.DeletionTimestamp.IsZero() && oriGw.DeletionTimestamp.IsZero() && oriGw.Labels[util.QoSLabel] != qos:
			return fmt.Errorf("qos policy %s is terminating", qos)
		default:
			qosUID = string(policy.UID)
		}
	}

	var needUpdateLabel bool
	var op string

	// Create a new labels map to avoid modifying the informer cache
	labels := make(map[string]string, len(oriGw.Labels)+3)
	maps.Copy(labels, oriGw.Labels)

	// vpc nat gw label may lost
	if len(oriGw.Labels) == 0 {
		op = "add"
		labels[util.SubnetNameLabel] = oriGw.Spec.Subnet
		labels[util.VpcNameLabel] = oriGw.Spec.Vpc
		labels[util.QoSLabel] = qos
		labels[util.QoSPolicyUIDLabel] = qosUID
		needUpdateLabel = true
	} else {
		if oriGw.Labels[util.SubnetNameLabel] != oriGw.Spec.Subnet {
			op = "replace"
			labels[util.SubnetNameLabel] = oriGw.Spec.Subnet
			needUpdateLabel = true
		}
		if oriGw.Labels[util.VpcNameLabel] != oriGw.Spec.Vpc {
			op = "replace"
			labels[util.VpcNameLabel] = oriGw.Spec.Vpc
			needUpdateLabel = true
		}
		if oriGw.Labels[util.QoSLabel] != qos || oriGw.Labels[util.QoSPolicyUIDLabel] != qosUID {
			op = "replace"
			labels[util.QoSLabel] = qos
			labels[util.QoSPolicyUIDLabel] = qosUID
			needUpdateLabel = true
		}
	}
	if needUpdateLabel {
		patchPayloadTemplate := `[{ "op": "%s", "path": "/metadata/labels", "value": %s }]`
		raw, _ := json.Marshal(labels)
		patchPayload := fmt.Sprintf(patchPayloadTemplate, op, raw)
		if _, err := c.config.KubeOvnClient.KubeovnV1().VpcNatGateways().Patch(context.Background(), oriGw.Name, types.JSONPatchType,
			[]byte(patchPayload), metav1.PatchOptions{}); err != nil {
			klog.Errorf("failed to patch vpc nat gw %s: %v", oriGw.Name, err)
			return err
		}
	}
	return nil
}

func (c *Controller) patchNatGwQoSStatus(key, qos string) error {
	// add qos label to vpc nat gw
	var changed bool
	oriGw, err := c.vpcNatGatewayLister.Get(key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Errorf("failed to get vpc nat gw %s, %v", key, err)
		return err
	}
	gw := oriGw.DeepCopy()

	// update status.qosPolicy
	if gw.Status.QoSPolicy != qos {
		gw.Status.QoSPolicy = qos
		changed = true
	}

	if changed {
		bytes, err := gw.Status.Bytes()
		if err != nil {
			klog.Errorf("failed to marshal vpc nat gw %s status, %v", gw.Name, err)
			return err
		}
		if _, err = c.config.KubeOvnClient.KubeovnV1().VpcNatGateways().Patch(context.Background(), gw.Name, types.MergePatchType,
			bytes, metav1.PatchOptions{}, "status"); err != nil {
			if k8serrors.IsNotFound(err) {
				return nil
			}
			klog.Errorf("failed to patch gw %s, %v", gw.Name, err)
			return err
		}
	}
	return nil
}

// selectNatGwLanIP picks the address matching the subnet protocol from a
// comma-separated dual-stack annotation value.
func selectNatGwLanIP(ip, protocol string) string {
	v4IP, v6IP := util.SplitStringIP(ip)
	switch protocol {
	case kubeovnv1.ProtocolIPv6:
		return v6IP
	case kubeovnv1.ProtocolDual:
		if v4IP != "" {
			return v4IP
		}
		return v6IP
	default:
		return v4IP
	}
}

// listNatGwPodsByName reads the gateway Pods straight from the API server.
//
// This must not be replaced by podsLister: the gateway is reconciled on workload
// events, and the workload controller writes its status only after the Pod change is
// durable, so a live read is guaranteed to observe that Pod. The Pod informer is fed
// by a different watch and may still lag behind the workload event, which would make
// the gateway observe a stale state that no later event would ever reconcile.
// TODO: If production API server metrics show material LIST pressure, filter status-only
// gateway updates and skip repeated init status sync after a non-HA LAN IP is persisted.
func (c *Controller) listNatGwPodsByName(name, namespace string) ([]*corev1.Pod, error) {
	selector := labels.Set{"app": util.GenNatGwName(name), util.VpcNatGatewayLabel: "true"}.String()
	podList, err := c.config.KubeClient.CoreV1().Pods(namespace).List(context.Background(),
		metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return nil, fmt.Errorf("failed to list pods of vpc nat gateway %s: %w", name, err)
	}
	pods := make([]*corev1.Pod, 0, len(podList.Items))
	for i := range podList.Items {
		pods = append(pods, &podList.Items[i])
	}
	return pods, nil
}

func (c *Controller) listNatGwPods(gw *kubeovnv1.VpcNatGateway) ([]*corev1.Pod, error) {
	return c.listNatGwPodsByName(gw.Name, c.natGwNamespace(gw))
}

// getNatGwObservedLanIPs returns the LAN IPs observed on the gateway Pods owned by gw,
// whatever their phase: an address is annotated on the Pod as soon as it is allocated.
func (c *Controller) getNatGwObservedLanIPs(gw *kubeovnv1.VpcNatGateway, pods []*corev1.Pod) ([]string, error) {
	subnet, err := c.subnetsLister.Get(gw.Spec.Subnet)
	if err != nil {
		return nil, fmt.Errorf("failed to get subnet %s: %w", gw.Spec.Subnet, err)
	}
	ipAnnotation := natGwLanIPAnnotationKey(subnet)

	lanIPSet := set.Of[string]()
	// A Pod carries its address annotation as soon as the address is allocated, which is well
	// before it runs, so the observation is not gated on the Pod phase: waiting for Running
	// would delay pinning the address for as long as scheduling and startup take. Terminating
	// Pods are skipped because their address is about to be handed to the replacement Pod.
	// The address of a non-HA gateway ends up in the immutable spec.lanIp, so its Pod has to
	// be attributed through the owner chain. HA replicas only feed status.lanIp, for which the
	// label selector above is as precise as the one getNatGwNextHops already relies on.
	strictOwnership := !util.IsNatGwHAMode(gw)
	for _, pod := range pods {
		if pod.DeletionTimestamp != nil {
			continue
		}
		if strictOwnership {
			owner, err := c.vpcNatGatewayStatefulSetOwner(pod)
			if err != nil {
				// A missing owner is a transient informer-cache miss: retry instead of publishing an
				// observation that silently omits this Pod, which would skip LAN IP persistence and init.
				if k8serrors.IsNotFound(err) {
					return nil, fmt.Errorf("failed to resolve owner of nat gateway pod %s/%s: %w", pod.Namespace, pod.Name, err)
				}
				// A structurally foreign Pod (unexpected owner kind, stale UID) never becomes valid,
				// so skip it instead of blocking the gateway forever.
				klog.Warningf("skip nat gateway pod %s/%s: %v", pod.Namespace, pod.Name, err)
				continue
			}
			if owner.Name != gw.Name || (owner.UID != "" && gw.UID != "" && owner.UID != gw.UID) {
				continue
			}
		}
		podLANIP := pod.Annotations[ipAnnotation]
		if !util.IsNatGwHAMode(gw) {
			podLANIP = selectNatGwLanIP(podLANIP, subnet.Spec.Protocol)
		}
		for lanIP := range strings.SplitSeq(podLANIP, ",") {
			if lanIP != "" && net.ParseIP(lanIP) != nil {
				lanIPSet.Insert(lanIP)
			}
		}
	}
	lanIPs := slices.Collect(lanIPSet.All())
	slices.Sort(lanIPs)
	if !util.IsNatGwHAMode(gw) && len(lanIPs) > 1 {
		return nil, fmt.Errorf("non-HA vpc nat gateway %s has multiple observed LAN IPs: %s", gw.Name, strings.Join(lanIPs, ","))
	}
	return lanIPs, nil
}

// persistNatGwLanIP is the declarative half of a gateway's initialization: it pins the
// dynamically allocated address into spec.lanIp once, so that a recreated Pod asks for the
// same address. Unlike the Pod side init it survives Pod recreation, hence it is stored on
// the CR instead of a Pod annotation. An address already present in the spec is left alone:
// the field is immutable, and a mismatch is reported by the caller.
func (c *Controller) persistNatGwLanIP(gw *kubeovnv1.VpcNatGateway, observedLanIP string) error {
	if observedLanIP == "" || util.IsNatGwHAMode(gw) || gw.Spec.LanIP != "" {
		return nil
	}

	patch := []map[string]any{
		{"op": "test", "path": "/spec/lanIp", "value": ""},
		{"op": "test", "path": "/status/lanIp", "value": observedLanIP},
		{"op": "replace", "path": "/spec/lanIp", "value": observedLanIP},
	}
	raw, err := json.Marshal(patch)
	if err != nil {
		return err
	}
	// Use the main resource endpoint intentionally: this atomic patch tests status.lanIp and
	// replaces spec.lanIp. The status subresource cannot update spec.
	if _, err = c.config.KubeOvnClient.KubeovnV1().VpcNatGateways().Patch(context.Background(), gw.Name,
		types.JSONPatchType, raw, metav1.PatchOptions{}); err != nil {
		return fmt.Errorf("failed to persist observed LAN IP %s for vpc nat gateway %s: %w", observedLanIP, gw.Name, err)
	}
	klog.Infof("persisted observed LAN IP %s for vpc nat gateway %s", observedLanIP, gw.Name)
	return nil
}

// natGwConntrackSyncStatus reports the conntrack synchronization settings in use on a NAT gateway
// and whether the conntrackd container is ready on every replica. Synchronization is only
// complete when it is: a replica whose daemon is not running yet keeps its own NAT state.
func natGwConntrackSyncStatus(gw *kubeovnv1.VpcNatGateway, pods []*corev1.Pod) kubeovnv1.VpcNatGatewayConntrackSyncStatus {
	if !util.IsNatGwConntrackSyncEnabled(gw) {
		return kubeovnv1.VpcNatGatewayConntrackSyncStatus{}
	}

	status := kubeovnv1.VpcNatGatewayConntrackSyncStatus{
		Enabled:        true,
		MulticastGroup: util.NatGwConntrackSyncGroup(gw),
		Port:           util.NatGwConntrackSyncPort(gw),
		Ready:          len(pods) == int(getNatGwReplicas(gw)),
	}
	for _, pod := range pods {
		if !gatewayContainerReady(pod, gatewayConntrackdContainerName) {
			status.Ready = false
			break
		}
	}
	return status
}

// patchNatGwStatus publishes the observed gateway state and pins a dynamically allocated
// address into spec.lanIp. pods must be the freshly read gateway Pods, see listNatGwPods.
func (c *Controller) patchNatGwStatus(oriGw *kubeovnv1.VpcNatGateway, pods []*corev1.Pod) error {
	var changed bool
	gw := oriGw.DeepCopy()

	if !slices.Equal(gw.Spec.ExternalSubnets, gw.Status.ExternalSubnets) {
		gw.Status.ExternalSubnets = gw.Spec.ExternalSubnets
		changed = true
	}
	if !slices.Equal(gw.Spec.Selector, gw.Status.Selector) {
		gw.Status.Selector = gw.Spec.Selector
		changed = true
	}
	if !reflect.DeepEqual(gw.Spec.Tolerations, gw.Status.Tolerations) {
		gw.Status.Tolerations = gw.Spec.Tolerations
		changed = true
	}
	if !reflect.DeepEqual(gw.Spec.Affinity, gw.Status.Affinity) {
		gw.Status.Affinity = gw.Spec.Affinity
		changed = true
	}
	if !slices.Equal(gw.Spec.InternalSubnets, gw.Status.InternalSubnets) {
		gw.Status.InternalSubnets = gw.Spec.InternalSubnets
		changed = true
	}
	if !slices.Equal(gw.Spec.InternalCIDRs, gw.Status.InternalCIDRs) {
		gw.Status.InternalCIDRs = gw.Spec.InternalCIDRs
		changed = true
	}
	if gw.Status.Replicas != gw.Spec.Replicas {
		gw.Status.Replicas = gw.Spec.Replicas
		changed = true
	}

	lanIPs, err := c.getNatGwObservedLanIPs(gw, pods)
	if err != nil {
		return err
	}
	lanIP := strings.Join(lanIPs, ",")
	if !util.IsNatGwHAMode(gw) && gw.Spec.LanIP != "" && gw.Spec.LanIP != lanIP {
		if lanIP != "" {
			err := fmt.Errorf("observed pod LAN IP %s conflicts with spec.lanIp %s of vpc nat gateway %s", lanIP, gw.Spec.LanIP, gw.Name)
			if c.recorder != nil {
				c.recorder.Eventf(gw, corev1.EventTypeWarning, "VpcNatGatewayLanIPConflict", "%v", err)
			}
			return err
		}
		// No Pod carries an address yet, e.g. while it is being recreated. Keep publishing the
		// configured address, which is what a static gateway has always reported.
		lanIP = gw.Spec.LanIP
	}
	if gw.Status.LanIP != lanIP {
		gw.Status.LanIP = lanIP
		changed = true
	}
	if activeInstance := natGwActivePodName(gw, pods); activeInstance != gw.Status.ActiveInstance {
		gw.Status.ActiveInstance = activeInstance
		changed = true
	}
	if conntrackSync := natGwConntrackSyncStatus(gw, pods); conntrackSync != gw.Status.ConntrackSync {
		gw.Status.ConntrackSync = conntrackSync
		changed = true
	}
	if updateNatGwWorkloadStatus(gw, pods, c.deploymentsLister, c.statefulSetsLister, c.natGwNamespace(gw)) {
		changed = true
	}

	updatedGw := gw
	if changed {
		bytes, err := gw.Status.Bytes()
		if err != nil {
			return err
		}
		updatedGw, err = c.config.KubeOvnClient.KubeovnV1().VpcNatGateways().Patch(context.Background(), gw.Name,
			types.MergePatchType, bytes, metav1.PatchOptions{}, "status")
		if err != nil {
			if k8serrors.IsNotFound(err) {
				return nil
			}
			return fmt.Errorf("failed to patch gw %s status: %w", gw.Name, err)
		}
	}
	if err := c.persistNatGwLanIP(updatedGw, lanIP); err != nil {
		return err
	}
	return nil
}

func (c *Controller) execNatGwQoSLocked(gw *kubeovnv1.VpcNatGateway, qos, operation string) error {
	qosPolicy, err := c.qosPoliciesLister.Get(qos)
	if err != nil {
		return fmt.Errorf("failed to get qos policy %s: %w", qos, err)
	}
	if operation == QoSAdd && !qosPolicyStatusMatchesSpec(qosPolicy) {
		return fmt.Errorf("qos policy %s is not ready", qos)
	}
	return c.execNatGwQoSPolicyLocked(gw, qosPolicy, operation)
}

func (c *Controller) execNatGwQoSPolicyLocked(gw *kubeovnv1.VpcNatGateway, qosPolicy *kubeovnv1.QoSPolicy, operation string) error {
	if !qosPolicy.Status.Shared {
		return fmt.Errorf("not support unshared qos policy %s to related to gw", qosPolicy.Name)
	}
	if qosPolicy.Status.BindingType != kubeovnv1.QoSBindingTypeNatGw {
		return fmt.Errorf("not support qos policy %s binding type %s to related to gw", qosPolicy.Name, qosPolicy.Status.BindingType)
	}
	return c.execNatGwBandwidthLimitRules(gw, qosPolicy.Status.BandwidthLimitRules, operation)
}

func (c *Controller) execNatGwBandwidthLimitRules(gw *kubeovnv1.VpcNatGateway, rules kubeovnv1.QoSPolicyBandwidthLimitRules, operation string) error {
	var err error
	for _, rule := range rules {
		if err = c.execNatGwQoSInPod(gw, &rule, operation); err != nil {
			klog.Errorf("failed to %s %s gw '%s' qos in pod, %v", operation, rule.Direction, gw.Name, err)
			return err
		}
	}
	return nil
}

func (c *Controller) execNatGwQoSInPod(
	gw *kubeovnv1.VpcNatGateway, r *kubeovnv1.QoSPolicyBandwidthLimitRule, operation string,
) error {
	gwPods, err := c.getNatGwPods(gw.Name, c.natGwNamespace(gw), false)
	if err != nil {
		klog.Errorf("failed to get nat gw pods, %v", err)
		return err
	}
	var addRules []string
	var classifierType, matchDirection, cidr string
	switch r.MatchType {
	case "ip":
		classifierType = "u32"
		// matchValue: dst xxx.xxx.xxx.xxx/32
		splitStr := strings.Split(r.MatchValue, " ")
		if len(splitStr) != 2 {
			err := fmt.Errorf("matchValue %s format error", r.MatchValue)
			klog.Error(err)
			return err
		}
		matchDirection = splitStr[0]
		cidr = splitStr[1]
	case "":
		classifierType = "matchall"
	default:
		err := fmt.Errorf("MatchType %s format error", r.MatchType)
		klog.Error(err)
		return err
	}
	iface := qosRuleInterface(*r)
	rule := fmt.Sprintf("%s,%s,%d,%s,%s,%s,%s,%s,%s",
		r.Direction, iface, r.Priority,
		classifierType, r.MatchType, matchDirection,
		cidr, r.RateMax, r.BurstMax)
	addRules = append(addRules, rule)

	for _, gwPod := range gwPods {
		if err = c.execNatGwRules(gwPod, operation, addRules); err != nil {
			err = fmt.Errorf("failed to exec nat gateway rule in pod %s/%s, err: %w", gwPod.Namespace, gwPod.Name, err)
			klog.Error(err)
			return err
		}
	}
	return nil
}

func (c *Controller) initVpcNatGw() error {
	klog.Infof("init all vpc nat gateways")
	gws, err := c.vpcNatGatewayLister.List(labels.Everything())
	if err != nil {
		err = fmt.Errorf("failed to get vpc nat gw list, %w", err)
		klog.Error(err)
		return err
	}
	if len(gws) == 0 {
		return nil
	}

	if vpcNatEnabled != "true" {
		err := errors.New("iptables nat gw not enable")
		klog.Warning(err)
		return nil
	}

	for _, gw := range gws {
		// Pods that are not running yet are included: a Pod that received its address while the
		// controller was down gets no allocation event, and the init it still needs would
		// otherwise never be triggered.
		pods, err := c.getNatGwPods(gw.Name, c.natGwNamespace(gw), true)
		if err != nil {
			// the nat gw maybe deleted
			err := fmt.Errorf("failed to get nat gw %s pods: %w", gw.Name, err)
			klog.Error(err)
			continue
		}

		for _, pod := range pods {
			if isNatGateway, natGateway := c.checkIsPodVpcNatGw(pod); isNatGateway {
				c.initVpcNatGatewayQueue.Add(natGateway)
			}
		}
	}
	return nil
}

// reconcileNatGwHA elects the active replica of an HA gateway, routes the traffic to it and
// takes the EIPs from the other replicas, under the role lock of the gateway, so that an EIP
// added meanwhile goes to the replica that is active once this returns.
func (c *Controller) reconcileNatGwHA(gw *kubeovnv1.VpcNatGateway, pods []*corev1.Pod) error {
	return c.withNatGwRoleLock(gw.Name, func() error {
		// Elect the active replica first in ActiveBackup mode, the routes point to it alone
		active, err := c.reconcileNatGwActiveBackup(gw, pods)
		if err != nil {
			klog.Errorf("failed to elect the active instance of nat gw %s: %v", gw.Name, err)
			return err
		}
		// Reconcile routes to the NAT gateways so that the traffic from internal subnets is routed to it
		if err = c.reconcileVpcNatGatewayOVNRoutes(gw, pods, active); err != nil {
			klog.Errorf("failed to reconcile OVN routes for nat gw %s: %v", gw.Name, err)
			return err
		}
		// Only now that the traffic reaches the active replica, take the EIPs from the others
		if err = c.demoteNatGwStandbyPods(gw, pods, active); err != nil {
			klog.Errorf("failed to demote the standby instances of nat gw %s: %v", gw.Name, err)
			return err
		}
		return nil
	})
}

// reconcileVpcNatGatewayOVNRoutes reconciles OVN routing policies for VPC NAT Gateways.
// It creates policy-based routes for traffic from specified internal CIDRs,
// directing them to NAT gateway instances (with BFD-based automatic failover if enabled).
// Stale routes (and stale BFD entries) are removed during the reconciliation process.
// pods must be the freshly read gateway Pods, see Controller.listNatGwPods. In ActiveBackup mode,
// active is the only replica the traffic is routed to.
func (c *Controller) reconcileVpcNatGatewayOVNRoutes(gw *kubeovnv1.VpcNatGateway, pods []*corev1.Pod, active *corev1.Pod) error {
	// Resolve internal CIDRs from subnet names and direct CIDRs. We'll inject routes to redirect traffic coming from those CIDRs into the VPC NAT gateway.
	internalCIDRs := resolveInternalCIDRs(c.subnetsLister, gw.Spec.InternalSubnets, gw.Spec.InternalCIDRs)

	// Retrieve the VPC in which the gateway is running
	vpc, err := c.vpcsLister.Get(gw.Spec.Vpc)
	if err != nil {
		klog.Errorf("failed to get vpc %s: %v", gw.Spec.Vpc, err)
		return err
	}

	// Collect the BFD IP(s) if it's enabled on the NAT gateway
	var bfdIP string
	if gw.Spec.BFD.Enabled {
		bfdIP = vpc.Status.BFDPort.IP
	}

	// Split the BFD IP into IPv4 and IPv6 components
	bfdIPv4, bfdIPv6 := util.SplitStringIP(bfdIP)
	bfdIPs := map[int]string{4: bfdIPv4, 6: bfdIPv6}

	// Collect nexthop IPs from running gateway pods
	nextHops, err := getNatGwNextHops(gw, pods)
	if err != nil {
		klog.Errorf("failed to collect next hops for nat gw %s: %v", gw.Name, err)
		return err
	}

	// Group internal CIDRs and nexthops by address family
	cidrsByAF, nextHopsByAF := util.GroupInternalCIDRsAndNextHops(internalCIDRs, nextHops)
	_, policyNextHopsByAF := util.GroupInternalCIDRsAndNextHops(internalCIDRs, natGwPolicyNextHops(gw, nextHops, active))

	// Process each address family
	for _, af := range []int{4, 6} {
		if err := c.reconcileVpcNatGatewayOVNRoutesAF(gw, af, vpc.Status.BFDPort.Name, bfdIPs[af], cidrsByAF[af], nextHopsByAF[af], policyNextHopsByAF[af]); err != nil {
			return err
		}
	}

	return nil
}

// natGwPolicyNextHops returns the next hops the traffic of the gateway is routed to: every
// replica, or the active one alone in ActiveBackup mode. nextHops is keyed by node name, and the
// replicas of an HA gateway never share a node.
//
// An ActiveBackup gateway without an active replica is routed to every replica, so that the
// traffic still flows through the replicas OVN sees up over BFD until one is elected.
func natGwPolicyNextHops(gw *kubeovnv1.VpcNatGateway, nextHops map[string]string, active *corev1.Pod) map[string]string {
	if !util.IsNatGwActiveBackup(gw) || active == nil {
		return nextHops
	}
	if ip, ok := nextHops[active.Spec.NodeName]; ok {
		return map[string]string{active.Spec.NodeName: ip}
	}
	return nextHops
}

// reconcileVpcNatGatewayOVNRoutesAF reconciles OVN routing policies and BFD sessions for a specific address family.
// BFD sessions are kept with every replica in nextHopsAF, so that a standby replica is known healthy
// before it is elected, while the traffic is routed to policyNextHopsAF only.
func (c *Controller) reconcileVpcNatGatewayOVNRoutesAF(gw *kubeovnv1.VpcNatGateway, af int, bfdLrp, bfdIP string, internalCIDRsAF []string, nextHopsAF, policyNextHopsAF map[string]string) error {
	externalIDs := map[string]string{
		ovs.ExternalIDVendor:        util.CniTypeName,
		ovs.ExternalIDVpcNatGateway: gw.Name,
		"af":                        strconv.Itoa(af),
	}

	// Reconcile BFD sessions for this address family
	bfdIDs, err := c.reconcileGatewayBFDWithCleanupBackend(
		bfdIP, bfdLrp,
		set.Collect(maps.Values(nextHopsAF)),
		gw.Spec.BFD.MinTX, gw.Spec.BFD.MinRX, gw.Spec.BFD.Multiplier, externalIDs,
	)
	if err != nil {
		klog.Errorf("failed to reconcile BFD for nat gw %s af %d: %v", gw.Name, af, err)
		return err
	}

	// OVN only probes the BFD sessions of policy next hops: the replicas the traffic is not routed
	// to get a policy of their own, shadowed by the drop policy. It is removed before the drop
	// policy may be, and added after it is, so that it never carries traffic.
	var standbyNextHopsAF map[string]string
	if gw.Spec.BFD.Enabled {
		standbyNextHopsAF = natGwStandbyNextHops(nextHopsAF, policyNextHopsAF)
	}
	if len(standbyNextHopsAF) == 0 || len(internalCIDRsAF) == 0 {
		if err := c.reconcileNatGatewayStandbyPolicies(gw.Name, gw.Spec.Vpc, af, bfdIDs, nil, nil, externalIDs); err != nil {
			klog.Errorf("failed to delete standby policies for nat gw %s af %d: %v", gw.Name, af, err)
			return err
		}
	}

	// Reconcile the OVN policy routes for this address family
	if err := c.reconcileNatGatewayPolicies(
		gw.Name, gw.Spec.Vpc, af, gw.Spec.BFD.Enabled, bfdIDs, internalCIDRsAF, policyNextHopsAF, externalIDs,
	); err != nil {
		klog.Errorf("failed to reconcile policies for nat gw %s af %d: %v", gw.Name, af, err)
		return err
	}

	if len(standbyNextHopsAF) != 0 && len(internalCIDRsAF) != 0 {
		if err := c.reconcileNatGatewayStandbyPolicies(gw.Name, gw.Spec.Vpc, af, bfdIDs, internalCIDRsAF, standbyNextHopsAF, externalIDs); err != nil {
			klog.Errorf("failed to reconcile standby policies for nat gw %s af %d: %v", gw.Name, af, err)
			return err
		}
	}
	return nil
}

// natGwStandbyNextHops returns the next hops of nextHops the traffic is not routed to.
func natGwStandbyNextHops(nextHops, policyNextHops map[string]string) map[string]string {
	standby := make(map[string]string)
	for node, ip := range nextHops {
		if _, ok := policyNextHops[node]; !ok {
			standby[node] = ip
		}
	}
	return standby
}

// getNatGwNextHops collects the IP addresses of the running NAT gateway pods to be used as next hops in OVN routes.
// pods must be the freshly read gateway Pods, see Controller.listNatGwPods.
func getNatGwNextHops(gw *kubeovnv1.VpcNatGateway, pods []*corev1.Pod) (map[string]string, error) {
	// The gateway is getting deleted, do not return any next hop as we don't want to send the
	// traffic to the gateway pods anymore.
	if !gw.DeletionTimestamp.IsZero() {
		return nil, nil
	}

	nextHops := make(map[string]string)
	for _, pod := range pods {
		if pod.Status.Phase != corev1.PodRunning || pod.DeletionTimestamp != nil {
			continue
		}
		// With BFD, OVN probes the replicas and leaves the dead ones out of the policies itself, so
		// an initialized replica is routable: OVN, not the readiness, decides whether it is up.
		if gw.Spec.BFD.Enabled {
			if natGwPodPendingInit(pod) {
				continue
			}
		} else if !podReady(pod) {
			continue
		}

		if len(pod.Status.PodIPs) == 0 || pod.Spec.NodeName == "" {
			continue
		}
		for _, podIP := range pod.Status.PodIPs {
			// For dual-stack, prefer v4 or concatenate both
			if _, exists := nextHops[pod.Spec.NodeName]; !exists {
				nextHops[pod.Spec.NodeName] = podIP.IP
			} else if util.CheckProtocol(podIP.IP) == kubeovnv1.ProtocolIPv4 {
				nextHops[pod.Spec.NodeName] = podIP.IP
			}
		}
	}
	return nextHops, nil
}

// handleAddVpcNatGwFinalizer adds a finalizer to the VpcNatGateway resource to ensure proper cleanup before deletion.
func (c *Controller) handleAddVpcNatGwFinalizer(gw *kubeovnv1.VpcNatGateway) error {
	if !gw.DeletionTimestamp.IsZero() || controllerutil.ContainsFinalizer(gw, util.KubeOVNControllerFinalizer) {
		return nil
	}

	newGw := gw.DeepCopy()
	controllerutil.AddFinalizer(newGw, util.KubeOVNControllerFinalizer)
	patch, err := util.GenerateMergePatchPayload(gw, newGw)
	if err != nil {
		klog.Errorf("failed to generate patch payload for vpc nat gateway '%s', %v", gw.Name, err)
		return err
	}

	if _, err := c.config.KubeOvnClient.KubeovnV1().VpcNatGateways().Patch(context.Background(), gw.Name,
		types.MergePatchType, patch, metav1.PatchOptions{}, ""); err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Errorf("failed to add finalizer for vpc nat gateway '%s', %v", gw.Name, err)
		return err
	}
	return nil
}

// handleDeleteVpcNatGwFinalizer performs cleanup for the VpcNatGateway and removes the finalizer.
func (c *Controller) handleDeleteVpcNatGwFinalizer(gw *kubeovnv1.VpcNatGateway) error {
	if !controllerutil.ContainsFinalizer(gw, util.KubeOVNControllerFinalizer) {
		return nil
	}

	newGw := gw.DeepCopy()
	controllerutil.RemoveFinalizer(newGw, util.KubeOVNControllerFinalizer)
	patch, err := util.GenerateMergePatchPayload(gw, newGw)
	if err != nil {
		klog.Errorf("failed to generate patch payload for vpc nat gateway '%s', %v", gw.Name, err)
		return err
	}

	if _, err := c.config.KubeOvnClient.KubeovnV1().VpcNatGateways().Patch(context.Background(), gw.Name,
		types.MergePatchType, patch, metav1.PatchOptions{}, ""); err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Errorf("failed to remove finalizer from vpc nat gateway '%s', %v", gw.Name, err)
		return err
	}
	return nil
}
