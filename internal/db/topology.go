package db

import (
	"fmt"

	"github.com/ovn-kubernetes/libovsdb/ovsdb"
)

// Topology describes the switch and router configuration reconciled as
// one unit. Workload ports have a separate lifetime controlled by CNI.
type Topology struct {
	Switches map[string]*Switch
	Routers  map[string]*Router
}

type Switch struct {
	Network   string
	Config    map[string]string
	Ports     map[string]*SwitchPort
	ACLs      []ovsdb.Row
	Balancers map[string]ovsdb.Row
}

type Router struct {
	Options               map[string]string
	Ports                 map[string]*RouterPort
	Routes, Policies, NAT []ovsdb.Row
}

type SwitchPort struct {
	Type, Addresses, Security string
	Options                   map[string]string
	VLAN                      int64
}

type RouterPort struct {
	MAC      string
	Networks []string
	Options  map[string]string
}

func NewTopology() *Topology {
	return &Topology{Switches: map[string]*Switch{}, Routers: map[string]*Router{}}
}

func (t *Topology) Switch(name string) *Switch {
	if t.Switches[name] == nil {
		t.Switches[name] = &Switch{Config: map[string]string{}, Ports: map[string]*SwitchPort{}, Balancers: map[string]ovsdb.Row{}}
	}
	return t.Switches[name]
}

func (t *Topology) Router(name string) *Router {
	if t.Routers[name] == nil {
		t.Routers[name] = &Router{Options: map[string]string{}, Ports: map[string]*RouterPort{}}
	}
	return t.Routers[name]
}

func (t *Topology) Connect(router, sw, lrp, lsp, mac string, networks []string) {
	t.Router(router).Ports[lrp] = &RouterPort{MAC: mac, Networks: networks, Options: map[string]string{}}
	t.Switch(sw).Ports[lsp] = &SwitchPort{Type: "router", Addresses: "router", Options: map[string]string{"router-port": lrp}}
}

func (s *Switch) Localnet(name, physnet string, vlan int64) {
	s.Ports[name] = &SwitchPort{Type: "localnet", Addresses: "unknown", Options: map[string]string{"network_name": physnet}, VLAN: vlan}
}

func (s *Switch) ACL(direction string, priority int, match, action string, tier int, afterLB bool) {
	rule := ovsdb.Row{"direction": direction, "priority": priority, "match": match, "action": action, "tier": tier}
	if afterLB {
		rule["options"] = Map(map[string]string{"apply-after-lb": "true"})
	}
	s.ACLs = append(s.ACLs, rule)
}

// ECMP paths are separate rows with a shared table, prefix and policy.
func (r *Router) Route(table, dst, via, out string) {
	row := ovsdb.Row{"route_table": table, "ip_prefix": dst, "nexthop": via, "policy": "dst-ip"}
	if out != "" {
		row["output_port"] = out
	}
	r.Routes = append(r.Routes, row)
}

func (r *Router) Reroute(priority int, match, next string) {
	r.Policies = append(r.Policies, ovsdb.Row{"priority": priority, "match": match, "action": "reroute", "nexthops": Set(next)})
}

func (r *Router) SNAT(external, logical, out string) {
	r.NAT = append(r.NAT, ovsdb.Row{"type": "snat", "external_ip": external, "logical_ip": logical, "priority": 100, "match": fmt.Sprintf("outport == %q", out)})
}
