package control

import (
	"context"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
	core "k8s.io/api/core/v1"
	dra "k8s.io/api/resource/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// An unresponsive agent may still have live ports. Recover only after Kubernetes
// has removed all three identities, including a claim waiting for a finalizer.
func (c *Controller) collectLostLeases(ctx context.Context, nodes map[string]bool, ips []api.AddressLease, macs []api.MACLease, allocations []api.FabricAllocation) error {
	type lostLease struct {
		obj        client.Object
		pod, claim string
	}
	var lost []lostLease
	add := func(obj client.Object, node, pod, claim string) {
		labels := obj.GetLabels()
		if node == "" || nodes[node] || pod == "" || claim == "" || labels[api.NodeUIDLabel] != node || labels[model.ClaimLabel] != claim {
			return
		}
		if uid := labels[model.PodUIDLabel]; uid != "" && uid != pod {
			return
		}
		lost = append(lost, lostLease{obj, pod, claim})
	}
	// Older primary reservations had no Pod label. Their owner is the
	// attachment, so recover the Pod from its matching address lease.
	owners := map[string]string{}
	for i := range ips {
		spec := ips[i].Spec
		if !nodes[spec.NodeUID] && spec.PrimaryInterface {
			owners[spec.AttachmentUID] = spec.PodUID
		}
	}
	for i := range allocations {
		a := &allocations[i]
		if a.Spec.Domain != api.DomainPrimaryIP || a.Name != primaryIPPrefix+model.ID(a.Spec.Key) || a.Spec.Purpose != primaryIPPurpose {
			continue
		}
		pod := owners[a.Spec.OwnerUID]
		if pod == "" {
			pod = a.Labels[model.PodUIDLabel]
		}
		add(a, a.Labels[api.NodeUIDLabel], pod, a.Labels[model.ClaimLabel])
	}
	for i := range ips {
		l := &ips[i]
		if l.Name == ipLeasePrefix+model.ID(l.Spec.NetworkUID, l.Spec.Address) {
			add(l, l.Spec.NodeUID, l.Spec.PodUID, l.Spec.ClaimUID)
		}
	}
	for i := range macs {
		l := &macs[i]
		if l.Name == macLeasePrefix+model.ID(l.Spec.SubnetUID, l.Spec.MAC) {
			add(l, l.Spec.NodeUID, l.Spec.PodUID, l.Spec.ClaimUID)
		}
	}
	if len(lost) == 0 {
		return nil
	}
	live, err := c.liveIdentities(ctx)
	if err != nil {
		return err
	}
	for _, l := range lost {
		if live[l.pod] || live[l.claim] {
			continue
		}
		uid, rv := l.obj.GetUID(), l.obj.GetResourceVersion()
		if err := client.IgnoreNotFound(c.Delete(ctx, l.obj, client.Preconditions{UID: &uid, ResourceVersion: &rv})); err != nil {
			return err
		}
	}
	return nil
}

// Include terminating objects. A finalizer can keep a claim allocated even
// after its Pod disappears. A name can already belong to a different UID.
func (c *Controller) liveIdentities(ctx context.Context) (map[string]bool, error) {
	var pods core.PodList
	var claims dra.ResourceClaimList
	if err := c.List(ctx, &pods); err != nil {
		return nil, err
	}
	if err := c.List(ctx, &claims); err != nil {
		return nil, err
	}
	live := map[string]bool{}
	for _, p := range pods.Items {
		live[string(p.UID)] = true
	}
	for _, q := range claims.Items {
		live[string(q.UID)] = true
	}
	return live, nil
}

// The node still owns its ports. Only confirm which journal entries can
// enter Unprepare. Leases stay reserved until the node reports Released.
func (c *Controller) orphanClaims(ctx context.Context, candidates map[string]string) (model.Reply, error) {
	var reply model.Reply
	if len(candidates) == 0 {
		return reply, nil
	}
	live, err := c.liveIdentities(ctx)
	if err != nil {
		return reply, err
	}
	for claim, pod := range candidates {
		if claim != "" && pod != "" && !live[claim] && !live[pod] {
			reply.OrphanClaims = append(reply.OrphanClaims, claim)
		}
	}
	return reply, nil
}
