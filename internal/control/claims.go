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

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/admission"
	"github.com/kubeovn/kube-ovn/v2/internal/ipam"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
	core "k8s.io/api/core/v1"
	dra "k8s.io/api/resource/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

func attachmentName(uid, name string) string { return "pa-" + model.ID(uid, name) }
func (c *Controller) claim(ctx context.Context, p *core.Pod, in model.Intent) error {
	owner := []metav1.OwnerReference{*metav1.NewControllerRef(p, core.SchemeGroupVersion.WithKind("Pod"))}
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
		if !metav1.IsControlledBy(&current, p) || !reflect.DeepEqual(claim.Spec, current.Spec) {
			return fmt.Errorf("claim conflict: %s", key)
		}
		claim = &current
	}
	for _, a := range in.Interfaces {
		mode := "Managed"
		if len(a.AddressRequests) == 0 {
			mode = "MACOnly"
		}
		spec := api.PodAttachmentSpec{PodUID: string(p.UID), ClaimUID: string(claim.UID), Primary: a.Primary, NetworkUID: a.NetworkUID, SubnetUID: a.SubnetUID, InterfaceName: a.InterfaceName, AddressMode: mode, MAC: a.MAC, AddressRequests: a.AddressRequests}
		obj := &api.PodAttachment{ObjectMeta: metav1.ObjectMeta{Name: attachmentName(spec.PodUID, a.InterfaceName), Namespace: p.Namespace, OwnerReferences: owner, Labels: map[string]string{model.Key + "claim": string(claim.UID)}}, Spec: spec}
		var existing api.PodAttachment
		if err := c.Get(ctx, client.ObjectKeyFromObject(obj), &existing); kerrors.IsNotFound(err) {
			if err = c.Create(ctx, obj); err != nil {
				return err
			}
		} else if err != nil {
			return err
		} else if existing.Spec.ClaimUID != spec.ClaimUID || existing.Spec.PodUID != spec.PodUID || existing.Spec.SubnetUID != spec.SubnetUID {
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
			if len(a.AddressRequests) == 0 && a.MAC != "" {
				requested[a.SubnetUID] = append(requested[a.SubnetUID], a.MAC)
			}
			for _, q := range a.AddressRequests {
				if q.Mode == "Static" {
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
	var nodes core.NodeList
	if err := c.List(ctx, &nodes); err != nil {
		return err
	}
	pools := map[string][]ipam.Slot{}
	slots := map[string]ipam.Slot{}
	for _, n := range nodes.Items {
		original := n.DeepCopy()
		if n.Labels == nil {
			n.Labels = map[string]string{}
		}
		for k := range n.Labels {
			if strings.HasPrefix(k, model.Key+"ready-") {
				delete(n.Labels, k)
			}
		}
		st := c.states[n.Name]
		if st != nil && st.plan.Host.UID == string(n.UID) && st.ready && time.Since(st.seen) < 30*time.Second {
			for _, s := range st.plan.Segments {
				if s.Transit {
					continue
				}
				n.Labels[ipam.ReadyKey(s.UID)] = "true"
				addresses := requested[s.UID]
				slices.Sort(addresses)
				devices, err := ipam.Slots(s, addresses, c.Window)
				if err != nil {
					return err
				}
				for _, d := range devices {
					slots[d.Key()] = d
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
	if err := c.slices(ctx, pools); err != nil {
		return err
	}
	c.slots = slots
	return nil
}
func (c *Controller) slices(ctx context.Context, pools map[string][]ipam.Slot) error {
	var existing dra.ResourceSliceList
	if err := c.List(ctx, &existing); err != nil {
		return err
	}
	old := map[string]dra.ResourceSlice{}
	generations := map[string]int64{}
	for _, s := range existing.Items {
		if s.Spec.Driver != model.Driver || s.Labels[model.Key+"pool"] != s.Spec.Pool.Name {
			continue
		}
		old[s.Name] = s
		generations[s.Spec.Pool.Name] = max(generations[s.Spec.Pool.Name], s.Spec.Pool.Generation)
	}
	for name, slots := range pools {
		gen := generations[name]
		desired := ipam.Slices(slots, gen)
		changed := slices.ContainsFunc(desired, func(s dra.ResourceSlice) bool { return !reflect.DeepEqual(old[s.Name].Spec, s.Spec) })
		for _, s := range desired {
			current, found := old[s.Name]
			delete(old, s.Name)
			if !changed {
				continue
			}
			s.Spec.Pool.Generation++
			if found {
				current.Spec = s.Spec
				if err := c.Update(ctx, &current); err != nil {
					return err
				}
			} else if err := c.Create(ctx, &s); err != nil {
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
