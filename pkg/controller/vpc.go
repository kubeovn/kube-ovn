package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	v1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	ovsclient "github.com/kubeovn/kube-ovn/pkg/ovsdb/client"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnnb"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func (c *Controller) enqueueAddVpc(obj any) {
	vpc := obj.(*kubeovnv1.Vpc)
	key := cache.MetaObjectToName(vpc).String()
	if _, ok := vpc.Labels[util.VpcExternalLabel]; !ok {
		klog.V(3).Infof("enqueue add vpc %s", key)
		c.addOrUpdateVpcQueue.Add(key)
	}
}

func vpcBFDPortChanged(oldObj, newObj *kubeovnv1.BFDPort) bool {
	if oldObj == nil && newObj == nil {
		return false
	}
	if oldObj == nil || newObj == nil {
		return true
	}
	return oldObj.Enabled != newObj.Enabled || oldObj.IP != newObj.IP || !reflect.DeepEqual(oldObj.NodeSelector, newObj.NodeSelector)
}

func (c *Controller) enqueueUpdateVpc(oldObj, newObj any) {
	oldVpc := oldObj.(*kubeovnv1.Vpc)
	newVpc := newObj.(*kubeovnv1.Vpc)

	if _, ok := newVpc.Labels[util.VpcExternalLabel]; ok {
		return
	}

	if !newVpc.DeletionTimestamp.IsZero() ||
		!slices.Equal(oldVpc.Spec.Namespaces, newVpc.Spec.Namespaces) ||
		!reflect.DeepEqual(oldVpc.Spec.StaticRoutes, newVpc.Spec.StaticRoutes) ||
		!reflect.DeepEqual(oldVpc.Spec.PolicyRoutes, newVpc.Spec.PolicyRoutes) ||
		!reflect.DeepEqual(oldVpc.Spec.VpcPeerings, newVpc.Spec.VpcPeerings) ||
		kubeOvnAnnotationsChanged(oldVpc.Annotations, newVpc.Annotations) ||
		!slices.Equal(oldVpc.Spec.ExtraExternalSubnets, newVpc.Spec.ExtraExternalSubnets) ||
		oldVpc.Spec.EnableExternal != newVpc.Spec.EnableExternal ||
		oldVpc.Spec.EnableBfd != newVpc.Spec.EnableBfd ||
		vpcBFDPortChanged(oldVpc.Spec.BFDPort, newVpc.Spec.BFDPort) ||
		oldVpc.Labels[util.VpcExternalLabel] != newVpc.Labels[util.VpcExternalLabel] ||
		!slices.Equal(oldVpc.Status.Subnets, newVpc.Status.Subnets) {
		// TODO:// label VpcExternalLabel replace with spec enable external

		// recode last policies
		c.vpcLastPoliciesMap.Store(newVpc.Name, convertPolicies(oldVpc.Spec.PolicyRoutes))

		key := cache.MetaObjectToName(newVpc).String()
		klog.Infof("enqueue update vpc %s", key)
		c.addOrUpdateVpcQueue.Add(key)
	}
	if oldVpc.Status.TCPLoadBalancer != newVpc.Status.TCPLoadBalancer ||
		oldVpc.Status.TCPSessionLoadBalancer != newVpc.Status.TCPSessionLoadBalancer ||
		oldVpc.Status.UDPLoadBalancer != newVpc.Status.UDPLoadBalancer ||
		oldVpc.Status.UDPSessionLoadBalancer != newVpc.Status.UDPSessionLoadBalancer ||
		oldVpc.Status.SctpLoadBalancer != newVpc.Status.SctpLoadBalancer ||
		oldVpc.Status.SctpSessionLoadBalancer != newVpc.Status.SctpSessionLoadBalancer {
		c.enqueueVipAttachSubnetsForVpc(newVpc.Name)
	}
}

func (c *Controller) enqueueDelVpc(obj any) {
	var vpc *kubeovnv1.Vpc
	switch t := obj.(type) {
	case *kubeovnv1.Vpc:
		vpc = t
	case cache.DeletedFinalStateUnknown:
		v, ok := t.Obj.(*kubeovnv1.Vpc)
		if !ok {
			klog.Warningf("unexpected object type: %T", t.Obj)
			return
		}
		vpc = v
	default:
		klog.Warningf("unexpected type: %T", obj)
		return
	}

	if _, ok := vpc.Labels[util.VpcExternalLabel]; !vpc.Status.Default || !ok {
		klog.V(3).Infof("enqueue delete vpc %s", vpc.Name)
		c.delVpcQueue.Add(vpc)
	}
}

func (c *Controller) handleDelVpc(vpc *kubeovnv1.Vpc) (retErr error) {
	c.vpcKeyMutex.LockKey(vpc.Name)
	defer func() { _ = c.vpcKeyMutex.UnlockKey(vpc.Name) }()
	defer func() {
		if retErr != nil {
			_ = c.recordResourceError(vpc, "DeleteFailed", retErr)
			return
		}
		c.recordResourceEvent(vpc, v1.EventTypeNormal, "DeleteSuccess",
			fmt.Sprintf("Vpc %s deleted successfully", vpc.Name))
	}()
	klog.Infof("handle delete vpc %s", vpc.Name)

	// should delete vpc subnets first
	var err error
	for _, subnet := range vpc.Status.Subnets {
		if _, err = c.subnetsLister.Get(subnet); err != nil {
			if k8serrors.IsNotFound(err) {
				continue
			}
			err = fmt.Errorf("failed to get subnet %s for vpc %s: %w", subnet, vpc.Name, err)
		} else {
			err = fmt.Errorf("failed to delete vpc %s, please delete subnet %s first", vpc.Name, subnet)
		}
		klog.Error(err)
		return err
	}

	// clean up vpc last policies cached
	c.vpcLastPoliciesMap.Delete(vpc.Name)

	if err := c.deleteVpcLb(vpc); err != nil {
		klog.Error(err)
		return err
	}

	if err := c.handleDelVpcExternalSubnet(vpc.Name, c.config.ExternalGatewaySwitch); err != nil {
		klog.Errorf("failed to delete external connection for vpc %s, error %v", vpc.Name, err)
		return err
	}

	for _, subnet := range vpc.Status.ExtraExternalSubnets {
		klog.Infof("disconnect external network %s to vpc %s", subnet, vpc.Name)
		if err := c.handleDelVpcExternalSubnet(vpc.Name, subnet); err != nil {
			klog.Error(err)
			return err
		}
	}

	if err := c.deleteVpcRouter(vpc.Status.Router); err != nil {
		klog.Error(err)
		return err
	}

	if err := c.deleteU2OOverlayCIDRsAddressSets(vpc.Name); err != nil {
		return err
	}

	return nil
}

func (c *Controller) handleUpdateVpcStatus(key string) (retErr error) {
	c.vpcKeyMutex.LockKey(key)
	defer func() { _ = c.vpcKeyMutex.UnlockKey(key) }()
	klog.Infof("handle status update for vpc %s", key)

	cachedVpc, err := c.vpcsLister.Get(key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		_ = c.recordResourceError(&kubeovnv1.Vpc{Name: key}, "GetVpcFailed", err)
		return err
	}
	vpc := cachedVpc.DeepCopy()
	defer func() {
		if retErr != nil {
			_ = c.recordResourceError(vpc, "UpdateStatusFailed", retErr)
		}
	}()

	subnets, defaultSubnet, err := c.getVpcSubnets(vpc)
	if err != nil {
		klog.Error(err)
		return err
	}

	change := vpc.Status.DefaultLogicalSwitch != defaultSubnet

	vpc.Status.DefaultLogicalSwitch = defaultSubnet
	vpc.Status.Subnets = subnets

	if !vpc.Spec.BFDPort.IsEnabled() && !vpc.Status.BFDPort.IsEmpty() {
		vpc.Status.BFDPort.Clear()
	}
	vpc, err = c.patchVpcStatus(vpc, &cachedVpc.Status)
	if err != nil {
		klog.Error(err)
		return err
	}

	if len(vpc.Status.Subnets) == 0 {
		klog.Infof("vpc %s has no subnets, add to queue", vpc.Name)
		c.addOrUpdateVpcQueue.AddAfter(vpc.Name, 5*time.Second)
	}

	if change {
		for _, ns := range vpc.Spec.Namespaces {
			c.addNamespaceQueue.Add(ns)
		}
	}

	natGws, err := c.vpcNatGatewayLister.List(labels.Everything())
	if err != nil {
		klog.Error(err)
		return err
	}
	for _, gw := range natGws {
		if key == gw.Spec.Vpc {
			c.updateVpcSubnetQueue.Add(gw.Name)
		}
	}
	return nil
}

type VpcLoadBalancer struct {
	TCPLoadBalancer      string
	TCPSessLoadBalancer  string
	UDPLoadBalancer      string
	UDPSessLoadBalancer  string
	SctpLoadBalancer     string
	SctpSessLoadBalancer string
}

func (c *Controller) GenVpcLoadBalancer(vpcKey string) *VpcLoadBalancer {
	if vpcKey == c.config.ClusterRouter || vpcKey == "" {
		return &VpcLoadBalancer{
			TCPLoadBalancer:      c.config.ClusterTCPLoadBalancer,
			TCPSessLoadBalancer:  c.config.ClusterTCPSessionLoadBalancer,
			UDPLoadBalancer:      c.config.ClusterUDPLoadBalancer,
			UDPSessLoadBalancer:  c.config.ClusterUDPSessionLoadBalancer,
			SctpLoadBalancer:     c.config.ClusterSctpLoadBalancer,
			SctpSessLoadBalancer: c.config.ClusterSctpSessionLoadBalancer,
		}
	}
	return &VpcLoadBalancer{
		TCPLoadBalancer:      fmt.Sprintf("vpc-%s-tcp-load", vpcKey),
		TCPSessLoadBalancer:  fmt.Sprintf("vpc-%s-tcp-sess-load", vpcKey),
		UDPLoadBalancer:      fmt.Sprintf("vpc-%s-udp-load", vpcKey),
		UDPSessLoadBalancer:  fmt.Sprintf("vpc-%s-udp-sess-load", vpcKey),
		SctpLoadBalancer:     fmt.Sprintf("vpc-%s-sctp-load", vpcKey),
		SctpSessLoadBalancer: fmt.Sprintf("vpc-%s-sctp-sess-load", vpcKey),
	}
}

func (c *Controller) handleAddOrUpdateVpc(key string) (retErr error) {
	c.vpcKeyMutex.LockKey(key)
	defer func() { _ = c.vpcKeyMutex.UnlockKey(key) }()
	klog.Infof("handle add/update vpc %s", key)

	cachedVpc, err := c.vpcsLister.Get(key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		_ = c.recordResourceError(&kubeovnv1.Vpc{Name: key}, "GetVpcFailed", err)
		return err
	}
	defer func() {
		if retErr != nil {
			_ = c.recordResourceError(cachedVpc, "ReconcileFailed", retErr)
		}
	}()

	vpc, err := c.formatVpc(cachedVpc.DeepCopy())
	if err != nil {
		klog.Errorf("failed to format vpc %s: %v", key, err)
		return err
	}

	learnFromARPRequest := vpc.Spec.EnableExternal || len(vpc.Spec.VpcPeerings) != 0
	if !learnFromARPRequest {
		for _, subnetName := range vpc.Status.Subnets {
			subnet, err := c.subnetsLister.Get(subnetName)
			if err != nil {
				if k8serrors.IsNotFound(err) {
					continue
				}
				klog.Errorf("failed to get subnet %s for vpc %s: %v", subnetName, key, err)
				return err
			}
			if subnet.Spec.Vlan != "" && subnet.Spec.U2OInterconnection {
				learnFromARPRequest = true
				break
			}
		}
	}

	if err = c.createVpcRouter(key, learnFromARPRequest); err != nil {
		klog.Errorf("failed to create vpc router for vpc %s: %v", key, err)
		return err
	}

	var newPeers []string
	for _, peering := range vpc.Spec.VpcPeerings {
		if peering.LocalConnectIP == "" {
			err := fmt.Errorf("localConnectIP is required for vpc peering with %s, e.g. 169.254.0.1/30", peering.RemoteVpc)
			klog.Error(err)
			return err
		}
		if err = util.CheckCidrs(peering.LocalConnectIP); err != nil {
			klog.Errorf("invalid cidr %s", peering.LocalConnectIP)
			return err
		}

		newPeers = append(newPeers, peering.RemoteVpc)
		if err := c.OVNNbClient.CreatePeerRouterPort(vpc.Name, peering.RemoteVpc, peering.LocalConnectIP); err != nil {
			klog.Errorf("create peer router port for vpc %s, %v", vpc.Name, err)
			return err
		}
	}
	for _, oldPeer := range vpc.Status.VpcPeerings {
		if !slices.Contains(newPeers, oldPeer) {
			if err = c.OVNNbClient.DeleteLogicalRouterPort(fmt.Sprintf("%s-%s", vpc.Name, oldPeer)); err != nil {
				klog.Errorf("delete peer router port for vpc %s, %v", vpc.Name, err)
				return err
			}
		}
	}

	// handle static route
	var (
		staticExistedRoutes []*ovnnb.LogicalRouterStaticRoute
		staticTargetRoutes  []*kubeovnv1.StaticRoute
		staticRouteMapping  map[string][]*kubeovnv1.StaticRoute
		namedTableFallbacks []*kubeovnv1.StaticRoute
		externalIDs         = map[string]string{"vendor": util.CniTypeName}
	)

	// An independent NB row can already satisfy a named source route. Include
	// those rows for matching, but only manage routes with our vendor label.
	filter := externalIDs
	if vpc.Name != c.config.ClusterRouter && slices.ContainsFunc(vpc.Spec.StaticRoutes, isNamedSourceRouteSpec) {
		filter = nil
	}
	staticExistedRoutes, err = c.OVNNbClient.ListLogicalRouterStaticRoutes(vpc.Name, nil, nil, "", filter)
	if err != nil {
		klog.Errorf("failed to get vpc %s static route list, %v", vpc.Name, err)
		return err
	}

	var externalSubnet *kubeovnv1.Subnet
	externalSubnetExist := false
	externalSubnetGW := ""
	if c.config.EnableEipSnat {
		externalSubnet, err = c.subnetsLister.Get(c.config.ExternalGatewaySwitch)
		if err != nil {
			klog.Warningf("enable-eip-snat need external subnet %s to be exist: %v", c.config.ExternalGatewaySwitch, err)
		} else {
			if !externalSubnet.Spec.LogicalGateway {
				// logical gw external subnet can not access external
				externalSubnetExist = true
				externalSubnetGW = externalSubnet.Spec.Gateway
			} else {
				klog.Infof("default external subnet %s using logical gw", c.config.ExternalGatewaySwitch)
			}
		}
	}

	staticRouteMapping = c.getRouteTablesByVpc(vpc)
	staticTargetRoutes = vpc.Spec.StaticRoutes
	if vpc.Name == c.config.ClusterRouter {
		if _, ok := staticRouteMapping[util.MainRouteTable]; !ok {
			staticRouteMapping[util.MainRouteTable] = nil
		}

		joinSubnet, err := c.subnetsLister.Get(c.config.NodeSwitch)
		if err != nil {
			if !k8serrors.IsNotFound(err) {
				klog.Errorf("failed to get node switch subnet %s: %v", c.config.NodeSwitch, err)
				return err
			}
			c.addOrUpdateVpcQueue.AddAfter(vpc.Name, 1*time.Second)
			return nil
		}

		// Ensure the join subnet's OVN Logical Switch (and its LRP) has been created
		// before adding default routes. Otherwise, OVN northd will warn about unreachable next hops.
		if exist, err := c.OVNNbClient.LogicalSwitchExists(c.config.NodeSwitch); err != nil {
			klog.Errorf("failed to check logical switch %s existence: %v", c.config.NodeSwitch, err)
			return err
		} else if !exist {
			klog.Infof("logical switch %s not ready, requeue vpc %s", c.config.NodeSwitch, vpc.Name)
			c.addOrUpdateVpcQueue.AddAfter(vpc.Name, 1*time.Second)
			return nil
		}
		gatewayV4, gatewayV6 := util.SplitStringIP(joinSubnet.Spec.Gateway)
		if gatewayV4 != "" {
			for table := range staticRouteMapping {
				staticTargetRoutes = append(
					staticTargetRoutes,
					&kubeovnv1.StaticRoute{
						Policy:     kubeovnv1.PolicyDst,
						CIDR:       "0.0.0.0/0",
						NextHopIP:  gatewayV4,
						RouteTable: table,
					},
				)
			}
		}
		if gatewayV6 != "" {
			for table := range staticRouteMapping {
				staticTargetRoutes = append(
					staticTargetRoutes,
					&kubeovnv1.StaticRoute{
						Policy:     kubeovnv1.PolicyDst,
						CIDR:       "::/0",
						NextHopIP:  gatewayV6,
						RouteTable: table,
					},
				)
			}
		}
		if c.config.EnableEipSnat {
			cm, err := c.configMapsLister.ConfigMaps(c.config.ExternalGatewayConfigNS).Get(util.ExternalGatewayConfig)
			if err == nil {
				nextHop := cm.Data["external-gw-addr"]
				if nextHop == "" {
					if !externalSubnetExist {
						err = fmt.Errorf("failed to get external subnet %s", c.config.ExternalGatewaySwitch)
						klog.Error(err)
						return err
					}
					nextHop = externalSubnet.Spec.Gateway
					if nextHop == "" {
						err := fmt.Errorf("subnet %s has no gateway configuration", externalSubnet.Name)
						klog.Error(err)
						return err
					}
				}
				if strings.Contains(nextHop, "/") {
					nextHop = strings.Split(nextHop, "/")[0]
				}

				lr, err := c.OVNNbClient.GetLogicalRouter(vpc.Name, false)
				if err != nil {
					klog.Errorf("failed to get logical router %s: %v", vpc.Name, err)
					return err
				}

				for _, nat := range lr.Nat {
					info, err := c.OVNNbClient.GetNATByUUID(nat)
					if err != nil {
						klog.Errorf("failed to get nat ip info for vpc %s, %v", vpc.Name, err)
						return err
					}
					if info.LogicalIP != "" {
						for table := range staticRouteMapping {
							staticTargetRoutes = append(
								staticTargetRoutes,
								&kubeovnv1.StaticRoute{
									Policy:     kubeovnv1.PolicySrc,
									CIDR:       info.LogicalIP,
									NextHopIP:  nextHop,
									RouteTable: table,
								},
							)
						}
					}
				}
			}
		}
	} else {
		subnets, err := c.subnetsLister.List(labels.Everything())
		if err != nil {
			klog.Error(err)
			return err
		}
		configuredPrefixes := configuredSourceRoutePrefixes(vpc.Spec.StaticRoutes)
		// A subnet prefix may be using an explicit route or an inactive VLAN
		// table. Neither needs a fallback, but both can have independent rows.
		keepFallback := make(map[sourceRoutePrefix]bool)
		for _, subnet := range subnets {
			if subnet.Spec.Vpc != key {
				continue
			}
			table, err := c.subnetFallbackRouteTable(subnet)
			if err != nil {
				return err
			}
			if table == util.MainRouteTable {
				staticTargetRoutes = append(staticTargetRoutes, subnetSourceFallbackRoutes(subnet, table, configuredPrefixes)...)
			} else {
				for _, route := range subnetSourceFallbackRoutes(subnet, table, nil) {
					prefix := newSourceRoutePrefix(table, route.CIDR)
					_, configured := configuredPrefixes[prefix]
					keepFallback[prefix] = !configured
					if !configured {
						namedTableFallbacks = append(namedTableFallbacks, route)
					}
				}
			}
			if table != subnet.Spec.RouteTable && subnet.Spec.RouteTable != util.MainRouteTable {
				for _, route := range subnetSourceFallbackRoutes(subnet, subnet.Spec.RouteTable, nil) {
					keepFallback[newSourceRoutePrefix(route.RouteTable, route.CIDR)] = false
				}
			}
		}
		if err := c.reconcileNamedVpcSourceRoutes(vpc.Name, staticExistedRoutes, vpc.Spec.StaticRoutes, keepFallback); err != nil {
			return err
		}
		staticExistedRoutes = slices.DeleteFunc(staticExistedRoutes, func(route *ovnnb.LogicalRouterStaticRoute) bool {
			return route.ExternalIDs["vendor"] != util.CniTypeName || isNamedSourceRoute(route)
		})
		staticTargetRoutes = slices.DeleteFunc(slices.Clone(staticTargetRoutes), isNamedSourceRouteSpec)
	}

	routeNeedDel, routeNeedAdd := diffStaticRoute(staticExistedRoutes, staticTargetRoutes)

	for _, item := range routeNeedDel {
		klog.Infof("vpc %s del static route: %+v", vpc.Name, item)
		policy := convertPolicy(item.Policy)
		if err = c.OVNNbClient.DeleteLogicalRouterStaticRoute(vpc.Name, &item.RouteTable, &policy, item.CIDR, item.NextHopIP); err != nil {
			klog.Errorf("del vpc %s static route failed, %v", vpc.Name, err)
			return err
		}
	}

	for _, item := range routeNeedAdd {
		if item.BfdID != "" {
			klog.Infof("vpc %s add static ecmp route: %+v", vpc.Name, item)
			if err = c.OVNNbClient.AddLogicalRouterStaticRoute(
				vpc.Name, item.RouteTable, convertPolicy(item.Policy), item.CIDR, &item.BfdID, externalIDs, item.NextHopIP,
			); err != nil {
				klog.Errorf("failed to add bfd static route to vpc %s , %v", vpc.Name, err)
				return err
			}
		} else {
			klog.Infof("vpc %s add static route: %+v", vpc.Name, item)
			if err = c.OVNNbClient.AddLogicalRouterStaticRoute(
				vpc.Name, item.RouteTable, convertPolicy(item.Policy), item.CIDR, nil, externalIDs, item.NextHopIP,
			); err != nil {
				klog.Errorf("failed to add normal static route to vpc %s , %v", vpc.Name, err)
				return err
			}
		}
	}

	if len(namedTableFallbacks) != 0 {
		if err := c.reconcileNamedTableSourceFallbacks(vpc.Name, nil, namedTableFallbacks, nil); err != nil {
			return err
		}
	}

	// handle policy route
	var (
		policyRouteExisted, policyRouteNeedDel, policyRouteNeedAdd []*kubeovnv1.PolicyRoute
		policyRouteLogical                                         []*ovnnb.LogicalRouterPolicy
	)

	if vpc.Name == c.config.ClusterRouter {
		lastPolicies, _ := c.vpcLastPoliciesMap.Load(vpc.Name)
		policyRouteExisted = reversePolicies(lastPolicies)
		// diff list
		policyRouteNeedDel, policyRouteNeedAdd = diffPolicyRouteWithExisted(policyRouteExisted, vpc.Spec.PolicyRoutes)
	} else {
		policyRouteLogical, err = c.OVNNbClient.ListLogicalRouterPolicies(vpc.Name, -1, nil, true)
		if err != nil {
			klog.Errorf("failed to get vpc %s policy route list, %v", vpc.Name, err)
			return err
		}
		// diff vpc policy route
		policyRouteNeedDel, policyRouteNeedAdd = diffPolicyRouteWithLogical(policyRouteLogical, vpc.Spec.PolicyRoutes)
	}
	// delete policies non-exist
	for _, item := range policyRouteNeedDel {
		klog.Infof("delete policy route for router: %s, priority: %d, match %s", vpc.Name, item.Priority, item.Match)
		if err = c.OVNNbClient.DeleteLogicalRouterPolicy(vpc.Name, item.Priority, item.Match); err != nil {
			klog.Errorf("del vpc %s policy route failed, %v", vpc.Name, err)
			return err
		}
	}
	// add new policies
	for _, item := range policyRouteNeedAdd {
		klog.Infof("add policy route for router: %s, match %s, action %s, nexthop %s, externalID %v", vpc.Name, item.Match, string(item.Action), item.NextHopIP, externalIDs)
		if err = c.addPolicyRouteToVpc(vpc.Name, item, externalIDs); err != nil {
			return err
		}
	}

	vpcSubnets, defaultSubnet, err := c.getVpcSubnets(vpc)
	if err != nil {
		klog.Error(err)
		return err
	}

	originalStatus := vpc.Status.DeepCopy()
	vpc.Status.Subnets = vpcSubnets
	vpc.Status.DefaultLogicalSwitch = defaultSubnet
	vpc.Status.Router = key
	vpc.Status.Standby = true
	vpc.Status.VpcPeerings = newPeers
	vpc, err = c.patchVpcStatus(vpc, originalStatus)
	if err != nil {
		klog.Error(err)
		return err
	}

	if len(vpc.Annotations) != 0 && strings.ToLower(vpc.Annotations[util.VpcLbAnnotation]) == "on" {
		if err = c.createVpcLb(vpc); err != nil {
			klog.Error(err)
			return err
		}
	} else if err = c.deleteVpcLb(vpc); err != nil {
		klog.Error(err)
		return err
	}

	subnets, err := c.subnetsLister.List(labels.Everything())
	if err != nil {
		klog.Error(err)
		return err
	}
	for _, subnet := range subnets {
		if subnet.Spec.Vpc == key {
			// Accelerate subnet update when vpc config is updated.
			// In case VPC not set namespaces, subnet will backoff and may take long time to back to ready.
			if subnet.Status.IsNotReady() {
				c.enqueueSubnetReconcile(subnet.Name)
			}
		}
	}

	if vpc.Spec.EnableExternal || vpc.Status.EnableExternal {
		if err = c.handleUpdateVpcExternal(cachedVpc, externalSubnetExist, externalSubnetGW); err != nil {
			klog.Errorf("failed to handle update external subnet for vpc %s, %v", key, err)
			return err
		}
	}

	originalStatus = vpc.Status.DeepCopy()
	bfdPortName, bfdPortNodes, err := c.reconcileVpcBfdLRP(vpc)
	if err != nil {
		klog.Error(err)
		return err
	}
	if vpc.Spec.BFDPort == nil || !vpc.Spec.BFDPort.Enabled {
		vpc.Status.BFDPort = kubeovnv1.BFDPortStatus{}
	} else {
		vpc.Status.BFDPort = kubeovnv1.BFDPortStatus{
			Name:  bfdPortName,
			IP:    strings.Join(util.SplitTrimmed(vpc.Spec.BFDPort.IP, ","), ","),
			Nodes: bfdPortNodes,
		}
	}
	if vpc, err = c.patchVpcStatus(vpc, originalStatus); err != nil {
		klog.Error(err)
		return err
	}
	c.recordResourceEvent(vpc, v1.EventTypeNormal, "ReconcileSuccess",
		fmt.Sprintf("Vpc %s reconciled successfully", vpc.Name))

	return nil
}

func (c *Controller) handleUpdateVpcExternal(vpc *kubeovnv1.Vpc, defaultExternalSubnetExist bool, externalSubnetGW string) error {
	if c.config.EnableEipSnat && vpc.Name == util.DefaultVpc {
		klog.Infof("external_gw handle ovn default external gw %s", vpc.Name)
		return nil
	}

	if !vpc.Spec.EnableExternal && !vpc.Status.EnableExternal {
		return nil
	}

	// Compute the desired set of external subnets for this VPC.
	var desiredSubnets []string
	if vpc.Spec.EnableExternal {
		switch {
		case len(vpc.Spec.ExtraExternalSubnets) > 0:
			seen := make(map[string]struct{}, len(vpc.Spec.ExtraExternalSubnets))
			for _, s := range vpc.Spec.ExtraExternalSubnets {
				if _, ok := seen[s]; !ok {
					seen[s] = struct{}{}
					desiredSubnets = append(desiredSubnets, s)
				}
			}
		case defaultExternalSubnetExist:
			desiredSubnets = []string{c.config.ExternalGatewaySwitch}
		default:
			err := fmt.Errorf("failed to get external subnet for enable external vpc %s", vpc.Name)
			klog.Error(err)
			return err
		}
	}

	// Determine actually connected subnets by checking OVN NB for existing LRPs.
	// Candidates: default subnet + anything previously or currently desired.
	seen := map[string]struct{}{c.config.ExternalGatewaySwitch: {}}
	candidates := []string{c.config.ExternalGatewaySwitch}
	for _, s := range append(vpc.Status.ExtraExternalSubnets, vpc.Spec.ExtraExternalSubnets...) {
		if _, ok := seen[s]; !ok {
			seen[s] = struct{}{}
			candidates = append(candidates, s)
		}
	}
	var actualSubnets []string
	for _, subnet := range candidates {
		lrpName := fmt.Sprintf("%s-%s", vpc.Name, subnet)
		lrp, err := c.OVNNbClient.GetLogicalRouterPort(lrpName, true)
		if err != nil {
			klog.Errorf("failed to check lrp %s: %v", lrpName, err)
			return err
		}
		if lrp != nil {
			actualSubnets = append(actualSubnets, subnet)
		}
	}

	// Connect subnets that are desired but not yet connected.
	for _, subnet := range desiredSubnets {
		if !slices.Contains(actualSubnets, subnet) {
			klog.Infof("connect external subnet %s with vpc %s", subnet, vpc.Name)
			if err := c.handleAddVpcExternalSubnet(vpc.Name, subnet); err != nil {
				klog.Errorf("failed to add external subnet %s connection for vpc %s: %v", subnet, vpc.Name, err)
				return err
			}
		}
	}

	// Disconnect subnets that are connected but no longer desired.
	for _, subnet := range actualSubnets {
		if !slices.Contains(desiredSubnets, subnet) {
			klog.Infof("disconnect external subnet %s from vpc %s", subnet, vpc.Name)
			if err := c.handleDelVpcExternalSubnet(vpc.Name, subnet); err != nil {
				klog.Errorf("failed to delete external subnet %s connection for vpc %s: %v", subnet, vpc.Name, err)
				return err
			}
		}
	}

	// Reconcile gateway chassis for every desired subnet so that new or removed
	// external-gateway nodes are reflected in the LRP binding immediately.
	for _, subnet := range desiredSubnets {
		if err := c.reconcileVpcExternalSubnetChassis(vpc.Name, subnet); err != nil {
			klog.Errorf("failed to reconcile chassis for vpc %s subnet %s: %v", vpc.Name, subnet, err)
			return err
		}
	}

	// custom vpc enable bfd
	if vpc.Spec.EnableBfd && vpc.Name != util.DefaultVpc && defaultExternalSubnetExist {
		// create bfd between lrp and physical switch gw
		// bfd status down means the current LRP binding lost external network connectivity
		// should switch lrp to another node
		lrpEipName := fmt.Sprintf("%s-%s", vpc.Name, c.config.ExternalGatewaySwitch)
		v4ExtGw, _ := util.SplitStringIP(externalSubnetGW)
		// TODO: dualstack
		if _, err := c.OVNNbClient.CreateBFD(lrpEipName, v4ExtGw, c.config.BfdMinRx, c.config.BfdMinTx, c.config.BfdDetectMult, nil); err != nil {
			klog.Error(err)
			return err
		}
	}

	if !vpc.Spec.EnableBfd && vpc.Status.EnableBfd {
		lrpEipName := fmt.Sprintf("%s-%s", vpc.Name, c.config.ExternalGatewaySwitch)
		if err := c.OVNNbClient.DeleteBFDByDstIP(lrpEipName, ""); err != nil {
			klog.Error(err)
			return err
		}
		if err := c.handleDeleteVpcStaticRoute(vpc.Name); err != nil {
			klog.Errorf("failed to delete bfd route for vpc %s, error %v", vpc.Name, err)
			return err
		}
	}

	if err := c.updateVpcExternalStatus(vpc.Name); err != nil {
		klog.Errorf("failed to update vpc external subnets status, %v", err)
		return err
	}
	return nil
}

// reconcileVpcExternalSubnetChassis keeps the gateway_chassis list of the LRP
// connecting vpcName to subnet in sync with the current external-gateway nodes: it adds chassis
// for newly-labelled nodes, removes chassis for nodes that stopped being gateways, and reconciles
// their priority order so the active gateway stays spread deterministically across VPCs.
func (c *Controller) reconcileVpcExternalSubnetChassis(vpcName, subnet string) error {
	lrpName := fmt.Sprintf("%s-%s", vpcName, subnet)

	gwNodes, err := c.nodesLister.List(externalGatewayNodeSelector)
	if err != nil {
		return fmt.Errorf("failed to list external gw nodes: %w", err)
	}

	desiredChassis := make([]string, 0, len(gwNodes))
	anyNodeSkipped := false
	for _, node := range gwNodes {
		annoChassisName := node.Annotations[util.ChassisAnnotation]
		if annoChassisName == "" {
			klog.Warningf("node %s has no chassis annotation, skipping for lrp %s", node.Name, lrpName)
			anyNodeSkipped = true
			continue
		}
		chassis, err := c.OVNSbClient.GetChassis(annoChassisName, true)
		if err != nil {
			return fmt.Errorf("failed to get chassis %s for node %s: %w", annoChassisName, node.Name, err)
		}
		if chassis == nil {
			klog.Warningf("chassis %s for node %s not found in SB, skipping for lrp %s", annoChassisName, node.Name, lrpName)
			anyNodeSkipped = true
			continue
		}
		desiredChassis = append(desiredChassis, chassis.Name)
	}

	// Keep the same deterministic ordering as LRP creation (handleAddVpcExternalSubnet) so that
	// the priority of newly added chassis entries spreads the active gateway node across VPCs
	// instead of following the unordered node lister output.
	sort.Slice(desiredChassis, func(i, j int) bool {
		return util.Sha256Hash([]byte(vpcName+desiredChassis[i])) < util.Sha256Hash([]byte(vpcName+desiredChassis[j]))
	})

	// Do not remove chassis while a gateway node is temporarily missing its annotation or SB entry.
	if anyNodeSkipped {
		if len(desiredChassis) == 0 {
			return nil
		}
		if err := c.OVNNbClient.CreateGatewayChassises(lrpName, desiredChassis...); err != nil {
			return fmt.Errorf("failed to add gateway chassis for lrp %s: %w", lrpName, err)
		}
		return nil
	}

	if err := c.OVNNbClient.ReconcileGatewayChassises(lrpName, desiredChassis); err != nil {
		return fmt.Errorf("failed to reconcile gateway chassis for lrp %s: %w", lrpName, err)
	}
	return nil
}

func (c *Controller) reconcileVpcBfdLRP(vpc *kubeovnv1.Vpc) (string, []string, error) {
	portName := "bfd@" + vpc.Name
	if vpc.Spec.BFDPort == nil || !vpc.Spec.BFDPort.Enabled {
		if err := c.OVNNbClient.ReconcileBFDLogicalRouterPort(vpc.Name, portName, nil, nil, false); err != nil {
			err = fmt.Errorf("failed to delete BFD port resources %s: %w", portName, err)
			klog.Error(err)
			return portName, nil, err
		}
		return portName, nil, nil
	}

	var err error
	chassisCount := 3
	selector := labels.Everything()
	if vpc.Spec.BFDPort.NodeSelector != nil {
		chassisCount = math.MaxInt
		if selector, err = metav1.LabelSelectorAsSelector(vpc.Spec.BFDPort.NodeSelector); err != nil {
			err = fmt.Errorf("failed to parse node selector %q: %w", vpc.Spec.BFDPort.NodeSelector.String(), err)
			klog.Error(err)
			return portName, nil, err
		}
	}

	nodes, err := c.nodesLister.List(selector)
	if err != nil {
		err = fmt.Errorf("failed to list nodes with selector %q: %w", vpc.Spec.BFDPort.NodeSelector, err)
		klog.Error(err)
		return portName, nil, err
	}
	if len(nodes) == 0 {
		klog.Warningf("no nodes found by selector %q for BFD LRP %s, clearing HA chassis group", selector.String(), portName)
	}

	nodeNames := make([]string, 0, len(nodes))
	chassisCount = min(chassisCount, len(nodes))
	chassisNames := make([]string, 0, chassisCount)
	for _, node := range nodes[:chassisCount] {
		chassis, err := c.OVNSbClient.GetChassisByHost(node.Name)
		if err != nil {
			err = fmt.Errorf("failed to get chassis of node %s: %w", node.Name, err)
			klog.Error(err)
			return portName, nil, err
		}
		chassisNames = append(chassisNames, chassis.Name)
		nodeNames = append(nodeNames, node.Name)
	}

	networks := util.SplitTrimmed(vpc.Spec.BFDPort.IP, ",")
	if err = c.OVNNbClient.ReconcileBFDLogicalRouterPort(vpc.Name, portName, networks, chassisNames, true); err != nil {
		klog.Error(err)
		return portName, nil, err
	}

	return portName, nodeNames, nil
}

func (c *Controller) addPolicyRouteToVpc(vpcName string, policy *kubeovnv1.PolicyRoute, externalIDs map[string]string) error {
	var (
		nextHops []string
		err      error
	)

	if policy.NextHopIP != "" {
		nextHops = util.SplitTrimmed(policy.NextHopIP, ",")
	}

	if err = c.OVNNbClient.AddLogicalRouterPolicy(vpcName, policy.Priority, policy.Match, string(policy.Action), nextHops, nil, externalIDs); err != nil {
		klog.Errorf("add policy route to vpc %s failed, %v", vpcName, err)
		return err
	}
	return nil
}

func buildExternalIDsMapKey(match, action string, priority int) string {
	return fmt.Sprintf("%s-%s-%d", match, action, priority)
}

func (c *Controller) batchAddPolicyRouteToVpc(name string, policies []*kubeovnv1.PolicyRoute, externalIDs map[string]map[string]string) error {
	if len(policies) == 0 {
		return nil
	}
	start := time.Now()
	routerPolicies := make([]*ovnnb.LogicalRouterPolicy, 0, len(policies))
	for _, policy := range policies {
		var nextHops []string
		if policy.NextHopIP != "" {
			nextHops = util.SplitTrimmed(policy.NextHopIP, ",")
		}
		routerPolicies = append(routerPolicies, &ovnnb.LogicalRouterPolicy{
			Priority:    policy.Priority,
			Nexthops:    nextHops,
			Action:      string(policy.Action),
			Match:       policy.Match,
			ExternalIDs: externalIDs[buildExternalIDsMapKey(policy.Match, string(policy.Action), policy.Priority)],
		})
	}

	if err := c.OVNNbClient.BatchAddLogicalRouterPolicy(name, routerPolicies...); err != nil {
		klog.Errorf("batch add policy route to vpc %s failed, %v", name, err)
		return err
	}
	klog.Infof("take to %v batch add policy route to vpc %s policies %d", time.Since(start), name, len(policies))
	return nil
}

func (c *Controller) deletePolicyRouteFromVpc(vpcName string, priority int, match string) error {
	if err := c.OVNNbClient.DeleteLogicalRouterPolicy(vpcName, priority, match); err != nil {
		klog.Error(err)
		return err
	}
	return nil
}

func (c *Controller) batchDeletePolicyRouteFromVpc(name string, policies []*kubeovnv1.PolicyRoute) error {
	start := time.Now()
	routerPolicies := make([]*ovnnb.LogicalRouterPolicy, 0, len(policies))
	for _, policy := range policies {
		routerPolicies = append(routerPolicies, &ovnnb.LogicalRouterPolicy{
			Priority: policy.Priority,
			Match:    policy.Match,
		})
	}

	if err := c.OVNNbClient.BatchDeleteLogicalRouterPolicy(name, routerPolicies); err != nil {
		return err
	}
	klog.V(3).Infof("take to %v batch delete policy route from vpc %s policies %d", time.Since(start), name, len(policies))
	return nil
}

func (c *Controller) addStaticRouteToVpc(name string, route *kubeovnv1.StaticRoute) error {
	externalIDs := map[string]string{"vendor": util.CniTypeName}
	if route.BfdID != "" {
		klog.Infof("vpc %s add static ecmp route: %+v", name, route)
		if err := c.OVNNbClient.AddLogicalRouterStaticRoute(
			name, route.RouteTable, convertPolicy(route.Policy), route.CIDR, &route.BfdID, externalIDs, route.NextHopIP,
		); err != nil {
			klog.Errorf("failed to add bfd static route to vpc %s , %v", name, err)
			return err
		}
	} else {
		klog.Infof("vpc %s add static route: %+v", name, route)
		if err := c.OVNNbClient.AddLogicalRouterStaticRoute(
			name, route.RouteTable, convertPolicy(route.Policy), route.CIDR, nil, externalIDs, route.NextHopIP,
		); err != nil {
			klog.Errorf("failed to add normal static route to vpc %s , %v", name, err)
			return err
		}
	}
	return nil
}

func (c *Controller) deleteStaticRouteFromVpc(name, table, cidr, nextHop string, policy kubeovnv1.RoutePolicy) error {
	var (
		policyStr string
		err       error
	)

	policyStr = convertPolicy(policy)
	if err = c.OVNNbClient.DeleteLogicalRouterStaticRoute(name, &table, &policyStr, cidr, nextHop); err != nil {
		klog.Errorf("del vpc %s static route failed, %v", name, err)
		return err
	}

	return nil
}

func (c *Controller) batchDeleteStaticRouteFromVpc(name string, staticRoutes []*kubeovnv1.StaticRoute) error {
	start := time.Now()
	routeCount := len(staticRoutes)
	delRoutes := make([]*ovnnb.LogicalRouterStaticRoute, 0, routeCount)
	for _, sr := range staticRoutes {
		policyStr := convertPolicy(sr.Policy)
		newRoute := &ovnnb.LogicalRouterStaticRoute{
			RouteTable: sr.RouteTable,
			Nexthop:    sr.NextHopIP,
			Policy:     &policyStr,
			IPPrefix:   sr.CIDR,
		}
		delRoutes = append(delRoutes, newRoute)
	}
	if err := c.OVNNbClient.BatchDeleteLogicalRouterStaticRoute(name, delRoutes); err != nil {
		klog.Errorf("batch del vpc %s static route %d failed, %v", name, routeCount, err)
		return err
	}
	klog.V(3).Infof("take to %v batch delete static route from vpc %s static routes %d", time.Since(start), name, len(delRoutes))
	return nil
}

func diffPolicyRouteWithExisted(exists, target []*kubeovnv1.PolicyRoute) ([]*kubeovnv1.PolicyRoute, []*kubeovnv1.PolicyRoute) {
	var (
		dels, adds []*kubeovnv1.PolicyRoute
		existsMap  map[string]*kubeovnv1.PolicyRoute
		key        string
		ok         bool
	)

	existsMap = make(map[string]*kubeovnv1.PolicyRoute, len(exists))
	for _, item := range exists {
		existsMap[getPolicyRouteItemKey(item)] = item
	}
	// load policies to add
	for _, item := range target {
		key = getPolicyRouteItemKey(item)

		if _, ok = existsMap[key]; ok {
			delete(existsMap, key)
		} else {
			adds = append(adds, item)
		}
	}
	// load policies to delete
	for _, item := range existsMap {
		dels = append(dels, item)
	}
	return dels, adds
}

func diffPolicyRouteWithLogical(exists []*ovnnb.LogicalRouterPolicy, target []*kubeovnv1.PolicyRoute) ([]*kubeovnv1.PolicyRoute, []*kubeovnv1.PolicyRoute) {
	var (
		dels, adds []*kubeovnv1.PolicyRoute
		existsMap  map[string]*kubeovnv1.PolicyRoute
		key        string
		ok         bool
	)
	existsMap = make(map[string]*kubeovnv1.PolicyRoute, len(exists))

	for _, item := range exists {
		if item.ExternalIDs["vpc-egress-gateway"] != "" || item.ExternalIDs["subnet"] != "" ||
			item.ExternalIDs["isU2ORoutePolicy"] == "true" {
			continue
		}
		policy := &kubeovnv1.PolicyRoute{
			Priority:  item.Priority,
			Match:     item.Match,
			Action:    kubeovnv1.PolicyRouteAction(item.Action),
			NextHopIP: getLogicalPolicyNextHopKey(item),
		}
		existsMap[getPolicyRouteItemKey(policy)] = policy
	}

	for _, item := range target {
		key = getPolicyRouteItemKey(item)

		if _, ok = existsMap[key]; ok {
			delete(existsMap, key)
		} else {
			adds = append(adds, item)
		}
	}

	for _, item := range existsMap {
		dels = append(dels, item)
	}
	return dels, adds
}

func getPolicyRouteItemKey(item *kubeovnv1.PolicyRoute) (key string) {
	return fmt.Sprintf("%d:%s:%s:%s", item.Priority, item.Match, item.Action, normalizePolicyRouteNextHops(item.NextHopIP))
}

func getLogicalPolicyNextHopKey(item *ovnnb.LogicalRouterPolicy) string {
	if len(item.Nexthops) > 0 {
		return normalizePolicyRouteNextHops(strings.Join(item.Nexthops, ","))
	}
	if item.Nexthop != nil {
		return normalizePolicyRouteNextHops(*item.Nexthop)
	}
	return ""
}

func normalizePolicyRouteNextHops(nextHopIP string) string {
	if nextHopIP == "" {
		return ""
	}

	nextHops := make([]string, 0)
	for nextHop := range strings.SplitSeq(nextHopIP, ",") {
		nextHop = strings.TrimSpace(nextHop)
		if nextHop != "" {
			nextHops = append(nextHops, nextHop)
		}
	}
	if len(nextHops) == 0 {
		return ""
	}

	slices.Sort(nextHops)
	return strings.Join(nextHops, ",")
}

func isNamedSourceRoute(route *ovnnb.LogicalRouterStaticRoute) bool {
	return route.RouteTable != util.MainRouteTable && route.Policy != nil && *route.Policy == ovnnb.LogicalRouterStaticRoutePolicySrcIP
}

func isNamedSourceRouteSpec(route *kubeovnv1.StaticRoute) bool {
	return route.RouteTable != util.MainRouteTable && route.Policy == kubeovnv1.PolicySrc
}

// A vendor label alone doesn't establish ownership. Older controller-created
// BFD rows also have the symmetric reply option.
func isLegacyVpcSourceRoute(route *ovnnb.LogicalRouterStaticRoute) bool {
	if len(route.ExternalIDs) != 1 || route.ExternalIDs["vendor"] != util.CniTypeName || route.OutputPort != nil || len(route.SelectionFields) != 0 {
		return false
	}
	if route.BFD != nil {
		return len(route.Options) == 1 && route.Options[util.StaticRouteBfdEcmp] == "true"
	}
	return len(route.Options) == 0
}

// Reconcile named source routes by row. The generic route diff and the
// replace-by-prefix writer cannot distinguish independent ECMP next hops.
func (c *Controller) reconcileNamedVpcSourceRoutes(name string, existing []*ovnnb.LogicalRouterStaticRoute, configured []*kubeovnv1.StaticRoute, keepFallback map[sourceRoutePrefix]bool) error {
	type routeKey struct {
		sourceRoutePrefix
		nextHop string
		bfd     string
	}
	desired := make(map[routeKey]*kubeovnv1.StaticRoute)
	for _, route := range configured {
		if isNamedSourceRouteSpec(route) {
			key := routeKey{newSourceRoutePrefix(route.RouteTable, route.CIDR), route.NextHopIP, route.BfdID}
			desired[key] = route
		}
	}
	byKey := make(map[routeKey][]*ovnnb.LogicalRouterStaticRoute)
	for _, route := range existing {
		if !isNamedSourceRoute(route) {
			continue
		}
		key := routeKey{sourceRoutePrefix: newSourceRoutePrefix(route.RouteTable, route.IPPrefix), nextHop: route.Nexthop}
		if route.BFD != nil {
			key.bfd = *route.BFD
		}
		byKey[key] = append(byKey[key], route)
	}

	for key, rows := range byKey {
		if _, declared := desired[key]; declared {
			delete(desired, key)
			// Do not claim one of several indistinguishable matches.
			if len(rows) == 1 {
				if err := c.adoptNamedVpcSourceRoute(rows[0]); err != nil {
					return err
				}
			}
			continue
		}
		fallback, subnet := keepFallback[key.sourceRoutePrefix]
		for _, row := range rows {
			if row.ExternalIDs["vendor"] != util.CniTypeName {
				continue
			}
			if row.ExternalIDs[namedSourceRouteOwner] != namedSourceRouteVpc {
				// A subnet may still have other declared next hops. Only
				// retire its own fallback when the prefix no longer needs it.
				if subnet && (fallback || !isNamedTableSubnetFallback(row)) {
					continue
				}
				// Keep cleaning up old client routes outside subnet prefixes.
				if !subnet && row.ExternalIDs[namedSourceRouteOwner] != namedSourceRouteSubnet && !isLegacyVpcSourceRoute(row) {
					continue
				}
			}
			if err := c.OVNNbClient.DeleteLogicalRouterStaticRouteByUUID(name, row.UUID); err != nil {
				return err
			}
		}
	}
	if len(desired) == 0 {
		return nil
	}
	missing := make([]*ovnnb.LogicalRouterStaticRoute, 0, len(desired))
	for _, route := range desired {
		row := &ovnnb.LogicalRouterStaticRoute{
			UUID:        ovsclient.NamedUUID(),
			Policy:      new(ovnnb.LogicalRouterStaticRoutePolicySrcIP),
			IPPrefix:    route.CIDR,
			Nexthop:     route.NextHopIP,
			RouteTable:  route.RouteTable,
			ExternalIDs: map[string]string{"vendor": util.CniTypeName, namedSourceRouteOwner: namedSourceRouteVpc},
		}
		if route.BfdID != "" {
			row.BFD = &route.BfdID
			row.Options = map[string]string{util.StaticRouteBfdEcmp: "true"}
		}
		missing = append(missing, row)
	}
	return c.OVNNbClient.CreateLogicalRouterStaticRoutes(name, missing...)
}

func (c *Controller) adoptNamedVpcSourceRoute(row *ovnnb.LogicalRouterStaticRoute) error {
	if row.ExternalIDs["vendor"] != util.CniTypeName || (row.ExternalIDs[namedSourceRouteOwner] != namedSourceRouteSubnet && !isLegacyVpcSourceRoute(row)) {
		return nil
	}
	updated := *row
	updated.ExternalIDs = maps.Clone(row.ExternalIDs)
	updated.ExternalIDs[namedSourceRouteOwner] = namedSourceRouteVpc
	return c.OVNNbClient.UpdateLogicalRouterStaticRoute(&updated, &updated.ExternalIDs)
}

func diffStaticRoute(exist []*ovnnb.LogicalRouterStaticRoute, target []*kubeovnv1.StaticRoute) (routeNeedDel, routeNeedAdd []*kubeovnv1.StaticRoute) {
	existRouteMap := make(map[string]*kubeovnv1.StaticRoute, len(exist))
	for _, item := range exist {
		policy := kubeovnv1.PolicyDst
		if item.Policy != nil && *item.Policy == ovnnb.LogicalRouterStaticRoutePolicySrcIP {
			policy = kubeovnv1.PolicySrc
		}
		route := &kubeovnv1.StaticRoute{
			Policy:     policy,
			CIDR:       item.IPPrefix,
			NextHopIP:  item.Nexthop,
			RouteTable: item.RouteTable,
			ECMPMode:   util.StaticRouteBfdEcmp,
		}
		if item.BFD != nil {
			route.BfdID = *item.BFD
		}
		existRouteMap[getStaticRouteItemKey(route)] = route
	}

	for _, item := range target {
		key := getStaticRouteItemKey(item)
		if _, ok := existRouteMap[key]; ok {
			delete(existRouteMap, key)
		} else {
			routeNeedAdd = append(routeNeedAdd, item)
		}
	}
	for _, item := range existRouteMap {
		routeNeedDel = append(routeNeedDel, item)
	}
	return routeNeedDel, routeNeedAdd
}

func getStaticRouteItemKey(item *kubeovnv1.StaticRoute) string {
	var key string
	if item.Policy == kubeovnv1.PolicyDst {
		key = fmt.Sprintf("%s:dst:%s=>%s", item.RouteTable, item.CIDR, item.NextHopIP)
	} else {
		key = fmt.Sprintf("%s:src:%s=>%s", item.RouteTable, item.CIDR, item.NextHopIP)
	}
	return key
}

func (c *Controller) formatVpc(vpc *kubeovnv1.Vpc) (*kubeovnv1.Vpc, error) {
	var changed bool
	for _, item := range vpc.Spec.StaticRoutes {
		// check policy
		if item.Policy == "" {
			item.Policy = kubeovnv1.PolicyDst
			changed = true
		}
		if item.Policy != kubeovnv1.PolicyDst && item.Policy != kubeovnv1.PolicySrc {
			return nil, fmt.Errorf("unknown policy type: %q", item.Policy)
		}
		// check cidr
		if strings.Contains(item.CIDR, "/") {
			if _, _, err := net.ParseCIDR(item.CIDR); err != nil {
				return nil, fmt.Errorf("invalid cidr %q: %w", item.CIDR, err)
			}
		} else if ip := net.ParseIP(item.CIDR); ip == nil {
			return nil, fmt.Errorf("invalid ip %q", item.CIDR)
		}
		// check next hop ip
		if ip := net.ParseIP(item.NextHopIP); ip == nil {
			return nil, fmt.Errorf("invalid next hop ip %q", item.NextHopIP)
		}
	}

	for _, route := range vpc.Spec.PolicyRoutes {
		if route.Action != kubeovnv1.PolicyRouteActionReroute {
			if route.NextHopIP != "" {
				route.NextHopIP = ""
				changed = true
			}
		} else {
			// ecmp policy route may reroute to multiple next hop ips
			for ipStr := range strings.SplitSeq(route.NextHopIP, ",") {
				if ip := net.ParseIP(ipStr); ip == nil {
					err := fmt.Errorf("invalid next hop ips: %s", route.NextHopIP)
					klog.Error(err)
					return nil, err
				}
			}
		}
	}

	if vpc.DeletionTimestamp.IsZero() && !slices.Contains(vpc.GetFinalizers(), util.KubeOVNControllerFinalizer) {
		controllerutil.AddFinalizer(vpc, util.KubeOVNControllerFinalizer)
		changed = true
	}

	if !vpc.DeletionTimestamp.IsZero() && len(vpc.Status.Subnets) == 0 {
		controllerutil.RemoveFinalizer(vpc, util.KubeOVNControllerFinalizer)
		changed = true
	}

	if changed {
		newVpc, err := c.config.KubeOvnClient.KubeovnV1().Vpcs().Update(context.Background(), vpc, metav1.UpdateOptions{})
		if err != nil {
			klog.Errorf("failed to update vpc %s: %v", vpc.Name, err)
			return nil, err
		}
		return newVpc, nil
	}

	return vpc, nil
}

func convertPolicies(list []*kubeovnv1.PolicyRoute) string {
	if list == nil {
		return ""
	}

	var (
		res []byte
		err error
	)

	if res, err = json.Marshal(list); err != nil {
		klog.Errorf("failed to serialize policy routes %v , reason : %v", list, err)
		return ""
	}
	return string(res)
}

func reversePolicies(origin string) []*kubeovnv1.PolicyRoute {
	if origin == "" {
		return nil
	}

	var (
		list []*kubeovnv1.PolicyRoute
		err  error
	)

	if err = json.Unmarshal([]byte(origin), &list); err != nil {
		klog.Errorf("failed to deserialize policy routes %v , reason : %v", list, err)
		return nil
	}
	return list
}

func convertPolicy(origin kubeovnv1.RoutePolicy) string {
	if origin == kubeovnv1.PolicyDst {
		return ovnnb.LogicalRouterStaticRoutePolicyDstIP
	}
	return ovnnb.LogicalRouterStaticRoutePolicySrcIP
}

func reversePolicy(origin ovnnb.LogicalRouterStaticRoutePolicy) kubeovnv1.RoutePolicy {
	if origin == ovnnb.LogicalRouterStaticRoutePolicyDstIP {
		return kubeovnv1.PolicyDst
	}
	return kubeovnv1.PolicySrc
}

func (c *Controller) getVpcSubnets(vpc *kubeovnv1.Vpc) (subnets []string, defaultSubnet string, err error) {
	subnets = []string{}
	allSubnets, err := c.subnetsLister.List(labels.Everything())
	if err != nil {
		klog.Error(err)
		return nil, "", err
	}

	for _, subnet := range allSubnets {
		if subnet.Spec.Vpc != vpc.Name || !subnet.DeletionTimestamp.IsZero() || !isOvnSubnet(subnet) {
			continue
		}

		subnets = append(subnets, subnet.Name)
		if subnet.Spec.Default {
			defaultSubnet = subnet.Name
		}

		if vpc.Name != util.DefaultVpc && vpc.Spec.DefaultSubnet != "" && vpc.Spec.DefaultSubnet == subnet.Name {
			defaultSubnet = vpc.Spec.DefaultSubnet
		}
	}
	sort.Strings(subnets)
	return subnets, defaultSubnet, err
}

// createVpcRouter create router to connect logical switches in vpc
func (c *Controller) createVpcRouter(lr string, learnFromARPRequest bool) error {
	lrOptions := map[string]string{
		"mac_binding_age_threshold": "300",
		"dynamic_neigh_routers":     "true",
	}
	if !learnFromARPRequest {
		lrOptions["always_learn_from_arp_request"] = "false"
	}
	if err := c.OVNNbClient.CreateLogicalRouterWithOptions(lr, lrOptions); err != nil {
		klog.Errorf("create or update logical router %s failed: %v", lr, err)
		return err
	}

	return nil
}

// deleteVpcRouter delete router to connect logical switches in vpc
func (c *Controller) deleteVpcRouter(lr string) error {
	return c.OVNNbClient.DeleteLogicalRouter(lr)
}

func (c *Controller) handleAddVpcExternalSubnet(key, subnet string) error {
	cachedSubnet, err := c.subnetsLister.Get(subnet)
	if err != nil {
		klog.Error(err)
		return err
	}
	lrpEipName := fmt.Sprintf("%s-%s", key, subnet)
	cachedEip, err := c.ovnEipsLister.Get(lrpEipName)
	var needCreateEip bool
	if err != nil {
		if !k8serrors.IsNotFound(err) {
			klog.Error(err)
			return err
		}
		needCreateEip = true
	}
	var v4ip, v6ip, mac string
	klog.V(3).Infof("create vpc lrp eip %s", lrpEipName)
	if needCreateEip {
		if v4ip, v6ip, mac, err = c.acquireIPAddress(subnet, lrpEipName, lrpEipName); err != nil {
			klog.Errorf("failed to acquire ip address for lrp eip %s, %v", lrpEipName, err)
			return err
		}
		if err := c.createOrUpdateOvnEipCR(lrpEipName, subnet, v4ip, v6ip, mac, util.OvnEipTypeLRP); err != nil {
			klog.Errorf("failed to create ovn eip for lrp %s: %v", lrpEipName, err)
			return err
		}
	} else {
		v4ip = cachedEip.Spec.V4Ip
		v6ip = cachedEip.Spec.V6Ip
		mac = cachedEip.Spec.MacAddress
	}
	if (v4ip == "" && v6ip == "") || mac == "" {
		err := fmt.Errorf("lrp '%s' ip or mac should not be empty", lrpEipName)
		klog.Error(err)
		return err
	}
	// init lrp gw chassis group
	chassises := []string{}
	gwNodes, err := c.nodesLister.List(externalGatewayNodeSelector)
	if err != nil {
		klog.Errorf("failed to list external gw nodes, %v", err)
		return err
	}
	for _, gwNode := range gwNodes {
		annoChassisName := gwNode.Annotations[util.ChassisAnnotation]
		if annoChassisName == "" {
			klog.Warningf("node %s has no chassis annotation, kube-ovn-cni not ready, skipping", gwNode.Name)
			continue
		}
		klog.Infof("get node %s chassis: %s", gwNode.Name, annoChassisName)
		chassis, err := c.OVNSbClient.GetChassis(annoChassisName, true)
		if err != nil {
			klog.Errorf("failed to get node %s chassis: %s, %v", gwNode.Name, annoChassisName, err)
			return err
		}
		if chassis == nil {
			klog.Warningf("chassis %s for node %s not found in SB, kube-ovn-ovs not ready, skipping", annoChassisName, gwNode.Name)
			continue
		}
		chassises = append(chassises, chassis.Name)
	}

	if len(chassises) == 0 {
		err := errors.New("no external gw nodes with ready chassis")
		klog.Error(err)
		return err
	}

	// distribute active gateway chassis across VPCs
	sort.Slice(chassises, func(i, j int) bool {
		return util.Sha256Hash([]byte(key+chassises[i])) < util.Sha256Hash([]byte(key+chassises[j]))
	})

	ipCidr, err := util.GetIPAddrWithMask(util.GetStringIP(v4ip, v6ip), cachedSubnet.Spec.CIDRBlock)
	if err != nil {
		klog.Error(err)
		return err
	}
	lspName := fmt.Sprintf("%s-%s", subnet, key)
	lrpName := fmt.Sprintf("%s-%s", key, subnet)

	if err := c.OVNNbClient.CreateLogicalPatchPort(subnet, key, lspName, lrpName, ipCidr, mac, chassises...); err != nil {
		klog.Errorf("failed to connect router '%s' to external: %v", key, err)
		return err
	}
	return nil
}

func (c *Controller) handleDeleteVpcStaticRoute(key string) error {
	vpc, err := c.vpcsLister.Get(key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Errorf("failed to get vpc %s, %v", key, err)
		return err
	}
	needUpdate := false
	newStaticRoutes := make([]*kubeovnv1.StaticRoute, 0, len(vpc.Spec.StaticRoutes))
	for _, route := range vpc.Spec.StaticRoutes {
		if route.ECMPMode == util.StaticRouteBfdEcmp {
			needUpdate = true
			continue
		}
		newStaticRoutes = append(newStaticRoutes, route)
	}
	// keep routes except bfd ecmp routes
	if needUpdate {
		vpc.Spec.StaticRoutes = newStaticRoutes
		if _, err = c.config.KubeOvnClient.KubeovnV1().Vpcs().Update(context.Background(), vpc, metav1.UpdateOptions{}); err != nil {
			klog.Errorf("failed to update vpc spec static route %s, %v", vpc.Name, err)
			return err
		}
	}
	if err = c.patchVpcBfdStatus(vpc.Name); err != nil {
		klog.Errorf("failed to patch vpc %s, %v", vpc.Name, err)
		return err
	}
	return nil
}

func (c *Controller) handleDelVpcExternalSubnet(key, subnet string) error {
	lspName := fmt.Sprintf("%s-%s", subnet, key)
	lrpName := fmt.Sprintf("%s-%s", key, subnet)
	klog.Infof("delete vpc lrp %s", lrpName)
	if err := c.OVNNbClient.RemoveLogicalPatchPort(lspName, lrpName); err != nil {
		klog.Errorf("failed to disconnect router '%s' to external, %v", key, err)
		return err
	}
	if err := c.config.KubeOvnClient.KubeovnV1().OvnEips().Delete(context.Background(), lrpName, metav1.DeleteOptions{}); err != nil {
		if !k8serrors.IsNotFound(err) {
			klog.Errorf("failed to delete ovn eip %s, %v", lrpName, err)
			return err
		}
	}
	if err := c.OVNNbClient.DeleteBFDByDstIP(lrpName, ""); err != nil {
		klog.Error(err)
		return err
	}
	return nil
}

func (c *Controller) patchVpcBfdStatus(key string) error {
	cachedVpc, err := c.vpcsLister.Get(key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Errorf("failed to get vpc %s, %v", key, err)
		return err
	}

	if cachedVpc.Status.EnableBfd != cachedVpc.Spec.EnableBfd {
		vpc := cachedVpc.DeepCopy()
		vpc.Status.EnableExternal = cachedVpc.Spec.EnableExternal
		vpc.Status.EnableBfd = cachedVpc.Spec.EnableBfd
		if _, err = c.patchVpcStatus(vpc, &cachedVpc.Status); err != nil {
			klog.Error(err)
			return err
		}
	}
	return nil
}

func (c *Controller) getRouteTablesByVpc(vpc *kubeovnv1.Vpc) map[string][]*kubeovnv1.StaticRoute {
	rtbs := make(map[string][]*kubeovnv1.StaticRoute)
	for _, route := range vpc.Spec.StaticRoutes {
		rtbs[route.RouteTable] = append(rtbs[route.RouteTable], route)
	}
	return rtbs
}

func (c *Controller) updateVpcExternalStatus(key string) error {
	cachedVpc, err := c.vpcsLister.Get(key)
	if err != nil {
		klog.Errorf("failed to get vpc %s, %v", key, err)
		return err
	}
	vpc := cachedVpc.DeepCopy()
	vpc.Status.EnableExternal = vpc.Spec.EnableExternal
	vpc.Status.EnableBfd = vpc.Spec.EnableBfd

	if vpc.Spec.EnableExternal {
		sort.Strings(vpc.Spec.ExtraExternalSubnets)
		vpc.Status.ExtraExternalSubnets = vpc.Spec.ExtraExternalSubnets
	} else {
		vpc.Status.ExtraExternalSubnets = nil
	}

	if _, err = c.patchVpcStatus(vpc, &cachedVpc.Status); err != nil {
		klog.Errorf("failed to patch vpc %s, %v", key, err)
		return err
	}

	return nil
}

// Only patch fields changed by this reconciliation. Unchanged fields may have
// been updated by another worker since the informer snapshot was taken.
func (c *Controller) patchVpcStatus(vpc *kubeovnv1.Vpc, original *kubeovnv1.VpcStatus) (*kubeovnv1.Vpc, error) {
	patch, err := util.GenerateMergePatchPayload(
		&kubeovnv1.Vpc{Status: *original},
		&kubeovnv1.Vpc{Status: vpc.Status},
	)
	if err != nil {
		return nil, err
	}
	return c.config.KubeOvnClient.KubeovnV1().Vpcs().Patch(context.Background(),
		vpc.Name, types.MergePatchType, patch, metav1.PatchOptions{}, "status")
}
