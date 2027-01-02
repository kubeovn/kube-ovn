package egress

import (
	"encoding/binary"
	"net"
	"net/netip"
	"slices"
	"strconv"

	"github.com/google/nftables"
	"github.com/google/nftables/expr"
	"golang.org/x/sys/unix"

	"github.com/kubeovn/kube-ovn/v2/internal/ipam"
)

const (
	register              = unix.NFT_REG_1
	ipv4SourceOffset      = 12
	ipv4DestinationOffset = 16
	ipv6SourceOffset      = 8
	ipv6DestinationOffset = 24
	destinationPortOffset = 2
	ctOriginal            = 0
	ctReply               = 1
	ctSourceNAT           = 1 << 4           // IPS_SRC_NAT
	metaSDIFName          = expr.MetaKey(34) // NFT_META_SDIFNAME in linux/netfilter/nf_tables.h
)

// Each expression group consumes register 1 before the next group reuses it.
// Conntrack and metadata integers use host byte order. Payloads use network order.
type expressions = []expr.Any

func native32(value uint32) []byte { return binary.NativeEndian.AppendUint32(nil, value) }
func equal(data []byte) *expr.Cmp  { return &expr.Cmp{Register: register, Op: expr.CmpOpEq, Data: data} }

func different(data []byte) *expr.Cmp {
	return &expr.Cmp{Register: register, Op: expr.CmpOpNeq, Data: data}
}

func bitwise(mask, xor uint32) *expr.Bitwise {
	return &expr.Bitwise{SourceRegister: register, DestRegister: register, Len: 4, Mask: native32(mask), Xor: native32(xor)}
}

func meta(key expr.MetaKey, data []byte) expressions {
	return expressions{&expr.Meta{Key: key, Register: register}, equal(data)}
}
func input(name string) expressions  { return meta(expr.MetaKeyIIFNAME, append([]byte(name), 0)) }
func output(name string) expressions { return meta(expr.MetaKeyOIFNAME, append([]byte(name), 0)) }

// At FORWARD, iifname identifies the VRF master. sdifname identifies the
// ingress device seen on the first pass through PREROUTING.
func forwardInput(vrf, name string) expressions {
	if vrf == "" {
		return input(name)
	}
	return slices.Concat(input(vrf), meta(metaSDIFName, append([]byte(name), 0)))
}

func nfproto(ip netip.Addr) byte {
	if ip.Is4() {
		return unix.NFPROTO_IPV4
	}
	return unix.NFPROTO_IPV6
}

func matchFamily(ip netip.Addr) expressions { return meta(expr.MetaKeyNFPROTO, []byte{nfproto(ip)}) }

type addressField uint8

const (
	sourceAddress addressField = iota
	destinationAddress
)

func payload(field addressField, ip netip.Addr) *expr.Payload {
	offsets := [2]uint32{ipv4SourceOffset, ipv4DestinationOffset}
	if ip.Is6() {
		offsets = [2]uint32{ipv6SourceOffset, ipv6DestinationOffset}
	}
	return &expr.Payload{DestRegister: register, Base: expr.PayloadBaseNetworkHeader, Offset: offsets[field], Len: uint32(ip.BitLen() / 8)}
}

func matchAddress(field addressField, ip netip.Addr) expressions {
	return append(matchFamily(ip), payload(field, ip), equal(ip.AsSlice()))
}

func matchPrefix(field addressField, prefix netip.Prefix) expressions {
	ip := prefix.Masked().Addr()
	if prefix.Bits() == 0 {
		return matchFamily(ip)
	}
	if prefix.Bits() == ip.BitLen() {
		return matchAddress(field, ip)
	}
	mask := net.CIDRMask(prefix.Bits(), ip.BitLen())
	return append(matchFamily(ip), payload(field, ip), &expr.Bitwise{SourceRegister: register, DestRegister: register, Len: uint32(len(mask)), Mask: mask, Xor: make([]byte, len(mask))}, equal(ip.AsSlice()))
}

func nextHop(ip netip.Addr) expressions {
	key := expr.RtNexthop4
	if ip.Is6() {
		key = expr.RtNexthop6
	}
	return expressions{&expr.Rt{Register: register, Key: key}, equal(ip.AsSlice())}
}
func ct(key expr.CtKey) *expr.Ct { return &expr.Ct{Key: key, Register: register} }
func storeCT(key expr.CtKey) *expr.Ct {
	return &expr.Ct{Key: key, Register: register, SourceRegister: true}
}

func direction(value byte) expressions {
	return expressions{ct(expr.CtKeyDIRECTION), equal([]byte{value})}
}

func states(mask uint32) expressions {
	return expressions{ct(expr.CtKeySTATE), bitwise(mask, 0), different(native32(0))}
}
func zoneBytes(zone int) []byte { return binary.NativeEndian.AppendUint16(nil, uint16(zone)) }
func setZone(zone int) expressions {
	return expressions{&expr.Immediate{Register: register, Data: zoneBytes(zone)}, storeCT(expr.CtKeyZONE)}
}
func accept() expressions { return expressions{&expr.Verdict{Kind: expr.VerdictAccept}} }
func deny() expressions   { return expressions{&expr.Counter{}, &expr.Verdict{Kind: expr.VerdictDrop}} }

type lookupSet struct {
	set      *nftables.Set
	elements []nftables.SetElement
}

type setKey struct {
	kind     nftables.SetDatatype
	interval bool
	keys     string
}

// All keys in a set have the same width. Use the sorted wire bytes directly
// so shared sets only need to build their netlink elements once.
func (b *batch) lookup(kind nftables.SetDatatype, interval bool, keys []byte) *expr.Lookup {
	key := setKey{kind, interval, string(keys)}
	item, ok := b.sets[key]
	if !ok {
		width := int(kind.Bytes)
		values := make([]nftables.SetElement, len(keys)/width)
		for i := range values {
			values[i].Key = keys[:width:width]
			keys = keys[width:]
			if interval {
				values[i].IntervalEnd = i%2 == 1
				values[i].IntervalOpen = i%2 == 0 && len(keys) == 0
			}
		}
		id := uint32(len(b.sets) + 1)
		item = lookupSet{&nftables.Set{ID: id, Name: "match_" + strconv.Itoa(int(id)), KeyType: kind, Interval: interval}, values}
		b.sets[key] = item
	}
	return &expr.Lookup{SourceRegister: register, SetName: item.set.Name, SetID: item.set.ID}
}

func addrType(ip netip.Addr) nftables.SetDatatype {
	if ip.Is4() {
		return nftables.TypeIPAddr
	}
	return nftables.TypeIP6Addr
}

// trafficSources and resolve return sorted, unique addresses of one family.
func (b *batch) addresses(field addressField, ips []netip.Addr) expressions {
	if len(ips) == 1 {
		return matchAddress(field, ips[0])
	}
	ip := ips[0]
	kind := addrType(ip)
	keys := make([]byte, 0, len(ips)*int(kind.Bytes))
	for _, addr := range ips {
		keys = append(keys, addr.AsSlice()...)
	}
	return append(matchFamily(ip), payload(field, ip), b.lookup(kind, false, keys))
}

// Interval sets use an exclusive upper bound. Merge overlapping and adjacent
// prefixes before encoding so each boundary has exactly one meaning.
func (b *batch) prefixes(field addressField, prefixes []netip.Prefix) expressions {
	if len(prefixes) == 1 {
		return matchPrefix(field, prefixes[0])
	}
	ranges := make([]ipam.Range, len(prefixes))
	for i, p := range prefixes {
		ranges[i] = ipam.RangeOf(p)
	}
	slices.SortFunc(ranges, func(a, c ipam.Range) int { return a.First.Compare(c.First) })
	ip := prefixes[0].Addr()
	kind := addrType(ip)
	keys := make([]byte, 0, len(ranges)*2*int(kind.Bytes))
	for len(ranges) > 0 {
		r := ranges[0]
		ranges = ranges[1:]
		for len(ranges) > 0 && (r.Contains(ranges[0].First) || r.Last.Next() == ranges[0].First) {
			if r.Last.Less(ranges[0].Last) {
				r.Last = ranges[0].Last
			}
			ranges = ranges[1:]
		}
		keys = append(keys, r.First.AsSlice()...)
		if end := r.Last.Next(); end.IsValid() {
			keys = append(keys, end.AsSlice()...)
		}
	}
	return append(matchFamily(ip), payload(field, ip), b.lookup(kind, true, keys))
}

func (b *batch) transport(proto byte, ports []uint16) expressions {
	if proto == 0 {
		return nil
	}
	match := meta(expr.MetaKeyL4PROTO, []byte{proto})
	if len(ports) == 0 {
		return match
	}
	match = append(match, &expr.Payload{Base: expr.PayloadBaseTransportHeader, Offset: destinationPortOffset, Len: 2, DestRegister: register})
	slices.Sort(ports)
	ports = slices.Compact(ports)
	keys := make([]byte, 0, len(ports)*2)
	for _, port := range ports {
		keys = binary.BigEndian.AppendUint16(keys, port)
	}
	if len(ports) == 1 {
		return append(match, equal(keys))
	}
	return append(match, b.lookup(nftables.TypeInetService, false, keys))
}
