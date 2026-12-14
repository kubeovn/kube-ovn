package controller

import (
	"encoding/hex"
	"errors"
	"testing"

	"github.com/cnf/structhash"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/keymutex"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	kubeovnfake "github.com/kubeovn/kube-ovn/pkg/client/clientset/versioned/fake"
	kubeovnlister "github.com/kubeovn/kube-ovn/pkg/client/listers/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/ovs"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnnb"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func mockLsp() *ovnnb.LogicalSwitchPort {
	return &ovnnb.LogicalSwitchPort{
		ExternalIDs: map[string]string{
			"associated_sg_default-securitygroup": "false",
			"associated_sg_sg":                    "true",
			"security_groups":                     "sg",
		},
	}
}

func Test_getPortSg(t *testing.T) {
	t.Run("only have one sg", func(t *testing.T) {
		c := &Controller{}
		port := mockLsp()
		out, err := c.getPortSg(port)
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"sg"}, out)
	})

	t.Run("have two and more sgs", func(t *testing.T) {
		c := &Controller{}
		port := mockLsp()
		port.ExternalIDs["associated_sg_default-securitygroup"] = "true"
		out, err := c.getPortSg(port)
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"sg", "default-securitygroup"}, out)
	})
}

func Test_updateDenyAllSgPortsIncludesPortsWithMissingSecurityGroups(t *testing.T) {
	fakeController := newFakeController(t)
	ctrl := fakeController.fakeController
	mockOvnClient := fakeController.mockOvnClient

	ports := []ovnnb.LogicalSwitchPort{
		{
			Name: "early",
			ExternalIDs: map[string]string{
				sgsKey: "later",
			},
		},
		{
			Name: "existing",
			ExternalIDs: map[string]string{
				sgsKey: "ready",
			},
		},
	}
	mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(true, map[string]string{sgsKey: ""}).Return(ports, nil)
	mockOvnClient.EXPECT().PortGroupSetPorts(ovs.GetSgPortGroupName(util.DenyAllSecurityGroup), []string{"early", "existing"}).Return(nil)

	require.NoError(t, ctrl.updateDenyAllSgPorts())
}

func TestSyncSgLogicalPortQueuesDenyAllWhenPortGroupIsNotReady(t *testing.T) {
	fc := newFakeController(t)
	ctrl := fc.fakeController
	ctrl.sgKeyMutex = keymutex.NewHashed(0)
	ctrl.addOrUpdateSgQueue = newTypedRateLimitingQueue[string](t.Name(), nil)
	t.Cleanup(ctrl.addOrUpdateSgQueue.ShutDown)
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, indexer.Add(&kubeovnv1.SecurityGroup{Name: "later"}))
	ctrl.sgsLister = kubeovnlister.NewSecurityGroupLister(indexer)
	ports := []ovnnb.LogicalSwitchPort{{Name: "early", ExternalIDs: map[string]string{sgsKey: "later"}}}
	pgErr := errors.New("port group is not ready")
	fc.mockOvnClient.EXPECT().ListLogicalSwitchPorts(false, map[string]string{"associated_sg_later": "true"}, nil).Return(ports, nil)
	fc.mockOvnClient.EXPECT().PortGroupSetPorts("", []string{"early"}).Return(pgErr)

	require.ErrorIs(t, ctrl.syncSgLogicalPort("later"), pgErr)
	require.Equal(t, 1, ctrl.addOrUpdateSgQueue.Len())
	key, shutdown := ctrl.addOrUpdateSgQueue.Get()
	require.False(t, shutdown)
	defer ctrl.addOrUpdateSgQueue.Done(key)
	require.Equal(t, util.DenyAllSecurityGroup, key)
	fc.mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(true, map[string]string{sgsKey: ""}).Return(ports, nil)
	fc.mockOvnClient.EXPECT().PortGroupSetPorts(ovs.GetSgPortGroupName(util.DenyAllSecurityGroup), []string{"early"}).Return(nil)
	require.NoError(t, ctrl.handleAddOrUpdateSg(key, false))
}

func TestSyncSgLogicalPortIncludesVipWithoutPortSecurity(t *testing.T) {
	fc := newFakeController(t)
	ctrl := fc.fakeController
	ctrl.sgKeyMutex = keymutex.NewHashed(0)

	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, indexer.Add(&kubeovnv1.SecurityGroup{
		Name:   "target",
		Status: kubeovnv1.SecurityGroupStatus{PortGroup: "target-pg"},
	}))
	ctrl.sgsLister = kubeovnlister.NewSecurityGroupLister(indexer)

	ports := []ovnnb.LogicalSwitchPort{{
		Name:        "attacker-port",
		Addresses:   []string{"00:00:00:00:00:01 10.16.0.10"},
		ExternalIDs: map[string]string{"vips": "10.16.0.99,fd00::99"},
	}}
	fc.mockOvnClient.EXPECT().ListLogicalSwitchPorts(false, map[string]string{"associated_sg_target": "true"}, nil).Return(ports, nil)
	fc.mockOvnClient.EXPECT().PortGroupSetPorts("target-pg", []string{"attacker-port"}).Return(nil)
	fc.mockOvnClient.EXPECT().AddressSetUpdateAddress(ovs.GetSgV4AssociatedName("target"), "10.16.0.10", "10.16.0.99").Return(nil)
	fc.mockOvnClient.EXPECT().AddressSetUpdateAddress(ovs.GetSgV6AssociatedName("target"), "fd00::99").Return(nil)

	require.NoError(t, ctrl.syncSgLogicalPort("target"))
}

func TestReconcilePortSgRefreshesDenyAllAfterMetadataIsWritten(t *testing.T) {
	for _, tc := range []struct {
		name, oldGroup, newGroup string
	}{
		{name: "add missing group", newGroup: "later"},
		{name: "remove missing group", oldGroup: "later"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fc := newFakeController(t)
			ctrl := fc.fakeController
			ctrl.addOrUpdateSgQueue = newTypedRateLimitingQueue[string](t.Name()+"deny-all", nil)
			ctrl.syncSgPortsQueue = newTypedRateLimitingQueue[string](t.Name()+"ports", nil)
			t.Cleanup(ctrl.addOrUpdateSgQueue.ShutDown)
			t.Cleanup(ctrl.syncSgPortsQueue.ShutDown)
			port := &ovnnb.LogicalSwitchPort{Name: "early", ExternalIDs: map[string]string{sgsKey: tc.oldGroup}}
			associated := "true"
			if tc.oldGroup != "" {
				port.ExternalIDs["associated_sg_later"] = "true"
				associated = "false"
			}
			fc.mockOvnClient.EXPECT().GetLogicalSwitchPort(port.Name, false).Return(port, nil)
			fc.mockOvnClient.EXPECT().SetLogicalSwitchPortExternalIDs(port.Name, map[string]string{"associated_sg_later": associated}).Return(nil)
			fc.mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(true, map[string]string{sgsKey: ""}).DoAndReturn(func(bool, map[string]string) ([]ovnnb.LogicalSwitchPort, error) {
				if port.ExternalIDs[sgsKey] == "" {
					return nil, nil
				}
				return []ovnnb.LogicalSwitchPort{*port}, nil
			}).Times(2)
			oldPorts, newPorts := []string{}, []string{}
			if tc.oldGroup != "" {
				oldPorts = append(oldPorts, port.Name)
			}
			if tc.newGroup != "" {
				newPorts = append(newPorts, port.Name)
			}
			gomock.InOrder(
				fc.mockOvnClient.EXPECT().PortGroupSetPorts(ovs.GetSgPortGroupName(util.DenyAllSecurityGroup), gomock.Eq(oldPorts)).Return(nil),
				fc.mockOvnClient.EXPECT().PortGroupSetPorts(ovs.GetSgPortGroupName(util.DenyAllSecurityGroup), gomock.Eq(newPorts)).Return(nil),
			)
			fc.mockOvnClient.EXPECT().SetLogicalSwitchPortExternalIDs(port.Name, map[string]string{sgsKey: tc.newGroup}).DoAndReturn(func(string, map[string]string) error {
				// Consume the earlier SG event and deny-all scan before the metadata write.
				for ctrl.syncSgPortsQueue.Len() != 0 {
					key, shutdown := ctrl.syncSgPortsQueue.Get()
					require.False(t, shutdown)
					ctrl.syncSgPortsQueue.Done(key)
				}
				require.NoError(t, ctrl.updateDenyAllSgPorts())
				port.ExternalIDs[sgsKey] = tc.newGroup
				return nil
			})

			require.NoError(t, ctrl.reconcilePortSg(port.Name, tc.newGroup))
			require.Equal(t, 1, ctrl.addOrUpdateSgQueue.Len())
			key, shutdown := ctrl.addOrUpdateSgQueue.Get()
			require.False(t, shutdown)
			defer ctrl.addOrUpdateSgQueue.Done(key)
			require.Equal(t, util.DenyAllSecurityGroup, key)
			require.NoError(t, ctrl.updateDenyAllSgPorts())
		})
	}
}

func TestHandleAddOrUpdateSgForceRecordsRuleHashes(t *testing.T) {
	fc := newFakeController(t)
	ctrl := fc.fakeController

	sg := &kubeovnv1.SecurityGroup{
		Name: "test-sg",
		Spec: kubeovnv1.SecurityGroupSpec{
			Tier: util.SecurityGroupAPITierMinimum,
			IngressRules: []kubeovnv1.SecurityGroupRule{{
				IPVersion:     "ipv4",
				Priority:      1,
				RemoteType:    kubeovnv1.SgRemoteTypeAddress,
				RemoteAddress: "10.0.0.0/8",
				Protocol:      kubeovnv1.SgProtocolALL,
				Policy:        kubeovnv1.SgPolicy(ovnnb.ACLActionAllow),
			}},
			EgressRules: []kubeovnv1.SecurityGroupRule{{
				IPVersion:     "ipv4",
				Priority:      1,
				RemoteType:    kubeovnv1.SgRemoteTypeAddress,
				RemoteAddress: "192.168.0.0/16",
				Protocol:      kubeovnv1.SgProtocolALL,
				Policy:        kubeovnv1.SgPolicy(ovnnb.ACLActionAllow),
			}},
		},
	}
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, indexer.Add(sg))
	ctrl.sgsLister = kubeovnlister.NewSecurityGroupLister(indexer)
	ctrl.sgKeyMutex = keymutex.NewHashed(0)
	ctrl.syncSgPortsQueue = newTypedRateLimitingQueue[string]("TestSyncSecurityGroupPorts", nil)
	ctrl.config.KubeOvnClient = kubeovnfake.NewSimpleClientset()
	_, err := ctrl.config.KubeOvnClient.KubeovnV1().SecurityGroups().Create(t.Context(), sg, metav1.CreateOptions{})
	require.NoError(t, err)

	fc.mockOvnClient.EXPECT().CreatePortGroup(ovs.GetSgPortGroupName(sg.Name), map[string]string{
		"type": "security_group",
		sgKey:  sg.Name,
	}).Return(nil)
	fc.mockOvnClient.EXPECT().CreateAddressSet(ovs.GetSgV4AssociatedName(sg.Name), map[string]string{sgKey: sg.Name}).Return(nil)
	fc.mockOvnClient.EXPECT().CreateAddressSet(ovs.GetSgV6AssociatedName(sg.Name), map[string]string{sgKey: sg.Name}).Return(nil)
	fc.mockOvnClient.EXPECT().UpdateSgACL(gomock.Any(), ovnnb.ACLDirectionToLport).Return(nil)
	fc.mockOvnClient.EXPECT().CreateSgBaseACL(sg.Name, ovnnb.ACLDirectionToLport).Return(nil)
	fc.mockOvnClient.EXPECT().UpdateSgACL(gomock.Any(), ovnnb.ACLDirectionFromLport).Return(nil)
	fc.mockOvnClient.EXPECT().CreateSgBaseACL(sg.Name, ovnnb.ACLDirectionFromLport).Return(nil)

	require.NoError(t, ctrl.handleAddOrUpdateSg(sg.Name, true))
	updated, err := ctrl.config.KubeOvnClient.KubeovnV1().SecurityGroups().Get(t.Context(), sg.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, hex.EncodeToString(structhash.Md5(sg.Spec.IngressRules, 1)), updated.Status.IngressMd5)
	require.Equal(t, hex.EncodeToString(structhash.Md5(sg.Spec.EgressRules, 1)), updated.Status.EgressMd5)
	require.True(t, updated.Status.IngressLastSyncSuccess)
	require.True(t, updated.Status.EgressLastSyncSuccess)
}

type sgSyncStatusTestCase struct {
	name                                string
	tier                                int
	ingressRules, egressRules           []kubeovnv1.SecurityGroupRule
	lastSyncedIngress, lastSyncedEgress []kubeovnv1.SecurityGroupRule
	allowSameGroupTraffic               bool
	ingressSynced, egressSynced         bool
	expectedError                       string
}

func TestHandleAddOrUpdateSgClearsOnlyInvalidSyncStatus(t *testing.T) {
	for _, tc := range sgSyncStatusTestCases() {
		t.Run(tc.name, func(t *testing.T) {
			assertSgSyncStatus(t, tc)
		})
	}
}

func sgSyncStatusTestCases() []sgSyncStatusTestCase {
	validRule := kubeovnv1.SecurityGroupRule{
		IPVersion:     "ipv4",
		Priority:      1,
		RemoteType:    kubeovnv1.SgRemoteTypeAddress,
		RemoteAddress: "10.0.0.1/32",
		Protocol:      kubeovnv1.SgProtocolICMP,
		Policy:        kubeovnv1.SgPolicy(ovnnb.ACLActionAllow),
	}
	invalidRule := validRule
	invalidRule.RemoteAddress = "10.0.0.1/32,10.0.0.2/32"
	invalidLocalRule := validRule
	invalidLocalRule.LocalAddress = "192.0.2.1/32,192.0.2.2/32"
	changedRule := validRule
	changedRule.RemoteAddress = "10.0.0.2/32"
	synced := []kubeovnv1.SecurityGroupRule{validRule}
	invalid := []kubeovnv1.SecurityGroupRule{invalidRule}
	invalidLocal := []kubeovnv1.SecurityGroupRule{invalidLocalRule}
	changed := []kubeovnv1.SecurityGroupRule{changedRule}

	return []sgSyncStatusTestCase{
		{
			name: "invalid ingress preserves synced egress", ingressRules: invalid, egressRules: synced,
			lastSyncedIngress: synced, lastSyncedEgress: synced, egressSynced: true,
		},
		{
			name: "invalid ingress clears changed egress", ingressRules: invalid, egressRules: changed,
			lastSyncedIngress: synced, lastSyncedEgress: synced,
		},
		{
			name:         "invalid ingress and changed allow same group traffic clears both statuses",
			ingressRules: invalid, egressRules: synced, lastSyncedIngress: synced, lastSyncedEgress: synced,
			allowSameGroupTraffic: true,
		},
		{
			name: "invalid local address clears ingress status", ingressRules: invalidLocal, egressRules: synced,
			lastSyncedIngress: synced, lastSyncedEgress: synced, expectedError: "invalid IP or CIDR",
			egressSynced: true,
		},
		{
			name: "invalid egress preserves synced ingress", ingressRules: synced, egressRules: invalid,
			lastSyncedIngress: synced, lastSyncedEgress: synced, ingressSynced: true,
		},
		{
			name: "invalid egress clears changed ingress", ingressRules: changed, egressRules: invalid,
			lastSyncedIngress: synced, lastSyncedEgress: synced,
		},
		{
			name: "invalid tier clears both statuses", tier: util.SecurityGroupAPITierMaximum + 1,
			ingressRules: synced, egressRules: synced, lastSyncedIngress: synced, lastSyncedEgress: synced,
			expectedError: "SecurityGroupTier",
		},
	}
}

func assertSgSyncStatus(t *testing.T, tc sgSyncStatusTestCase) {
	t.Helper()
	fc := newFakeController(t)
	ctrl := fc.fakeController
	ctrl.sgKeyMutex = keymutex.NewHashed(0)
	sg := &kubeovnv1.SecurityGroup{
		Name: "test-sg",
		Spec: kubeovnv1.SecurityGroupSpec{
			Tier: tc.tier, IngressRules: tc.ingressRules, EgressRules: tc.egressRules,
			AllowSameGroupTraffic: tc.allowSameGroupTraffic,
		},
		Status: kubeovnv1.SecurityGroupStatus{
			IngressMd5:             hex.EncodeToString(structhash.Md5(tc.lastSyncedIngress, 1)),
			EgressMd5:              hex.EncodeToString(structhash.Md5(tc.lastSyncedEgress, 1)),
			IngressLastSyncSuccess: true, EgressLastSyncSuccess: true,
		},
	}
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, indexer.Add(sg))
	ctrl.sgsLister = kubeovnlister.NewSecurityGroupLister(indexer)
	_, err := ctrl.config.KubeOvnClient.KubeovnV1().SecurityGroups().Create(t.Context(), sg, metav1.CreateOptions{})
	require.NoError(t, err)

	err = ctrl.handleAddOrUpdateSg(sg.Name, false)
	if tc.expectedError == "" {
		require.ErrorContains(t, err, "invalid IP or CIDR")
	} else {
		require.ErrorContains(t, err, tc.expectedError)
	}
	updated, err := ctrl.config.KubeOvnClient.KubeovnV1().SecurityGroups().Get(t.Context(), sg.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, tc.ingressSynced, updated.Status.IngressLastSyncSuccess)
	require.Equal(t, tc.egressSynced, updated.Status.EgressLastSyncSuccess)
}

func Test_validateSgRule(t *testing.T) {
	t.Parallel()

	ctrl := &Controller{}
	baseSG := func(rules ...kubeovnv1.SecurityGroupRule) *kubeovnv1.SecurityGroup {
		return &kubeovnv1.SecurityGroup{
			Name: "test-sg",
			Spec: kubeovnv1.SecurityGroupSpec{
				Tier:         util.SecurityGroupAPITierMinimum,
				IngressRules: rules,
			},
		}
	}

	t.Run("valid local address as CIDR", func(t *testing.T) {
		t.Parallel()

		sg := baseSG(kubeovnv1.SecurityGroupRule{
			IPVersion:     "ipv4",
			Priority:      1,
			RemoteType:    kubeovnv1.SgRemoteTypeAddress,
			RemoteAddress: "10.0.0.0/8",
			LocalAddress:  "192.168.1.0/24",
			Protocol:      "all",
			Policy:        kubeovnv1.SgPolicy(ovnnb.ACLActionAllow),
		})
		err := ctrl.validateSgRule(sg)
		require.NoError(t, err)
	})

	t.Run("valid local address as IP", func(t *testing.T) {
		t.Parallel()

		sg := baseSG(kubeovnv1.SecurityGroupRule{
			IPVersion:     "ipv4",
			Priority:      1,
			RemoteType:    kubeovnv1.SgRemoteTypeAddress,
			RemoteAddress: "10.0.0.1",
			LocalAddress:  "192.168.1.100",
			Protocol:      "all",
			Policy:        kubeovnv1.SgPolicy(ovnnb.ACLActionAllow),
		})
		err := ctrl.validateSgRule(sg)
		require.NoError(t, err)
	})

	t.Run("invalid local address CIDR", func(t *testing.T) {
		t.Parallel()

		sg := baseSG(kubeovnv1.SecurityGroupRule{
			IPVersion:     "ipv4",
			Priority:      1,
			RemoteType:    kubeovnv1.SgRemoteTypeAddress,
			RemoteAddress: "10.0.0.1",
			LocalAddress:  "999.999.999.0/24",
			Protocol:      "all",
			Policy:        kubeovnv1.SgPolicy(ovnnb.ACLActionAllow),
		})
		err := ctrl.validateSgRule(sg)
		require.ErrorContains(t, err, "invalid IP or CIDR")
	})

	t.Run("invalid local address IP", func(t *testing.T) {
		t.Parallel()

		sg := baseSG(kubeovnv1.SecurityGroupRule{
			IPVersion:     "ipv4",
			Priority:      1,
			RemoteType:    kubeovnv1.SgRemoteTypeAddress,
			RemoteAddress: "10.0.0.1",
			LocalAddress:  "not-an-ip",
			Protocol:      "all",
			Policy:        kubeovnv1.SgPolicy(ovnnb.ACLActionAllow),
		})
		err := ctrl.validateSgRule(sg)
		require.ErrorContains(t, err, "invalid IP or CIDR")
	})

	t.Run("invalid comma separated remote address", func(t *testing.T) {
		t.Parallel()

		sg := baseSG(kubeovnv1.SecurityGroupRule{
			IPVersion:     "ipv4",
			Priority:      1,
			RemoteType:    kubeovnv1.SgRemoteTypeAddress,
			RemoteAddress: "10.0.0.1/32,10.0.0.2/32",
			Protocol:      "all",
			Policy:        kubeovnv1.SgPolicy(ovnnb.ACLActionAllow),
		})
		err := ctrl.validateSgRule(sg)
		require.ErrorContains(t, err, "invalid IP or CIDR")
	})

	t.Run("invalid comma separated local address", func(t *testing.T) {
		t.Parallel()

		sg := baseSG(kubeovnv1.SecurityGroupRule{
			IPVersion:     "ipv4",
			Priority:      1,
			RemoteType:    kubeovnv1.SgRemoteTypeAddress,
			RemoteAddress: "10.0.0.1/32",
			LocalAddress:  "192.168.1.1/32,192.168.1.2/32",
			Protocol:      "all",
			Policy:        kubeovnv1.SgPolicy(ovnnb.ACLActionAllow),
		})
		err := ctrl.validateSgRule(sg)
		require.ErrorContains(t, err, "invalid IP or CIDR")
	})

	t.Run("valid local port range with TCP and local address", func(t *testing.T) {
		t.Parallel()

		sg := baseSG(kubeovnv1.SecurityGroupRule{
			IPVersion:          "ipv4",
			Priority:           1,
			RemoteType:         kubeovnv1.SgRemoteTypeAddress,
			RemoteAddress:      "10.0.0.1",
			LocalAddress:       "192.168.1.100",
			Protocol:           "tcp",
			Policy:             kubeovnv1.SgPolicy(ovnnb.ACLActionAllow),
			PortRangeMin:       80,
			PortRangeMax:       443,
			SourcePortRangeMin: 1024,
			SourcePortRangeMax: 65535,
		})
		err := ctrl.validateSgRule(sg)
		require.NoError(t, err)
	})

	t.Run("invalid local port range out of bounds", func(t *testing.T) {
		t.Parallel()

		sg := baseSG(kubeovnv1.SecurityGroupRule{
			IPVersion:          "ipv4",
			Priority:           1,
			RemoteType:         kubeovnv1.SgRemoteTypeAddress,
			RemoteAddress:      "10.0.0.1",
			LocalAddress:       "192.168.1.100",
			Protocol:           "tcp",
			Policy:             kubeovnv1.SgPolicy(ovnnb.ACLActionAllow),
			PortRangeMin:       80,
			PortRangeMax:       443,
			SourcePortRangeMin: 0,
			SourcePortRangeMax: 65535,
		})
		err := ctrl.validateSgRule(sg)
		require.ErrorContains(t, err, "sourcePortRange is out of range")
	})

	t.Run("invalid local port range min greater than max", func(t *testing.T) {
		t.Parallel()

		sg := baseSG(kubeovnv1.SecurityGroupRule{
			IPVersion:          "ipv4",
			Priority:           1,
			RemoteType:         kubeovnv1.SgRemoteTypeAddress,
			RemoteAddress:      "10.0.0.1",
			LocalAddress:       "192.168.1.100",
			Protocol:           "udp",
			Policy:             kubeovnv1.SgPolicy(ovnnb.ACLActionAllow),
			PortRangeMin:       80,
			PortRangeMax:       443,
			SourcePortRangeMin: 9000,
			SourcePortRangeMax: 8000,
		})
		err := ctrl.validateSgRule(sg)
		require.ErrorContains(t, err, "range Minimum value greater than maximum value")
	})

	t.Run("unknown protocol", func(t *testing.T) {
		t.Parallel()

		for _, protocol := range []kubeovnv1.SgProtocol{"gre", "TCP", "sctp"} {
			t.Run(string(protocol), func(t *testing.T) {
				t.Parallel()

				sg := baseSG(kubeovnv1.SecurityGroupRule{
					IPVersion:     "ipv4",
					Priority:      1,
					RemoteType:    kubeovnv1.SgRemoteTypeAddress,
					RemoteAddress: "10.0.0.1",
					Protocol:      protocol,
					Policy:        kubeovnv1.SgPolicyAllow,
				})
				err := ctrl.validateSgRule(sg)
				require.ErrorContains(t, err, "invalid security group protocol")
			})
		}
	})
}

func TestSyncSecurityGroupSkipsLegacyInvalidProtocol(t *testing.T) {
	for _, direction := range []string{"ingress", "egress"} {
		t.Run(direction, func(t *testing.T) {
			client := newInMemoryOVNNbClient(t)
			fc := newFakeController(t)
			ctrl := fc.fakeController
			ctrl.OVNNbClient = client
			ctrl.OVNNbTables = client
			ctrl.sgKeyMutex = keymutex.NewHashed(0)
			ctrl.syncSgPortsQueue = newTypedRateLimitingQueue[string](t.Name(), nil)
			t.Cleanup(ctrl.syncSgPortsQueue.ShutDown)
			rule := kubeovnv1.SecurityGroupRule{
				IPVersion: "ipv4", Priority: 1, RemoteType: kubeovnv1.SgRemoteTypeAddress,
				RemoteAddress: "192.0.2.1", Protocol: "gre", Policy: kubeovnv1.SgPolicyAllow,
			}
			invalid := &kubeovnv1.SecurityGroup{
				Name: "legacy-invalid",
				Spec: kubeovnv1.SecurityGroupSpec{Tier: util.SecurityGroupAPITierMinimum},
			}
			if direction == "ingress" {
				invalid.Spec.IngressRules = []kubeovnv1.SecurityGroupRule{rule}
			} else {
				invalid.Spec.EgressRules = []kubeovnv1.SecurityGroupRule{rule}
			}
			pgName := ovs.GetSgPortGroupName(invalid.Name)
			require.NoError(t, client.CreatePortGroup(pgName, nil))
			valid := &kubeovnv1.SecurityGroup{
				Name: "valid",
				Spec: kubeovnv1.SecurityGroupSpec{
					Tier: util.SecurityGroupAPITierMinimum,
					IngressRules: []kubeovnv1.SecurityGroupRule{{
						IPVersion: "ipv4", Priority: 1, RemoteType: kubeovnv1.SgRemoteTypeAddress,
						RemoteAddress: "192.0.2.2", Protocol: kubeovnv1.SgProtocolTCP,
						PortRangeMin: 80, PortRangeMax: 80, Policy: kubeovnv1.SgPolicyAllow,
					}},
				},
			}
			indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			require.NoError(t, indexer.Add(invalid))
			require.NoError(t, indexer.Add(valid))
			ctrl.sgsLister = kubeovnlister.NewSecurityGroupLister(indexer)
			ctrl.config.KubeOvnClient = kubeovnfake.NewSimpleClientset()
			for _, sg := range []*kubeovnv1.SecurityGroup{invalid, valid} {
				_, err := ctrl.config.KubeOvnClient.KubeovnV1().SecurityGroups().Create(t.Context(), sg, metav1.CreateOptions{})
				require.NoError(t, err)
			}

			require.NoError(t, ctrl.syncSecurityGroup())
			updated, err := ctrl.config.KubeOvnClient.KubeovnV1().SecurityGroups().Get(t.Context(), valid.Name, metav1.GetOptions{})
			require.NoError(t, err)
			require.True(t, updated.Status.IngressLastSyncSuccess)
			pg, err := client.GetPortGroup(ovs.GetSgPortGroupName(valid.Name), false)
			require.NoError(t, err)
			require.NotEmpty(t, pg.ACLs)
			pg, err = client.GetPortGroup(pgName, false)
			require.NoError(t, err)
			require.Empty(t, pg.ACLs)
		})
	}
}

func TestSyncSecurityGroupReturnsDatabaseError(t *testing.T) {
	fc := newFakeController(t)
	ctrl := fc.fakeController
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	sg := &kubeovnv1.SecurityGroup{Name: "valid", Spec: kubeovnv1.SecurityGroupSpec{Tier: util.SecurityGroupAPITierMinimum}}
	require.NoError(t, indexer.Add(sg))
	ctrl.sgsLister = kubeovnlister.NewSecurityGroupLister(indexer)
	dbErr := errors.New("database unavailable")
	fc.mockOvnClient.EXPECT().GetPortGroup(ovs.GetSgPortGroupName(sg.Name), true).Return(nil, dbErr)

	require.ErrorIs(t, ctrl.syncSecurityGroup(), dbErr)
}

// With external VPC support enabled, a port kube-ovn did not create (no vendor=kube-ovn, for
// example a VM NIC another system attaches to a kube-ovn subnet) that joins a security group
// must get the deny-all fallback too; syncSgLogicalPort already puts it in the group's port
// group, so without deny-all only the group's allow ACLs would apply. Without external VPC
// support, deny-all keeps kube-ovn's own ports only, as before.
func TestUpdateDenyAllSgPortsIncludesExternalPortsWithExternalVpc(t *testing.T) {
	for _, externalVpc := range []bool{false, true} {
		for _, provider := range []bool{false, true} {
			name := map[bool]string{false: "external-vpc-off", true: "external-vpc-on"}[externalVpc] +
				"/" + map[bool]string{false: "legacy", true: "provider"}[provider]
			t.Run(name, func(t *testing.T) {
				nb := newInMemoryOVNNbClient(t)
				c := &Controller{OVNNbClient: nb, config: &Configuration{EnableExternalVpc: externalVpc}}
				if provider {
					c.OVNNbTables = nb
				}
				require.NoError(t, nb.CreateLogicalSwitch("ls", "", "10.0.0.0/24", "10.0.0.1", "", false, false))
				denyAll := ovs.GetSgPortGroupName(util.DenyAllSecurityGroup)
				require.NoError(t, nb.CreatePortGroup(denyAll, map[string]string{"vendor": util.CniTypeName}))

				// kube-ovn's own port in a security group
				require.NoError(t, nb.CreateBareLogicalSwitchPort("ls", "kube-ovn-port", "10.0.0.2", "00:00:00:00:00:02"))
				require.NoError(t, nb.SetLogicalSwitchPortExternalIDs("kube-ovn-port", map[string]string{sgsKey: "sg1"}))
				// a port another system created, in a security group (no vendor=kube-ovn)
				require.NoError(t, nb.CreateBareLogicalSwitchPort("ls", "external-port", "10.0.0.3", "00:00:00:00:00:03"))
				external, err := nb.GetLogicalSwitchPort("external-port", false)
				require.NoError(t, err)
				external.ExternalIDs = map[string]string{sgsKey: "sg1", "associated_sg_sg1": "true"}
				require.NoError(t, nb.UpdateLogicalSwitchPort(external, &external.ExternalIDs))
				// a port another system created, in no security group: never deny-all
				require.NoError(t, nb.CreateBareLogicalSwitchPort("ls", "external-plain", "10.0.0.4", "00:00:00:00:00:04"))
				plain, err := nb.GetLogicalSwitchPort("external-plain", false)
				require.NoError(t, err)
				plain.ExternalIDs = map[string]string{"owner": "other"}
				require.NoError(t, nb.UpdateLogicalSwitchPort(plain, &plain.ExternalIDs))

				require.NoError(t, c.updateDenyAllSgPorts())

				pg, err := nb.GetPortGroup(denyAll, false)
				require.NoError(t, err)
				all, err := nb.ListLogicalSwitchPorts(false, nil, nil)
				require.NoError(t, err)
				names := make(map[string]string, len(all))
				for _, lsp := range all {
					names[lsp.UUID] = lsp.Name
				}
				members := make([]string, 0, len(pg.Ports))
				for _, uuid := range pg.Ports {
					members = append(members, names[uuid])
				}
				want := []string{"kube-ovn-port"}
				if externalVpc {
					want = append(want, "external-port")
				}
				require.ElementsMatch(t, want, members)
			})
		}
	}
}

// A SecurityGroup's ports are rebuilt from the tagged logical switch ports when the sg-resync
// annotation changes value; a spec change still only queues the group's ACL update.
func TestEnqueueUpdateSgResyncAnnotation(t *testing.T) {
	newSg := func(annotations map[string]string, ingressPriority int) *kubeovnv1.SecurityGroup {
		return &kubeovnv1.SecurityGroup{
			ObjectMeta: metav1.ObjectMeta{Name: "sg1", Annotations: annotations},
			Spec:       kubeovnv1.SecurityGroupSpec{IngressRules: []kubeovnv1.SecurityGroupRule{{Priority: ingressPriority}}},
		}
	}
	tests := []struct {
		name                 string
		oldSg, newSg         *kubeovnv1.SecurityGroup
		wantPorts, wantAddUp int
	}{
		{"annotation added", newSg(nil, 1), newSg(map[string]string{util.SgResyncAnnotation: "1"}, 1), 1, 0},
		{"annotation value changed", newSg(map[string]string{util.SgResyncAnnotation: "1"}, 1), newSg(map[string]string{util.SgResyncAnnotation: "2"}, 1), 1, 0},
		{"annotation unchanged", newSg(map[string]string{util.SgResyncAnnotation: "1"}, 1), newSg(map[string]string{util.SgResyncAnnotation: "1"}, 1), 0, 0},
		{"no annotation, no change", newSg(nil, 1), newSg(nil, 1), 0, 0},
		{"spec change only", newSg(nil, 1), newSg(nil, 2), 0, 1},
		{"spec and annotation change", newSg(nil, 1), newSg(map[string]string{util.SgResyncAnnotation: "x"}, 2), 1, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &Controller{
				syncSgPortsQueue:   newTypedRateLimitingQueue[string]("TestEnqueueUpdateSgPorts", nil),
				addOrUpdateSgQueue: newTypedRateLimitingQueue[string]("TestEnqueueUpdateSgAddUpdate", nil),
			}
			c.enqueueUpdateSg(tt.oldSg, tt.newSg)
			require.Equal(t, tt.wantPorts, c.syncSgPortsQueue.Len())
			require.Equal(t, tt.wantAddUp, c.addOrUpdateSgQueue.Len())
			if tt.wantPorts == 1 {
				key, _ := c.syncSgPortsQueue.Get()
				require.Equal(t, "sg1", key)
			}
		})
	}
}
