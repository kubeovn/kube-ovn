package control

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	core "k8s.io/api/core/v1"
	dra "k8s.io/api/resource/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/admission"
	"github.com/kubeovn/kube-ovn/v2/internal/ipam"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
)

func attachmentName(uid, name string) string { return attachmentPrefix + model.ID(uid, name) }

func attachmentSpec(podUID, claimUID string, a model.Selection) api.PodAttachmentSpec {
	mode := api.AddressModeManaged
	if len(a.AddressRequests) == 0 {
		mode = api.AddressModeMACOnly
	}
	return api.PodAttachmentSpec{
		PodUID: podUID, ClaimUID: claimUID, Primary: a.Primary,
		NetworkUID: a.NetworkUID, SubnetUID: a.SubnetUID, InterfaceName: a.InterfaceName,
		AddressMode: mode, MAC: a.MAC, AddressRequests: a.AddressRequests,
	}
}

func (c *Controller) claim(ctx context.Context, p *core.Pod, in model.Intent) error {
	owner := []metav1.OwnerReference{*metav1.NewControllerRef(p, core.SchemeGroupVersion.WithKind(model.PodKind))}
	owner[0].BlockOwnerDeletion = nil
	claim := &dra.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Name: in.ClaimName, Namespace: p.Namespace, OwnerReferences: owner}, Spec: ipam.ClaimSpec(in)}
	key := client.ObjectKeyFromObject(claim)
	var current dra.ResourceClaim
	if err := c.Get(ctx, key, &current); kerrors.IsNotFound(err) {
		if err = c.Create(ctx, claim); err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else {
		if current.DeletionTimestamp != nil || !metav1.IsControlledBy(&current, p) || !reflect.DeepEqual(claim.Spec, current.Spec) {
			return fmt.Errorf("claim conflict: %s", key)
		}
		claim = &current
	}
	for _, a := range in.Interfaces {
		spec := attachmentSpec(string(p.UID), string(claim.UID), a)
		obj := &api.PodAttachment{
			ObjectMeta: metav1.ObjectMeta{
				Name:            attachmentName(spec.PodUID, a.InterfaceName),
				Namespace:       p.Namespace,
				OwnerReferences: owner,
				Labels:          map[string]string{model.ClaimLabel: string(claim.UID)},
			},
			Spec: spec,
		}
		var existing api.PodAttachment
		if err := c.Get(ctx, client.ObjectKeyFromObject(obj), &existing); kerrors.IsNotFound(err) {
			if err = c.Create(ctx, obj); err != nil {
				return err
			}
		} else if err != nil {
			return err
		} else if existing.DeletionTimestamp != nil || !metav1.IsControlledBy(&existing, p) || !reflect.DeepEqual(existing.Spec, spec) || existing.Labels[model.ClaimLabel] != spec.ClaimUID {
			return fmt.Errorf("attachment conflict: %s", obj.Name)
		}
	}
	if admission.HasGate(p) {
		old := p.DeepCopy()
		p.Spec.SchedulingGates = slices.DeleteFunc(p.Spec.SchedulingGates, func(g core.PodSchedulingGate) bool { return g.Name == model.Gate })
		return c.Patch(ctx, p, client.MergeFromWithOptions(old, client.MergeFromWithOptimisticLock{}))
	}
	return nil
}

func (c *Controller) publish(ctx context.Context) error {
	var pods core.PodList
	if err := c.List(ctx, &pods); err != nil {
		return err
	}
	requested := map[string][]string{}
	demand := map[string]int{}
	pending := map[string]bool{}
	for _, p := range pods.Items {
		data := p.Annotations[model.IntentKey]
		if data == "" || p.Spec.HostNetwork {
			continue
		}
		var in model.Intent
		if err := json.Unmarshal([]byte(data), &in); err != nil {
			continue
		}
		for _, a := range in.Interfaces {
			if p.Spec.NodeName == "" && p.DeletionTimestamp == nil {
				pending[a.SubnetUID] = true
			}
			demand[a.SubnetUID] += 1
			if len(a.AddressRequests) == 0 && a.MAC != "" {
				requested[a.SubnetUID] = append(requested[a.SubnetUID], a.MAC)
			}
			for _, q := range a.AddressRequests {
				demand[a.SubnetUID] += int(q.Count)
				if q.Mode == api.AddressRequestStatic {
					requested[a.SubnetUID] = append(requested[a.SubnetUID], q.Address)
				}
			}
		}
		if p.DeletionTimestamp == nil && admission.HasGate(&p) {
			if err := c.claim(ctx, &p, in); err != nil {
				log.FromContext(ctx).Error(err, "reconcile network claim", "pod", p.Name)
			}
		}
	}
	// A lower demand window must not retire an allocated device. Recover
	// active addresses from the durable attachment even after leader changes.
	var attachments api.PodAttachmentList
	if err := c.List(ctx, &attachments); err != nil {
		return err
	}
	autoMAC := map[string]bool{}
	for _, pa := range attachments.Items {
		if pa.Status.Phase != api.PhasePrepared && pa.Status.Phase != api.PhaseBound {
			continue
		}
		uid := pa.Spec.SubnetUID
		for _, addr := range pa.Status.Addresses {
			requested[uid] = append(requested[uid], addr.Address)
		}
		if pa.Spec.AddressMode == api.AddressModeMACOnly && pa.Spec.MAC == "" && pa.Status.MAC != "" {
			requested[uid] = append(requested[uid], pa.Status.MAC)
			autoMAC[uid+"/"+pa.Status.MAC] = true
		}
	}
	var existing dra.ResourceSliceList
	if err := c.List(ctx, &existing); err != nil {
		return err
	}
	var claims dra.ResourceClaimList
	if err := c.List(ctx, &claims); err != nil {
		return err
	}
	// A leader can publish before nodes have reported readiness. Keep just the
	// allocated devices in such pools, without admitting them for Prepare.
	pools, candidates := retainAllocations(existing.Items, claims.Items, pending, autoMAC)
	for uid, addresses := range requested {
		slices.Sort(addresses)
		requested[uid] = slices.Compact(addresses)
	}
	var nodes core.NodeList
	if err := c.List(ctx, &nodes); err != nil {
		return err
	}
	// Nodes report independently. A stale node must not overwrite a shared
	// L2 pool or reintroduce addresses excluded by a newer subnet generation.
	var subnets api.SubnetList
	if err := c.List(ctx, &subnets); err != nil {
		return err
	}
	generations := make(map[string]int64, len(subnets.Items))
	for _, subnet := range subnets.Items {
		if subnet.DeletionTimestamp == nil {
			generations[string(subnet.UID)] = subnet.Generation
		}
	}
	published := map[string]bool{}
	slots := map[string]ipam.Slot{}
	for _, n := range nodes.Items {
		original := n.DeepCopy()
		if n.Labels == nil {
			n.Labels = map[string]string{}
		}
		for k := range n.Labels {
			if strings.HasPrefix(k, model.ReadyLabelPrefix) {
				delete(n.Labels, k)
			}
		}
		st := c.states[n.Name]
		if n.DeletionTimestamp == nil && n.Labels[model.RuntimeLabel] == model.WorkerRuntime && st != nil && st.plan.Host.UID == string(n.UID) && st.ready && time.Since(st.seen) < model.NodeReadinessTTL {
			for _, s := range st.plan.Segments {
				generation, active := generations[s.UID]
				if s.Transit || !active || s.SubnetGeneration != generation {
					continue
				}
				n.Labels[ipam.ReadyKey(s.UID)] = ipam.ReadyValue
				pool := ipam.PoolName(s)
				if published[pool] {
					continue
				}
				published[pool] = true
				delete(pools, pool)
				window := max(c.Window, 1)
				size := window * (1 + demand[s.UID]/window)
				addresses := slices.Concat(requested[s.UID], candidates[pool])
				devices, err := ipam.Slots(s, addresses, size)
				if err != nil {
					return err
				}
				for i := range devices {
					d := &devices[i]
					if d.Family == api.FamilyMAC && autoMAC[s.UID+"/"+d.Address] {
						d.Auto = true
					}
					slots[d.Key()] = *d
				}
				if len(devices) > 0 {
					pools[devices[0].Pool] = devices
				}
			}
		}
		if !maps.Equal(original.Labels, n.Labels) {
			if err := c.Patch(ctx, &n, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})); err != nil {
				return err
			}
		}
	}
	if err := c.slices(ctx, pools, existing.Items); err != nil {
		return err
	}
	c.slots = slots
	return nil
}

func managedSlice(s *dra.ResourceSlice) bool {
	return s.Spec.Driver == model.Driver && s.Labels[model.PoolLabel] == s.Spec.Pool.Name
}

func retainAllocations(existing []dra.ResourceSlice, claims []dra.ResourceClaim, pending, autoMAC map[string]bool) (map[string][]ipam.Slot, map[string][]string) {
	allocated := map[string]bool{}
	for _, claim := range claims {
		if claim.Status.Allocation == nil {
			continue
		}
		for _, result := range claim.Status.Allocation.Devices.Results {
			if result.Driver == model.Driver {
				allocated[result.Pool+"/"+result.Device] = true
			}
		}
	}
	pools := map[string][]ipam.Slot{}
	candidates := map[string][]string{}
	for i := range existing {
		s := &existing[i]
		if !managedSlice(s) {
			continue
		}
		for _, device := range s.Spec.Devices {
			key := s.Spec.Pool.Name + "/" + device.Name
			// The scheduler can commit a pending Pod after the claim list
			// snapshot. Keep the old candidate set until the Pod binds.
			if !allocated[key] && !pending[ptr.Deref(device.Attributes[ipam.AttrSubnet].StringValue, "")] {
				continue
			}
			v, ok := ipam.PublishedSlot(s, device)
			if !ok {
				continue
			}
			if allocated[key] {
				pools[v.Pool] = append(pools[v.Pool], v)
				delete(allocated, key)
			}
			candidates[v.Pool] = append(candidates[v.Pool], v.Address)
			if v.Family == api.FamilyMAC && v.Auto {
				autoMAC[v.SubnetUID+"/"+v.Address] = true
			}
		}
	}
	return pools, candidates
}

func (c *Controller) slices(ctx context.Context, pools map[string][]ipam.Slot, existing []dra.ResourceSlice) error {
	old := map[string]dra.ResourceSlice{}
	generations := map[string]int64{}
	for _, s := range existing {
		if !managedSlice(&s) {
			continue
		}
		old[s.Name] = s
		generations[s.Spec.Pool.Name] = max(generations[s.Spec.Pool.Name], s.Spec.Pool.Generation)
	}
	for name, slots := range pools {
		// Keep the same layout when a device moves from the dynamic window
		// to a retained allocation.
		slices.SortFunc(slots, func(a, b ipam.Slot) int {
			return strings.Compare(a.Device, b.Device)
		})
		gen := generations[name]
		desired := ipam.Slices(slots, gen)
		changed := slices.ContainsFunc(desired, func(s dra.ResourceSlice) bool { return !reflect.DeepEqual(old[s.Name].Spec, s.Spec) })
		if !changed {
			for _, s := range desired {
				delete(old, s.Name)
			}
			continue
		}
		// Stage all new chunks before deleting the previous generation.
		// Overwriting in place could erase an allocated device that moves to
		// a later chunk if the leader crashes in the middle of publication.
		for _, s := range ipam.Slices(slots, gen+1) {
			if err := c.Create(ctx, &s); err != nil {
				return err
			}
		}
	}
	for _, s := range old {
		uid := s.UID
		if err := client.IgnoreNotFound(c.Delete(ctx, &s, client.Preconditions{UID: &uid})); err != nil {
			return err
		}
	}
	return nil
}
