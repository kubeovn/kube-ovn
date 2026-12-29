package controller

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/keymutex"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/ovs"
	ovsclient "github.com/kubeovn/kube-ovn/pkg/ovsdb/client"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnnb"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func Test_handleAddOrUpdateVpc_staticRoutes(t *testing.T) {
	t.Parallel()

	vpcName := "test-vpc"

	// Policy variables for taking pointers
	srcIPPolicy := ovnnb.LogicalRouterStaticRoutePolicySrcIP
	dstIPPolicy := ovnnb.LogicalRouterStaticRoutePolicyDstIP

	// Internal static route created directly in OVN with kube-ovn vendor
	internalStaticRoute := &ovnnb.LogicalRouterStaticRoute{
		UUID: "internal-static-route-uuid",
		ExternalIDs: map[string]string{
			"vendor": util.CniTypeName,
		},
		IPPrefix:   "10.0.0.0/24",
		Nexthop:    "1.2.3.4",
		Policy:     &srcIPPolicy,
		RouteTable: util.MainRouteTable,
	}

	// Static route that matches VPC spec
	managedStaticRoute := &ovnnb.LogicalRouterStaticRoute{
		UUID: "managed-static-route-uuid",
		ExternalIDs: map[string]string{
			"vendor": util.CniTypeName,
		},
		IPPrefix:   "192.168.0.0/24",
		Nexthop:    "10.0.0.1",
		Policy:     &dstIPPolicy,
		RouteTable: util.MainRouteTable,
	}

	t.Run("only try to manage static routes with vendor kube-ovn", func(t *testing.T) {
		fakeController := newFakeController(t)
		ctrl := fakeController.fakeController
		fakeinformers := fakeController.fakeInformers
		mockOvnClient := fakeController.mockOvnClient

		// Initialize mutexes
		ctrl.vpcKeyMutex = keymutex.NewHashed(500)

		vpc := &kubeovnv1.Vpc{
			Name: vpcName,
			Spec: kubeovnv1.VpcSpec{
				StaticRoutes: []*kubeovnv1.StaticRoute{
					{
						CIDR:       "192.168.0.0/24",
						NextHopIP:  "10.0.0.1",
						Policy:     kubeovnv1.PolicyDst,
						RouteTable: util.MainRouteTable,
					},
				},
				EnableExternal: false,
				PolicyRoutes:   nil,
			},
			Status: kubeovnv1.VpcStatus{
				Subnets:        []string{},
				EnableExternal: false,
			},
		}

		_, err := ctrl.config.KubeOvnClient.KubeovnV1().Vpcs().Create(context.Background(), vpc, metav1.CreateOptions{})
		require.NoError(t, err)

		err = fakeinformers.vpcInformer.Informer().GetStore().Add(vpc)
		require.NoError(t, err)

		existingKubeOvnRoutes := []*ovnnb.LogicalRouterStaticRoute{
			internalStaticRoute,
		}

		externalIDs := map[string]string{"vendor": util.CniTypeName}

		mockOvnClient.EXPECT().CreateLogicalRouterWithOptions(vpcName, map[string]string{
			"mac_binding_age_threshold":     "300",
			"dynamic_neigh_routers":         "true",
			"always_learn_from_arp_request": "false",
		}).Return(nil)
		mockOvnClient.EXPECT().ListLogicalRouterStaticRoutes(vpcName, nil, nil, "", externalIDs).Return(existingKubeOvnRoutes, nil)
		mockOvnClient.EXPECT().DeleteLogicalRouterStaticRoute(vpcName, gomock.Any(), gomock.Any(), "10.0.0.0/24", "1.2.3.4").Return(nil)
		mockOvnClient.EXPECT().AddLogicalRouterStaticRoute(
			vpcName,
			util.MainRouteTable,
			"dst-ip",
			"192.168.0.0/24",
			nil,
			externalIDs,
			"10.0.0.1",
		).Return(nil)
		mockOvnClient.EXPECT().ListLogicalRouterPolicies(vpcName, -1, nil, true).Return(nil, nil)
		mockOvnClient.EXPECT().ListLogicalSwitch(gomock.Any(), gomock.Any()).Return([]ovnnb.LogicalSwitch{}, nil).AnyTimes()
		mockOvnClient.EXPECT().ListLogicalRouter(gomock.Any(), gomock.Any()).Return([]ovnnb.LogicalRouter{}, nil).AnyTimes()
		mockOvnClient.EXPECT().ReconcileBFDLogicalRouterPort(vpcName, fmt.Sprintf("bfd@%s", vpcName), nil, nil, false).Return(nil)
		err = ctrl.handleAddOrUpdateVpc(vpcName)
		require.NoError(t, err)
	})

	t.Run("delete orphaned kube-ovn routes", func(t *testing.T) {
		fakeController := newFakeController(t)
		ctrl := fakeController.fakeController
		fakeinformers := fakeController.fakeInformers
		mockOvnClient := fakeController.mockOvnClient

		ctrl.vpcKeyMutex = keymutex.NewHashed(500)

		vpc := &kubeovnv1.Vpc{
			Name: vpcName,
			Spec: kubeovnv1.VpcSpec{
				StaticRoutes: []*kubeovnv1.StaticRoute{
					{
						CIDR:       "192.168.0.0/24",
						NextHopIP:  "10.0.0.1",
						Policy:     kubeovnv1.PolicyDst,
						RouteTable: util.MainRouteTable,
					},
				},
				EnableExternal: false,
				PolicyRoutes:   nil,
			},
			Status: kubeovnv1.VpcStatus{
				Subnets:        []string{},
				EnableExternal: false,
			},
		}

		_, err := ctrl.config.KubeOvnClient.KubeovnV1().Vpcs().Create(context.Background(), vpc, metav1.CreateOptions{})
		require.NoError(t, err)

		err = fakeinformers.vpcInformer.Informer().GetStore().Add(vpc)
		require.NoError(t, err)

		existingKubeOvnRoutes := []*ovnnb.LogicalRouterStaticRoute{
			internalStaticRoute,
			managedStaticRoute,
		}

		externalIDs := map[string]string{"vendor": util.CniTypeName}

		mockOvnClient.EXPECT().CreateLogicalRouterWithOptions(vpcName, map[string]string{
			"mac_binding_age_threshold":     "300",
			"dynamic_neigh_routers":         "true",
			"always_learn_from_arp_request": "false",
		}).Return(nil)
		mockOvnClient.EXPECT().ListLogicalRouterStaticRoutes(vpcName, nil, nil, "", externalIDs).Return(existingKubeOvnRoutes, nil)
		mockOvnClient.EXPECT().DeleteLogicalRouterStaticRoute(vpcName, gomock.Any(), gomock.Any(), "10.0.0.0/24", "1.2.3.4").Return(nil)
		mockOvnClient.EXPECT().ListLogicalRouterPolicies(vpcName, -1, nil, true).Return(nil, nil)
		mockOvnClient.EXPECT().ListLogicalSwitch(gomock.Any(), gomock.Any()).Return([]ovnnb.LogicalSwitch{}, nil).AnyTimes()
		mockOvnClient.EXPECT().ListLogicalRouter(gomock.Any(), gomock.Any()).Return([]ovnnb.LogicalRouter{}, nil).AnyTimes()
		mockOvnClient.EXPECT().ReconcileBFDLogicalRouterPort(vpcName, fmt.Sprintf("bfd@%s", vpcName), nil, nil, false).Return(nil)
		err = ctrl.handleAddOrUpdateVpc(vpcName)
		require.NoError(t, err)
	})

	t.Run("handle empty VPC static routes", func(t *testing.T) {
		fakeController := newFakeController(t)
		ctrl := fakeController.fakeController
		fakeinformers := fakeController.fakeInformers
		mockOvnClient := fakeController.mockOvnClient

		ctrl.vpcKeyMutex = keymutex.NewHashed(500)

		vpcEmpty := &kubeovnv1.Vpc{
			Name: vpcName,
			Spec: kubeovnv1.VpcSpec{
				StaticRoutes:   []*kubeovnv1.StaticRoute{},
				EnableExternal: false,
				PolicyRoutes:   nil,
			},
			Status: kubeovnv1.VpcStatus{
				Subnets:        []string{},
				EnableExternal: false,
			},
		}

		_, err := ctrl.config.KubeOvnClient.KubeovnV1().Vpcs().Create(context.Background(), vpcEmpty, metav1.CreateOptions{})
		require.NoError(t, err)

		err = fakeinformers.vpcInformer.Informer().GetStore().Add(vpcEmpty)
		require.NoError(t, err)

		existingKubeOvnRoutes := []*ovnnb.LogicalRouterStaticRoute{
			internalStaticRoute,
			managedStaticRoute,
		}

		externalIDs := map[string]string{"vendor": util.CniTypeName}

		mockOvnClient.EXPECT().CreateLogicalRouterWithOptions(vpcName, map[string]string{
			"mac_binding_age_threshold":     "300",
			"dynamic_neigh_routers":         "true",
			"always_learn_from_arp_request": "false",
		}).Return(nil)
		mockOvnClient.EXPECT().ListLogicalRouterStaticRoutes(vpcName, nil, nil, "", externalIDs).Return(existingKubeOvnRoutes, nil)
		mockOvnClient.EXPECT().DeleteLogicalRouterStaticRoute(vpcName, gomock.Any(), gomock.Any(), "10.0.0.0/24", "1.2.3.4").Return(nil)
		mockOvnClient.EXPECT().DeleteLogicalRouterStaticRoute(vpcName, gomock.Any(), gomock.Any(), "192.168.0.0/24", "10.0.0.1").Return(nil)
		mockOvnClient.EXPECT().ListLogicalRouterPolicies(vpcName, -1, nil, true).Return(nil, nil)
		mockOvnClient.EXPECT().ListLogicalSwitch(gomock.Any(), gomock.Any()).Return([]ovnnb.LogicalSwitch{}, nil).AnyTimes()
		mockOvnClient.EXPECT().ListLogicalRouter(gomock.Any(), gomock.Any()).Return([]ovnnb.LogicalRouter{}, nil).AnyTimes()
		mockOvnClient.EXPECT().ReconcileBFDLogicalRouterPort(vpcName, fmt.Sprintf("bfd@%s", vpcName), nil, nil, false).Return(nil)
		err = ctrl.handleAddOrUpdateVpc(vpcName)
		require.NoError(t, err)
	})

	t.Run("add static routes from VPC spec when none exist", func(t *testing.T) {
		fakeController := newFakeController(t)
		ctrl := fakeController.fakeController
		fakeinformers := fakeController.fakeInformers
		mockOvnClient := fakeController.mockOvnClient

		ctrl.vpcKeyMutex = keymutex.NewHashed(500)

		vpc := &kubeovnv1.Vpc{
			Name: vpcName,
			Spec: kubeovnv1.VpcSpec{
				StaticRoutes: []*kubeovnv1.StaticRoute{
					{
						CIDR:       "192.168.0.0/24",
						NextHopIP:  "10.0.0.1",
						Policy:     kubeovnv1.PolicyDst,
						RouteTable: util.MainRouteTable,
					},
				},
				EnableExternal: false,
				PolicyRoutes:   nil,
			},
			Status: kubeovnv1.VpcStatus{
				Subnets:        []string{},
				EnableExternal: false,
			},
		}

		_, err := ctrl.config.KubeOvnClient.KubeovnV1().Vpcs().Create(context.Background(), vpc, metav1.CreateOptions{})
		require.NoError(t, err)

		err = fakeinformers.vpcInformer.Informer().GetStore().Add(vpc)
		require.NoError(t, err)

		externalIDs := map[string]string{"vendor": util.CniTypeName}

		mockOvnClient.EXPECT().CreateLogicalRouterWithOptions(vpcName, map[string]string{
			"mac_binding_age_threshold":     "300",
			"dynamic_neigh_routers":         "true",
			"always_learn_from_arp_request": "false",
		}).Return(nil)
		mockOvnClient.EXPECT().ListLogicalRouterStaticRoutes(vpcName, nil, nil, "", externalIDs).Return(nil, nil)
		mockOvnClient.EXPECT().AddLogicalRouterStaticRoute(
			vpcName,
			util.MainRouteTable,
			"dst-ip",
			"192.168.0.0/24",
			nil,
			externalIDs,
			"10.0.0.1",
		).Return(nil)
		mockOvnClient.EXPECT().ListLogicalRouterPolicies(vpcName, -1, nil, true).Return(nil, nil)
		mockOvnClient.EXPECT().ListLogicalSwitch(gomock.Any(), gomock.Any()).Return([]ovnnb.LogicalSwitch{}, nil).AnyTimes()
		mockOvnClient.EXPECT().ListLogicalRouter(gomock.Any(), gomock.Any()).Return([]ovnnb.LogicalRouter{}, nil).AnyTimes()
		mockOvnClient.EXPECT().ReconcileBFDLogicalRouterPort(vpcName, fmt.Sprintf("bfd@%s", vpcName), nil, nil, false).Return(nil)
		err = ctrl.handleAddOrUpdateVpc(vpcName)
		require.NoError(t, err)
	})
}

func Test_handleAddOrUpdateVpc_policyRoutes_ecmpNextHops(t *testing.T) {
	t.Parallel()

	vpcName := "test-vpc-policy"

	t.Run("empty NextHopIP with non-reroute action should pass nil next-hops", func(t *testing.T) {
		fakeController := newFakeController(t)
		ctrl := fakeController.fakeController
		fakeinformers := fakeController.fakeInformers
		mockOvnClient := fakeController.mockOvnClient

		ctrl.vpcKeyMutex = keymutex.NewHashed(500)

		vpc := &kubeovnv1.Vpc{
			Name: vpcName,
			Spec: kubeovnv1.VpcSpec{
				StaticRoutes:   []*kubeovnv1.StaticRoute{},
				EnableExternal: false,
				PolicyRoutes: []*kubeovnv1.PolicyRoute{
					{
						Priority:  200,
						Match:     "ip4.src == 10.0.0.0/8",
						Action:    kubeovnv1.PolicyRouteActionDrop,
						NextHopIP: "",
					},
				},
			},
			Status: kubeovnv1.VpcStatus{
				Subnets:        []string{},
				EnableExternal: false,
			},
		}

		_, err := ctrl.config.KubeOvnClient.KubeovnV1().Vpcs().Create(context.Background(), vpc, metav1.CreateOptions{})
		require.NoError(t, err)

		err = fakeinformers.vpcInformer.Informer().GetStore().Add(vpc)
		require.NoError(t, err)

		externalIDs := map[string]string{"vendor": util.CniTypeName}

		mockOvnClient.EXPECT().CreateLogicalRouterWithOptions(vpcName, map[string]string{
			"mac_binding_age_threshold":     "300",
			"dynamic_neigh_routers":         "true",
			"always_learn_from_arp_request": "false",
		}).Return(nil)
		mockOvnClient.EXPECT().ListLogicalRouterStaticRoutes(vpcName, nil, nil, "", externalIDs).Return(nil, nil)
		mockOvnClient.EXPECT().ListLogicalRouterPolicies(vpcName, -1, nil, true).Return(nil, nil)
		// The key assertion: empty NextHopIP must produce nil next-hops, not [""]
		mockOvnClient.EXPECT().AddLogicalRouterPolicy(
			vpcName,
			200,
			"ip4.src == 10.0.0.0/8",
			string(kubeovnv1.PolicyRouteActionDrop),
			([]string)(nil),
			([]string)(nil),
			externalIDs,
		).Return(nil)
		mockOvnClient.EXPECT().ListLogicalSwitch(gomock.Any(), gomock.Any()).Return([]ovnnb.LogicalSwitch{}, nil).AnyTimes()
		mockOvnClient.EXPECT().ListLogicalRouter(gomock.Any(), gomock.Any()).Return([]ovnnb.LogicalRouter{}, nil).AnyTimes()
		mockOvnClient.EXPECT().ReconcileBFDLogicalRouterPort(vpcName, fmt.Sprintf("bfd@%s", vpcName), nil, nil, false).Return(nil)
		err = ctrl.handleAddOrUpdateVpc(vpcName)
		require.NoError(t, err)
	})

	t.Run("ECMP next-hops are split correctly for custom VPC policy routes", func(t *testing.T) {
		fakeController := newFakeController(t)
		ctrl := fakeController.fakeController
		fakeinformers := fakeController.fakeInformers
		mockOvnClient := fakeController.mockOvnClient

		ctrl.vpcKeyMutex = keymutex.NewHashed(500)

		vpc := &kubeovnv1.Vpc{
			Name: vpcName,
			Spec: kubeovnv1.VpcSpec{
				StaticRoutes:   []*kubeovnv1.StaticRoute{},
				EnableExternal: false,
				PolicyRoutes: []*kubeovnv1.PolicyRoute{
					{
						Priority:  100,
						Match:     "ip4.dst == 10.1.0.0/16",
						Action:    kubeovnv1.PolicyRouteActionReroute,
						NextHopIP: "192.168.1.1,192.168.1.2",
					},
				},
			},
			Status: kubeovnv1.VpcStatus{
				Subnets:        []string{},
				EnableExternal: false,
			},
		}

		_, err := ctrl.config.KubeOvnClient.KubeovnV1().Vpcs().Create(context.Background(), vpc, metav1.CreateOptions{})
		require.NoError(t, err)

		err = fakeinformers.vpcInformer.Informer().GetStore().Add(vpc)
		require.NoError(t, err)

		externalIDs := map[string]string{"vendor": util.CniTypeName}

		mockOvnClient.EXPECT().CreateLogicalRouterWithOptions(vpcName, map[string]string{
			"mac_binding_age_threshold":     "300",
			"dynamic_neigh_routers":         "true",
			"always_learn_from_arp_request": "false",
		}).Return(nil)
		mockOvnClient.EXPECT().ListLogicalRouterStaticRoutes(vpcName, nil, nil, "", externalIDs).Return(nil, nil)
		// No existing policies in OVN for this custom VPC
		mockOvnClient.EXPECT().ListLogicalRouterPolicies(vpcName, -1, nil, true).Return(nil, nil)
		// The key assertion: next-hops must be split into a slice, not wrapped as one element
		mockOvnClient.EXPECT().AddLogicalRouterPolicy(
			vpcName,
			100,
			"ip4.dst == 10.1.0.0/16",
			string(kubeovnv1.PolicyRouteActionReroute),
			[]string{"192.168.1.1", "192.168.1.2"},
			([]string)(nil),
			externalIDs,
		).Return(nil)
		mockOvnClient.EXPECT().ListLogicalSwitch(gomock.Any(), gomock.Any()).Return([]ovnnb.LogicalSwitch{}, nil).AnyTimes()
		mockOvnClient.EXPECT().ListLogicalRouter(gomock.Any(), gomock.Any()).Return([]ovnnb.LogicalRouter{}, nil).AnyTimes()
		mockOvnClient.EXPECT().ReconcileBFDLogicalRouterPort(vpcName, fmt.Sprintf("bfd@%s", vpcName), nil, nil, false).Return(nil)
		err = ctrl.handleAddOrUpdateVpc(vpcName)
		require.NoError(t, err)
	})
}

func TestDiffPolicyRouteWithLogical_NormalizesNextHopIPs(t *testing.T) {
	t.Parallel()

	target := []*kubeovnv1.PolicyRoute{{
		Priority:  32000,
		Match:     "ip4.src == 172.16.8.149/32",
		Action:    kubeovnv1.PolicyRouteActionReroute,
		NextHopIP: "172.31.255.253,172.31.255.254",
	}}

	existing := []*ovnnb.LogicalRouterPolicy{{
		Priority: 32000,
		Match:    "ip4.src == 172.16.8.149/32",
		Action:   string(kubeovnv1.PolicyRouteActionReroute),
		Nexthops: []string{"172.31.255.254", "172.31.255.253"},
	}}

	dels, adds := diffPolicyRouteWithLogical(existing, target)
	require.Empty(t, dels)
	require.Empty(t, adds)
}

func TestDiffPolicyRouteWithLogical_HandlesLegacyNextHopField(t *testing.T) {
	t.Parallel()

	nextHop := "172.31.255.253"
	target := []*kubeovnv1.PolicyRoute{{
		Priority:  32000,
		Match:     "ip4.src == 172.16.8.149/32",
		Action:    kubeovnv1.PolicyRouteActionReroute,
		NextHopIP: nextHop,
	}}

	existing := []*ovnnb.LogicalRouterPolicy{{
		Priority: 32000,
		Match:    "ip4.src == 172.16.8.149/32",
		Action:   string(kubeovnv1.PolicyRouteActionReroute),
		Nexthop:  &nextHop,
	}}

	dels, adds := diffPolicyRouteWithLogical(existing, target)
	require.Empty(t, dels)
	require.Empty(t, adds)
}

func TestReconcileVpcBfdLRPClearsHAChassisGroupWhenSelectorMatchesNoNodes(t *testing.T) {
	fakeController := newFakeController(t)
	ctrl := fakeController.fakeController
	mockOvnClient := fakeController.mockOvnClient

	vpc := &kubeovnv1.Vpc{
		Name: "test-vpc-bfd",
		Spec: kubeovnv1.VpcSpec{
			BFDPort: &kubeovnv1.BFDPort{
				Enabled: true,
				IP:      "169.254.0.1/32",
				NodeSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{"egress": "true"},
				},
			},
		},
	}

	portName := "bfd@test-vpc-bfd"
	networks := []string{"169.254.0.1/32"}
	mockOvnClient.EXPECT().ReconcileBFDLogicalRouterPort(vpc.Name, portName, networks, []string{}, true).Return(nil)

	name, nodes, err := ctrl.reconcileVpcBfdLRP(vpc)
	require.NoError(t, err)
	require.Equal(t, portName, name)
	require.Empty(t, nodes)
}

func TestCustomVpcSubnetStaticRoutesWithBFD(t *testing.T) {
	t.Parallel()

	const (
		vpcName         = "test-vpc"
		externalSubnet  = "external"
		externalPort    = vpcName + "-" + externalSubnet
		subnetCIDR      = "198.19.247.0/24"
		clientCIDR      = "198.19.247.13/32"
		ipv6CIDR        = "fd00::/64"
		ipv4Gateway     = "198.19.247.1"
		ipv6Gateway     = "fd00::1"
		ordinaryNexthop = "198.19.246.53"
	)
	srcPolicy := ovnnb.LogicalRouterStaticRoutePolicySrcIP
	dstPolicy := ovnnb.LogicalRouterStaticRoutePolicyDstIP
	vendor := map[string]string{"vendor": util.CniTypeName}

	for _, tc := range []struct {
		name         string
		routeTable   string
		reconcileVpc bool
		bfdSpecIPv6  string
		existingOnly bool
	}{
		{name: "VPC reconciliation after removing the client routes", reconcileVpc: true},
		{name: "VPC reconciliation in a custom route table", routeTable: "tenant", reconcileVpc: true},
		{name: "VPC reconciliation preserves existing main-table routes", reconcileVpc: true, existingOnly: true},
		{name: "VPC reconciliation preserves existing named-table routes", routeTable: "tenant", reconcileVpc: true, existingOnly: true},
		{name: "subnet reconciliation"},
		{name: "subnet reconciliation in a custom route table", routeTable: "tenant"},
		{name: "subnet reconciliation preserves existing main-table routes", existingOnly: true},
		{name: "subnet reconciliation preserves existing named-table routes", routeTable: "tenant", existingOnly: true},
		{name: "subnet reconciliation matches an expanded IPv6 BFD prefix", bfdSpecIPv6: "fd00:0:0:0::/64"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			subnet := &kubeovnv1.Subnet{
				Name: "test-subnet",
				Spec: kubeovnv1.SubnetSpec{
					Vpc: vpcName, CIDRBlock: subnetCIDR + "," + ipv6CIDR,
					Gateway: ipv4Gateway + "," + ipv6Gateway, EnableEcmp: true, RouteTable: tc.routeTable,
				},
			}
			vpc := &kubeovnv1.Vpc{Name: vpcName, Spec: kubeovnv1.VpcSpec{EnableExternal: true, EnableBfd: true}}
			nb := newInMemoryOVNNbClient(t)
			require.NoError(t, nb.CreateLogicalRouter(vpcName))
			require.NoError(t, nb.CreateLogicalRouterPort(vpcName, externalPort, "02:00:00:00:00:01", []string{"198.19.246.2/24", "fd01::2/64"}))

			bfdCIDR, specCIDR, hops := subnetCIDR, subnetCIDR, []string{"198.19.246.51", "198.19.246.52"}
			otherCIDR, otherNexthop := ipv6CIDR, ipv6Gateway
			if tc.bfdSpecIPv6 != "" {
				bfdCIDR, specCIDR, hops = ipv6CIDR, tc.bfdSpecIPv6, []string{"fd01::51", "fd01::52"}
				otherCIDR, otherNexthop = subnetCIDR, ipv4Gateway
			}
			expected := seedCustomVpcSubnetBFDRoutes(t, nb, vpcName, externalPort, tc.routeTable, bfdCIDR, hops)
			for _, hop := range hops {
				bfdID := expected[hop]
				if tc.reconcileVpc {
					require.NoError(t, nb.AddLogicalRouterStaticRoute(vpcName, tc.routeTable, srcPolicy, clientCIDR, &bfdID, vendor, hop))
				}
				if !tc.existingOnly {
					vpc.Spec.StaticRoutes = append(vpc.Spec.StaticRoutes, &kubeovnv1.StaticRoute{
						Policy: kubeovnv1.PolicySrc, CIDR: specCIDR, NextHopIP: hop, ECMPMode: util.StaticRouteBfdEcmp, BfdID: bfdID, RouteTable: tc.routeTable,
					})
				}
			}
			if tc.existingOnly {
				otherNexthop = "fd01::53"
				require.NoError(t, nb.AddLogicalRouterStaticRoute(vpcName, tc.routeTable, srcPolicy, otherCIDR, nil, vendor, otherNexthop))
			}
			require.NoError(t, nb.AddLogicalRouterStaticRoute(vpcName, tc.routeTable, dstPolicy, bfdCIDR, nil, vendor, ordinaryNexthop))
			vpc.Spec.StaticRoutes = append(vpc.Spec.StaticRoutes, &kubeovnv1.StaticRoute{
				Policy: kubeovnv1.PolicyDst, CIDR: bfdCIDR, NextHopIP: ordinaryNexthop, RouteTable: tc.routeTable,
			})

			ctrl := newCustomVpcSubnetRouteTestController(t, nb, vpc, subnet, externalSubnet)
			if tc.reconcileVpc {
				require.NoError(t, ctrl.handleAddOrUpdateVpc(vpcName))
				routes, err := nb.ListLogicalRouterStaticRoutes(vpcName, &tc.routeTable, &srcPolicy, clientCIDR, nil)
				require.NoError(t, err)
				require.Empty(t, routes)
			} else {
				require.NoError(t, ctrl.reconcileCustomVpcStaticRoute(t.Context(), subnet))
				if tc.routeTable != util.MainRouteTable {
					require.NoError(t, ctrl.reconcileCustomVpcStaticRoute(t.Context(), subnet))
				}
			}

			assertCustomVpcSubnetBFDRoutes(t, nb, vpcName, tc.routeTable, bfdCIDR, expected)
			ordinary, err := nb.GetLogicalRouterStaticRoute(vpcName, tc.routeTable, dstPolicy, bfdCIDR, ordinaryNexthop, false)
			require.NoError(t, err)
			require.Nil(t, ordinary.BFD)
			routes, err := nb.ListLogicalRouterStaticRoutes(vpcName, &tc.routeTable, &srcPolicy, otherCIDR, nil)
			require.NoError(t, err)
			require.Len(t, routes, 1)
			require.Equal(t, otherNexthop, routes[0].Nexthop)
			require.Nil(t, routes[0].BFD)
		})
	}
}

func TestCustomVpcNamedTableFallbackFollowsGatewayChange(t *testing.T) {
	t.Parallel()

	const (
		vpcName    = "test-vpc"
		routeTable = "tenant"
		cidr       = "198.19.247.0/24"
		oldGateway = "198.19.247.1"
		newGateway = "198.19.247.2"
	)
	nb := newInMemoryOVNNbClient(t)
	require.NoError(t, nb.CreateLogicalRouter(vpcName))
	vpc := &kubeovnv1.Vpc{Name: vpcName}
	subnet := &kubeovnv1.Subnet{
		Name: "test-subnet",
		Spec: kubeovnv1.SubnetSpec{
			Vpc: vpcName, CIDRBlock: cidr, Gateway: oldGateway, RouteTable: routeTable,
		},
	}
	ctrl := newCustomVpcSubnetRouteTestController(t, nb, vpc, subnet, "external")
	require.NoError(t, ctrl.handleAddOrUpdateVpc(vpcName))
	assertCustomVpcSubnetFallbackRoute(t, nb, vpcName, routeTable, cidr, oldGateway)

	updatedSubnet := subnet.DeepCopy()
	updatedSubnet.Spec.Gateway = newGateway
	ctrl = newCustomVpcSubnetRouteTestController(t, nb, vpc, updatedSubnet, "external")
	require.NoError(t, ctrl.handleAddOrUpdateVpc(vpcName))
	assertCustomVpcSubnetFallbackRoute(t, nb, vpcName, routeTable, cidr, newGateway)
}

func TestCustomVpcRemovesPreviouslyConfiguredBFDRoute(t *testing.T) {
	t.Parallel()

	t.Run("main table", func(t *testing.T) { testCustomVpcRemoveBFDRoute(t, util.MainRouteTable) })
	t.Run("named table", func(t *testing.T) { testCustomVpcRemoveBFDRoute(t, "tenant") })
}

func testCustomVpcRemoveBFDRoute(t *testing.T, routeTable string) {
	t.Helper()

	const (
		vpcName        = "test-vpc"
		cidr           = "198.19.247.0/24"
		gateway        = "198.19.247.1"
		bfdNexthop     = "198.19.246.51"
		externalSubnet = "external"
		externalPort   = vpcName + "-" + externalSubnet
	)
	for _, tc := range []struct {
		name             string
		existingRoute    bool
		independentRoute bool
		keepSecondHop    bool
	}{
		{name: "controller creates the route"},
		{name: "legacy route matching the VPC spec", existingRoute: true},
		{name: "independent route shares the next hop", independentRoute: true},
		{name: "remove one ECMP next hop with a matching independent route", independentRoute: true, keepSecondHop: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nb := newInMemoryOVNNbClient(t)
			require.NoError(t, nb.CreateLogicalRouter(vpcName))
			require.NoError(t, nb.CreateLogicalRouterPort(vpcName, externalPort, "02:00:00:00:00:01", []string{"198.19.246.2/24"}))
			vpc := &kubeovnv1.Vpc{Name: vpcName, Spec: kubeovnv1.VpcSpec{EnableExternal: true, EnableBfd: true}}
			hops := []string{bfdNexthop}
			if tc.keepSecondHop {
				hops = append(hops, "198.19.246.52")
			}
			sessions := make(map[string]string)
			for _, hop := range hops {
				bfd, err := nb.CreateBFD(externalPort, hop, 100, 100, 3, nil)
				require.NoError(t, err)
				sessions[hop] = bfd.UUID
				if tc.existingRoute {
					require.NoError(t, nb.AddLogicalRouterStaticRoute(vpcName, routeTable, ovnnb.LogicalRouterStaticRoutePolicySrcIP, cidr, &bfd.UUID, map[string]string{"vendor": util.CniTypeName}, hop))
				}
				vpc.Spec.StaticRoutes = append(vpc.Spec.StaticRoutes, &kubeovnv1.StaticRoute{
					Policy: kubeovnv1.PolicySrc, CIDR: cidr, NextHopIP: hop,
					ECMPMode: util.StaticRouteBfdEcmp, BfdID: bfd.UUID, RouteTable: routeTable,
				})
			}
			subnet := &kubeovnv1.Subnet{
				Name: "test-subnet",
				Spec: kubeovnv1.SubnetSpec{
					Vpc: vpcName, CIDRBlock: cidr, Gateway: gateway, EnableEcmp: true, RouteTable: routeTable,
				},
			}
			ctrl := newCustomVpcSubnetRouteTestController(t, nb, vpc, subnet, externalSubnet)
			require.NoError(t, ctrl.handleAddOrUpdateVpc(vpcName))
			assertCustomVpcSubnetBFDRoutes(t, nb, vpcName, routeTable, cidr, sessions)

			var retained []*ovnnb.LogicalRouterStaticRoute
			if tc.independentRoute {
				owned, err := nb.GetLogicalRouterStaticRoute(vpcName, routeTable, ovnnb.LogicalRouterStaticRoutePolicySrcIP, cidr, bfdNexthop, false)
				require.NoError(t, err)
				require.NoError(t, nb.CreateLogicalRouterStaticRoutes(vpcName, &ovnnb.LogicalRouterStaticRoute{
					UUID: ovsclient.NamedUUID(), Policy: new(ovnnb.LogicalRouterStaticRoutePolicySrcIP), IPPrefix: cidr,
					Nexthop: bfdNexthop, RouteTable: routeTable, BFD: new(sessions[bfdNexthop]),
					ExternalIDs: map[string]string{"vendor": util.CniTypeName},
				}))
				before := listCustomVpcSourceRoutes(t, nb, vpcName, routeTable, cidr)
				require.Len(t, before, len(hops)+1)
				for _, route := range before {
					if route.UUID != owned.UUID {
						retained = append(retained, route)
					}
				}
				require.Len(t, retained, len(hops))
				require.NoError(t, ctrl.handleAddOrUpdateVpc(vpcName))
				require.ElementsMatch(t, before, listCustomVpcSourceRoutes(t, nb, vpcName, routeTable, cidr))
			}

			// Start a new controller to check that route ownership survives a restart.
			updatedVpc := vpc.DeepCopy()
			updatedVpc.Spec.StaticRoutes = updatedVpc.Spec.StaticRoutes[1:]
			ctrl = newCustomVpcSubnetRouteTestController(t, nb, updatedVpc, subnet, externalSubnet)
			for range 2 {
				require.NoError(t, ctrl.handleAddOrUpdateVpc(vpcName))
				if tc.independentRoute {
					// Include UUID, BFD and ownership, even for identical next hops.
					require.ElementsMatch(t, retained, listCustomVpcSourceRoutes(t, nb, vpcName, routeTable, cidr))
				} else {
					assertCustomVpcSubnetFallbackRoute(t, nb, vpcName, routeTable, cidr, gateway)
				}
			}
			if tc.independentRoute {
				// Re-adding this hop must not adopt the independent row as a legacy route.
				restored := newCustomVpcSubnetRouteTestController(t, nb, vpc, subnet, externalSubnet)
				require.NoError(t, restored.handleAddOrUpdateVpc(vpcName))
				require.ElementsMatch(t, retained, listCustomVpcSourceRoutes(t, nb, vpcName, routeTable, cidr))
				require.NoError(t, ctrl.handleAddOrUpdateVpc(vpcName))
				require.ElementsMatch(t, retained, listCustomVpcSourceRoutes(t, nb, vpcName, routeTable, cidr))
			}
		})
	}
}

func TestCustomVpcSourceRouteChanges(t *testing.T) {
	t.Parallel()

	t.Run("main table", func(t *testing.T) { testCustomVpcSourceRouteChanges(t, util.MainRouteTable) })
	t.Run("named table", func(t *testing.T) { testCustomVpcSourceRouteChanges(t, "tenant") })
}

func testCustomVpcSourceRouteChanges(t *testing.T, table string) {
	t.Helper()

	const (
		name = "test-vpc"
		port = name + "-external"
		cidr = "198.19.247.0/24"
		hop  = "198.19.246.51"
	)
	for _, tc := range []struct {
		name       string
		disableBFD bool
		replaceHop bool
	}{
		{name: "enable BFD on the same hop"},
		{name: "disable BFD on the same hop", disableBFD: true},
		{name: "replace BFD with an ordinary route", disableBFD: true, replaceHop: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nb := newInMemoryOVNNbClient(t)
			require.NoError(t, nb.CreateLogicalRouter(name))
			require.NoError(t, nb.CreateLogicalRouterPort(name, port, "02:00:00:00:00:01", []string{"198.19.246.2/24"}))
			bfd, err := nb.CreateBFD(port, hop, 100, 100, 3, nil)
			require.NoError(t, err)
			subnet := &kubeovnv1.Subnet{Name: "test-subnet", Spec: kubeovnv1.SubnetSpec{
				Vpc: name, CIDRBlock: cidr, Gateway: "198.19.247.1", EnableEcmp: true, RouteTable: table,
			}}
			ordinary := &kubeovnv1.StaticRoute{Policy: kubeovnv1.PolicySrc, RouteTable: table, CIDR: cidr, NextHopIP: hop}
			withBFD := ordinary.DeepCopy()
			withBFD.BfdID, withBFD.ECMPMode = bfd.UUID, util.StaticRouteBfdEcmp
			initial, desired := ordinary, withBFD
			if tc.disableBFD {
				initial, desired = withBFD, ordinary
				if tc.replaceHop {
					desired.NextHopIP = "198.19.246.53"
				}
			}
			reconcile := func(route *kubeovnv1.StaticRoute) {
				t.Helper()
				vpc := &kubeovnv1.Vpc{Name: name, Spec: kubeovnv1.VpcSpec{
					EnableExternal: true, EnableBfd: true, StaticRoutes: []*kubeovnv1.StaticRoute{route},
				}}
				ctrl := newCustomVpcSubnetRouteTestController(t, nb, vpc, subnet, "external")
				require.NoError(t, ctrl.handleAddOrUpdateVpc(name))
			}
			reconcile(initial)
			// A separate NB writer adds a route without kube-ovn's vendor label.
			policy := ovnnb.LogicalRouterStaticRoutePolicySrcIP
			require.NoError(t, nb.CreateLogicalRouterStaticRoutes(name, &ovnnb.LogicalRouterStaticRoute{
				UUID: ovsclient.NamedUUID(), Policy: &policy, IPPrefix: cidr, RouteTable: table,
				Nexthop: "198.19.246.52",
			}))
			independent, err := nb.GetLogicalRouterStaticRoute(name, table, policy, cidr, "198.19.246.52", false)
			require.NoError(t, err)
			for range 2 {
				reconcile(desired)
				routes := listCustomVpcSourceRoutes(t, nb, name, table, cidr)
				require.Len(t, routes, 2)
				require.Contains(t, routes, independent)
				owned, err := nb.GetLogicalRouterStaticRoute(name, table, policy, cidr, desired.NextHopIP, false)
				require.NoError(t, err)
				require.Equal(t, sourceRouteVpc, owned.ExternalIDs[sourceRouteOwner])
				if desired.BfdID == "" {
					require.Nil(t, owned.BFD)
				} else {
					require.Equal(t, &bfd.UUID, owned.BFD)
					require.Equal(t, "true", owned.Options[util.StaticRouteBfdEcmp])
				}
			}
			// Declaring the independent route should neither duplicate nor adopt it.
			reconcile(&kubeovnv1.StaticRoute{Policy: kubeovnv1.PolicySrc, CIDR: cidr, RouteTable: table, NextHopIP: independent.Nexthop})
			require.Equal(t, []*ovnnb.LogicalRouterStaticRoute{independent}, listCustomVpcSourceRoutes(t, nb, name, table, cidr))
		})
	}
}

func listCustomVpcSourceRoutes(t *testing.T, nb ovs.NbClient, vpc, table, cidr string) []*ovnnb.LogicalRouterStaticRoute {
	t.Helper()

	policy := ovnnb.LogicalRouterStaticRoutePolicySrcIP
	routes, err := nb.ListLogicalRouterStaticRoutes(vpc, &table, &policy, cidr, nil)
	require.NoError(t, err)
	return routes
}

func assertCustomVpcSubnetFallbackRoute(t *testing.T, nb ovs.NbClient, vpc, table, cidr, nexthop string) {
	t.Helper()

	routes := listCustomVpcSourceRoutes(t, nb, vpc, table, cidr)
	require.Len(t, routes, 1)
	require.Equal(t, nexthop, routes[0].Nexthop)
	require.Nil(t, routes[0].BFD)
}

func seedCustomVpcSubnetBFDRoutes(t *testing.T, nb ovs.NbClient, vpc, port, table, cidr string, hops []string) map[string]string {
	t.Helper()

	bfdIDs := make(map[string]string, len(hops))
	for _, hop := range hops {
		bfd, err := nb.CreateBFD(port, hop, 100, 100, 3, nil)
		require.NoError(t, err)
		require.NoError(t, nb.AddLogicalRouterStaticRoute(vpc, table, ovnnb.LogicalRouterStaticRoutePolicySrcIP, cidr, &bfd.UUID, map[string]string{"vendor": util.CniTypeName}, hop))
		bfdIDs[hop] = bfd.UUID
	}
	return bfdIDs
}

func newCustomVpcSubnetRouteTestController(t *testing.T, nb ovs.NbClient, vpc *kubeovnv1.Vpc, subnet *kubeovnv1.Subnet, externalSubnet string) *Controller {
	t.Helper()

	fixture := newFakeController(t)
	ctrl := fixture.fakeController
	ctrl.OVNNbClient = nb
	ctrl.vpcKeyMutex = keymutex.NewHashed(500)
	ctrl.config.EnableEipSnat = true
	ctrl.config.ExternalGatewaySwitch = externalSubnet
	vpc, err := ctrl.config.KubeOvnClient.KubeovnV1().Vpcs().Create(t.Context(), vpc, metav1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, fixture.fakeInformers.vpcInformer.Informer().GetStore().Add(vpc))
	require.NoError(t, fixture.fakeInformers.subnetInformer.Informer().GetStore().Add(subnet))
	require.NoError(t, fixture.fakeInformers.subnetInformer.Informer().GetStore().Add(&kubeovnv1.Subnet{
		Name: externalSubnet,
		Spec: kubeovnv1.SubnetSpec{Vpc: util.DefaultVpc, CIDRBlock: "198.19.246.0/24", Gateway: "198.19.246.1"},
	}))
	return ctrl
}

func assertCustomVpcSubnetBFDRoutes(t *testing.T, nb ovs.NbClient, vpc, table, cidr string, expected map[string]string) {
	t.Helper()

	routes := listCustomVpcSourceRoutes(t, nb, vpc, table, cidr)
	require.Len(t, routes, len(expected))
	actual := make(map[string]string, len(routes))
	for _, route := range routes {
		require.NotNil(t, route.BFD)
		actual[route.Nexthop] = *route.BFD
	}
	require.Equal(t, expected, actual)
}

func TestCustomVpcMainTableExplicitSourceRoute(t *testing.T) {
	t.Parallel()

	const (
		name = "test-vpc"
		cidr = "198.19.247.0/24"
		hop  = "198.19.246.51"
	)
	for _, path := range []string{"VPC", "subnet"} {
		t.Run(path, func(t *testing.T) {
			nb := newInMemoryOVNNbClient(t)
			require.NoError(t, nb.CreateLogicalRouter(name))
			policy := ovnnb.LogicalRouterStaticRoutePolicySrcIP
			require.NoError(t, nb.AddLogicalRouterStaticRoute(name, util.MainRouteTable, policy, cidr, nil, map[string]string{"vendor": util.CniTypeName}, hop))
			existing := listCustomVpcSourceRoutes(t, nb, name, util.MainRouteTable, cidr)
			require.Len(t, existing, 1)
			subnet := &kubeovnv1.Subnet{Name: "test-subnet", Spec: kubeovnv1.SubnetSpec{
				Vpc: name, CIDRBlock: cidr, Gateway: "198.19.247.1",
			}}
			vpc := &kubeovnv1.Vpc{Name: name, Spec: kubeovnv1.VpcSpec{
				StaticRoutes: []*kubeovnv1.StaticRoute{{Policy: kubeovnv1.PolicySrc, CIDR: cidr, NextHopIP: hop}},
			}}
			ctrl := newCustomVpcSubnetRouteTestController(t, nb, vpc, subnet, "external")
			for range 2 {
				if path == "VPC" {
					require.NoError(t, ctrl.handleAddOrUpdateVpc(name))
				} else {
					require.NoError(t, ctrl.reconcileCustomVpcStaticRoute(t.Context(), subnet))
				}
				routes := listCustomVpcSourceRoutes(t, nb, name, util.MainRouteTable, cidr)
				require.Len(t, routes, 1)
				require.Equal(t, hop, routes[0].Nexthop)
				require.Equal(t, existing[0].UUID, routes[0].UUID)
			}
		})
	}
}
