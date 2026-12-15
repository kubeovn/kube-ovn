package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"time"

	"golang.org/x/exp/collection/set"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

const (
	gatewayConntrackChannelLabel     = "kubeovn.io/conntrack-sync-channel"
	gatewayConntrackSubnetAnnotation = "kubeovn.io/conntrack-sync-subnet"
	gatewayConntrackOwnerAnnotation  = "kubeovn.io/conntrack-sync-owner"
)

type gatewayConntrackChannel struct {
	subnet, group string
	port          int32
}

func (channel gatewayConntrackChannel) labelValue() string {
	if addr, err := netip.ParseAddr(channel.group); err == nil && addr.Is6() {
		// Kubernetes label values cannot contain the colons in an IPv6 address.
		return fmt.Sprintf("%x-%d", addr.As16(), channel.port)
	}
	return fmt.Sprintf("%s-%d", channel.group, channel.port)
}

func gatewayConntrackOwnerKey(owner metav1.Object) string {
	if owner.GetUID() != "" {
		return string(owner.GetUID())
	}
	return cache.MetaObjectToName(owner).String()
}

func gatewayConntrackOwnerPrecedes(a, b metav1.Object) bool {
	first, second := a.GetCreationTimestamp().Time, b.GetCreationTimestamp().Time
	if first.Equal(second) {
		return gatewayConntrackOwnerKey(a) < gatewayConntrackOwnerKey(b)
	}
	return first.Before(second)
}

func (channel gatewayConntrackChannel) markDeployment(deploy *appsv1.Deployment, owner metav1.Object) {
	// The workload labels originally share the Deployment selector's map.
	deploy.Labels = maps.Clone(deploy.Labels)
	deploy.Spec.Template.Labels = maps.Clone(deploy.Spec.Template.Labels)
	for _, meta := range []*metav1.ObjectMeta{&deploy.ObjectMeta, &deploy.Spec.Template.ObjectMeta} {
		metav1.SetMetaDataLabel(meta, gatewayConntrackChannelLabel, channel.labelValue())
		metav1.SetMetaDataAnnotation(meta, gatewayConntrackSubnetAnnotation, channel.subnet)
		metav1.SetMetaDataAnnotation(meta, gatewayConntrackOwnerAnnotation, gatewayConntrackOwnerKey(owner))
	}
}

// A deployed channel remains reserved while its old Pods are terminating or
// the Deployment still needs to create its first Pod.
func (c *Controller) deployedGatewayConntrackChannel(channel gatewayConntrackChannel, owner metav1.Object) (bool, error) {
	selector := labels.SelectorFromSet(labels.Set{gatewayConntrackChannelLabel: channel.labelValue()})
	deployments, err := c.deploymentsLister.List(selector)
	if err != nil {
		return false, err
	}
	pods, err := c.podsLister.List(selector)
	if err != nil {
		return false, err
	}
	objects := make([]metav1.Object, 0, len(deployments)+len(pods))
	for _, deploy := range deployments {
		if slices.ContainsFunc(deploy.OwnerReferences, func(ref metav1.OwnerReference) bool {
			return ref.APIVersion == kubeovnv1.SchemeGroupVersion.String() &&
				(ref.Kind == util.KindVpcEgressGateway || ref.Kind == util.KindVpcNatGateway) &&
				string(ref.UID) == deploy.Annotations[gatewayConntrackOwnerAnnotation]
		}) {
			objects = append(objects, deploy)
		}
	}
	for _, pod := range pods {
		ref := metav1.GetControllerOfNoCopy(pod)
		if ref != nil && ref.APIVersion == appsv1.SchemeGroupVersion.String() && ref.Kind == "ReplicaSet" &&
			pod.Status.Phase != corev1.PodFailed && pod.Status.Phase != corev1.PodSucceeded &&
			slices.ContainsFunc(pod.Spec.Containers, func(container corev1.Container) bool {
				return container.Name == gatewayConntrackdContainerName
			}) {
			objects = append(objects, pod)
		}
	}
	ownerKey := gatewayConntrackOwnerKey(owner)
	reserved := false
	for _, obj := range objects {
		annotations := obj.GetAnnotations()
		if annotations[gatewayConntrackSubnetAnnotation] != channel.subnet {
			continue
		}
		if annotations[gatewayConntrackOwnerAnnotation] != ownerKey {
			return false, fmt.Errorf("workload %s uses conntrack sync channel %s:%d on subnet %q",
				cache.MetaObjectToName(obj), channel.group, channel.port, channel.subnet)
		}
		reserved = true
	}
	return reserved, nil
}

func (c *Controller) validateGatewayConntrackChannel(channel gatewayConntrackChannel, owner metav1.Object) error {
	reserved, err := c.deployedGatewayConntrackChannel(channel, owner)
	if err != nil || reserved {
		return err
	}
	subnet, err := c.subnetsLister.Get(channel.subnet)
	if err != nil {
		return err
	}
	gateways, err := c.vpcEgressGatewayLister.List(labels.Everything())
	if err != nil {
		return err
	}
	for _, other := range gateways {
		if !util.VpcEgressGatewayConntrackEnabled(other) || !gatewayConntrackOwnerPrecedes(other, owner) {
			continue
		}
		otherSubnet := other.Spec.InternalSubnet
		if otherSubnet == "" {
			vpc, err := c.vpcsLister.Get(other.VPC(c.config.ClusterRouter))
			if k8serrors.IsNotFound(err) {
				continue
			}
			if err != nil {
				return err
			}
			otherSubnet = vpc.Status.DefaultLogicalSwitch
		}
		if channel.subnet != otherSubnet {
			continue
		}
		peerChannel, err := util.VpcEgressGatewayConntrackChannel(other, subnet)
		if err == nil && peerChannel.Addr().String() == channel.group && int32(peerChannel.Port()) == channel.port {
			return fmt.Errorf("VpcEgressGateway %s uses conntrack sync channel %s:%d on subnet %q",
				cache.MetaObjectToName(other), channel.group, channel.port, channel.subnet)
		}
	}
	gw, ok := owner.(*kubeovnv1.VpcEgressGateway)
	if !ok {
		// VpcNatGateway has no shared egress VIPs to validate.
		return nil
	}
	vipIPv4, vipIPv6, err := util.VpcEgressGatewayConntrackVIPs(gw)
	if err != nil {
		return err
	}
	for _, other := range gateways {
		if other.Name == owner.GetName() && other.Namespace == owner.GetNamespace() {
			continue
		}
		if !gatewayConntrackOwnerPrecedes(other, owner) {
			continue
		}
		for _, addresses := range [][]string{other.Spec.ExternalIPs, other.Spec.ExternalVIPs} {
			for _, address := range addresses {
				addr, err := netip.ParseAddr(address)
				if err != nil {
					continue
				}
				if (addr.Is4() && addr.String() == vipIPv4) || (addr.Is6() && addr.String() == vipIPv6) {
					return fmt.Errorf("external VIP %s overlaps addresses of VpcEgressGateway %s/%s", addr, other.Namespace, other.Name)
				}
			}
		}
	}
	natGateways, err := c.vpcNatGatewayLister.List(labels.Everything())
	if err != nil {
		return err
	}
	for _, other := range natGateways {
		if other.Spec.Subnet == channel.subnet && util.IsNatGwConntrackSyncEnabled(other) &&
			util.NatGwConntrackSyncGroup(other) == channel.group && util.NatGwConntrackSyncPort(other) == channel.port &&
			gatewayConntrackOwnerPrecedes(other, owner) {
			return fmt.Errorf("VpcNatGateway %s uses conntrack sync channel %s:%d on subnet %q", other.Name, channel.group, channel.port, channel.subnet)
		}
	}
	return nil
}

// vpcEgressGatewayBGPReturnPrefixes renders IP blocks as canonical, exact BGP networks.
func vpcEgressGatewayBGPReturnPrefixes(sources set.Set[string], internalGateway, externalGateway string, peers []string, family int) ([]string, error) {
	if len(sources) == 0 {
		return nil, nil
	}
	if internalGateway == "" || externalGateway == "" {
		return nil, fmt.Errorf("IPv%d policies require IPv%d internal and external gateways", family, family)
	}
	hasPeer := slices.ContainsFunc(peers, func(peer string) bool {
		ip, err := netip.ParseAddr(strings.TrimSpace(peer))
		return err == nil && (ip.Is4() == (family == 4))
	})
	if !hasPeer {
		return nil, fmt.Errorf("IPv%d policies require an IPv%d BGP neighbour", family, family)
	}
	prefixes := set.Of[string]()
	for source := range sources {
		prefix, err := netip.ParsePrefix(source)
		if err != nil {
			ip, err := netip.ParseAddr(source)
			if err != nil {
				return nil, fmt.Errorf("invalid BGP return prefix %q: %w", source, err)
			}
			prefix = netip.PrefixFrom(ip, ip.BitLen())
		}
		if prefix.Addr().Is4In6() || prefix.Addr().Is4() != (family == 4) {
			return nil, fmt.Errorf("invalid IPv%d BGP return prefix %q", family, source)
		}
		if prefix.Bits() == 0 {
			return nil, fmt.Errorf("default route %q cannot be a BGP return prefix", source)
		}
		prefixes.Insert(prefix.Masked().String())
	}
	return slices.Sorted(prefixes.All()), nil
}

func vpcEgressGatewayBGPEVPNPrefixes(vip, internalGateway, externalGateway string, peers []string, family int) ([]string, error) {
	if vip == "" {
		return nil, nil
	}
	if internalGateway == "" || externalGateway == "" {
		return nil, fmt.Errorf("IPv%d EVPN VIP requires IPv%d internal and external gateways", family, family)
	}
	if len(peers) == 0 {
		return nil, errors.New("EVPN VIP requires a BGP neighbour")
	}
	addr, err := netip.ParseAddr(vip)
	if err != nil || addr.Is4In6() || addr.Is4() != (family == 4) {
		return nil, fmt.Errorf("invalid IPv%d EVPN VIP %q", family, vip)
	}
	return []string{netip.PrefixFrom(addr, addr.BitLen()).String()}, nil
}

func genVpcEgressGatewayConntrackdContainer(image string, channel gatewayConntrackChannel, sourcesIPv4, sourcesIPv6 []string) corev1.Container {
	container := genGatewayConntrackdContainer(image, channel.group, channel.port)
	container.Env = append(container.Env,
		corev1.EnvVar{Name: "CONNTRACK_SYNC_ROUTED", Value: "true"},
		corev1.EnvVar{Name: "CONNTRACK_SYNC_SOURCES_IPV4", Value: strings.Join(sourcesIPv4, ",")},
		corev1.EnvVar{Name: "CONNTRACK_SYNC_SOURCES_IPV6", Value: strings.Join(sourcesIPv6, ",")},
	)
	return container
}

func (c *Controller) reconcileVpcEgressGatewayConntrackStatus(gw *kubeovnv1.VpcEgressGateway, pods []*corev1.Pod, deploymentReady bool) {
	if !util.VpcEgressGatewayConntrackEnabled(gw) {
		gw.Status.Conditions.RemoveCondition(kubeovnv1.ConntrackSyncReady)
		return
	}

	// Check the channel separately from container readiness so a multicast outage cannot
	// block Deployment rollouts or prevent gateways from continuing to forward new flows.
	c.addOrUpdateVpcEgressGatewayQueue.AddAfter(cache.MetaObjectToName(gw).String(), 30*time.Second)
	if !deploymentReady {
		gw.Status.Conditions.SetCondition(kubeovnv1.ConntrackSyncReady, corev1.ConditionFalse,
			"WaitingForRollout", "Waiting for all replicas of the current Deployment revision", gw.Generation)
		return
	}

	status, reason, message := vpcEgressGatewayConntrackStatus(gw.Spec.Replicas, pods, c.vpcEgressGatewayConntrackPeerReady)
	gw.Status.Conditions.SetCondition(kubeovnv1.ConntrackSyncReady, status, reason, message, gw.Generation)
}

func vpcEgressGatewayConntrackStatus(replicas int32, pods []*corev1.Pod, peerReady func(*corev1.Pod) bool) (corev1.ConditionStatus, string, string) {
	var active int32
	for _, pod := range pods {
		if pod.DeletionTimestamp.IsZero() {
			active++
		}
	}
	if active != replicas {
		return corev1.ConditionFalse, "WaitingForReplicas", fmt.Sprintf("Expected %d gateway replicas, found %d", replicas, active)
	}

	for _, pod := range pods {
		if !pod.DeletionTimestamp.IsZero() {
			continue
		}
		if !gatewayContainerReady(pod, gatewayConntrackdContainerName) {
			return corev1.ConditionFalse, "WaitingForConntrackd", "Every replica must have a ready conntrackd container"
		}
	}
	for _, pod := range pods {
		if pod.DeletionTimestamp.IsZero() && !peerReady(pod) {
			return corev1.ConditionFalse, "WaitingForPeerTraffic", "Every replica must receive multicast traffic from a peer"
		}
	}
	return corev1.ConditionTrue, "ReceivingPeerTraffic", "Every replica has a running conntrackd and is receiving multicast traffic"
}

func (c *Controller) vpcEgressGatewayConntrackPeerReady(pod *corev1.Pod) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, _, err := util.ExecuteWithOptions(c.config.KubeClient, c.config.KubeRestConfig, util.ExecOptions{
		Context:       ctx,
		Namespace:     pod.Namespace,
		PodName:       pod.Name,
		ContainerName: gatewayConntrackdContainerName,
		Command:       []string{"bash", "/kube-ovn/start-conntrackd.sh", "peer-ready"},
		CaptureStdout: true,
		CaptureStderr: true,
	})
	if err != nil {
		klog.V(4).Infof("conntrackd peer check for Pod %s/%s: %v", pod.Namespace, pod.Name, err)
	}
	return err == nil
}

func configureVpcEgressGatewayBGPReturnPrefixes(container *corev1.Container, v4, v6 []string) {
	container.Env = append(
		container.Env,
		corev1.EnvVar{Name: "BGP_RETURN_PREFIXES_IPV4", Value: strings.Join(v4, ",")},
		corev1.EnvVar{Name: "BGP_RETURN_PREFIXES_IPV6", Value: strings.Join(v6, ",")},
		corev1.EnvVar{Name: "POD_IPS", ValueFrom: &corev1.EnvVarSource{
			FieldRef: &corev1.ObjectFieldSelector{FieldPath: "status.podIPs"},
		}},
	)
}
