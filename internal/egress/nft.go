package egress

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"slices"
	"strconv"
	"time"

	"github.com/google/nftables"
	"github.com/google/nftables/expr"
	"github.com/mdlayher/netlink"
	"golang.org/x/sys/unix"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
)

const (
	table             = "kubeovn_egress"
	translatePriority = 90
	verifyPriority    = 110
	netlinkTimeout    = 5 * time.Second
	minSocketBuffer   = 4 << 20
	ruleBudget        = 2 << 10
	setBudget         = 256
	elementBudget     = 64
	ingressZoneChain  = "ingress_zone"
	localZoneChain    = "local_zone"
	restoreChain      = "restore"
	classifyChain     = "classify"
	translateChain    = "translate"
	verifyChain       = "verify"

	hashDigits             = 4
	zoneFlag               = 0x8000
	translationMask uint32 = 0xffff0000
	replyMark       uint32 = 0x00010000
)

type replyKey struct {
	iface string
	ip    netip.Addr
}

type markKey struct {
	zone int
	mark uint32
}

type batch struct {
	rules    map[string][]expressions
	sets     map[setKey]lookupSet
	zones    map[int]string
	external map[replyKey]int
	marks    map[markKey]string
	errors   []error
}

func startBatch() *batch {
	return &batch{
		rules:    map[string][]expressions{},
		sets:     map[setKey]lookupSet{},
		zones:    map[int]string{},
		external: map[replyKey]int{},
		marks:    map[markKey]string{},
	}
}

func (b *batch) rule(chain string, parts ...expressions) {
	b.rules[chain] = append(b.rules[chain], slices.Concat(parts...))
}

func (b *batch) zone(network string) (int, error) {
	hash, _ := strconv.ParseUint(model.ID(network)[:hashDigits], 16, 16)
	zone := int(hash) | zoneFlag
	if owner, found := b.zones[zone]; found && owner != network {
		return 0, fmt.Errorf("CT zone %d collides for %s and %s", zone, owner, network)
	}
	b.zones[zone] = network
	return zone, nil
}

func (b *batch) mapReplies(zone int, iface string, ips []netip.Addr) error {
	added := make([]netip.Addr, 0, len(ips))
	for _, ip := range ips {
		key := replyKey{iface, ip}
		if prev, found := b.external[key]; found {
			if prev != zone {
				return fmt.Errorf("address %s on %s shared by CT zones %d and %d", ip, iface, zone, prev)
			}
			continue
		}
		b.external[key] = zone
		added = append(added, ip)
	}
	if len(added) == 0 {
		return nil
	}
	b.rule(ingressZoneChain, input(iface), b.addresses(destinationAddress, added), setZone(zone))
	// Keep host-initiated connections using the same address symmetric.
	b.rule(localZoneChain, output(iface), b.addresses(sourceAddress, added), setZone(zone))
	return nil
}

type sourceKey struct {
	match  *api.FlowMatch
	family byte
}

type sourceGroup struct {
	ips       []netip.Addr
	criteria  expressions
	noSNATIDs map[string]string
}

// Source selection depends on the segment, policy and family, never the route.
type sourceCache map[sourceKey]*sourceGroup

func (cache sourceCache) group(seg model.Segment, m *api.FlowMatch, family byte) (*sourceGroup, error) {
	if m != nil && len(m.SourceCIDRs) == 0 && m.SourceNodeSelector == nil {
		m = nil
	}
	key := sourceKey{m, family}
	if src := cache[key]; src != nil {
		return src, nil
	}
	ips, err := trafficSources(m, seg, family)
	if err != nil {
		return nil, err
	}
	src := &sourceGroup{ips: ips}
	if m == nil {
		src.noSNATIDs = map[string]string{}
	}
	cache[key] = src
	return src, nil
}

func (b *batch) emit(seg model.Segment, zone int, p path, match expressions, t translation, sources sourceCache) error {
	if t.action == api.SNATActionDrop {
		b.rule(classifyChain, match, deny())
		return nil
	}
	verified := t.ips
	family := nfproto(p.prefix.Addr())
	var ids map[string]string
	if t.action == api.SNATActionNoSNAT {
		src, err := sources.group(seg, nil, family)
		if err != nil {
			return err
		}
		verified = src.ips
		ids = src.noSNATIDs
	}
	if len(verified) == 0 {
		return errors.New("empty egress source set")
	}
	id := ids[p.iface]
	if id == "" {
		id = model.ID(seg.UID, p.iface, family, t.action, verified)
		if ids != nil {
			ids[p.iface] = id
		}
	}
	// Preserve the low bits of the connection mark for other users.
	hash, _ := strconv.ParseUint(id[:hashDigits], 16, 16)
	mark := uint32(hash) << 16
	if mark == 0 {
		mark = translationMask
	}
	key := markKey{zone, mark}
	old, found := b.marks[key]
	if found && old != id {
		return fmt.Errorf("connection mark collision in zone %d: %#x", zone, mark)
	}
	b.rule(classifyChain, match, expressions{ct(expr.CtKeyMARK), bitwise(^translationMask, mark), storeCT(expr.CtKeyMARK)}, accept())
	if found {
		return nil
	}
	if err := b.mapReplies(zone, p.iface, verified); err != nil {
		return err
	}
	b.marks[key] = id
	tagged := expressions{ct(expr.CtKeyZONE), equal(zoneBytes(zone)), ct(expr.CtKeyMARK), bitwise(translationMask, 0), equal(native32(mark))}
	original := slices.Concat(tagged, direction(ctOriginal), output(p.iface), matchFamily(p.prefix.Addr()))
	reply := slices.Concat(tagged, direction(ctReply))
	b.rule(restoreChain, reply, input(p.iface), expressions{&expr.Meta{Key: expr.MetaKeyMARK, Register: register}, bitwise(^replyMark, replyMark), &expr.Meta{Key: expr.MetaKeyMARK, Register: register, SourceRegister: true}})
	b.rule(classifyChain, reply, forwardInput(seg.VRF, p.iface), output(seg.HostName), states(expr.CtStateBitESTABLISHED|expr.CtStateBitRELATED), accept())
	guard := different(native32(0))
	switch t.action {
	case api.SNATSourceMasquerade:
		b.rule(translateChain, original, expressions{&expr.Masq{}})
	case api.SNATActionSNAT:
		ip := t.ips[0]
		b.rule(translateChain, original, expressions{&expr.Immediate{Register: register, Data: ip.AsSlice()}, &expr.NAT{Type: expr.NATTypeSourceNAT, Family: uint32(nfproto(ip)), RegAddrMin: register}})
	case api.SNATActionNoSNAT:
		guard = equal(native32(0))
	}
	b.rule(verifyChain, original, expressions{ct(expr.CtKeySTATUS), bitwise(ctSourceNAT, 0), guard}, b.addresses(sourceAddress, verified), accept())
	b.rule(verifyChain, tagged, direction(ctOriginal), deny())
	return nil
}

func (b *batch) segment(s model.Snapshot, seg model.Segment, d domain) error {
	if seg.HostName == "" {
		return fmt.Errorf("missing internal port on %s", seg.Name)
	}
	zone, err := b.zone(seg.NetworkUID)
	if err != nil {
		return err
	}
	b.rule(ingressZoneChain, input(seg.HostName), expressions{&expr.Fib{Register: register, FlagDADDR: true, ResultADDRTYPE: true}, different(native32(unix.RTN_LOCAL))}, setZone(zone))
	entry := forwardInput(seg.VRF, seg.HostName)
	b.rule(classifyChain, entry, states(expr.CtStateBitINVALID|expr.CtStateBitUNTRACKED), deny())
	b.rule(classifyChain, entry, expressions{ct(expr.CtKeyZONE), different(zoneBytes(zone))}, deny())
	// Traffic sent to the host itself is handled by INPUT. For forwarded
	// traffic, never masquerade destinations internal to this network.
	for _, other := range s.Segments {
		if other.NetworkUID != seg.NetworkUID {
			continue
		}
		for _, raw := range other.Spec.CIDRs {
			prefix, err := netip.ParsePrefix(raw)
			if err != nil {
				return err
			}
			b.rule(classifyChain, entry, matchPrefix(destinationAddress, prefix), deny())
		}
	}
	for _, vip := range s.Services {
		if vip.Switch != seg.Switch {
			continue
		}
		target, err := netip.ParseAddrPort(vip.Address)
		if err != nil {
			return err
		}
		b.rule(classifyChain, entry, matchAddress(destinationAddress, target.Addr()), deny())
	}
	rules := []api.SNATRule{{Action: api.SNATActionNoSNAT}}
	if seg.Egress.SNAT.Enabled {
		np, err := selectPolicy(s.Host, seg.Egress.SNAT.NodePolicies)
		if err != nil {
			b.errors = append(b.errors, fmt.Errorf("%s: %w", seg.Name, err))
			b.blockIngress(seg)
			return nil
		}
		rules = np.Rules
	}
	sources := sourceCache{}
	slices.SortFunc(d.routes, comparePath)
	for len(d.routes) > 0 {
		prefix := d.routes[0].prefix
		metric := d.routes[0].metric
		base := slices.Concat(entry, expressions{ct(expr.CtKeyZONE), equal(zoneBytes(zone))}, direction(ctOriginal), matchPrefix(destinationAddress, prefix))
		// A prefix is terminal even when the current route or the source
		// address is unavailable. This implements longest prefix, then metric.
		for len(d.routes) > 0 && d.routes[0].prefix == prefix {
			p := d.routes[0]
			d.routes = d.routes[1:]
			if p.metric != metric || p.iface == "" {
				continue
			}
			via := slices.Concat(base, output(p.iface))
			if p.gateway.IsValid() {
				via = append(via, nextHop(p.gateway)...)
			}
			for i, r := range rules {
				if !matchesRoute(r.Match, p) {
					continue
				}
				src, err := sources.group(seg, r.Match, nfproto(prefix.Addr()))
				if err != nil {
					return err
				}
				if len(src.ips) == 0 {
					continue
				}
				match, ok, err := trafficMatch(r.Match, p)
				if err != nil {
					return err
				}
				if !ok {
					continue
				}
				t, err := d.translation(r, p)
				if err != nil {
					b.errors = append(b.errors, fmt.Errorf("%s rule %d via %s %s: %w", seg.Name, i, p.iface, prefix, err))
					t.action = api.SNATActionDrop
				}
				if src.criteria == nil {
					src.criteria = b.addresses(sourceAddress, src.ips)
				}
				criteria := slices.Concat(via, src.criteria)
				if len(match.destinations) > 0 {
					criteria = append(criteria, b.prefixes(destinationAddress, match.destinations)...)
				}
				criteria = append(criteria, b.transport(match.protocol, match.ports)...)
				if err := b.emit(seg, zone, p, criteria, t, sources); err != nil {
					return err
				}
			}
		}
		b.rule(classifyChain, base, deny())
	}
	b.blockIngress(seg)
	return nil
}

func (b *batch) blockIngress(seg model.Segment) {
	// Deny unmatched traffic even if the host port changes VRF membership.
	if seg.VRF != "" {
		b.rule(classifyChain, meta(metaSDIFName, append([]byte(seg.HostName), 0)), deny())
	}
	b.rule(classifyChain, input(seg.HostName), deny())
}

func hostGateway(s model.Snapshot, seg model.Segment) bool {
	return gateway(s, seg) && seg.Egress.SNAT.Backend == api.SNATBackendHost
}

func compile(s model.Snapshot, lookup func(model.Segment, map[string]bool) (domain, error)) (*batch, error) {
	b := startBatch()
	b.controlPlane(s)
	excluded := map[string]bool{}
	for _, seg := range s.Segments {
		excluded[seg.HostName] = true
	}
	for _, seg := range s.Segments {
		if !hostGateway(s, seg) {
			continue
		}
		d, err := lookup(seg, excluded)
		if err != nil {
			return nil, err
		}
		if err := b.segment(s, seg, d); err != nil {
			return nil, err
		}
	}
	for _, seg := range s.Segments {
		if !hostGateway(s, seg) {
			continue
		}
		// Unencapsulated traffic enters through the native uplink and
		// follows the connected route. It has no egress conntrack mark.
		if node, ok := s.Native[seg.UID]; ok {
			for _, local := range seg.Prefixes {
				var sources []netip.Prefix
				for _, remote := range seg.NativeSources {
					if local.Addr().BitLen() == remote.Addr().BitLen() {
						sources = append(sources, remote)
					}
				}
				if len(sources) == 0 {
					continue
				}
				b.rule(classifyChain, forwardInput(seg.VRF, node.Source.Interface), output(seg.HostName), b.prefixes(sourceAddress, sources), matchPrefix(destinationAddress, local), accept())
			}
		}
		b.rule(classifyChain, output(seg.HostName), deny())
	}
	return b, nil
}

func (b *batch) configureSocket(c *netlink.Conn) error {
	// nftables polls for replies with pselect and indexes a fixed-size fd_set.
	raw, err := c.SyscallConn()
	if err != nil {
		return err
	}
	var fd uintptr
	if err := raw.Control(func(n uintptr) { fd = n }); err != nil {
		return err
	}
	if fd >= unix.FD_SETSIZE {
		return fmt.Errorf("nftables socket fd %d exceeds pselect limit %d", fd, unix.FD_SETSIZE-1)
	}

	// WithSockOptions disables automatic sizing. Budget for the rule echoes
	// on receive and the entire transaction, including set elements, on send.
	var ruleBytes, setBytes int64
	for _, rules := range b.rules {
		ruleBytes += int64(len(rules)) * ruleBudget
	}
	for _, item := range b.sets {
		setBytes += setBudget + int64(len(item.elements))*elementBudget
	}
	// Linux doubles SO_SNDBUF and SO_RCVBUF and stores the result in an int.
	bufferSize := func(bytes int64) int {
		return int(min(math.MaxInt32/2, max(minSocketBuffer, bytes)))
	}
	if err := c.SetWriteBuffer(bufferSize(ruleBytes + setBytes)); err != nil {
		return err
	}
	return c.SetReadBuffer(bufferSize(ruleBytes))
}

func (b *batch) commit(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, netlinkTimeout)
	defer cancel()
	var stop func() bool
	conn, err := nftables.New(nftables.WithSockOptions(func(c *netlink.Conn) error {
		if err := errors.Join(b.configureSocket(c), ctx.Err()); err != nil {
			_ = c.Close()
			return err
		}
		// An expired read deadline leaves queued replies readable, causing
		// nftables to retry Receive indefinitely. Close interrupts the poll too.
		stop = context.AfterFunc(ctx, func() { _ = c.Close() })
		return nil
	}))
	if err != nil {
		return err
	}
	err = b.flush(ctx, conn)
	// Only socket errors need the cancellation cause. Staging failures
	// already include it and never register the close callback.
	if stop != nil && !stop() && err != nil {
		return errors.Join(err, ctx.Err())
	}
	return err
}

// Replace only our inet table. Queue the delete, chains, sets and rules on
// one connection so a rejected update leaves the previous rules intact.
func (b *batch) flush(ctx context.Context, conn *nftables.Conn) error {
	owned := conn.AddTable(&nftables.Table{Name: table, Family: nftables.TableFamilyINet})
	conn.DelTable(owned)
	if len(b.rules) > 0 {
		conn.AddTable(owned)
		for _, item := range b.sets {
			set := *item.set
			set.Table = owned
			if err := conn.AddSet(&set, item.elements); err != nil {
				return err
			}
		}
		for _, chain := range []*nftables.Chain{
			{Name: ingressZoneChain, Hooknum: nftables.ChainHookPrerouting, Priority: nftables.ChainPriorityRaw},
			{Name: localZoneChain, Hooknum: nftables.ChainHookOutput, Priority: nftables.ChainPriorityRaw},
			{Name: restoreChain, Hooknum: nftables.ChainHookPrerouting, Priority: nftables.ChainPriorityMangle},
			{Name: classifyChain, Hooknum: nftables.ChainHookForward, Priority: nftables.ChainPriorityFilter},
			{Name: translateChain, Hooknum: nftables.ChainHookPostrouting, Priority: nftables.ChainPriorityRef(translatePriority), Type: nftables.ChainTypeNAT},
			{Name: verifyChain, Hooknum: nftables.ChainHookPostrouting, Priority: nftables.ChainPriorityRef(verifyPriority)},
		} {
			if len(b.rules[chain.Name]) == 0 {
				continue
			}
			chain.Table = owned
			if chain.Type == "" {
				chain.Type = nftables.ChainTypeFilter
			}
			conn.AddChain(chain)
			for _, rule := range b.rules[chain.Name] {
				conn.AddRule(&nftables.Rule{Table: owned, Chain: chain, Exprs: rule})
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return conn.Flush()
}

func Apply(ctx context.Context, s model.Snapshot) error {
	return apply(ctx, s, (*batch).commit)
}

// A failed route dump or ambiguous reply domain installs a forwarding
// barrier before returning the original error to the node agent.
func apply(ctx context.Context, s model.Snapshot, commit func(*batch, context.Context) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b, err := compile(s, inspect)
	if err != nil {
		b = startBatch()
		for _, seg := range s.Segments {
			if hostGateway(s, seg) && seg.HostName != "" {
				b.blockIngress(seg)
				b.rule(classifyChain, output(seg.HostName), deny())
			}
		}
	}
	if commitErr := commit(b, ctx); commitErr != nil {
		return errors.Join(err, fmt.Errorf("nft egress: %w", commitErr))
	}
	return errors.Join(err, errors.Join(b.errors...))
}
