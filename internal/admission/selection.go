package admission

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
	apps "k8s.io/api/apps/v1"
	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	dra "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/ipam"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
	"github.com/kubeovn/kube-ovn/v2/internal/routing"
)

const (
	primaryInterface = "eth0"
	maxOwnerDepth    = 4
)

func Workload(ctx context.Context, r client.Reader, pod *core.Pod, ref *api.WorkloadRef) (bool, error) {
	if ref == nil {
		return true, nil
	}
	owner := metav1.GetControllerOf(pod)
	for i := 0; owner != nil && i < maxOwnerDepth; i++ {
		if !slices.Contains([]string{apps.SchemeGroupVersion.String(), batch.SchemeGroupVersion.String()}, owner.APIVersion) {
			return false, nil
		}
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(schema.FromAPIVersionAndKind(owner.APIVersion, owner.Kind))
		if err := r.Get(ctx, client.ObjectKey{Namespace: pod.Namespace, Name: owner.Name}, obj); err != nil {
			return false, err
		}
		if obj.GetUID() != owner.UID {
			return false, errors.New("stale workload UID")
		}
		if owner.APIVersion == ref.APIVersion && owner.Kind == ref.Kind && owner.Name == ref.Name {
			return true, nil
		}
		owner = metav1.GetControllerOf(obj)
	}
	return false, nil
}

func binding(ctx context.Context, r client.Reader, pod *core.Pod) ([]api.Attachment, error) {
	var list api.NetworkBindingList
	if err := r.List(ctx, &list, client.InNamespace(pod.Namespace)); err != nil {
		return nil, err
	}
	var best *api.NetworkBindingSpec
	tied := false
	for _, v := range list.Items {
		if v.DeletionTimestamp != nil || !model.Match(v.Spec.PodSelector, pod.Labels) {
			continue
		}
		ok, err := Workload(ctx, r, pod, v.Spec.WorkloadRef)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		if best == nil || best.Priority < v.Spec.Priority {
			best = &v.Spec
			tied = false
		} else if best.Priority == v.Spec.Priority {
			tied = true
		}
	}
	if tied {
		return nil, errors.New("ambiguous NetworkBinding")
	}
	if best == nil {
		return nil, nil
	}
	return best.Attachments, nil
}

func Resolve(ctx context.Context, r client.Reader, pod *core.Pod) ([]model.Selection, error) {
	var ns core.Namespace
	if err := r.Get(ctx, client.ObjectKey{Name: pod.Namespace}, &ns); err != nil {
		return nil, err
	}
	network, sub, ip := pod.Annotations[model.NetworkAnnotation], pod.Annotations[model.SubnetAnnotation], pod.Annotations[model.IPAnnotation]
	var nics []api.Attachment
	if network == "" && sub == "" && ip == "" {
		var err error
		nics, err = binding(ctx, r, pod)
		if err != nil {
			return nil, err
		}
	}
	if network == "" && sub == "" {
		network = ns.Annotations[model.NetworkAnnotation]
		sub = ns.Annotations[model.SubnetAnnotation]
		if ip == "" {
			ip = ns.Annotations[model.IPAnnotation]
		}
	}
	if len(nics) == 0 {
		a := api.Attachment{NetworkRef: network, SubnetRef: sub, InterfaceName: primaryInterface, Primary: true}
		if ip != "" {
			for raw := range strings.SplitSeq(ip, ",") {
				addr, err := netip.ParseAddr(strings.TrimSpace(raw))
				if err != nil {
					return nil, err
				}
				a.AddressRequests = append(a.AddressRequests, api.AddressRequest{
					Family: model.Family(addr), Mode: api.AddressRequestStatic, Address: addr.String(), Primary: true,
				})
			}
		}
		nics = []api.Attachment{a}
	}
	var out []model.Selection
	names := map[string]bool{}
	primary, total := 0, 0
	for _, a := range nics {
		if names[a.InterfaceName] || a.InterfaceName == "lo" || a.InterfaceName == "" || len(a.InterfaceName) >= unix.IFNAMSIZ || strings.ContainsAny(a.InterfaceName, " /:") {
			return nil, errors.New("invalid or duplicate interface name")
		}
		names[a.InterfaceName] = true
		if a.Primary {
			primary++
		}
		if a.NetworkRef == "" && a.SubnetRef == "" {
			var list api.NetworkList
			if err := r.List(ctx, &list); err != nil {
				return nil, err
			}
			for _, n := range list.Items {
				if n.Spec.HostRouting.Mode == api.HostRoutingMain && n.DeletionTimestamp == nil {
					if a.NetworkRef != "" {
						return nil, errors.New("ambiguous main network")
					}
					a.NetworkRef = n.Name
				}
			}
		}
		var s api.Subnet
		var n api.Network
		if a.SubnetRef != "" {
			if err := r.Get(ctx, client.ObjectKey{Name: a.SubnetRef}, &s); err != nil {
				return nil, err
			}
			if a.NetworkRef == "" {
				a.NetworkRef = s.Spec.NetworkRef
			}
		}
		if err := r.Get(ctx, client.ObjectKey{Name: a.NetworkRef}, &n); err != nil {
			return nil, err
		}
		if a.SubnetRef == "" {
			a.SubnetRef = n.Spec.DefaultSubnet
			if err := r.Get(ctx, client.ObjectKey{Name: a.SubnetRef}, &s); err != nil {
				return nil, err
			}
		}
		if s.Spec.NetworkRef != n.Name || n.DeletionTimestamp != nil || s.DeletionTimestamp != nil || !model.Match(n.Spec.AllowedNamespaces, ns.Labels) {
			return nil, fmt.Errorf("network %s unavailable for subnet %s in %s", n.Name, s.Name, ns.Name)
		}
		count, err := normalize(&a, s.Spec)
		if err != nil {
			return nil, err
		}
		total += count
		out = append(out, model.Selection{Attachment: a, NetworkUID: string(n.UID), SubnetUID: string(s.UID)})
	}
	if total > dra.AllocationResultsMaxSize || primary != 1 {
		return nil, fmt.Errorf("require exactly one primary and at most %d devices", dra.AllocationResultsMaxSize)
	}
	return out, nil
}

func normalize(a *api.Attachment, s api.SubnetSpec) (int, error) {
	if a.Primary && !ipam.Eligible(s) {
		return 0, errors.New("subnet is secondary only")
	}
	if a.MAC != "" {
		m, err := net.ParseMAC(a.MAC)
		if err != nil || !routing.ValidUnicastMAC(m) {
			return 0, errors.New("invalid MAC")
		}
		a.MAC = m.String()
	}
	if s.AddressMode == api.AddressModeMACOnly {
		if len(a.AddressRequests) > 0 {
			return 0, errors.New("MACOnly has no addresses")
		}
		return 1, nil
	}
	pool, err := ipam.New(s)
	if err != nil {
		return 0, err
	}
	auto := len(a.AddressRequests) == 0
	families := map[string]bool{}
	for _, cidr := range s.CIDRs {
		p, err := netip.ParsePrefix(cidr)
		if err != nil {
			return 0, err
		}
		f := model.Family(p.Addr())
		families[f] = true
		if auto {
			a.AddressRequests = append(a.AddressRequests, api.AddressRequest{Family: f, Primary: true, Mode: api.AddressRequestAuto, Count: 1})
		}
	}
	prim := map[string]int{}
	counts := map[string]int{}
	seen := map[netip.Addr]bool{}
	total := 0
	for i := range a.AddressRequests {
		q := &a.AddressRequests[i]
		if q.Count < 0 || q.Count > dra.AllocationResultsMaxSize ||
			(q.Mode != api.AddressRequestAuto && q.Mode != api.AddressRequestStatic) ||
			(q.Mode == api.AddressRequestAuto && q.Address != "") ||
			(q.Mode == api.AddressRequestStatic && q.Count > 1) {
			return 0, errors.New("invalid address request mode, address or count")
		}
		cnt := int(max(q.Count, 1))
		if !families[q.Family] {
			return 0, fmt.Errorf("unavailable family %s", q.Family)
		}
		if q.Primary {
			prim[q.Family]++
			if cnt != 1 {
				return 0, errors.New("primary address count must equal one")
			}
		}
		if q.Mode == api.AddressRequestStatic {
			ip, err := netip.ParseAddr(q.Address)
			if err != nil || model.Family(ip) != q.Family || seen[ip] || !pool.Allowed(ip, false) {
				return 0, fmt.Errorf("invalid static IP %q", q.Address)
			}
			seen[ip] = true
			q.Address = ip.String()
		}
		counts[q.Family] += cnt
		total += cnt
	}
	if total == 0 {
		return 0, errors.New("no requested IPs")
	}
	for f, count := range counts {
		if prim[f] != 1 {
			return 0, fmt.Errorf("one primary required per family %s", f)
		}
		d := s.DHCP
		if count > 1 && d != nil && (f == api.FamilyIPv4 && d.IPv4 != nil && d.IPv4.Mode != api.DHCPModeDisabled || f == api.FamilyIPv6 && d.IPv6 != nil && d.IPv6.Mode != api.DHCPModeDisabled) {
			return 0, errors.New("DHCP cannot provide multiple addresses in one family")
		}
	}
	return total, nil
}
