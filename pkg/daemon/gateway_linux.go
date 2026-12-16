package daemon

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"os/exec"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"github.com/kubeovn/go-iptables/iptables"
	"github.com/vishvananda/netlink"
	"golang.org/x/exp/collection/set"
	v1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/klog/v2"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/ipsets"
	"github.com/kubeovn/kube-ovn/pkg/ovs"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/vswitch"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

const (
	ServiceSet                 = "services"
	SubnetSet                  = "subnets"
	SubnetNatSet               = "subnets-nat"
	SubnetDistributedGwSet     = "subnets-distributed-gw"
	LocalPodSet                = "local-pod-ip-nat"
	OtherNodeSet               = "other-node"
	TunnelRemoteIPSet          = "tunnel-remote-ips"
	LocalEncapSet              = "local-encap-ips"
	IPSetPrefix                = "ovn"
	NatOutGoingPolicySubnetSet = "subnets-nat-policy"
	NatOutGoingPolicyRuleSet   = "natpr-"
)

const (
	NAT                        = util.NAT
	MANGLE                     = util.Mangle
	RAW                        = util.Raw
	Prerouting                 = util.Prerouting
	Postrouting                = util.Postrouting
	Output                     = util.Output
	OvnPrerouting              = util.OvnPrerouting
	OvnPostrouting             = util.OvnPostrouting
	OvnOutput                  = util.OvnOutput
	OvnMasquerade              = util.OvnMasquerade
	OvnNatOutGoingPolicy       = util.OvnNatOutGoingPolicy
	OvnNatOutGoingPolicySubnet = util.OvnNatOutGoingPolicySubnet
)

const (
	OnOutGoingNatMark     = "0x90001/0x90001"
	OnOutGoingForwardMark = "0x90002/0x90002"
	TProxyOutputMark      = util.TProxyOutputMark
	TProxyOutputMask      = util.TProxyOutputMask
	TProxyPreroutingMark  = util.TProxyPreroutingMark
	TProxyPreroutingMask  = util.TProxyPreroutingMask
)

var (
	tProxyOutputMarkMask     = fmt.Sprintf("%#x/%#x", TProxyOutputMark, TProxyOutputMask)
	tProxyPreRoutingMarkMask = fmt.Sprintf("%#x/%#x", TProxyPreroutingMark, TProxyPreroutingMask)
)

type policyRouteMeta struct {
	family   int
	source   string
	gateway  string
	tableID  uint32
	priority uint32
}

type iptablesChainRef struct {
	table string
	chain string
}

func (c *Controller) setIPSet() error {
	localEncapIPs := c.getLocalEncapIPs()
	activeProtocols := c.getActiveNetfilterProtocols(localEncapIPs)
	protocols, err := c.getReconcileProtocols()
	if err != nil {
		return err
	}

	allSubnets, err := c.subnetsLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list subnets: %v", err)
		return err
	}

	peerIPs, peerErr := c.getTunnelPeerIPs()
	if peerErr != nil {
		klog.Warningf("failed to get tunnel remote IPs from OVSDB: %v; retaining last known endpoints", peerErr)
	}

	for _, protocol := range protocols {
		if !slices.Contains(activeProtocols, protocol) {
			// Tunnel-only family that exited configuration: remove its tunnel ipsets
			if err := c.cleanTunnelIPSets(protocol); err != nil {
				return err
			}
			continue
		}

		if err := c.ensureIPSetFamily(protocol); err != nil {
			klog.Errorf("failed to ensure ipset family %s for tunnel: %v", protocol, err)
			return err
		}
		manager := c.getIPSet(protocol)
		if manager == nil {
			return fmt.Errorf("ipsets manager for family %s is nil", protocol)
		}

		c.syncTunnelIPSets(manager, protocol, peerIPs, peerErr, localEncapIPs)

		if !slices.Contains(getProtocols(c.protocol), protocol) {
			// Tunnel-only family: only maintain tunnel-remote-ips and local-encap-ips sets
			if err := manager.ApplyUpdates(); err != nil {
				klog.Errorf("failed to apply updates for %s tunnel ipsets: %v", protocol, err)
				return err
			}
			continue
		}

		if err := c.reconcileOverlayIPSets(manager, protocol, allSubnets); err != nil {
			return err
		}
	}
	return nil
}

func (c *Controller) reconcileOverlayIPSets(manager *ipsets.IPSets, protocol string, allSubnets []*kubeovnv1.Subnet) error {
	capabilities := c.gatewayNetfilterCapabilities()
	subnets, _ := c.getDefaultVpcSubnetsCIDR(allSubnets, protocol)
	subnetsNeedNat := c.getSubnetsNeedNAT(allSubnets, protocol)
	subnetsDistributedGateway := c.getSubnetsDistributedGateway(allSubnets, protocol)
	otherNode, err := c.getOtherNodes(protocol)
	if err != nil {
		klog.Errorf("failed to get node, %+v", err)
		return err
	}
	if capabilities.services {
		manager.AddOrReplaceIPSet(ipsets.IPSetMetadata{
			MaxSize: 1048576,
			SetID:   ServiceSet,
			Type:    ipsets.IPSetTypeHashNet,
		}, c.getServicesCIDR(protocol))
	}
	manager.AddOrReplaceIPSet(ipsets.IPSetMetadata{
		MaxSize: 1048576,
		SetID:   SubnetSet,
		Type:    ipsets.IPSetTypeHashNet,
	}, subnets)
	manager.AddOrReplaceIPSet(ipsets.IPSetMetadata{
		MaxSize: 1048576,
		SetID:   LocalPodSet,
		Type:    ipsets.IPSetTypeHashIP,
	}, nil)
	manager.AddOrReplaceIPSet(ipsets.IPSetMetadata{
		MaxSize: 1048576,
		SetID:   SubnetNatSet,
		Type:    ipsets.IPSetTypeHashNet,
	}, subnetsNeedNat)
	manager.AddOrReplaceIPSet(ipsets.IPSetMetadata{
		MaxSize: 1048576,
		SetID:   SubnetDistributedGwSet,
		Type:    ipsets.IPSetTypeHashNet,
	}, subnetsDistributedGateway)
	manager.AddOrReplaceIPSet(ipsets.IPSetMetadata{
		MaxSize: 1048576,
		SetID:   OtherNodeSet,
		Type:    ipsets.IPSetTypeHashNet,
	}, otherNode)

	if err := c.reconcileNatOutGoingPolicyIPset(allSubnets, protocol); err != nil {
		return err
	}
	if err := manager.ApplyUpdates(); err != nil {
		return err
	}
	return nil
}

func (c *Controller) removeServiceIPSets() {
	for _, protocol := range getProtocols(c.protocol) {
		if manager := c.getIPSet(protocol); manager != nil {
			manager.RemoveIPSet(ServiceSet)
		}
	}
}

func (c *Controller) syncTunnelIPSets(manager *ipsets.IPSets, protocol string, peerIPs []string, peerErr error, localIPs []string) {
	if manager == nil {
		return
	}
	if c.getTunnelPort() == 0 {
		manager.RemoveIPSet(TunnelRemoteIPSet)
		manager.RemoveIPSet(LocalEncapSet)
		return
	}

	tunnelRemoteIPs := filterTunnelRemoteIPs(peerIPs, protocol)
	if peerErr != nil && len(tunnelRemoteIPs) == 0 {
		klog.Warningf("failed to get tunnel remote ips for %s: %v; preserving existing tunnel-remote-ips set", protocol, peerErr)
		manager.PreserveIPSet(ipsets.IPSetMetadata{
			MaxSize: 1048576,
			SetID:   TunnelRemoteIPSet,
			Type:    ipsets.IPSetTypeHashIP,
		})
	} else {
		manager.AddOrReplaceIPSet(ipsets.IPSetMetadata{
			MaxSize: 1048576,
			SetID:   TunnelRemoteIPSet,
			Type:    ipsets.IPSetTypeHashIP,
		}, tunnelRemoteIPs)
	}

	var localEncapIPs []string
	for _, ip := range localIPs {
		if util.CheckProtocol(ip) == protocol {
			localEncapIPs = append(localEncapIPs, ip)
		}
	}
	manager.AddOrReplaceIPSet(ipsets.IPSetMetadata{
		MaxSize: 1048576,
		SetID:   LocalEncapSet,
		Type:    ipsets.IPSetTypeHashIP,
	}, localEncapIPs)
}

func (c *Controller) ensureIPSetFamily(protocol string) error {
	c.iptablesMutex.Lock()
	defer c.iptablesMutex.Unlock()

	if c.ipsets != nil && c.ipsets[protocol] != nil {
		return nil
	}

	ipFamily := netlink.FAMILY_V4
	if protocol == kubeovnv1.ProtocolIPv6 {
		ipFamily = netlink.FAMILY_V6
	}

	if c.ipsets == nil {
		c.ipsets = make(map[string]*ipsets.IPSets)
	}

	if c.ipsets[protocol] == nil {
		c.ipsets[protocol] = c.makeIPSet(ipFamily, IPSetPrefix)
	}

	return nil
}

func (c *Controller) ensureIptablesFamily(protocol string) error {
	if err := c.ensureIPSetFamily(protocol); err != nil {
		return err
	}

	c.iptablesMutex.Lock()
	defer c.iptablesMutex.Unlock()

	if c.iptables != nil && c.iptables[protocol] != nil {
		return nil
	}

	iptProtocol := iptables.ProtocolIPv4
	if protocol == kubeovnv1.ProtocolIPv6 {
		iptProtocol = iptables.ProtocolIPv6
	}

	if c.iptables == nil {
		c.iptables = make(map[string]*iptables.IPTables)
	}

	if c.iptables[protocol] == nil {
		ipt, err := iptables.NewWithProtocol(iptProtocol)
		if err != nil {
			return fmt.Errorf("create %s iptables client: %w", protocol, err)
		}
		c.iptables[protocol] = ipt
	}

	return nil
}

func (c *Controller) getIptables(protocol string) *iptables.IPTables {
	c.iptablesMutex.RLock()
	defer c.iptablesMutex.RUnlock()
	return c.iptables[protocol]
}

func (c *Controller) getIptablesObsolete(protocol string) *iptables.IPTables {
	c.iptablesMutex.RLock()
	defer c.iptablesMutex.RUnlock()
	if c.iptablesObsolete == nil {
		return nil
	}
	return c.iptablesObsolete[protocol]
}

func (c *Controller) getIPSet(protocol string) *ipsets.IPSets {
	c.iptablesMutex.RLock()
	defer c.iptablesMutex.RUnlock()
	return c.ipsets[protocol]
}

func (c *Controller) cleanTunnelIPSets(protocol string) error {
	if c.getIPSet(protocol) == nil {
		if err := c.ensureIPSetFamily(protocol); err != nil {
			klog.Errorf("failed to ensure ipset family %s for tunnel ipsets cleanup: %v", protocol, err)
			return err
		}
	}
	manager := c.getIPSet(protocol)
	if manager == nil {
		return fmt.Errorf("ipsets manager for family %s is nil", protocol)
	}
	manager.RemoveIPSet(TunnelRemoteIPSet)
	manager.RemoveIPSet(LocalEncapSet)
	return nil
}

func (c *Controller) getReconcileProtocols() ([]string, error) {
	localIPs := c.getLocalEncapIPs()
	var sets []string
	if c.k8sipsets != nil {
		var err error
		sets, err = c.k8sipsets.ListSets()
		if err != nil {
			klog.Errorf("failed to list ipsets: %v", err)
			return nil, fmt.Errorf("list ipsets: %w", err)
		}
	}
	protocols := getTunnelProtocols(c.protocol, localIPs)
	c.iptablesMutex.RLock()
	for proto := range c.iptables {
		if !slices.Contains(protocols, proto) {
			protocols = append(protocols, proto)
		}
	}
	for proto := range c.ipsets {
		if !slices.Contains(protocols, proto) {
			protocols = append(protocols, proto)
		}
	}
	c.iptablesMutex.RUnlock()

	for _, set := range sets {
		if strings.HasSuffix(set, TunnelRemoteIPSet) || strings.HasSuffix(set, LocalEncapSet) {
			if proto, ok := kubeOVNIPSetProtocol(set); ok && !slices.Contains(protocols, proto) {
				protocols = append(protocols, proto)
			}
		}
	}

	slices.Sort(protocols)
	return protocols, nil
}

func (c *Controller) gcIPSet() error {
	c.iptablesMutex.RLock()
	var protocols []string
	for proto := range c.ipsets {
		protocols = append(protocols, proto)
	}
	c.iptablesMutex.RUnlock()
	slices.Sort(protocols)

	for _, protocol := range protocols {
		if manager := c.getIPSet(protocol); manager != nil {
			if err := manager.ApplyDeletions(); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *Controller) addNatOutGoingPolicyRuleIPset(rule kubeovnv1.NatOutgoingPolicyRuleStatus, protocol string) {
	manager := c.getIPSet(protocol)
	if manager == nil {
		return
	}
	if rule.Match.SrcIPs != "" {
		ipsetName := getNatOutGoingPolicyRuleIPSetName(rule.RuleID, "src", "", false)
		manager.AddOrReplaceIPSet(ipsets.IPSetMetadata{
			MaxSize: 1048576,
			SetID:   ipsetName,
			Type:    ipsets.IPSetTypeHashNet,
		}, util.SplitTrimmed(rule.Match.SrcIPs, ","))
	}

	if rule.Match.DstIPs != "" {
		ipsetName := getNatOutGoingPolicyRuleIPSetName(rule.RuleID, "dst", "", false)
		manager.AddOrReplaceIPSet(ipsets.IPSetMetadata{
			MaxSize: 1048576,
			SetID:   ipsetName,
			Type:    ipsets.IPSetTypeHashNet,
		}, util.SplitTrimmed(rule.Match.DstIPs, ","))
	}
}

func (c *Controller) removeNatOutGoingPolicyRuleIPset(protocol string, natPolicyRuleIDs set.Set[string]) error {
	sets, err := c.k8sipsets.ListSets()
	if err != nil {
		klog.Errorf("failed to list ipsets: %v", err)
		return err
	}
	manager := c.getIPSet(protocol)
	if manager == nil {
		return nil
	}
	for _, set := range sets {
		if setProtocol, owned := kubeOVNIPSetProtocol(set); owned && setProtocol == protocol && isNatOutGoingPolicyRuleIPSet(set) {
			ruleID, _ := getNatOutGoingPolicyRuleIPSetItem(set)
			if !natPolicyRuleIDs.Contains(ruleID) {
				manager.RemoveIPSet(formatIPsetUnPrefix(set))
			}
		}
	}
	return nil
}

func (c *Controller) reconcileNatOutGoingPolicyIPset(allSubnets []*kubeovnv1.Subnet, protocol string) error {
	subnets := c.getSubnetsNatOutGoingPolicy(allSubnets, protocol)
	subnetCidrs := make([]string, 0, len(subnets))
	natPolicyRuleIDs := set.Of[string]()
	for _, subnet := range subnets {
		cidrBlock, err := getCidrByProtocol(subnet.Spec.CIDRBlock, protocol)
		if err != nil {
			klog.Errorf("failed to get subnet %s CIDR block by protocol: %v", subnet.Name, err)
			continue
		}
		if cidrBlock != "" {
			subnetCidrs = append(subnetCidrs, cidrBlock)
		}
		for _, rule := range subnet.Status.NatOutgoingPolicyRules {
			if rule.RuleID == "" {
				klog.Errorf("unexpected empty ID for NAT outgoing rule %q of subnet %s", rule.NatOutgoingPolicyRule, subnet.Name)
				continue
			}
			natPolicyRuleIDs.Insert(rule.RuleID)
			c.addNatOutGoingPolicyRuleIPset(rule, protocol)
		}
	}

	if manager := c.getIPSet(protocol); manager != nil {
		manager.AddOrReplaceIPSet(ipsets.IPSetMetadata{
			MaxSize: 1048576,
			SetID:   NatOutGoingPolicySubnetSet,
			Type:    ipsets.IPSetTypeHashNet,
		}, subnetCidrs)
	}

	return c.removeNatOutGoingPolicyRuleIPset(protocol, natPolicyRuleIDs)
}

func (c *Controller) setPolicyRouting() error {
	protocols := getProtocols(c.protocol)

	allSubnets, err := c.subnetsLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list subnets: %v", err)
		return err
	}
	allPods, err := c.podsLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list pods: %v", err)
		return err
	}

	for _, protocol := range protocols {
		if c.getIPSet(protocol) == nil {
			continue
		}

		localPodIPs := c.getLocalPodIPsNeedPR(allPods, protocol)
		subnetsNeedPR, err := c.getSubnetsNeedPR(allSubnets, protocol)
		if err != nil {
			klog.Errorf("failed to get subnets that need policy routing: %+v", err)
			return err
		}

		family, err := util.ProtocolToFamily(protocol)
		if err != nil {
			klog.Error(err)
			return err
		}

		for meta, ips := range localPodIPs {
			if err = c.addPolicyRouting(family, meta.gateway, meta.priority, meta.tableID, ips...); err != nil {
				klog.Errorf("failed to add policy routing for local pods: %+v", err)
				return err
			}
		}
		for meta, cidr := range subnetsNeedPR {
			if err = c.addPolicyRouting(family, meta.gateway, meta.priority, meta.tableID, cidr); err != nil {
				klog.Errorf("failed to add policy routing for subnet: %+v", err)
				return err
			}
		}
	}

	return nil
}

func (c *Controller) addPodPolicyRouting(podProtocol, externalEgressGateway string, priority, tableID uint32, ips []string) error {
	egw := util.SplitTrimmed(externalEgressGateway, ",")
	prMetas := make([]policyRouteMeta, 0, 2)
	if len(egw) == 1 {
		family, _ := util.ProtocolToFamily(util.CheckProtocol(egw[0]))
		if family == netlink.FAMILY_V4 || podProtocol != kubeovnv1.ProtocolDual {
			prMetas = append(prMetas, policyRouteMeta{family: family, source: ips[0], gateway: egw[0]})
		} else if len(ips) >= 2 {
			prMetas = append(prMetas, policyRouteMeta{family: family, source: ips[1], gateway: egw[0]})
		}
	} else {
		for _, gw := range egw {
			gwProto := util.CheckProtocol(gw)
			family, _ := util.ProtocolToFamily(gwProto)
			for _, ip := range ips {
				if util.CheckProtocol(ip) == gwProto {
					prMetas = append(prMetas, policyRouteMeta{family: family, source: ip, gateway: gw})
					break
				}
			}
		}
	}

	for _, meta := range prMetas {
		if err := c.addPolicyRouting(meta.family, meta.gateway, priority, tableID, meta.source); err != nil {
			klog.Errorf("failed to add policy routing for pod: %+v", err)
			return err
		}
	}

	return nil
}

func (c *Controller) deletePodPolicyRouting(podProtocol, externalEgressGateway string, priority, tableID uint32, ips []string) error {
	egw := util.SplitTrimmed(externalEgressGateway, ",")
	prMetas := make([]policyRouteMeta, 0, 2)
	if len(egw) == 1 {
		family, _ := util.ProtocolToFamily(util.CheckProtocol(egw[0]))
		if family == netlink.FAMILY_V4 || podProtocol != kubeovnv1.ProtocolDual {
			prMetas = append(prMetas, policyRouteMeta{family: family, source: ips[0], gateway: egw[0]})
		} else if len(ips) >= 2 {
			prMetas = append(prMetas, policyRouteMeta{family: family, source: ips[1], gateway: egw[0]})
		}
	} else {
		for _, gw := range egw {
			gwProto := util.CheckProtocol(gw)
			family, _ := util.ProtocolToFamily(gwProto)
			for _, ip := range ips {
				if util.CheckProtocol(ip) == gwProto {
					prMetas = append(prMetas, policyRouteMeta{family: family, source: ip, gateway: gw})
					break
				}
			}
		}
	}

	for _, meta := range prMetas {
		if err := c.deletePolicyRouting(meta.family, meta.gateway, priority, tableID, meta.source); err != nil {
			klog.Errorf("failed to delete policy routing for pod: %+v", err)
			return err
		}
	}

	return nil
}

func (c *Controller) addPolicyRouting(family int, gateway string, priority, tableID uint32, ips ...string) error {
	route := &netlink.Route{
		Protocol: netlink.RouteProtocol(syscall.RTPROT_STATIC),
		Gw:       net.ParseIP(gateway),
		Table:    int(tableID),
	}
	if err := netlink.RouteReplace(route); err != nil && !errors.Is(err, syscall.EEXIST) {
		err = fmt.Errorf("failed to replace route in table %d: %w", tableID, err)
		klog.Error(err)
		return err
	}

	maskBits := 32
	if family == netlink.FAMILY_V6 {
		maskBits = 128
	}

	rule := netlink.NewRule()
	rule.Family = family
	rule.Table = int(tableID)
	rule.Priority = int(priority)
	mask := net.CIDRMask(maskBits, maskBits)

	for _, ip := range ips {
		if strings.ContainsRune(ip, '/') {
			var err error
			if rule.Src, err = netlink.ParseIPNet(ip); err != nil {
				klog.Errorf("unexpected CIDR: %s", ip)
				err = fmt.Errorf("failed to add route in table %d: %w", tableID, err)
				klog.Error(err)
				return err
			}
		} else {
			rule.Src = &net.IPNet{IP: net.ParseIP(ip), Mask: mask}
		}

		if err := netlink.RuleAdd(rule); err != nil && !errors.Is(err, syscall.EEXIST) {
			err = fmt.Errorf("failed to add network rule: %w", err)
			klog.Error(err)
			return err
		}
	}

	return nil
}

func (c *Controller) deletePolicyRouting(family int, _ string, priority, tableID uint32, ips ...string) error {
	maskBits := 32
	if family == netlink.FAMILY_V6 {
		maskBits = 128
	}

	rule := netlink.NewRule()
	rule.Family = family
	rule.Table = int(tableID)
	rule.Priority = int(priority)
	mask := net.CIDRMask(maskBits, maskBits)

	for _, ip := range ips {
		if strings.ContainsRune(ip, '/') {
			var err error
			if rule.Src, err = netlink.ParseIPNet(ip); err != nil {
				klog.Errorf("unexpected CIDR: %s", ip)
				err = fmt.Errorf("failed to delete route in table %d: %w", tableID, err)
				klog.Error(err)
				return err
			}
		} else {
			rule.Src = &net.IPNet{IP: net.ParseIP(ip), Mask: mask}
		}

		if err := netlink.RuleDel(rule); err != nil && !errors.Is(err, syscall.ENOENT) {
			err = fmt.Errorf("failed to delete network rule: %w", err)
			klog.Error(err)
			return err
		}
	}

	// routes may be used by other Pods so delete rules only
	return nil
}

// findRulePositionsInList locates all occurrences of a rule within an already-fetched
// `iptables -S <chain>` listing, searching from lowest to highest priority (bottom to top).
// Returns all matching position indices, or an empty slice if none found.
func findRulePositionsInList(rules []string, rule util.IPTableRule) []int {
	positions := make([]int, 0)

	// Start from the end of the list (lowest priority) and go up to 1 (but skip index 0)
	for i := len(rules) - 1; i >= 1; i-- {
		ruleSpec := util.DoubleQuotedFields(rules[i])
		if len(ruleSpec) < 3 {
			continue
		}

		if slices.Equal(ruleSpec[2:], rule.Rule) {
			positions = append(positions, i)
		}
	}

	return positions
}

// ensureNatPreroutingRulePosition ensures that the nat prerouting rule has a higher priority than the kube-proxy rule.
// It locates positions within the supplied chain snapshot and reports whether it mutated the chain (via insert),
// so the caller knows the snapshot's positions are stale and must be refreshed before any index-based deletion.
func ensureNatPreroutingRulePosition(ipt *iptables.IPTables, rule util.IPTableRule, rules []string) (bool, error) {
	kubeProxyRule := util.IPTableRule{
		Table: "nat",
		Chain: "PREROUTING",
		Rule:  []string{"-m", "comment", "--comment", "kubernetes service portals", "-j", "KUBE-SERVICES"},
	}
	kubeProxyPosList := findRulePositionsInList(rules, kubeProxyRule)

	insertPosition := 1
	if len(kubeProxyPosList) > 0 {
		insertPosition = kubeProxyPosList[len(kubeProxyPosList)-1]
	}

	// Check if the rule already exists at a higher priority than the kube-proxy rule
	existingNatPreroutingPosList := findRulePositionsInList(rules, rule)
	if len(existingNatPreroutingPosList) > 0 {
		pos := existingNatPreroutingPosList[len(existingNatPreroutingPosList)-1]
		if pos <= insertPosition {
			klog.V(5).Infof("nat prerouting rule already exists at position %d", pos)
			return false, nil
		}
	}

	klog.Infof("inserting nat prerouting rule %q at position %d", rule.Rule, insertPosition)
	if err := ipt.Insert(rule.Table, rule.Chain, insertPosition, rule.Rule...); err != nil {
		return false, err
	}
	return true, nil
}

// ensureNatPreroutingRuleNoDuplicate ensures that there are no duplicate nat prerouting rules,
// locating them within the supplied chain snapshot.
func ensureNatPreroutingRuleNoDuplicate(ipt *iptables.IPTables, rule util.IPTableRule, rules []string) error {
	existingNatPreroutingPosList := findRulePositionsInList(rules, rule)
	if len(existingNatPreroutingPosList) == 0 {
		klog.Warningf("nat prerouting rule not found, skipping duplicate check")
		return nil
	}

	// Delete all but the top priority (highest) rule
	// NOTE: There's a race condition here as iptables rules could be modified by other processes
	// between the snapshot listing and the Delete operations below. Since iptables lacks
	// a transaction mechanism, rule positions might change, potentially causing us to delete
	// incorrect rules. This is an accepted limitation of the current implementation.
	for _, pos := range existingNatPreroutingPosList[:len(existingNatPreroutingPosList)-1] {
		klog.Infof("deleting duplicate nat prerouting rule at position %d", pos)
		if err := ipt.Delete(rule.Table, rule.Chain, strconv.Itoa(pos)); err != nil {
			return fmt.Errorf("failed to delete duplicate nat prerouting rule: %w", err)
		}
	}

	return nil
}

// ensureNatPreroutingRule ensures that the nat prerouting rule is in the right position and no duplicate exists.
func ensureNatPreroutingRule(ipt *iptables.IPTables, rule util.IPTableRule) error {
	klog.V(3).Infof("ensure nat prerouting rule %q", rule.Rule)

	// Fetch the PREROUTING chain once and reuse the snapshot for both the position check
	// and the duplicate check. This keeps the kube-proxy/own position comparison consistent
	// and avoids redundant `iptables -S` forks on the steady-state (no-op) fast path.
	rules, err := ipt.List(rule.Table, rule.Chain)
	if err != nil {
		return fmt.Errorf("failed to list nat prerouting rules: %w", err)
	}

	mutated, err := ensureNatPreroutingRulePosition(ipt, rule, rules)
	if err != nil {
		return fmt.Errorf("failed to ensure nat prerouting rule position: %w", err)
	}

	// An insert above shifts subsequent indices, so the snapshot's positions are now stale.
	// Re-list before the index-based duplicate deletion to avoid deleting the wrong rule.
	if mutated {
		rules, err = ipt.List(rule.Table, rule.Chain)
		if err != nil {
			return fmt.Errorf("failed to list nat prerouting rules: %w", err)
		}
	}

	if err := ensureNatPreroutingRuleNoDuplicate(ipt, rule, rules); err != nil {
		return fmt.Errorf("failed to ensure nat prerouting rule no duplicate: %w", err)
	}

	return nil
}

func (c *Controller) createIptablesRule(ipt *iptables.IPTables, rule util.IPTableRule) error {
	exists, err := ipt.Exists(rule.Table, rule.Chain, rule.Rule...)
	if err != nil {
		klog.Errorf("failed to check iptables rule existence: %v", err)
		return err
	}

	s := strings.Join(rule.Rule, " ")
	if exists {
		if rule.Table == NAT && rule.Chain == Prerouting {
			return ensureNatPreroutingRule(ipt, rule)
		}
		return nil
	}

	klog.Infof("creating iptables rule in table %s chain %s at position %d: %q", rule.Table, rule.Chain, 1, s)
	if err = ipt.Insert(rule.Table, rule.Chain, 1, rule.Rule...); err != nil {
		klog.Errorf(`failed to insert iptables rule "%s": %v`, s, err)
		return err
	}

	return nil
}

func (c *Controller) updateIptablesChain(ipt *iptables.IPTables, table, chain, parent string, rules []util.IPTableRule) error {
	ok, err := ipt.ChainExists(table, chain)
	if err != nil {
		klog.Errorf("failed to check existence of iptables chain %s in table %s: %v", chain, table, err)
		return err
	}
	if !ok {
		if err = ipt.NewChain(table, chain); err != nil {
			klog.Errorf("failed to create iptables chain %s in table %s: %v", chain, table, err)
			return err
		}
		klog.Infof("created iptables chain %s in table %s", chain, table)
	}
	if parent != "" {
		comment := fmt.Sprintf("kube-ovn %s rules", strings.ToLower(parent))
		rule := util.IPTableRule{
			Table: table,
			Chain: parent,
			Rule:  []string{"-m", "comment", "--comment", comment, "-j", chain},
		}
		if err = c.createIptablesRule(ipt, rule); err != nil {
			klog.Errorf("failed to create iptables rule: %v", err)
			return err
		}
	}

	// list existing rules
	ruleList, err := ipt.List(table, chain)
	if err != nil {
		klog.Errorf("failed to list iptables rules in chain %s/%s: %v", table, chain, err)
		return err
	}

	// filter the heading default chain policy: -N OVN-POSTROUTING
	ruleList = ruleList[1:]

	// trim prefix: "-A OVN-POSTROUTING "
	prefixLen := 4 + len(chain)
	existingRules := make([][]string, 0, len(ruleList))
	for _, r := range ruleList {
		existingRules = append(existingRules, util.DoubleQuotedFields(r[prefixLen:]))
	}

	var added int
	for i, rule := range rules {
		if i-added < len(existingRules) && slices.Equal(existingRules[i-added], rule.Rule) {
			klog.V(5).Infof("iptables rule %v already exists", rule.Rule)
			continue
		}
		klog.Infof("creating iptables rule in table %s chain %s at position %d: %q", table, chain, i+1, strings.Join(rule.Rule, " "))
		if err = ipt.Insert(table, chain, i+1, rule.Rule...); err != nil {
			klog.Errorf(`failed to insert iptables rule %v: %v`, rule.Rule, err)
			return err
		}
		added++
	}
	for i := len(existingRules) - 1; i >= len(rules)-added; i-- {
		if err = ipt.Delete(table, chain, strconv.Itoa(i+added+1)); err != nil {
			klog.Errorf(`failed to delete iptables rule %v: %v`, existingRules[i], err)
			return err
		}
		klog.Infof("deleted iptables rule in table %s chain %s: %q", table, chain, strings.Join(existingRules[i], " "))
	}

	return nil
}

func centralizedNatOutgoingNonSynDropRule(cidr, matchset string) util.IPTableRule {
	return util.IPTableRule{
		Table: MANGLE,
		Chain: OvnPostrouting,
		Rule:  strings.Fields(fmt.Sprintf(`-s %s -p tcp -m tcp --tcp-flags SYN NONE -m conntrack --ctstate NEW -m set ! --match-set %s dst -j DROP`, cidr, matchset)),
	}
}

func serviceIptablesProtocol(protocol v1.Protocol) (string, bool) {
	switch protocol {
	case "", v1.ProtocolTCP:
		return "tcp", true
	case v1.ProtocolUDP:
		return "udp", true
	default:
		return "", false
	}
}

func serviceClusterIPsForProtocol(service *v1.Service, protocol string) []string {
	clusterIPs := service.Spec.ClusterIPs
	if len(clusterIPs) == 0 && service.Spec.ClusterIP != "" {
		clusterIPs = []string{service.Spec.ClusterIP}
	}

	ips := make([]string, 0, len(clusterIPs))
	for _, ip := range clusterIPs {
		if ip == "" || ip == v1.ClusterIPNone || util.CheckProtocol(ip) != protocol {
			continue
		}
		ips = append(ips, ip)
	}
	return ips
}

func sortedServices(services []*v1.Service) []*v1.Service {
	sorted := slices.Clone(services)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Namespace != sorted[j].Namespace {
			return sorted[i].Namespace < sorted[j].Namespace
		}
		return sorted[i].Name < sorted[j].Name
	})
	return sorted
}

func serviceHostSNATIPsForProtocol(service *v1.Service, protocol string) []string {
	ips := serviceClusterIPsForProtocol(service, protocol)
	ips = append(ips, serviceLoadBalancerVIPsForProtocol(service, protocol)...)
	slices.Sort(ips)
	return slices.Compact(ips)
}

func serviceLoadBalancerVIPsForProtocol(service *v1.Service, protocol string) []string {
	var ips []string
	for _, ingress := range service.Status.LoadBalancer.Ingress {
		if ingress.IPMode != nil && *ingress.IPMode != v1.LoadBalancerIPModeVIP {
			continue
		}
		ip := net.ParseIP(ingress.IP)
		if ip == nil || util.CheckProtocol(ip.String()) != protocol {
			continue
		}
		ips = append(ips, ip.String())
	}
	slices.Sort(ips)
	return slices.Compact(ips)
}

func generateHostServiceSNATRules(services []*v1.Service, protocol, matchset, nodeIP string) []util.IPTableRule {
	if nodeIP == "" {
		return nil
	}

	rules := make([]util.IPTableRule, 0)
	for _, service := range sortedServices(services) {
		for _, serviceIP := range serviceHostSNATIPsForProtocol(service, protocol) {
			for _, port := range service.Spec.Ports {
				proto, ok := serviceIptablesProtocol(port.Protocol)
				if !ok {
					continue
				}
				rules = append(rules, util.IPTableRule{
					Table: NAT,
					Chain: OvnPostrouting,
					Rule: strings.Fields(fmt.Sprintf(
						`-p %[1]s -m addrtype --src-type LOCAL -m set --match-set %[2]s dst -m conntrack --ctstate DNAT --ctorigdst %[3]s --ctorigdstport %[4]d -j SNAT --to-source %[5]s`,
						proto, matchset, serviceIP, port.Port, nodeIP,
					)),
				})
			}
		}
	}
	return rules
}

// generateHostServiceIPVSSNATRules handles host connections translated by IPVS,
// which do not necessarily have conntrack's virtual DNAT state set.
func generateHostServiceIPVSSNATRules(services []*v1.Service, protocol, matchset, nodeIP string) []util.IPTableRule {
	if nodeIP == "" {
		return nil
	}
	var rules []util.IPTableRule
	for _, service := range sortedServices(services) {
		for _, vip := range serviceLoadBalancerVIPsForProtocol(service, protocol) {
			for _, port := range service.Spec.Ports {
				proto, ok := serviceIptablesProtocol(port.Protocol)
				if !ok {
					continue
				}
				rules = append(rules, util.IPTableRule{
					Table: NAT,
					Chain: OvnPostrouting,
					Rule: strings.Fields(fmt.Sprintf(
						`-p %s -m addrtype --src-type LOCAL -m set --match-set %s dst -m ipvs --vaddr %s --vport %d --vdir ORIGINAL -j SNAT --to-source %s`,
						proto, matchset, vip, port.Port, nodeIP,
					)),
				})
			}
		}
	}
	return rules
}

func generateServiceNodePortLocalRules(services []*v1.Service, protocol, nodeMatchSet string) []util.IPTableRule {
	rules := make([]util.IPTableRule, 0)
	for _, service := range sortedServices(services) {
		if service.Spec.ExternalTrafficPolicy != v1.ServiceExternalTrafficPolicyLocal ||
			len(serviceClusterIPsForProtocol(service, protocol)) == 0 {
			continue
		}

		for _, port := range service.Spec.Ports {
			if port.NodePort == 0 {
				continue
			}
			proto, ok := serviceIptablesProtocol(port.Protocol)
			if !ok {
				continue
			}
			protoMatch := "-m " + proto + " --dport " + strconv.FormatInt(int64(port.NodePort), 10)
			rules = append(
				rules,
				util.IPTableRule{
					Table: NAT,
					Chain: OvnPrerouting,
					Rule:  strings.Fields(fmt.Sprintf(`-p %s -m addrtype --dst-type LOCAL %s -j MARK --set-xmark 0x80000/0x80000`, proto, protoMatch)),
				},
				util.IPTableRule{
					Table: NAT,
					Chain: OvnPrerouting,
					Rule:  strings.Fields(fmt.Sprintf(`-p %s -m set --match-set %s src -m addrtype --dst-type LOCAL %s -j MARK --set-xmark 0x4000/0x4000`, proto, nodeMatchSet, protoMatch)),
				},
			)
		}
	}
	return rules
}

func tunnelNoTrackRulesForPort(port int, tunnelRemoteMatchSet, localMatchSet string) []util.IPTableRule {
	return []util.IPTableRule{
		{Table: RAW, Chain: Prerouting, Rule: strings.Fields(fmt.Sprintf(`-p udp -m udp --dport %d -m set --match-set %s src -m set --match-set %s dst -j NOTRACK`, port, tunnelRemoteMatchSet, localMatchSet))},
		{Table: RAW, Chain: Output, Rule: strings.Fields(fmt.Sprintf(`-p udp -m udp --dport %d -m set --match-set %s src -m set --match-set %s dst -j NOTRACK`, port, localMatchSet, tunnelRemoteMatchSet))},
	}
}

func generateTunnelNoTrackRules(tunnelPort int, tunnelRemoteMatchSet, localMatchSet string) (activeRules, obsoleteRules []util.IPTableRule) {
	if tunnelPort != 0 {
		activeRules = tunnelNoTrackRulesForPort(tunnelPort, tunnelRemoteMatchSet, localMatchSet)
	}
	for _, port := range []int{6081, 4789} {
		if port != tunnelPort {
			obsoleteRules = append(obsoleteRules, tunnelNoTrackRulesForPort(port, tunnelRemoteMatchSet, localMatchSet)...)
		}
	}
	return activeRules, obsoleteRules
}

func (c *Controller) shouldCleanupObsoleteTunnelRules(protocol string, tunnelPort int) bool {
	c.iptablesMutex.Lock()
	defer c.iptablesMutex.Unlock()

	if c.lastTunnelPort == nil {
		c.lastTunnelPort = make(map[string]int)
	}
	prev, ok := c.lastTunnelPort[protocol]
	return !ok || prev != tunnelPort
}

func (c *Controller) recordCleanedTunnelPort(protocol string, tunnelPort int) {
	c.iptablesMutex.Lock()
	defer c.iptablesMutex.Unlock()

	if c.lastTunnelPort == nil {
		c.lastTunnelPort = make(map[string]int)
	}
	c.lastTunnelPort[protocol] = tunnelPort
}

func (c *Controller) cleanObsoleteTunnelRules(ipt *iptables.IPTables, protocol string, tunnelPort int, obsoleteRules []util.IPTableRule) error {
	if !c.shouldCleanupObsoleteTunnelRules(protocol, tunnelPort) {
		return nil
	}

	for _, rule := range obsoleteRules {
		if err := deleteIptablesRule(ipt, rule); err != nil {
			return err
		}
	}

	c.recordCleanedTunnelPort(protocol, tunnelPort)
	return nil
}

func (c *Controller) setIptables() error {
	klog.V(3).Infoln("start to set up iptables")
	node, err := c.nodesLister.Get(c.config.NodeName)
	if err != nil {
		klog.Errorf("failed to get node %s, %v", c.config.NodeName, err)
		return err
	}

	nodeIPv4, nodeIPv6 := util.GetNodeInternalIP(*node)
	nodeIPs := map[string]string{
		kubeovnv1.ProtocolIPv4: nodeIPv4,
		kubeovnv1.ProtocolIPv6: nodeIPv6,
	}

	allSubnets, err := c.subnetsLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list subnets: %v", err)
		return err
	}
	capabilities := c.gatewayNetfilterCapabilities()
	var allServices []*v1.Service
	if capabilities.services {
		allServices, err = c.servicesLister.List(labels.Everything())
		if err != nil {
			klog.Errorf("failed to list services: %v", err)
			return err
		}
	}

	var allPods []*v1.Pod
	if c.config.EnableTProxy {
		if allPods, err = c.podsLister.List(labels.Everything()); err != nil {
			klog.Errorf("failed to list pods: %v", err)
			return err
		}
	}

	centralGwNatIPs := c.getEgressNatIPByNode(allSubnets, c.config.NodeName)
	klog.V(3).Infof("centralized subnets nat ips %v", centralGwNatIPs)

	localEncapIPs := c.getLocalEncapIPs()
	activeProtocols := c.getActiveNetfilterProtocols(localEncapIPs)

	var ipsetNames []string
	if c.k8sipsets != nil {
		if ipsetNames, err = c.k8sipsets.ListSets(); err != nil {
			klog.Errorf("failed to list ipset names: %v", err)
			return err
		}
	}
	existingIPSets := set.Of[string](ipsetNames...)
	protocols, err := c.getReconcileProtocols()
	if err != nil {
		return err
	}

	for _, protocol := range protocols {
		if err := c.reconcileFamilyIptables(protocol, activeProtocols, allSubnets, allServices, allPods, centralGwNatIPs, nodeIPs, existingIPSets); err != nil {
			return err
		}
	}
	return nil
}

func (c *Controller) reconcileFamilyIptables(
	protocol string,
	activeProtocols []string,
	allSubnets []*kubeovnv1.Subnet,
	allServices []*v1.Service,
	allPods []*v1.Pod,
	centralGwNatIPs map[string]string,
	nodeIPs map[string]string,
	existingIPSets set.Set[string],
) error {
	prefix := "ovn40"
	if protocol == kubeovnv1.ProtocolIPv6 {
		prefix = "ovn60"
	}

	tunnelMatchSet := prefix + TunnelRemoteIPSet
	localMatchSet := prefix + LocalEncapSet

	if !slices.Contains(activeProtocols, protocol) {
		return c.cleanupInactiveTunnelFamilyIptables(protocol, tunnelMatchSet, localMatchSet)
	}

	if err := c.ensureIptablesFamily(protocol); err != nil {
		klog.Errorf("failed to ensure iptables family %s for tunnel: %v", protocol, err)
		return err
	}
	ipt := c.getIptables(protocol)
	if ipt == nil {
		return fmt.Errorf("iptables client for family %s is nil", protocol)
	}

	tunnelPort := c.getTunnelPort()
	activeTunnelRules, obsoleteTunnelRules := generateTunnelNoTrackRules(tunnelPort, tunnelMatchSet, localMatchSet)
	if err := c.cleanObsoleteTunnelRules(ipt, protocol, tunnelPort, obsoleteTunnelRules); err != nil {
		return err
	}

	if !slices.Contains(getProtocols(c.protocol), protocol) {
		return c.reconcileTunnelOnlyFamilyIptables(ipt, activeTunnelRules)
	}

	return c.reconcileOverlayFamilyIptables(ipt, protocol, activeTunnelRules, allSubnets, allServices, allPods, centralGwNatIPs, nodeIPs, existingIPSets)
}

func (c *Controller) reconcileOverlayFamilyIptables(
	ipt *iptables.IPTables,
	protocol string,
	activeTunnelRules []util.IPTableRule,
	allSubnets []*kubeovnv1.Subnet,
	allServices []*v1.Service,
	allPods []*v1.Pod,
	centralGwNatIPs map[string]string,
	nodeIPs map[string]string,
	existingIPSets set.Set[string],
) error {
	matchset, svcMatchset, nodeMatchSet := "ovn40subnets", "ovn40services", "ovn40"+OtherNodeSet
	kubeProxyIpsetProtocol := ""
	if protocol == kubeovnv1.ProtocolIPv6 {
		matchset, svcMatchset, nodeMatchSet = "ovn60subnets", "ovn60services", "ovn60"+OtherNodeSet
		kubeProxyIpsetProtocol = "6-"
	}

	capabilities := c.gatewayNetfilterCapabilities()
	iptablesRules := append(slices.Clone(getGatewayIptablesRules(protocol, capabilities)), activeTunnelRules...)
	obsoleteRules, err := c.applyKubeProxyAndNodeRules(ipt, &iptablesRules, protocol, kubeProxyIpsetProtocol, matchset, svcMatchset, nodeMatchSet, nodeIPs[protocol], existingIPSets, allServices, capabilities.services)
	if err != nil {
		return err
	}

	if capabilities.hostPolicy {
		forwardRules, err := c.reconcileSubnetGatewayForwardRules(ipt, allSubnets, protocol)
		if err != nil {
			return err
		}
		iptablesRules = append(iptablesRules, forwardRules...)
	}

	natPre, natPost, ovnMasq, manglePost, err := c.classifyAndApplyIptablesRules(ipt, iptablesRules)
	if err != nil {
		return err
	}

	c.applyCentralizedSNATRules(protocol, centralGwNatIPs, matchset, &natPost, &manglePost)

	if err = c.reconcileNatOutgoingPolicyIptablesChain(allSubnets, protocol); err != nil {
		klog.Error(err)
		return err
	}
	if err = c.reconcileTProxyIPTableRules(allPods, protocol); err != nil {
		klog.Error(err)
		return err
	}

	if err = c.updateIptablesChain(ipt, NAT, OvnPrerouting, Prerouting, natPre); err != nil {
		klog.Errorf("failed to update chain %s/%s: %v", NAT, OvnPrerouting, err)
		return err
	}
	if err = c.updateIptablesChain(ipt, NAT, OvnMasquerade, "", ovnMasq); err != nil {
		klog.Errorf("failed to update chain %s/%s: %v", NAT, OvnMasquerade, err)
		return err
	}
	if err = c.updateIptablesChain(ipt, NAT, OvnPostrouting, Postrouting, natPost); err != nil {
		klog.Errorf("failed to update chain %s/%s: %v", NAT, OvnPostrouting, err)
		return err
	}
	if err = c.updateIptablesChain(ipt, MANGLE, OvnPostrouting, Postrouting, manglePost); err != nil {
		klog.Errorf("failed to update chain %s/%s: %v", MANGLE, OvnPostrouting, err)
		return err
	}

	for _, rule := range obsoleteRules {
		if err = deleteIptablesRule(ipt, rule); err != nil {
			klog.Errorf("failed to delete obsolete iptables rule: %v", err)
			return err
		}
	}
	if !capabilities.services || !capabilities.hostPolicy {
		for _, client := range uniqueIPTablesClients(ipt, c.getIptablesObsolete(protocol)) {
			if err = c.cleanupUnmanagedCNIIptablesRules(client, protocol, capabilities); err != nil {
				return err
			}
		}
	}
	if !capabilities.hostPolicy {
		if err = cleanupSubnetGatewayForwardRules(ipt); err != nil {
			return err
		}
	}

	if err = c.cleanObsoleteIptablesRules(protocol, obsoleteRules); err != nil {
		klog.Errorf("failed to clean legacy iptables rules: %v", err)
		return err
	}
	return nil
}

func (c *Controller) cleanupInactiveTunnelFamilyIptables(protocol, tunnelMatchSet, localMatchSet string) error {
	capabilities := c.gatewayNetfilterCapabilities()
	ipt := c.getIptables(protocol)
	if ipt == nil {
		if err := c.ensureIptablesFamily(protocol); err != nil {
			if errors.Is(err, exec.ErrNotFound) || strings.Contains(err.Error(), "executable file not found") {
				klog.V(3).Infof("skipping iptables cleanup for family %s: %v", protocol, err)
			} else {
				klog.Errorf("failed to ensure iptables family %s for cleanup: %v", protocol, err)
				return err
			}
		} else {
			ipt = c.getIptables(protocol)
		}
	}
	if ipt != nil {
		_, allTunnelRules := generateTunnelNoTrackRules(0, tunnelMatchSet, localMatchSet)
		for _, rule := range allTunnelRules {
			if err := deleteIptablesRule(ipt, rule); err != nil {
				return err
			}
		}
		if !capabilities.services || !capabilities.hostPolicy {
			for _, client := range uniqueIPTablesClients(ipt, c.getIptablesObsolete(protocol)) {
				if err := c.cleanupUnmanagedCNIIptablesRules(client, protocol, capabilities); err != nil {
					return err
				}
				if !capabilities.hostPolicy {
					if err := cleanupSubnetGatewayForwardRules(client); err != nil {
						return err
					}
				}
				for _, rule := range getKubeOVNJumpRulesForCleanup() {
					bestEffortDeleteIptablesRule(client, rule)
				}
				for _, chain := range gatewayIptablesChains() {
					if err := clearAndDeleteChainIfExists(client, chain.table, chain.chain); err != nil {
						return err
					}
				}
			}
		}
	}
	if manager := c.getIPSet(protocol); manager != nil {
		var err error
		if !capabilities.services || !capabilities.hostPolicy {
			err = manager.Cleanup()
		} else {
			err = manager.ApplyDeletions()
		}
		if err != nil {
			klog.Errorf("failed to apply deletions for %s ipsets: %v", protocol, err)
			return err
		}
	}
	if !slices.Contains(getProtocols(c.protocol), protocol) {
		c.iptablesMutex.Lock()
		delete(c.iptables, protocol)
		delete(c.ipsets, protocol)
		if c.iptablesObsolete != nil {
			delete(c.iptablesObsolete, protocol)
		}
		if c.lastTunnelPort != nil {
			delete(c.lastTunnelPort, protocol)
		}
		c.iptablesMutex.Unlock()
	}
	return nil
}

func uniqueIPTablesClients(clients ...*iptables.IPTables) []*iptables.IPTables {
	unique := make([]*iptables.IPTables, 0, len(clients))
	for _, client := range clients {
		if client != nil && !slices.Contains(unique, client) {
			unique = append(unique, client)
		}
	}
	return unique
}

func gatewayIptablesChains() []iptablesChainRef {
	return []iptablesChainRef{
		{table: NAT, chain: OvnPrerouting},
		{table: NAT, chain: OvnPostrouting},
		{table: NAT, chain: OvnMasquerade},
		{table: NAT, chain: OvnNatOutGoingPolicy},
		{table: MANGLE, chain: OvnPrerouting},
		{table: MANGLE, chain: OvnPostrouting},
		{table: MANGLE, chain: OvnOutput},
	}
}

func (c *Controller) reconcileTunnelOnlyFamilyIptables(ipt *iptables.IPTables, activeTunnelRules []util.IPTableRule) error {
	for _, rule := range activeTunnelRules {
		if err := c.createIptablesRule(ipt, rule); err != nil {
			klog.Errorf(`failed to create tunnel raw iptables rule "%s": %v`, strings.Join(rule.Rule, " "), err)
			return err
		}
	}
	return nil
}

func (c *Controller) applyKubeProxyAndNodeRules(ipt *iptables.IPTables, iptablesRules *[]util.IPTableRule, protocol, kubeProxyIpsetProtocol, matchset, svcMatchset, nodeMatchSet, nodeIP string, existingIPSets set.Set[string], allServices []*v1.Service, manageServices bool) ([]util.IPTableRule, error) {
	var obsoleteRules []util.IPTableRule
	if !manageServices {
		if nodeIP != "" {
			obsoleteRules = append(obsoleteRules,
				util.IPTableRule{Table: NAT, Chain: Postrouting, Rule: strings.Fields(fmt.Sprintf(`! -s %s -m set --match-set %s dst -j MASQUERADE`, nodeIP, matchset))},
				util.IPTableRule{Table: NAT, Chain: Postrouting, Rule: strings.Fields(fmt.Sprintf(`! -s %s -m mark --mark 0x4000/0x4000 -j MASQUERADE`, nodeIP))},
				util.IPTableRule{Table: NAT, Chain: Postrouting, Rule: strings.Fields(fmt.Sprintf(`! -s %s -m set ! --match-set %s src -m set --match-set %s dst -j MASQUERADE`, nodeIP, matchset, matchset))},
			)
		}
		return obsoleteRules, nil
	}
	ipset := fmt.Sprintf("KUBE-%sCLUSTER-IP", kubeProxyIpsetProtocol)
	if existingIPSets.Contains(ipset) {
		(*iptablesRules)[0].Rule = strings.Fields(fmt.Sprintf(`-i %s -m set --match-set %s src -m set --match-set %s dst,dst -j MARK --set-xmark 0x4000/0x4000`, util.NodeNic, matchset, ipset))
		rejectRule := strings.Fields(fmt.Sprintf(`-p tcp -m mark ! --mark 0x4000/0x4000 -m set --match-set %s dst -m conntrack --ctstate NEW -j REJECT`, svcMatchset))
		*iptablesRules = append(
			*iptablesRules,
			util.IPTableRule{Table: "filter", Chain: "INPUT", Rule: rejectRule},
			util.IPTableRule{Table: "filter", Chain: "OUTPUT", Rule: rejectRule},
		)
		obsoleteRejectRule := strings.Fields(fmt.Sprintf(`-m mark ! --mark 0x4000/0x4000 -m set --match-set %s dst -m conntrack --ctstate NEW -j REJECT`, svcMatchset))
		for _, rule := range []util.IPTableRule{
			{Table: "filter", Chain: "INPUT", Rule: obsoleteRejectRule},
			{Table: "filter", Chain: "OUTPUT", Rule: obsoleteRejectRule},
		} {
			if err := deleteIptablesRule(ipt, rule); err != nil {
				klog.Errorf("failed to delete obsolete iptables rule %v: %v", rule, err)
				return nil, err
			}
		}
	}

	if nodeIP != "" {
		obsoleteRules = append(obsoleteRules,
			util.IPTableRule{Table: NAT, Chain: Postrouting, Rule: strings.Fields(fmt.Sprintf(`! -s %s -m set --match-set %s dst -j MASQUERADE`, nodeIP, matchset))},
			util.IPTableRule{Table: NAT, Chain: Postrouting, Rule: strings.Fields(fmt.Sprintf(`! -s %s -m mark --mark 0x4000/0x4000 -j MASQUERADE`, nodeIP))},
			util.IPTableRule{Table: NAT, Chain: Postrouting, Rule: strings.Fields(fmt.Sprintf(`! -s %s -m set ! --match-set %s src -m set --match-set %s dst -j MASQUERADE`, nodeIP, matchset, matchset))},
		)

		rules := make([]util.IPTableRule, len(*iptablesRules)+1)
		copy(rules, (*iptablesRules)[:1])
		copy(rules[2:], (*iptablesRules)[1:])
		rules[1] = util.IPTableRule{
			Table: NAT,
			Chain: OvnPostrouting,
			Rule:  strings.Fields(fmt.Sprintf(`-m set --match-set %s src -m set --match-set %s dst -m mark --mark 0x4000/0x4000 -j SNAT --to-source %s`, svcMatchset, matchset, nodeIP)),
		}
		*iptablesRules = rules
		hostServiceSNATRules := generateHostServiceSNATRules(allServices, protocol, matchset, nodeIP)
		if existingIPSets.Contains(fmt.Sprintf("KUBE-%sIPVS-IPS", kubeProxyIpsetProtocol)) {
			hostServiceSNATRules = append(generateHostServiceIPVSSNATRules(allServices, protocol, matchset, nodeIP), hostServiceSNATRules...)
		}
		if len(hostServiceSNATRules) != 0 {
			combined := make([]util.IPTableRule, 0, len(*iptablesRules)+len(hostServiceSNATRules))
			combined = append(combined, (*iptablesRules)[:2]...)
			combined = append(combined, hostServiceSNATRules...)
			combined = append(combined, (*iptablesRules)[2:]...)
			*iptablesRules = combined
		}

		hasKubeProxyNodePortLocalSet := false
		for _, p := range [...]string{"tcp", "udp"} {
			ipset := fmt.Sprintf("KUBE-%sNODE-PORT-LOCAL-%s", kubeProxyIpsetProtocol, strings.ToUpper(p))
			if !existingIPSets.Contains(ipset) {
				klog.V(5).Infof("ipset %s does not exist", ipset)
				continue
			}
			hasKubeProxyNodePortLocalSet = true
			rule := fmt.Sprintf("-p %s -m addrtype --dst-type LOCAL -m set --match-set %s dst -j MARK --set-xmark 0x80000/0x80000", p, ipset)
			rule2 := fmt.Sprintf("-p %s -m set --match-set %s src -m set --match-set %s dst -j MARK --set-xmark 0x4000/0x4000", p, nodeMatchSet, ipset)
			obsoleteRules = append(obsoleteRules, util.IPTableRule{Table: NAT, Chain: Prerouting, Rule: strings.Fields(rule)})
			*iptablesRules = append(
				*iptablesRules,
				util.IPTableRule{Table: NAT, Chain: OvnPrerouting, Rule: strings.Fields(rule)},
				util.IPTableRule{Table: NAT, Chain: OvnPrerouting, Rule: strings.Fields(rule2)},
			)
		}
		if !hasKubeProxyNodePortLocalSet {
			*iptablesRules = append(*iptablesRules, generateServiceNodePortLocalRules(allServices, protocol, nodeMatchSet)...)
		}
	}
	return obsoleteRules, nil
}

func (c *Controller) reconcileSubnetGatewayForwardRules(ipt *iptables.IPTables, allSubnets []*kubeovnv1.Subnet, protocol string) ([]util.IPTableRule, error) {
	_, subnetCidrs := c.getDefaultVpcSubnetsCIDR(allSubnets, protocol)
	var forwardRules []util.IPTableRule
	subnetNames := set.Of[string]()
	for _, name := range slices.Sorted(maps.Keys(subnetCidrs)) {
		subnetCidr := subnetCidrs[name]
		subnetNames.Insert(name)
		forwardRules = append(
			forwardRules,
			util.IPTableRule{Table: "filter", Chain: "FORWARD", Rule: strings.Fields(fmt.Sprintf(`-m comment --comment %s,%s -s %s`, util.OvnSubnetGatewayIptables, name, subnetCidr))},
			util.IPTableRule{Table: "filter", Chain: "FORWARD", Rule: strings.Fields(fmt.Sprintf(`-m comment --comment %s,%s -d %s`, util.OvnSubnetGatewayIptables, name, subnetCidr))},
		)
	}

	rules, err := ipt.List("filter", "FORWARD")
	if err != nil {
		klog.Errorf(`failed to list iptables rule table "filter" chain "FORWARD": %v`, err)
		return nil, err
	}

	pattern := fmt.Sprintf(`-m comment --comment "%s,`, util.OvnSubnetGatewayIptables)
	for _, rule := range rules {
		if !strings.Contains(rule, pattern) {
			continue
		}
		fields := util.DoubleQuotedFields(rule)
		if len(fields) != 8 || fields[6] != "--comment" {
			continue
		}
		commentFields := strings.Split(fields[7], ",")
		if len(commentFields) != 2 || subnetNames.Contains(commentFields[1]) {
			continue
		}
		if err = deleteIptablesRule(ipt, util.IPTableRule{Table: "filter", Chain: "FORWARD", Rule: fields[2:]}); err != nil {
			klog.Error(err)
			return nil, err
		}
	}
	return forwardRules, nil
}

func (c *Controller) classifyAndApplyIptablesRules(ipt *iptables.IPTables, rules []util.IPTableRule) (natPre, natPost, ovnMasq, manglePost []util.IPTableRule, err error) {
	for _, rule := range rules {
		switch rule.Table {
		case RAW:
			if err = c.createIptablesRule(ipt, rule); err != nil {
				klog.Errorf(`failed to create tunnel raw iptables rule "%s": %v`, strings.Join(rule.Rule, " "), err)
				return nil, nil, nil, nil, err
			}
			continue
		case NAT:
			if rule.Rule[len(rule.Rule)-1] == "MASQUERADE" || slices.Contains(rule.Rule, "SNAT") {
				rule.Rule = append(rule.Rule, "--random-fully")
			}
			switch rule.Chain {
			case OvnPrerouting:
				natPre = append(natPre, rule)
				continue
			case OvnPostrouting:
				natPost = append(natPost, rule)
				continue
			case OvnMasquerade:
				ovnMasq = append(ovnMasq, rule)
				continue
			}
		case MANGLE:
			if rule.Chain == OvnPostrouting {
				manglePost = append(manglePost, rule)
				continue
			}
		}

		if err = c.createIptablesRule(ipt, rule); err != nil {
			klog.Errorf(`failed to create iptables rule "%s": %v`, strings.Join(rule.Rule, " "), err)
			return nil, nil, nil, nil, err
		}
	}
	return natPre, natPost, ovnMasq, manglePost, nil
}

func (c *Controller) cleanupUnmanagedCNIIptablesRules(ipt *iptables.IPTables, protocol string, capabilities gatewayNetfilterCapabilities) error {
	rules := append(getKubeOVNBaseIptablesRulesForCleanup(protocol), getObsoleteIptablesRules(protocol)...)
	for _, rule := range rules {
		if !shouldCleanupUnmanagedIptablesRule(rule, capabilities) {
			continue
		}
		if err := deleteIptablesRule(ipt, rule); err != nil {
			klog.Errorf("failed to clean up legacy Kube-OVN iptables rule: %v", err)
			return err
		}
	}
	return nil
}

func shouldCleanupUnmanagedIptablesRule(rule util.IPTableRule, capabilities gatewayNetfilterCapabilities) bool {
	return !capabilities.services && isKubeOVNServiceIptablesRule(rule) ||
		!capabilities.hostPolicy && isKubeOVNHostPolicyIptablesRule(rule)
}

func (c *Controller) applyCentralizedSNATRules(protocol string, centralGwNatIPs map[string]string, matchset string, natPost, manglePost *[]util.IPTableRule) {
	const randomFully = "--random-fully"
	for _, cidr := range slices.Sorted(maps.Keys(centralGwNatIPs)) {
		ip := centralGwNatIPs[cidr]
		if util.CheckProtocol(cidr) != protocol {
			continue
		}
		s := fmt.Sprintf("-s %s -m set ! --match-set %s dst -j SNAT --to-source %s %s", cidr, matchset, ip, randomFully)
		rule := util.IPTableRule{
			Table: NAT,
			Chain: OvnPostrouting,
			Rule:  util.DoubleQuotedFields(s),
		}
		n := len(*natPost)
		*natPost = append((*natPost)[:n-1], rule, (*natPost)[n-1])
		*manglePost = append(*manglePost, centralizedNatOutgoingNonSynDropRule(cidr, matchset))
	}
}

func getBaseIptablesRules(protocol string) []util.IPTableRule {
	if protocol == kubeovnv1.ProtocolIPv6 {
		return []util.IPTableRule{
			{Table: NAT, Chain: OvnPrerouting, Rule: strings.Fields(`-i ` + util.NodeNic + ` -m set --match-set ovn60subnets src -m set --match-set ovn60services dst -j MARK --set-xmark 0x4000/0x4000`)},
			{Table: NAT, Chain: OvnPostrouting, Rule: strings.Fields(`-m mark --mark 0x4000/0x4000 -j ` + OvnMasquerade)},
			{Table: NAT, Chain: OvnPostrouting, Rule: strings.Fields(`-m set --match-set ovn60subnets src -m set --match-set ovn60subnets dst -j ` + OvnMasquerade)},
			{Table: NAT, Chain: OvnPostrouting, Rule: strings.Fields(`-m mark --mark 0x80000/0x80000 -m set --match-set ovn60subnets-distributed-gw dst -j RETURN`)},
			{Table: NAT, Chain: OvnPostrouting, Rule: strings.Fields(`-m mark --mark 0x80000/0x80000 -j ` + OvnMasquerade)},
			{Table: NAT, Chain: OvnPostrouting, Rule: strings.Fields(`-p tcp -m tcp --tcp-flags SYN NONE -m conntrack --ctstate NEW -j RETURN`)},
			{Table: NAT, Chain: OvnPostrouting, Rule: strings.Fields(`-m set ! --match-set ovn60subnets src -m set ! --match-set ovn60other-node src -m set --match-set ovn60subnets-nat dst -j RETURN`)},
			{Table: NAT, Chain: OvnPostrouting, Rule: strings.Fields("-m set --match-set ovn60subnets-nat-policy src -m set ! --match-set ovn60subnets dst -j " + OvnNatOutGoingPolicy)},
			{Table: NAT, Chain: OvnPostrouting, Rule: strings.Fields(fmt.Sprintf(`-m mark --mark %s -j %s`, OnOutGoingNatMark, OvnMasquerade))},
			{Table: NAT, Chain: OvnPostrouting, Rule: strings.Fields(fmt.Sprintf(`-m mark --mark %s -j RETURN`, OnOutGoingForwardMark))},
			{Table: NAT, Chain: OvnPostrouting, Rule: strings.Fields(`-m set --match-set ovn60subnets-nat src -m set ! --match-set ovn60subnets dst -j ` + OvnMasquerade)},
			{Table: NAT, Chain: OvnMasquerade, Rule: strings.Fields(`-j MARK --set-xmark 0x0/0xffffffff`)},
			{Table: NAT, Chain: OvnMasquerade, Rule: strings.Fields(`-j MASQUERADE`)},
			{Table: "filter", Chain: "INPUT", Rule: strings.Fields(`-m set --match-set ovn60subnets src -j ACCEPT`)},
			{Table: "filter", Chain: "INPUT", Rule: strings.Fields(`-m set --match-set ovn60subnets dst -j ACCEPT`)},
			{Table: "filter", Chain: "INPUT", Rule: strings.Fields(`-m set --match-set ovn60services src -j ACCEPT`)},
			{Table: "filter", Chain: "INPUT", Rule: strings.Fields(`-m set --match-set ovn60services dst -j ACCEPT`)},
			{Table: "filter", Chain: "FORWARD", Rule: strings.Fields(`-m set --match-set ovn60subnets src -j ACCEPT`)},
			{Table: "filter", Chain: "FORWARD", Rule: strings.Fields(`-m set --match-set ovn60subnets dst -j ACCEPT`)},
			{Table: "filter", Chain: "FORWARD", Rule: strings.Fields(`-m set --match-set ovn60services src -j ACCEPT`)},
			{Table: "filter", Chain: "FORWARD", Rule: strings.Fields(`-m set --match-set ovn60services dst -j ACCEPT`)},
			{Table: "filter", Chain: "OUTPUT", Rule: strings.Fields(`-p udp -m udp --dport 6081 -j MARK --set-xmark 0x0`)},
			{Table: "filter", Chain: "OUTPUT", Rule: strings.Fields(`-p udp -m udp --dport 4789 -j MARK --set-xmark 0x0`)},
			{Table: MANGLE, Chain: OvnPostrouting, Rule: strings.Fields(`-p tcp -m set --match-set ovn60subnets src -m tcp --tcp-flags RST RST -m state --state INVALID -j DROP`)},
		}
	}
	return []util.IPTableRule{
		{Table: NAT, Chain: OvnPrerouting, Rule: strings.Fields(`-i ` + util.NodeNic + ` -m set --match-set ovn40subnets src -m set --match-set ovn40services dst -j MARK --set-xmark 0x4000/0x4000`)},
		{Table: NAT, Chain: OvnPostrouting, Rule: strings.Fields(`-m mark --mark 0x4000/0x4000 -j ` + OvnMasquerade)},
		{Table: NAT, Chain: OvnPostrouting, Rule: strings.Fields(`-m set --match-set ovn40subnets src -m set --match-set ovn40subnets dst -j ` + OvnMasquerade)},
		{Table: NAT, Chain: OvnPostrouting, Rule: strings.Fields(`-m mark --mark 0x80000/0x80000 -m set --match-set ovn40subnets-distributed-gw dst -j RETURN`)},
		{Table: NAT, Chain: OvnPostrouting, Rule: strings.Fields(`-m mark --mark 0x80000/0x80000 -j ` + OvnMasquerade)},
		{Table: NAT, Chain: OvnPostrouting, Rule: strings.Fields(`-p tcp -m tcp --tcp-flags SYN NONE -m conntrack --ctstate NEW -j RETURN`)},
		{Table: NAT, Chain: OvnPostrouting, Rule: strings.Fields(`-m set ! --match-set ovn40subnets src -m set ! --match-set ovn40other-node src -m set --match-set ovn40subnets-nat dst -j RETURN`)},
		{Table: NAT, Chain: OvnPostrouting, Rule: strings.Fields("-m set --match-set ovn40subnets-nat-policy src -m set ! --match-set ovn40subnets dst -j " + OvnNatOutGoingPolicy)},
		{Table: NAT, Chain: OvnPostrouting, Rule: strings.Fields(fmt.Sprintf(`-m mark --mark %s -j %s`, OnOutGoingNatMark, OvnMasquerade))},
		{Table: NAT, Chain: OvnPostrouting, Rule: strings.Fields(fmt.Sprintf(`-m mark --mark %s -j RETURN`, OnOutGoingForwardMark))},
		{Table: NAT, Chain: OvnPostrouting, Rule: strings.Fields(`-m set --match-set ovn40subnets-nat src -m set ! --match-set ovn40subnets dst -j ` + OvnMasquerade)},
		{Table: NAT, Chain: OvnMasquerade, Rule: strings.Fields(`-j MARK --set-xmark 0x0/0xffffffff`)},
		{Table: NAT, Chain: OvnMasquerade, Rule: strings.Fields(`-j MASQUERADE`)},
		{Table: "filter", Chain: "INPUT", Rule: strings.Fields(`-m set --match-set ovn40subnets src -j ACCEPT`)},
		{Table: "filter", Chain: "INPUT", Rule: strings.Fields(`-m set --match-set ovn40subnets dst -j ACCEPT`)},
		{Table: "filter", Chain: "INPUT", Rule: strings.Fields(`-m set --match-set ovn40services src -j ACCEPT`)},
		{Table: "filter", Chain: "INPUT", Rule: strings.Fields(`-m set --match-set ovn40services dst -j ACCEPT`)},
		{Table: "filter", Chain: "FORWARD", Rule: strings.Fields(`-m set --match-set ovn40subnets src -j ACCEPT`)},
		{Table: "filter", Chain: "FORWARD", Rule: strings.Fields(`-m set --match-set ovn40subnets dst -j ACCEPT`)},
		{Table: "filter", Chain: "FORWARD", Rule: strings.Fields(`-m set --match-set ovn40services src -j ACCEPT`)},
		{Table: "filter", Chain: "FORWARD", Rule: strings.Fields(`-m set --match-set ovn40services dst -j ACCEPT`)},
		{Table: "filter", Chain: "OUTPUT", Rule: strings.Fields(`-p udp -m udp --dport 6081 -j MARK --set-xmark 0x0`)},
		{Table: "filter", Chain: "OUTPUT", Rule: strings.Fields(`-p udp -m udp --dport 4789 -j MARK --set-xmark 0x0`)},
		{Table: MANGLE, Chain: OvnPostrouting, Rule: strings.Fields(`-p tcp -m set --match-set ovn40subnets src -m tcp --tcp-flags RST RST -m state --state INVALID -j DROP`)},
	}
}

func getGatewayIptablesRules(protocol string, capabilities gatewayNetfilterCapabilities) []util.IPTableRule {
	rules := getBaseIptablesRules(protocol)
	return slices.DeleteFunc(rules, func(rule util.IPTableRule) bool {
		if !capabilities.services && isKubeOVNServiceIptablesRule(rule) {
			return true
		}
		return !capabilities.hostPolicy && isKubeOVNHostPolicyIptablesRule(rule)
	})
}

func isKubeOVNServiceIptablesRule(rule util.IPTableRule) bool {
	value := strings.Join(rule.Rule, " ")
	return strings.Contains(value, "ovn40services") ||
		strings.Contains(value, "ovn60services") ||
		strings.Contains(value, "0x40000/0x40000") ||
		strings.Contains(value, "0x4000/0x4000") ||
		strings.Contains(value, "0x80000/0x80000") ||
		slices.Contains(rule.Rule, "REJECT")
}

func isKubeOVNHostPolicyIptablesRule(rule util.IPTableRule) bool {
	return rule.Table == "filter" &&
		(rule.Chain == "INPUT" || rule.Chain == "FORWARD") &&
		slices.Contains(rule.Rule, "ACCEPT")
}

func (c *Controller) cleanupKubeOVNIptablesAndIPSets() error {
	protocols, err := c.getReconcileProtocols()
	if err != nil {
		return err
	}

	for _, protocol := range protocols {
		if c.getIPSet(protocol) == nil {
			if err := c.ensureIPSetFamily(protocol); err != nil {
				klog.Errorf("failed to ensure ipset family %s for cleanup: %v", protocol, err)
				return err
			}
		}
		if c.getIptables(protocol) == nil {
			if err := c.ensureIptablesFamily(protocol); err != nil {
				klog.Warningf("failed to ensure iptables family %s for cleanup: %v", protocol, err)
			}
		}

		var iptInstances []*iptables.IPTables
		if ipt := c.getIptables(protocol); ipt != nil {
			iptInstances = append(iptInstances, ipt)
		}
		if ipt := c.getIptablesObsolete(protocol); ipt != nil {
			iptInstances = append(iptInstances, ipt)
		}

		for _, ipt := range iptInstances {
			if ipt == nil {
				continue
			}

			for _, rule := range getKubeOVNBaseIptablesRulesForCleanup(protocol) {
				bestEffortDeleteIptablesRule(ipt, rule)
			}

			if !slices.Contains(getProtocols(c.protocol), protocol) {
				// Tunnel-only family: only raw NOTRACK rules and sets need cleanup
				continue
			}

			for _, rule := range getKubeOVNJumpRulesForCleanup() {
				bestEffortDeleteIptablesRule(ipt, rule)
			}

			if err := cleanupSubnetGatewayForwardRules(ipt); err != nil {
				klog.Errorf("failed to cleanup subnet gateway FORWARD rules: %v", err)
				return err
			}

			for _, item := range gatewayIptablesChains() {
				if err := clearAndDeleteChainIfExists(ipt, item.table, item.chain); err != nil {
					klog.Errorf("failed to cleanup chain %s/%s: %v", item.table, item.chain, err)
					return err
				}
			}

			natChains, err := ipt.ListChains(NAT)
			if err != nil {
				klog.Errorf("failed to list nat chains: %v", err)
				return err
			}
			for _, chain := range natChains {
				if strings.HasPrefix(chain, OvnNatOutGoingPolicySubnet) {
					if err := clearAndDeleteChainIfExists(ipt, NAT, chain); err != nil {
						klog.Errorf("failed to cleanup nat policy chain %s: %v", chain, err)
						return err
					}
				}
			}
		}
	}

	for _, protocol := range protocols {
		if manager := c.getIPSet(protocol); manager != nil {
			if err := manager.Cleanup(); err != nil {
				return err
			}
		}
	}

	return nil
}

func kubeOVNIPSetProtocol(name string) (string, bool) {
	switch {
	case strings.HasPrefix(name, "ovn40"):
		return kubeovnv1.ProtocolIPv4, true
	case strings.HasPrefix(name, "ovn60"):
		return kubeovnv1.ProtocolIPv6, true
	default:
		return "", false
	}
}

func getKubeOVNBaseIptablesRulesForCleanup(protocol string) []util.IPTableRule {
	matchset := "ovn40subnets"
	svcMatchset := "ovn40services"
	nodePortPrefix := ""
	nodeMatchset := "ovn40" + OtherNodeSet
	localMatchSet := "ovn40" + LocalEncapSet
	if protocol == kubeovnv1.ProtocolIPv6 {
		matchset = "ovn60subnets"
		svcMatchset = "ovn60services"
		nodePortPrefix = "6-"
		nodeMatchset = "ovn60" + OtherNodeSet
		localMatchSet = "ovn60" + LocalEncapSet
	}

	nodePortRules := make([]util.IPTableRule, 0, 4)
	for _, p := range [...]string{"tcp", "udp"} {
		nodePortIPSet := fmt.Sprintf("KUBE-%sNODE-PORT-LOCAL-%s", nodePortPrefix, strings.ToUpper(p))
		nodePortRules = append(
			nodePortRules,
			util.IPTableRule{Table: NAT, Chain: Prerouting, Rule: strings.Fields(fmt.Sprintf("-p %s -m addrtype --dst-type LOCAL -m set --match-set %s dst -j MARK --set-xmark 0x80000/0x80000", p, nodePortIPSet))},
			util.IPTableRule{Table: NAT, Chain: Prerouting, Rule: strings.Fields(fmt.Sprintf("-p %s -m set --match-set %s src -m set --match-set %s dst -j MARK --set-xmark 0x4000/0x4000", p, nodeMatchset, nodePortIPSet))},
		)
	}

	rules := []util.IPTableRule{
		{Table: "filter", Chain: "INPUT", Rule: strings.Fields(fmt.Sprintf("-m set --match-set %s src -j ACCEPT", matchset))},
		{Table: "filter", Chain: "INPUT", Rule: strings.Fields(fmt.Sprintf("-m set --match-set %s dst -j ACCEPT", matchset))},
		{Table: "filter", Chain: "INPUT", Rule: strings.Fields(fmt.Sprintf("-m set --match-set %s src -j ACCEPT", svcMatchset))},
		{Table: "filter", Chain: "INPUT", Rule: strings.Fields(fmt.Sprintf("-m set --match-set %s dst -j ACCEPT", svcMatchset))},
		{Table: "filter", Chain: "FORWARD", Rule: strings.Fields(fmt.Sprintf("-m set --match-set %s src -j ACCEPT", matchset))},
		{Table: "filter", Chain: "FORWARD", Rule: strings.Fields(fmt.Sprintf("-m set --match-set %s dst -j ACCEPT", matchset))},
		{Table: "filter", Chain: "FORWARD", Rule: strings.Fields(fmt.Sprintf("-m set --match-set %s src -j ACCEPT", svcMatchset))},
		{Table: "filter", Chain: "FORWARD", Rule: strings.Fields(fmt.Sprintf("-m set --match-set %s dst -j ACCEPT", svcMatchset))},
		{Table: "filter", Chain: "INPUT", Rule: strings.Fields(fmt.Sprintf("-p tcp -m mark ! --mark 0x4000/0x4000 -m set --match-set %s dst -m conntrack --ctstate NEW -j REJECT", svcMatchset))},
		{Table: "filter", Chain: "OUTPUT", Rule: strings.Fields(fmt.Sprintf("-p tcp -m mark ! --mark 0x4000/0x4000 -m set --match-set %s dst -m conntrack --ctstate NEW -j REJECT", svcMatchset))},
		{Table: "filter", Chain: "INPUT", Rule: strings.Fields(fmt.Sprintf("-m mark ! --mark 0x4000/0x4000 -m set --match-set %s dst -m conntrack --ctstate NEW -j REJECT", svcMatchset))},
		{Table: "filter", Chain: "OUTPUT", Rule: strings.Fields(fmt.Sprintf("-m mark ! --mark 0x4000/0x4000 -m set --match-set %s dst -m conntrack --ctstate NEW -j REJECT", svcMatchset))},
		{Table: "filter", Chain: "OUTPUT", Rule: strings.Fields("-p udp -m udp --dport 6081 -j MARK --set-xmark 0x0")},
		{Table: "filter", Chain: "OUTPUT", Rule: strings.Fields("-p udp -m udp --dport 4789 -j MARK --set-xmark 0x0")},
	}

	tunnelMatchset := "ovn40" + TunnelRemoteIPSet
	if protocol == kubeovnv1.ProtocolIPv6 {
		tunnelMatchset = "ovn60" + TunnelRemoteIPSet
	}
	_, tunnelRules := generateTunnelNoTrackRules(0, tunnelMatchset, localMatchSet)
	rules = append(rules, tunnelRules...)
	return append(rules, nodePortRules...)
}

func getKubeOVNJumpRulesForCleanup() []util.IPTableRule {
	return []util.IPTableRule{
		{Table: NAT, Chain: Prerouting, Rule: []string{"-m", "comment", "--comment", "kube-ovn prerouting rules", "-j", OvnPrerouting}},
		{Table: NAT, Chain: Postrouting, Rule: []string{"-m", "comment", "--comment", "kube-ovn postrouting rules", "-j", OvnPostrouting}},
		{Table: MANGLE, Chain: Prerouting, Rule: []string{"-m", "comment", "--comment", "kube-ovn prerouting rules", "-j", OvnPrerouting}},
		{Table: MANGLE, Chain: Postrouting, Rule: []string{"-m", "comment", "--comment", "kube-ovn postrouting rules", "-j", OvnPostrouting}},
		{Table: MANGLE, Chain: Output, Rule: []string{"-m", "comment", "--comment", "kube-ovn output rules", "-j", OvnOutput}},
	}
}

func cleanupSubnetGatewayForwardRules(ipt *iptables.IPTables) error {
	rules, err := ipt.List("filter", "FORWARD")
	if err != nil {
		klog.Errorf(`failed to list iptables rule table "filter" chain "FORWARD" with err %v `, err)
		return err
	}

	pattern := fmt.Sprintf(`-m comment --comment "%s,`, util.OvnSubnetGatewayIptables)
	for _, rule := range rules {
		if !strings.Contains(rule, pattern) {
			continue
		}
		fields := util.DoubleQuotedFields(rule)
		if len(fields) < 3 {
			continue
		}

		if err = deleteIptablesRule(ipt, util.IPTableRule{Table: "filter", Chain: "FORWARD", Rule: fields[2:]}); err != nil {
			klog.Error(err)
			return err
		}
	}

	return nil
}

func clearAndDeleteChainIfExists(ipt *iptables.IPTables, table, chain string) error {
	exists, err := ipt.ChainExists(table, chain)
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}

	if err = ipt.ClearAndDeleteChain(table, chain); err != nil {
		return err
	}
	return nil
}

func (c *Controller) reconcileTProxyIPTableRules(allPods []*v1.Pod, protocol string) error {
	if !c.config.EnableTProxy {
		return nil
	}

	ipt := c.getIptables(protocol)
	if ipt == nil {
		return nil
	}
	tproxyPreRoutingRules := make([]util.IPTableRule, 0)
	tproxyOutputRules := make([]util.IPTableRule, 0)

	pods, err := c.getTProxyConditionPod(allPods, true)
	if err != nil {
		klog.Error(err)
		return err
	}

	for _, pod := range pods {
		var podIP string
		for _, ip := range util.PodIPs(*pod) {
			if util.CheckProtocol(ip) == protocol {
				podIP = ip
				break
			}
		}

		if podIP == "" {
			continue
		}

		ports := getTProxyRulePorts(pod, podIP)
		if ports.Len() == 0 {
			continue
		}

		for _, probePort := range slices.Sorted(ports.All()) {
			hostIP := c.config.NodeIPv4
			prefixLen := 32
			if protocol == kubeovnv1.ProtocolIPv6 {
				prefixLen = 128
				hostIP = c.config.NodeIPv6
			}

			tproxyOutputRules = append(tproxyOutputRules, util.IPTableRule{Table: MANGLE, Chain: OvnOutput, Rule: strings.Fields(fmt.Sprintf(`-d %s/%d -p tcp -m tcp --dport %d -j MARK --set-xmark %s`, podIP, prefixLen, probePort, tProxyOutputMarkMask))})
			tproxyPreRoutingRules = append(tproxyPreRoutingRules, util.IPTableRule{Table: MANGLE, Chain: OvnPrerouting, Rule: strings.Fields(fmt.Sprintf(`-d %s/%d -p tcp -m tcp --dport %d -j TPROXY --on-port %d --on-ip %s --tproxy-mark %s`, podIP, prefixLen, probePort, util.TProxyListenPort, hostIP, tProxyPreRoutingMarkMask))})
		}
	}

	if err := c.updateIptablesChain(ipt, MANGLE, OvnPrerouting, Prerouting, tproxyPreRoutingRules); err != nil {
		klog.Errorf("failed to update chain %s with rules %v: %v", OvnPrerouting, tproxyPreRoutingRules, err)
		return err
	}

	if err := c.updateIptablesChain(ipt, MANGLE, OvnOutput, Output, tproxyOutputRules); err != nil {
		klog.Errorf("failed to update chain %s with rules %v: %v", OvnOutput, tproxyOutputRules, err)
		return err
	}
	return nil
}

func (c *Controller) cleanTProxyIPTableRules(protocol string) {
	ipt := c.getIptables(protocol)
	if ipt == nil {
		return
	}
	for _, chain := range [2]string{OvnPrerouting, OvnOutput} {
		if err := clearAndDeleteChainIfExists(ipt, MANGLE, chain); err != nil {
			klog.Errorf("failed to clear iptables chain %v in table %v, %+v", chain, MANGLE, err)
			return
		}
	}
}

func (c *Controller) reconcileNatOutgoingPolicyIptablesChain(allSubnets []*kubeovnv1.Subnet, protocol string) error {
	ipt := c.getIptables(protocol)
	if ipt == nil {
		return nil
	}

	natPolicySubnetIptables, natPolicyRuleIptablesMap, gcNatPolicySubnetChains, err := c.generateNatOutgoingPolicyChainRules(allSubnets, protocol)
	if err != nil {
		klog.Errorf(`failed to get nat policy post routing rules with err %v `, err)
		return err
	}

	for _, chainName := range slices.Sorted(maps.Keys(natPolicyRuleIptablesMap)) {
		natPolicyRuleIptableRules := natPolicyRuleIptablesMap[chainName]
		if err = c.updateIptablesChain(ipt, NAT, chainName, "", natPolicyRuleIptableRules); err != nil {
			klog.Errorf("failed to update chain %s with rules %v: %v", chainName, natPolicyRuleIptableRules, err)
			return err
		}
	}

	if err = c.updateIptablesChain(ipt, NAT, OvnNatOutGoingPolicy, "", natPolicySubnetIptables); err != nil {
		klog.Errorf("failed to update chain %s: %v", OvnNatOutGoingPolicy, err)
		return err
	}

	for _, gcNatPolicySubnetChain := range gcNatPolicySubnetChains {
		if err = ipt.ClearAndDeleteChain(NAT, gcNatPolicySubnetChain); err != nil {
			klog.Errorf("failed to delete iptables chain %q in table %s: %v", gcNatPolicySubnetChain, NAT, err)
			return err
		}
		klog.Infof("deleted iptables chain %s in table %s", gcNatPolicySubnetChain, NAT)
	}
	return nil
}

func (c *Controller) generateNatOutgoingPolicyChainRules(allSubnets []*kubeovnv1.Subnet, protocol string) ([]util.IPTableRule, map[string][]util.IPTableRule, []string, error) {
	ipt := c.getIptables(protocol)
	if ipt == nil {
		return nil, nil, nil, nil
	}
	natPolicySubnetIptables := make([]util.IPTableRule, 0)
	natPolicyRuleIptablesMap := make(map[string][]util.IPTableRule)
	natPolicySubnetUIDs := set.Of[string]()
	gcNatPolicySubnetChains := make([]string, 0)
	subnetNames := make([]string, 0)
	subnetMap := make(map[string]*kubeovnv1.Subnet)

	subnets := c.getSubnetsNatOutGoingPolicy(allSubnets, protocol)
	for _, subnet := range subnets {
		subnetNames = append(subnetNames, subnet.Name)
		subnetMap[subnet.Name] = subnet
	}

	// To ensure the iptable rule order
	sort.Strings(subnetNames)

	getMatchProtocol := func(ips string) string {
		ip, _, _ := strings.Cut(ips, ",")
		return util.CheckProtocol(ip)
	}

	for _, subnetName := range subnetNames {
		subnet := subnetMap[subnetName]
		var natPolicyRuleIptables []util.IPTableRule
		natPolicySubnetUIDs.Insert(util.GetTruncatedUID(string(subnet.GetUID())))
		cidrBlock, err := getCidrByProtocol(subnet.Spec.CIDRBlock, protocol)
		if err != nil {
			klog.Errorf("failed to get subnet %s cidr block with protocol: %v", subnet.Name, err)
			continue
		}
		if cidrBlock == "" {
			continue
		}

		ovnNatPolicySubnetChainName := OvnNatOutGoingPolicySubnet + util.GetTruncatedUID(string(subnet.GetUID()))
		natPolicySubnetIptables = append(natPolicySubnetIptables, util.IPTableRule{Table: NAT, Chain: OvnNatOutGoingPolicy, Rule: strings.Fields(fmt.Sprintf(`-s %s -m comment --comment natPolicySubnet-%s -j %s`, cidrBlock, subnet.Name, ovnNatPolicySubnetChainName))})
		for _, rule := range subnet.Status.NatOutgoingPolicyRules {
			var markCode string
			switch rule.Action {
			case util.NatPolicyRuleActionNat:
				markCode = OnOutGoingNatMark
			case util.NatPolicyRuleActionForward:
				markCode = OnOutGoingForwardMark
			default:
				klog.Warningf("skipping nat outgoing policy rule with unknown action %q in subnet %s", rule.Action, subnet.Name)
				continue
			}

			if rule.RuleID == "" {
				continue
			}

			if rule.Match.SrcIPs != "" && getMatchProtocol(rule.Match.SrcIPs) != protocol {
				continue
			}

			if rule.Match.DstIPs != "" && getMatchProtocol(rule.Match.DstIPs) != protocol {
				continue
			}

			srcMatch := getNatOutGoingPolicyRuleIPSetName(rule.RuleID, "src", protocol, true)
			dstMatch := getNatOutGoingPolicyRuleIPSetName(rule.RuleID, "dst", protocol, true)

			var ovnNatoutGoingPolicyRule util.IPTableRule

			switch {
			case rule.Match.DstIPs != "" && rule.Match.SrcIPs != "":
				ovnNatoutGoingPolicyRule = util.IPTableRule{Table: NAT, Chain: ovnNatPolicySubnetChainName, Rule: strings.Fields(fmt.Sprintf(`-m set --match-set %s src -m set --match-set %s dst -j MARK --set-xmark %s`, srcMatch, dstMatch, markCode))}
			case rule.Match.SrcIPs != "":
				ovnNatoutGoingPolicyRule = util.IPTableRule{Table: NAT, Chain: ovnNatPolicySubnetChainName, Rule: strings.Fields(fmt.Sprintf(`-m set --match-set %s src -j MARK --set-xmark %s`, srcMatch, markCode))}
			case rule.Match.DstIPs != "":
				ovnNatoutGoingPolicyRule = util.IPTableRule{Table: NAT, Chain: ovnNatPolicySubnetChainName, Rule: strings.Fields(fmt.Sprintf(`-m set --match-set %s dst -j MARK --set-xmark %s`, dstMatch, markCode))}
			default:
				continue
			}
			natPolicyRuleIptables = append(natPolicyRuleIptables, ovnNatoutGoingPolicyRule)
		}
		natPolicyRuleIptablesMap[ovnNatPolicySubnetChainName] = natPolicyRuleIptables
	}

	existNatChains, err := ipt.ListChains(NAT)
	if err != nil {
		klog.Errorf("list chains in table nat failed")
		return nil, nil, nil, err
	}

	for _, existNatChain := range existNatChains {
		if strings.HasPrefix(existNatChain, OvnNatOutGoingPolicySubnet) &&
			!natPolicySubnetUIDs.Contains(getNatPolicySubnetChainUID(existNatChain)) {
			gcNatPolicySubnetChains = append(gcNatPolicySubnetChains, existNatChain)
		}
	}

	return natPolicySubnetIptables, natPolicyRuleIptablesMap, gcNatPolicySubnetChains, nil
}

// bestEffortDeleteIptablesRule attempts to delete an iptables rule but tolerates
// errors (e.g. when referenced ipsets don't exist, causing iptables -C to fail).
// This is used during non-primary CNI cleanup where rules may never have been created.
func bestEffortDeleteIptablesRule(ipt *iptables.IPTables, rule util.IPTableRule) {
	// If the chain does not exist, the rule was never installed; skip silently.
	if exists, err := ipt.ChainExists(rule.Table, rule.Chain); err != nil || !exists {
		return
	}
	// ipt.Exists may return an error when the rule references a target chain that
	// does not exist (exit status 2). Treat any such failure as "rule not present".
	exists, err := ipt.Exists(rule.Table, rule.Chain, rule.Rule...)
	if err != nil || !exists {
		klog.V(3).Infof("skipping best-effort iptables rule cleanup (not present) %v: %v", rule, err)
		return
	}
	if err = ipt.Delete(rule.Table, rule.Chain, rule.Rule...); err != nil {
		klog.V(3).Infof("ignoring error during best-effort iptables rule cleanup %v: %v", rule, err)
	}
}

func isIptablesRuleOrSetNotExist(err error) bool {
	if err == nil {
		return false
	}
	var iptErr *iptables.Error
	if errors.As(err, &iptErr) && iptErr.IsNotExist() {
		return true
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "doesn't exist") ||
		strings.Contains(lower, "does not exist") ||
		strings.Contains(lower, "does a matching rule exist") ||
		strings.Contains(lower, "no chain/target/match by that name") ||
		strings.Contains(lower, "table does not exist")
}

func deleteIptablesRule(ipt *iptables.IPTables, rule util.IPTableRule) error {
	if ipt == nil {
		return errors.New("iptables client is nil")
	}
	if rule.Pos != "" {
		klog.Infof("delete iptables rule by pos %s: %v", rule.Pos, rule)
		if err := ipt.Delete(rule.Table, rule.Chain, rule.Pos); err != nil {
			if isIptablesRuleOrSetNotExist(err) {
				return nil
			}
			klog.Errorf("failed to delete iptables %s rule %q: %v", rule.Chain, strings.Join(rule.Rule, " "), err)
			return err
		}
		return nil
	}
	chainExists, err := ipt.ChainExists(rule.Table, rule.Chain)
	if err != nil {
		if isIptablesRuleOrSetNotExist(err) {
			return nil
		}
		klog.Errorf("failed to check chain %s/%s existence: %v", rule.Table, rule.Chain, err)
		return err
	}
	if !chainExists {
		return nil
	}
	exists, err := ipt.Exists(rule.Table, rule.Chain, rule.Rule...)
	if err != nil {
		if isIptablesRuleOrSetNotExist(err) {
			return nil
		}
		klog.Errorf("failed to check iptables rule existence %q: %v", strings.Join(rule.Rule, " "), err)
		return err
	}
	if exists {
		klog.Infof("delete iptables rule: %v", rule)
		if err = ipt.Delete(rule.Table, rule.Chain, rule.Rule...); err != nil {
			if isIptablesRuleOrSetNotExist(err) {
				return nil
			}
			klog.Errorf("failed to delete iptables rule %q: %v", strings.Join(rule.Rule, " "), err)
			return err
		}
	}
	return nil
}

func clearObsoleteIptablesChain(ipt *iptables.IPTables, table, chain, parent string) error {
	exists, err := ipt.ChainExists(table, chain)
	if err != nil {
		klog.Error(err)
		return err
	}
	if !exists {
		return nil
	}

	rule := fmt.Sprintf(`-m comment --comment "kube-ovn %s rules" -j %s`, strings.ToLower(parent), chain)
	if err = deleteIptablesRule(ipt, util.IPTableRule{Table: table, Chain: parent, Rule: util.DoubleQuotedFields(rule)}); err != nil {
		klog.Error(err)
		return err
	}
	if err = ipt.ClearAndDeleteChain(table, chain); err != nil {
		klog.Errorf("failed to delete iptables chain %q in table %s: %v", chain, table, err)
		return err
	}
	return nil
}

func (c *Controller) cleanObsoleteIptablesRules(protocol string, rules []util.IPTableRule) error {
	ipt := c.getIptablesObsolete(protocol)
	if ipt == nil {
		return nil
	}

	tunnelMatchSet := "ovn40" + TunnelRemoteIPSet
	localMatchSet := "ovn40" + LocalEncapSet
	if protocol == kubeovnv1.ProtocolIPv6 {
		tunnelMatchSet = "ovn60" + TunnelRemoteIPSet
		localMatchSet = "ovn60" + LocalEncapSet
	}
	_, tunnelRules := generateTunnelNoTrackRules(0, tunnelMatchSet, localMatchSet)
	for _, rule := range tunnelRules {
		if err := deleteIptablesRule(ipt, rule); err != nil {
			klog.Error(err)
			return err
		}
	}

	for _, rule := range append(getObsoleteIptablesRules(protocol), rules...) {
		if err := deleteIptablesRule(ipt, rule); err != nil {
			klog.Error(err)
			return err
		}
	}

	if err := cleanObsoleteForwardRules(ipt); err != nil {
		return err
	}

	if err := c.deleteObsoleteSnatRules(ipt, NAT, Postrouting); err != nil {
		klog.Errorf("failed to delete legacy iptables rule for SNAT: %v", err)
		return err
	}

	if err := clearObsoleteIptablesChain(ipt, NAT, OvnPrerouting, Prerouting); err != nil {
		klog.Error(err)
		return err
	}
	if err := clearObsoleteIptablesChain(ipt, NAT, OvnPostrouting, Postrouting); err != nil {
		klog.Error(err)
		return err
	}

	c.iptablesMutex.Lock()
	delete(c.iptablesObsolete, protocol)
	if len(c.iptablesObsolete) == 0 {
		c.iptablesObsolete = nil
	}
	c.iptablesMutex.Unlock()
	return nil
}

func cleanObsoleteForwardRules(ipt *iptables.IPTables) error {
	forwardRules, err := ipt.List("filter", "FORWARD")
	if err != nil {
		klog.Errorf(`failed to list legacy iptables rule in "FORWARD" chain "filter" table: %v`, err)
		return err
	}
	prefix := util.OvnSubnetGatewayIptables + ","
	for _, rule := range forwardRules {
		fields := util.DoubleQuotedFields(rule)
		for _, f := range fields {
			if strings.HasPrefix(f, prefix) {
				if err = ipt.Delete("filter", "FORWARD", fields[2:]...); err != nil {
					klog.Errorf("failed to delete legacy iptables rules %q: %v", rule, err)
					return err
				}
				break
			}
		}
	}
	return nil
}

func getObsoleteIptablesRules(protocol string) []util.IPTableRule {
	if protocol == kubeovnv1.ProtocolIPv4 {
		return []util.IPTableRule{
			{Table: NAT, Chain: Postrouting, Rule: strings.Fields(`-m mark --mark 0x40000/0x40000 -j MASQUERADE`)},
			{Table: "mangle", Chain: Prerouting, Rule: strings.Fields(`-i ` + util.NodeNic + ` -m set --match-set ovn40subnets src -m set --match-set ovn40services dst -j MARK --set-xmark 0x40000/0x40000`)},
			{Table: NAT, Chain: Postrouting, Rule: strings.Fields(`-m mark --mark 0x4000/0x4000 -j MASQUERADE`)},
			{Table: NAT, Chain: Postrouting, Rule: strings.Fields(`-m set --match-set ovn40subnets src -m set --match-set ovn40subnets dst -j MASQUERADE`)},
			{Table: NAT, Chain: Postrouting, Rule: strings.Fields(`-m mark --mark 0x80000/0x80000 -m set --match-set ovn40subnets-distributed-gw dst -j RETURN`)},
			{Table: NAT, Chain: Postrouting, Rule: strings.Fields(`-m mark --mark 0x80000/0x80000 -j MASQUERADE`)},
			{Table: NAT, Chain: Postrouting, Rule: strings.Fields(`-p tcp --tcp-flags SYN NONE -m conntrack --ctstate NEW -j RETURN`)},
			{Table: NAT, Chain: Postrouting, Rule: strings.Fields(`-m set ! --match-set ovn40subnets src -m set ! --match-set ovn40other-node src -m set --match-set ovn40subnets-nat dst -j RETURN`)},
			{Table: NAT, Chain: Postrouting, Rule: strings.Fields(`-m set --match-set ovn40subnets-nat src -m set ! --match-set ovn40subnets dst -j MASQUERADE`)},
			{Table: "mangle", Chain: Prerouting, Rule: strings.Fields(`-i ` + util.NodeNic + ` -m set --match-set ovn40subnets src -m set --match-set ovn40services dst -j MARK --set-xmark 0x4000/0x4000`)},
			{Table: "filter", Chain: "INPUT", Rule: strings.Fields(`-m set --match-set ovn40subnets src -j ACCEPT`)},
			{Table: "filter", Chain: "INPUT", Rule: strings.Fields(`-m set --match-set ovn40subnets dst -j ACCEPT`)},
			{Table: "filter", Chain: "INPUT", Rule: strings.Fields(`-m set --match-set ovn40services src -j ACCEPT`)},
			{Table: "filter", Chain: "INPUT", Rule: strings.Fields(`-m set --match-set ovn40services dst -j ACCEPT`)},
			{Table: "filter", Chain: "FORWARD", Rule: strings.Fields(`-m set --match-set ovn40subnets src -j ACCEPT`)},
			{Table: "filter", Chain: "FORWARD", Rule: strings.Fields(`-m set --match-set ovn40subnets dst -j ACCEPT`)},
			{Table: "filter", Chain: "FORWARD", Rule: strings.Fields(`-m set --match-set ovn40services src -j ACCEPT`)},
			{Table: "filter", Chain: "FORWARD", Rule: strings.Fields(`-m set --match-set ovn40services dst -j ACCEPT`)},
			{Table: "filter", Chain: "OUTPUT", Rule: strings.Fields(`-p udp -m udp --dport 6081 -j MARK --set-xmark 0x0`)},
			{Table: "filter", Chain: "OUTPUT", Rule: strings.Fields(`-p udp -m udp --dport 4789 -j MARK --set-xmark 0x0`)},
		}
	}
	return []util.IPTableRule{
		{Table: NAT, Chain: Postrouting, Rule: strings.Fields(`-m mark --mark 0x40000/0x40000 -j MASQUERADE`)},
		{Table: "mangle", Chain: Prerouting, Rule: strings.Fields(`-i ` + util.NodeNic + ` -m set --match-set ovn60subnets src -m set --match-set ovn60services dst -j MARK --set-xmark 0x40000/0x40000`)},
		{Table: NAT, Chain: Postrouting, Rule: strings.Fields(`-m mark --mark 0x4000/0x4000 -j MASQUERADE`)},
		{Table: NAT, Chain: Postrouting, Rule: strings.Fields(`-m set --match-set ovn60subnets src -m set --match-set ovn60subnets dst -j MASQUERADE`)},
		{Table: NAT, Chain: Postrouting, Rule: strings.Fields(`-m mark --mark 0x80000/0x80000 -m set --match-set ovn60subnets-distributed-gw dst -j RETURN`)},
		{Table: NAT, Chain: Postrouting, Rule: strings.Fields(`-m mark --mark 0x80000/0x80000 -j ` + OvnMasquerade)},
		{Table: NAT, Chain: Postrouting, Rule: strings.Fields(`-p tcp --tcp-flags SYN NONE -m conntrack --ctstate NEW -j RETURN`)},
		{Table: NAT, Chain: Postrouting, Rule: strings.Fields(`-m set ! --match-set ovn60subnets src -m set ! --match-set ovn60other-node src -m set --match-set ovn60subnets-nat dst -j RETURN`)},
		{Table: NAT, Chain: Postrouting, Rule: strings.Fields(`-m set --match-set ovn60subnets-nat src -m set ! --match-set ovn60subnets dst -j MASQUERADE`)},
		{Table: "mangle", Chain: Prerouting, Rule: strings.Fields(`-i ` + util.NodeNic + ` -m set --match-set ovn60subnets src -m set --match-set ovn60services dst -j MARK --set-xmark 0x4000/0x4000`)},
		{Table: "filter", Chain: "INPUT", Rule: strings.Fields(`-m set --match-set ovn60subnets src -j ACCEPT`)},
		{Table: "filter", Chain: "INPUT", Rule: strings.Fields(`-m set --match-set ovn60subnets dst -j ACCEPT`)},
		{Table: "filter", Chain: "INPUT", Rule: strings.Fields(`-m set --match-set ovn60services src -j ACCEPT`)},
		{Table: "filter", Chain: "INPUT", Rule: strings.Fields(`-m set --match-set ovn60services dst -j ACCEPT`)},
		{Table: "filter", Chain: "FORWARD", Rule: strings.Fields(`-m set --match-set ovn60subnets src -j ACCEPT`)},
		{Table: "filter", Chain: "FORWARD", Rule: strings.Fields(`-m set --match-set ovn60subnets dst -j ACCEPT`)},
		{Table: "filter", Chain: "FORWARD", Rule: strings.Fields(`-m set --match-set ovn60services src -j ACCEPT`)},
		{Table: "filter", Chain: "FORWARD", Rule: strings.Fields(`-m set --match-set ovn60services dst -j ACCEPT`)},
		{Table: "filter", Chain: "OUTPUT", Rule: strings.Fields(`-p udp -m udp --dport 6081 -j MARK --set-xmark 0x0`)},
		{Table: "filter", Chain: "OUTPUT", Rule: strings.Fields(`-p udp -m udp --dport 4789 -j MARK --set-xmark 0x0`)},
	}
}

func (c *Controller) setOvnSubnetGatewayMetric() {
	nodeName := os.Getenv(util.EnvNodeName)
	c.iptablesMutex.RLock()
	iptablesMap := make(map[string]*iptables.IPTables, len(c.iptables))
	for proto, ipt := range c.iptables {
		if slices.Contains(getProtocols(c.protocol), proto) {
			iptablesMap[proto] = ipt
		}
	}
	c.iptablesMutex.RUnlock()

	for proto, iptables := range iptablesMap {
		rules, err := iptables.ListWithCounters("filter", "FORWARD")
		if err != nil {
			klog.Errorf("get proto %s iptables failed with err %v", proto, err)
			continue
		}

		for _, rule := range rules {
			if !strings.Contains(rule, util.OvnSubnetGatewayIptables) {
				continue
			}

			items := util.DoubleQuotedFields(rule)
			if len(items) != 11 {
				continue
			}

			comments := strings.Split(items[7], ",")
			if len(comments) != 2 || comments[0] != util.OvnSubnetGatewayIptables {
				continue
			}
			subnetName := comments[1]

			var direction string
			switch items[2] {
			case "-s":
				direction = "egress"
			case "-d":
				direction = "ingress"
			default:
				continue
			}

			cidr := items[3]
			proto := util.CheckProtocol(cidr)
			if proto == "" {
				klog.Errorf("failed to get protocol from cidr %q", cidr)
				continue
			}

			currentPackets, err := strconv.ParseUint(items[9], 10, 64)
			if err != nil {
				klog.Errorf("failed to parse packets %q: %v", items[9], err)
				continue
			}
			currentPacketBytes, err := strconv.ParseUint(items[10], 10, 64)
			if err != nil {
				klog.Errorf("failed to parse packet bytes %q: %v", items[10], err)
				continue
			}

			key := strings.Join([]string{subnetName, direction, proto}, "/")
			if c.gwCounters[key] == nil {
				c.gwCounters[key] = new(util.GwIPTablesCounters)
			}
			lastPackets, lastPacketBytes := c.gwCounters[key].Packets, c.gwCounters[key].PacketBytes
			c.gwCounters[key].Packets, c.gwCounters[key].PacketBytes = currentPackets, currentPacketBytes

			if lastPackets == 0 && lastPacketBytes == 0 {
				// the gwCounters may just initialize don't cal the diff values,
				// it may loss packets to calculate during a metric period
				continue
			}
			if currentPackets < lastPackets || currentPacketBytes < lastPacketBytes {
				// if currentPacketBytes < lastPacketBytes, the reason is that iptables rule is reset ,
				// it may loss packets to calculate during a metric period
				continue
			}

			diffPackets := currentPackets - lastPackets
			diffPacketBytes := currentPacketBytes - lastPacketBytes
			klog.V(3).Infof(`nodeName %s key %s cidr %s direction %s proto %s has diffPackets %d diffPacketBytes %d currentPackets %d currentPacketBytes %d lastPackets %d lastPacketBytes %d`,
				nodeName, key, cidr, direction, proto, diffPackets, diffPacketBytes, currentPackets, currentPacketBytes, lastPackets, lastPacketBytes)
			metricOvnSubnetGatewayPackets.WithLabelValues(nodeName, key, cidr, direction, proto).Add(float64(diffPackets))
			metricOvnSubnetGatewayPacketBytes.WithLabelValues(nodeName, key, cidr, direction, proto).Add(float64(diffPacketBytes))
		}
	}
}

func (c *Controller) addEgressConfig(subnet *kubeovnv1.Subnet, ip string) error {
	if (subnet.Spec.Vlan != "" && !subnet.Spec.LogicalGateway) ||
		subnet.Spec.GatewayType != kubeovnv1.GWDistributedType ||
		subnet.Spec.Vpc != c.config.ClusterRouter {
		return nil
	}

	if !subnet.Spec.NatOutgoing && subnet.Spec.ExternalEgressGateway != "" {
		podIPs := strings.Split(ip, ",")
		protocol := util.CheckProtocol(ip)
		return c.addPodPolicyRouting(protocol, subnet.Spec.ExternalEgressGateway, subnet.Spec.PolicyRoutingPriority, subnet.Spec.PolicyRoutingTableID, podIPs)
	}

	return nil
}

func (c *Controller) removeEgressConfig(subnet, ip string) error {
	if subnet == "" || ip == "" {
		return nil
	}

	podSubnet, err := c.subnetsLister.Get(subnet)
	if k8serrors.IsNotFound(err) {
		return nil
	} else if err != nil {
		klog.Errorf("failed to get subnet %s: %+v", subnet, err)
		return err
	}

	if (podSubnet.Spec.Vlan != "" && !podSubnet.Spec.LogicalGateway) ||
		podSubnet.Spec.GatewayType != kubeovnv1.GWDistributedType ||
		podSubnet.Spec.Vpc != c.config.ClusterRouter {
		return nil
	}

	if !podSubnet.Spec.NatOutgoing && podSubnet.Spec.ExternalEgressGateway != "" {
		podIPs := strings.Split(ip, ",")
		protocol := util.CheckProtocol(ip)
		return c.deletePodPolicyRouting(protocol, podSubnet.Spec.ExternalEgressGateway, podSubnet.Spec.PolicyRoutingPriority, podSubnet.Spec.PolicyRoutingTableID, podIPs)
	}

	return nil
}

func (c *Controller) setExGateway() error {
	if c.vswitchTables == nil {
		return errors.New("vswitch table provider is nil")
	}
	node, err := c.nodesLister.Get(c.config.NodeName)
	if err != nil {
		klog.Errorf("failed to get node, %v", err)
		return err
	}
	var isUserspaceDP bool
	isUserspaceDP, err = ovs.IsUserspaceDataPath(c.vswitchTables)
	if err != nil {
		klog.Error(err)
		return err
	}
	enable := node.Labels[util.ExGatewayLabel]
	externalBridge := util.ExternalBridgeName(c.config.ExternalGatewaySwitch)
	if enable == "true" {
		cm, err := c.config.KubeClient.CoreV1().ConfigMaps(c.config.ExternalGatewayConfigNS).Get(context.Background(), util.ExternalGatewayConfig, metav1.GetOptions{})
		if err != nil {
			if !k8serrors.IsNotFound(err) {
				klog.Errorf("failed to get ovn-external-gw-config, %v", err)
				return err
			}
			if !c.exGatewayConfigMissing.Swap(true) {
				klog.Infof("configmap %s/%s not found, no cluster default external gateway configured", c.config.ExternalGatewayConfigNS, util.ExternalGatewayConfig)
			}
			return c.disableExGateway(externalBridge, isUserspaceDP)
		}

		if c.exGatewayConfigMissing.Swap(false) {
			klog.Infof("configmap %s/%s found, configuring cluster default external gateway", c.config.ExternalGatewayConfigNS, util.ExternalGatewayConfig)
		}

		linkName, exist := cm.Data["external-gw-nic"]
		if !exist || len(linkName) == 0 {
			err = errors.New("external-gw-nic not configured in ovn-external-gw-config")
			klog.Error(err)
			return err
		}

		if !isUserspaceDP {
			link, err := netlink.LinkByName(linkName)
			if err != nil {
				klog.Errorf("failed to get nic %s, %v", linkName, err)
				return err
			}
			if err := netlink.LinkSetUp(link); err != nil {
				klog.Errorf("failed to set gateway nic %s up, %v", linkName, err)
				return err
			}
		}

		externalBrReady := false
		// if external nic already attached into another bridge
		if existBr, err := c.vswitchPortToBridge(linkName); err == nil {
			if existBr == externalBridge {
				externalBrReady = true
			} else {
				klog.Infof("external bridge should change from %s to %s, delete external bridge %s", existBr, externalBridge, existBr)
				deleteErr := ovs.DeleteVswitchBridge(context.Background(), c.vswitchTables, existBr)
				if deleteErr != nil {
					err = fmt.Errorf("failed to del external br %s, %w", existBr, deleteErr)
					klog.Error(err)
					return err
				}
			}
		}

		if !externalBrReady {
			klog.Infof("create external bridge %s and add nic %s", externalBridge, linkName)
			if err := ovs.EnsureVswitchBridge(context.Background(), c.vswitchTables, ovs.VswitchBridgeConfig{Name: externalBridge}); err != nil {
				return fmt.Errorf("failed to enable external gateway bridge: %w", err)
			}
			if err := ovs.EnsureVswitchPort(context.Background(), c.vswitchTables, ovs.VswitchPortConfig{
				BridgeName: externalBridge,
				Port:       &vswitch.Port{Name: linkName},
				Interface:  &vswitch.Interface{Name: linkName},
			}); err != nil {
				return fmt.Errorf("failed to enable external gateway port: %w", err)
			}
		}
		if err = c.config.addOvnMapping("ovn-bridge-mappings", c.config.ExternalGatewaySwitch, externalBridge, true); err != nil {
			klog.Error(err)
			return err
		}
		return nil
	}

	return c.disableExGateway(externalBridge, isUserspaceDP)
}

func (c *Controller) disableExGateway(externalBridge string, isUserspaceDP bool) error {
	brExists, err := c.vswitchBridgeExists(externalBridge)
	if err != nil {
		return fmt.Errorf("failed to check OVS bridge existence: %w", err)
	}
	if !brExists {
		return nil
	}

	providerNetworks, err := c.providerNetworksLister.List(labels.Everything())
	if err != nil && !k8serrors.IsNotFound(err) {
		klog.Errorf("failed to list provider networks: %v", err)
		return err
	}

	for _, pn := range providerNetworks {
		if util.ExternalBridgeName(pn.Name) == externalBridge {
			return nil
		}
	}

	keepExternalSubnet := false
	externalSubnet, err := c.subnetsLister.Get(c.config.ExternalGatewaySwitch)
	if err != nil {
		if !k8serrors.IsNotFound(err) {
			klog.Errorf("failed to get subnet %s, %v", c.config.ExternalGatewaySwitch, err)
			return err
		}
	} else {
		if externalSubnet.Spec.Vlan != "" {
			keepExternalSubnet = true
		}
	}

	if !isUserspaceDP && !keepExternalSubnet {
		klog.Infof("delete external bridge %s", externalBridge)
		if err := ovs.DeleteVswitchBridge(context.Background(), c.vswitchTables, externalBridge); err != nil {
			err = fmt.Errorf("failed to disable external gateway, %w", err)
			klog.Error(err)
			return err
		}
	}
	return nil
}

func (c *Controller) getLocalPodIPsNeedPR(pods []*v1.Pod, protocol string) map[policyRouteMeta][]string {
	localPodIPs := make(map[policyRouteMeta][]string)
	for _, pod := range pods {
		if !pod.DeletionTimestamp.IsZero() ||
			pod.Annotations[util.LogicalSwitchAnnotation] == "" ||
			pod.Annotations[util.IPAddressAnnotation] == "" {
			continue
		}

		subnet, err := c.subnetsLister.Get(pod.Annotations[util.LogicalSwitchAnnotation])
		if err != nil {
			klog.Errorf("failed to get subnet %s: %+v", pod.Annotations[util.LogicalSwitchAnnotation], err)
			continue
		}

		if subnet.Spec.NatOutgoing ||
			subnet.Spec.ExternalEgressGateway == "" ||
			subnet.Spec.Vpc != c.config.ClusterRouter ||
			subnet.Spec.GatewayType != kubeovnv1.GWDistributedType {
			continue
		}
		if subnet.Spec.Vlan != "" && !subnet.Spec.LogicalGateway {
			continue
		}

		ips := make([]string, 0, 2)
		if len(pod.Status.PodIPs) != 0 {
			if len(pod.Status.PodIPs) == 2 && protocol == kubeovnv1.ProtocolIPv6 {
				ips = append(ips, pod.Status.PodIPs[1].IP)
			} else if util.CheckProtocol(pod.Status.PodIP) == protocol {
				ips = append(ips, pod.Status.PodIP)
			}
		} else {
			ipv4, ipv6 := util.SplitStringIP(pod.Annotations[util.IPAddressAnnotation])
			if ipv4 != "" && protocol == kubeovnv1.ProtocolIPv4 {
				ips = append(ips, ipv4)
			}
			if ipv6 != "" && protocol == kubeovnv1.ProtocolIPv6 {
				ips = append(ips, ipv6)
			}
		}

		if len(ips) != 0 {
			meta := policyRouteMeta{
				priority: subnet.Spec.PolicyRoutingPriority,
				tableID:  subnet.Spec.PolicyRoutingTableID,
			}

			egw := util.SplitTrimmed(subnet.Spec.ExternalEgressGateway, ",")
			if len(egw) == 0 {
				continue
			}
			if util.CheckProtocol(egw[0]) == protocol {
				meta.gateway = egw[0]
				if util.CheckProtocol(ips[0]) == protocol {
					localPodIPs[meta] = append(localPodIPs[meta], ips[0])
				} else if len(ips) >= 2 {
					localPodIPs[meta] = append(localPodIPs[meta], ips[1])
				}
			} else if len(egw) == 2 && len(ips) == 2 {
				meta.gateway = egw[1]
				localPodIPs[meta] = append(localPodIPs[meta], ips[1])
			}
		}
	}

	return localPodIPs
}

func (c *Controller) getSubnetsNeedPR(subnets []*kubeovnv1.Subnet, protocol string) (map[policyRouteMeta]string, error) {
	subnetsNeedPR := make(map[policyRouteMeta]string)
	node, err := c.nodesLister.Get(c.config.NodeName)
	if err != nil {
		klog.Errorf("failed to get node %s: %v", c.config.NodeName, err)
		return nil, err
	}

	for _, subnet := range subnets {
		if !subnet.DeletionTimestamp.IsZero() ||
			subnet.Spec.NatOutgoing ||
			subnet.Spec.ExternalEgressGateway == "" ||
			(subnet.Spec.Vlan != "" && !subnet.Spec.LogicalGateway) ||
			subnet.Spec.GatewayType != kubeovnv1.GWCentralizedType ||
			subnet.Spec.Vpc != c.config.ClusterRouter ||
			(subnet.Spec.Protocol != kubeovnv1.ProtocolDual && subnet.Spec.Protocol != protocol) {
			continue
		}

		isGatewayNode := util.GatewayContains(subnet.Spec.GatewayNode, c.config.NodeName) ||
			(subnet.Spec.GatewayNode == "" && util.MatchLabelSelectors(subnet.Spec.GatewayNodeSelectors, node.Labels))
		if !isGatewayNode {
			continue
		}

		meta := policyRouteMeta{
			priority: subnet.Spec.PolicyRoutingPriority,
			tableID:  subnet.Spec.PolicyRoutingTableID,
		}
		egw := util.SplitTrimmed(subnet.Spec.ExternalEgressGateway, ",")
		if len(egw) == 0 {
			continue
		}
		if util.CheckProtocol(subnet.Spec.CIDRBlock) == kubeovnv1.ProtocolDual && protocol == kubeovnv1.ProtocolIPv6 {
			if len(egw) == 2 {
				meta.gateway = egw[1]
			} else if util.CheckProtocol(egw[0]) == protocol {
				meta.gateway = egw[0]
			}
		} else {
			meta.gateway = egw[0]
		}
		if meta.gateway != "" {
			cidrBlock, err := getCidrByProtocol(subnet.Spec.CIDRBlock, protocol)
			if err == nil && cidrBlock != "" {
				subnetsNeedPR[meta] = cidrBlock
			}
		}
	}

	return subnetsNeedPR, nil
}

func (c *Controller) deleteObsoleteSnatRules(ipt *iptables.IPTables, table, chain string) error {
	rules, err := ipt.List(table, chain)
	if err != nil {
		klog.Errorf("failed to list iptables rules in table %v chain %v, %+v", table, chain, err)
		return err
	}

	for _, rule := range rules {
		if !strings.Contains(rule, "--to-source") {
			continue
		}

		// "-A POSTROUTING -s 100.168.10.0/24 -m set ! --match-set ovn40subnets dst -j SNAT --to-source 172.17.0.3"
		rule := rule[4+len(chain):]
		spec := util.DoubleQuotedFields(rule)
		if err = ipt.Delete(table, chain, spec...); err != nil {
			klog.Errorf(`failed to delete iptables rule "%s": %v`, rule, err)
			return err
		}
	}

	return nil
}

func getNatOutGoingPolicyRuleIPSetName(ruleID, srcOrDst, protocol string, hasPrefix bool) string {
	prefix := ""

	if hasPrefix {
		prefix = "ovn40"
		if protocol == kubeovnv1.ProtocolIPv6 {
			prefix = "ovn60"
		}
	}

	return prefix + NatOutGoingPolicyRuleSet + fmt.Sprintf("%s-%s", ruleID, srcOrDst)
}

func isNatOutGoingPolicyRuleIPSet(ipsetName string) bool {
	return strings.HasPrefix(ipsetName, "ovn40"+NatOutGoingPolicyRuleSet) ||
		strings.HasPrefix(ipsetName, "ovn60"+NatOutGoingPolicyRuleSet)
}

func getNatOutGoingPolicyRuleIPSetItem(ipsetName string) (string, string) {
	items := strings.Split(ipsetName[len("ovn40")+len(NatOutGoingPolicyRuleSet):], "-")
	ruleID := items[0]
	srcOrDst := items[1]
	return ruleID, srcOrDst
}

func getNatPolicySubnetChainUID(chainName string) string {
	return chainName[len(OvnNatOutGoingPolicySubnet):]
}

func formatIPsetUnPrefix(ipsetName string) string {
	return ipsetName[len("ovn40"):]
}
