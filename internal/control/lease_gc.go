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
		if node == "" || nodes[node] || pod == "" || claim == "" || labels[model.Key+"node-uid"] != node || labels[model.Key+"claim"] != claim {
			return
		}
		if uid := labels[model.Key+"pod-uid"]; uid != "" && uid != pod {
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
		if a.Spec.Domain != "PrimaryIP" || a.Name != "primary-"+model.ID(a.Spec.Key) || a.Spec.Purpose != "primary-interface" {
			continue
		}
		pod := owners[a.Spec.OwnerUID]
		if pod == "" {
			pod = a.Labels[model.Key+"pod-uid"]
		}
		add(a, a.Labels[model.Key+"node-uid"], pod, a.Labels[model.Key+"claim"])
	}
	for i := range ips {
		l := &ips[i]
		if l.Name == "ip-"+model.ID(l.Spec.NetworkUID, l.Spec.Address) {
			add(l, l.Spec.NodeUID, l.Spec.PodUID, l.Spec.ClaimUID)
		}
	}
	for i := range macs {
		l := &macs[i]
		if l.Name == "mac-"+model.ID(l.Spec.SubnetUID, l.Spec.MAC) {
			add(l, l.Spec.NodeUID, l.Spec.PodUID, l.Spec.ClaimUID)
		}
	}
	if len(lost) == 0 {
		return nil
	}
	var pods core.PodList
	var claims dra.ResourceClaimList
	if err := c.List(ctx, &pods); err != nil {
		return err
	}
	if err := c.List(ctx, &claims); err != nil {
		return err
	}
	live := map[string]bool{}
	for _, p := range pods.Items {
		live[string(p.UID)] = true
	}
	for _, q := range claims.Items {
		live[string(q.UID)] = true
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
