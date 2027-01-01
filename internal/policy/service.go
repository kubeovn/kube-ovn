package policy

import (
	"fmt"
	"math"
	"net/netip"
	"slices"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/db/nb"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
	core "k8s.io/api/core/v1"
	discovery "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const (
	endpointSliceController = "endpointslice-controller.k8s.io"
	apiServiceName          = "kubernetes"
	apiPortName             = "https"
	serviceRejectPriority   = 32000
)

type serviceIndex struct {
	services []core.Service
	slices   map[types.UID][]*discovery.EndpointSlice
	scopes   map[string]scope
}

type scope struct {
	network       string
	main          bool
	acrossSubnets bool
	l2, route     bool
	native        string
}

func (data *inventory) indexServices() serviceIndex {
	idx := serviceIndex{services: data.services.Items, slices: map[types.UID][]*discovery.EndpointSlice{}, scopes: map[string]scope{}}
	networks := map[string]*api.Network{}
	for i := range data.networks.Items {
		n := &data.networks.Items[i]
		if n.DeletionTimestamp == nil {
			networks[n.Name] = n
		}
	}
	for _, subnet := range data.subnets.Items {
		n := networks[subnet.Spec.NetworkRef]
		if n == nil || subnet.DeletionTimestamp != nil || subnet.Spec.AddressMode == api.AddressModeMACOnly ||
			n.Spec.ServiceScope == api.ServiceScopeDisabled || subnet.Spec.ServiceScope == api.ServiceScopeDisabled {
			continue
		}
		if uid := subnet.Status.NetworkUID; uid != "" && uid != string(n.UID) {
			continue
		}
		if subnet.Spec.Type == api.SubnetTypeL2 && subnet.Spec.ServiceRange == "" {
			continue
		}
		ref := subnet.Spec.NativeInteropRef
		if subnet.Spec.L3Mode == api.L3ModeRoute {
			ref = subnet.Spec.RouteRef
		}
		idx.scopes[string(subnet.UID)] = scope{
			native:        ref,
			network:       string(n.UID),
			main:          n.Spec.HostRouting.Mode == api.HostRoutingMain,
			acrossSubnets: n.Spec.ServiceScope == api.ServiceScopeNetwork && (subnet.Spec.ServiceScope == "" || subnet.Spec.ServiceScope == api.ServiceScopeNetwork),
			l2:            subnet.Spec.Type == api.SubnetTypeL2,
			route:         subnet.Spec.L3Mode == api.L3ModeRoute,
		}
	}
	for i := range data.slices.Items {
		es := &data.slices.Items[i]
		owner := metav1.GetControllerOf(es)
		if es.DeletionTimestamp != nil || owner == nil || owner.Kind != "Service" || owner.APIVersion != core.SchemeGroupVersion.Version ||
			owner.Name != es.Labels[discovery.LabelServiceName] || es.Labels[discovery.LabelManagedBy] != endpointSliceController {
			continue
		}
		idx.slices[owner.UID] = append(idx.slices[owner.UID], es)
	}
	return idx
}

func (sw *switchPolicy) compileServices(idx serviceIndex, server netip.AddrPort) []model.VIP {
	client := idx.scopes[sw.segment.UID]
	backends := map[netip.Addr]*endpoint{}
	for _, e := range sw.peers {
		backend, ok := idx.scopes[e.subnet]
		if !ok || backend.network != sw.segment.NetworkUID || client.network != backend.network {
			continue
		}
		if e.subnet != sw.segment.UID && (!client.acrossSubnets || !backend.acrossSubnets) {
			continue
		}
		if (client.route || backend.route) && e.pod.Spec.NodeName != sw.node && (client.l2 || backend.l2 || client.native != backend.native) {
			continue
		}
		for _, ip := range e.primary {
			backends[ip] = e
		}
	}
	families := map[bool]bool{}
	for _, e := range sw.local {
		for _, ip := range e.addresses {
			families[ip.Is4()] = true
		}
	}
	var vips []model.VIP
	for i := range idx.services {
		svc := &idx.services[i]
		if svc.DeletionTimestamp != nil || svc.Spec.Type == core.ServiceTypeExternalName {
			continue
		}
		clusterIPs := svc.Spec.ClusterIPs
		if len(clusterIPs) == 0 {
			clusterIPs = []string{svc.Spec.ClusterIP}
		}
		for _, raw := range clusterIPs {
			address, err := netip.ParseAddr(raw)
			if err != nil || !families[address.Is4()] {
				continue
			}
			for _, port := range svc.Spec.Ports {
				proto, err := protocolName(port.Protocol)
				if err != nil || port.Port < 1 || port.Port > math.MaxUint16 {
					continue
				}
				apiService := svc.Namespace == core.NamespaceDefault && svc.Name == apiServiceName
				var targets []string
				if apiService {
					// This selectorless Service has no Pod identity. Never allow a
					// user-supplied EndpointSlice to pick a management-plane address.
					if client.main && client.network == sw.segment.NetworkUID && sw.segment.APIHost(server).IsValid() &&
						address != server.Addr() && address.Is4() == server.Addr().Is4() &&
						proto == nb.LoadBalancerProtocolTCP && port.Name == apiPortName && len(svc.Spec.Selector) == 0 &&
						(svc.Spec.InternalTrafficPolicy == nil || *svc.Spec.InternalTrafficPolicy != core.ServiceInternalTrafficPolicyLocal) {
						targets = []string{server.String()}
					}
				} else {
					targets = serviceTargets(svc, idx.slices[svc.UID], backends, address, port.Name, proto, sw.node)
				}
				if len(targets) == 0 {
					match := fmt.Sprintf("%s && %s == %s && %s.dst == %d", portMatch(sw.local, egress), ipField(address, egress), address, proto, port.Port)
					sw.acls = append(sw.acls, model.ACL{Switch: sw.segment.Switch, Direction: egress, Match: match, Priority: serviceRejectPriority, Action: nb.ACLActionReject, BeforeLB: true})
					continue
				}
				vip := netip.AddrPortFrom(address, uint16(port.Port))
				vips = append(vips, model.VIP{Switch: sw.segment.Switch, Address: vip.String(), Protocol: proto, Backends: targets, APIServer: apiService, AffinityTimeout: affinityTimeout(svc)})
			}
		}
	}
	return vips
}

func affinityTimeout(svc *core.Service) int {
	if svc.Spec.SessionAffinity != core.ServiceAffinityClientIP {
		return 0
	}
	config := svc.Spec.SessionAffinityConfig
	if config != nil && config.ClientIP != nil && config.ClientIP.TimeoutSeconds != nil {
		return int(*config.ClientIP.TimeoutSeconds)
	}
	return int(core.DefaultClientIPServiceAffinitySeconds)
}

func serviceTargets(svc *core.Service, items []*discovery.EndpointSlice, backends map[netip.Addr]*endpoint, vip netip.Addr, name, proto, node string) []string {
	local := svc.Spec.InternalTrafficPolicy != nil && *svc.Spec.InternalTrafficPolicy == core.ServiceInternalTrafficPolicyLocal
	var ready, draining []string
	for _, es := range items {
		if es.Namespace != svc.Namespace || es.Labels[discovery.LabelServiceName] != svc.Name || string(es.AddressType) != model.Family(vip) {
			continue
		}
		number := slicePort(es, name, proto)
		if number == 0 {
			continue
		}
		for _, ep := range es.Endpoints {
			ref := ep.TargetRef
			if ref == nil || ref.Kind != model.PodKind || ref.UID == "" || ref.Namespace != svc.Namespace {
				continue
			}
			for _, raw := range ep.Addresses {
				ip, err := netip.ParseAddr(raw)
				if err != nil || ip.Is4() != vip.Is4() {
					continue
				}
				e := backends[ip]
				if e == nil || ref.UID != e.pod.UID || ref.Name != e.pod.Name || ref.Namespace != e.pod.Namespace {
					continue
				}
				if ep.NodeName != nil && *ep.NodeName != e.pod.Spec.NodeName {
					continue
				}
				if local && (node == "" || node != e.pod.Spec.NodeName) {
					continue
				}
				target := netip.AddrPortFrom(ip, number).String()
				conditions := ep.Conditions
				if svc.Spec.PublishNotReadyAddresses || conditions.Ready == nil || *conditions.Ready {
					ready = append(ready, target)
				} else if conditions.Terminating != nil && *conditions.Terminating && (conditions.Serving == nil || *conditions.Serving) {
					draining = append(draining, target)
				}
			}
		}
	}
	if len(ready) == 0 {
		ready = draining
	}
	slices.Sort(ready)
	return slices.Compact(ready)
}

func slicePort(es *discovery.EndpointSlice, name, proto string) uint16 {
	for _, port := range es.Ports {
		portName := ""
		if port.Name != nil {
			portName = *port.Name
		}
		protocol := core.ProtocolTCP
		if port.Protocol != nil {
			protocol = *port.Protocol
		}
		p, err := protocolName(protocol)
		if err == nil && proto == p && name == portName && port.Port != nil && *port.Port > 0 && *port.Port <= math.MaxUint16 {
			return uint16(*port.Port)
		}
	}
	return 0
}
