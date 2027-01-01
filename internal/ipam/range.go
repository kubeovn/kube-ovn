// Package ipam maps Kubernetes DRA slots onto non-overlapping address intervals.
package ipam

import (
	"fmt"
	"math/big"
	"net/netip"
	"slices"
	"strings"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
)

type Range struct{ First, Last netip.Addr }

func (r Range) Contains(ip netip.Addr) bool {
	return ip.Compare(r.First) >= 0 && ip.Compare(r.Last) <= 0
}
func (r Range) Overlaps(q Range) bool { return r.Contains(q.First) || q.Contains(r.First) }
func (r Range) At(index int) (netip.Addr, error) {
	ip := offset(r.First, index, 0)
	if !ip.IsValid() || index < 0 || !r.Contains(ip) {
		return netip.Addr{}, fmt.Errorf("range %s-%s exhausted", r.First, r.Last)
	}
	return ip, nil
}

func offset(start netip.Addr, index, shift int) netip.Addr {
	base := new(big.Int).SetBytes(start.AsSlice())
	off := new(big.Int).Lsh(big.NewInt(int64(index)), uint(shift))
	base.Add(base, off)
	if base.Sign() < 0 || base.BitLen() > start.BitLen() {
		return netip.Addr{}
	}
	addr, _ := netip.AddrFromSlice(base.FillBytes(make([]byte, start.BitLen()/8)))
	return addr
}

func Block(prefix netip.Prefix, bits, index int) (netip.Prefix, error) {
	if bits < prefix.Bits() || bits > prefix.Addr().BitLen()-2 || index < 0 {
		return netip.Prefix{}, fmt.Errorf("invalid block /%d for %s", bits, prefix)
	}
	base := offset(prefix.Masked().Addr(), index, prefix.Addr().BitLen()-bits)
	if !prefix.Contains(base) {
		return netip.Prefix{}, fmt.Errorf("%s exhausted", prefix)
	}
	return netip.PrefixFrom(base, bits), nil
}

func RangeOf(p netip.Prefix) Range {
	start := p.Masked().Addr()
	last := start.AsSlice()
	for bit := p.Bits(); bit < start.BitLen(); bit++ {
		last[bit/8] |= 1 << uint(7-bit%8)
	}
	end, _ := netip.AddrFromSlice(last)
	return Range{start, end}
}

func Parse(value string) (Range, error) {
	if prefix, err := netip.ParsePrefix(value); err == nil && !prefix.Addr().Is4In6() {
		if prefix != prefix.Masked() {
			return Range{}, fmt.Errorf("address pool %q has host bits set", value)
		}
		return RangeOf(prefix), nil
	}
	a, b, ok := strings.Cut(value, "-")
	if !ok {
		b = a
	}
	start, err := netip.ParseAddr(a)
	if err != nil {
		return Range{}, err
	}
	end, err := netip.ParseAddr(b)
	if err != nil || start.BitLen() != end.BitLen() || start.Compare(end) > 0 || start.Is4In6() || end.Is4In6() || start.Zone() != "" || end.Zone() != "" {
		return Range{}, fmt.Errorf("invalid range %q", value)
	}
	return Range{start, end}, nil
}

func parseAll(items []string) ([]Range, error) {
	var out []Range
	for _, s := range items {
		r, err := Parse(s)
		if err != nil {
			return nil, err
		}
		if slices.ContainsFunc(out, r.Overlaps) {
			return nil, fmt.Errorf("overlapping ranges at %s", s)
		}
		out = append(out, r)
	}
	return out, nil
}

type Pool struct {
	Ranges, Reserved, Excluded, System []Range
	blockBits                          map[int]int
	layer3                             bool
}

func New(spec api.SubnetSpec) (Pool, error) {
	var ipv6 netip.Prefix
	p := Pool{blockBits: map[int]int{}, layer3: spec.Type == api.SubnetTypeL3}
	for _, value := range spec.CIDRs {
		prefix, err := netip.ParsePrefix(value)
		if err != nil || prefix != prefix.Masked() || prefix.Addr().Is4In6() {
			return p, fmt.Errorf("invalid subnet prefix %q", value)
		}
		if prefix.Addr().Is6() {
			ipv6 = prefix
		}
		bits := prefix.Bits()
		if lengths := spec.NodePrefixLength; p.layer3 && lengths != nil {
			bits = int(lengths.IPv4)
			if prefix.Addr().Is6() {
				bits = int(lengths.IPv6)
			}
			if bits < prefix.Bits() || bits > prefix.Addr().BitLen()-3 {
				return p, fmt.Errorf("invalid node prefix length /%d for %s", bits, value)
			}
		}
		p.blockBits[prefix.Addr().BitLen()] = bits
	}
	var err error
	ranges := spec.CIDRs
	if a := spec.IPAM; a != nil {
		if len(a.Ranges) > 0 {
			ranges = a.Ranges
		}
		if p.Reserved, err = parseAll(a.Reserved); err != nil {
			return p, err
		}
		if p.Excluded, err = parseAll(a.Excluded); err != nil {
			return p, err
		}
	}
	if p.Ranges, err = parseAll(ranges); err != nil {
		return p, err
	}
	system := []string{spec.ServiceRange, spec.SecondaryServiceRange}
	if g := spec.Gateway; g != nil {
		for _, raw := range []string{g.Address, g.SecondaryAddress} {
			if raw == "" {
				continue
			}
			ip, err := netip.ParseAddr(raw)
			if err != nil || ip.Zone() != "" || ip.Is4In6() {
				return p, fmt.Errorf("invalid external gateway %q", raw)
			}
			if ip.Is6() && ip.IsLinkLocalUnicast() {
				if !ipv6.IsValid() {
					return p, fmt.Errorf("IPv6 gateway %s requires an IPv6 subnet", ip)
				}
				// Only reserve a link-local gateway if it is in the Pod pool.
				if !ipv6.Contains(ip) {
					continue
				}
			}
			system = append(system, raw)
		}
	}
	if h := spec.HostAccess; h != nil && h.Enabled {
		if h.Range == "" && h.SecondaryRange == "" {
			return p, fmt.Errorf("host access requires an address range")
		}
		system = append(system, h.Range, h.SecondaryRange)
	}
	if m := spec.Multicast; m != nil {
		system = append(system, m.QuerierAddress)
	}
	if d := spec.DHCP; d != nil && d.IPv4 != nil {
		system = append(system, d.IPv4.ServerAddressRange)
	}
	system = slices.DeleteFunc(system, func(s string) bool { return s == "" })
	if p.System, err = parseAll(system); err != nil {
		return p, err
	}
	all, err := parseAll(spec.CIDRs)
	if err != nil {
		return p, err
	}
	for _, r := range slices.Concat(p.Ranges, p.Reserved, p.Excluded, p.System) {
		if !slices.ContainsFunc(all, func(c Range) bool { return c.Contains(r.First) && c.Contains(r.Last) }) {
			return p, fmt.Errorf("range %v outside subnet", r)
		}
	}
	for _, r := range p.Reserved {
		if slices.ContainsFunc(p.Excluded, r.Overlaps) || slices.ContainsFunc(p.System, r.Overlaps) {
			return p, fmt.Errorf("reserved range %v overlaps an exclusion or system address", r)
		}
	}
	for _, r := range p.System {
		if slices.ContainsFunc(p.Excluded, r.Overlaps) {
			return p, fmt.Errorf("system range %v overlaps an exclusion", r)
		}
		for _, subnet := range all {
			if r.Contains(subnet.First) || subnet.Last.Is4() && r.Contains(subnet.Last) {
				return p, fmt.Errorf("system range %v includes a network or broadcast address", r)
			}
		}
	}
	return p, nil
}

func Eligible(s api.SubnetSpec) bool {
	return s.AddressMode != api.AddressModeMACOnly && (s.IPAM == nil || s.IPAM.PrimaryEligible == nil || *s.IPAM.PrimaryEligible)
}

func (p Pool) Allowed(ip netip.Addr, auto bool) bool {
	if !ip.IsValid() || ip.Zone() != "" || ip.Is4In6() {
		return false
	}
	// Static requests are checked before a node has been selected. Derive
	// their candidate node block directly from the requested address.
	if bits, ok := p.blockBits[ip.BitLen()]; ok {
		block := RangeOf(netip.PrefixFrom(ip, bits))
		if ip == block.First || ip.Is4() && ip == block.Last {
			return false
		}
		if p.layer3 && (ip == block.First.Next() || ip == block.First.Next().Next()) {
			return false
		}
	}
	has := func(items []Range) bool {
		return slices.ContainsFunc(items, func(r Range) bool { return r.Contains(ip) })
	}
	return has(p.Ranges) && !has(p.Excluded) && !has(p.System) && (!auto || !has(p.Reserved))
}

type Slot struct {
	Pool, Device, SubnetUID, Node, Family, Address string
	PrimaryEligible, Auto                          bool
}

func (s Slot) Key() string { return s.Pool + "/" + s.Device }

func poolOwner(seg model.Segment) string {
	if seg.Spec.Type == api.SubnetTypeL3 {
		return seg.Node
	}
	return ""
}

func PoolName(seg model.Segment) string {
	return poolPrefix + model.ID(seg.UID, poolOwner(seg))
}

func Slots(seg model.Segment, requested []string, limit int) ([]Slot, error) {
	owner := poolOwner(seg)
	pool := PoolName(seg)
	var slots []Slot
	used := map[string]bool{}
	add := func(family, addr string, auto bool) {
		if !used[addr] {
			slots = append(slots, Slot{pool, DevicePrefix + model.ID(addr), seg.UID, owner, family, addr, Eligible(seg.Spec), auto})
			used[addr] = true
		}
	}
	if seg.Spec.AddressMode == api.AddressModeMACOnly {
		for i := 0; i < limit; i++ {
			add(api.FamilyMAC, model.MAC(seg.UID, i), true)
		}
		for _, mac := range requested {
			add(api.FamilyMAC, mac, false)
		}
		return slots, nil
	}
	p, err := New(seg.Spec)
	if err != nil {
		return nil, err
	}
	for _, cidr := range seg.Prefixes {
		block := RangeOf(cidr)
		blocked := slices.Concat(p.System, p.Excluded)
		for _, ip := range append(slices.Clone(seg.Gateways), seg.Hosts...) {
			blocked = append(blocked, Range{ip, ip})
		}
		lastReserved := block.First
		if p.layer3 {
			lastReserved = block.First.Next().Next()
		}
		blocked = append(blocked, Range{block.First, lastReserved})
		if block.First.Is4() {
			blocked = append(blocked, Range{block.Last, block.Last})
		}
		for _, value := range requested {
			ip, err := netip.ParseAddr(value)
			if err != nil {
				return nil, err
			}
			if cidr.Contains(ip) && p.Allowed(ip, false) && !slices.ContainsFunc(blocked, func(r Range) bool { return r.Contains(ip) }) {
				add(model.Family(ip), ip.String(), p.Allowed(ip, true))
			}
		}
		// Jump across excluded and reserved IPv6 intervals without enumerating them.
		blocked = append(blocked, p.Reserved...)
		count := 0
		for _, r := range p.Ranges {
			if !block.Overlaps(r) {
				continue
			}
			start := r.First
			if start.Less(block.First) {
				start = block.First
			}
			for ip := start; ip.IsValid() && block.Contains(ip) && r.Contains(ip) && count < limit; {
				next := ip.Next()
				skip := false
				for _, b := range blocked {
					if b.Contains(ip) {
						next = b.Last.Next()
						skip = true
						break
					}
				}
				if !skip {
					add(model.Family(ip), ip.String(), true)
					count++
				}
				ip = next
			}
		}
	}
	return slots, nil
}
