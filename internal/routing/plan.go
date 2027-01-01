// Package routing reconciles a node's authorized BGP routes and sessions.
package routing

import (
	"fmt"
	"math"
	"net"
	"net/netip"
	"slices"

	"github.com/osrg/gobgp/v4/pkg/packet/bgp"
	"golang.org/x/sys/unix"
	"k8s.io/apimachinery/pkg/util/validation"
)

const (
	BackendFRRK8s = "frr-k8s"
	BackendGoBGP  = "gobgp"
	FamilyEVPN    = "evpn"
	FamilyUnicast = "unicast"

	DefaultBGPPort     = 179
	DefaultVXLANPort   = 4789
	defaultHoldSeconds = 180
	minHoldSeconds     = 3
	keepalivesPerHold  = 3
	maxVNI             = 1<<24 - 1
	ethernetAddressLen = 6
	zeroMAC            = "00:00:00:00:00:00"

	FRRMaxPeerPort = 16384
	frrMaxRouters  = 50
	frrMaxL2VNIs   = 10
)

// Plan is a full snapshot. Only locally owned, ready routes belong here.
type Plan struct {
	Domains []Domain `json:"domains,omitempty"`
}

type Domain struct {
	VRF      string   `json:"vrf,omitempty"`
	Table    uint32   `json:"table"`
	ASN      uint32   `json:"asn"`
	RouterID string   `json:"routerID"`
	Peers    []Peer   `json:"peers"`
	VNIs     []VNI    `json:"vnis,omitempty"`
	Prefixes []Prefix `json:"prefixes,omitempty"`
}

type Peer struct {
	Address          string     `json:"address"`
	SourceAddress    string     `json:"sourceAddress,omitempty"`
	RemoteASN        uint32     `json:"remoteASN"`
	RemotePort       uint16     `json:"remotePort,omitempty"`
	Families         []string   `json:"families"`
	ImportPrefixes   []string   `json:"importPrefixes,omitempty"`
	ExportPrefixes   []string   `json:"exportPrefixes,omitempty"`
	ImportRTs        []string   `json:"importRTs,omitempty"`
	ExportRTs        []string   `json:"exportRTs,omitempty"`
	HoldSeconds      uint32     `json:"holdSeconds,omitempty"`
	KeepaliveSeconds uint32     `json:"keepaliveSeconds,omitempty"`
	EBGPMultiHop     uint32     `json:"ebgpMultiHop,omitempty"`
	BFDProfile       string     `json:"bfdProfile,omitempty"`
	AuthSecretRef    *SecretRef `json:"authSecretRef,omitempty"`
	Password         string     `json:"-"`
}

type SecretRef struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	Key       string `json:"key"`
}

type VNI struct {
	ImportRTs []string `json:"importRTs,omitempty"`
	ExportRTs []string `json:"exportRTs,omitempty"`
	ID        uint32   `json:"id"`
	RD        string   `json:"rd"`
	RT        string   `json:"rt"`
	VTEP      string   `json:"vtep"`
	VXLAN     string   `json:"vxlan"`
	Bridge    string   `json:"bridge"`
	Port      uint16   `json:"port,omitempty"`
	MACs      []MAC    `json:"macs,omitempty"`
}

type MAC struct {
	Address  string   `json:"address"`
	IPs      []string `json:"ips,omitempty"`
	Sequence uint32   `json:"sequence,omitempty"`
}

type Prefix struct {
	CIDR    string `json:"cidr"`
	NextHop string `json:"nextHop"`
}

func (p Peer) defaults(routerID string) Peer {
	if p.RemotePort == 0 {
		p.RemotePort = DefaultBGPPort
	}
	if p.SourceAddress == "" {
		p.SourceAddress = routerID
	}
	if p.HoldSeconds == 0 {
		p.HoldSeconds = defaultHoldSeconds
	}
	if p.KeepaliveSeconds == 0 {
		p.KeepaliveSeconds = p.HoldSeconds / keepalivesPerHold
	}
	return p
}

func (v VNI) imports() []string {
	if len(v.ImportRTs) > 0 {
		return v.ImportRTs
	}
	return []string{v.RT}
}

func (v VNI) exports() []string {
	if len(v.ExportRTs) > 0 {
		return v.ExportRTs
	}
	return []string{v.RT}
}

func (v VNI) port() int {
	if v.Port == 0 {
		return DefaultVXLANPort
	}
	return int(v.Port)
}

func validAddr(ip netip.Addr) bool {
	return ip.IsValid() && ip.Zone() == "" && !ip.Is4In6() && !ip.IsUnspecified() && !ip.IsMulticast()
}

func ValidUnicastMAC(mac net.HardwareAddr) bool {
	return len(mac) == ethernetAddressLen && mac[0]&1 == 0 && mac.String() != zeroMAC
}

func permitRT(allowed []string, target string) bool {
	return len(allowed) == 0 || slices.Contains(allowed, target)
}

func permitPrefix(allowed []string, prefix netip.Prefix) bool {
	for _, s := range allowed {
		pool, err := netip.ParsePrefix(s)
		if err == nil && pool.Bits() <= prefix.Bits() && pool.Contains(prefix.Addr()) {
			return true
		}
	}
	return false
}

func Validate(plan Plan, backend string) error {
	if backend != BackendGoBGP && backend != BackendFRRK8s {
		return fmt.Errorf("unsupported BGP backend %q", backend)
	}
	if backend == BackendFRRK8s && len(plan.Domains) > frrMaxRouters {
		return fmt.Errorf("FRR-K8s supports at most %d routers", frrMaxRouters)
	}
	vrfs := map[string]bool{}
	tables := map[uint32]bool{}
	for _, d := range plan.Domains {
		id, _ := netip.ParseAddr(d.RouterID)
		if d.ASN == 0 || !id.Is4() || !validAddr(id) || len(d.Peers) == 0 {
			return fmt.Errorf("VRF %q requires an ASN, IPv4 router ID and peers", d.VRF)
		}
		if vrfs[d.VRF] || tables[d.Table] || len(d.VRF) >= unix.IFNAMSIZ || (d.VRF == "" && d.Table != unix.RT_TABLE_MAIN) ||
			(d.VRF != "" && (d.Table == 0 || (d.Table >= unix.RT_TABLE_DEFAULT && d.Table <= unix.RT_TABLE_LOCAL))) {
			return fmt.Errorf("duplicate or invalid VRF %q table %d", d.VRF, d.Table)
		}
		vrfs[d.VRF], tables[d.Table] = true, true
		if err := d.validate(backend); err != nil {
			return fmt.Errorf("VRF %q: %w", d.VRF, err)
		}
	}
	return nil
}

func (d Domain) validate(backend string) error {
	seen := map[netip.Addr]bool{}
	var evpn, unicast bool
	for _, peer := range d.Peers {
		p := peer.defaults(d.RouterID)
		addr, _ := netip.ParseAddr(p.Address)
		src, _ := netip.ParseAddr(p.SourceAddress)
		if !validAddr(addr) || !validAddr(src) || addr.BitLen() != src.BitLen() || addr == src || seen[addr] || p.RemoteASN == 0 {
			return fmt.Errorf("duplicate or invalid peer %s from %s", p.Address, p.SourceAddress)
		}
		seen[addr] = true
		if err := p.validate(backend, d); err != nil {
			return fmt.Errorf("peer %s: %w", p.Address, err)
		}
		evpn = evpn || slices.Contains(p.Families, FamilyEVPN)
		unicast = unicast || slices.Contains(p.Families, FamilyUnicast)
	}
	if (evpn && d.VRF != "") || (len(d.VNIs) > 0 && !evpn) || (len(d.Prefixes) > 0 && !unicast) {
		return fmt.Errorf("incompatible route families or EVPN outside the main domain")
	}
	if backend == BackendFRRK8s && len(d.VNIs) > frrMaxL2VNIs {
		return fmt.Errorf("FRR-K8s supports at most %d L2 VNIs", frrMaxL2VNIs)
	}
	ids := map[uint32]bool{}
	rds := map[string]bool{}
	for _, v := range d.VNIs {
		ip, _ := netip.ParseAddr(v.VTEP)
		if v.ID == 0 || v.ID > maxVNI || ids[v.ID] || rds[v.RD] || !validAddr(ip) || v.VXLAN == "" || v.Bridge == "" || v.Bridge == v.VXLAN {
			return fmt.Errorf("duplicate or invalid VNI %d (RD %q)", v.ID, v.RD)
		}
		ids[v.ID], rds[v.RD] = true, true
		if _, err := bgp.ParseRouteDistinguisher(v.RD); err != nil {
			return err
		}
		if err := ValidateRouteTargets(v.imports(), v.exports()); err != nil {
			return err
		}
		for _, m := range v.MACs {
			mac, _ := net.ParseMAC(m.Address)
			if !ValidUnicastMAC(mac) {
				return fmt.Errorf("invalid MAC %q", m.Address)
			}
			for _, s := range m.IPs {
				addr, _ := netip.ParseAddr(s)
				if !validAddr(addr) {
					return fmt.Errorf("invalid advertised IP %q", s)
				}
			}
		}
	}
	prefixes := map[netip.Prefix]string{}
	for _, p := range d.Prefixes {
		prefix, err := netip.ParsePrefix(p.CIDR)
		hop, _ := netip.ParseAddr(p.NextHop)
		if err != nil || prefix != prefix.Masked() || !validAddr(hop) || prefix.Addr().BitLen() != hop.BitLen() {
			return fmt.Errorf("invalid route %s via %s", p.CIDR, p.NextHop)
		}
		if prev, ok := prefixes[prefix]; ok && prev != p.NextHop {
			return fmt.Errorf("conflicting routes for %s", p.CIDR)
		}
		prefixes[prefix] = p.NextHop
	}
	return nil
}

// ValidateRouteTargets checks explicit policy targets and synthesized VNI targets.
func ValidateRouteTargets(imports, exports []string) error {
	for _, targets := range [][]string{imports, exports} {
		for _, rt := range targets {
			if _, err := bgp.ParseRouteTarget(rt); err != nil {
				return fmt.Errorf("invalid route target %q: %w", rt, err)
			}
		}
	}
	return nil
}

// ValidatePrefixFilters also runs at admission for per-node overrides.
func ValidatePrefixFilters(imports, exports []string) error {
	for _, prefixes := range [][]string{imports, exports} {
		for _, s := range prefixes {
			prefix, err := netip.ParsePrefix(s)
			if err != nil || prefix != prefix.Masked() || prefix.Addr().Is4In6() {
				return fmt.Errorf("invalid prefix filter %q", s)
			}
		}
	}
	return nil
}

func ValidatePeerSecret(namespace, name, key string) error {
	if namespace == "" || name == "" || key == "" {
		return fmt.Errorf("incomplete authentication reference")
	}
	if len(validation.IsDNS1123Label(namespace)) > 0 || len(validation.IsDNS1123Subdomain(name)) > 0 || len(validation.IsConfigMapKey(key)) > 0 {
		return fmt.Errorf("invalid peer secret path")
	}
	return nil
}

func (p Peer) validate(backend string, d Domain) error {
	if len(p.Families) == 0 || len(p.Families) > 2 {
		return fmt.Errorf("invalid address families")
	}
	for i, f := range p.Families {
		if (f != FamilyEVPN && f != FamilyUnicast) || slices.Contains(p.Families[:i], f) {
			return fmt.Errorf("invalid address family %q", f)
		}
	}
	if p.HoldSeconds < minHoldSeconds || p.HoldSeconds > math.MaxUint16 || p.KeepaliveSeconds >= p.HoldSeconds || p.EBGPMultiHop > math.MaxUint8 || (p.EBGPMultiHop > 1 && p.RemoteASN == d.ASN) {
		return fmt.Errorf("invalid BGP timers or multihop TTL")
	}
	if err := ValidatePrefixFilters(p.ImportPrefixes, p.ExportPrefixes); err != nil {
		return err
	}
	if err := ValidateRouteTargets(p.ImportRTs, p.ExportRTs); err != nil {
		return err
	}
	if r := p.AuthSecretRef; r != nil {
		if err := ValidatePeerSecret(r.Namespace, r.Name, r.Key); err != nil {
			return err
		}
	}
	if backend == BackendGoBGP {
		// GoBGP matches any permitted RT and sends the whole path. A
		// partial match would also expose RTs outside this peer's filter.
		if slices.Contains(p.Families, FamilyEVPN) {
			for _, v := range d.VNIs {
				allow := 0
				for _, rt := range v.exports() {
					if permitRT(p.ExportRTs, rt) {
						allow++
					}
				}
				if allow != 0 && allow != len(v.exports()) {
					return fmt.Errorf("peer %s permits only some export targets of VNI %d", p.Address, v.ID)
				}
			}
		}
		if p.BFDProfile != "" {
			return fmt.Errorf("GoBGP has no BFD profile provider")
		}
		return nil
	}
	if p.RemotePort > FRRMaxPeerPort {
		return fmt.Errorf("FRR-K8s remote port %d exceeds %d", p.RemotePort, FRRMaxPeerPort)
	}
	if p.Password != "" {
		return fmt.Errorf("FRR-K8s requires a Secret reference")
	}
	if slices.Contains(p.Families, FamilyEVPN) {
		for _, v := range d.VNIs {
			if slices.ContainsFunc(v.imports(), func(rt string) bool { return !permitRT(p.ImportRTs, rt) }) || slices.ContainsFunc(v.exports(), func(rt string) bool { return !permitRT(p.ExportRTs, rt) }) {
				return fmt.Errorf("FRR-K8s cannot isolate per-peer RTs for VNI %d", v.ID)
			}
		}
	}
	return nil
}
