package model

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/netip"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
)

const (
	Driver    = "net.kubeovn.io"
	Class     = "pod-net.kubeovn.io"
	Key       = "kubeovn.io/"
	IntentKey = Key + "intent"
	Gate      = Key + "claim-ready"
	Claim     = "pod-net"
)

func ID(parts ...any) string {
	data, _ := json.Marshal(parts)
	return fmt.Sprintf("%x", sha256.Sum256(data))[:20]
}
func MAC(parts ...any) string {
	key := ID(parts...)
	return fmt.Sprintf("02:%s:%s:%s:%s:%s", key[:2], key[2:4], key[4:6], key[6:8], key[8:10])
}
func Match(s *metav1.LabelSelector, values map[string]string) bool {
	if s == nil {
		return true
	}
	selector, err := metav1.LabelSelectorAsSelector(s)
	return err == nil && selector.Matches(labels.Set(values))
}
func Family(ip netip.Addr) string {
	if ip.Is4() {
		return "IPv4"
	}
	return "IPv6"
}

type Intent struct {
	ClaimName  string
	Interfaces []Selection
}
type Selection struct {
	api.Attachment
	NetworkUID, SubnetUID string
}

type Pod struct {
	Namespace, Name, UID, ClaimUID string
	Ports                          []Port
}
type Port struct {
	Name, Switch, Interface, MAC string
	Primary                      bool
	MTU                          int
	Addresses                    []netip.Prefix
	Routes                       []api.AttachedRoute
}
type Route struct {
	Dst, Via, Out, Table string
	ECMP                 bool
}
type EgressSource struct {
	IP     netip.Addr
	Labels map[string]string
}
type Segment struct {
	GatewayIndex                   int
	EgressUID                      string
	EgressSources                  []EgressSource
	Name, UID, Switch, Router, VRF string
	Network, NetworkUID, Node      string
	Table                          int
	Spec                           api.SubnetSpec
	Prefixes                       []netip.Prefix
	Gateways, Hosts                []netip.Addr
	HostName, GatewayMAC, HostMAC  string
	BridgeActive                   bool
	Transit                        bool
	Source                         api.Source
	VNI, UDP, MTU                  int
	Fabric                         string
	Routes                         []Route
	Egress                         *api.EgressPolicySpec
}

func (s Segment) Gateway(family string) netip.Addr {
	for _, ip := range s.Gateways {
		if Family(ip) == family {
			return ip
		}
	}
	return netip.Addr{}
}
func (s Segment) Prefix(ip netip.Addr) (netip.Prefix, error) {
	for _, p := range s.Prefixes {
		if p.Contains(ip) {
			return netip.PrefixFrom(ip, p.Bits()), nil
		}
	}
	return netip.Prefix{}, fmt.Errorf("%s outside subnet %s", ip, s.Name)
}

type Host struct {
	Name, UID string
	Labels    map[string]string
	Addresses map[string][]netip.Addr
}
type Snapshot struct {
	Host     Host
	Backend  string
	Segments []Segment
	Profiles map[string]api.FabricProfileSpec
	Native   map[string]api.RouteNode
	Policies []ACL
	Services []VIP
}
type ACL struct {
	Tier                             int
	BeforeLB                         bool
	Switch, Direction, Match, Action string
	Priority                         int
}
type VIP struct {
	AffinityTimeout           int
	Switch, Address, Protocol string
	Backends                  []string
}
type Report struct {
	Installed         bool
	Host              Host
	Backend, Revision string
	Ready             bool
}
type Prepare struct{ Namespace, Claim, UID string }
type Signal struct {
	Namespace, Claim        string
	ClaimUID, PodUID, Phase string
}
type Reply struct {
	Snapshot Snapshot
	Revision string
	Ready    bool
	Pod      Pod
}
