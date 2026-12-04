package controller

import (
	"testing"

	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"github.com/stretchr/testify/require"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
)

func TestAddDnatRuleRejectsForeignLoadBalancer(t *testing.T) {
	nbClient := newInMemoryOVNNbClient(t)
	ctrl := &Controller{OVNNbClient: nbClient}
	require.NoError(t, nbClient.CreateLogicalRouter("test-vpc"))
	require.NoError(t, nbClient.CreateLoadBalancer("test-dnat", "tcp"))
	lb, err := nbClient.GetLoadBalancer("test-dnat", false)
	require.NoError(t, err)
	lb.ExternalIDs = map[string]string{"vendor": "other"}
	require.NoError(t, nbClient.UpdateLoadBalancer(lb, &lb.ExternalIDs))

	err = ctrl.AddDnatRule("test-vpc", "test-dnat", "10.0.0.10", "10.0.1.5", "2222", "22", "tcp")
	require.ErrorContains(t, err, "belongs to vendor other")

	lb, err = nbClient.GetLoadBalancer("test-dnat", false)
	require.NoError(t, err)
	require.Empty(t, lb.Vips)
}

func TestDeleteDnatLoadBalancerPreservesDetachedLegacyRow(t *testing.T) {
	nbClient := newInMemoryOVNNbClient(t)
	ctrl := &Controller{OVNNbClient: nbClient}
	dnat := &kubeovnv1.OvnDnatRule{
		Name:   "test-dnat",
		Spec:   kubeovnv1.OvnDnatRuleSpec{Vpc: "test-vpc", ExternalPort: "2222", InternalPort: "22"},
		Status: kubeovnv1.OvnDnatRuleStatus{Vpc: "test-vpc", V4Eip: "10.0.0.10", V4Ip: "10.0.1.5", ExternalPort: "2222", InternalPort: "22"},
	}
	require.NoError(t, nbClient.CreateLogicalRouter(dnat.Status.Vpc))
	require.NoError(t, nbClient.CreateLoadBalancer(dnat.Name, "tcp"))
	require.NoError(t, nbClient.LoadBalancerAddVip(dnat.Name, "10.0.0.10:2222", "10.0.1.5:22"))
	lb, err := nbClient.GetLoadBalancer(dnat.Name, false)
	require.NoError(t, err)
	lb.ExternalIDs = nil
	require.NoError(t, nbClient.UpdateLoadBalancer(lb, &lb.ExternalIDs))

	require.NoError(t, ctrl.deleteDnatLoadBalancer(dnat))
	lb, err = nbClient.GetLoadBalancer(dnat.Name, false)
	require.NoError(t, err)
	require.NotNil(t, lb)
	require.Empty(t, lb.Vips)

	require.NoError(t, nbClient.LogicalRouterUpdateLoadBalancers(dnat.Status.Vpc, ovsdb.MutateOperationInsert, dnat.Name))
	require.NoError(t, ctrl.deleteDnatLoadBalancer(dnat))
	lb, err = nbClient.GetLoadBalancer(dnat.Name, true)
	require.NoError(t, err)
	require.Nil(t, lb)
}
