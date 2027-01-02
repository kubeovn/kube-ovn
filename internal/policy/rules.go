package policy

import (
	"fmt"
	"math"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	core "k8s.io/api/core/v1"
	networking "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/kubeovn/kube-ovn/v2/internal/db"
	"github.com/kubeovn/kube-ovn/v2/internal/db/nb"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
)

const (
	ingress = nb.ACLDirectionToLport
	egress  = nb.ACLDirectionFromLport

	// Tier zero is reserved for fabric ACLs.
	standaloneTier    = 1
	adminTier         = 1
	networkPolicyTier = 2
	baselineTier      = 3

	defaultPriority   = 1
	allowPriority     = 2000
	isolationPriority = 1000
)

type rule struct {
	direction, action, namespace string
	tier, priority               int
	peers                        []networking.NetworkPolicyPeer
	ports                        []networking.NetworkPolicyPort
}

func (sw *switchPolicy) compileRules(policies []networking.NetworkPolicy, cluster []clusterPolicy, enabled bool) error {
	nativeTier, lastTier := standaloneTier, standaloneTier
	if enabled {
		nativeTier, lastTier = networkPolicyTier, baselineTier
	}
	for _, direction := range []string{ingress, egress} {
		for tier := 0; tier < lastTier; tier++ {
			sw.add(sw.local, rule{direction: direction, tier: tier, priority: defaultPriority, action: nb.ACLActionPass}, "", "")
		}
		sw.add(sw.local, rule{direction: direction, tier: lastTier, priority: defaultPriority, action: nb.ACLActionAllowRelated}, "", "")
	}
	for _, p := range cluster {
		subjects := selectPods(sw.local, p.subject, "")
		if len(subjects) == 0 {
			continue
		}
		for _, r := range p.rules {
			if err := sw.apply(subjects, r); err != nil {
				return fmt.Errorf("ClusterNetworkPolicy %s: %w", p.name, err)
			}
		}
	}
	isolated := map[string][]*endpoint{}
	for _, p := range policies {
		spec := p.Spec
		subjects := selectPods(sw.local, networking.NetworkPolicyPeer{PodSelector: &spec.PodSelector}, p.Namespace)
		if len(subjects) == 0 {
			continue
		}
		types := spec.PolicyTypes
		if len(types) == 0 {
			types = []networking.PolicyType{networking.PolicyTypeIngress}
			if len(spec.Egress) > 0 {
				types = append(types, networking.PolicyTypeEgress)
			}
		}
		allow := rule{namespace: p.Namespace, tier: nativeTier, priority: allowPriority, action: nb.ACLActionAllowRelated}
		if slices.Contains(types, networking.PolicyTypeIngress) {
			isolated[ingress] = append(isolated[ingress], subjects...)
			for _, in := range spec.Ingress {
				allow.direction, allow.peers, allow.ports = ingress, in.From, in.Ports
				if err := sw.apply(subjects, allow); err != nil {
					return fmt.Errorf("NetworkPolicy %s/%s ingress: %w", p.Namespace, p.Name, err)
				}
			}
		}
		if slices.Contains(types, networking.PolicyTypeEgress) {
			isolated[egress] = append(isolated[egress], subjects...)
			for _, out := range spec.Egress {
				allow.direction, allow.peers, allow.ports = egress, out.To, out.Ports
				if err := sw.apply(subjects, allow); err != nil {
					return fmt.Errorf("NetworkPolicy %s/%s egress: %w", p.Namespace, p.Name, err)
				}
			}
		}
	}
	for direction, subjects := range isolated {
		sw.add(subjects, rule{direction: direction, tier: nativeTier, priority: isolationPriority, action: nb.ACLActionDrop}, "", "")
	}
	return nil
}

func selectPods(candidates []*endpoint, peer networking.NetworkPolicyPeer, namespace string) []*endpoint {
	var matched []*endpoint
	for _, e := range candidates {
		if peer.NamespaceSelector == nil && namespace != "" && e.pod.Namespace != namespace {
			continue
		}
		if model.Match(peer.NamespaceSelector, e.namespaceLabels) && model.Match(peer.PodSelector, e.pod.Labels) {
			matched = append(matched, e)
		}
	}
	return matched
}

func values(items []string) string {
	slices.Sort(items)
	items = slices.Compact(items)
	if len(items) == 1 {
		return items[0]
	}
	return "{" + strings.Join(items, ", ") + "}"
}

func portMatch(subjects []*endpoint, direction string) string {
	ports := make([]string, 0, len(subjects))
	for _, e := range subjects {
		ports = append(ports, strconv.Quote(e.port))
	}
	field := "outport"
	if direction == egress {
		field = "inport"
	}
	return field + " == " + values(ports)
}

func (sw *switchPolicy) add(subjects []*endpoint, r rule, peer, port string) {
	match := portMatch(subjects, r.direction) + " && ip"
	if peer != "" {
		match += " && " + peer
	}
	if port != "" {
		match += " && " + port
	}
	sw.acls = append(sw.acls, model.ACL{Switch: sw.segment.Switch, Direction: r.direction, Tier: r.tier, Priority: r.priority, Action: r.action, Match: match})
}

func ipField(ip netip.Addr, direction string) string {
	field := db.OVNIPv6
	if ip.Is4() {
		field = db.OVNIPv4
	}
	if direction == egress {
		return field + ".dst"
	}
	return field + ".src"
}

func blockMatch(block *networking.IPBlock, direction string) (string, error) {
	cidr, err := netip.ParsePrefix(block.CIDR)
	if err != nil {
		return "", err
	}
	field := ipField(cidr.Addr(), direction)
	match := field + " == " + cidr.Masked().String()
	var except []string
	for _, raw := range block.Except {
		prefix, err := netip.ParsePrefix(raw)
		if err != nil || prefix.Bits() < cidr.Bits() || !cidr.Contains(prefix.Addr()) {
			return "", fmt.Errorf("invalid exception %q for %s", raw, cidr)
		}
		except = append(except, prefix.Masked().String())
	}
	if len(except) > 0 {
		match += " && " + field + " != " + values(except)
	}
	return match, nil
}

func (sw *switchPolicy) apply(subjects []*endpoint, r rule) error {
	// No peers includes external addresses. An explicitly selected empty
	// membership must instead produce no allow rule.
	if len(r.peers) == 0 {
		return sw.expandPorts(subjects, r, sw.peers, "", true)
	}
	for _, peer := range r.peers {
		if peer.IPBlock != nil {
			match, err := blockMatch(peer.IPBlock, r.direction)
			if err != nil {
				return err
			}
			if err := sw.expandPorts(subjects, r, sw.peers, match, true); err != nil {
				return err
			}
			continue
		}
		selected := selectPods(sw.peers, peer, r.namespace)
		if len(selected) > 0 {
			if err := sw.expandPorts(subjects, r, selected, "", false); err != nil {
				return err
			}
		}
	}
	return nil
}

func (sw *switchPolicy) expandPorts(subjects []*endpoint, r rule, peers []*endpoint, block string, unrestricted bool) error {
	emit := func(local, remote []*endpoint, l4 string, requireIdentity bool) {
		if unrestricted && !requireIdentity {
			sw.add(local, r, block, l4)
			return
		}
		addresses := map[string][]string{}
		for _, e := range remote {
			for _, ip := range e.addresses {
				field := ipField(ip, r.direction)
				addresses[field] = append(addresses[field], ip.String())
			}
		}
		for field, ips := range addresses {
			if block != "" && !strings.HasPrefix(block, field+" ") {
				continue
			}
			match := field + " == " + values(ips)
			if block != "" {
				match += " && " + block
			}
			sw.add(local, r, match, l4)
		}
	}
	if len(r.ports) == 0 {
		emit(subjects, peers, "", false)
		return nil
	}
	for _, p := range r.ports {
		proto := core.ProtocolTCP
		if p.Protocol != nil {
			proto = *p.Protocol
		}
		protocol, err := protocolName(proto)
		if err != nil {
			return err
		}
		if p.Port == nil {
			emit(subjects, peers, protocol, false)
			continue
		}
		if p.Port.Type == intstr.String {
			destinations := peers
			if r.direction == ingress {
				destinations = subjects
			}
			for number, group := range namedPorts(destinations, p.Port.StrVal, proto) {
				l4 := fmt.Sprintf("%s.dst == %d", protocol, number)
				if r.direction == ingress {
					emit(group, peers, l4, false)
				} else {
					emit(subjects, group, l4, true)
				}
			}
			continue
		}
		start := p.Port.IntVal
		if start < 1 || start > math.MaxUint16 {
			return fmt.Errorf("invalid port %d", start)
		}
		match := fmt.Sprintf("%s.dst == %d", protocol, start)
		if p.EndPort != nil {
			if *p.EndPort < start || *p.EndPort > math.MaxUint16 {
				return fmt.Errorf("invalid endPort %d", *p.EndPort)
			}
			match = fmt.Sprintf("%s.dst >= %d && %s.dst <= %d", protocol, start, protocol, *p.EndPort)
		}
		emit(subjects, peers, match, false)
	}
	return nil
}

func protocolName(p core.Protocol) (string, error) {
	switch p {
	case core.ProtocolTCP, "":
		return nb.LoadBalancerProtocolTCP, nil
	case core.ProtocolUDP:
		return nb.LoadBalancerProtocolUDP, nil
	case core.ProtocolSCTP:
		return nb.LoadBalancerProtocolSCTP, nil
	default:
		return "", fmt.Errorf("unknown protocol %q", p)
	}
}

// Resolve on the destination only. Different pods can expose the same
// named port on different numbers, even within a single Service.
func namedPorts(destinations []*endpoint, name string, proto core.Protocol) map[int32][]*endpoint {
	groups := map[int32][]*endpoint{}
	for _, e := range destinations {
		collect := func(c core.Container) {
			for _, port := range c.Ports {
				if port.Name == name && (port.Protocol == proto || port.Protocol == "" && proto == core.ProtocolTCP) {
					groups[port.ContainerPort] = append(groups[port.ContainerPort], e)
				}
			}
		}
		for _, c := range e.pod.Spec.Containers {
			collect(c)
		}
		for _, c := range e.pod.Spec.InitContainers {
			if c.RestartPolicy != nil && *c.RestartPolicy == core.ContainerRestartPolicyAlways {
				collect(c)
			}
		}
	}
	return groups
}
