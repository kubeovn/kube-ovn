package controller

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/controller/distributed"
	"github.com/kubeovn/kube-ovn/pkg/ovs"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

// ownsGlobalState serializes shared Kubernetes and IPAM writes in one zone.
func (c *Controller) ownsGlobalState() bool {
	return c.config == nil || !c.config.EnableDistributedSharedSubnet || c.config.DistributedZone == c.config.DistributedGatewayOwner
}

func (c *Controller) isLocalNode(node string) bool {
	return c.config == nil || !c.config.EnableDistributedSharedSubnet || node == c.config.DistributedZone
}

func (c *Controller) isDistributedSharedSubnetEnabled() bool {
	return c.config != nil && c.config.EnableDistributedSharedSubnet
}

func (c *Controller) validateDistributedNB() error {
	if !c.config.EnableDistributedSharedSubnet {
		return nil
	}
	global, err := c.OVNNbClient.GetNbGlobal()
	if err != nil {
		return fmt.Errorf("read distributed NB identity: %w", err)
	}
	if global == nil || global.Name != c.config.DistributedZone {
		return fmt.Errorf("local NB_Global.name must equal distributed zone %q", c.config.DistributedZone)
	}
	return nil
}

// reconcileDistributedFollowerSubnet only writes the local NB. Shared status,
// allocations, namespaces and router state belong to the gateway owner.
func (c *Controller) reconcileDistributedFollowerSubnet(subnet *kubeovnv1.Subnet) error {
	if err := c.ipam.AddOrUpdateSubnet(subnet.Name, subnet.Spec.CIDRBlock, subnet.Spec.Gateway, subnet.Spec.ExcludeIps); err != nil {
		return fmt.Errorf("restore local IPAM subnet %s: %w", subnet.Name, err)
	}
	if !isOvnSubnet(subnet) {
		return nil
	}
	vpc, err := c.vpcsLister.Get(subnet.Spec.Vpc)
	if err != nil {
		return err
	}
	if err := c.prepareDistributedSubnet(subnet, vpc, subnet.Spec.Gateway, "", false); err != nil {
		return err
	}
	if err := c.updateSubnetDHCPOption(context.Background(), subnet, false); err != nil {
		return err
	}
	if err := c.reconcileSubnetBaseACLsWithContext(context.Background(), subnet, vpc.Status.Router); err != nil {
		return err
	}
	acls := subnet.Spec.Acls
	if subnet.Spec.Routed {
		acls = nil
	}
	if err := c.OVNNbClient.UpdateLogicalSwitchACL(subnet.Name, subnet.Spec.CIDRBlock, acls, subnet.Spec.AllowEWTraffic && !subnet.Spec.Routed); err != nil {
		return err
	}
	return c.reconcileVips(subnet)
}

// Connected VPC routes carry distributed traffic. The legacy per-pod route
// path also mutates ports in a centralized NB, so it must not run here.
func (c *Controller) distributedPodRoutePatch(pod *corev1.Pod, nets []*kubeovnNet) util.KVPatch {
	patch := util.KVPatch{}
	for _, n := range nets {
		if isOvnSubnet(n.Subnet) && pod.Spec.NodeName != "" {
			patch[fmt.Sprintf(util.RoutedAnnotationTemplate, n.ProviderName)] = "true"
		}
	}
	return patch
}

func needsDistributedTransitSwitch(subnet *kubeovnv1.Subnet) bool {
	return isOvnSubnet(subnet) && subnet.Spec.Vlan == "" && subnet.Spec.CIDRBlock != ""
}

func (c *Controller) distributedClusterUID() (string, error) {
	ns, err := c.namespacesLister.Get(metav1.NamespaceSystem)
	if err != nil {
		return "", fmt.Errorf("read distributed cluster identity: %w", err)
	}
	return string(ns.UID), nil
}

func (c *Controller) gcDistributedTransitSwitches() error {
	if !c.isDistributedSharedSubnetEnabled() || !c.ownsGlobalState() {
		return nil
	}
	clusterUID, err := c.distributedClusterUID()
	if err != nil {
		return err
	}
	switches, err := c.distributedICClient.ListDistributedTransitSwitches(clusterUID)
	if err != nil || len(switches) == 0 {
		return err
	}

	// Read current Kubernetes identities after listing IC rows so a stale informer
	// cannot hide a live Subnet that has already been rendered by another zone.
	api := c.config.KubeOvnClient.KubeovnV1()
	subnets, err := api.Subnets().List(context.Background(), metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list subnets for distributed transit switch GC: %w", err)
	}
	vpcs, err := api.Vpcs().List(context.Background(), metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list VPCs for distributed transit switch GC: %w", err)
	}
	vpcUIDs := make(map[string]string, len(vpcs.Items))
	for _, vpc := range vpcs.Items {
		vpcUIDs[vpc.Name] = string(vpc.UID)
	}
	for i := range subnets.Items {
		subnet := &subnets.Items[i]
		if !needsDistributedTransitSwitch(subnet) {
			continue
		}
		vpcUID := vpcUIDs[subnet.Spec.Vpc]
		if vpcUID == "" {
			// A subnet without a live VPC cannot claim an existing transit row.
			continue
		}
		delete(switches, distributed.TransitSwitchName(vpcUID, string(subnet.UID)))
	}
	for name, uuid := range switches {
		klog.Infof("delete orphaned distributed transit switch %s", name)
		if err := c.distributedICClient.DeleteTransitSwitch(uuid); err != nil {
			return err
		}
	}
	return nil
}

// reconcileSubnetDHCPRows shares one critical section between Pod and Subnet
// workers: the NB lookup/create/lookup sequence must not create duplicate rows.
func (c *Controller) reconcileSubnetDHCPRows(subnet *kubeovnv1.Subnet, routerPortNames ...string) (*ovs.DHCPOptionsUUIDs, error) {
	mtu, err := c.getSubnetMTU(subnet)
	if err != nil {
		return nil, err
	}
	if c.config != nil && c.config.EnableDistributedSharedSubnet {
		c.distributedDHCPOptionsMu.Lock()
		defer c.distributedDHCPOptionsMu.Unlock()
	}
	return c.OVNNbClient.UpdateDHCPOptions(subnet, mtu, routerPortNames...)
}
