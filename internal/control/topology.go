package control

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
	core "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/ipam"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
)

const (
	allocationPrefix = "alloc-"
	blockPrefix      = "block-"
	nodeStatePrefix  = "node-"
	nodeIndexPurpose = "node-index"
	vrfPrefix        = "vr"

	nativeScope  = "native"
	egressScope  = "egress"
	blockScope   = "block"
	serviceScope = "service"
	dhcpScope    = "dhcp"
	hostScope    = "host"
	gatewayScope = "gateway"
	transitScope = "transit"

	nodeIndexCount = 1 << 16
	firstVRFTable  = 10000
	vrfIDLength    = 11
)

type topology struct {
	ownership ownership
	reserved  map[types.UID]bool
	ordinals  map[string]int
	egressIDs map[string]string
	sources   map[string][]model.EgressSource
	leasedIPs map[string][]netip.Addr
	client.Client
	nodes       []core.Node
	networks    []api.Network
	subnets     []api.Subnet
	profiles    map[string]api.FabricProfileSpec
	egress      map[string]api.EgressPolicySpec
	allocations map[string]api.FabricAllocation
	blocks      map[string]api.NodeSubnetBlock
}

func (t *topology) load(ctx context.Context) error {
	var nodes core.NodeList
	var networks api.NetworkList
	var subnets api.SubnetList
	var profiles api.FabricProfileList
	var policies api.EgressPolicyList
	var ports api.PodAttachmentList
	var allocations api.FabricAllocationList
	var leases api.AddressLeaseList
	var blocks api.NodeSubnetBlockList
	for _, list := range []client.ObjectList{&nodes, &networks, &subnets, &profiles, &policies, &ports, &allocations, &blocks, &leases} {
		if err := t.List(ctx, list); err != nil {
			return err
		}
	}
	t.nodes = nil
	t.ordinals = nil
	t.ownership = newOwnership(networks.Items, subnets.Items, policies.Items)
	t.networks = networks.Items
	t.subnets = subnets.Items
	t.profiles = map[string]api.FabricProfileSpec{}
	t.egress = map[string]api.EgressPolicySpec{}
	t.egressIDs = map[string]string{}
	t.sources = map[string][]model.EgressSource{}
	t.leasedIPs = map[string][]netip.Addr{}
	for _, lease := range leases.Items {
		if lease.Status.Phase == api.PhaseReleased {
			continue
		}
		addr, err := netip.ParseAddr(lease.Spec.Address)
		if err != nil {
			return err
		}
		uid := lease.Spec.SubnetUID
		t.leasedIPs[uid] = append(t.leasedIPs[uid], addr)
	}
	t.allocations = map[string]api.FabricAllocation{}
	t.blocks = map[string]api.NodeSubnetBlock{}
	for _, n := range nodes.Items {
		if n.Labels[model.RuntimeLabel] == model.WorkerRuntime && n.DeletionTimestamp == nil {
			t.nodes = append(t.nodes, n)
		}
	}
	slices.SortFunc(t.nodes, func(a, b core.Node) int { return strings.Compare(a.Name, b.Name) })
	for _, p := range profiles.Items {
		t.profiles[p.Name] = p.Spec
	}
	for _, p := range policies.Items {
		t.egress[p.Name] = p.Spec
		t.egressIDs[p.Name] = string(p.UID)
	}
	for _, a := range allocations.Items {
		t.allocations[a.Name] = a
	}
	for _, b := range blocks.Items {
		t.blocks[b.Name] = b
	}
	for _, pa := range ports.Items {
		if pa.Status.Phase != api.PhasePrepared && pa.Status.Phase != api.PhaseBound {
			continue
		}
		for _, n := range t.nodes {
			if string(n.UID) != pa.Status.NodeUID {
				continue
			}
			for _, addr := range pa.Status.Addresses {
				ip, err := netip.ParseAddr(addr.Address)
				if err != nil {
					return err
				}
				t.sources[pa.Spec.SubnetUID] = append(t.sources[pa.Spec.SubnetUID], model.EgressSource{NodeUID: string(n.UID), IP: ip, Labels: n.Labels})
			}
		}
	}
	return t.validate()
}

func (t *topology) validate() error {
	tables := map[int64]string{}
	main := ""
	for _, n := range t.networks {
		if n.Spec.HostRouting.Mode == api.HostRoutingMain {
			if main != "" {
				return errors.New("duplicate main network")
			}
			main = n.Name
		}
		if table := n.Spec.HostRouting.Table; table != 0 {
			if tables[table] != "" {
				return fmt.Errorf("duplicate table %d", table)
			}
			tables[table] = n.Name
		}
	}
	type occupied struct {
		network, name string
		primary       bool
		r             ipam.Range
	}
	var ranges []occupied
	for _, s := range t.subnets {
		pool, err := ipam.New(s.Spec)
		if err != nil {
			return fmt.Errorf("%s: %w", s.Name, err)
		}
		uid := string(s.UID)
		for _, system := range pool.System {
			if slices.ContainsFunc(t.leasedIPs[uid], system.Contains) ||
				slices.ContainsFunc(t.sources[uid], func(src model.EgressSource) bool { return system.Contains(src.IP) }) {
				return fmt.Errorf("subnet %s system range %v overlaps an active Pod address", s.Name, system)
			}
		}
		add := func(r ipam.Range, primary bool) error {
			for _, o := range ranges {
				if o.name != s.Name && o.primary == primary && (primary || o.network == s.Spec.NetworkRef) && r.Overlaps(o.r) {
					return fmt.Errorf("pool conflict: %s and %s", s.Name, o.name)
				}
			}
			ranges = append(ranges, occupied{s.Spec.NetworkRef, s.Name, primary, r})
			return nil
		}
		for _, cidr := range s.Spec.CIDRs {
			p, err := netip.ParsePrefix(cidr)
			if err != nil {
				return err
			}
			if err = add(ipam.RangeOf(p), false); err != nil {
				return err
			}
		}
		if ipam.Eligible(s.Spec) {
			for _, r := range pool.Ranges {
				if err := add(r, true); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// Each allocation key is reserved by a conditional API create. Retries reuse
// only the same owner and purpose, even after a controller leader change.
func (t *topology) reserve(ctx context.Context, domain, key, owner, purpose string) error {
	name := allocationPrefix + model.ID(domain, key)
	spec := api.FabricAllocationSpec{Domain: domain, Key: key, OwnerUID: owner, Purpose: purpose, Epoch: 1}
	a, exists := t.allocations[name]
	if exists {
		if a.Spec != spec || a.DeletionTimestamp != nil {
			return fmt.Errorf("%s %q owned by %s", domain, key, a.Spec.OwnerUID)
		}
	} else {
		a = api.FabricAllocation{ObjectMeta: reservation(name, t.ownership.owner(spec)), Spec: spec}
		if err := t.Create(ctx, &a); err != nil {
			return err
		}
	}
	// A leader may have stopped after creating the reservation but before
	// committing its status. Repeat the status check on recovered objects.
	if err := leasePhase(ctx, t.Client, &a, api.PhaseCommitted); err != nil {
		return err
	}
	t.allocations[name] = a
	if t.reserved != nil {
		t.reserved[a.UID] = true
	}
	return nil
}

func (t *topology) ordinal(ctx context.Context, scope, uid string) (int, error) {
	// Recover all current assignments before looking for a free index.
	// Reclaiming a lower slot must not renumber a surviving worker.
	if t.ordinals == nil {
		t.ordinals = map[string]int{}
		for _, allocation := range t.allocations {
			a := allocation.Spec
			if a.Domain != api.DomainSystemAddress || a.Purpose != nodeIndexPurpose {
				continue
			}
			pos := strings.LastIndexByte(a.Key, '/')
			if pos < 0 {
				continue
			}
			index, err := strconv.Atoi(a.Key[pos+1:])
			if err != nil || index < 0 || index >= nodeIndexCount {
				return 0, fmt.Errorf("invalid node index %s", a.Key)
			}
			key := a.Key[:pos+1] + a.OwnerUID
			if _, duplicate := t.ordinals[key]; duplicate {
				return 0, fmt.Errorf("duplicate node index for %s", key)
			}
			t.ordinals[key] = index
		}
	}
	assignment := scope + "/" + uid
	if i, ok := t.ordinals[assignment]; ok {
		return i, t.reserve(ctx, api.DomainSystemAddress, scope+"/"+strconv.Itoa(i), uid, nodeIndexPurpose)
	}
	for i := 0; i < nodeIndexCount; i++ {
		key := scope + "/" + strconv.Itoa(i)
		if a, ok := t.allocations[allocationPrefix+model.ID(api.DomainSystemAddress, key)]; ok && a.Spec.OwnerUID != uid {
			continue
		}
		if err := t.reserve(ctx, api.DomainSystemAddress, key, uid, nodeIndexPurpose); err != nil {
			return 0, err
		}
		t.ordinals[assignment] = i
		return i, nil
	}
	return 0, errors.New("node indices exhausted")
}

func (t *topology) block(ctx context.Context, n *api.Network, s *api.Subnet, uid string) ([]netip.Prefix, error) {
	name := blockPrefix + model.ID(s.UID, uid)
	block, exists := t.blocks[name]
	index := 0
	if s.Spec.Type == api.SubnetTypeL3 {
		if s.Spec.NodePrefixLength == nil {
			return nil, errors.New("missing nodePrefixLength")
		}
		var err error
		index, err = t.ordinal(ctx, blockScope+"/"+string(s.UID), uid)
		if err != nil {
			return nil, err
		}
	}
	var cidrs []string
	var prefixes []netip.Prefix
	for _, v := range s.Spec.CIDRs {
		p, err := netip.ParsePrefix(v)
		if err != nil || p != p.Masked() {
			return nil, fmt.Errorf("noncanonical subnet %s", v)
		}
		if s.Spec.Type == api.SubnetTypeL3 {
			bits := s.Spec.NodePrefixLength.IPv4
			if p.Addr().Is6() {
				bits = s.Spec.NodePrefixLength.IPv6
			}
			p, err = ipam.Block(p, int(bits), index)
			if err != nil {
				return nil, err
			}
		}
		cidrs = append(cidrs, p.String())
		prefixes = append(prefixes, p)
	}
	if s.Spec.Type == api.SubnetTypeL3 {
		if exists {
			if block.DeletionTimestamp != nil || block.Spec.NodeUID != uid || block.Spec.SubnetUID != string(s.UID) ||
				!slices.Equal(cidrs, block.Spec.CIDRs) || block.Spec.NetworkUID != string(n.UID) {
				return nil, fmt.Errorf("node block %s must be drained before changing prefixes", name)
			}
		} else {
			block = api.NodeSubnetBlock{
				ObjectMeta: reservation(name, topologyOwner(api.KindSubnet, s.Name, string(s.UID))),
				Spec: api.NodeSubnetBlockSpec{
					NetworkUID: string(n.UID), SubnetUID: string(s.UID), NodeUID: uid,
					Epoch: 1, CIDRs: cidrs,
				},
			}
			if err := t.Create(ctx, &block); err != nil {
				return nil, err
			}
		}
		if err := leasePhase(ctx, t.Client, &block, api.PhaseCommitted); err != nil {
			return nil, err
		}
		t.blocks[name] = block
		if t.reserved != nil {
			t.reserved[block.UID] = true
		}
	}
	return prefixes, nil
}

func source(tr api.Transport, h model.Host) (api.Source, error) {
	src := tr.Source
	var winner *api.TransportOverride
	tied := false
	for _, o := range tr.Overrides {
		if o.NodeName != "" && o.NodeName != h.Name || !model.Match(o.NodeSelector, h.Labels) {
			continue
		}
		if winner == nil || o.Priority > winner.Priority {
			winner = &o
			tied = false
		} else if o.Priority == winner.Priority {
			tied = true
		}
	}
	if tied {
		return src, fmt.Errorf("ambiguous source for %s", tr.Name)
	}
	if winner != nil {
		src = winner.Source
	}
	var filter netip.Prefix
	if src.AddressCIDR != "" {
		var err error
		filter, err = netip.ParsePrefix(src.AddressCIDR)
		if err != nil {
			return src, err
		}
	}
	var exact netip.Addr
	if src.Address != "" {
		var err error
		exact, err = netip.ParseAddr(src.Address)
		if err != nil {
			return src, err
		}
	}
	var found []netip.Addr
	for _, ip := range h.Addresses[src.Interface] {
		if !ip.IsGlobalUnicast() || ip.Is4In6() || ip.Zone() != "" || filter.IsValid() && !filter.Contains(ip) ||
			src.Family != "" && src.Family != model.Family(ip) || exact.IsValid() && ip != exact {
			continue
		}
		found = append(found, ip)
	}
	if len(found) != 1 {
		return src, fmt.Errorf("expected one source on %s for %s, found %d", src.Interface, tr.Name, len(found))
	}
	src.Address = found[0].String()
	src.AddressCIDR = ""
	return src, nil
}

func (t *topology) domain(ctx context.Context, n api.Network) (string, int, error) {
	uid := string(n.UID)
	if n.Spec.HostRouting.Mode == api.HostRoutingMain {
		return "", unix.RT_TABLE_MAIN, t.reserve(ctx, api.DomainMain, "cluster/main", uid, "main")
	}
	table := int(n.Spec.HostRouting.Table)
	if table == 0 {
		if n.Status.Table != 0 {
			table = int(n.Status.Table)
		} else {
			for table = firstVRFTable; ; table++ {
				v, ok := t.allocations[allocationPrefix+model.ID(api.DomainTable, strconv.Itoa(table))]
				if !ok || v.Spec.OwnerUID == uid {
					break
				}
			}
		}
	}
	if err := t.reserve(ctx, api.DomainTable, strconv.Itoa(table), uid, "vrf"); err != nil {
		return "", 0, err
	}
	if n.Status.Table != int64(table) {
		n.Status.Table = int64(table)
		n.Status.ObservedGeneration = n.Generation
		if err := t.Status().Update(ctx, &n); err != nil && !kerrors.IsNotFound(err) {
			return "", 0, err
		}
	}
	return vrfPrefix + model.ID(uid)[:vrfIDLength], table, nil
}
