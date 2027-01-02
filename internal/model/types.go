package model

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/netip"
	"slices"
	"time"

	"golang.org/x/sys/unix"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
)

const (
	PodKind             = "Pod"
	AuthorizationHeader = "Authorization"
	ContentTypeHeader   = "Content-Type"
	JSONContentType     = runtime.ContentTypeJSON
	BearerPrefix        = "Bearer "

	IPv4DefaultRoute = "0.0.0.0/0"
	IPv6DefaultRoute = "::/0"

	Driver    = "net." + api.GroupName
	Class     = Claim + "." + api.GroupName
	Key       = api.GroupName + "/"
	IntentKey = Key + "intent"
	Gate      = Key + "claim-ready"
	Claim     = "pod-net"

	IDLength          = 20
	NetworkAnnotation = Key + "network"
	SubnetAnnotation  = Key + "subnet"
	IPAnnotation      = Key + "ip"
	ReadyLabelPrefix  = Key + "ready-"
	PoolLabel         = Key + "pool"
	RuntimeLabel      = Key + "runtime"
	WorkerRuntime     = "worker"
	PodUIDLabel       = Key + "pod-uid"
	ClaimLabel        = Key + "claim"

	PlanPath         = "/plan"
	PreparePath      = "/prepare"
	SignalPath       = "/signal"
	GCPath           = "/gc"
	NodeReadinessTTL = 30 * time.Second

	PodPortPrefix    = "pod-"
	RouterPortPrefix = "rp-"
	VXLANPrefix      = "ev"
	EVPNBridgePrefix = "eb"
	AdvertisePrefix  = "ea"
	DiscardNextHop   = "discard"
)

func ID(parts ...any) string {
	data, _ := json.Marshal(parts)
	return fmt.Sprintf("%x", sha256.Sum256(data))[:IDLength]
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
		return api.FamilyIPv4
	}
	return api.FamilyIPv6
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
	Service              bool
	BGP                  bool
	Dst, Via, Out, Table string
	ECMP                 bool
}
type EgressSource struct {
	NodeUID string
	IP      netip.Addr
	Labels  map[string]string
}
type Segment struct {
	SubnetGeneration               int64
	NativeCIDRs                    []string
	NativeSources                  []netip.Prefix
	L2Destinations                 []netip.Prefix
	ServiceGateways                []netip.Addr
	ServiceRoutes                  []netip.Prefix
	RouteNode                      api.RouteNode
	DHCPServer                     netip.Addr
	NativeTransit                  *api.EgressPolicySpecNativeTransit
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

func (s Segment) HasFamily(ip netip.Addr) bool {
	return slices.ContainsFunc(s.Prefixes, func(p netip.Prefix) bool { return p.Addr().BitLen() == ip.BitLen() })
}

func (s Segment) Gateway(family string) netip.Addr {
	for _, ip := range s.Gateways {
		if Family(ip) == family {
			return ip
		}
	}
	return netip.Addr{}
}

// APIHost is the trusted host port for the control-plane Service. Only
// main-table L3 clients get an exception to their ordinary egress path.
func (s Segment) APIHost(server netip.AddrPort) netip.Addr {
	if s.Spec.Type == api.SubnetTypeL3 && s.VRF == "" && s.Table == unix.RT_TABLE_MAIN && s.Spec.ServiceScope != api.ServiceScopeDisabled &&
		s.HostName != "" && server.Port() != 0 && server.Addr().IsGlobalUnicast() {
		for _, host := range s.Hosts {
			if host.BitLen() == server.Addr().BitLen() {
				return host
			}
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
	APIServer netip.AddrPort
	Host      Host
	Backend   string
	Segments  []Segment
	Profiles  map[string]api.FabricProfileSpec
	Native    map[string]api.RouteNode
	// WorkloadPorts maps each active local workload port to its switch.
	WorkloadPorts map[string]string
	Policies      []ACL
	Services      []VIP
}
type ACL struct {
	Tier                             int
	BeforeLB                         bool
	Switch, Direction, Match, Action string
	Priority                         int
}
type VIP struct {
	APIServer                 bool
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
type (
	Prepare struct{ Namespace, Claim, UID string }
	Signal  struct {
		IfName                  string
		Namespace, Claim        string
		ClaimUID, PodUID, Phase string
	}
)

type Reply struct {
	OrphanClaims []string `json:",omitempty"`
	Snapshot     Snapshot
	Revision     string
	Ready        bool
	Pod          Pod
}
