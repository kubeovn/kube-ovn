package controller

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"

	"golang.org/x/exp/collection/set"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func (c *Controller) validateVpcEgressGatewayConntrackChannel(gw *kubeovnv1.VpcEgressGateway, subnet string) error {
	group, port := util.VpcEgressGatewayConntrackChannel(gw)
	if err := c.checkEgressGatewayConntrackChannel(subnet, group, port, gw); err != nil {
		return err
	}
	natGateways, err := c.vpcNatGatewayLister.List(labels.Everything())
	if err != nil {
		return err
	}
	for _, other := range natGateways {
		if other.Spec.Subnet == subnet && util.IsNatGwConntrackSyncEnabled(other) &&
			util.NatGwConntrackSyncGroup(other) == group && util.NatGwConntrackSyncPort(other) == port {
			return fmt.Errorf("VpcNatGateway %s uses conntrack sync channel %s:%d on subnet %q", other.Name, group, port, subnet)
		}
	}
	return nil
}

func (c *Controller) checkEgressGatewayConntrackChannel(subnet, group string, port int32, gw *kubeovnv1.VpcEgressGateway) error {
	gateways, err := c.vpcEgressGatewayLister.List(labels.Everything())
	if err != nil {
		return err
	}
	for _, other := range gateways {
		if (gw != nil && other.Namespace == gw.Namespace && other.Name == gw.Name) || !util.VpcEgressGatewayConntrackEnabled(other) {
			continue
		}
		if otherGroup, otherPort := util.VpcEgressGatewayConntrackChannel(other); group != otherGroup || port != otherPort {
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
		if subnet == otherSubnet {
			return fmt.Errorf("VpcEgressGateway %s/%s uses conntrack sync channel %s:%d on subnet %q",
				other.Namespace, other.Name, group, port, subnet)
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
		ip, err := netip.ParseAddr(peer)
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

func genVpcEgressGatewayConntrackdContainer(image string, gw *kubeovnv1.VpcEgressGateway) corev1.Container {
	group, port := util.VpcEgressGatewayConntrackChannel(gw)
	container := genGatewayConntrackdContainer(image, group, port)
	container.Env = append(container.Env, corev1.EnvVar{Name: "CONNTRACK_SYNC_ROUTED", Value: "true"})
	return container
}

func (c *Controller) reconcileVpcEgressGatewayConntrackStatus(gw *kubeovnv1.VpcEgressGateway, pods []*corev1.Pod) {
	if !util.VpcEgressGatewayConntrackEnabled(gw) {
		gw.Status.Conditions.RemoveCondition(kubeovnv1.ConntrackSyncReady)
		return
	}

	// Check the channel separately from container readiness so a multicast outage cannot
	// block Deployment rollouts or prevent gateways from continuing to forward new flows.
	c.addOrUpdateVpcEgressGatewayQueue.AddAfter(cache.MetaObjectToName(gw).String(), 30*time.Second)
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
	container.Env = append(container.Env,
		corev1.EnvVar{Name: "BGP_RETURN_PREFIXES_IPV4", Value: strings.Join(v4, ",")},
		corev1.EnvVar{Name: "BGP_RETURN_PREFIXES_IPV6", Value: strings.Join(v6, ",")},
		corev1.EnvVar{Name: "POD_IPS", ValueFrom: &corev1.EnvVarSource{
			FieldRef: &corev1.ObjectFieldSelector{FieldPath: "status.podIPs"},
		}},
	)
}
