package egress

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os/exec"
	"slices"
	"strconv"
	"strings"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
)

const (
	table       = "inet kubeovn_egress"
	removeTable = "add table " + table + "\ndelete table " + table + "\n"
	deny        = "counter drop"

	ingressZoneChain = "ingress_zone"
	localZoneChain   = "local_zone"
	restoreChain     = "restore"
	classifyChain    = "classify"
	translateChain   = "translate"
	verifyChain      = "verify"

	ingressZoneHook = ingressZoneChain + " { type filter hook prerouting priority -300; policy accept; }"
	localZoneHook   = localZoneChain + " { type filter hook output priority -300; policy accept; }"
	restoreHook     = restoreChain + " { type filter hook prerouting priority -150; policy accept; }"
	classifyHook    = classifyChain + " { type filter hook forward priority 0; policy accept; }"
	translateHook   = translateChain + " { type nat hook postrouting priority 90; policy accept; }"
	verifyHook      = verifyChain + " { type filter hook postrouting priority 110; policy accept; }"

	hashDigits      = 4
	zoneFlag        = 0x8000
	markSuffix      = "0000"
	zeroMark        = "0x0000" + markSuffix
	translationMask = "0xffff" + markSuffix
	preserveMask    = "0x0000ffff"
	replyMark       = "0x00010000"
)

type batch struct {
	strings.Builder
	hasAPI   bool
	zones    map[int]string
	external map[string]int
	marks    map[string]string
	errors   []error
}

func startBatch() *batch {
	b := &batch{zones: map[int]string{}, external: map[string]int{}, marks: map[string]string{}}
	// Replacing the table in a single netlink transaction also retires chains
	// belonging to gateways no longer selected by their EgressPolicy.
	b.WriteString(removeTable)
	fmt.Fprintf(b, "add table %s\n", table)
	for _, chain := range []string{
		ingressZoneHook,
		localZoneHook,
		restoreHook,
		classifyHook,
		translateHook,
		verifyHook,
	} {
		fmt.Fprintf(b, "add chain %s %s\n", table, chain)
	}
	return b
}

func field(ip netip.Addr) string {
	if ip.Is4() {
		return "ip"
	}
	return "ip6"
}

func set(values []string) string {
	slices.Sort(values)
	return "{ " + strings.Join(slices.Compact(values), ", ") + " }"
}

func (b *batch) rule(chain string, parts ...string) {
	fmt.Fprintf(b, "add rule %s %s %s\n", table, chain, strings.Join(parts, " "))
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

func (b *batch) mapReply(zone int, iface string, ip netip.Addr) error {
	key := fmt.Sprintf("%q %s daddr %s", iface, field(ip), ip)
	if prev, found := b.external[key]; found {
		if prev != zone {
			return fmt.Errorf("address %s on %s shared by CT zones %d and %d", ip, iface, zone, prev)
		}
		return nil
	}
	b.external[key] = zone
	action := fmt.Sprintf("ct zone set %d", zone)
	b.rule(ingressZoneChain, "iifname", key, action)
	// Keep host-initiated connections using the same address symmetric.
	b.rule(localZoneChain, fmt.Sprintf("oifname %q %s saddr %s", iface, field(ip), ip), action)
	return nil
}

func (b *batch) emit(seg model.Segment, zone int, p path, match string, t translation) error {
	if t.action == api.SNATActionDrop {
		b.rule(classifyChain, match, deny)
		return nil
	}
	ip := field(p.prefix.Addr())
	var verified []string
	for _, a := range t.ips {
		if err := b.mapReply(zone, p.iface, a); err != nil {
			return err
		}
		verified = append(verified, a.String())
	}
	if t.action == api.SNATActionNoSNAT {
		for _, src := range seg.EgressSources {
			if field(src.IP) == ip {
				if err := b.mapReply(zone, p.iface, src.IP); err != nil {
					return err
				}
				verified = append(verified, src.IP.String())
			}
		}
	}
	// A rule ID names a complete translation decision, including the actual
	// uplink. Preserve the low bits of the connection mark for other users.
	slices.Sort(verified)
	id := model.ID(seg.UID, p.iface, ip, t.action, verified)
	mark := "0x" + id[:hashDigits] + markSuffix
	if mark == zeroMark {
		mark = translationMask
	}
	key := fmt.Sprintf("ct zone %d ct mark & %s == %s", zone, translationMask, mark)
	if old, found := b.marks[key]; found && old != id {
		return fmt.Errorf("connection mark collision %s", key)
	}
	b.rule(classifyChain, match, "ct mark set ct mark & "+preserveMask+" |", mark, "accept")
	if _, exists := b.marks[key]; exists {
		return nil
	}
	b.marks[key] = id
	via := fmt.Sprintf("oifname %q", p.iface)
	source := ip + " saddr " + set(verified)
	original := key + " ct direction original " + via
	reply := fmt.Sprintf("%s ct direction reply iifname %q", key, p.iface)
	b.rule(restoreChain, reply, "meta mark set meta mark | "+replyMark)
	b.rule(classifyChain, reply, fmt.Sprintf("oifname %q", seg.HostName), "ct state { established, related } accept")
	guard := "ct status snat"
	switch t.action {
	case api.SNATSourceMasquerade:
		b.rule(translateChain, original, "masquerade")
	case api.SNATActionSNAT:
		b.rule(translateChain, original, "snat", ip, "to", t.ips[0].String())
	case api.SNATActionNoSNAT:
		guard = "ct status != snat"
	}
	b.rule(verifyChain, original, guard, source, "accept")
	b.rule(verifyChain, key, "ct direction original", deny)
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
	entry := fmt.Sprintf("iifname %q", seg.HostName)
	ct := fmt.Sprintf("ct zone %d", zone)
	b.rule(ingressZoneChain, entry, "fib daddr type != local", fmt.Sprintf("ct zone set %d", zone))
	b.rule(classifyChain, entry, "ct state { invalid, untracked }", deny)
	b.rule(classifyChain, entry, "ct zone !=", strconv.Itoa(zone), deny)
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
			b.rule(classifyChain, entry, field(prefix.Addr()), "daddr", prefix.Masked().String(), deny)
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
		b.rule(classifyChain, entry, field(target.Addr()), "daddr", target.Addr().String(), deny)
	}
	rules := []api.SNATRule{{Action: api.SNATActionNoSNAT}}
	if seg.Egress.SNAT.Enabled {
		np, err := selectPolicy(s.Host, seg.Egress.SNAT.NodePolicies)
		if err != nil {
			b.errors = append(b.errors, fmt.Errorf("%s: %w", seg.Name, err))
			b.rule(classifyChain, entry, deny)
			return nil
		}
		rules = np.Rules
	}
	slices.SortFunc(d.routes, comparePath)
	for len(d.routes) > 0 {
		prefix := d.routes[0].prefix
		metric := d.routes[0].metric
		base := entry + " " + ct + " ct direction original " + field(prefix.Addr()) + " daddr " + prefix.String()
		// A prefix is terminal even when the current route or the source
		// address is unavailable. This implements longest prefix, then metric.
		for len(d.routes) > 0 && d.routes[0].prefix == prefix {
			p := d.routes[0]
			d.routes = d.routes[1:]
			if p.metric != metric || p.iface == "" {
				continue
			}
			via := fmt.Sprintf("%s oifname %q", base, p.iface)
			if p.gateway.IsValid() {
				via += " rt " + field(p.gateway) + " nexthop " + p.gateway.String()
			}
			for i, r := range rules {
				if !matchesRoute(r.Match, p) {
					continue
				}
				match, ok, err := trafficMatch(r.Match, seg, p)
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
				if err := b.emit(seg, zone, p, via+" "+match, t); err != nil {
					return err
				}
			}
		}
		b.rule(classifyChain, base, deny)
	}
	b.rule(classifyChain, entry, deny)
	return nil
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
				var sources []string
				for _, remote := range seg.NativeSources {
					if local.Addr().BitLen() == remote.Addr().BitLen() {
						sources = append(sources, remote.String())
					}
				}
				if len(sources) == 0 {
					continue
				}
				ip := field(local.Addr())
				b.rule(classifyChain, fmt.Sprintf("iifname %q oifname %q", node.Source.Interface, seg.HostName), ip, "saddr", set(sources), ip, "daddr", local.String(), "accept")
			}
		}
		b.rule(classifyChain, fmt.Sprintf("oifname %q", seg.HostName), deny)
	}
	return b, nil
}

// Apply sends one owned table as a single nft transaction. A failed route
// dump or ambiguous reply domain installs a forwarding barrier before returning.
func Apply(ctx context.Context, s model.Snapshot) error {
	b, err := compile(s, inspect)
	if err != nil {
		b = startBatch()
		for _, seg := range s.Segments {
			if hostGateway(s, seg) && seg.HostName != "" {
				b.rule(classifyChain, fmt.Sprintf("iifname %q", seg.HostName), deny)
				b.rule(classifyChain, fmt.Sprintf("oifname %q", seg.HostName), deny)
			}
		}
	}
	script := b.String()
	if len(b.zones) == 0 && !b.hasAPI && err == nil {
		if _, findErr := exec.LookPath("nft"); findErr != nil {
			return nil
		}
		script = removeTable
	}
	cmd := exec.CommandContext(ctx, "nft", "-f", "-")
	cmd.Stdin = strings.NewReader(script)
	output, execErr := cmd.CombinedOutput()
	if execErr != nil {
		return fmt.Errorf("nft egress: %w: %s", execErr, output)
	}
	return errors.Join(err, errors.Join(b.errors...))
}
