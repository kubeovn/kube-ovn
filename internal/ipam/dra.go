package ipam

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	core "k8s.io/api/core/v1"
	dra "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
	"github.com/kubeovn/kube-ovn/v2/internal/routing"
)

const (
	ReadyValue   = "true"
	poolPrefix   = "net-"
	DevicePrefix = "d-"
	slotIP       = "ip"
	slotMAC      = "mac"

	attrSlot            = "slot"
	AttrSubnet          = "subnet"
	attrFamily          = "family"
	attrAddress         = "address"
	attrAuto            = "auto"
	attrPrimaryEligible = "primaryEligible"
)

func ReadyKey(uid string) string { return model.ReadyLabelPrefix + model.ID(uid) }

// PublishedSlot recovers a device before its first Prepare. Claims contain
// opaque pool and device names, so validate both against the slice attributes.
func PublishedSlot(s *dra.ResourceSlice, d dra.Device) (Slot, bool) {
	a := d.Attributes
	v := Slot{
		Pool: s.Spec.Pool.Name, Device: d.Name, Node: ptr.Deref(s.Spec.NodeName, ""),
		SubnetUID:       ptr.Deref(a[AttrSubnet].StringValue, ""),
		Family:          ptr.Deref(a[attrFamily].StringValue, ""),
		Address:         ptr.Deref(a[attrAddress].StringValue, ""),
		Auto:            ptr.Deref(a[attrAuto].BoolValue, false),
		PrimaryEligible: ptr.Deref(a[attrPrimaryEligible].BoolValue, false),
	}
	if v.SubnetUID == "" || v.Pool != poolPrefix+model.ID(v.SubnetUID, v.Node) || v.Device != DevicePrefix+model.ID(v.Address) {
		return Slot{}, false
	}
	if v.Family == api.FamilyMAC {
		mac, err := net.ParseMAC(v.Address)
		return v, err == nil && routing.ValidUnicastMAC(mac) && mac.String() == v.Address
	}
	ip, err := netip.ParseAddr(v.Address)
	return v, err == nil && ip.String() == v.Address && model.Family(ip) == v.Family
}

func Slices(slots []Slot, generation int64) []dra.ResourceSlice {
	count := int64((len(slots) + dra.ResourceSliceMaxDevices - 1) / dra.ResourceSliceMaxDevices)
	var out []dra.ResourceSlice
	for chunk := range slices.Chunk(slots, dra.ResourceSliceMaxDevices) {
		first := chunk[0]
		s := dra.ResourceSlice{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("%s-%d-%d", first.Pool, generation, len(out)), Labels: map[string]string{model.PoolLabel: first.Pool}},
			Spec:       dra.ResourceSliceSpec{Driver: model.Driver, Pool: dra.ResourcePool{Name: first.Pool, Generation: generation, ResourceSliceCount: count}},
		}
		if first.Node != "" {
			s.Spec.NodeName = ptr.To(first.Node)
		} else {
			s.Spec.NodeSelector = &core.NodeSelector{NodeSelectorTerms: []core.NodeSelectorTerm{{MatchExpressions: []core.NodeSelectorRequirement{{
				Key:      ReadyKey(first.SubnetUID),
				Operator: core.NodeSelectorOpIn,
				Values: []string{
					ReadyValue,
				},
			}}}}}
		}
		for _, v := range chunk {
			kind := slotIP
			if v.Family == api.FamilyMAC {
				kind = slotMAC
			}
			s.Spec.Devices = append(s.Spec.Devices, dra.Device{Name: v.Device, Attributes: map[dra.QualifiedName]dra.DeviceAttribute{
				attrSlot:            {StringValue: &kind},
				attrFamily:          {StringValue: &v.Family},
				attrAddress:         {StringValue: &v.Address},
				AttrSubnet:          {StringValue: &v.SubnetUID},
				attrPrimaryEligible: {BoolValue: &v.PrimaryEligible},
				attrAuto:            {BoolValue: &v.Auto},
			}})
		}
		out = append(out, s)
	}
	return out
}

type Request struct {
	Name      string
	Interface int
	Address   api.AddressRequest
}

func Requests(intent model.Intent) []Request {
	var result []Request
	for i, a := range intent.Interfaces {
		addresses := a.AddressRequests
		if len(addresses) == 0 {
			addresses = []api.AddressRequest{{Address: a.MAC, Family: api.FamilyMAC, Count: 1}}
		}
		for j, v := range addresses {
			result = append(result, Request{fmt.Sprintf("nic-%d-%d", i, j), i, v})
		}
	}
	return result
}

func ClaimSpec(intent model.Intent) dra.ResourceClaimSpec {
	var spec dra.ResourceClaimSpec
	const attrs = `device.attributes["` + model.Driver + `"].`
	for _, req := range Requests(intent) {
		nic := intent.Interfaces[req.Interface]
		kind := slotIP
		if req.Address.Family == api.FamilyMAC {
			kind = slotMAC
		}
		tests := []string{
			attrs + AttrSubnet + " == " + strconv.Quote(nic.SubnetUID),
			attrs + attrSlot + " == " + strconv.Quote(kind),
			attrs + attrFamily + " == " + strconv.Quote(req.Address.Family),
		}
		if nic.Primary {
			tests = append(tests, "has("+attrs+attrPrimaryEligible+")", attrs+attrPrimaryEligible+" == true")
		}
		if req.Address.Address == "" {
			tests = append(tests, attrs+attrAuto+" == true")
		} else {
			tests = append(tests, attrs+attrAddress+" == "+strconv.Quote(req.Address.Address))
		}
		spec.Devices.Requests = append(spec.Devices.Requests, dra.DeviceRequest{Name: req.Name, Exactly: &dra.ExactDeviceRequest{
			DeviceClassName: model.Class, AllocationMode: dra.DeviceAllocationModeExactCount, Count: max(req.Address.Count, 1),
			Selectors: []dra.DeviceSelector{{CEL: &dra.CELDeviceSelector{Expression: strings.Join(tests, " && ")}}},
		}})
	}
	return spec
}

type Allocation struct {
	Request Request
	Slot    Slot
}

func Verify(claim *dra.ResourceClaim, pod *core.Pod, intent model.Intent, slots map[string]Slot) ([]Allocation, error) {
	owner := metav1.GetControllerOf(claim)
	if owner == nil || owner.UID != pod.UID || claim.Name != intent.ClaimName || claim.Namespace != pod.Namespace || claim.Status.Allocation == nil || claim.DeletionTimestamp != nil || pod.DeletionTimestamp != nil {
		return nil, errors.New("claim is not active for this pod")
	}
	if len(claim.Status.ReservedFor) != 1 {
		return nil, errors.New("private reservation required")
	}
	ref := claim.Status.ReservedFor[0]
	if ref.Resource != "pods" || ref.APIGroup != "" || ref.UID != pod.UID || ref.Name != pod.Name {
		return nil, errors.New("wrong consumer")
	}
	seen := map[string]bool{}
	var out []Allocation
	for _, r := range Requests(intent) {
		nic := intent.Interfaces[r.Interface]
		count := int64(0)
		for _, dev := range claim.Status.Allocation.Devices.Results {
			if dev.Request != r.Name {
				continue
			}
			key := dev.Pool + "/" + dev.Device
			s, ok := slots[key]
			if !ok || seen[key] || dev.Driver != model.Driver || dev.ShareID != nil || ptr.Deref(dev.AdminAccess, false) || s.Node != "" && s.Node != pod.Spec.NodeName || s.SubnetUID != nic.SubnetUID || s.Family != r.Address.Family || nic.Primary && !s.PrimaryEligible {
				return nil, fmt.Errorf("invalid device %s", key)
			}
			if r.Address.Address == "" && !s.Auto || r.Address.Address != "" && s.Address != r.Address.Address {
				return nil, fmt.Errorf("unexpected address %s", s.Address)
			}
			seen[key] = true
			out = append(out, Allocation{r, s})
			count++
		}
		if count != max(r.Address.Count, 1) {
			return nil, fmt.Errorf("incomplete request %s", r.Name)
		}
	}
	if len(out) != len(claim.Status.Allocation.Devices.Results) {
		return nil, errors.New("unexpected extra device")
	}
	return out, nil
}
