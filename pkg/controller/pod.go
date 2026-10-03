package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	nadv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	nadutils "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/utils"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"golang.org/x/exp/collection/set"
	multustypes "gopkg.in/k8snetworkplumbingwg/multus-cni.v4/pkg/types"
	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
	kubevirtv1 "kubevirt.io/api/core/v1"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/ipam"
	"github.com/kubeovn/kube-ovn/pkg/ovs"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnnb"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

type NamedPort struct {
	mutex sync.RWMutex
	// namespace -> port name -> protocol and number -> Pods
	namedPortMap map[string]map[string]map[namedPortKey]set.Set[string]
}

type namedPortKey struct {
	protocol v1.Protocol
	port     int32
}

type namedPortRef struct {
	name string
	namedPortKey
}

func NewNamedPort() *NamedPort {
	return &NamedPort{
		mutex:        sync.RWMutex{},
		namedPortMap: map[string]map[string]map[namedPortKey]set.Set[string]{},
	}
}

func (n *NamedPort) AddNamedPortByPod(pod *v1.Pod) {
	n.mutex.Lock()
	defer n.mutex.Unlock()
	n.addNamedPortByPodLocked(pod)
}

func (n *NamedPort) addNamedPortByPodLocked(pod *v1.Pod) {
	ns := pod.Namespace
	podName := pod.Name
	for ref := range namedPortsForPod(pod) {
		if n.namedPortMap[ns] == nil {
			n.namedPortMap[ns] = make(map[string]map[namedPortKey]set.Set[string])
		}
		if n.namedPortMap[ns][ref.name] == nil {
			n.namedPortMap[ns][ref.name] = make(map[namedPortKey]set.Set[string])
		}
		if n.namedPortMap[ns][ref.name][ref.namedPortKey] == nil {
			n.namedPortMap[ns][ref.name][ref.namedPortKey] = set.Of[string]()
		}
		n.namedPortMap[ns][ref.name][ref.namedPortKey].Insert(podName)
	}
}

func (n *NamedPort) DeleteNamedPortByPod(pod *v1.Pod) {
	n.mutex.Lock()
	defer n.mutex.Unlock()
	n.deleteNamedPortByPodLocked(pod.Namespace, pod.Name)
}

// ReplaceNamedPortByPod replaces all cached named ports for a Pod. A Pod update
// may rename a port or remove it entirely, so deleting from the new Pod spec
// cannot clean up the old index entries.
func (n *NamedPort) ReplaceNamedPortByPod(pod *v1.Pod) {
	n.mutex.Lock()
	defer n.mutex.Unlock()
	n.deleteNamedPortByPodLocked(pod.Namespace, pod.Name)
	n.addNamedPortByPodLocked(pod)
}

func (n *NamedPort) deleteNamedPortByPodLocked(namespace, podName string) {
	nsPorts, ok := n.namedPortMap[namespace]
	if !ok {
		return
	}

	for portName, variants := range nsPorts {
		for key, pods := range variants {
			pods.Delete(podName)
			if pods.Len() == 0 {
				delete(variants, key)
			}
		}
		if len(variants) == 0 {
			delete(nsPorts, portName)
		}
	}
	if len(nsPorts) == 0 {
		delete(n.namedPortMap, namespace)
	}
}

func namedPortsForPod(pod *v1.Pod) set.Set[namedPortRef] {
	ports := make(set.Set[namedPortRef])
	restartableInitContainers := make([]v1.Container, 0, len(pod.Spec.InitContainers))
	for i := range pod.Spec.InitContainers {
		if pod.Spec.InitContainers[i].RestartPolicy != nil &&
			*pod.Spec.InitContainers[i].RestartPolicy == v1.ContainerRestartPolicyAlways {
			restartableInitContainers = append(restartableInitContainers, pod.Spec.InitContainers[i])
		}
	}

	for _, container := range slices.Concat(restartableInitContainers, pod.Spec.Containers) {
		for _, port := range container.Ports {
			if port.Name == "" || port.ContainerPort == 0 {
				continue
			}
			protocol := port.Protocol
			if protocol == "" {
				protocol = v1.ProtocolTCP
			}
			ports[namedPortRef{name: port.Name, protocol: protocol, port: port.ContainerPort}] = struct{}{}
		}
	}
	return ports
}

func namedPortsChanged(oldPod, newPod *v1.Pod) bool {
	return !maps.Equal(namedPortsForPod(oldPod), namedPortsForPod(newPod))
}

func (n *NamedPort) GetNamedPortByNs(namespace string) map[string]*util.NamedPortInfo {
	n.mutex.RLock()
	defer n.mutex.RUnlock()

	if nsPorts, ok := n.namedPortMap[namespace]; ok {
		result := make(map[string]*util.NamedPortInfo, len(nsPorts))
		for name, variants := range nsPorts {
			if len(variants) != 1 {
				klog.Warningf("named port %s in namespace %s resolves to multiple protocol/port values; skipping unsafe namespace-wide ACL", name, namespace)
				continue
			}
			for key, pods := range variants {
				result[name] = &util.NamedPortInfo{PortID: key.port, Protocol: string(key.protocol), Pods: pods.Clone()}
			}
		}
		return result
	}
	return nil
}

// getNamedPortVariantsByNs returns every protocol/port variant and a copy of
// the Pods that expose it. Callers use this snapshot to build per-destination
// NetworkPolicy port groups without holding the index lock during reconciliation.
func (n *NamedPort) getNamedPortVariantsByNs(namespace string) map[string]map[namedPortKey]set.Set[string] {
	n.mutex.RLock()
	defer n.mutex.RUnlock()

	nsPorts := n.namedPortMap[namespace]
	if len(nsPorts) == 0 {
		return nil
	}

	result := make(map[string]map[namedPortKey]set.Set[string], len(nsPorts))
	for name, variants := range nsPorts {
		result[name] = make(map[namedPortKey]set.Set[string], len(variants))
		for key, pods := range variants {
			result[name][key] = pods.Clone()
		}
	}
	return result
}

func isPodAlive(p *v1.Pod) bool {
	if !p.DeletionTimestamp.IsZero() && p.DeletionGracePeriodSeconds != nil {
		now := time.Now()
		deletionTime := p.DeletionTimestamp.Time
		gracePeriod := time.Duration(*p.DeletionGracePeriodSeconds) * time.Second
		if now.After(deletionTime.Add(gracePeriod)) {
			return false
		}
	}
	return isPodStatusPhaseAlive(p)
}

func isPodStatusPhaseAlive(p *v1.Pod) bool {
	if p.Status.Phase == v1.PodSucceeded && p.Spec.RestartPolicy != v1.RestartPolicyAlways {
		return false
	}

	if p.Status.Phase == v1.PodFailed && p.Spec.RestartPolicy == v1.RestartPolicyNever {
		return false
	}

	if p.Status.Phase == v1.PodFailed && p.Status.Reason == "Evicted" {
		return false
	}
	return true
}

func (c *Controller) enqueueAddPod(obj any) {
	c.invalidatePolicySelectorCache()
	p := obj.(*v1.Pod)
	c.enqueueVMIMigrationForBoundLauncher(nil, p)
	if p.Spec.HostNetwork {
		return
	}

	// Pod might be targeted by manual endpoints and we need to recompute its port mappings
	c.enqueueStaticEndpointUpdateInNamespace(p.Namespace)

	// TODO: we need to find a way to reduce duplicated np added to the queue
	if (c.config.EnableNP || c.config.EnableANP) && c.namedPort != nil {
		c.namedPort.AddNamedPortByPod(p)
		if len(namedPortsForPod(p)) != 0 {
			if c.config.EnableNP {
				c.enqueueNamedPortNetworkPolicies()
			}
			c.enqueueNamedPortPolicies()
		}
		if c.config.EnableNP && p.Status.PodIP != "" {
			for _, np := range c.podMatchNetworkPolicies(p) {
				klog.V(3).Infof("enqueue update network policy %s", np)
				c.updateNpQueue.Add(np)
			}
		}
	}

	key := cache.MetaObjectToName(p).String()
	if !isPodAlive(p) {
		isStateful, statefulSetName, statefulSetUID := isStatefulSetPod(p)
		isVMPod, vmName := isVMPod(p)
		if isStateful || (isVMPod && c.config.EnableKeepVMIP) {
			if isStateful && isStatefulSetPodToDel(c.config.KubeClient, p, statefulSetName, statefulSetUID) {
				klog.V(3).Infof("enqueue delete pod %s", key)
				c.deletingPodObjMap.Store(key, p)
				c.deletePodQueue.Add(key)
			}
			if isVMPod && c.isVMToDel(p, vmName) {
				klog.V(3).Infof("enqueue delete pod %s", key)
				c.deletingPodObjMap.Store(key, p)
				c.deletePodQueue.Add(key)
			}
		} else {
			klog.V(3).Infof("enqueue delete pod %s", key)
			c.deletingPodObjMap.Store(key, p)
			c.deletePodQueue.Add(key)
		}
		return
	}

	need, err := c.podNeedSync(p)
	if err != nil {
		klog.Errorf("invalid pod net: %v", err)
		return
	}
	if need {
		klog.Infof("enqueue add pod %s", key)
		c.addOrUpdatePodQueue.Add(key)
	}

	if err = c.handlePodEventForVpcEgressGateway(p); err != nil {
		klog.Errorf("failed to handle pod event for vpc egress gateway: %v", err)
	}
}

func (c *Controller) getNsLabels(nsName, podName string) map[string]string {
	podNs, err := c.namespacesLister.Get(nsName)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			klog.V(3).Infof("namespace %s not found for pod %s, use empty ns labels", nsName, podName)
		} else {
			klog.Errorf("failed to get namespace %s: %v, use empty ns labels", nsName, err)
		}
		return nil
	}
	return podNs.Labels
}

func (c *Controller) enqueueDeletePod(obj any) {
	c.invalidatePolicySelectorCache()
	var p *v1.Pod
	switch t := obj.(type) {
	case *v1.Pod:
		p = t
	case cache.DeletedFinalStateUnknown:
		pod, ok := t.Obj.(*v1.Pod)
		if !ok {
			klog.Warningf("unexpected object type: %T", t.Obj)
			return
		}
		p = pod
	default:
		klog.Warningf("unexpected type: %T", obj)
		return
	}

	if p.Spec.HostNetwork {
		return
	}

	// Pod might be targeted by manual endpoints and we need to recompute its port mappings
	c.enqueueStaticEndpointUpdateInNamespace(p.Namespace)

	if (c.config.EnableNP || c.config.EnableANP) && c.namedPort != nil {
		c.namedPort.DeleteNamedPortByPod(p)
		if len(namedPortsForPod(p)) != 0 {
			if c.config.EnableNP {
				c.enqueueNamedPortNetworkPolicies()
			}
			c.enqueueNamedPortPolicies()
		}
		if c.config.EnableNP {
			for _, np := range c.podMatchNetworkPolicies(p) {
				c.updateNpQueue.Add(np)
			}
		}
	}

	if c.config.EnableANP {
		nsLabels := c.getNsLabels(p.Namespace, p.Name)
		podLabels := labelsForPodEvent(p.Labels)
		c.updateAnpsByLabelsMatch(nsLabels, podLabels)
		c.updateCnpsByLabelsMatch(nsLabels, podLabels)
	}

	key := cache.MetaObjectToName(p).String()
	klog.Infof("enqueue delete pod %s", key)
	c.deletingPodObjMap.Store(key, p)
	c.deletePodQueue.Add(key)
}

func (c *Controller) enqueueUpdatePod(oldObj, newObj any) {
	c.invalidatePolicySelectorCache()
	oldPod := oldObj.(*v1.Pod)
	newPod := newObj.(*v1.Pod)
	c.enqueueVpcNatGatewayRestart(oldPod, newPod)
	c.enqueueVMIMigrationForBoundLauncher(oldPod, newPod)

	// Pod might be targeted by manual endpoints and we need to recompute its port mappings
	c.enqueueStaticEndpointUpdateInNamespace(oldPod.Namespace)

	if oldPod.Annotations[util.AAPsAnnotation] != "" || newPod.Annotations[util.AAPsAnnotation] != "" {
		oldAAPs := strings.Split(oldPod.Annotations[util.AAPsAnnotation], ",")
		newAAPs := strings.Split(newPod.Annotations[util.AAPsAnnotation], ",")
		var vipNames []string
		for _, vipName := range oldAAPs {
			vipNames = append(vipNames, strings.TrimSpace(vipName))
		}
		for _, vipName := range newAAPs {
			vipName = strings.TrimSpace(vipName)
			if !slices.Contains(vipNames, vipName) {
				vipNames = append(vipNames, vipName)
			}
		}
		for _, vipName := range vipNames {
			if vip, err := c.virtualIpsLister.Get(vipName); err == nil {
				if vip.Spec.Namespace != newPod.Namespace {
					continue
				}
				klog.Infof("enqueue update virtual parents for %s", vipName)
				c.updateVirtualParentsQueue.Add(vipName)
			}
		}
	}

	if oldPod.ResourceVersion == newPod.ResourceVersion {
		return
	}

	namedPortChanged := false
	namedPortAddressChanged := podNetworkIPChanged(oldPod, newPod)
	if (c.config.EnableNP || c.config.EnableANP) && c.namedPort != nil {
		namedPortChanged = namedPortsChanged(oldPod, newPod) || oldPod.Spec.HostNetwork != newPod.Spec.HostNetwork
		if namedPortChanged {
			if newPod.Spec.HostNetwork {
				c.namedPort.DeleteNamedPortByPod(newPod)
			} else {
				c.namedPort.ReplaceNamedPortByPod(newPod)
			}
			if c.config.EnableNP {
				c.enqueueNamedPortNetworkPolicies()
			}
			c.enqueueNamedPortPolicies()
		}
		if c.config.EnableNP && (namedPortChanged || !maps.Equal(oldPod.Labels, newPod.Labels)) {
			oldNp := c.podMatchNetworkPolicies(oldPod)
			newNp := c.podMatchNetworkPolicies(newPod)
			for _, np := range util.UnionStringSlice(oldNp, newNp) {
				c.updateNpQueue.Add(np)
			}
		}
	}
	if newPod.Spec.HostNetwork {
		return
	}

	podNets, err := c.getPodKubeovnNets(newPod)
	if err != nil {
		klog.Errorf("failed to get newPod nets %v", err)
		c.recorder.Eventf(newPod, v1.EventTypeWarning, "PodNetworkUpdateFailed", "stage=getPodKubeovnNets error=%v", err)
		return
	}

	key := cache.MetaObjectToName(newPod).String()
	if c.config.EnableNP {
		newNp := c.podMatchNetworkPolicies(newPod)

		for _, podNet := range podNets {
			oldAllocated := oldPod.Annotations[fmt.Sprintf(util.AllocatedAnnotationTemplate, podNet.ProviderName)]
			newAllocated := newPod.Annotations[fmt.Sprintf(util.AllocatedAnnotationTemplate, podNet.ProviderName)]
			oldRouted := oldPod.Annotations[fmt.Sprintf(util.RoutedAnnotationTemplate, podNet.ProviderName)]
			newRouted := newPod.Annotations[fmt.Sprintf(util.RoutedAnnotationTemplate, podNet.ProviderName)]
			if oldAllocated != newAllocated || oldRouted != newRouted {
				for _, np := range newNp {
					klog.V(3).Infof("enqueue update network policy %s for pod %s", np, key)
					c.updateNpQueue.Add(np)
				}
				break
			}
		}
		if namedPortAddressChanged && c.namedPort != nil && (len(namedPortsForPod(oldPod)) != 0 || len(namedPortsForPod(newPod)) != 0) {
			c.enqueueNamedPortNetworkPolicies()
		}
	}

	if c.config.EnableANP {
		nsLabels := c.getNsLabels(newPod.Namespace, newPod.Name)
		oldPodLabels := labelsForPodEvent(oldPod.Labels)
		newPodLabels := labelsForPodEvent(newPod.Labels)
		if !maps.Equal(oldPod.Labels, newPod.Labels) {
			change := labelChange{nsLabels, nsLabels, oldPodLabels, newPodLabels}
			c.updateAnpsByLabelsChange(change)
			c.updateCnpsByLabelsChange(change)
			if c.namedPort != nil {
				c.enqueueNamedPortPolicies()
			}
		}

		for _, podNet := range podNets {
			oldAllocated := oldPod.Annotations[fmt.Sprintf(util.AllocatedAnnotationTemplate, podNet.ProviderName)]
			newAllocated := newPod.Annotations[fmt.Sprintf(util.AllocatedAnnotationTemplate, podNet.ProviderName)]
			oldRouted := oldPod.Annotations[fmt.Sprintf(util.RoutedAnnotationTemplate, podNet.ProviderName)]
			newRouted := newPod.Annotations[fmt.Sprintf(util.RoutedAnnotationTemplate, podNet.ProviderName)]
			if oldAllocated != newAllocated || oldRouted != newRouted {
				c.updateAnpsByLabelsMatch(nsLabels, newPodLabels)
				c.updateCnpsByLabelsMatch(nsLabels, newPodLabels)
				if c.namedPort != nil && len(namedPortsForPod(newPod)) != 0 {
					c.enqueueNamedPortPolicies()
				}
				break
			}
		}
		if namedPortAddressChanged && c.namedPort != nil && (len(namedPortsForPod(oldPod)) != 0 || len(namedPortsForPod(newPod)) != 0) {
			c.enqueueNamedPortPolicies()
		}
	}

	isStateful, statefulSetName, statefulSetUID := isStatefulSetPod(newPod)
	isVMPod, vmName := isVMPod(newPod)
	if !isPodStatusPhaseAlive(newPod) && !isStateful && !isVMPod {
		klog.V(3).Infof("enqueue delete pod %s", key)
		c.deletingPodObjMap.Store(key, newPod)
		c.deletePodQueue.Add(key)
		return
	}

	// enqueue delay
	var delay time.Duration
	if newPod.Spec.TerminationGracePeriodSeconds != nil {
		if !newPod.DeletionTimestamp.IsZero() {
			delay = time.Until(newPod.DeletionTimestamp.Add(time.Duration(*newPod.Spec.TerminationGracePeriodSeconds) * time.Second))
		} else {
			delay = time.Duration(*newPod.Spec.TerminationGracePeriodSeconds) * time.Second
		}
	}

	if !newPod.DeletionTimestamp.IsZero() && !isStateful && !isVMPod {
		go func() {
			// In case node get lost and pod can not be deleted,
			// the ip address will not be recycled
			klog.V(3).Infof("enqueue delete pod %s after %v", key, delay)
			c.deletingPodObjMap.Store(key, newPod)
			c.deletePodQueue.AddAfter(key, delay)
		}()
		return
	}

	if err = c.handlePodEventForVpcEgressGateway(newPod); err != nil {
		klog.Errorf("failed to handle pod event for vpc egress gateway: %v", err)
	}

	// do not delete statefulset/vm pod unless ownerReferences is deleted
	shouldDelete := (isStateful && isStatefulSetPodToDel(c.config.KubeClient, newPod, statefulSetName, statefulSetUID)) ||
		(isVMPod && c.isVMToDel(newPod, vmName))
	if shouldDelete {
		go func() {
			klog.V(3).Infof("enqueue delete pod %s after %v", key, delay)
			c.deletingPodObjMap.Store(key, newPod)
			c.deletePodQueue.AddAfter(key, delay)
		}()
		return
	}
	klog.Infof("enqueue update pod %s", key)
	if c.config.EnableEipSnat && (oldPod.Annotations[util.EipAnnotation] != newPod.Annotations[util.EipAnnotation] ||
		oldPod.Annotations[util.SnatAnnotation] != newPod.Annotations[util.SnatAnnotation]) {
		// Keep routing changes pending across retries even when the Pod is already routed.
		c.updatePodRouteQueue.Add(key)
	} else {
		c.addOrUpdatePodQueue.Add(key)
	}

	// security policy changed
	for _, podNet := range podNets {
		oldSecurity := oldPod.Annotations[fmt.Sprintf(util.PortSecurityAnnotationTemplate, podNet.ProviderName)]
		newSecurity := newPod.Annotations[fmt.Sprintf(util.PortSecurityAnnotationTemplate, podNet.ProviderName)]
		oldSg := oldPod.Annotations[fmt.Sprintf(util.SecurityGroupAnnotationTemplate, podNet.ProviderName)]
		newSg := newPod.Annotations[fmt.Sprintf(util.SecurityGroupAnnotationTemplate, podNet.ProviderName)]
		oldVips := oldPod.Annotations[fmt.Sprintf(util.PortVipAnnotationTemplate, podNet.ProviderName)]
		newVips := newPod.Annotations[fmt.Sprintf(util.PortVipAnnotationTemplate, podNet.ProviderName)]
		oldAAPs := oldPod.Annotations[util.AAPsAnnotation]
		newAAPs := newPod.Annotations[util.AAPsAnnotation]
		if oldSecurity != newSecurity || oldSg != newSg || oldVips != newVips || oldAAPs != newAAPs {
			c.updatePodSecurityQueue.Add(key)
			break
		}
	}
}

// labelsForPodEvent distinguishes an unlabeled pod from a namespace event, which passes nil.
func labelsForPodEvent(podLabels map[string]string) map[string]string {
	if podLabels == nil {
		return map[string]string{}
	}
	return podLabels
}

func podNetworkIPChanged(oldPod, newPod *v1.Pod) bool {
	const ipAddressSuffix = ".kubernetes.io/ip_address"
	providers := make(set.Set[string])
	for _, pod := range []*v1.Pod{oldPod, newPod} {
		for annotation := range pod.Annotations {
			if provider, ok := strings.CutSuffix(annotation, ipAddressSuffix); ok {
				providers[provider] = struct{}{}
			}
		}
	}
	for provider := range providers {
		key := fmt.Sprintf(util.IPAddressAnnotationTemplate, provider)
		if oldPod.Annotations[key] != newPod.Annotations[key] {
			return true
		}
	}
	return false
}

func (c *Controller) getPodKubeovnNets(pod *v1.Pod) ([]*kubeovnNet, error) {
	attachmentNets, err := c.getPodAttachmentNet(pod)
	if err != nil {
		klog.Error(err)
		return nil, err
	}

	podNets := attachmentNets
	// When Kube-OVN is run as non-primary CNI, we do not add default network configuration to pod.
	// We only add network attachment defined by the user to pod.
	if c.config.EnableNonPrimaryCNI {
		return podNets, nil
	}

	defaultSubnet, err := c.getPodDefaultSubnet(pod)
	if err != nil {
		klog.Error(err)
		return nil, err
	}

	// pod annotation default subnet not found
	if defaultSubnet == nil {
		klog.Errorf("pod %s/%s has no default subnet, skip adding default network", pod.Namespace, pod.Name)
		return attachmentNets, nil
	}

	if _, hasOtherDefaultNet := pod.Annotations[util.DefaultNetworkAnnotation]; !hasOtherDefaultNet {
		podNets = append(attachmentNets, &kubeovnNet{
			Type:         providerTypeOriginal,
			ProviderName: util.OvnProvider,
			Subnet:       defaultSubnet,
			IsDefault:    true,
		})
	}

	return podNets, nil
}

func (c *Controller) handleAddOrUpdatePod(key string) error {
	return c.handlePod(key, false)
}

func (c *Controller) handleUpdatePodRoute(key string) error {
	return c.handlePod(key, true)
}

func (c *Controller) handlePod(key string, forceRoute bool) (err error) {
	now := time.Now()
	klog.Infof("handle add/update pod %s", key)

	namespace, name, err := cache.SplitMetaNamespaceKey(key)
	if err != nil {
		utilruntime.HandleError(fmt.Errorf("invalid resource key: %s", key))
		return nil
	}

	c.podKeyMutex.LockKey(key)
	defer func() {
		_ = c.podKeyMutex.UnlockKey(key)
		last := time.Since(now)
		klog.Infof("take %d ms to handle add or update pod %s", last.Milliseconds(), key)
	}()

	pod, err := c.podsLister.Pods(namespace).Get(name)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		return err
	}
	if err := util.ValidatePodNetwork(pod.Annotations); err != nil {
		klog.Errorf("validate pod %s/%s failed: %v", namespace, name, err)
		c.recorder.Eventf(pod, v1.EventTypeWarning, "ValidatePodNetworkFailed", "%s", err.Error())
		return err
	}

	podNets, err := c.getPodKubeovnNets(pod)
	if err != nil {
		klog.Errorf("failed to get pod nets %v", err)
		c.recorder.Eventf(pod, v1.EventTypeWarning, "PodNetworkUpdateFailed", "stage=getPodKubeovnNets error=%v", err)
		return err
	}

	// check and do hotnoplug nic
	updatedPod, hotplugDetails, err := c.syncKubeOvnNet(pod, podNets)
	if err != nil {
		klog.Errorf("failed to sync pod nets %v", err)
		c.recorder.Eventf(pod, v1.EventTypeWarning, "PodNetworkUpdateFailed", "stage=syncKubeOvnNet error=%v", err)
		return err
	}
	pod = updatedPod
	if pod == nil {
		// pod has been deleted
		return nil
	}
	needAllocatePodNets := needAllocateSubnets(pod, podNets)
	if len(needAllocatePodNets) != 0 && c.isCurrentMigrationSourcePod(pod) {
		needAllocatePodNets = nil
	}
	if len(needAllocatePodNets) != 0 && c.config.EnableDistributedSharedSubnet &&
		c.config.DistributedZone != c.config.DistributedGatewayOwner {
		// IP allocation is serialized by the gateway-owner zone. Other zones
		// wait for the resulting Pod annotations and then render the same IP
		// locally, avoiding independent allocators selecting duplicate IPs.
		return nil
	}
	if len(needAllocatePodNets) != 0 {
		if pod, err = c.reconcileAllocateSubnets(pod, needAllocatePodNets); err != nil {
			klog.Error(err)
			return err
		}
		if pod == nil {
			// pod has been deleted
			return nil
		}
	}
	if c.config.EnableDistributedSharedSubnet {
		if err = c.reconcileDistributedExistingPodPorts(pod, podNets); err != nil {
			c.recorder.Eventf(pod, v1.EventTypeWarning, "PodNetworkUpdateFailed", "stage=reconcileDistributedExistingPodPorts error=%v", err)
			return err
		}
	}

	// Reconcile per-port DHCP options for pods that carry DHCP annotations.
	// This handles annotation add/change on already-running pods without requiring a pod restart.
	if err = c.reconcilePodDHCPOptions(pod, podNets); err != nil {
		c.recorder.Eventf(pod, v1.EventTypeWarning, "PodNetworkUpdateFailed", "stage=reconcilePodDHCPOptions error=%v", err)
		return err
	}
	if err = c.reconcilePodLayer2Forward(pod, podNets, needAllocatePodNets); err != nil {
		c.recorder.Eventf(pod, v1.EventTypeWarning, "PodNetworkUpdateFailed", "stage=reconcilePodLayer2Forward error=%v", err)
		return err
	}

	// check if route subnet is need.
	needRoutePodNets := needRouteSubnets(pod, podNets, forceRoute)
	if err = c.reconcileRouteSubnets(pod, needRoutePodNets); err != nil {
		c.recorder.Eventf(pod, v1.EventTypeWarning, "PodNetworkUpdateFailed", "stage=reconcileRouteSubnets error=%v", err)
		return err
	}

	c.recordPodNetworkReconcile(pod, needAllocatePodNets, needRoutePodNets, hotplugDetails)
	return nil
}

func (c *Controller) recordPodNetworkReconcile(pod *v1.Pod, allocatedNets, routedNets []*kubeovnNet, hotplugDetails string) {
	if len(allocatedNets) != 0 {
		details := c.podNetworkEventDetails(pod, allocatedNets)
		if hotplugDetails != "" {
			details += "; " + hotplugDetails
		}
		c.recorder.Eventf(pod, v1.EventTypeNormal, "PodNetworkAllocated", "%s", details)
	} else if hotplugDetails != "" || len(routedNets) != 0 {
		details := []string{hotplugDetails}
		if routeDetails := c.podNetworkEventDetails(pod, routedNets); routeDetails != "" {
			details = append(details, routeDetails)
		}
		c.recorder.Eventf(pod, v1.EventTypeNormal, "PodNetworkUpdated", "%s", strings.TrimPrefix(strings.Join(details, "; "), "; "))
	}
}

// isCurrentMigrationSourcePod reports whether a virt-launcher pod is the source
// of the migration currently recorded on its VMI. A completed migration target
// keeps its old migration labels and annotations, so those metadata alone cannot
// distinguish it from the target of a later migration.
func (c *Controller) isCurrentMigrationSourcePod(pod *v1.Pod) bool {
	isVM, vmName := isVMPod(pod)
	if !isVM || c.config.KubevirtClient == nil || pod.Annotations[kubevirtv1.MigrationJobNameAnnotation] == "" {
		return false
	}

	vmi, err := c.config.KubevirtClient.VirtualMachineInstance(pod.Namespace).Get(context.Background(), vmName, metav1.GetOptions{})
	if err != nil {
		klog.V(3).Infof("failed to get VMI %s/%s while checking migration source pod: %v", pod.Namespace, vmName, err)
		return false
	}
	return isMigrationSourcePod(pod.Name, vmi.Status.MigrationState)
}

func isMigrationSourcePod(podName string, state *kubevirtv1.VirtualMachineInstanceMigrationState) bool {
	return state != nil && state.SourcePod == podName && state.TargetPod != "" && state.TargetPod != podName
}

// subnetDHCPOptionsUUIDs returns the subnet-level DHCP option UUIDs from the subnet status.
func subnetDHCPOptionsUUIDs(subnet *kubeovnv1.Subnet) *ovs.DHCPOptionsUUIDs {
	return &ovs.DHCPOptionsUUIDs{
		DHCPv4OptionsUUID: subnet.Status.DHCPv4OptionsUUID,
		DHCPv6OptionsUUID: subnet.Status.DHCPv6OptionsUUID,
	}
}

// localSubnetDHCPOptionsUUIDs returns the DHCP option rows from the local NB
// when distributed mode is enabled. Subnet status is shared by all zones, but
// UUIDs are local to each independent NB database.
func (c *Controller) localSubnetDHCPOptionsUUIDs(subnet *kubeovnv1.Subnet) (*ovs.DHCPOptionsUUIDs, error) {
	if c.config == nil || !c.config.EnableDistributedSharedSubnet {
		return subnetDHCPOptionsUUIDs(subnet), nil
	}
	// Query and reconcile local rows every time: caching UUIDs by name survives
	// subnet recreation or DHCP GC and may attach a deleted/foreign row.
	return c.reconcileSubnetDHCPRows(subnet)
}

// dhcpOptionsForPodIPFamily returns DHCP options that match the IP families
// actually allocated to the pod. A pod can request one family from a dual-stack
// subnet, so using the subnet's full DHCP option set would attach DHCP for an
// address family that is not configured on the port.
func dhcpOptionsForPodIPFamily(subnetDHCP *ovs.DHCPOptionsUUIDs, podIP, dhcpV4, dhcpV6 string) (*ovs.DHCPOptionsUUIDs, string, string) {
	filtered := &ovs.DHCPOptionsUUIDs{}
	if subnetDHCP != nil {
		*filtered = *subnetDHCP
	}
	switch util.CheckProtocol(podIP) {
	case kubeovnv1.ProtocolIPv4:
		filtered.DHCPv6OptionsUUID = ""
		return filtered, dhcpV4, ""
	case kubeovnv1.ProtocolIPv6:
		filtered.DHCPv4OptionsUUID = ""
		return filtered, "", dhcpV6
	}
	return filtered, dhcpV4, dhcpV6
}

// reconcilePodDHCPOptions reconciles per-port DHCP_Options for already-allocated pods.
// It delegates all DHCP logic (stale detection, create/update/cleanup, LSP pointer update)
// to ReconcilePortDHCPOptions in the OVS layer.
func (c *Controller) reconcilePodDHCPOptions(pod *v1.Pod, podNets []*kubeovnNet) error {
	if !c.isLocalNode(pod.Spec.NodeName) {
		return nil
	}

	podName := c.getNameByPod(pod)
	for _, podNet := range podNets {
		if podNet.Type == providerTypeIPAM {
			continue
		}
		// Skip nets not yet allocated; they are handled by reconcileAllocateSubnets.
		if pod.Annotations[fmt.Sprintf(util.AllocatedAnnotationTemplate, podNet.ProviderName)] != "true" {
			continue
		}

		subnet := podNet.Subnet
		portName := ovs.PodNameToPortName(podName, pod.Namespace, podNet.ProviderName)
		podIP := pod.Annotations[fmt.Sprintf(util.IPAddressAnnotationTemplate, podNet.ProviderName)]
		dhcpV4 := pod.Annotations[fmt.Sprintf(util.DHCPv4OptionsAnnotationTemplate, podNet.ProviderName)]
		dhcpV6 := pod.Annotations[fmt.Sprintf(util.DHCPv6OptionsAnnotationTemplate, podNet.ProviderName)]
		localDHCP, err := c.localSubnetDHCPOptionsUUIDs(subnet)
		if err != nil {
			return err
		}
		dhcpOptions, dhcpV4, dhcpV6 := dhcpOptionsForPodIPFamily(localDHCP, podIP, dhcpV4, dhcpV6)

		var mtu int
		var gateway string
		if dhcpV4 != "" || dhcpV6 != "" {
			var err error
			if mtu, err = c.getSubnetMTU(subnet); err != nil {
				return err
			}
			gateway = subnet.Spec.Gateway
			if subnet.Status.U2OInterconnectionIP != "" && subnet.Spec.U2OInterconnection {
				gateway = subnet.Status.U2OInterconnectionIP
			}
		}

		_, _, err = c.reconcilePortDHCPOptionsBackend(
			subnet.Name, portName, dhcpOptions,
			subnet.Spec.CIDRBlock, gateway, dhcpV4, dhcpV6, mtu,
		)
		if err != nil {
			klog.Errorf("failed to reconcile DHCP options for port %s: %v", portName, err)
			return err
		}
	}
	return nil
}

func (c *Controller) reconcilePodLayer2Forward(pod *v1.Pod, podNets, skipPodNets []*kubeovnNet) error {
	if !c.isLocalNode(pod.Spec.NodeName) {
		return nil
	}

	podName := c.getNameByPod(pod)
	skipProviders := make(set.Set[string], len(skipPodNets))
	for _, podNet := range skipPodNets {
		skipProviders[podNet.ProviderName] = struct{}{}
	}
	for _, podNet := range podNets {
		if _, ok := skipProviders[podNet.ProviderName]; ok {
			continue
		}
		if podNet.Type == providerTypeIPAM ||
			pod.Annotations[fmt.Sprintf(util.AllocatedAnnotationTemplate, podNet.ProviderName)] != "true" ||
			pod.Annotations[fmt.Sprintf(util.Layer2ForwardAnnotationTemplate, podNet.ProviderName)] != "true" {
			continue
		}

		portName := ovs.PodNameToPortName(podName, pod.Namespace, podNet.ProviderName)
		if err := c.enableLogicalSwitchPortLayer2Forward(portName); err != nil {
			return fmt.Errorf("enable layer2 forwarding for logical switch port %s: %w", portName, err)
		}
	}
	return nil
}

// reconcileDistributedExistingPodPorts materializes a globally allocated Pod
// IP in its node zone. The owner has already persisted the IP and MAC in
// Pod annotations, so this path never asks the local IPAM for a new address.
func (c *Controller) reconcileDistributedExistingPodPorts(pod *v1.Pod, podNets []*kubeovnNet) error {
	if !c.isLocalNode(pod.Spec.NodeName) {
		return nil
	}

	podName := c.getNameByPod(pod)
	for _, podNet := range podNets {
		if podNet.Type == providerTypeIPAM || !isOvnSubnet(podNet.Subnet) ||
			pod.Annotations[fmt.Sprintf(util.AllocatedAnnotationTemplate, podNet.ProviderName)] != "true" {
			continue
		}
		portName := ovs.PodNameToPortName(podName, pod.Namespace, podNet.ProviderName)
		existing, err := c.OVNNbClient.GetLogicalSwitchPort(portName, true)
		if err != nil {
			return err
		}
		if existing != nil && existing.Type != "" {
			if existing.Type != "remote" {
				return fmt.Errorf("local pod port %s has unexpected type %q", portName, existing.Type)
			}
			// A rescheduled Pod may still have its former IC remote endpoint.
			// Its new node owns the normal port; other zones keep IC ownership.
			if err := c.OVNNbClient.DeleteLogicalSwitchPort(portName); err != nil {
				return err
			}
		}
		ipStr := pod.Annotations[fmt.Sprintf(util.IPAddressAnnotationTemplate, podNet.ProviderName)]
		mac := pod.Annotations[fmt.Sprintf(util.MacAddressAnnotationTemplate, podNet.ProviderName)]
		if ipStr == "" || mac == "" {
			return fmt.Errorf("allocated pod %s/%s has incomplete IP or MAC annotations", pod.Namespace, pod.Name)
		}

		dhcpV4 := pod.Annotations[fmt.Sprintf(util.DHCPv4OptionsAnnotationTemplate, podNet.ProviderName)]
		dhcpV6 := pod.Annotations[fmt.Sprintf(util.DHCPv6OptionsAnnotationTemplate, podNet.ProviderName)]
		localDHCP, err := c.localSubnetDHCPOptionsUUIDs(podNet.Subnet)
		if err != nil {
			return err
		}
		subnetDHCP, dhcpV4, dhcpV6 := dhcpOptionsForPodIPFamily(localDHCP, ipStr, dhcpV4, dhcpV6)
		mtu, err := c.getSubnetMTU(podNet.Subnet)
		if err != nil {
			return err
		}
		gateway := podNet.Subnet.Spec.Gateway
		dhcpOptions, hasPerPortDHCP, err := c.OVNNbClient.ReconcilePortDHCPOptions(
			podNet.Subnet.Name, portName, subnetDHCP, podNet.Subnet.Spec.CIDRBlock, gateway, dhcpV4, dhcpV6, mtu,
		)
		if err != nil {
			return err
		}
		portSecurity := pod.Annotations[fmt.Sprintf(util.PortSecurityAnnotationTemplate, podNet.ProviderName)] == "true"
		securityGroups := pod.Annotations[fmt.Sprintf(util.SecurityGroupAnnotationTemplate, podNet.ProviderName)]
		vips := c.getVirtualIPs(pod, []*kubeovnNet{podNet})[fmt.Sprintf("%s.%s", podNet.Subnet.Name, podNet.ProviderName)]
		if err := c.OVNNbClient.CreateLogicalSwitchPort(
			podNet.Subnet.Name, portName, ipStr, mac, podName, pod.Namespace,
			portSecurity, securityGroups, vips, podNet.Subnet.Spec.EnableDHCP || hasPerPortDHCP,
			dhcpOptions, podNet.Subnet.Spec.Vpc,
		); err != nil {
			return err
		}
		if pod.Annotations[fmt.Sprintf(util.Layer2ForwardAnnotationTemplate, podNet.ProviderName)] == "true" {
			if err := c.OVNNbClient.EnablePortLayer2forward(portName); err != nil {
				return err
			}
		}
		if strategy := pod.Annotations[fmt.Sprintf(util.ActivationStrategyTemplate, podNet.ProviderName)]; strategy != "" {
			if err := c.OVNNbClient.SetLogicalSwitchPortActivationStrategy(portName, pod.Spec.NodeName); err != nil {
				return err
			}
		}
		for sgName := range strings.SplitSeq(strings.ReplaceAll(securityGroups, " ", ""), ",") {
			if sgName != "" {
				c.syncSgPortsQueue.Add(sgName)
			}
		}
	}
	return nil
}

// do the same thing as add pod
func (c *Controller) reconcileAllocateSubnets(pod *v1.Pod, needAllocatePodNets []*kubeovnNet) (*v1.Pod, error) {
	namespace := pod.Namespace
	name := pod.Name
	klog.Infof("sync pod %s/%s allocated", namespace, name)

	isVMPod, vmName := isVMPod(pod)
	podType := getPodType(pod)
	podName := c.getNameByPod(pod)
	// todo: isVmPod, getPodType, getNameByPod has duplicated logic

	eventPod := pod
	var err error
	recordFailure := func(stage string, err error) {
		c.recorder.Eventf(eventPod, v1.EventTypeWarning, "PodNetworkAllocationFailed", "stage=%s error=%v", stage, err)
	}
	var vmKey string
	if isVMPod && c.config.EnableKeepVMIP {
		vmKey = fmt.Sprintf("%s/%s", namespace, vmName)
	}
	// Avoid create lsp for already running pod in ovn-nb when controller restart
	patch := util.KVPatch{}
	for _, podNet := range needAllocatePodNets {
		// the subnet may changed when alloc static ip from the latter subnet after ns supports multi subnets
		v4IP, v6IP, mac, subnet, err := c.acquireAddress(pod, podNet)
		if err != nil {
			c.recorder.Eventf(pod, v1.EventTypeWarning, "AcquireAddressFailed", "stage=acquireAddress error=%v", err)
			klog.Error(err)
			return nil, err
		}
		podNet.Subnet = subnet
		ipStr := util.GetStringIP(v4IP, v6IP)
		patch[fmt.Sprintf(util.IPAddressAnnotationTemplate, podNet.ProviderName)] = ipStr
		if mac == "" {
			patch[fmt.Sprintf(util.MacAddressAnnotationTemplate, podNet.ProviderName)] = nil
		} else {
			patch[fmt.Sprintf(util.MacAddressAnnotationTemplate, podNet.ProviderName)] = mac
		}
		patch[fmt.Sprintf(util.CidrAnnotationTemplate, podNet.ProviderName)] = subnet.Spec.CIDRBlock
		patch[fmt.Sprintf(util.GatewayAnnotationTemplate, podNet.ProviderName)] = subnet.Spec.Gateway
		if subnet.Spec.Routed {
			patch[fmt.Sprintf(util.RoutedSubnetAnnotationTemplate, podNet.ProviderName)] = "true"
		} else {
			patch[fmt.Sprintf(util.RoutedSubnetAnnotationTemplate, podNet.ProviderName)] = nil
		}
		if isOvnSubnet(podNet.Subnet) {
			patch[fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, podNet.ProviderName)] = subnet.Name
			if pod.Annotations[fmt.Sprintf(util.PodNicAnnotationTemplate, podNet.ProviderName)] == "" {
				patch[fmt.Sprintf(util.PodNicAnnotationTemplate, podNet.ProviderName)] = c.config.PodNicType
			}
		} else {
			patch[fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, podNet.ProviderName)] = nil
			patch[fmt.Sprintf(util.PodNicAnnotationTemplate, podNet.ProviderName)] = nil
		}
		patch[fmt.Sprintf(util.AllocatedAnnotationTemplate, podNet.ProviderName)] = "true"
		if vmKey != "" {
			patch[fmt.Sprintf(util.VMAnnotationTemplate, podNet.ProviderName)] = vmName
		}
		if err := util.ValidateNetworkBroadcast(podNet.Subnet.Spec.CIDRBlock, ipStr); err != nil {
			klog.Errorf("validate pod %s/%s failed: %v", namespace, name, err)
			c.recorder.Eventf(pod, v1.EventTypeWarning, "ValidatePodNetworkFailed", "stage=validateNetworkBroadcast error=%v", err)
			return nil, err
		}

		if podNet.Type != providerTypeIPAM {
			if (subnet.Spec.Vlan == "" || subnet.Spec.LogicalGateway || subnet.Spec.U2OInterconnection) && subnet.Spec.Vpc != "" {
				patch[fmt.Sprintf(util.LogicalRouterAnnotationTemplate, podNet.ProviderName)] = subnet.Spec.Vpc
			}

			if subnet.Spec.Vlan != "" {
				vlan, err := c.vlansLister.Get(subnet.Spec.Vlan)
				if err != nil {
					klog.Error(err)
					c.recorder.Eventf(pod, v1.EventTypeWarning, "GetVlanInfoFailed", "stage=getVlanInfo error=%v", err)
					return nil, err
				}
				patch[fmt.Sprintf(util.VlanIDAnnotationTemplate, podNet.ProviderName)] = strconv.Itoa(vlan.Spec.ID)
				patch[fmt.Sprintf(util.ProviderNetworkTemplate, podNet.ProviderName)] = vlan.Spec.Provider
			}

			if c.isLocalNode(pod.Spec.NodeName) {
				portSecurity := false
				if pod.Annotations[fmt.Sprintf(util.PortSecurityAnnotationTemplate, podNet.ProviderName)] == "true" {
					portSecurity = true
				}

				vips := c.getVirtualIPs(pod, []*kubeovnNet{podNet})[fmt.Sprintf("%s.%s", podNet.Subnet.Name, podNet.ProviderName)]
				for ip := range strings.SplitSeq(vips, ",") {
					if ip != "" && net.ParseIP(ip) == nil {
						klog.Errorf("invalid vip address '%s' for pod %s", ip, name)
						vips = ""
						break
					}
				}

				portName := ovs.PodNameToPortName(podName, namespace, podNet.ProviderName)

				dhcpV4 := pod.Annotations[fmt.Sprintf(util.DHCPv4OptionsAnnotationTemplate, podNet.ProviderName)]
				dhcpV6 := pod.Annotations[fmt.Sprintf(util.DHCPv6OptionsAnnotationTemplate, podNet.ProviderName)]
				localDHCP, err := c.localSubnetDHCPOptionsUUIDs(subnet)
				if err != nil {
					return nil, err
				}
				subnetDHCP, dhcpV4, dhcpV6 := dhcpOptionsForPodIPFamily(localDHCP, ipStr, dhcpV4, dhcpV6)

				var mtu int
				var gateway string
				if dhcpV4 != "" || dhcpV6 != "" {
					if mtu, err = c.getSubnetMTU(subnet); err != nil {
						recordFailure("getSubnetMTU", err)
						return nil, err
					}
					gateway = subnet.Spec.Gateway
					if subnet.Status.U2OInterconnectionIP != "" && subnet.Spec.U2OInterconnection {
						gateway = subnet.Status.U2OInterconnectionIP
					}
				}

				dhcpOptions, hasPerPortDHCP, err := c.reconcilePortDHCPOptionsBackend(
					subnet.Name, portName, subnetDHCP,
					subnet.Spec.CIDRBlock, gateway, dhcpV4, dhcpV6, mtu,
				)
				if err != nil {
					klog.Errorf("failed to reconcile DHCP options for port %s: %v", portName, err)
					recordFailure("reconcilePortDHCPOptions", err)
					return nil, err
				}

				// When pod has per-port DHCP options, enable DHCP regardless of subnet setting.
				enableDHCP := podNet.Subnet.Spec.EnableDHCP || hasPerPortDHCP

				var oldSgList []string
				existingLsp, err := c.getLogicalSwitchPort(portName, true)
				if err != nil {
					klog.Errorf("failed to get logical switch port %s: %v", portName, err)
					recordFailure("getLogicalSwitchPort", err)
					return nil, err
				}
				if existingLsp != nil {
					oldSgList, _ = c.getPortSg(existingLsp)
				}

				securityGroupAnnotation := pod.Annotations[fmt.Sprintf(util.SecurityGroupAnnotationTemplate, podNet.ProviderName)]
				if err := c.createLogicalSwitchPort(subnet.Name, portName, ipStr, mac, podName, pod.Namespace,
					portSecurity, securityGroupAnnotation, vips, enableDHCP, dhcpOptions, subnet.Spec.Vpc); err != nil {
					c.recorder.Eventf(pod, v1.EventTypeWarning, "CreateOVNPortFailed", "stage=createLogicalSwitchPort error=%v", err)
					klog.Errorf("%v", err)
					return nil, err
				}

				if securityGroupAnnotation != "" || oldSgList != nil {
					securityGroups := strings.ReplaceAll(securityGroupAnnotation, " ", "")
					newSgList := strings.Split(securityGroups, ",")
					sgNames := util.UnionStringSlice(oldSgList, newSgList)
					for _, sgName := range sgNames {
						if sgName != "" {
							c.syncSgPortsQueue.Add(sgName)
						}
					}
				}

				if pod.Annotations[fmt.Sprintf(util.Layer2ForwardAnnotationTemplate, podNet.ProviderName)] == "true" {
					if err := c.enableLogicalSwitchPortLayer2Forward(portName); err != nil {
						c.recorder.Eventf(pod, v1.EventTypeWarning, "SetOVNPortL2ForwardFailed", "stage=setLogicalSwitchPortLayer2Forward error=%v", err)
						klog.Errorf("%v", err)
						return nil, err
					}
				}

				if vips != "" {
					c.syncVirtualPortsQueue.Add(podNet.Subnet.Name)
				}
			}
		}
		// CreatePort may fail, so put ip CR creation after CreatePort
		ipCRName := ovs.PodNameToPortName(podName, pod.Namespace, podNet.ProviderName)
		if err := c.createOrUpdateIPCR(ipCRName, podName, ipStr, mac, subnet.Name, pod.Namespace, pod.Spec.NodeName, podType); err != nil {
			err = fmt.Errorf("failed to create ips CR %s.%s: %w", podName, pod.Namespace, err)
			klog.Error(err)
			recordFailure("createOrUpdateIPCR", err)
			return nil, err
		}
	}
	if err = util.PatchAnnotations(c.config.KubeClient.CoreV1().Pods(namespace), name, patch); err != nil {
		if k8serrors.IsNotFound(err) {
			// Sometimes pod is deleted between kube-ovn configure ovn-nb and patch pod.
			// Then we need to recycle the resource again.
			key := strings.Join([]string{namespace, name}, "/")
			c.deletingPodObjMap.Store(key, pod)
			c.deletePodQueue.AddRateLimited(key)
			return nil, nil
		}
		klog.Errorf("failed to patch pod %s/%s: %v", namespace, name, err)
		recordFailure("patchPodAnnotations", err)
		return nil, err
	}

	updatedPod, err := c.config.KubeClient.CoreV1().Pods(namespace).Get(context.TODO(), name, metav1.GetOptions{})
	if err != nil {
		if k8serrors.IsNotFound(err) {
			key := strings.Join([]string{namespace, name}, "/")
			c.deletingPodObjMap.Store(key, pod)
			c.deletePodQueue.AddRateLimited(key)
			return nil, nil
		}
		klog.Errorf("failed to get pod %s/%s: %v", namespace, name, err)
		recordFailure("getPatchedPod", err)
		return nil, err
	}
	pod = updatedPod

	// Clean stale attachment IPs/LSPs from previous NAD references when a new
	// VM pod starts. This handles the stop→patch NAD→start workflow where the
	// old pod deletion was processed before the NAD change.
	// Called after pod re-fetch so getPodKubeovnNets sees current annotations.
	if isVMPod && c.config.EnableKeepVMIP {
		c.cleanStaleVMAttachmentIPs(pod, podName)
	}

	// The Pod just received its addresses, which is what a NAT gateway Pod has to be
	// initialized with. Everything derived from those addresses, including pinning a
	// dynamically allocated one into spec.lanIp, is decided by the gateway itself.
	c.enqueueVpcNatGatewayInit(pod)

	return pod, nil
}

type policyRouteMatch struct {
	match     string
	nextHopIP string
}

func policyRouteSrcMatches(podIP, nextHop string) []policyRouteMatch {
	var matches []policyRouteMatch
	nextHopV4, nextHopV6 := util.SplitStringIP(nextHop)
	nextHopV4, _, _ = strings.Cut(nextHopV4, "/")
	nextHopV6, _, _ = strings.Cut(nextHopV6, "/")
	for podAddr := range strings.SplitSeq(podIP, ",") {
		var hop string
		switch util.CheckProtocol(podAddr) {
		case kubeovnv1.ProtocolIPv4:
			hop = nextHopV4
		case kubeovnv1.ProtocolIPv6:
			hop = nextHopV6
		}
		if hop == "" {
			continue
		}
		matches = append(matches, policyRouteMatch{
			match:     fmt.Sprintf("%s.src == %s", getIPSuffix(util.CheckProtocol(podAddr)), podAddr),
			nextHopIP: hop,
		})
	}
	return matches
}

// reconcilePodPolicyRoutes returns whether any Pod address needs the Subnet gateway.
func (c *Controller) reconcilePodPolicyRoutes(pod *v1.Pod, subnet *kubeovnv1.Subnet, podIP string) (bool, error) {
	eip, snat := pod.Annotations[util.EipAnnotation], pod.Annotations[util.SnatAnnotation]
	var externalGateway string
	if c.config.EnableEipSnat && (eip != "" || snat != "") {
		cm, err := c.configMapsLister.ConfigMaps(c.config.ExternalGatewayConfigNS).Get(util.ExternalGatewayConfig)
		if err != nil {
			return false, fmt.Errorf("get external gateway config: %w", err)
		}
		externalGateway = cm.Data["external-gw-addr"]
		if externalGateway == "" {
			externalSubnet, err := c.subnetsLister.Get(c.config.ExternalGatewaySwitch)
			if err != nil {
				return false, fmt.Errorf("get external subnet %s: %w", c.config.ExternalGatewaySwitch, err)
			}
			externalGateway = externalSubnet.Spec.Gateway
			if externalGateway == "" {
				return false, errors.New("no available gateway address")
			}
		}
	}

	// Older dual-stack policies used an invalid comma-separated IPv4 match.
	if c.config.EnableEipSnat && strings.Contains(podIP, ",") {
		if err := c.deletePolicyRouteFromVpc(subnet.Spec.Vpc, util.NorthGatewayRoutePolicyPriority, "ip4.src == "+podIP); err != nil {
			return false, err
		}
	}

	var needsSubnetRoute bool
	for ip := range strings.SplitSeq(podIP, ",") {
		protocol := util.CheckProtocol(ip)
		nextHop := pod.Annotations[util.NorthGatewayAnnotation]
		if c.config.EnableEipSnat && (util.CheckProtocol(eip) == protocol || util.CheckProtocol(snat) == protocol) {
			nextHop = externalGateway
		}
		matches := policyRouteSrcMatches(ip, nextHop)
		if len(matches) == 0 {
			needsSubnetRoute = true
			if c.config.EnableEipSnat {
				if err := c.deletePolicyRouteFromVpc(subnet.Spec.Vpc, util.NorthGatewayRoutePolicyPriority,
					fmt.Sprintf("%s.src == %s", getIPSuffix(protocol), ip)); err != nil {
					return false, err
				}
			}
			continue
		}
		match := matches[0]
		if err := c.addPolicyRouteToVpc(subnet.Spec.Vpc, &kubeovnv1.PolicyRoute{
			Priority:  util.NorthGatewayRoutePolicyPriority,
			Match:     match.match,
			Action:    kubeovnv1.PolicyRouteActionReroute,
			NextHopIP: match.nextHopIP,
		}, map[string]string{"vendor": util.CniTypeName, "subnet": subnet.Name}); err != nil {
			return false, err
		}
	}
	return needsSubnetRoute, nil
}

// deleteStalePodNATs keeps only the current external address for this Pod IP.
func (c *Controller) deleteStalePodNATs(natType, externalIP, logicalIP string) error {
	nats, err := c.listNATs(c.config.ClusterRouter, natType, logicalIP, nil)
	if err != nil {
		return err
	}
	for _, nat := range nats {
		if nat.ExternalIP != externalIP {
			if err := c.deleteNat(c.config.ClusterRouter, natType, nat.ExternalIP, logicalIP); err != nil {
				return err
			}
		}
	}
	return nil
}

// do the same thing as update pod
func (c *Controller) reconcileRouteSubnets(pod *v1.Pod, needRoutePodNets []*kubeovnNet) error {
	if c.config.EnableDistributedSharedSubnet {
		if !c.ownsGlobalState() || len(needRoutePodNets) == 0 {
			return nil
		}
		return util.PatchAnnotations(c.config.KubeClient.CoreV1().Pods(pod.Namespace), pod.Name, c.distributedPodRoutePatch(pod, needRoutePodNets))
	}
	// the lb-svc pod has dependencies on Running state, check it when pod state get updated
	if err := c.checkAndReInitLbSvcPod(pod); err != nil {
		klog.Errorf("failed to init iptable rules for load-balancer pod %s/%s: %v", pod.Namespace, pod.Name, err)
	}

	if len(needRoutePodNets) == 0 {
		return nil
	}

	namespace := pod.Namespace
	name := pod.Name
	podName := c.getNameByPod(pod)

	klog.Infof("sync pod %s/%s routed", namespace, name)

	node, err := c.nodesLister.Get(pod.Spec.NodeName)
	if err != nil {
		klog.Errorf("failed to get node %s: %v", pod.Spec.NodeName, err)
		return err
	}

	portGroups, err := c.listPortGroups(map[string]string{"node": "", networkPolicyKey: ""})
	if err != nil {
		klog.Errorf("failed to list port groups: %v", err)
		return err
	}

	var nodePortGroups []string
	nodePortGroup := strings.ReplaceAll(node.Annotations[util.PortNameAnnotation], "-", ".")
	for _, pg := range portGroups {
		if pg.Name != nodePortGroup && pg.ExternalIDs["subnet"] == "" {
			nodePortGroups = append(nodePortGroups, pg.Name)
		}
	}

	var podIP string
	var subnet *kubeovnv1.Subnet
	patch := util.KVPatch{}
	for _, podNet := range needRoutePodNets {
		// in case update handler overlap the annotation when cache is not in sync
		if pod.Annotations[fmt.Sprintf(util.AllocatedAnnotationTemplate, podNet.ProviderName)] == "" {
			return fmt.Errorf("no address has been allocated to %s/%s", namespace, name)
		}

		podIP = pod.Annotations[fmt.Sprintf(util.IPAddressAnnotationTemplate, podNet.ProviderName)]
		subnet = podNet.Subnet

		// Check if pod uses nodeSwitch subnet
		if subnet.Name == c.config.NodeSwitch {
			return fmt.Errorf("NodeSwitch subnet %s is unavailable for pod", subnet.Name)
		}

		if portGroups, err = c.listPortGroups(map[string]string{"subnet": subnet.Name, "node": "", networkPolicyKey: ""}); err != nil {
			klog.Errorf("failed to list port groups: %v", err)
			return err
		}

		pgName := getOverlaySubnetsPortGroupName(subnet.Name, pod.Spec.NodeName)
		portName := ovs.PodNameToPortName(podName, pod.Namespace, podNet.ProviderName)
		subnetPortGroups := make([]string, 0, len(portGroups))
		for _, pg := range portGroups {
			if pg.Name != pgName {
				subnetPortGroups = append(subnetPortGroups, pg.Name)
			}
		}

		if (!c.config.EnableOvnLB || (subnet.Spec.EnableLb == nil || !*subnet.Spec.EnableLb)) &&
			subnet.Spec.Vpc == c.config.ClusterRouter &&
			subnet.Spec.U2OInterconnection &&
			subnet.Spec.Vlan != "" &&
			!subnet.Spec.LogicalGateway {
			// remove lsp from other port groups
			// we need to do this because the pod, e.g. a sts/vm, can be rescheduled to another node
			if len(subnetPortGroups) != 0 {
				if err := c.removePortFromPortGroups(portName, subnetPortGroups...); err != nil {
					klog.Errorf("failed to remove port %s from port groups %v: %v", portName, subnetPortGroups, err)
					return err
				}
			}
			// add lsp to the port group
			if err := c.updatePortGroupPorts(pgName, ovsdb.MutateOperationInsert, portName); err != nil {
				klog.Errorf("failed to add port to u2o port group %s: %v", pgName, err)
				return err
			}
		}

		if podIP != "" && (subnet.Spec.Vlan == "" || subnet.Spec.LogicalGateway) && subnet.Spec.Vpc == c.config.ClusterRouter {
			// remove lsp from other port groups
			// we need to do this because the pod, e.g. a sts/vm, can be rescheduled to another node
			if len(nodePortGroups) != 0 {
				if err := c.removePortFromPortGroups(portName, nodePortGroups...); err != nil {
					klog.Errorf("failed to remove port %s from port groups %v: %v", portName, nodePortGroups, err)
					return err
				}
			}
			// add lsp to the port group
			if err = c.updatePortGroupPorts(nodePortGroup, ovsdb.MutateOperationInsert, portName); err != nil {
				klog.Errorf("failed to add port %s to port group %s: %v", portName, nodePortGroup, err)
				return err
			}
			if err := c.syncServiceProxyFallbackPodPort(subnet, node.Name, portName); err != nil {
				klog.Errorf("failed to update service proxy fallback port groups for port %s: %v", portName, err)
				return err
			}

			needsSubnetRoute, err := c.reconcilePodPolicyRoutes(pod, subnet, podIP)
			if err != nil {
				klog.Errorf("failed to reconcile policy routes for pod %s/%s: %v", namespace, name, err)
				return err
			}
			if !needsSubnetRoute && subnet.Spec.GatewayType == kubeovnv1.GWDistributedType {
				if err := c.updatePortGroupPorts(pgName, ovsdb.MutateOperationDelete, portName); err != nil {
					klog.Error(err)
					return err
				}
			} else if subnet.Spec.GatewayType == kubeovnv1.GWDistributedType {
				nodeTunlIPAddr, err := getNodeTunlIP(node)
				if err != nil {
					klog.Error(err)
					return err
				}

				var added bool
				for _, nodeAddr := range nodeTunlIPAddr {
					for podAddr := range strings.SplitSeq(podIP, ",") {
						if util.CheckProtocol(nodeAddr.String()) != util.CheckProtocol(podAddr) {
							continue
						}

						// remove lsp from other port groups
						// we need to do this because the pod, e.g. a sts/vm, can be rescheduled to another node
						if len(subnetPortGroups) != 0 {
							if err := c.removePortFromPortGroups(portName, subnetPortGroups...); err != nil {
								klog.Errorf("failed to remove port %s from port groups %v: %v", portName, subnetPortGroups, err)
								return err
							}
						}
						if err := c.updatePortGroupPorts(pgName, ovsdb.MutateOperationInsert, portName); err != nil {
							klog.Errorf("failed to add port %s to port group %s: %v", portName, pgName, err)
							return err
						}

						added = true
						break
					}
					if added {
						break
					}
				}
			}

			if c.config.EnableEipSnat {
				for ipStr := range strings.SplitSeq(podIP, ",") {
					if eip := pod.Annotations[util.EipAnnotation]; util.CheckProtocol(eip) != util.CheckProtocol(ipStr) {
						if err := c.deleteNats(c.config.ClusterRouter, ovnnb.NATTypeDNATAndSNAT, ipStr); err != nil {
							klog.Errorf("failed to delete nat rules: %v", err)
							return err
						}
					} else {
						if err := c.deleteStalePodNATs(ovnnb.NATTypeDNATAndSNAT, eip, ipStr); err != nil {
							klog.Errorf("failed to delete stale nat rules: %v", err)
							return err
						}
						if err := c.updateDnatAndSnat(c.config.ClusterRouter, eip, ipStr, fmt.Sprintf("%s.%s", podName, pod.Namespace), pod.Annotations[util.MacAddressAnnotation], c.ExternalGatewayType); err != nil {
							klog.Errorf("failed to add nat rules, %v", err)
							return err
						}
					}
					if eip := pod.Annotations[util.SnatAnnotation]; util.CheckProtocol(eip) != util.CheckProtocol(ipStr) {
						if err := c.deleteNats(c.config.ClusterRouter, ovnnb.NATTypeSNAT, ipStr); err != nil {
							klog.Errorf("failed to delete nat rules: %v", err)
							return err
						}
					} else {
						if err := c.deleteStalePodNATs(ovnnb.NATTypeSNAT, eip, ipStr); err != nil {
							klog.Errorf("failed to delete stale nat rules: %v", err)
							return err
						}
						if err := c.ensureSnat(c.config.ClusterRouter, eip, ipStr); err != nil {
							klog.Errorf("failed to add nat rules, %v", err)
							return err
						}
					}
				}
			}
		}

		if pod.Annotations[fmt.Sprintf(util.ActivationStrategyTemplate, podNet.ProviderName)] != "" {
			if err := c.setLogicalSwitchPortActivationStrategy(portName, pod.Spec.NodeName); err != nil {
				klog.Errorf("failed to set activation strategy for lsp %s: %v", portName, err)
				return err
			}
		}

		patch[fmt.Sprintf(util.RoutedAnnotationTemplate, podNet.ProviderName)] = "true"
	}
	if err := util.PatchAnnotations(c.config.KubeClient.CoreV1().Pods(namespace), name, patch); err != nil {
		if k8serrors.IsNotFound(err) {
			// Sometimes pod is deleted between kube-ovn configure ovn-nb and patch pod.
			// Then we need to recycle the resource again.
			key := strings.Join([]string{namespace, name}, "/")
			c.deletingPodObjMap.Store(key, pod)
			c.deletePodQueue.AddRateLimited(key)
			return nil
		}
		klog.Errorf("failed to patch pod %s/%s: %v", namespace, name, err)
		return err
	}
	return nil
}

func (c *Controller) handleDeletePod(key string) (err error) {
	pod, ok := c.deletingPodObjMap.Load(key)
	if !ok {
		return nil
	}
	now := time.Now()
	klog.Infof("handle delete pod %s", key)
	podName := c.getNameByPod(pod)
	podKey := fmt.Sprintf("%s/%s", pod.Namespace, podName)
	changed := false
	stage := "prepare"
	released := []string{}
	var podNets []*kubeovnNet
	var ports []ovnnb.LogicalSwitchPort
	var keepIPCR, isOwnerRefToDel, isOwnerRefDeleted bool
	var ipcrToDelete []string
	var vmOrphanedPorts map[string]bool
	c.podKeyMutex.LockKey(key)
	defer func() {
		_ = c.podKeyMutex.UnlockKey(key)
		if err != nil {
			c.recorder.Eventf(pod, v1.EventTypeWarning, "PodNetworkReleaseFailed", "stage=%s error=%v", stage, err)
		} else if changed {
			details := strings.Join(released, "; ")
			if !keepIPCR {
				if networkDetails := c.podNetworkEventDetails(pod, podNets); networkDetails != "" {
					details += "; " + networkDetails
				}
			}
			c.recorder.Eventf(pod, v1.EventTypeNormal, "PodNetworkReleased", "%s", strings.TrimPrefix(details, "; "))
		}
		if err == nil {
			c.deletingPodObjMap.Delete(key)
		}
		last := time.Since(now)
		klog.Infof("take %d ms to handle delete pod %s", last.Milliseconds(), key)
	}()

	p, _ := c.podsLister.Pods(pod.Namespace).Get(pod.Name)
	if p != nil && p.UID != pod.UID {
		// Pod with same name exists, just return here
		return nil
	}
	if c.config.EnableDistributedSharedSubnet && c.config.DistributedZone != c.config.DistributedGatewayOwner {
		stage = "listLogicalSwitchPorts"
		ports, err = c.OVNNbClient.ListNormalLogicalSwitchPorts(true, map[string]string{"pod": podKey})
		if err != nil {
			return err
		}
		for _, port := range ports {
			stage = "deleteLogicalSwitchPort"
			if err = c.OVNNbClient.DeleteLogicalSwitchPort(port.Name); err != nil {
				return err
			}
			changed = true
			released = append(released, "logicalSwitchPort="+port.Name)
		}
		return nil
	}

	if aaps := pod.Annotations[util.AAPsAnnotation]; aaps != "" {
		for vipName := range strings.SplitSeq(aaps, ",") {
			if vip, err := c.virtualIpsLister.Get(vipName); err == nil {
				if vip.Spec.Namespace != pod.Namespace {
					continue
				}
				klog.Infof("enqueue update virtual parents for %s", vipName)
				c.updateVirtualParentsQueue.Add(vipName)
			}
		}
	}

	isStsPod, stsName, stsUID := isStatefulSetPod(pod)
	if isStsPod {
		if !pod.DeletionTimestamp.IsZero() {
			klog.Infof("handle deletion of sts pod %s", podKey)
			isOwnerRefToDel = isStatefulSetPodToDel(c.config.KubeClient, pod, stsName, stsUID)
			if !isOwnerRefToDel {
				klog.Infof("try keep ip for sts pod %s", podKey)
				keepIPCR = true
			}
		}
		if keepIPCR {
			stage = "checkStatefulSetOwner"
			isOwnerRefDeleted, ipcrToDelete, err = appendCheckPodNetToDel(c, pod, stsName, util.KindStatefulSet)
			if err != nil {
				klog.Error(err)
				return err
			}
			if isOwnerRefDeleted || len(ipcrToDelete) != 0 {
				klog.Infof("not keep ip for sts pod %s", podKey)
				keepIPCR = false
			}
		}
	}
	stage = "listLogicalSwitchPorts"
	ports, err = c.listNormalLogicalSwitchPorts(true, map[string]string{"pod": podKey})
	if err != nil {
		klog.Errorf("failed to list lsps of pod %s: %v", podKey, err)
		return err
	}
	stage = "releaseNetworkResources"

	var hasAliveVMSibling bool
	isVMPod, vmName := isVMPod(pod)
	if isVMPod && c.config.EnableKeepVMIP {
		// Every virt-launcher pod of the VM resolves to the same shared LSPs, so only the pods
		// the VM is actually live on may unpin them
		stage = "checkMigrateOptionsOwner"
		ownsMigrateOptions, err := c.deletedPodOwnsMigrateOptions(pod, vmName)
		if err != nil {
			klog.Error(err)
			return err
		}
		if ownsMigrateOptions {
			for _, port := range ports {
				stage = "cleanLogicalSwitchPortMigrateOptions"
				if err := c.cleanLogicalSwitchPortMigrateOptions(port.Name); err != nil {
					err = fmt.Errorf("failed to clean migrate options for vm lsp %s, %w", port.Name, err)
					klog.Error(err)
					return err
				}
			}
		} else {
			klog.Infof("skip cleaning migrate options of vm %s/%s, pod %s is not one the VM is live on", pod.Namespace, vmName, pod.Name)
		}
		if pod.DeletionTimestamp != nil {
			klog.Infof("handle deletion of vm pod %s", podKey)
			isOwnerRefToDel = c.isVMToDel(pod, vmName)
			// All launcher pods of a VMI share its LSP and IP. Even when the owner is
			// gone, a live sibling may still be using them during migration cleanup.
			stage = "listVMPodSiblings"
			siblings, listErr := c.podsLister.Pods(pod.Namespace).List(labels.Everything())
			if listErr != nil {
				klog.Errorf("failed to list pods in namespace %s: %v", pod.Namespace, listErr)
				return listErr
			}
			hasAliveVMSibling = hasAliveSiblingVMPod(siblings, pod, vmName)
			if !isOwnerRefToDel || hasAliveVMSibling {
				klog.Infof("try keep ip for vm pod %s", podKey)
				keepIPCR = true
			}
		}
		if keepIPCR {
			stage = "checkVMOwner"
			isOwnerRefDeleted, ipcrToDelete, err = appendCheckPodNetToDel(c, pod, vmName, util.KindVirtualMachineInstance)
			if err != nil {
				klog.Error(err)
				return err
			}
			if (isOwnerRefDeleted || len(ipcrToDelete) != 0) && !hasAliveVMSibling {
				klog.Infof("not keep ip for vm pod %s", podKey)
				keepIPCR = false
			}
		}
		// Detect orphaned attachment ports from NAD hotplug (KubeVirt VEP #140).
		// Compare OVN's actual ports against VM spec's desired ports.
		// These are cleaned selectively in the keepIPCR=true branch to avoid
		// deleting shared primary network LSPs during live migration.
		if keepIPCR {
			vmOrphanedPorts = c.getVMOrphanedAttachmentPorts(pod.Namespace, vmName, ports)
		}
	}

	stage = "getPodKubeovnNets"
	podNets, err = c.getPodKubeovnNets(pod)
	if err != nil {
		klog.Errorf("failed to get kube-ovn nets of pod %s: %v", podKey, err)
		return err
	}
	if keepIPCR {
		for _, port := range ports {
			switch {
			case vmOrphanedPorts[port.Name]:
				// Orphaned attachment LSP from NAD hotplug: delete and release its IP.
				stage = "getIPCR"
				ipCR, getErr := c.ipsLister.Get(port.Name)
				if getErr != nil && !k8serrors.IsNotFound(getErr) {
					klog.Errorf("failed to get ip %s: %v", port.Name, getErr)
					return getErr
				}
				klog.Infof("delete orphaned vm attachment lsp %s", port.Name)
				stage = "deleteLogicalSwitchPort"
				if err := c.deleteLogicalSwitchPort(port.Name); err != nil {
					klog.Errorf("failed to delete orphaned lsp %s: %v", port.Name, err)
					return err
				}
				changed = true
				released = append(released, "logicalSwitchPort="+port.Name)
				if k8serrors.IsNotFound(getErr) {
					continue
				}
				if ipCR.Labels[util.IPReservedLabel] != "true" {
					klog.Infof("delete orphaned vm attachment ip CR %s", ipCR.Name)
					stage = "deleteIPCR"
					if err := c.config.KubeOvnClient.KubeovnV1().IPs().Delete(context.Background(), ipCR.Name, metav1.DeleteOptions{}); err != nil {
						if !k8serrors.IsNotFound(err) {
							klog.Errorf("failed to delete ip %s: %v", ipCR.Name, err)
							return err
						}
					} else {
						changed = true
						released = append(released, fmt.Sprintf("ipCR=%s subnet=%s", ipCR.Name, ipCR.Spec.Subnet))
					}
					if subnetName := ipCR.Spec.Subnet; subnetName != "" {
						addressCount := len(c.ipam.GetPodAddress(podKey))
						c.ipam.ReleaseAddressByNic(podKey, port.Name, subnetName)
						if len(c.ipam.GetPodAddress(podKey)) < addressCount {
							changed = true
							released = append(released, fmt.Sprintf("ipam=%s subnet=%s", port.Name, subnetName))
						}
						c.enqueueSubnetStatus(subnetName, "Pod")
					}
				}
			case hasAliveVMSibling:
				klog.Infof("skip removing lsp %s from port groups: another alive virt-launcher pod exists for vm %s/%s", port.Name, pod.Namespace, vmName)
			default:
				klog.Infof("remove lsp %s from all port groups", port.Name)
				stage = "removeLogicalSwitchPortFromPortGroups"
				if err = c.removePortFromPortGroups(port.Name); err != nil {
					klog.Errorf("failed to remove lsp %s from all port groups: %v", port.Name, err)
					return err
				}
			}
		}
	} else {
		if len(ports) != 0 {
			addresses := c.ipam.GetPodAddress(podKey)
			for _, address := range addresses {
				if strings.TrimSpace(address.IP) == "" {
					continue
				}
				subnet, err := c.subnetsLister.Get(address.Subnet.Name)
				if k8serrors.IsNotFound(err) {
					continue
				} else if err != nil {
					klog.Error(err)
					return err
				}
				vpc, err := c.vpcsLister.Get(subnet.Spec.Vpc)
				if k8serrors.IsNotFound(err) {
					continue
				} else if err != nil {
					klog.Error(err)
					return err
				}

				ipSuffix := "ip4"
				if util.CheckProtocol(address.IP) == kubeovnv1.ProtocolIPv6 {
					ipSuffix = "ip6"
				}
				if err = c.deletePolicyRouteFromVpc(
					vpc.Name,
					util.NorthGatewayRoutePolicyPriority,
					fmt.Sprintf("%s.src == %s", ipSuffix, address.IP),
				); err != nil {
					klog.Errorf("failed to delete static route, %v", err)
					return err
				}

				if c.config.EnableEipSnat {
					if pod.Annotations[util.EipAnnotation] != "" {
						if err = c.deleteNat(c.config.ClusterRouter, ovnnb.NATTypeDNATAndSNAT, pod.Annotations[util.EipAnnotation], address.IP); err != nil {
							klog.Errorf("failed to delete nat rules: %v", err)
							return err
						}
					}
					if snatEip := pod.Annotations[util.SnatAnnotation]; snatEip != "" {
						if err = c.deleteNat(c.config.ClusterRouter, ovnnb.NATTypeSNAT, snatEip, address.IP); err != nil {
							klog.Errorf("failed to delete nat rules: %v", err)
							return err
						}
					}
				}
			}
		}
		for _, port := range ports {
			// when lsp is deleted, the port of pod is deleted from any port-group automatically.
			klog.Infof("delete logical switch port %s", port.Name)
			stage = "deleteLogicalSwitchPort"
			if err := c.deleteLogicalSwitchPort(port.Name); err != nil {
				klog.Errorf("failed to delete lsp %s, %v", port.Name, err)
				return err
			}
			changed = true
			released = append(released, "logicalSwitchPort="+port.Name)
		}
		klog.Infof("try release all ip address for deleting pod %s", podKey)
		for _, podNet := range podNets {
			portName := ovs.PodNameToPortName(podName, pod.Namespace, podNet.ProviderName)
			// if the OwnerRef has been deleted or is in the process of being deleted, all associated IPCRs must be cleaned up
			if (isStsPod || isVMPod) && !isOwnerRefToDel && !isOwnerRefDeleted &&
				!slices.Contains(ipcrToDelete, portName) {
				klog.Infof("skip clean ip CR %s", portName)
				continue
			}
			stage = "getIPCR"
			ipCR, err := c.ipsLister.Get(portName)
			if k8serrors.IsNotFound(err) {
				if isStsPod || isVMPod {
					continue
				}
				// Confirm the IP CR is absent before releasing the IPAM allocation.
				ipCR, err = c.config.KubeOvnClient.KubeovnV1().IPs().Get(context.Background(), portName, metav1.GetOptions{})
				if k8serrors.IsNotFound(err) {
					// FIXME: Pod cleanup can free a same-name VIP's allocation through a shared
					// NIC key, or a static reserved IP through shared owner and NIC keys.
					// The existing IP CR cleanup path can also release VIP allocations and
					// reserved IPs whose IP CRs have not yet been marked as reserved.
					for _, subnetName := range c.ipam.ReleasePodAddressByNicIfOwned(podKey, portName) {
						changed = true
						released = append(released, fmt.Sprintf("ipam=%s subnet=%s", portName, subnetName))
						c.enqueueSubnetStatus(subnetName, "Pod")
					}
					continue
				}
			}
			if err != nil {
				klog.Errorf("failed to get ip %s, %v", portName, err)
				return err
			}
			if ipCR.Labels[util.IPReservedLabel] != "true" {
				klog.Infof("delete ip CR %s", ipCR.Name)
				stage = "deleteIPCR"
				if err := c.config.KubeOvnClient.KubeovnV1().IPs().Delete(context.Background(), ipCR.Name, metav1.DeleteOptions{}); err != nil {
					if !k8serrors.IsNotFound(err) {
						klog.Errorf("failed to delete ip %s, %v", ipCR.Name, err)
						return err
					}
				} else {
					changed = true
					released = append(released, fmt.Sprintf("ipCR=%s subnet=%s", ipCR.Name, podNet.Subnet.Name))
				}
				// release ipam address after delete ip CR
				addressCount := len(c.ipam.GetPodAddress(podKey))
				c.ipam.ReleaseAddressByNic(podKey, portName, podNet.Subnet.Name)
				if len(c.ipam.GetPodAddress(podKey)) < addressCount {
					changed = true
					released = append(released, fmt.Sprintf("ipam=%s subnet=%s", portName, podNet.Subnet.Name))
				}
				// Trigger subnet status update after IPAM release
				// This is needed when IP CR is deleted without finalizer (race condition)
				c.enqueueSubnetStatus(podNet.Subnet.Name, "Pod")
			}
		}
	}
	for _, podNet := range podNets {
		// Skip non-OVN subnets for security group synchronization
		if !isOvnSubnet(podNet.Subnet) {
			continue
		}

		c.syncVirtualPortsQueue.Add(podNet.Subnet.Name)
		securityGroupAnnotation := pod.Annotations[fmt.Sprintf(util.SecurityGroupAnnotationTemplate, podNet.ProviderName)]
		if securityGroupAnnotation != "" {
			securityGroups := strings.ReplaceAll(securityGroupAnnotation, " ", "")
			for sgName := range strings.SplitSeq(securityGroups, ",") {
				if sgName != "" {
					c.syncSgPortsQueue.Add(sgName)
				}
			}
		}
	}
	return nil
}

func (c *Controller) handleUpdatePodSecurity(key string) error {
	now := time.Now()
	klog.Infof("handle add/update pod security group %s", key)

	namespace, name, err := cache.SplitMetaNamespaceKey(key)
	if err != nil {
		utilruntime.HandleError(fmt.Errorf("invalid resource key: %s", key))
		return nil
	}

	c.podKeyMutex.LockKey(key)
	defer func() {
		_ = c.podKeyMutex.UnlockKey(key)
		last := time.Since(now)
		klog.Infof("take %d ms to handle sg for pod %s", last.Milliseconds(), key)
	}()

	pod, err := c.podsLister.Pods(namespace).Get(name)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		return err
	}
	if !c.isLocalNode(pod.Spec.NodeName) {
		return nil
	}
	podName := c.getNameByPod(pod)

	podNets, err := c.getPodKubeovnNets(pod)
	if err != nil {
		klog.Errorf("failed to pod nets %v", err)
		c.recorder.Eventf(pod, v1.EventTypeWarning, "PodSecurityUpdateFailed", "stage=getPodKubeovnNets error=%v", err)
		return err
	}

	vipsMap := c.getVirtualIPs(pod, podNets)
	updatedPodNets := make([]*kubeovnNet, 0, len(podNets))

	// associated with security group
	for _, podNet := range podNets {
		// Skip non-OVN subnets (e.g., macvlan) that don't create OVN logical switch ports
		if !isOvnSubnet(podNet.Subnet) {
			continue
		}

		portSecurity := false
		if pod.Annotations[fmt.Sprintf(util.PortSecurityAnnotationTemplate, podNet.ProviderName)] == "true" {
			portSecurity = true
		}

		mac := pod.Annotations[fmt.Sprintf(util.MacAddressAnnotationTemplate, podNet.ProviderName)]
		ipStr := pod.Annotations[fmt.Sprintf(util.IPAddressAnnotationTemplate, podNet.ProviderName)]
		vips := vipsMap[fmt.Sprintf("%s.%s", podNet.Subnet.Name, podNet.ProviderName)]
		portName := ovs.PodNameToPortName(podName, namespace, podNet.ProviderName)
		if err = c.setLogicalSwitchPortSecurity(portSecurity, portName, mac, ipStr, vips); err != nil {
			klog.Errorf("failed to set security for logical switch port %s: %v", portName, err)
			c.recorder.Eventf(pod, v1.EventTypeWarning, "PodSecurityUpdateFailed", "stage=setLogicalSwitchPortSecurity error=%v", err)
			return err
		}

		c.syncVirtualPortsQueue.Add(podNet.Subnet.Name)
		securityGroupAnnotation := pod.Annotations[fmt.Sprintf(util.SecurityGroupAnnotationTemplate, podNet.ProviderName)]
		var securityGroups string
		if securityGroupAnnotation != "" {
			securityGroups = strings.ReplaceAll(securityGroupAnnotation, " ", "")
			for sgName := range strings.SplitSeq(securityGroups, ",") {
				if sgName != "" {
					c.syncSgPortsQueue.Add(sgName)
				}
			}
		}
		if err = c.reconcilePortSg(portName, securityGroups); err != nil {
			klog.Errorf("reconcilePortSg failed. %v", err)
			c.recorder.Eventf(pod, v1.EventTypeWarning, "PodSecurityUpdateFailed", "stage=reconcilePortSg error=%v", err)
			return err
		}
		updatedPodNets = append(updatedPodNets, podNet)
	}
	if len(updatedPodNets) != 0 {
		c.recorder.Eventf(pod, v1.EventTypeNormal, "PodSecurityUpdated", "%s", c.podNetworkEventDetails(pod, updatedPodNets))
	}
	return nil
}

// we send pod net generated from     k8s.v1.cni.cncf.io/networks: '[{"name": "vm-overlay", "namespace": "default", "interface": "net1"}, {"name": "vm-overlay", "namespace": "default", "interface": "net2"}]'
// there is no mac or ip address request here in the object generated from here
// interface name in providerName is used for annotation for ip address

func stalePortNetworkDetails(pod *v1.Pod, podName string, port ovnnb.LogicalSwitchPort) (string, string, error) {
	portPrefix := ovs.PodNameToPortName(podName, pod.Namespace, util.OvnProvider)
	providerName := util.OvnProvider
	if port.Name != portPrefix {
		var ok bool
		providerName, ok = strings.CutPrefix(port.Name, portPrefix+".")
		if !ok || providerName == "" {
			return "", "", fmt.Errorf("logical switch port %q does not match pod prefix %q", port.Name, portPrefix)
		}
	}
	details := fmt.Sprintf(
		"provider=%s subnet=%s ip=%s mac=%s logicalSwitchPort=%s",
		providerName,
		port.ExternalIDs["ls"],
		pod.Annotations[fmt.Sprintf(util.IPAddressAnnotationTemplate, providerName)],
		pod.Annotations[fmt.Sprintf(util.MacAddressAnnotationTemplate, providerName)],
		port.Name,
	)
	return providerName, details, nil
}

type stalePodNetworkState struct {
	ports               []string
	annotationProviders []string
	subnetsByPort       map[string]string
	details             []string
}

func collectStalePodNetworkState(pod *v1.Pod, podName string, targetPorts set.Set[string], ports []ovnnb.LogicalSwitchPort) stalePodNetworkState {
	state := stalePodNetworkState{subnetsByPort: make(map[string]string)}
	for _, port := range ports {
		if targetPorts.Contains(port.Name) {
			continue
		}
		state.ports = append(state.ports, port.Name)
		state.subnetsByPort[port.Name] = port.ExternalIDs["ls"]
		providerName, details, err := stalePortNetworkDetails(pod, podName, port)
		if err != nil {
			klog.Warning(err)
			state.details = append(state.details, fmt.Sprintf("provider=unknown subnet=%s ip= mac= logicalSwitchPort=%s", port.ExternalIDs["ls"], port.Name))
			continue
		}
		state.details = append(state.details, details)
		if providerName != util.OvnProvider {
			state.annotationProviders = append(state.annotationProviders, providerName)
		}
	}
	return state
}

func (c *Controller) syncKubeOvnNet(pod *v1.Pod, podNets []*kubeovnNet) (*v1.Pod, string, error) {
	if !c.ownsGlobalState() || !c.isLocalNode(pod.Spec.NodeName) {
		return pod, "", nil
	}
	podName := c.getNameByPod(pod)
	key := cache.NewObjectName(pod.Namespace, podName).String()
	targetPortNameList := make(set.Set[string], len(podNets))
	annotationsNeedToAdd := make(map[string]string)
	changedPodNets := []*kubeovnNet{}

	for _, podNet := range podNets {
		portName := ovs.PodNameToPortName(podName, pod.Namespace, podNet.ProviderName)
		targetPortNameList.Insert(portName)
		changed := false
		if podNet.IPRequest != "" && pod.Annotations[fmt.Sprintf(util.IPAddressAnnotationTemplate, podNet.ProviderName)] != podNet.IPRequest {
			klog.Infof("pod %s/%s use custom IP %s for provider %s", pod.Namespace, pod.Name, podNet.IPRequest, podNet.ProviderName)
			annotationsNeedToAdd[fmt.Sprintf(util.IPAddressAnnotationTemplate, podNet.ProviderName)] = podNet.IPRequest
			changed = true
		}

		if podNet.MacRequest != "" && pod.Annotations[fmt.Sprintf(util.MacAddressAnnotationTemplate, podNet.ProviderName)] != podNet.MacRequest {
			klog.Infof("pod %s/%s use custom MAC %s for provider %s", pod.Namespace, pod.Name, podNet.MacRequest, podNet.ProviderName)
			annotationsNeedToAdd[fmt.Sprintf(util.MacAddressAnnotationTemplate, podNet.ProviderName)] = podNet.MacRequest
			changed = true
		}
		if changed {
			changedPodNets = append(changedPodNets, podNet)
		}
	}

	ports, err := c.listNormalLogicalSwitchPorts(true, map[string]string{"pod": key})
	if err != nil {
		klog.Errorf("failed to list lsps of pod '%s', %v", pod.Name, err)
		return nil, "", err
	}

	staleState := collectStalePodNetworkState(pod, podName, targetPortNameList, ports)
	if len(staleState.ports) == 0 && len(annotationsNeedToAdd) == 0 {
		return pod, "", nil
	}

	for _, portNeedDel := range staleState.ports {
		klog.Infof("release port %s for pod %s", portNeedDel, podName)
		c.ipam.ReleaseAddressByNic(key, portNeedDel, staleState.subnetsByPort[portNeedDel])
		if err := c.deleteLogicalSwitchPort(portNeedDel); err != nil {
			klog.Errorf("failed to delete lsp %s, %v", portNeedDel, err)
			return nil, "", err
		}
		if err := c.config.KubeOvnClient.KubeovnV1().IPs().Delete(context.Background(), portNeedDel, metav1.DeleteOptions{}); err != nil {
			if !k8serrors.IsNotFound(err) {
				klog.Errorf("failed to delete ip %s, %v", portNeedDel, err)
				return nil, "", err
			}
		}
	}

	patch := util.KVPatch{}
	for _, providerName := range staleState.annotationProviders {
		for key := range pod.Annotations {
			if strings.HasPrefix(key, providerName) {
				patch[key] = nil
			}
		}
	}

	for key, value := range annotationsNeedToAdd {
		patch[key] = value
	}

	if len(patch) == 0 {
		return pod, strings.Join(staleState.details, "; "), nil
	}

	if err = util.PatchAnnotations(c.config.KubeClient.CoreV1().Pods(pod.Namespace), pod.Name, patch); err != nil {
		if k8serrors.IsNotFound(err) {
			return nil, "", nil
		}
		klog.Errorf("failed to clean annotations for pod %s/%s: %v", pod.Namespace, pod.Name, err)
		return nil, "", err
	}

	if pod, err = c.config.KubeClient.CoreV1().Pods(pod.Namespace).Get(context.TODO(), pod.Name, metav1.GetOptions{}); err != nil {
		if k8serrors.IsNotFound(err) {
			return nil, "", nil
		}
		klog.Errorf("failed to get pod %s/%s: %v", pod.Namespace, pod.Name, err)
		return nil, "", err
	}

	if details := c.podNetworkEventDetails(pod, changedPodNets); details != "" {
		staleState.details = append(staleState.details, details)
	}
	return pod, strings.Join(staleState.details, "; "), nil
}

func (c *Controller) podNetworkEventDetails(pod *v1.Pod, podNets []*kubeovnNet) string {
	podName := c.getNameByPod(pod)
	details := make([]string, 0, len(podNets))
	for _, podNet := range podNets {
		details = append(details, fmt.Sprintf(
			"provider=%s subnet=%s ip=%s mac=%s logicalSwitchPort=%s",
			podNet.ProviderName,
			podNet.Subnet.Name,
			pod.Annotations[fmt.Sprintf(util.IPAddressAnnotationTemplate, podNet.ProviderName)],
			pod.Annotations[fmt.Sprintf(util.MacAddressAnnotationTemplate, podNet.ProviderName)],
			ovs.PodNameToPortName(podName, pod.Namespace, podNet.ProviderName),
		))
	}
	return strings.Join(details, "; ")
}

func isStatefulSetPod(pod *v1.Pod) (bool, string, types.UID) {
	for _, owner := range pod.OwnerReferences {
		if owner.Kind == util.KindStatefulSet && strings.HasPrefix(owner.APIVersion, appsv1.SchemeGroupVersion.Group+"/") {
			if strings.HasPrefix(pod.Name, owner.Name) {
				return true, owner.Name, owner.UID
			}
		}
	}
	return false, "", ""
}

func isStatefulSetPodToDel(c kubernetes.Interface, pod *v1.Pod, statefulSetName string, statefulSetUID types.UID) bool {
	// only delete statefulset pod lsp when statefulset deleted or down scaled
	sts, err := c.AppsV1().StatefulSets(pod.Namespace).Get(context.Background(), statefulSetName, metav1.GetOptions{})
	if err != nil {
		// statefulset is deleted
		if k8serrors.IsNotFound(err) {
			klog.Infof("statefulset %s/%s has been deleted", pod.Namespace, statefulSetName)
			return true
		}
		klog.Errorf("failed to get statefulset %s/%s: %v", pod.Namespace, statefulSetName, err)
		return false
	}

	// statefulset is being deleted, or it's a newly created one
	if !sts.DeletionTimestamp.IsZero() {
		klog.Infof("statefulset %s/%s is being deleted", pod.Namespace, statefulSetName)
		return true
	}
	if sts.UID != statefulSetUID {
		klog.Infof("statefulset %s/%s is a newly created one", pod.Namespace, statefulSetName)
		return true
	}

	// down scale statefulset
	tempStrs := strings.Split(pod.Name, "-")
	numStr := tempStrs[len(tempStrs)-1]
	index, err := strconv.ParseInt(numStr, 10, 0)
	if err != nil {
		klog.Errorf("failed to parse %s to int", numStr)
		return false
	}
	// down scaled
	var startOrdinal int64
	if sts.Spec.Ordinals != nil {
		startOrdinal = int64(sts.Spec.Ordinals.Start)
	}
	if index >= startOrdinal+int64(*sts.Spec.Replicas) {
		klog.Infof("statefulset %s/%s is down scaled", pod.Namespace, statefulSetName)
		return true
	}
	return false
}

// only gc statefulset pod lsp when:
// 1. the statefulset has been deleted or is being deleted
// 2. the statefulset has been deleted and recreated
// 3. the statefulset is down scaled and the pod is not alive
func isStatefulSetPodToGC(c kubernetes.Interface, pod *v1.Pod, statefulSetName string, statefulSetUID types.UID) bool {
	sts, err := c.AppsV1().StatefulSets(pod.Namespace).Get(context.Background(), statefulSetName, metav1.GetOptions{})
	if err != nil {
		// the statefulset has been deleted
		if k8serrors.IsNotFound(err) {
			klog.Infof("statefulset %s/%s has been deleted", pod.Namespace, statefulSetName)
			return true
		}
		klog.Errorf("failed to get statefulset %s/%s: %v", pod.Namespace, statefulSetName, err)
		return false
	}

	// statefulset is being deleted
	if !sts.DeletionTimestamp.IsZero() {
		klog.Infof("statefulset %s/%s is being deleted", pod.Namespace, statefulSetName)
		return true
	}
	// the statefulset has been deleted and recreated
	if sts.UID != statefulSetUID {
		klog.Infof("statefulset %s/%s is a newly created one", pod.Namespace, statefulSetName)
		return true
	}

	// the statefulset is down scaled and the pod is not alive

	tempStrs := strings.Split(pod.Name, "-")
	numStr := tempStrs[len(tempStrs)-1]
	index, err := strconv.ParseInt(numStr, 10, 0)
	if err != nil {
		klog.Errorf("failed to parse %s to int", numStr)
		return false
	}
	// down scaled
	var startOrdinal int64
	if sts.Spec.Ordinals != nil {
		startOrdinal = int64(sts.Spec.Ordinals.Start)
	}
	if index >= startOrdinal+int64(*sts.Spec.Replicas) {
		klog.Infof("statefulset %s/%s is down scaled", pod.Namespace, statefulSetName)
		if !isPodAlive(pod) {
			// we must check whether the pod is alive because we have to consider the following case:
			// 1. the statefulset is down scaled to zero
			// 2. the lsp gc is triggered
			// 3. gc interval, e.g. 90s, is passed and the second gc is triggered
			// 4. the sts is up scaled to the original replicas
			// 5. the pod is still running and it will not be recreated
			return true
		}
	}

	return false
}

func getNodeTunlIP(node *v1.Node) ([]net.IP, error) {
	var nodeTunlIPAddr []net.IP
	nodeTunlIP := node.Annotations[util.IPAddressAnnotation]
	if nodeTunlIP == "" {
		return nil, errors.New("node has no tunnel ip annotation")
	}

	for ip := range strings.SplitSeq(nodeTunlIP, ",") {
		parsed := net.ParseIP(ip)
		if parsed == nil {
			return nil, fmt.Errorf("failed to parse tunnel IP %q on node %s", ip, node.Name)
		}
		nodeTunlIPAddr = append(nodeTunlIPAddr, parsed)
	}
	return nodeTunlIPAddr, nil
}

func getNextHopByTunnelIP(gw []net.IP) string {
	// validation check by caller
	nextHop := gw[0].String()
	if len(gw) == 2 {
		nextHop = gw[0].String() + "," + gw[1].String()
	}
	return nextHop
}

func needAllocateSubnets(pod *v1.Pod, nets []*kubeovnNet) []*kubeovnNet {
	// check if allocate from subnet is need.
	// allocate subnet when change subnet to hotplug nic
	// allocate subnet when migrate vm
	if !isPodAlive(pod) {
		return nil
	}

	if pod.Annotations == nil {
		return nets
	}

	migrate := false
	if job, ok := pod.Annotations[kubevirtv1.MigrationJobNameAnnotation]; ok &&
		pod.DeletionTimestamp.IsZero() && pod.Labels[kubevirtv1.MigrationJobLabel] != "" {
		klog.Infof("pod %s/%s is in the migration job %s", pod.Namespace, pod.Name, job)
		migrate = true
	}

	result := make([]*kubeovnNet, 0, len(nets))
	for _, n := range nets {
		if migrate || pod.Annotations[fmt.Sprintf(util.AllocatedAnnotationTemplate, n.ProviderName)] != "true" {
			result = append(result, n)
		}
	}
	return result
}

// enqueueVpcNatGatewayInit wakes the gateway initialization of a NAT gateway Pod that has just
// been given its addresses. Other Pods are ignored.
func (c *Controller) enqueueVpcNatGatewayInit(pod *v1.Pod) {
	if isVpcNatGw, vpcGwName := c.checkIsPodVpcNatGw(pod); isVpcNatGw {
		c.initVpcNatGatewayQueue.Add(vpcGwName)
	}
}

// enqueueVpcNatGatewayRestart re-runs gateway initialization when the gateway
// container starts after a restart, and keeps retrying while a gateway Pod is still
// missing the mark its init command writes on completion. Initialization is
// idempotent, and a restarted container is only observable through its ContainerID:
// a container restart cannot be triggered from a Pod exec, because PID 1 of the
// container's own namespace ignores the signals such an exec could send.
func (c *Controller) enqueueVpcNatGatewayRestart(oldPod, newPod *v1.Pod) {
	// The Pod-only checks run first: this runs on every Pod update in the cluster.
	if !natGwContainerRestarted(oldPod, newPod) && !natGwPodPendingInit(newPod) {
		return
	}
	isVpcNatGw, vpcGwName := c.checkIsPodVpcNatGw(newPod)
	if !isVpcNatGw {
		return
	}
	klog.Infof("reinitializing vpc nat gateway %s", vpcGwName)
	c.initVpcNatGatewayQueue.Add(vpcGwName)
}

// natGwPodPendingInit reports whether a gateway Pod still needs the init command. The label is
// checked first so that the Pod updates of every other workload in the cluster stop before
// touching the annotation map. The completion mark is bound to the container instance: a Pod
// that was recreated under the same name, or whose container restarted in place, carries the
// mark of an instance that is gone and has to be initialized again.
func natGwPodPendingInit(pod *v1.Pod) bool {
	if pod.Labels[util.VpcNatGatewayLabel] != "true" {
		return false
	}
	if pod.Annotations[util.VpcNatGatewayInitAnnotation] != "true" {
		return true
	}
	instanceToken := natGwPodInstanceToken(pod)
	return instanceToken != "" && pod.Annotations[util.VpcNatGatewayInitInstanceAnnotation] != instanceToken
}

// natGwContainerRestarted reports whether a new vpc-nat-gw container instance
// is running. ContainerID comes from the current CRI instance; unlike restart
// count, it is not reconstructed from previous kubelet status.
func natGwContainerRestarted(oldPod, newPod *v1.Pod) bool {
	oldID, newID := natGwContainerID(oldPod), natGwContainerID(newPod)
	return newID != "" && newID != oldID
}

func natGwContainerID(pod *v1.Pod) string {
	for _, status := range pod.Status.ContainerStatuses {
		if status.Name == "vpc-nat-gw" && status.State.Running != nil {
			return status.ContainerID
		}
	}
	return ""
}

func (c *Controller) podNeedSync(pod *v1.Pod) (bool, error) {
	// Rebuild local ports even for fully allocated/routed Pods after NB loss.
	if c.config.EnableDistributedSharedSubnet && c.isLocalNode(pod.Spec.NodeName) {
		return true, nil
	}
	// 1. check annotations
	if pod.Annotations == nil {
		return true, nil
	}
	// 2. check annotation ovn subnet
	if pod.Annotations[util.RoutedAnnotation] != "true" {
		return true, nil
	}
	// 3. check multus subnet
	attachmentNets, err := c.getPodAttachmentNet(pod)
	if err != nil {
		klog.Error(err)
		return false, err
	}

	podName := c.getNameByPod(pod)
	for _, n := range attachmentNets {
		if pod.Annotations[fmt.Sprintf(util.RoutedAnnotationTemplate, n.ProviderName)] != "true" {
			return true, nil
		}
		ipName := ovs.PodNameToPortName(podName, pod.Namespace, n.ProviderName)
		if _, err = c.ipsLister.Get(ipName); err != nil {
			if !k8serrors.IsNotFound(err) {
				err = fmt.Errorf("failed to get ip %s: %w", ipName, err)
				klog.Error(err)
				return false, err
			}
			klog.Infof("ip %s not found", ipName)
			// need to sync to create ip
			return true, nil
		}
	}
	return false, nil
}

func needRouteSubnets(pod *v1.Pod, nets []*kubeovnNet, force bool) []*kubeovnNet {
	if !isPodAlive(pod) {
		return nil
	}

	if pod.Annotations == nil {
		return nets
	}

	result := make([]*kubeovnNet, 0, len(nets))
	for _, n := range nets {
		if !isOvnSubnet(n.Subnet) {
			continue
		}

		if pod.Annotations[fmt.Sprintf(util.AllocatedAnnotationTemplate, n.ProviderName)] == "true" && pod.Spec.NodeName != "" {
			if force || pod.Annotations[fmt.Sprintf(util.RoutedAnnotationTemplate, n.ProviderName)] != "true" {
				result = append(result, n)
			}
		}
	}
	return result
}

func (c *Controller) getPodDefaultSubnet(pod *v1.Pod) (*kubeovnv1.Subnet, error) {
	// ignore to clean its ip crd in existing subnets
	ignoreSubnetNotExist := !pod.DeletionTimestamp.IsZero()

	// check pod annotations
	if lsName := pod.Annotations[util.LogicalSwitchAnnotation]; lsName != "" {
		// annotations only has one default subnet
		subnet, err := c.subnetsLister.Get(lsName)
		if err != nil {
			klog.Errorf("failed to get subnet %s: %v", lsName, err)
			if k8serrors.IsNotFound(err) {
				if ignoreSubnetNotExist {
					klog.Errorf("deleting pod %s/%s default subnet %s already not exist, gc will clean its ip cr", pod.Namespace, pod.Name, lsName)
					return nil, nil
				}
			}
			return nil, err
		}
		return subnet, nil
	}
	if poolName := strings.TrimSpace(pod.Annotations[util.IPPoolAnnotation]); poolName != "" &&
		!strings.ContainsAny(poolName, ",;") && net.ParseIP(poolName) == nil {
		pool, err := c.ippoolLister.Get(poolName)
		if err != nil {
			return nil, fmt.Errorf("failed to get ippool %s: %w", poolName, err)
		}
		subnet, err := c.subnetsLister.Get(pool.Spec.Subnet)
		if err != nil {
			return nil, fmt.Errorf("failed to get subnet %s for ippool %s: %w", pool.Spec.Subnet, poolName, err)
		}
		return subnet, nil
	}

	ns, err := c.namespacesLister.Get(pod.Namespace)
	if err != nil {
		klog.Errorf("failed to get namespace %s: %v", pod.Namespace, err)
		return nil, err
	}
	if len(ns.Annotations) == 0 {
		err = fmt.Errorf("namespace %s network annotations is empty", ns.Name)
		klog.Error(err)
		return nil, err
	}

	subnetNames := ns.Annotations[util.LogicalSwitchAnnotation]
	if subnet, err := c.getRetainedPodDefaultSubnet(pod, subnetNames); err != nil {
		klog.Error(err)
		return nil, err
	} else if subnet != nil {
		return subnet, nil
	}
	for subnetName := range strings.SplitSeq(subnetNames, ",") {
		if subnetName == "" {
			err = fmt.Errorf("namespace %s default logical switch is not found", ns.Name)
			klog.Error(err)
			return nil, err
		}
		subnet, err := c.subnetsLister.Get(subnetName)
		if err != nil {
			klog.Errorf("failed to get subnet %s: %v", subnetName, err)
			if k8serrors.IsNotFound(err) {
				if ignoreSubnetNotExist {
					klog.Errorf("deleting pod %s/%s namespace subnet %s already not exist, gc will clean its ip cr", pod.Namespace, pod.Name, subnetName)
					// ip name is unique, it is ok if any subnet release it
					// gc will handle their ip cr, if all subnets are not exist
					continue
				}
			}
			return nil, err
		}

		switch subnet.Spec.Protocol {
		case kubeovnv1.ProtocolDual:
			if subnet.Status.V6AvailableIPs.EqualInt64(0) && !c.podCanUseExcludeIPs(pod, subnet) {
				klog.Infof("there's no available ipv6 address in subnet %s, try next one", subnet.Name)
				continue
			}
			fallthrough
		case kubeovnv1.ProtocolIPv4:
			if subnet.Status.V4AvailableIPs.EqualInt64(0) && !c.podCanUseExcludeIPs(pod, subnet) {
				klog.Infof("there's no available ipv4 address in subnet %s, try next one", subnet.Name)
				continue
			}
		case kubeovnv1.ProtocolIPv6:
			if subnet.Status.V6AvailableIPs.EqualInt64(0) && !c.podCanUseExcludeIPs(pod, subnet) {
				klog.Infof("there's no available ipv6 address in subnet %s, try next one", subnet.Name)
				continue
			}
		}
		return subnet, nil
	}
	return nil, ipam.ErrNoAvailable
}

// getRetainedPodDefaultSubnet keeps an existing StatefulSet or VM allocation
// ahead of capacity-based subnet selection. Reusing an address does not require
// a free address, and newly available subnets must not move an existing workload.
func (c *Controller) getRetainedPodDefaultSubnet(pod *v1.Pod, subnetNames string) (*kubeovnv1.Subnet, error) {
	if isStatefulSet, _, _ := isStatefulSetPod(pod); !isStatefulSet {
		if isVM, _ := isVMPod(pod); !isVM || !c.config.EnableKeepVMIP {
			return nil, nil
		}
	}
	ipName := ovs.PodNameToPortName(c.getNameByPod(pod), pod.Namespace, util.OvnProvider)
	ip, err := c.ipsLister.Get(ipName)
	if k8serrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get IP %s for retained pod subnet selection: %w", ipName, err)
	}
	// A namespace subnet change still allows the pod to move to its new network.
	if ip.Spec.Subnet == "" || !slices.Contains(strings.Split(subnetNames, ","), ip.Spec.Subnet) {
		return nil, nil
	}
	subnet, err := c.subnetsLister.Get(ip.Spec.Subnet)
	if k8serrors.IsNotFound(err) && !pod.DeletionTimestamp.IsZero() {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get subnet %s for retained IP %s: %w", ip.Spec.Subnet, ipName, err)
	}
	return subnet, nil
}

func (c *Controller) podCanUseExcludeIPs(pod *v1.Pod, subnet *kubeovnv1.Subnet) bool {
	if ipAddr := pod.Annotations[util.IPAddressAnnotation]; ipAddr != "" {
		return c.checkIPsInExcludeList(ipAddr, subnet.Spec.ExcludeIps, subnet.Spec.CIDRBlock)
	}
	if ipPool := pod.Annotations[util.IPPoolAnnotation]; ipPool != "" {
		return c.checkIPsInExcludeList(ipPool, subnet.Spec.ExcludeIps, subnet.Spec.CIDRBlock)
	}

	return false
}

func (c *Controller) checkIPsInExcludeList(ips string, excludeIPs []string, cidr string) bool {
	expandedExcludeIPs := util.ExpandExcludeIPs(excludeIPs, cidr)

	for ipAddr := range strings.SplitSeq(strings.TrimSpace(ips), ",") {
		ipAddr = strings.TrimSpace(ipAddr)
		if ipAddr == "" {
			continue
		}

		for _, excludeIP := range expandedExcludeIPs {
			if util.ContainsIPs(excludeIP, ipAddr) {
				klog.V(3).Infof("IP %s is found in exclude IP %s, allowing allocation", ipAddr, excludeIP)
				return true
			}
		}
	}
	return false
}

type providerType int

const (
	providerTypeIPAM providerType = iota
	providerTypeOriginal
)

type kubeovnNet struct {
	Type               providerType
	ProviderName       string
	Subnet             *kubeovnv1.Subnet
	IsDefault          bool
	AllowLiveMigration bool
	IPRequest          string
	MacRequest         string
	NadName            string
	NadNamespace       string
	InterfaceName      string
}

func (c *Controller) getPodAttachmentNet(pod *v1.Pod) ([]*kubeovnNet, error) {
	var multusNets []*nadv1.NetworkSelectionElement
	defaultAttachNetworks := pod.Annotations[util.DefaultNetworkAnnotation]
	if defaultAttachNetworks != "" {
		attachments, err := nadutils.ParseNetworkAnnotation(defaultAttachNetworks, pod.Namespace)
		if err != nil {
			klog.Errorf("failed to parse default attach net for pod '%s', %v", pod.Name, err)
			return nil, err
		}
		multusNets = attachments
	}

	attachNetworks := pod.Annotations[nadv1.NetworkAttachmentAnnot]
	if attachNetworks != "" {
		attachments, err := nadutils.ParseNetworkAnnotation(attachNetworks, pod.Namespace)
		if err != nil {
			klog.Errorf("failed to parse attach net for pod '%s', %v", pod.Name, err)
			return nil, err
		}
		multusNets = append(multusNets, attachments...)
	}
	// only pods with attachment networks need the full subnet list; skip the
	// listing for the common case (no attachment network) to avoid allocating
	// the whole subnet set on every pod reconcile
	var subnets []*kubeovnv1.Subnet
	if len(multusNets) != 0 {
		var err error
		subnets, err = c.subnetsLister.List(labels.Everything())
		if err != nil {
			klog.Errorf("failed to list subnets: %v", err)
			return nil, err
		}
	}

	// ignore to return all existing subnets to clean its ip crd
	ignoreSubnetNotExist := !pod.DeletionTimestamp.IsZero()

	nadCounts := make(map[string]int)
	for _, attach := range multusNets {
		nadCounts[fmt.Sprintf("%s/%s", attach.Namespace, attach.Name)]++
	}

	result := make([]*kubeovnNet, 0, len(multusNets))
	for _, attach := range multusNets {
		nadKey := fmt.Sprintf("%s/%s", attach.Namespace, attach.Name)
		network, err := c.netAttachLister.NetworkAttachmentDefinitions(attach.Namespace).Get(attach.Name)
		if err != nil {
			klog.Errorf("failed to get net-attach-def %s, %v", attach.Name, err)
			if k8serrors.IsNotFound(err) && ignoreSubnetNotExist {
				// NAD deleted before pod, find subnet for cleanup
				providerName := fmt.Sprintf("%s.%s.%s", attach.Name, attach.Namespace, util.OvnProvider)
				// k8s.v1.cni.cncf.io/networks: '[{"name": "vm-overlay", "namespace": "default", "interface": "net1"}, {"name": "vm-overlay", "namespace": "default", "interface": "net2"}]'
				// will make providerName to be "vm-overlay.default.ovn.net1" and "vm-overlay.default.ovn.net2", but the subnet annotation is "vm-overlay.default.ovn"
				if nadCounts[nadKey] > 1 && attach.InterfaceRequest != "" {
					providerName = fmt.Sprintf("%s.%s", providerName, attach.InterfaceRequest)
				}

				// IPAM-only attachments (e.g. ipvlan/macvlan with ipam.type kube-ovn) bind to a
				// subnet whose provider is "<nad>.<namespace>" without the ".ovn" suffix, and the
				// add path never appends the interface name to it. Match this form as well so the
				// IP is released here instead of leaking (the periodic gc does not reclaim it).
				ipamProviderName := fmt.Sprintf("%s.%s", attach.Name, attach.Namespace)

				// if interface name is provided this means providerName will contain interface name
				// say vm-overlay.default.ovn.net1 which will not match the `provider` definition in the config object
				// for each interface then we need annotation
				// vm-overlay.default.ovn.net1.kubernetes.io/logical_switch = "subnetName" to allow it to identify correct switch to be associated with this interface
				// interfaceName is included in the name
				subnetName := pod.Annotations[fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, providerName)]
				if subnetName == "" {
					for _, subnet := range subnets {
						if subnet.Spec.Provider == providerName || subnet.Spec.Provider == ipamProviderName {
							subnetName = subnet.Name
							// use the subnet's real provider so the released IP CR name
							// (pod.namespace.provider) matches what was allocated
							providerName = subnet.Spec.Provider
							break
						}
					}
				}

				if subnetName == "" {
					klog.Errorf("deleting pod %s/%s net-attach-def %s not found and cannot determine subnet, gc will clean its ip cr", pod.Namespace, pod.Name, attach.Name)
					continue
				}

				subnet, err := c.subnetsLister.Get(subnetName)
				if err != nil {
					klog.Errorf("failed to get subnet %s, %v", subnetName, err)
					if k8serrors.IsNotFound(err) {
						klog.Errorf("deleting pod %s/%s attach subnet %s already not exist, gc will clean its ip cr", pod.Namespace, pod.Name, subnetName)
						continue
					}
					return nil, err
				}

				klog.Infof("pod %s/%s net-attach-def %s not found, using subnet %s for cleanup", pod.Namespace, pod.Name, attach.Name, subnetName)
				result = append(result, &kubeovnNet{
					Type:          providerTypeIPAM,
					ProviderName:  providerName,
					Subnet:        subnet,
					IsDefault:     util.IsDefaultNet(pod.Annotations[util.DefaultNetworkAnnotation], attach),
					NadName:       attach.Name,
					NadNamespace:  attach.Namespace,
					InterfaceName: attach.InterfaceRequest,
				})
				continue
			}
			return nil, err
		}

		if network.Spec.Config == "" {
			continue
		}

		netCfg, err := loadNetConf([]byte(network.Spec.Config))
		if err != nil {
			klog.Errorf("failed to load config of net-attach-def %s, %v", attach.Name, err)
			return nil, err
		}

		// allocate kubeovn network
		var providerName string
		if util.IsOvnNetwork(netCfg) {
			allowLiveMigration := false
			isDefault := util.IsDefaultNet(pod.Annotations[util.DefaultNetworkAnnotation], attach)

			// same logic as above we adding ifName in providerName

			// vm-overlay.default.ovn
			providerName = fmt.Sprintf("%s.%s.%s", attach.Name, attach.Namespace, util.OvnProvider)
			if nadCounts[nadKey] > 1 && attach.InterfaceRequest != "" {
				// due to interface name in request this becomes
				// vm-overlay.default.ovn.net1
				providerName = fmt.Sprintf("%s.%s", providerName, attach.InterfaceRequest)
			}
			if pod.Annotations[kubevirtv1.MigrationJobNameAnnotation] != "" {
				allowLiveMigration = true
			}

			// as a result when default subnetName i not provided then it will not match subnet spec.. as a result we find nothing and subnet is set to empty
			// key is vm-overlay.default.ovn.net1.kubernetes.io/logical_switch: vm-overlay
			subnetName := pod.Annotations[fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, providerName)]

			// helper function to try and identify correct subnet when interface name is provided in request, this is for the case when multiple attach with same NAD but different interface name and the providerName contains interface name but subnet spec does not contain it
			subnetMatches := func(subnet *kubeovnv1.Subnet, providerName, ifName string) bool {
				var subnetProviderName string
				// if providerName contains ifName, then we trim it from the providerName to match with subnet spec
				subnetProviderName, _ = strings.CutSuffix(providerName, "."+ifName)
				klog.Infof("subnet %s, subnet provider %s, providername %s, trimmed subnetprovider %s, ifName %s", subnet.Name, subnet.Spec.Provider, providerName, subnetProviderName, ifName)

				if subnet.Spec.Provider == subnetProviderName {
					klog.Infof("matched to subnet %s", subnet.Name)
					return true
				}

				return false
			}
			if subnetName == "" {
				// when ifName is provided in request, the `provider` in subnet spec will not match
				// since it does not contain substring for interface name and wrong subnet will be selected
				for _, subnet := range subnets {
					if subnetMatches(subnet, providerName, attach.InterfaceRequest) {
						subnetName = subnet.Name
						break
					}
				}
			}
			klog.V(5).Infof("found subnet %s for provider %s", subnetName, providerName)
			var subnet *kubeovnv1.Subnet
			if subnetName == "" {
				err = fmt.Errorf("provider %s is not bound to any subnet", providerName)
				if ignoreSubnetNotExist {
					klog.Errorf("deleting pod %s/%s attach %s %v, gc will clean its ip cr", pod.Namespace, pod.Name, attach.Name, err)
					continue
				}
				klog.Error(err)
				return nil, err
			}
			subnet, err = c.subnetsLister.Get(subnetName)
			if err != nil {
				klog.Errorf("failed to get subnet %s, %v", subnetName, err)
				if k8serrors.IsNotFound(err) {
					if ignoreSubnetNotExist {
						klog.Errorf("deleting pod %s/%s attach subnet %s already not exist, gc will clean its ip cr", pod.Namespace, pod.Name, subnetName)
						// just continue to next attach subnet
						// ip name is unique, so it is ok if the other subnet release it
						continue
					}
				}
				return nil, err
			}

			// we send no macrequest or ip request so these should be empty in the response here
			ret := &kubeovnNet{
				Type:               providerTypeOriginal,
				ProviderName:       providerName,
				Subnet:             subnet,
				IsDefault:          isDefault,
				AllowLiveMigration: allowLiveMigration,
				MacRequest:         attach.MacRequest,
				IPRequest:          strings.Join(attach.IPRequest, ","),
				NadName:            attach.Name,
				NadNamespace:       attach.Namespace,
				InterfaceName:      attach.InterfaceRequest,
			}
			result = append(result, ret)
		} else {
			if !isKubeOVNIPAMNetwork(netCfg) {
				continue
			}
			providerName = fmt.Sprintf("%s.%s", attach.Name, attach.Namespace)
			foundSubnet := false
			for _, subnet := range subnets {
				if subnet.Spec.Provider == providerName {
					result = append(result, &kubeovnNet{
						Type:          providerTypeIPAM,
						ProviderName:  providerName,
						Subnet:        subnet,
						MacRequest:    attach.MacRequest,
						IPRequest:     strings.Join(attach.IPRequest, ","),
						NadName:       attach.Name,
						NadNamespace:  attach.Namespace,
						InterfaceName: attach.InterfaceRequest,
					})
					foundSubnet = true
					break
				}
			}
			if !foundSubnet {
				err = fmt.Errorf("provider %s is not bound to any subnet", providerName)
				if ignoreSubnetNotExist {
					klog.Errorf("deleting pod %s/%s IPAM network %s %v, gc will clean its ip cr", pod.Namespace, pod.Name, providerName, err)
					continue
				}
				return nil, err
			}
		}
	}
	return result, nil
}

func isKubeOVNIPAMNetwork(netCfg *multustypes.DelegateNetConf) bool {
	if netCfg.Conf.IPAM.Type == util.CniTypeName {
		return true
	}
	for _, plugin := range netCfg.ConfList.Plugins {
		if plugin.IPAM.Type == util.CniTypeName {
			return true
		}
	}
	return false
}

func (c *Controller) validatePodIP(podName, subnetName, ipv4, ipv6 string) (bool, bool, error) {
	subnet, err := c.subnetsLister.Get(subnetName)
	if err != nil {
		klog.Errorf("failed to get subnet %s: %v", subnetName, err)
		return false, false, err
	}

	if subnet.Spec.Vlan == "" && subnet.Spec.Vpc == c.config.ClusterRouter {
		nodes, err := c.nodesLister.List(labels.Everything())
		if err != nil {
			klog.Errorf("failed to list nodes: %v", err)
			return false, false, err
		}

		for _, node := range nodes {
			nodeIPv4, nodeIPv6 := util.GetNodeInternalIP(*node)
			if ipv4 != "" && ipv4 == nodeIPv4 {
				klog.Errorf("IP address (%s) assigned to pod %s is the same with internal IP address of node %s, reallocating...", ipv4, podName, node.Name)
				return false, true, nil
			}
			if ipv6 != "" && ipv6 == nodeIPv6 {
				klog.Errorf("IP address (%s) assigned to pod %s is the same with internal IP address of node %s, reallocating...", ipv6, podName, node.Name)
				return true, false, nil
			}
		}
	}

	return true, true, nil
}

// acquireMacOnlyAddress allocates only a MAC address (no IP) for a pod NIC on an
// underlay subnet without a CIDR (BYO-DHCP / external DHCP). The guest obtains its
// IP from an external DHCP server. MAC allocation goes through IPAM so it is
// idempotent per NIC (no churn on retries) and the subnet/MAC are tracked, which
// prevents the GC from cleaning the pod's mac-only IP/LSP resources.
func (c *Controller) acquireMacOnlyAddress(pod *v1.Pod, podNet *kubeovnNet, key, portName string) (string, string, string, *kubeovnv1.Subnet, error) {
	klog.Infof("allocating MAC-only address for pod %s in mac-only subnet %s", key, podNet.Subnet.Name)

	// Prefer a per-interface MAC annotation, then fall back to the provider-level one.
	var macPointer *string
	if podNet.NadName != "" && podNet.NadNamespace != "" && podNet.InterfaceName != "" {
		if macStr := pod.Annotations[perInterfaceMACAnnotationKey(podNet.NadName, podNet.NadNamespace, podNet.InterfaceName)]; macStr != "" {
			if _, err := net.ParseMAC(macStr); err != nil {
				return "", "", "", podNet.Subnet, err
			}
			macPointer = &macStr
		}
	}
	if macPointer == nil {
		if annoMAC := pod.Annotations[fmt.Sprintf(util.MacAddressAnnotationTemplate, podNet.ProviderName)]; annoMAC != "" {
			if _, err := net.ParseMAC(annoMAC); err != nil {
				return "", "", "", podNet.Subnet, err
			}
			macPointer = &annoMAC
		}
	}

	_, _, mac, err := c.ipam.GetRandomAddress(key, portName, macPointer, podNet.Subnet.Name, "", nil, !podNet.AllowLiveMigration)
	if err != nil {
		klog.Errorf("failed to allocate MAC for pod %s in mac-only subnet %s: %v", key, podNet.Subnet.Name, err)
		return "", "", "", podNet.Subnet, err
	}
	return "", "", mac, podNet.Subnet, nil
}

// podNetRequestedIPFamily reads the family request from the annotation scoped to
// this provider. The default provider naturally maps to ovn.kubernetes.io/ip_family.
func podNetRequestedIPFamily(pod *v1.Pod, podNet *kubeovnNet) string {
	if pod == nil || pod.Annotations == nil {
		return ""
	}
	return util.NormalizeIPFamily(pod.Annotations[fmt.Sprintf(util.IPFamilyAnnotationTemplate, podNet.ProviderName)])
}

// validateRequestedIPFamilyForSubnet rejects requests that cannot be satisfied
// by a single-stack subnet. Dual-stack subnets are handled by family-aware IPAM.
func validateRequestedIPFamilyForSubnet(ipFamily string, subnet *kubeovnv1.Subnet) error {
	if ipFamily == "" || subnet == nil || subnet.Spec.Protocol == kubeovnv1.ProtocolDual || subnet.Spec.Protocol == kubeovnv1.ProtocolMac {
		return nil
	}
	if ipFamily != subnet.Spec.Protocol {
		return fmt.Errorf("requested ip family %s does not match subnet %s protocol %s", ipFamily, subnet.Name, subnet.Spec.Protocol)
	}
	return nil
}

// ippoolHasAvailableIPFamily checks availability for the requested family.
// Without a requested family, it keeps the existing subnet protocol behavior.
func ippoolHasAvailableIPFamily(ippool *kubeovnv1.IPPool, subnetProtocol, ipFamily string) bool {
	if ipFamily != "" {
		switch ipFamily {
		case kubeovnv1.ProtocolIPv4:
			return ippool.Status.V4AvailableIPs.Int64() != 0
		case kubeovnv1.ProtocolIPv6:
			return ippool.Status.V6AvailableIPs.Int64() != 0
		}
	}

	switch subnetProtocol {
	case kubeovnv1.ProtocolDual:
		return ippool.Status.V4AvailableIPs.Int64() != 0 && ippool.Status.V6AvailableIPs.Int64() != 0
	case kubeovnv1.ProtocolIPv4:
		return ippool.Status.V4AvailableIPs.Int64() != 0
	default:
		return ippool.Status.V6AvailableIPs.Int64() != 0
	}
}

func (c *Controller) acquireAddress(pod *v1.Pod, podNet *kubeovnNet) (string, string, string, *kubeovnv1.Subnet, error) {
	// becomes vmNAme when pod is owned by a kubevirt VM
	podName := c.getNameByPod(pod)
	key := cache.NewObjectName(pod.Namespace, podName).String()
	portName := ovs.PodNameToPortName(podName, pod.Namespace, podNet.ProviderName)

	// Handle underlay subnets without a CIDR (BYO-DHCP / external DHCP): only a MAC is
	// allocated and the guest obtains its IP from an external DHCP server.
	if podNet.Subnet.Spec.Vlan != "" && podNet.Subnet.Spec.CIDRBlock == "" {
		return c.acquireMacOnlyAddress(pod, podNet, key, portName)
	}
	requestedIPFamily := podNetRequestedIPFamily(pod, podNet)
	if err := validateRequestedIPFamilyForSubnet(requestedIPFamily, podNet.Subnet); err != nil {
		return "", "", "", podNet.Subnet, err
	}

	isStsPod, _, _ := isStatefulSetPod(pod)
	if vipName := pod.Annotations[util.VipAnnotation]; vipName != "" {
		klog.Warningf("annotation %s=%s was removed in v1.17 and is ignored, pod %s/%s gets its address from ipam, use an ippool or a static ip annotation instead",
			util.VipAnnotation, vipName, pod.Namespace, pod.Name)
	}

	var macPointer *string
	if podNet.NadName != "" && podNet.NadNamespace != "" && podNet.InterfaceName != "" {
		// will not use the mac address vm-overlay.default.kubernetes.io/mac_address.net1
		key := perInterfaceMACAnnotationKey(podNet.NadName, podNet.NadNamespace, podNet.InterfaceName)
		if macStr := pod.Annotations[key]; macStr != "" {
			if _, err := net.ParseMAC(macStr); err != nil {
				return "", "", "", podNet.Subnet, err
			}
			macPointer = &macStr
		}
	}

	if macPointer == nil && isOvnSubnet(podNet.Subnet) {
		annoMAC := pod.Annotations[fmt.Sprintf(util.MacAddressAnnotationTemplate, podNet.ProviderName)]
		if annoMAC != "" {
			if _, err := net.ParseMAC(annoMAC); err != nil {
				return "", "", "", podNet.Subnet, err
			}
			macPointer = &annoMAC
		}
	} else if macPointer == nil {
		macPointer = new("")
	}

	var nsNets []*kubeovnNet
	ippoolStr := pod.Annotations[fmt.Sprintf(util.IPPoolAnnotationTemplate, podNet.ProviderName)]
	subnetStr := pod.Annotations[fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, podNet.ProviderName)]

	// Prepare nsNets based on subnet annotation
	var err error
	if subnetStr != "" {
		nsNets = []*kubeovnNet{podNet}
	} else if nsNets, err = c.getNsAvailableSubnets(pod, podNet); err != nil {
		klog.Errorf("failed to get available subnets for pod %s/%s, %v", pod.Namespace, pod.Name, err)
		return "", "", "", podNet.Subnet, err
	}

	if ippoolStr == "" && podNet.IsDefault {
		// no ippool specified by pod annotation, use namespace ippools or ippools in the subnet specified by pod annotation
		ns, err := c.namespacesLister.Get(pod.Namespace)
		if err != nil {
			klog.Errorf("failed to get namespace %s: %v", pod.Namespace, err)
			return "", "", "", podNet.Subnet, err
		}
		subnetNames := make([]string, 0, len(nsNets))
		for _, net := range nsNets {
			if net.Subnet.Name == subnetStr {
				// allocate from ippools in the subnet specified by pod annotation
				podNet.Subnet = net.Subnet
				subnetNames = []string{net.Subnet.Name}
				break
			}
			subnetNames = append(subnetNames, net.Subnet.Name)
		}

		if subnetStr == "" || slices.Contains(subnetNames, subnetStr) {
			// no subnet specified by pod annotation or specified subnet is in namespace subnets
			if ipPoolList, ok := ns.Annotations[util.IPPoolAnnotation]; ok {
				for ipPoolName := range strings.SplitSeq(ipPoolList, ",") {
					ippool, err := c.ippoolLister.Get(ipPoolName)
					if err != nil {
						klog.Errorf("failed to get ippool %s: %v", ipPoolName, err)
						return "", "", "", podNet.Subnet, err
					}

					if !ippoolHasAvailableIPFamily(ippool, podNet.Subnet.Spec.Protocol, requestedIPFamily) {
						continue
					}

					for _, net := range nsNets {
						if net.Subnet.Name == ippool.Spec.Subnet && slices.Contains(subnetNames, net.Subnet.Name) {
							ippoolStr = ippool.Name
							podNet.Subnet = net.Subnet
							break
						}
					}
					if ippoolStr != "" {
						break
					}
				}
				if ippoolStr == "" {
					klog.Infof("no available ippool in subnet(s) %s for pod %s/%s", strings.Join(subnetNames, ","), pod.Namespace, pod.Name)
					return "", "", "", podNet.Subnet, ipam.ErrNoAvailable
				}
			}
		}
	}

	// will be subnet.namespace.interface.ovn.kubernetes.io/ip_address in case of multiple interfaces with
	// interface name provided or subnet.namespace.ovn.kubernetes.io/ip_address in case of single interface or multiple interfaces without interface name provided
	if pod.Annotations[fmt.Sprintf(util.IPAddressAnnotationTemplate, podNet.ProviderName)] == "" &&
		ippoolStr == "" {
		// check new IP annotation
		if podNet.NadName != "" && podNet.NadNamespace != "" && podNet.InterfaceName != "" {
			// subnet.namespace.kubernetes.io/ip_address.ifName = ipAddress
			annoKey := perInterfaceIPAnnotationKey(podNet.NadName, podNet.NadNamespace, podNet.InterfaceName)
			if ipStr := pod.Annotations[annoKey]; ipStr != "" {
				return c.acquireStaticAddressHelper(pod, podNet, portName, macPointer, ippoolStr, nsNets, isStsPod, key, requestedIPFamily)
			}
		}

		var skippedAddrs []string
		for {
			ipv4, ipv6, mac, err := c.ipam.GetRandomAddressWithFamily(key, portName, macPointer, podNet.Subnet.Name, "", requestedIPFamily, skippedAddrs, !podNet.AllowLiveMigration)
			if err != nil {
				klog.Error(err)
				return "", "", "", podNet.Subnet, err
			}
			ipv4OK, ipv6OK, err := c.validatePodIP(pod.Name, podNet.Subnet.Name, ipv4, ipv6)
			if err != nil {
				klog.Error(err)
				return "", "", "", podNet.Subnet, err
			}
			if ipv4OK && ipv6OK {
				return ipv4, ipv6, mac, podNet.Subnet, nil
			}

			if !ipv4OK {
				skippedAddrs = append(skippedAddrs, ipv4)
			}
			if !ipv6OK {
				skippedAddrs = append(skippedAddrs, ipv6)
			}
		}
	}

	return c.acquireStaticAddressHelper(pod, podNet, portName, macPointer, ippoolStr, nsNets, isStsPod, key, requestedIPFamily)
}

func (c *Controller) acquireStaticAddressHelper(pod *v1.Pod, podNet *kubeovnNet, portName string, macPointer *string, ippoolStr string, nsNets []*kubeovnNet, isStsPod bool, key, requestedIPFamily string) (string, string, string, *kubeovnv1.Subnet, error) {
	var v4IP, v6IP, mac string
	var err error

	// Static allocate
	if podNet.NadName != "" && podNet.NadNamespace != "" && podNet.InterfaceName != "" {
		annotationKey := perInterfaceIPAnnotationKey(podNet.NadName, podNet.NadNamespace, podNet.InterfaceName)
		if ipStr := pod.Annotations[annotationKey]; ipStr != "" {
			for _, net := range nsNets {
				v4IP, v6IP, mac, err = c.acquireStaticAddress(key, portName, ipStr, macPointer, net.Subnet.Name, net.AllowLiveMigration, requestedIPFamily)
				if err == nil {
					return v4IP, v6IP, mac, net.Subnet, nil
				}
			}
			return v4IP, v6IP, mac, podNet.Subnet, err
		}
	}

	if ipStr := pod.Annotations[fmt.Sprintf(util.IPAddressAnnotationTemplate, podNet.ProviderName)]; ipStr != "" {
		for _, net := range nsNets {
			v4IP, v6IP, mac, err = c.acquireStaticAddress(key, portName, ipStr, macPointer, net.Subnet.Name, net.AllowLiveMigration, requestedIPFamily)
			if err == nil {
				return v4IP, v6IP, mac, net.Subnet, nil
			}
		}
		return v4IP, v6IP, mac, podNet.Subnet, err
	}

	// IPPool allocate
	if ippoolStr != "" {
		var ipPool []string
		if strings.ContainsRune(ippoolStr, ';') {
			ipPool = strings.Split(ippoolStr, ";")
		} else {
			ipPool = strings.Split(ippoolStr, ",")
			if len(ipPool) == 2 && util.CheckProtocol(ipPool[0]) != util.CheckProtocol(ipPool[1]) {
				ipPool = []string{ippoolStr}
			}
		}
		for i, ip := range ipPool {
			ipPool[i] = strings.TrimSpace(ip)
		}

		if len(ipPool) == 1 && (!strings.ContainsRune(ipPool[0], ',') && net.ParseIP(ipPool[0]) == nil) {
			var skippedAddrs []string
			pool, err := c.ippoolLister.Get(ipPool[0])
			if err != nil {
				klog.Errorf("failed to get ippool %s: %v", ipPool[0], err)
				return "", "", "", podNet.Subnet, err
			}
			for {
				ipv4, ipv6, mac, err := c.ipam.GetRandomAddressWithFamily(key, portName, macPointer, pool.Spec.Subnet, ipPool[0], requestedIPFamily, skippedAddrs, !podNet.AllowLiveMigration)
				if err != nil {
					klog.Error(err)
					return "", "", "", podNet.Subnet, err
				}
				ipv4OK, ipv6OK, err := c.validatePodIP(pod.Name, podNet.Subnet.Name, ipv4, ipv6)
				if err != nil {
					klog.Error(err)
					return "", "", "", podNet.Subnet, err
				}
				if ipv4OK && ipv6OK {
					return ipv4, ipv6, mac, podNet.Subnet, nil
				}

				if !ipv4OK {
					skippedAddrs = append(skippedAddrs, ipv4)
				}
				if !ipv6OK {
					skippedAddrs = append(skippedAddrs, ipv6)
				}
			}
		}

		if !isStsPod {
			for _, net := range nsNets {
				for _, staticIP := range ipPool {
					var checkIP string
					ipProtocol := util.CheckProtocol(staticIP)
					if ipProtocol == kubeovnv1.ProtocolDual {
						checkIP = strings.Split(staticIP, ",")[0]
					} else {
						checkIP = staticIP
					}

					if assignedPod, ok := c.ipam.IsIPAssignedToOtherPod(checkIP, net.Subnet.Name, key); ok {
						klog.Errorf("static address %s for %s has been assigned to %s", staticIP, key, assignedPod)
						err = ipam.ErrConflict
						continue
					}

					v4IP, v6IP, mac, err = c.acquireStaticAddress(key, portName, staticIP, macPointer, net.Subnet.Name, net.AllowLiveMigration, requestedIPFamily)
					if err == nil {
						return v4IP, v6IP, mac, net.Subnet, nil
					}
				}
			}
			klog.Errorf("acquire address from ippool %s for %s failed, %v", ippoolStr, key, err)
			if err != nil {
				return "", "", "", podNet.Subnet, err
			}
		} else {
			tempStrs := strings.Split(pod.Name, "-")
			numStr := tempStrs[len(tempStrs)-1]
			index, _ := strconv.Atoi(numStr)

			if index < len(ipPool) {
				for _, net := range nsNets {
					v4IP, v6IP, mac, err = c.acquireStaticAddress(key, portName, ipPool[index], macPointer, net.Subnet.Name, net.AllowLiveMigration, requestedIPFamily)
					if err == nil {
						return v4IP, v6IP, mac, net.Subnet, nil
					}
				}
				klog.Errorf("acquire address %s for %s failed, %v", ipPool[index], key, err)
				if err != nil {
					return "", "", "", podNet.Subnet, err
				}
			}
		}
	}
	klog.Errorf("allocate address for %s failed, return NoAvailableAddress", key)
	return "", "", "", podNet.Subnet, ipam.ErrNoAvailable
}

func (c *Controller) acquireStaticAddress(key, nicName, ip string, mac *string, subnet string, liveMigration bool, requestedIPFamily string) (string, string, string, error) {
	var v4IP, v6IP, macStr string
	var err error
	for ipStr := range strings.SplitSeq(ip, ",") {
		if net.ParseIP(ipStr) == nil {
			return "", "", "", fmt.Errorf("failed to parse IP %s", ipStr)
		}
	}

	if v4IP, v6IP, macStr, err = c.ipam.GetStaticAddressWithFamily(key, nicName, ip, mac, subnet, requestedIPFamily, !liveMigration); err != nil {
		klog.Errorf("failed to get static ip %v, mac %v, subnet %v, err %v", ip, mac, subnet, err)
		return "", "", "", err
	}
	return v4IP, v6IP, macStr, nil
}

func appendCheckPodNetToDel(c *Controller, pod *v1.Pod, ownerRefName, ownerRefKind string) (bool, []string, error) {
	// subnet for ns has been changed, and statefulset/vm pod's ip is not in the range of subnet's cidr anymore
	podNs, err := c.namespacesLister.Get(pod.Namespace)
	if err != nil {
		klog.Errorf("failed to get namespace %s, %v", pod.Namespace, err)
		return false, nil, err
	}

	var ownerRefAnnotations map[string]string
	switch ownerRefKind {
	case util.KindStatefulSet:
		ss, err := c.config.KubeClient.AppsV1().StatefulSets(pod.Namespace).Get(context.Background(), ownerRefName, metav1.GetOptions{})
		if err != nil {
			if k8serrors.IsNotFound(err) {
				klog.Infof("Statefulset %s is not found", ownerRefName)
				return true, nil, nil
			}
			klog.Errorf("failed to get StatefulSet %s, %v", ownerRefName, err)
			return false, nil, err
		}
		if ss.Spec.Template.Annotations != nil {
			ownerRefAnnotations = ss.Spec.Template.Annotations
		}

	case util.KindVirtualMachineInstance:
		vm, err := c.config.KubevirtClient.VirtualMachine(pod.Namespace).Get(context.Background(), ownerRefName, metav1.GetOptions{})
		if k8serrors.IsNotFound(err) {
			vmi, vmiErr := c.config.KubevirtClient.VirtualMachineInstance(pod.Namespace).Get(context.Background(), ownerRefName, metav1.GetOptions{})
			if k8serrors.IsNotFound(vmiErr) {
				return true, nil, nil
			}
			if vmiErr != nil {
				klog.Errorf("failed to get VirtualMachineInstance %s, %v", ownerRefName, vmiErr)
				return false, nil, vmiErr
			}
			if !vmi.DeletionTimestamp.IsZero() {
				return true, nil, nil
			}
			ownerRefAnnotations = vmi.Annotations
			break
		}
		if err != nil {
			klog.Errorf("failed to get VirtualMachine %s, %v", ownerRefName, err)
			return false, nil, err
		}
		if vm.Spec.Template != nil &&
			vm.Spec.Template.ObjectMeta.Annotations != nil {
			ownerRefAnnotations = vm.Spec.Template.ObjectMeta.Annotations
		}
	}

	var ipcrToDelete []string
	if defaultIPCRName := appendCheckPodNonMultusNetToDel(c, pod, ownerRefName, ownerRefAnnotations, podNs); defaultIPCRName != "" {
		ipcrToDelete = append(ipcrToDelete, defaultIPCRName)
	}

	if multusIPCRNames := appendCheckPodMultusNetToDel(c, pod, ownerRefName, ownerRefAnnotations); len(multusIPCRNames) != 0 {
		ipcrToDelete = append(ipcrToDelete, multusIPCRNames...)
	}

	return false, ipcrToDelete, nil
}

func appendCheckPodNonMultusNetToDel(c *Controller, pod *v1.Pod, ownerRefName string, ownerRefAnnotations map[string]string, podNs *v1.Namespace) string {
	podDefaultSwitch := strings.TrimSpace(pod.Annotations[util.LogicalSwitchAnnotation])
	if podDefaultSwitch != "" {
		ownerRefSubnet := ownerRefAnnotations[util.LogicalSwitchAnnotation]
		defaultIPCRName := ovs.PodNameToPortName(ownerRefName, pod.Namespace, util.OvnProvider)
		if ownerRefSubnet == "" {
			nsSubnetNames := podNs.Annotations[util.LogicalSwitchAnnotation]
			// check if pod use the subnet of its ns
			if nsSubnetNames != "" && !slices.Contains(strings.Split(nsSubnetNames, ","), podDefaultSwitch) {
				klog.Infof("ns %s annotation subnet is %s, which is inconstant with subnet for pod %s, delete pod", pod.Namespace, nsSubnetNames, pod.Name)
				return defaultIPCRName
			}
		} else {
			podIP := pod.Annotations[util.IPAddressAnnotation]
			if shouldCleanPodNet(c, pod, ownerRefName, ownerRefSubnet, podDefaultSwitch, podIP) {
				return defaultIPCRName
			}
		}
	}
	return ""
}

func appendCheckPodMultusNetToDel(c *Controller, pod *v1.Pod, ownerRefName string, ownerRefAnnotations map[string]string) []string {
	var multusIPCRNames []string
	attachmentNets, _ := c.getPodAttachmentNet(pod)
	for _, attachmentNet := range attachmentNets {
		ipCRName := ovs.PodNameToPortName(ownerRefName, pod.Namespace, attachmentNet.ProviderName)
		podSwitch := strings.TrimSpace(pod.Annotations[fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, attachmentNet.ProviderName)])
		ownerRefSubnet := ownerRefAnnotations[fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, attachmentNet.ProviderName)]
		podIP := pod.Annotations[fmt.Sprintf(util.IPAddressAnnotationTemplate, attachmentNet.ProviderName)]
		if shouldCleanPodNet(c, pod, ownerRefName, ownerRefSubnet, podSwitch, podIP) {
			multusIPCRNames = append(multusIPCRNames, ipCRName)
		}
	}
	return multusIPCRNames
}

func shouldCleanPodNet(c *Controller, pod *v1.Pod, ownerRefName, ownerRefSubnet, podSwitch, podIP string) bool {
	// subnet cidr has been changed, and statefulset pod's ip is not in the range of subnet's cidr anymore
	podSubnet, err := c.subnetsLister.Get(podSwitch)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			klog.Infof("subnet %s not found for pod %s/%s, not auto clean ip", podSwitch, pod.Namespace, pod.Name)
			return false
		}
		klog.Errorf("failed to get subnet %s, %v, not auto clean ip", podSwitch, err)
		return false
	}
	if podSubnet == nil {
		// TODO: remove: CRD get interface will return a nil subnet ?
		klog.Errorf("pod %s/%s subnet %s is nil, not auto clean ip", pod.Namespace, pod.Name, podSwitch)
		return false
	}
	if podIP == "" {
		// delete pod just after it created < 1ms
		klog.Infof("pod %s/%s annotaions has no ip address, not auto clean ip", pod.Namespace, pod.Name)
		return false
	}
	podSubnetCidr := podSubnet.Spec.CIDRBlock
	if podSubnetCidr == "" {
		// subnet spec cidr changed by user
		klog.Errorf("invalid pod subnet %s empty cidr %s, not auto clean ip", podSwitch, podSubnetCidr)
		return false
	}
	if !util.CIDRContainIP(podSubnetCidr, podIP) {
		klog.Infof("pod's ip %s is not in the range of subnet %s, delete pod", podIP, podSubnet.Name)
		return true
	}
	// subnet of ownerReference(sts/vm) has been changed, it needs to handle delete pod and create port on the new logical switch
	if ownerRefSubnet != "" && podSubnet.Name != ownerRefSubnet {
		klog.Infof("Subnet of owner %s has been changed from %s to %s, delete pod %s/%s", ownerRefName, podSubnet.Name, ownerRefSubnet, pod.Namespace, pod.Name)
		return true
	}

	return false
}

// getVMOrphanedAttachmentPorts finds OVN ports that belong to the VM but are
// no longer desired by the VM's current spec (e.g., KubeVirt NAD hotplug).
// It compares OVN's actual ports (existingPorts) against the VM spec's desired
// ports, rather than relying on pod annotations which may be stale or incomplete.
func (c *Controller) getVMOrphanedAttachmentPorts(namespace, vmName string, existingPorts []ovnnb.LogicalSwitchPort) map[string]bool {
	vm, err := c.config.KubevirtClient.VirtualMachine(namespace).Get(context.Background(), vmName, metav1.GetOptions{})
	if err != nil {
		klog.Errorf("failed to get vm %s/%s for orphaned port detection: %v", namespace, vmName, err)
		return nil
	}

	if vm.Spec.Template == nil {
		return nil
	}

	// Build expected port names from VM spec in a single pass (pattern from gc.go:1108-1145)
	expectedPorts := make(map[string]bool)
	defaultMultus := false
	hasMultusNetwork := false
	for _, network := range vm.Spec.Template.Spec.Networks {
		if network.Multus == nil {
			continue
		}
		if network.Multus.Default {
			defaultMultus = true
		}
		if network.Multus.NetworkName != "" {
			hasMultusNetwork = true
			items := strings.Split(network.Multus.NetworkName, "/")
			if len(items) != 2 {
				items = []string{namespace, items[0]}
			}
			provider := fmt.Sprintf("%s.%s.%s", items[1], items[0], util.OvnProvider)
			expectedPorts[ovs.PodNameToPortName(vmName, namespace, provider)] = true
		}
	}
	if !defaultMultus {
		expectedPorts[ovs.PodNameToPortName(vmName, namespace, util.OvnProvider)] = true
	}

	// If VM spec has no multus networks, skip detection to avoid
	// false positives for VMs that only use template annotations.
	if !hasMultusNetwork {
		return nil
	}

	// Find orphaned: ports in OVN but not in expected
	orphanedPorts := make(map[string]bool)
	for _, port := range existingPorts {
		if !expectedPorts[port.Name] {
			klog.Infof("OVN port %s for vm %s/%s is not in VM spec, marking as orphaned",
				port.Name, namespace, vmName)
			orphanedPorts[port.Name] = true
		}
	}

	if len(orphanedPorts) == 0 {
		return nil
	}
	return orphanedPorts
}

// cleanStaleVMAttachmentIPs removes IP CRs and OVN LSPs that belong to
// this VM but are not part of the current pod's networks. This handles
// the stop→patch NAD→start workflow where the old pod deletion was
// processed before the NAD change, leaving stale attachment resources.
func (c *Controller) cleanStaleVMAttachmentIPs(pod *v1.Pod, podName string) {
	podKey := fmt.Sprintf("%s/%s", pod.Namespace, podName)

	// List existing LSPs first (cheap OVN query) to bail out early if none exist
	ports, err := c.listNormalLogicalSwitchPorts(true, map[string]string{"pod": podKey})
	if err != nil {
		klog.Errorf("failed to list lsps of vm %s for stale cleanup: %v", podKey, err)
		return
	}
	if len(ports) == 0 {
		return
	}

	// Build current port names from the pod's full network list
	podNets, err := c.getPodKubeovnNets(pod)
	if err != nil {
		klog.Errorf("failed to get kube-ovn nets of pod %s for stale cleanup: %v", podKey, err)
		return
	}
	currentPorts := make(map[string]bool, len(podNets)+1)
	for _, podNet := range podNets {
		currentPorts[ovs.PodNameToPortName(podName, pod.Namespace, podNet.ProviderName)] = true
	}
	currentPorts[ovs.PodNameToPortName(podName, pod.Namespace, util.OvnProvider)] = true

	for _, port := range ports {
		if currentPorts[port.Name] {
			continue
		}
		klog.Infof("cleaning stale vm attachment lsp %s (not in current pod networks)", port.Name)
		if err := c.deleteLogicalSwitchPort(port.Name); err != nil {
			klog.Errorf("failed to delete stale lsp %s, skipping IP cleanup to avoid inconsistency: %v", port.Name, err)
			continue
		}

		ipCR, err := c.ipsLister.Get(port.Name)
		if err != nil {
			if !k8serrors.IsNotFound(err) {
				klog.Errorf("failed to get ip %s: %v", port.Name, err)
			}
			continue
		}
		if ipCR.Labels[util.IPReservedLabel] != "true" {
			klog.Infof("deleting stale vm attachment ip CR %s", ipCR.Name)
			if err := c.config.KubeOvnClient.KubeovnV1().IPs().Delete(context.Background(), ipCR.Name, metav1.DeleteOptions{}); err != nil {
				if !k8serrors.IsNotFound(err) {
					klog.Errorf("failed to delete ip %s: %v", ipCR.Name, err)
				}
			}
			if subnetName := ipCR.Spec.Subnet; subnetName != "" {
				c.ipam.ReleaseAddressByNic(podKey, port.Name, subnetName)
				c.enqueueSubnetStatus(subnetName, "Pod")
			}
		}
	}
}

func isVMPod(pod *v1.Pod) (bool, string) {
	for _, owner := range pod.OwnerReferences {
		// The name of vmi is consistent with vm's name.
		if owner.Kind == util.KindVirtualMachineInstance &&
			strings.HasPrefix(owner.APIVersion, kubevirtv1.SchemeGroupVersion.Group+"/") {
			return true, owner.Name
		}
	}
	return false, ""
}

// hasAliveSiblingVMPod reports whether pods contains any alive virt-launcher
// pod owned by the same VMI as deletedPod.
// A live sibling keeps the shared LSP, IP CR, and IPAM address in use, as well
// as the LSP's port-group memberships, during migration pod cleanup.
func hasAliveSiblingVMPod(pods []*v1.Pod, deletedPod *v1.Pod, vmName string) bool {
	ownerUID := vmiPodOwnerUID(deletedPod, vmName)
	for _, p := range pods {
		if p == nil || p.Name == deletedPod.Name {
			continue
		}
		if !isAliveVMPod(p, vmName) {
			continue
		}
		if siblingUID := vmiPodOwnerUID(p, vmName); ownerUID != "" && siblingUID != "" && siblingUID != ownerUID {
			continue
		}
		return true
	}
	return false
}

func isAliveVMPod(pod *v1.Pod, vmName string) bool {
	if pod == nil {
		return false
	}
	isVM, name := isVMPod(pod)
	return isVM && name == vmName && isPodAlive(pod)
}

func vmiPodOwnerUID(pod *v1.Pod, vmName string) types.UID {
	for _, owner := range pod.OwnerReferences {
		if owner.Kind == util.KindVirtualMachineInstance && owner.Name == vmName &&
			strings.HasPrefix(owner.APIVersion, kubevirtv1.SchemeGroupVersion.Group+"/") {
			return owner.UID
		}
	}
	return ""
}

func isOwnsByTheVM(vmi metav1.Object) (bool, string) {
	for _, owner := range vmi.GetOwnerReferences() {
		if owner.Kind == util.KindVirtualMachine &&
			strings.HasPrefix(owner.APIVersion, kubevirtv1.SchemeGroupVersion.Group+"/") {
			return true, owner.Name
		}
	}
	return false, ""
}

func (c *Controller) isVMToDel(pod *v1.Pod, vmiName string) bool {
	var (
		vmiAlive bool
		vmName   string
	)
	// The vmi is also deleted when pod is deleted, only left vm exists.
	vmi, err := c.config.KubevirtClient.VirtualMachineInstance(pod.Namespace).Get(context.Background(), vmiName, metav1.GetOptions{})
	if err != nil {
		if k8serrors.IsNotFound(err) {
			vmiAlive = false
			// The name of vmi is consistent with vm's name.
			vmName = vmiName
			klog.ErrorS(err, "failed to get vmi, will try to get the vm directly", "name", vmiName)
		} else {
			klog.ErrorS(err, "failed to get vmi", "name", vmiName)
			return false
		}
	} else {
		var ownsByVM bool
		ownsByVM, vmName = isOwnsByTheVM(vmi)
		if !ownsByVM && !vmi.DeletionTimestamp.IsZero() {
			klog.Infof("ephemeral vmi %s is deleting", vmiName)
			return true
		}
		vmiAlive = vmi.DeletionTimestamp.IsZero()
	}

	if vmiAlive {
		return false
	}

	vm, err := c.config.KubevirtClient.VirtualMachine(pod.Namespace).Get(context.Background(), vmName, metav1.GetOptions{})
	if err != nil {
		// the vm has gone
		if k8serrors.IsNotFound(err) {
			klog.ErrorS(err, "failed to get vm", "name", vmName)
			return true
		}
		klog.ErrorS(err, "failed to get vm", "name", vmName)
		return false
	}

	if !vm.DeletionTimestamp.IsZero() {
		klog.Infof("vm %s is deleting", vmName)
		return true
	}
	return false
}

func (c *Controller) getNameByPod(pod *v1.Pod) string {
	if c.config.EnableKeepVMIP {
		if isVMPod, vmName := isVMPod(pod); isVMPod {
			return vmName
		}
	}
	return pod.Name
}

// When subnet's v4availableIPs is 0 but still there's available ip in exclude-ips, the static ip in exclude-ips can be allocated normal.
func (c *Controller) getNsAvailableSubnets(pod *v1.Pod, podNet *kubeovnNet) ([]*kubeovnNet, error) {
	// keep the annotation subnet of the pod in first position
	result := []*kubeovnNet{podNet}

	ns, err := c.namespacesLister.Get(pod.Namespace)
	if err != nil {
		klog.Errorf("failed to get namespace %s, %v", pod.Namespace, err)
		return nil, err
	}
	if ns.Annotations == nil {
		return []*kubeovnNet{}, nil
	}

	subnetNames := ns.Annotations[util.LogicalSwitchAnnotation]
	for subnetName := range strings.SplitSeq(subnetNames, ",") {
		if subnetName == "" || subnetName == podNet.Subnet.Name {
			continue
		}
		subnet, err := c.subnetsLister.Get(subnetName)
		if err != nil {
			klog.Errorf("failed to get subnet %v", err)
			return nil, err
		}

		result = append(result, &kubeovnNet{
			Type:         providerTypeOriginal,
			ProviderName: subnet.Spec.Provider,
			Subnet:       subnet,
		})
	}

	return result, nil
}

func getPodType(pod *v1.Pod) string {
	if ok, _, _ := isStatefulSetPod(pod); ok {
		return util.KindStatefulSet
	}

	if isVMPod, _ := isVMPod(pod); isVMPod {
		return util.KindVirtualMachine
	}
	return ""
}

func (c *Controller) getVirtualIPs(pod *v1.Pod, podNets []*kubeovnNet) map[string]string {
	vipsListMap := make(map[string][]string)
	var vipNamesList []string
	for vipName := range strings.SplitSeq(strings.TrimSpace(pod.Annotations[util.AAPsAnnotation]), ",") {
		if vipName = strings.TrimSpace(vipName); vipName == "" {
			continue
		}
		if !slices.Contains(vipNamesList, vipName) {
			vipNamesList = append(vipNamesList, vipName)
		} else {
			continue
		}
		vip, err := c.virtualIpsLister.Get(vipName)
		if err != nil {
			klog.Errorf("failed to get vip %s, %v", vipName, err)
			continue
		}
		if vip.Spec.Namespace != pod.Namespace || (vip.Status.V4ip == "" && vip.Status.V6ip == "") {
			continue
		}
		for _, podNet := range podNets {
			if podNet.Subnet.Name == vip.Spec.Subnet {
				key := fmt.Sprintf("%s.%s", podNet.Subnet.Name, podNet.ProviderName)
				vipsList := vipsListMap[key]
				if vipsList == nil {
					vipsList = []string{}
				}
				// ipam will ensure the uniqueness of VIP
				if util.IsValidIP(vip.Status.V4ip) {
					vipsList = append(vipsList, vip.Status.V4ip)
				}
				if util.IsValidIP(vip.Status.V6ip) {
					vipsList = append(vipsList, vip.Status.V6ip)
				}

				vipsListMap[key] = vipsList
			}
		}
	}

	for _, podNet := range podNets {
		vipStr := pod.Annotations[fmt.Sprintf(util.PortVipAnnotationTemplate, podNet.ProviderName)]
		if vipStr == "" {
			continue
		}
		key := fmt.Sprintf("%s.%s", podNet.Subnet.Name, podNet.ProviderName)
		vipsList := vipsListMap[key]
		if vipsList == nil {
			vipsList = []string{}
		}

		for vip := range strings.SplitSeq(vipStr, ",") {
			if util.IsValidIP(vip) && !slices.Contains(vipsList, vip) {
				vipsList = append(vipsList, vip)
			}
		}

		vipsListMap[key] = vipsList
	}

	vipsMap := make(map[string]string)
	for key, vipsList := range vipsListMap {
		vipsMap[key] = strings.Join(vipsList, ",")
	}
	return vipsMap
}

// Check if pod is a VPC NAT gateway using pod annotations
func (c *Controller) checkIsPodVpcNatGw(pod *v1.Pod) (bool, string) {
	if pod == nil {
		return false, ""
	}
	if pod.Annotations == nil {
		return false, ""
	}
	vpcGwName, isVpcNatGw := pod.Annotations[util.VpcNatGatewayAnnotation]
	if isVpcNatGw {
		if vpcGwName == "" {
			klog.Errorf("pod %s is vpc nat gateway but name is empty", pod.Name)
			return false, ""
		}
		klog.Infof("pod %s is vpc nat gateway %s", pod.Name, vpcGwName)
	}
	return isVpcNatGw, vpcGwName
}

func perInterfaceIPAnnotationKey(nadName, nadNamespace, ifaceName string) string {
	return fmt.Sprintf("%s.%s.kubernetes.io/ip_address.%s", nadName, nadNamespace, ifaceName)
}

func perInterfaceMACAnnotationKey(nadName, nadNamespace, ifaceName string) string {
	return fmt.Sprintf("%s.%s.kubernetes.io/mac_address.%s", nadName, nadNamespace, ifaceName)
}
