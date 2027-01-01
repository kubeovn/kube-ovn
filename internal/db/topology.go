package db

import (
	"fmt"

	"github.com/kubeovn/kube-ovn/v2/internal/db/nb"
)

const (
	OVNIPv4       = "ip4"
	OVNIPv6       = "ip6"
	ChassisOption = "chassis"

	routerPortType     = "router"
	localnetPortType   = "localnet"
	routerPortOption   = "router-port"
	networkNameOption  = "network_name"
	applyAfterLBOption = "apply-after-lb"
	snatPriority       = 100
)

// Topology describes the switch and router configuration reconciled as
// one unit. Workload ports have a separate lifetime controlled by CNI.
type Topology struct {
	Switches map[string]*Switch
	Routers  map[string]*Router
}

type Switch struct {
	// A non-nil set fences workload ports missing from the latest policy snapshot.
	WorkloadPorts map[string]bool
	Network       string
	Config        map[string]string
	Ports         map[string]*nb.LogicalSwitchPort
	ACLs          []nb.ACL
	Balancers     map[string]nb.LoadBalancer
}

type Router struct {
	Options  map[string]string
	Ports    map[string]*nb.LogicalRouterPort
	Routes   []nb.LogicalRouterStaticRoute
	Policies []nb.LogicalRouterPolicy
	NAT      []nb.NAT
}

func NewTopology() *Topology {
	return &Topology{Switches: map[string]*Switch{}, Routers: map[string]*Router{}}
}

func (t *Topology) Switch(name string) *Switch {
	if t.Switches[name] == nil {
		t.Switches[name] = &Switch{Config: map[string]string{}, Ports: map[string]*nb.LogicalSwitchPort{}, Balancers: map[string]nb.LoadBalancer{}}
	}
	return t.Switches[name]
}

func (t *Topology) Router(name string) *Router {
	if t.Routers[name] == nil {
		t.Routers[name] = &Router{Options: map[string]string{}, Ports: map[string]*nb.LogicalRouterPort{}}
	}
	return t.Routers[name]
}

func (t *Topology) Connect(router, sw, lrp, lsp, mac string, networks []string) {
	t.Router(router).Ports[lrp] = &nb.LogicalRouterPort{MAC: mac, Networks: networks, Options: map[string]string{}}
	t.Switch(sw).Ports[lsp] = &nb.LogicalSwitchPort{Type: routerPortType, Addresses: []string{routerPortType}, Options: map[string]string{routerPortOption: lrp}}
}

func (s *Switch) Localnet(name, physnet string, vlan int64) {
	port := &nb.LogicalSwitchPort{Type: localnetPortType, Addresses: []string{"unknown"}, Options: map[string]string{networkNameOption: physnet}}
	if vlan > 0 {
		port.TagRequest = new(int(vlan))
	}
	s.Ports[name] = port
}

func (s *Switch) ACL(direction string, priority int, match, action string, tier int, afterLB bool) {
	rule := nb.ACL{Direction: direction, Priority: priority, Match: match, Action: action, Tier: tier}
	if afterLB {
		rule.Options = map[string]string{applyAfterLBOption: "true"}
	}
	s.ACLs = append(s.ACLs, rule)
}

// ECMP paths are separate rows with a shared table, prefix and policy.
func (r *Router) Route(table, dst, via, out string) {
	route := nb.LogicalRouterStaticRoute{RouteTable: table, IPPrefix: dst, Nexthop: via, Policy: new(nb.LogicalRouterStaticRoutePolicyDstIP)}
	if out != "" {
		route.OutputPort = &out
	}
	r.Routes = append(r.Routes, route)
}

func (r *Router) Reroute(priority int, match, next string) {
	r.Policies = append(r.Policies, nb.LogicalRouterPolicy{
		Priority: priority, Match: match, Action: nb.LogicalRouterPolicyActionReroute, Nexthops: []string{next},
	})
}

func (r *Router) SNAT(external, logical, out string) {
	r.NAT = append(r.NAT, nb.NAT{
		Type: nb.NATTypeSNAT, ExternalIP: external, LogicalIP: logical, Priority: snatPriority, Match: fmt.Sprintf("outport == %q", out),
	})
}
