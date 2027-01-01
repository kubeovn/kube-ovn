package routing

import (
	"context"
	"fmt"
	"net/netip"
	"reflect"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const nodeUIDLabel = "kubeovn.io/node-uid"

var frrGV = schema.GroupVersion{Group: "frrk8s.metallb.io", Version: "v1beta1"}

func (p Peer) frrNeighbor(d Domain, ns string) (map[string]any, error) {
	var families []any
	for _, f := range p.Families {
		families = append(families, f)
	}
	n := map[string]any{
		"address": p.Address, "sourceaddress": p.SourceAddress, "asn": int64(p.RemoteASN), "port": int64(p.RemotePort),
		"addressFamilies": families, "holdTime": fmt.Sprintf("%ds", p.HoldSeconds), "keepaliveTime": fmt.Sprintf("%ds", p.KeepaliveSeconds),
		"disableMP": false, "dualStackAddressFamily": false, "ebgpMultiHop": p.EBGPMultiHop > 1,
	}
	if p.BFDProfile != "" {
		n["bfdProfile"] = p.BFDProfile
	}
	if r := p.AuthSecretRef; r != nil {
		if r.Namespace != ns || r.Key != "password" {
			return nil, fmt.Errorf("FRR-K8s peer %s requires the password key in namespace %s", p.Address, ns)
		}
		n["passwordSecret"] = map[string]any{"name": r.Name, "namespace": ns}
	}
	if !slices.Contains(p.Families, "unicast") {
		return n, nil
	}
	var outgoing, incoming []any
	next := map[string]any{}
	for _, local := range d.Prefixes {
		prefix := netip.MustParsePrefix(local.CIDR)
		if !permitPrefix(p.ExportPrefixes, prefix) {
			continue
		}
		family := "ipv4"
		if prefix.Addr().Is6() {
			family = "ipv6"
		}
		if previous, ok := next[family]; ok && previous != local.NextHop {
			return nil, fmt.Errorf("FRR-K8s peer %s needs one next hop per family", p.Address)
		}
		next[family] = local.NextHop
		outgoing = append(outgoing, local.CIDR)
	}
	for _, s := range p.ImportPrefixes {
		prefix := netip.MustParsePrefix(s)
		incoming = append(incoming, map[string]any{"prefix": s, "le": int64(prefix.Addr().BitLen())})
	}
	n["dualStackAddressFamily"] = true
	if len(outgoing) > 0 {
		n["toAdvertise"] = map[string]any{"allowed": map[string]any{"mode": "filtered", "prefixes": outgoing}, "nextHop": next}
	}
	if len(incoming) > 0 {
		n["toReceive"] = map[string]any{"allowed": map[string]any{"mode": "filtered", "prefixes": incoming}}
	}
	return n, nil
}

// FRRConfiguration translates a validated snapshot to the v0.0.27 CRD.
// Source MAC/IP advertisements come from zebra's view of the local bridges.
func FRRConfiguration(ns, nodeUID string, plan Plan) (*unstructured.Unstructured, error) {
	if strings.TrimSpace(ns) == "" || nodeUID == "" {
		return nil, fmt.Errorf("FRR namespace and node UID required")
	}
	if err := Validate(plan, "frr-k8s"); err != nil {
		return nil, err
	}
	var routers []any
	for _, d := range plan.Domains {
		router := map[string]any{"asn": int64(d.ASN), "id": d.RouterID}
		if d.VRF != "" {
			router["vrf"] = d.VRF
		}
		var neighbors, prefixes, vnis []any
		for _, p := range d.Peers {
			n, err := p.defaults(d.RouterID).frrNeighbor(d, ns)
			if err != nil {
				return nil, err
			}
			neighbors = append(neighbors, n)
		}
		router["neighbors"] = neighbors
		for _, p := range d.Prefixes {
			prefixes = append(prefixes, p.CIDR)
		}
		if len(prefixes) > 0 {
			router["prefixes"] = prefixes
		}
		for _, v := range d.VNIs {
			var imports, exports []any
			for _, rt := range v.imports() {
				imports = append(imports, rt)
			}
			for _, rt := range v.exports() {
				exports = append(exports, rt)
			}
			vnis = append(vnis, map[string]any{"vni": int64(v.ID), "rd": v.RD, "importRTs": imports, "exportRTs": exports})
		}
		if len(vnis) > 0 {
			router["evpn"] = map[string]any{"advertiseVNIs": "All", "l2vnis": vnis}
		}
		routers = append(routers, router)
	}
	obj := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{
		"bgp":          map[string]any{"routers": routers},
		"nodeSelector": map[string]any{"matchLabels": map[string]any{nodeUIDLabel: nodeUID}},
	}}}
	obj.SetGroupVersionKind(frrGV.WithKind("FRRConfiguration"))
	obj.SetName("kubeovn-" + nodeUID)
	obj.SetNamespace(ns)
	obj.SetLabels(map[string]string{nodeUIDLabel: nodeUID})
	return obj, nil
}

func checkSelectors(ctx context.Context, c client.Client, configs []unstructured.Unstructured, nodeName, nodeUID string) error {
	var node *corev1.Node
	for _, other := range configs {
		if other.GetName() == "kubeovn-"+nodeUID {
			continue
		}
		raw, _, err := unstructured.NestedMap(other.Object, "spec", "nodeSelector")
		if err != nil {
			return err
		}
		var selector metav1.LabelSelector
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(raw, &selector); err != nil {
			return err
		}
		if id := selector.MatchLabels[nodeUIDLabel]; id != "" && id != nodeUID {
			continue
		}
		match, err := metav1.LabelSelectorAsSelector(&selector)
		if err != nil {
			return err
		}
		if node == nil {
			node = &corev1.Node{}
			if err := c.Get(ctx, client.ObjectKey{Name: nodeName}, node); err != nil {
				return err
			}
			if string(node.UID) != nodeUID {
				return fmt.Errorf("node UID changed for %s", nodeName)
			}
		}
		if match.Matches(labels.Set(node.Labels)) {
			return fmt.Errorf("FRRConfiguration %s also selects %s", other.GetName(), nodeName)
		}
	}
	return nil
}

// ReconcileFRR uses only namespace-scoped reads for configuration and sessions.
// Pass a client configured to bypass the cache for these unstructured reads.
func ReconcileFRR(ctx context.Context, c client.Client, ns, nodeName, nodeUID string, plan Plan) (bool, error) {
	want, err := FRRConfiguration(ns, nodeUID, plan)
	if err != nil {
		return false, err
	}
	configs := &unstructured.UnstructuredList{}
	configs.SetGroupVersionKind(frrGV.WithKind("FRRConfigurationList"))
	if err := c.List(ctx, configs, client.InNamespace(ns)); err != nil {
		return false, err
	}
	var current *unstructured.Unstructured
	for i := range configs.Items {
		item := &configs.Items[i]
		if item.GetName() == want.GetName() {
			if item.GetLabels()[nodeUIDLabel] != nodeUID {
				return false, fmt.Errorf("foreign configuration %s", item.GetName())
			}
			current = item
		}
	}
	if len(plan.Domains) == 0 {
		if current == nil {
			return true, nil
		}
		uid := current.GetUID()
		return false, client.IgnoreNotFound(c.Delete(ctx, current, client.Preconditions{UID: &uid}))
	}
	if err := checkSelectors(ctx, c, configs.Items, nodeName, nodeUID); err != nil {
		return false, err
	}
	if current == nil {
		return false, c.Create(ctx, want)
	}
	if !reflect.DeepEqual(want.Object["spec"], current.Object["spec"]) {
		current.Object["spec"] = want.Object["spec"]
		return false, c.Update(ctx, current)
	}
	return frrReady(ctx, c, ns, nodeName, plan)
}

func frrReady(ctx context.Context, c client.Client, ns, nodeName string, plan Plan) (bool, error) {
	state := &unstructured.Unstructured{}
	state.SetGroupVersionKind(frrGV.WithKind("FRRNodeState"))
	if err := c.Get(ctx, client.ObjectKey{Name: nodeName}, state); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	for _, field := range []string{"lastConversionResult", "lastReloadResult"} {
		status, _, _ := unstructured.NestedString(state.Object, "status", field)
		if status != "success" {
			return false, nil
		}
	}
	running, _, _ := unstructured.NestedString(state.Object, "status", "runningConfig")
	sessions := &unstructured.UnstructuredList{}
	sessions.SetGroupVersionKind(frrGV.WithKind("BGPSessionStateList"))
	if err := c.List(ctx, sessions, client.InNamespace(ns)); err != nil {
		return false, err
	}
	type session struct{ vrf, peer string }
	up := map[session]bool{}
	for _, item := range sessions.Items {
		get := func(field string) string {
			v, _, _ := unstructured.NestedString(item.Object, "status", field)
			return v
		}
		if get("node") != nodeName || !strings.EqualFold(get("bgpStatus"), "Established") {
			continue
		}
		vrf := get("vrf")
		if vrf == "default" {
			vrf = ""
		}
		up[session{vrf, get("peer")}] = strings.EqualFold(get("bfdStatus"), "up")
	}
	for _, d := range plan.Domains {
		for _, p := range d.Peers {
			bfd, ok := up[session{d.VRF, p.Address}]
			if !ok || (p.BFDProfile != "" && !bfd) || !strings.Contains(running, "neighbor "+p.Address+" ") {
				return false, nil
			}
		}
		for _, p := range d.Prefixes {
			if !strings.Contains(running, "network "+p.CIDR) {
				return false, nil
			}
		}
		for _, v := range d.VNIs {
			if !strings.Contains(running, fmt.Sprintf("vni %d", v.ID)) || !strings.Contains(running, "rd "+v.RD) {
				return false, nil
			}
		}
	}
	return true, nil
}
