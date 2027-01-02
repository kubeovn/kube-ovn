package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"time"

	core "k8s.io/api/core/v1"
	dra "k8s.io/api/resource/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/ipam"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
)

const (
	attachmentPrefix = "pa-"
	ipLeasePrefix    = "ip-"
	macLeasePrefix   = "mac-"
	primaryIPPrefix  = "primary-"
	primaryIPPurpose = "primary-interface"
)

func (c *Controller) prepare(ctx context.Context, node string, req model.Prepare) (model.Pod, error) {
	var out model.Pod
	st := c.states[node]
	if st == nil || !st.ready || time.Since(st.seen) > model.NodeReadinessTTL {
		return out, errors.New("node is not ready")
	}
	var claim dra.ResourceClaim
	if err := c.Get(ctx, client.ObjectKey{Namespace: req.Namespace, Name: req.Claim}, &claim); err != nil {
		return out, err
	}
	owner := metav1.GetControllerOf(&claim)
	if string(claim.UID) != req.UID || owner == nil || owner.Kind != model.PodKind {
		return out, errors.New("invalid claim owner")
	}
	var pod core.Pod
	if err := c.Get(ctx, client.ObjectKey{Namespace: req.Namespace, Name: owner.Name}, &pod); err != nil {
		return out, err
	}
	if pod.Spec.NodeName != node {
		return out, errors.New("wrong node")
	}
	var intent model.Intent
	if err := json.Unmarshal([]byte(pod.Annotations[model.IntentKey]), &intent); err != nil {
		return out, err
	}
	allocs, err := ipam.Verify(&claim, &pod, intent, c.slots)
	if err != nil {
		return out, err
	}
	out = model.Pod{Namespace: pod.Namespace, Name: pod.Name, UID: string(pod.UID), ClaimUID: req.UID}
	var attachments []*api.PodAttachment
	// Primary requests must precede additional IPs in the CNI result.
	ordered := slices.Clone(allocs)
	slices.SortStableFunc(ordered, func(a, b ipam.Allocation) int {
		if a.Request.Address.Primary == b.Request.Address.Primary {
			return 0
		}
		if a.Request.Address.Primary {
			return -1
		}
		return 1
	})
	seen := map[netip.Prefix]string{}
	for i, a := range intent.Interfaces {
		pos := slices.IndexFunc(st.plan.Segments, func(s model.Segment) bool { return s.UID == a.SubnetUID && s.NetworkUID == a.NetworkUID })
		if pos < 0 {
			return out, fmt.Errorf("subnet %s not present on node", a.SubnetRef)
		}
		seg := st.plan.Segments[pos]
		var subnet api.Subnet
		if err := c.Get(ctx, client.ObjectKey{Name: seg.Name}, &subnet); err != nil {
			return out, err
		}
		if subnet.DeletionTimestamp != nil || string(subnet.UID) != seg.UID || subnet.Generation != seg.SubnetGeneration {
			return out, fmt.Errorf("stale subnet plan for %s", seg.Name)
		}
		pa := &api.PodAttachment{}
		if err := c.Get(ctx, client.ObjectKey{Namespace: pod.Namespace, Name: attachmentName(out.UID, a.InterfaceName)}, pa); err != nil {
			return out, err
		}
		if !reflect.DeepEqual(pa.Spec, attachmentSpec(out.UID, req.UID, a)) || pa.Labels[model.ClaimLabel] != req.UID || pa.DeletionTimestamp != nil || !metav1.IsControlledBy(pa, &pod) {
			return out, errors.New("stale attachment")
		}
		if pa.Status.NodeUID != "" && pa.Status.NodeUID != st.plan.Host.UID {
			return out, errors.New("attachment belongs to a different node")
		}
		if seg.Transit || (seg.Spec.AddressMode == api.AddressModeMACOnly) != (pa.Spec.AddressMode == api.AddressModeMACOnly) || a.Primary && !ipam.Eligible(seg.Spec) {
			return out, errors.New("subnet no longer eligible for attachment")
		}
		pool, err := ipam.New(seg.Spec)
		if err != nil {
			return out, err
		}
		nic := model.Port{Interface: a.InterfaceName, Switch: seg.Switch, Name: model.PodPortPrefix + model.ID(out.UID, a.InterfaceName), MTU: seg.MTU, Primary: a.Primary, MAC: a.MAC}
		for _, d := range ordered {
			if d.Request.Interface != i {
				continue
			}
			if d.Slot.Family == api.FamilyMAC {
				nic.MAC = d.Slot.Address
				continue
			}
			addr, err := netip.ParseAddr(d.Slot.Address)
			if err != nil {
				return out, err
			}
			// A ResourceSlice can outlive a subnet IPAM update.
			if !pool.Allowed(addr, d.Request.Address.Address == "") || slices.Contains(seg.Gateways, addr) || slices.Contains(seg.Hosts, addr) {
				return out, fmt.Errorf("address %s no longer available on %s", addr, seg.Name)
			}
			prefix, err := seg.Prefix(addr)
			if err != nil {
				return out, err
			}
			for p, other := range seen {
				if p.Overlaps(prefix) && other != nic.Interface {
					return out, errors.New("overlapping Pod routes")
				}
			}
			seen[prefix.Masked()] = nic.Interface
			nic.Addresses = append(nic.Addresses, prefix)
		}
		if nic.MAC == "" {
			nic.MAC = model.MAC(out.UID, nic.Interface)
		}
		if nic.MAC == seg.HostMAC || nic.MAC == seg.GatewayMAC || seg.Spec.Multicast != nil && strings.EqualFold(nic.MAC, seg.Spec.Multicast.QuerierMAC) {
			return out, fmt.Errorf("MAC %s reserved for subnet infrastructure", nic.MAC)
		}
		out.Ports = append(out.Ports, nic)
		attachments = append(attachments, pa)
	}
	// Routes may move between interfaces. Never combine a partial write
	// from a previous attempt with routes compiled from newer policies.
	if slices.ContainsFunc(attachments, func(pa *api.PodAttachment) bool {
		return pa.Status.Phase != api.PhasePrepared && pa.Status.Phase != api.PhaseBound
	}) {
		if err := c.routesForPod(ctx, &pod, st.plan, out.Ports); err != nil {
			return out, err
		}
	} else {
		for i, pa := range attachments {
			out.Ports[i].Routes = pa.Status.Routes
		}
	}
	created := []client.Object{}
	for i, pa := range attachments {
		if err := c.reservePort(ctx, st.plan, pa, out.Ports[i], i, allocs, &created); err != nil {
			for _, o := range created {
				uid := o.GetUID()
				_ = c.Delete(ctx, o, client.Preconditions{UID: &uid})
			}
			return out, err
		}
	}
	for _, pa := range attachments {
		if err := c.Status().Update(ctx, pa); err != nil {
			return out, err
		}
	}
	return out, nil
}

func (c *Controller) reservePort(ctx context.Context, plan model.Snapshot, pa *api.PodAttachment, nic model.Port, index int, allocs []ipam.Allocation, created *[]client.Object) error {
	spec := pa.Spec
	status := api.PodAttachmentStatus{
		Phase:              api.PhasePrepared,
		NodeUID:            plan.Host.UID,
		ObservedGeneration: pa.Generation,
		Epoch:              1,
		MAC:                nic.MAC,
		InterfaceName:      nic.Interface,
		MTU:                int64(nic.MTU),
		Routes:             nic.Routes,
	}
	if pa.Status.Phase == api.PhaseBound {
		status.Phase = api.PhaseBound
		status.InterfaceName = pa.Status.InterfaceName
	}
	meta := func(name string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Name: name, Labels: map[string]string{model.ClaimLabel: spec.ClaimUID, api.NodeUIDLabel: plan.Host.UID, model.PodUIDLabel: spec.PodUID}}
	}
	var first *ipam.Slot
	for _, a := range allocs {
		if a.Request.Interface != index {
			continue
		}
		slot := a.Slot
		if first == nil {
			first = &slot
		}
		if slot.Family == api.FamilyMAC {
			continue
		}
		ip, err := netip.ParseAddr(slot.Address)
		if err != nil {
			return err
		}
		lease := &api.AddressLease{ObjectMeta: meta(ipLeasePrefix + model.ID(spec.NetworkUID, slot.Address)), Spec: api.AddressLeaseSpec{
			NetworkUID: spec.NetworkUID, SubnetUID: spec.SubnetUID, PodUID: spec.PodUID, ClaimUID: spec.ClaimUID, Namespace: pa.Namespace, AttachmentUID: string(pa.UID), NodeUID: plan.Host.UID, Epoch: 1, Pool: slot.Pool, Device: slot.Device, SlotEpoch: 1, Address: slot.Address, Family: slot.Family, PrimaryInterface: nic.Primary,
		}}
		if err := acquire(ctx, c, lease, created, status.Phase); err != nil {
			return err
		}
		if nic.Primary {
			guard := &api.FabricAllocation{
				ObjectMeta: meta(primaryIPPrefix + model.ID(slot.Address)),
				Spec: api.FabricAllocationSpec{
					Domain:     api.DomainPrimaryIP,
					Key:        slot.Address,
					OwnerUID:   string(pa.UID),
					Epoch:      1,
					Purpose:    primaryIPPurpose,
					NetworkUID: spec.NetworkUID,
				},
			}
			if err := acquire(ctx, c, guard, created, api.PhaseCommitted); err != nil {
				return err
			}
		}
		entry := api.PodAttachmentStatusAddresses{Address: slot.Address, Family: slot.Family, LeaseUID: string(lease.UID), Primary: a.Request.Address.Primary}
		for _, addr := range nic.Addresses {
			if addr.Addr() == ip {
				entry.PrefixLength = int64(addr.Bits())
			}
		}
		for _, s := range plan.Segments {
			if s.Switch == nic.Switch {
				if gw := s.Gateway(slot.Family); gw.IsValid() {
					entry.Gateway = gw.String()
				}
			}
		}
		status.Addresses = append(status.Addresses, entry)
	}
	if first == nil {
		return errors.New("missing device")
	}
	mac := &api.MACLease{ObjectMeta: meta(macLeasePrefix + model.ID(spec.SubnetUID, nic.MAC)), Spec: api.MACLeaseSpec{
		NetworkUID: spec.NetworkUID, SubnetUID: spec.SubnetUID, PodUID: spec.PodUID, ClaimUID: spec.ClaimUID, Namespace: pa.Namespace, AttachmentUID: string(pa.UID), NodeUID: plan.Host.UID, Epoch: 1, Pool: first.Pool, Device: first.Device, SlotEpoch: 1, BroadcastDomainUID: spec.SubnetUID, MAC: nic.MAC,
	}}
	if err := acquire(ctx, c, mac, created, status.Phase); err != nil {
		return err
	}
	status.MACLeaseUID = string(mac.UID)
	pa.Status = status
	return nil
}

func (c *Controller) signal(ctx context.Context, node string, sig model.Signal) error {
	st := c.states[node]
	if st == nil || sig.ClaimUID == "" {
		return errors.New("unregistered node or claim")
	}
	selector := client.MatchingLabels{model.ClaimLabel: sig.ClaimUID, api.NodeUIDLabel: st.plan.Host.UID}
	if sig.Phase == api.PhaseReleased {
		if sig.Namespace == "" || sig.Claim == "" {
			return errors.New("missing release identity")
		}
		var items api.PodAttachmentList
		if err := c.List(ctx, &items, client.InNamespace(sig.Namespace), client.MatchingLabels{model.ClaimLabel: sig.ClaimUID}); err != nil {
			return err
		}
		owned := false
		for _, item := range items.Items {
			if item.Spec.ClaimUID != sig.ClaimUID || item.Status.NodeUID != st.plan.Host.UID {
				continue
			}
			owned = true
			if item.Status.Phase == api.PhaseReleased {
				continue
			}
			item.Status.Phase = api.PhaseReleased
			if err := client.IgnoreNotFound(c.Status().Update(ctx, &item)); err != nil {
				return err
			}
		}
		var claim dra.ResourceClaim
		if err := c.Get(ctx, client.ObjectKey{Namespace: sig.Namespace, Name: sig.Claim}, &claim); err != nil {
			if client.IgnoreNotFound(err) != nil {
				return err
			}
		} else if string(claim.UID) == sig.ClaimUID && owned && len(claim.Status.Devices) > 0 {
			claim.Status.Devices = nil
			if err := client.IgnoreNotFound(c.Status().Update(ctx, &claim)); err != nil {
				return err
			}
		}
		// Unprepare follows local port deletion. Labels restrict stale requests
		// to the original claim and node incarnation.
		for _, obj := range []client.Object{&api.AddressLease{}, &api.MACLease{}, &api.FabricAllocation{}} {
			if err := c.DeleteAllOf(ctx, obj, selector); err != nil {
				return err
			}
		}
		return nil
	}
	if sig.Phase != api.PhaseBound && sig.Phase != api.PhasePrepared {
		return errors.New("invalid signal phase")
	}
	var claim dra.ResourceClaim
	err := c.Get(ctx, client.ObjectKey{Namespace: sig.Namespace, Name: sig.Claim}, &claim)
	if err != nil {
		return err
	}
	if string(claim.UID) != sig.ClaimUID || claim.Status.Allocation == nil {
		return errors.New("stale claim")
	}
	var attachments api.PodAttachmentList
	if err := c.List(ctx, &attachments, client.InNamespace(sig.Namespace), client.MatchingLabels{model.ClaimLabel: sig.ClaimUID}); err != nil {
		return err
	}
	var intent model.Intent
	owner := metav1.GetControllerOf(&claim)
	if owner == nil || string(owner.UID) != sig.PodUID {
		return errors.New("wrong claim owner")
	}
	var pod core.Pod
	if err := c.Get(ctx, client.ObjectKey{Namespace: sig.Namespace, Name: owner.Name}, &pod); err != nil {
		return err
	}
	if pod.Spec.NodeName != node || pod.UID != owner.UID {
		return errors.New("stale pod")
	}
	if err := json.Unmarshal([]byte(pod.Annotations[model.IntentKey]), &intent); err != nil {
		return err
	}
	if len(attachments.Items) != len(intent.Interfaces) || len(intent.Interfaces) == 0 {
		return errors.New("incomplete attachments")
	}
	expected := make(map[string]api.PodAttachmentSpec, len(intent.Interfaces))
	for _, nic := range intent.Interfaces {
		expected[nic.InterfaceName] = attachmentSpec(sig.PodUID, sig.ClaimUID, nic)
	}
	for _, pa := range attachments.Items {
		spec, ok := expected[pa.Spec.InterfaceName]
		if !ok || !reflect.DeepEqual(pa.Spec, spec) || !metav1.IsControlledBy(&pa, &pod) || pa.Status.NodeUID != st.plan.Host.UID ||
			(pa.Status.Phase != api.PhasePrepared && pa.Status.Phase != api.PhaseBound) {
			return errors.New("wrong device owner")
		}
		delete(expected, pa.Spec.InterfaceName)
	}
	byName := map[string]api.PodAttachmentStatus{}
	for _, pa := range attachments.Items {
		actual := pa.Spec.InterfaceName
		if pa.Spec.Primary && sig.Phase == api.PhaseBound && sig.IfName != "" {
			actual = sig.IfName
		}
		if pa.Status.Phase != sig.Phase || pa.Status.InterfaceName != actual {
			pa.Status.InterfaceName = actual
			pa.Status.Phase = sig.Phase
			if err := c.Status().Update(ctx, &pa); err != nil {
				return err
			}
		}
		byName[pa.Spec.InterfaceName] = pa.Status
	}
	var ips api.AddressLeaseList
	var macs api.MACLeaseList
	if err := c.List(ctx, &ips, selector); err != nil {
		return err
	}
	if err := c.List(ctx, &macs, selector); err != nil {
		return err
	}
	for i := range ips.Items {
		if err := leasePhase(ctx, c, &ips.Items[i], sig.Phase); err != nil {
			return err
		}
	}
	for i := range macs.Items {
		if err := leasePhase(ctx, c, &macs.Items[i], sig.Phase); err != nil {
			return err
		}
	}
	var devices []dra.AllocatedDeviceStatus
	if sig.Phase == api.PhaseBound {
		requests := ipam.Requests(intent)
		for _, d := range claim.Status.Allocation.Devices.Results {
			for _, q := range requests {
				if q.Name != d.Request {
					continue
				}
				nic := byName[intent.Interfaces[q.Interface].InterfaceName]
				data := &dra.NetworkDeviceData{InterfaceName: nic.InterfaceName, HardwareAddress: nic.MAC}
				for _, addr := range nic.Addresses {
					if d.Device == ipam.DevicePrefix+model.ID(addr.Address) {
						data.IPs = append(data.IPs, fmt.Sprintf("%s/%d", addr.Address, addr.PrefixLength))
					}
				}
				devices = append(devices, dra.AllocatedDeviceStatus{Driver: model.Driver, Pool: d.Pool, Device: d.Device, NetworkData: data})
			}
		}
	}
	if reflect.DeepEqual(claim.Status.Devices, devices) {
		return nil
	}
	claim.Status.Devices = devices
	return c.Status().Update(ctx, &claim)
}

func leaseSpec(obj client.Object) any {
	switch v := obj.(type) {
	case *api.AddressLease:
		return v.Spec
	case *api.MACLease:
		return v.Spec
	case *api.FabricAllocation:
		return v.Spec
	}
	return nil
}

func acquire(ctx context.Context, c client.Client, obj client.Object, created *[]client.Object, phase string) error {
	if err := c.Create(ctx, obj); err == nil {
		*created = append(*created, obj)
	} else if !kerrors.IsAlreadyExists(err) {
		return err
	} else {
		desired := leaseSpec(obj)
		if err = c.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
			return err
		}
		if obj.GetDeletionTimestamp() != nil || desired == nil || !reflect.DeepEqual(desired, leaseSpec(obj)) {
			return fmt.Errorf("lease %s held by another owner", obj.GetName())
		}
	}
	return leasePhase(ctx, c, obj, phase)
}

func leasePhase(ctx context.Context, c client.Client, obj client.Object, phase string) error {
	var generation *int64
	var current *string
	switch v := obj.(type) {
	case *api.AddressLease:
		generation, current = &v.Status.ObservedGeneration, &v.Status.Phase
	case *api.MACLease:
		generation, current = &v.Status.ObservedGeneration, &v.Status.Phase
	case *api.NodeSubnetBlock:
		generation, current = &v.Status.ObservedGeneration, &v.Status.Phase
	case *api.FabricAllocation:
		generation, current = &v.Status.ObservedGeneration, &v.Status.Phase
	default:
		return errors.New("unexpected lease type")
	}
	if *generation == obj.GetGeneration() && *current == phase {
		return nil
	}
	*generation = obj.GetGeneration()
	*current = phase
	return c.Status().Update(ctx, obj)
}
