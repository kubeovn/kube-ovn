// Package policy compiles Kubernetes policy and service objects into a node's OVN snapshot.
package policy

import (
	"cmp"
	"context"
	"fmt"
	"net/netip"
	"slices"

	core "k8s.io/api/core/v1"
	discovery "k8s.io/api/discovery/v1"
	networking "k8s.io/api/networking/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
)

type endpoint struct {
	pod             *core.Pod
	namespaceLabels map[string]string
	port, subnet    string
	addresses       []netip.Addr
	primary         []netip.Addr
}

type switchPolicy struct {
	segment      model.Segment
	node         string
	local, peers []*endpoint
	acls         []model.ACL
}

type inventory struct {
	pods        core.PodList
	namespaces  core.NamespaceList
	attachments api.PodAttachmentList
	networks    api.NetworkList
	subnets     api.SubnetList
	policies    networking.NetworkPolicyList
	services    core.ServiceList
	slices      discovery.EndpointSliceList
}

// Compile replaces ports, ACLs and services together. Failing to read the
// optional API must never look like the deletion of all cluster policies.
func Compile(ctx context.Context, r client.Reader, s *model.Snapshot, cnp bool) error {
	var data inventory
	for _, list := range []client.ObjectList{&data.pods, &data.namespaces, &data.attachments, &data.networks, &data.subnets, &data.policies, &data.services, &data.slices} {
		if err := r.List(ctx, list); err != nil {
			return fmt.Errorf("list %T: %w", list, err)
		}
	}
	var cluster []clusterPolicy
	if cnp {
		var err error
		cluster, err = readClusterPolicies(ctx, r)
		if err != nil {
			return fmt.Errorf("PolicyNotReady: %w", err)
		}
	}
	ports := map[string]string{}
	switches, err := data.switches(s, ports)
	if err != nil {
		return err
	}
	var acls []model.ACL
	var vips []model.VIP
	services := data.indexServices()
	for _, sw := range switches {
		if len(sw.local) == 0 {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := sw.compileRules(data.policies.Items, cluster, cnp); err != nil {
			return err
		}
		vips = append(vips, sw.compileServices(services, s.APIServer)...)
		acls = append(acls, sw.acls...)
	}
	compare := func(a, b model.ACL) int {
		return cmp.Or(cmp.Compare(a.Switch, b.Switch), cmp.Compare(a.Direction, b.Direction),
			cmp.Compare(a.Tier, b.Tier), cmp.Compare(b.Priority, a.Priority),
			cmp.Compare(a.Match, b.Match), cmp.Compare(a.Action, b.Action))
	}
	slices.SortFunc(acls, compare)
	slices.SortFunc(vips, func(a, b model.VIP) int {
		return cmp.Or(cmp.Compare(a.Switch, b.Switch), cmp.Compare(a.Address, b.Address), cmp.Compare(a.Protocol, b.Protocol))
	})
	s.WorkloadPorts = ports
	s.Policies = slices.CompactFunc(acls, func(a, b model.ACL) bool { return compare(a, b) == 0 })
	s.Services = vips
	return nil
}

func (data *inventory) switches(s *model.Snapshot, ports map[string]string) (map[string]*switchPolicy, error) {
	pods := map[string]*core.Pod{}
	for i := range data.pods.Items {
		p := &data.pods.Items[i]
		if !p.Spec.HostNetwork && p.UID != "" {
			pods[string(p.UID)] = p
		}
	}
	namespaces := map[string]map[string]string{}
	for _, ns := range data.namespaces.Items {
		namespaces[ns.Name] = ns.Labels
	}
	switches := map[string]*switchPolicy{}
	peers := map[string][]*endpoint{}
	for _, seg := range s.Segments {
		if !seg.Transit {
			switches[seg.UID] = &switchPolicy{segment: seg, node: s.Host.Name}
		}
	}
	type key struct {
		network string
		address netip.Addr
	}
	owners := map[key]string{}
	for i := range data.attachments.Items {
		a := &data.attachments.Items[i]
		if a.Status.Phase != api.PhaseBound && a.Status.Phase != api.PhasePrepared {
			continue
		}
		p := pods[a.Spec.PodUID]
		if p == nil || a.Namespace != p.Namespace || a.DeletionTimestamp != nil {
			continue
		}
		e := &endpoint{
			pod: p, namespaceLabels: namespaces[p.Namespace], subnet: a.Spec.SubnetUID,
			port: model.PodPortPrefix + model.ID(a.Spec.PodUID, a.Spec.InterfaceName),
		}
		sw := switches[e.subnet]
		local := sw != nil && sw.segment.NetworkUID == a.Spec.NetworkUID &&
			p.Spec.NodeName == s.Host.Name && a.Status.NodeUID == s.Host.UID
		if a.Spec.AddressMode == api.AddressModeMACOnly {
			if local && sw.segment.Spec.AddressMode == api.AddressModeMACOnly && a.Status.MAC != "" {
				ports[e.port] = sw.segment.Switch
			}
			continue
		}
		for _, item := range a.Status.Addresses {
			ip, err := netip.ParseAddr(item.Address)
			if err != nil || ip.Zone() != "" {
				return nil, fmt.Errorf("invalid address %q on attachment %s", item.Address, a.Name)
			}
			k := key{a.Spec.NetworkUID, ip}
			if old, exists := owners[k]; exists {
				return nil, fmt.Errorf("network %s address %s claimed by both %s and %s", k.network, ip, old, a.Name)
			}
			owners[k] = a.Name
			e.addresses = append(e.addresses, ip)
			if item.Primary && a.Spec.Primary && a.Status.Phase == api.PhaseBound {
				e.primary = append(e.primary, ip)
			}
		}
		if len(e.addresses) == 0 {
			continue
		}
		peers[a.Spec.NetworkUID] = append(peers[a.Spec.NetworkUID], e)
		if local && sw.segment.Spec.AddressMode != api.AddressModeMACOnly {
			ports[e.port] = sw.segment.Switch
			sw.local = append(sw.local, e)
		}
	}
	for _, sw := range switches {
		sw.peers = peers[sw.segment.NetworkUID]
	}
	return switches, nil
}
