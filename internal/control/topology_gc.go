package control

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
)

// Keep topology identities reserved across asynchronous owner deletion while
// any attachment or lease still depends on them.
const topologyProtection = api.GroupName + "/topology-protection"

func topologyOwner(kind, name, uid string) metav1.OwnerReference {
	return metav1.OwnerReference{APIVersion: api.GroupVersion.String(), Kind: kind, Name: name, UID: types.UID(uid)}
}

type ownership struct {
	owners  map[string]metav1.OwnerReference
	vnis    map[string]string
	fabrics map[string]string
}

func newOwnership(networks []api.Network, subnets []api.Subnet, policies []api.EgressPolicy) ownership {
	o := ownership{owners: map[string]metav1.OwnerReference{}, vnis: map[string]string{}, fabrics: map[string]string{}}
	byName := map[string]metav1.OwnerReference{}
	for _, n := range networks {
		uid := string(n.UID)
		owner := topologyOwner(api.KindNetwork, n.Name, uid)
		byName[n.Name] = owner
		o.owners[uid] = owner
		o.fabrics[uid] = n.Spec.FabricRef
		for _, tr := range n.Spec.Transports {
			id := model.ID(n.UID, tr.Name)
			if tr.Transit != nil {
				o.owners[id] = owner
				o.vnis[id] = strconv.FormatInt(tr.Transit.VNI, 10)
			}
		}
		for _, profile := range n.Spec.RouteProfiles {
			o.owners[model.ID(n.UID, nativeScope, profile.Name)] = owner
		}
	}
	for _, s := range subnets {
		id := string(s.UID)
		o.owners[id] = topologyOwner(api.KindSubnet, s.Name, id)
		if s.Spec.VNI > 0 {
			o.vnis[id] = strconv.FormatInt(s.Spec.VNI, 10)
		}
	}
	for _, e := range policies {
		if n, ok := byName[e.Spec.NetworkRef]; ok && e.Spec.NativeTransit != nil {
			o.owners[model.ID(n.UID, egressScope, e.UID)] = topologyOwner(api.KindEgressPolicy, e.Name, string(e.UID))
		}
	}
	return o
}

func (o ownership) owner(a api.FabricAllocationSpec) metav1.OwnerReference {
	switch a.Domain {
	case api.DomainSystemAddress:
		_, tail, _ := strings.Cut(a.Key, "/")
		id, _, _ := strings.Cut(tail, "/")
		return o.owners[id]
	case api.DomainNodeVNI, api.DomainFabricVNI:
		return o.owners[a.Purpose]
	default:
		return o.owners[a.OwnerUID]
	}
}

func reservation(name string, owner metav1.OwnerReference) metav1.ObjectMeta {
	meta := metav1.ObjectMeta{Name: name, Finalizers: []string{topologyProtection}}
	if owner.UID != "" {
		meta.OwnerReferences = []metav1.OwnerReference{owner}
	}
	return meta
}

type retiredObject struct {
	obj        client.Object
	dependency string
}

// Select only records produced by this controller. A lost heartbeat or a
// changed worker label does not prove that a node has been decommissioned.
func (o ownership) retired(a api.FabricAllocationSpec, nodes map[string]bool) bool {
	switch a.Domain {
	case api.DomainMain, api.DomainTable:
		return o.owners[a.OwnerUID].UID == ""
	case api.DomainSystemAddress:
		return a.Purpose == nodeIndexPurpose && (!nodes[a.OwnerUID] || o.owner(a).UID == "")
	case api.DomainNodeVNI, api.DomainFabricVNI:
		domain, vni, ok := strings.Cut(a.Key, "/")
		if !ok {
			return false
		}
		if o.owners[a.OwnerUID].UID == "" || o.vnis[a.Purpose] != vni {
			return true
		}
		if a.Domain == api.DomainNodeVNI {
			return !nodes[domain]
		}
		return o.fabrics[a.OwnerUID] != domain
	}
	return false
}

// Record only the exact objects observed while building an acknowledged
// plan. Another worker can reserve new remote blocks between reports.
func (t *topology) unusedReservations(nodeUID string) map[types.UID]bool {
	unused := map[types.UID]bool{}
	for _, a := range t.allocations {
		if t.reserved[a.UID] || a.UID == "" {
			continue
		}
		switch a.Spec.Domain {
		case api.DomainSystemAddress:
			if a.Spec.Purpose == nodeIndexPurpose && a.Spec.OwnerUID == nodeUID {
				unused[a.UID] = true
			}
		case api.DomainNodeVNI:
			if strings.HasPrefix(a.Spec.Key, nodeUID+"/") {
				unused[a.UID] = true
			}
		}
	}
	for _, b := range t.blocks {
		if b.UID != "" && b.Spec.NodeUID == nodeUID && !t.reserved[b.UID] {
			unused[b.UID] = true
		}
	}
	return unused
}

// A worker can reuse another node's block or transit address while the
// node is being reselected, before the node itself reports again.
func (c *Controller) retainReservations(reserved map[types.UID]bool) {
	for _, st := range c.states {
		for uid := range st.unused {
			if reserved[uid] {
				delete(st.unused, uid)
			}
		}
	}
}

func (c *Controller) collectTopology(ctx context.Context) error {
	var allocations api.FabricAllocationList
	var ips api.AddressLeaseList
	var macs api.MACLeaseList
	var blocks api.NodeSubnetBlockList
	var states api.NodeNetworkStateList
	var networks api.NetworkList
	var subnets api.SubnetList
	var nodes core.NodeList
	var policies api.EgressPolicyList
	// Read reservations before owners, so a concurrent parent creation cannot
	// make a freshly committed child look orphaned in this pass.
	for _, list := range []client.ObjectList{&allocations, &ips, &macs, &blocks, &states, &networks, &subnets, &nodes, &policies} {
		if err := c.List(ctx, list); err != nil {
			return err
		}
	}
	o := newOwnership(networks.Items, subnets.Items, policies.Items)
	live := map[string]bool{}
	for _, n := range nodes.Items {
		live[string(n.UID)] = true
	}
	unused := map[types.UID]bool{}
	applied := map[string]map[string]bool{}
	for name, st := range c.states {
		if st == nil || !live[st.plan.Host.UID] {
			delete(c.states, name)
			continue
		}
		if !st.ready || time.Since(st.seen) >= model.NodeReadinessTTL {
			continue
		}
		for uid := range st.unused {
			unused[uid] = true
		}
		networks := map[string]bool{}
		for _, seg := range st.plan.Segments {
			networks[seg.NetworkUID] = true
		}
		applied[st.plan.Host.UID] = networks
	}
	if err := c.collectLostLeases(ctx, live, ips.Items, macs.Items, allocations.Items); err != nil {
		return err
	}
	// Leave topology reservations pinned by this snapshot through the next
	// reconciliation, even when a lease delete has already been accepted.
	var retired []retiredObject
	for i := range states.Items {
		s := &states.Items[i]
		networks, ack := applied[s.Spec.NodeUID]
		if s.Name == nodeStatePrefix+model.ID(s.Spec.NetworkUID, s.Spec.NodeUID) &&
			(!live[s.Spec.NodeUID] || o.owners[s.Spec.NetworkUID].UID == "" || ack && !networks[s.Spec.NetworkUID]) {
			retired = append(retired, retiredObject{s, s.Spec.NodeUID + "/" + s.Spec.NetworkUID})
		}
	}
	for i := range blocks.Items {
		b := &blocks.Items[i]
		spec := b.Spec
		if b.Name != blockPrefix+model.ID(spec.SubnetUID, spec.NodeUID) {
			continue
		}
		if finishingRelease(b) || unused[b.UID] || !live[spec.NodeUID] || o.owners[spec.SubnetUID].UID == "" || o.owners[spec.NetworkUID].UID == "" {
			retired = append(retired, retiredObject{b, spec.NodeUID + "/" + spec.SubnetUID})
		}
	}
	for i := range allocations.Items {
		a := &allocations.Items[i]
		spec := a.Spec
		if a.Name != allocationPrefix+model.ID(spec.Domain, spec.Key) || !finishingRelease(a) && !unused[a.UID] && !o.retired(spec, live) {
			continue
		}
		dependency := spec.OwnerUID
		switch spec.Domain {
		case api.DomainSystemAddress:
			scope, tail, _ := strings.Cut(spec.Key, "/")
			id, _, _ := strings.Cut(tail, "/")
			switch scope {
			case blockScope, serviceScope, dhcpScope, hostScope, gatewayScope:
				dependency = spec.OwnerUID + "/" + id
			default:
				for _, ref := range a.OwnerReferences {
					if ref.Kind == api.KindNetwork {
						dependency = spec.OwnerUID + "/" + string(ref.UID)
					}
				}
			}
		case api.DomainNodeVNI, api.DomainFabricVNI:
			// An L2 VNI is owned by the subnet, a transit by its network.
			if o.owners[spec.OwnerUID].UID != "" &&
				(o.owners[spec.Purpose].Kind == api.KindSubnet || slices.ContainsFunc(a.OwnerReferences, func(owner metav1.OwnerReference) bool { return owner.Kind == api.KindSubnet })) {
				dependency = spec.Purpose
			}
			if spec.Domain == api.DomainNodeVNI {
				node, _, _ := strings.Cut(spec.Key, "/")
				dependency = node + "/" + dependency
			}
		}
		retired = append(retired, retiredObject{a, dependency})
	}
	if len(retired) == 0 {
		return nil
	}
	var attachments api.PodAttachmentList
	if err := c.List(ctx, &attachments); err != nil {
		return err
	}
	used := map[string]bool{}
	pin := func(node, network, subnet string) {
		used[node], used[network], used[subnet] = true, true, true
		used[node+"/"+subnet], used[node+"/"+network] = true, true
	}
	for _, ip := range ips.Items {
		pin(ip.Spec.NodeUID, ip.Spec.NetworkUID, ip.Spec.SubnetUID)
	}
	for _, mac := range macs.Items {
		pin(mac.Spec.NodeUID, mac.Spec.NetworkUID, mac.Spec.SubnetUID)
	}
	for _, pa := range attachments.Items {
		if pa.Status.Phase == api.PhasePrepared || pa.Status.Phase == api.PhaseBound {
			pin(pa.Status.NodeUID, pa.Spec.NetworkUID, pa.Spec.SubnetUID)
		}
	}
	for _, r := range retired {
		if used[r.dependency] {
			continue
		}
		if err := c.releaseTopology(ctx, r.obj); err != nil {
			return fmt.Errorf("release %s: %w", r.obj.GetName(), err)
		}
	}
	return nil
}

// A leader can stop between Delete and finalizer removal. A terminating
// reservation cannot be acquired again, even if its node is reselected.
// The attachment and lease checks above still apply to every retry.
func finishingRelease(obj client.Object) bool {
	return obj.GetDeletionTimestamp() != nil && slices.Contains(obj.GetFinalizers(), topologyProtection)
}

func (c *Controller) releaseTopology(ctx context.Context, obj client.Object) error {
	if obj.GetDeletionTimestamp() == nil {
		uid, rv := obj.GetUID(), obj.GetResourceVersion()
		if err := c.Delete(ctx, obj, client.Preconditions{UID: &uid, ResourceVersion: &rv}); err != nil {
			return client.IgnoreNotFound(err)
		}
		if !slices.Contains(obj.GetFinalizers(), topologyProtection) {
			return nil
		}
		if err := c.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
			return client.IgnoreNotFound(err)
		}
		if uid != obj.GetUID() || obj.GetDeletionTimestamp() == nil {
			return nil
		}
	}
	if !slices.Contains(obj.GetFinalizers(), topologyProtection) {
		return nil
	}
	obj.SetFinalizers(slices.DeleteFunc(obj.GetFinalizers(), func(f string) bool { return f == topologyProtection }))
	return client.IgnoreNotFound(c.Update(ctx, obj))
}
