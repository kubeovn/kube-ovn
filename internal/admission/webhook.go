package admission

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"reflect"
	"regexp"
	"slices"

	admissionv1 "k8s.io/api/admission/v1"
	auth "k8s.io/api/authorization/v1"
	core "k8s.io/api/core/v1"
	dra "k8s.io/api/resource/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	wh "sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/ipam"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
	"github.com/kubeovn/kube-ovn/v2/internal/routing"
)

type Handler struct {
	Reader              client.Reader
	Writer              client.Writer
	Mutate              bool
	Controller, Backend string
}

func (h Handler) Handle(ctx context.Context, r wh.Request) wh.Response {
	if r.Kind.Kind != model.PodKind {
		if err := h.validate(ctx, r); err != nil {
			return wh.Denied(err.Error())
		}
		return wh.Allowed("")
	}
	var pod core.Pod
	if err := json.Unmarshal(r.Object.Raw, &pod); err != nil {
		return wh.Errored(http.StatusBadRequest, err)
	}
	if pod.Spec.HostNetwork {
		for _, c := range pod.Spec.ResourceClaims {
			if c.ResourceClaimName != nil && privateName.MatchString(*c.ResourceClaimName) {
				return wh.Denied("host network pods cannot consume network claims")
			}
		}
		return wh.Allowed("")
	}
	if r.Operation == admissionv1.Update {
		var old core.Pod
		if err := json.Unmarshal(r.OldObject.Raw, &old); err != nil {
			return wh.Denied(err.Error())
		}
		if old.Annotations[model.IntentKey] != pod.Annotations[model.IntentKey] || !reflect.DeepEqual(old.Spec.ResourceClaims, pod.Spec.ResourceClaims) {
			return wh.Denied("immutable network intent")
		}
		if HasGate(&old) && !HasGate(&pod) && r.UserInfo.Username != h.Controller {
			return wh.Denied("only the controller can release this gate")
		}
		return wh.Allowed("")
	}
	if pod.Spec.NodeName != "" {
		return wh.Denied("direct node assignment bypasses network allocation")
	}
	pod.Namespace = r.Namespace
	nics, err := Resolve(ctx, h.Reader, &pod)
	if err != nil {
		return wh.Denied(err.Error())
	}
	for _, a := range nics {
		if a.MAC != "" || slices.ContainsFunc(a.AddressRequests, func(q api.AddressRequest) bool { return q.Mode == api.AddressRequestStatic }) {
			if err := h.authorize(ctx, r, a.SubnetRef); err != nil {
				return wh.Denied(err.Error())
			}
		}
	}
	if data, ok := pod.Annotations[model.IntentKey]; ok {
		var old model.Intent
		if json.Unmarshal([]byte(data), &old) != nil || !reflect.DeepEqual(old.Interfaces, nics) || !HasGate(&pod) || !references(&pod, old.ClaimName) {
			return wh.Denied("invalid frozen network intent")
		}
		return wh.Allowed("")
	}
	if !h.Mutate {
		return wh.Denied("missing network admission")
	}
	if HasGate(&pod) || slices.ContainsFunc(pod.Spec.ResourceClaims, func(c core.PodResourceClaim) bool { return c.Name == model.Claim }) {
		return wh.Denied("reserved gate or claim name")
	}
	intent := model.Intent{ClaimName: claimPrefix + model.ID(r.UID), Interfaces: nics}
	data, err := json.Marshal(intent)
	if err != nil {
		return wh.Denied(err.Error())
	}
	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	pod.Annotations[model.IntentKey] = string(data)
	pod.Spec.SchedulingGates = append(pod.Spec.SchedulingGates, core.PodSchedulingGate{Name: model.Gate})
	pod.Spec.ResourceClaims = append(pod.Spec.ResourceClaims, core.PodResourceClaim{Name: model.Claim, ResourceClaimName: &intent.ClaimName})
	for i := range pod.Spec.Containers {
		res := &pod.Spec.Containers[i].Resources
		res.Claims = append(res.Claims, core.ResourceClaim{Name: model.Claim})
	}
	raw, err := json.Marshal(pod)
	if err != nil {
		return wh.Denied(err.Error())
	}
	return wh.PatchResponseFromRaw(r.Object.Raw, raw)
}

const (
	claimPrefix       = "net-"
	deviceClassKind   = "DeviceClass"
	resourceClaimKind = "ResourceClaim"
	claimTemplateKind = "ResourceClaimTemplate"
)

var privateName = regexp.MustCompile(fmt.Sprintf("^%s[a-f0-9]{%d}$", claimPrefix, model.IDLength))

func references(p *core.Pod, name string) bool {
	if !privateName.MatchString(name) {
		return false
	}
	found := false
	for _, c := range p.Spec.ResourceClaims {
		if c.Name == model.Claim {
			if found || c.ResourceClaimName == nil || *c.ResourceClaimName != name {
				return false
			}
			found = true
		} else if c.ResourceClaimName != nil && privateName.MatchString(*c.ResourceClaimName) {
			return false
		}
	}
	for _, container := range p.Spec.Containers {
		if !slices.Contains(container.Resources.Claims, core.ResourceClaim{Name: model.Claim}) {
			return false
		}
	}
	return found
}

func HasGate(p *core.Pod) bool {
	return slices.ContainsFunc(p.Spec.SchedulingGates, func(g core.PodSchedulingGate) bool { return g.Name == model.Gate })
}

func (h Handler) authorize(ctx context.Context, r wh.Request, sub string) error {
	extra := make(map[string]auth.ExtraValue, len(r.UserInfo.Extra))
	for key, values := range r.UserInfo.Extra {
		extra[key] = auth.ExtraValue(values)
	}
	check := &auth.SubjectAccessReview{Spec: auth.SubjectAccessReviewSpec{
		User: r.UserInfo.Username, Groups: r.UserInfo.Groups, UID: r.UserInfo.UID, Extra: extra,
		ResourceAttributes: &auth.ResourceAttributes{Verb: "use", Group: api.GroupName, Resource: "subnets", Name: sub},
	}}
	if err := h.Writer.Create(ctx, check); err != nil {
		return err
	}
	if !check.Status.Allowed {
		return fmt.Errorf("static address requires use on subnet %s", sub)
	}
	return nil
}

func (h Handler) validate(ctx context.Context, r wh.Request) error {
	switch r.Kind.Kind {
	case deviceClassKind:
		var obj dra.DeviceClass
		if err := json.Unmarshal(r.Object.Raw, &obj); err != nil {
			return err
		}
		if obj.Name == model.Class && r.Operation == admissionv1.Update {
			var old dra.DeviceClass
			if err := json.Unmarshal(r.OldObject.Raw, &old); err != nil {
				return err
			}
			if !reflect.DeepEqual(old.Spec, obj.Spec) {
				return errors.New("network DeviceClass is immutable")
			}
		}
	case resourceClaimKind, claimTemplateKind:
		if r.UserInfo.Username == h.Controller {
			return nil
		}
		var claim dra.ResourceClaim
		var template dra.ResourceClaimTemplate
		if r.Kind.Kind == resourceClaimKind {
			if err := json.Unmarshal(r.Object.Raw, &claim); err != nil {
				return err
			}
			// The scheduler adds its allocation finalizer via the main resource.
			if r.Operation == admissionv1.Update {
				var old dra.ResourceClaim
				if err := json.Unmarshal(r.OldObject.Raw, &old); err != nil {
					return err
				}
				if reflect.DeepEqual(old.Spec, claim.Spec) && reflect.DeepEqual(old.OwnerReferences, claim.OwnerReferences) {
					return nil
				}
			}
		} else {
			if err := json.Unmarshal(r.Object.Raw, &template); err != nil {
				return err
			}
			claim.Spec = template.Spec.Spec
		}
		for _, q := range claim.Spec.Devices.Requests {
			if q.Exactly != nil && q.Exactly.DeviceClassName == model.Class {
				return errors.New("private network claim requires controller identity")
			}
			for _, x := range q.FirstAvailable {
				if x.DeviceClassName == model.Class {
					return errors.New("private network claim requires controller identity")
				}
			}
		}
	case api.KindSubnet:
		var s api.Subnet
		if err := json.Unmarshal(r.Object.Raw, &s); err != nil {
			return err
		}
		if _, err := ipam.New(s.Spec); err != nil {
			return err
		}
		return routing.ValidateRouteTargets(s.Spec.ImportRTs, s.Spec.ExportRTs)
	case api.KindFabricProfile:
		var profile api.FabricProfile
		if err := json.Unmarshal(r.Object.Raw, &profile); err != nil {
			return err
		}
		for _, override := range profile.Spec.Overrides {
			if err := h.validatePeers(override.Peers); err != nil {
				return fmt.Errorf("node %s: %w", override.NodeName, err)
			}
		}
		return h.validatePeers(profile.Spec.Peers)
	case api.KindNetwork:
		var network api.Network
		if err := json.Unmarshal(r.Object.Raw, &network); err != nil {
			return err
		}
		for _, profile := range network.Spec.RouteProfiles {
			for _, node := range profile.Nodes {
				if err := h.validatePeers(node.Peers); err != nil {
					return fmt.Errorf("profile %s node %s: %w", profile.Name, node.Node, err)
				}
			}
		}
		for _, transport := range network.Spec.Transports {
			if tr := transport.Transit; tr != nil {
				if err := routing.ValidateRouteTargets(tr.ImportRTs, tr.ExportRTs); err != nil {
					return fmt.Errorf("transport %s: %w", transport.Name, err)
				}
			}
		}
		if boundary := network.Spec.Boundary; boundary != nil {
			return routing.ValidateRouteTargets(boundary.ImportRTs, boundary.ExportRTs)
		}
	case api.KindEgressPolicy:
		var policy api.EgressPolicy
		if err := json.Unmarshal(r.Object.Raw, &policy); err != nil {
			return err
		}
		if u := policy.Spec.Uplink; u != nil {
			if err := validateUplink(u.CIDR, u.NextHop, policy.Spec.SNAT.Pool); err != nil {
				return err
			}
			if u.SecondaryCIDR != "" {
				return validateUplink(u.SecondaryCIDR, u.SecondaryNextHop, policy.Spec.SNAT.SecondaryPool)
			}
		}
	}
	return nil
}

func (h Handler) validatePeers(peers []api.Peer) error {
	for _, p := range peers {
		if r := p.AuthSecretRef; r != nil {
			if err := routing.ValidatePeerSecret(r.Namespace, r.Name, r.Key); err != nil {
				return fmt.Errorf("peer %s: %w", p.Address, err)
			}
		}
		if h.Backend == routing.BackendFRRK8s && p.RemotePort > routing.FRRMaxPeerPort {
			return fmt.Errorf("peer %s: FRR-K8s neighbor port exceeds %d", p.Address, routing.FRRMaxPeerPort)
		}
		if h.Backend == routing.BackendGoBGP && p.BfdProfile != "" {
			return fmt.Errorf("peer %s: GoBGP has no BFD profile provider", p.Address)
		}
		if err := routing.ValidatePrefixFilters(p.ImportPrefixes, p.ExportPrefixes); err != nil {
			return fmt.Errorf("peer %s: %w", p.Address, err)
		}
		if err := routing.ValidateRouteTargets(p.ImportRTs, p.ExportRTs); err != nil {
			return fmt.Errorf("peer %s: %w", p.Address, err)
		}
	}
	return nil
}

func validateUplink(cidr, hop, pool string) error {
	prefix, err := netip.ParsePrefix(cidr)
	if err != nil {
		return err
	}
	link := ipam.RangeOf(prefix)
	next, err := netip.ParseAddr(hop)
	if err != nil || !prefix.Contains(next) || next == link.First || next.Is4() && next == link.Last {
		return fmt.Errorf("unusable next hop %q for uplink %s", hop, cidr)
	}
	if pool == "" {
		return nil
	}
	addresses, err := ipam.Parse(pool)
	if err != nil {
		return fmt.Errorf("invalid SNAT pool %q: %w", pool, err)
	}
	// Routed pools may be outside the uplink prefix.
	if addresses.First.Is4() != next.Is4() || addresses.Contains(next) ||
		addresses.Contains(link.First) || next.Is4() && addresses.Contains(link.Last) {
		return fmt.Errorf("SNAT pool %q conflicts with uplink %s via %s", pool, cidr, hop)
	}
	return nil
}
