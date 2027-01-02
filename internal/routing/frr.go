package routing

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	frrv1beta1 "github.com/metallb/frr-k8s/api/v1beta1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
)

const (
	frrConfigKind   = "FRRConfiguration"
	nodeUIDLabel    = api.NodeUIDLabel
	frrConfigPrefix = "kubeovn-"
	frrSuccess      = "success"
	bgpEstablished  = "Established"
	bfdUp           = "up"
	defaultVRF      = "default"
)

func (p Peer) frrNeighbor(d Domain, ns string) (frrv1beta1.Neighbor, error) {
	n := frrv1beta1.Neighbor{
		Address:       p.Address,
		SourceAddress: p.SourceAddress,
		ASN:           p.RemoteASN,
		Port:          &p.RemotePort,
		HoldTime:      &metav1.Duration{Duration: time.Duration(p.HoldSeconds) * time.Second},
		KeepaliveTime: &metav1.Duration{Duration: time.Duration(p.KeepaliveSeconds) * time.Second},
		EBGPMultiHop:  p.EBGPMultiHop > 1,
		BFDProfile:    p.BFDProfile,
	}
	// Match the CRD defaults even for EVPN-only peers and empty filters.
	n.ToAdvertise.Allowed.Mode = frrv1beta1.AllowRestricted
	n.ToReceive.Allowed.Mode = frrv1beta1.AllowRestricted
	for _, family := range p.Families {
		n.AddressFamilies = append(n.AddressFamilies, frrv1beta1.AddressFamily(family))
	}
	if r := p.AuthSecretRef; r != nil {
		if r.Namespace != ns || r.Key != corev1.BasicAuthPasswordKey {
			return frrv1beta1.Neighbor{}, fmt.Errorf("FRR-K8s peer %s requires the password key in namespace %s", p.Address, ns)
		}
		n.PasswordSecret = frrv1beta1.SecretReference{Name: r.Name, Namespace: ns}
	}
	if !slices.Contains(n.AddressFamilies, frrv1beta1.AddressFamilyUnicast) {
		return n, nil
	}
	n.DualStackAddressFamily = true
	for _, local := range d.Prefixes {
		prefix := netip.MustParsePrefix(local.CIDR)
		if !permitPrefix(p.ExportPrefixes, prefix) {
			continue
		}
		next := &n.ToAdvertise.NextHop.IPv4
		if prefix.Addr().Is6() {
			next = &n.ToAdvertise.NextHop.IPv6
		}
		if *next != "" && *next != local.NextHop {
			return frrv1beta1.Neighbor{}, fmt.Errorf("FRR-K8s peer %s needs one next hop per family", p.Address)
		}
		*next = local.NextHop
		n.ToAdvertise.Allowed.Prefixes = append(n.ToAdvertise.Allowed.Prefixes, local.CIDR)
	}
	for _, s := range p.ImportPrefixes {
		prefix := netip.MustParsePrefix(s)
		n.ToReceive.Allowed.Prefixes = append(n.ToReceive.Allowed.Prefixes, frrv1beta1.PrefixSelector{
			Prefix: s, LE: uint32(prefix.Addr().BitLen()),
		})
	}
	return n, nil
}

func (v VNI) frrL2VNI() frrv1beta1.L2VNI {
	l2 := frrv1beta1.L2VNI{VNI: v.ID}
	l2.RD = frrv1beta1.RouteDistinguisher(v.RD)
	for _, rt := range v.imports() {
		l2.ImportRTs = append(l2.ImportRTs, frrv1beta1.ImportRouteTarget(rt))
	}
	for _, rt := range v.exports() {
		l2.ExportRTs = append(l2.ExportRTs, frrv1beta1.ExportRouteTarget(rt))
	}
	return l2
}

// FRRConfiguration translates a validated snapshot to an FRR-K8s configuration.
// Source MAC/IP advertisements come from zebra's view of the local bridges.
func FRRConfiguration(ns, nodeUID string, plan Plan) (*frrv1beta1.FRRConfiguration, error) {
	if strings.TrimSpace(ns) == "" || nodeUID == "" {
		return nil, fmt.Errorf("FRR namespace and node UID required")
	}
	if err := Validate(plan, BackendFRRK8s); err != nil {
		return nil, err
	}
	cfg := &frrv1beta1.FRRConfiguration{
		TypeMeta: metav1.TypeMeta{APIVersion: frrv1beta1.GroupVersion.String(), Kind: frrConfigKind},
		ObjectMeta: metav1.ObjectMeta{
			Name:      frrConfigPrefix + nodeUID,
			Namespace: ns,
			Labels:    map[string]string{nodeUIDLabel: nodeUID},
		},
		Spec: frrv1beta1.FRRConfigurationSpec{
			NodeSelector: metav1.LabelSelector{MatchLabels: map[string]string{nodeUIDLabel: nodeUID}},
		},
	}
	for _, d := range plan.Domains {
		router := frrv1beta1.Router{ASN: d.ASN, ID: d.RouterID, VRF: d.VRF}
		for _, p := range d.Peers {
			n, err := p.defaults(d.RouterID).frrNeighbor(d, ns)
			if err != nil {
				return nil, err
			}
			router.Neighbors = append(router.Neighbors, n)
		}
		for _, p := range d.Prefixes {
			router.Prefixes = append(router.Prefixes, p.CIDR)
		}
		if len(d.VNIs) > 0 {
			router.EVPN = &frrv1beta1.EVPNConfig{AdvertiseVNIs: new(frrv1beta1.VNIAdvertisementAll)}
			for _, v := range d.VNIs {
				router.EVPN.L2VNIs = append(router.EVPN.L2VNIs, v.frrL2VNI())
			}
		}
		cfg.Spec.BGP.Routers = append(cfg.Spec.BGP.Routers, router)
	}
	return cfg, nil
}

func checkSelectors(ctx context.Context, c client.Client, configs []frrv1beta1.FRRConfiguration, nodeName, nodeUID string) error {
	var node *corev1.Node
	for _, other := range configs {
		if other.Name == frrConfigPrefix+nodeUID {
			continue
		}
		selector := other.Spec.NodeSelector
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
			return fmt.Errorf("FRRConfiguration %s also selects %s", other.Name, nodeName)
		}
	}
	return nil
}

// ReconcileFRR uses only namespace-scoped reads for configuration and sessions.
// Use a direct client so namespace-scoped reads require no cluster-wide watch.
func ReconcileFRR(ctx context.Context, c client.Client, ns, nodeName, nodeUID string, plan Plan) (bool, error) {
	want, err := FRRConfiguration(ns, nodeUID, plan)
	if err != nil {
		return false, err
	}
	// This configuration has exactly one consumer. Kubernetes can retire
	// it by UID even when the node never sends another report.
	want.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: corev1.SchemeGroupVersion.String(), Kind: "Node", Name: nodeName, UID: types.UID(nodeUID),
	}}
	configs := &frrv1beta1.FRRConfigurationList{}
	if err := c.List(ctx, configs, client.InNamespace(ns)); err != nil {
		return false, err
	}
	var current *frrv1beta1.FRRConfiguration
	for i := range configs.Items {
		item := &configs.Items[i]
		if item.Name == want.Name {
			if item.Labels[nodeUIDLabel] != nodeUID || !equality.Semantic.DeepEqual(item.OwnerReferences, want.OwnerReferences) {
				return false, fmt.Errorf("foreign configuration %s", item.Name)
			}
			current = item
		}
	}
	if len(plan.Domains) == 0 {
		if current == nil {
			return true, nil
		}
		uid, rv := current.UID, current.ResourceVersion
		return false, client.IgnoreNotFound(c.Delete(ctx, current, client.Preconditions{UID: &uid, ResourceVersion: &rv}))
	}
	if err := checkSelectors(ctx, c, configs.Items, nodeName, nodeUID); err != nil {
		return false, err
	}
	if current == nil {
		return false, c.Create(ctx, want)
	}
	if !equality.Semantic.DeepEqual(want.Spec, current.Spec) {
		current.Spec = want.Spec
		return false, c.Update(ctx, current)
	}
	return frrReady(ctx, c, ns, nodeName, plan)
}

// Read only commands within this BGP instance. An RD belongs to the
// enclosing VNI, even when another VNI has an identical import policy.
func (d Domain) matchesRunningConfig(config string) bool {
	header := fmt.Sprintf("router bgp %d", d.ASN)
	if d.VRF != "" {
		header += " vrf " + d.VRF
	}
	peers := map[string]bool{}
	networks := map[string]bool{}
	rds := map[string]string{}
	active, found := false, false
	vni := ""
	for line := range strings.SplitSeq(config, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		switch fields[0] {
		case "router":
			active = strings.Join(fields, " ") == header
			found = found || active
			vni = ""
		case "exit":
			active = false
		case "exit-vni", "exit-address-family":
			vni = ""
		}
		if !active || len(fields) < 2 {
			continue
		}
		switch fields[0] {
		case "neighbor":
			peers[fields[1]] = true
		case "network":
			networks[fields[1]] = true
		case "vni":
			vni = fields[1]
		case "rd":
			if vni != "" {
				rds[vni] = fields[1]
			}
		}
	}
	for _, p := range d.Peers {
		if !peers[p.Address] {
			return false
		}
	}
	for _, p := range d.Prefixes {
		if !networks[p.CIDR] {
			return false
		}
	}
	for _, v := range d.VNIs {
		if rds[strconv.FormatUint(uint64(v.ID), 10)] != v.RD {
			return false
		}
	}
	return found
}

func frrReady(ctx context.Context, c client.Client, ns, nodeName string, plan Plan) (bool, error) {
	state := &frrv1beta1.FRRNodeState{}
	if err := c.Get(ctx, client.ObjectKey{Name: nodeName}, state); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	if state.Status.LastConversionResult != frrSuccess || state.Status.LastReloadResult != frrSuccess {
		return false, nil
	}
	running := state.Status.RunningConfig
	sessions := &frrv1beta1.BGPSessionStateList{}
	if err := c.List(ctx, sessions, client.InNamespace(ns)); err != nil {
		return false, err
	}
	type session struct{ vrf, peer string }
	up := map[session]bool{}
	for _, item := range sessions.Items {
		status := item.Status
		if status.Node != nodeName || !strings.EqualFold(status.BGPStatus, bgpEstablished) {
			continue
		}
		vrf := status.VRF
		if vrf == defaultVRF {
			vrf = ""
		}
		up[session{vrf, status.Peer}] = strings.EqualFold(status.BFDStatus, bfdUp)
	}
	for _, d := range plan.Domains {
		if !d.matchesRunningConfig(running) {
			return false, nil
		}
		for _, p := range d.Peers {
			bfd, ok := up[session{d.VRF, p.Address}]
			if !ok || (p.BFDProfile != "" && !bfd) {
				return false, nil
			}
		}
	}
	return true, nil
}
