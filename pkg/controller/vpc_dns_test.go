package controller

import (
	"fmt"
	"testing"

	nadv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	"github.com/stretchr/testify/require"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func newVpcDNSDeploymentTestController(t *testing.T, vpcSubnet *kubeovnv1.Subnet, nonPrimaryCNI bool) *Controller {
	t.Helper()
	image, vip, nad, provider, host := corednsImage, corednsVip, nadName, nadProvider, k8sServiceHost
	t.Cleanup(func() {
		corednsImage, corednsVip, nadName, nadProvider, k8sServiceHost = image, vip, nad, provider, host
	})
	corednsImage, nadName, nadProvider, k8sServiceHost = "coredns:test", "ovn-nad", "ovn-nad.default.ovn", "10.53.0.1"
	defaultSubnet := &kubeovnv1.Subnet{
		Name: util.DefaultSubnet,
		Spec: kubeovnv1.SubnetSpec{CIDRBlock: "10.54.0.0/16", Gateway: "10.54.0.1", Protocol: kubeovnv1.ProtocolIPv4},
	}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Subnets: []*kubeovnv1.Subnet{defaultSubnet, vpcSubnet},
		NetworkAttachments: []*nadv1.NetworkAttachmentDefinition{
			{Name: "vpc-a1-nad", Namespace: "tenant"},
		},
	})
	require.NoError(t, err)
	fc.fakeController.config.EnableNonPrimaryCNI = nonPrimaryCNI
	return fc.fakeController
}

func TestGenVpcDNSDeploymentNonPrimaryCNI(t *testing.T) {
	vpcSubnet := &kubeovnv1.Subnet{
		Name: "vpc-a1",
		Spec: kubeovnv1.SubnetSpec{Vpc: "vpc-a", CIDRBlock: "10.211.1.0/24", Gateway: "10.211.1.1", Provider: "vpc-a1-nad.tenant.ovn"},
	}
	vpcDNS := &kubeovnv1.VpcDns{
		Name: "dns-a",
		Spec: kubeovnv1.VpcDNSSpec{Vpc: "vpc-a", Subnet: "vpc-a1"},
	}

	t.Run("primary CNI keeps the VPC subnet on the default interface", func(t *testing.T) {
		c := newVpcDNSDeploymentTestController(t, vpcSubnet, false)
		dep, err := c.genVpcDNSDeployment(vpcDNS)
		require.NoError(t, err)
		annotations := dep.Spec.Template.Annotations
		require.Equal(t, "vpc-a1", annotations[util.LogicalSwitchAnnotation])
		require.NotContains(t, annotations, util.DefaultNetworkAnnotation)
	})

	t.Run("non-primary CNI attaches the VPC subnet NAD as the default network", func(t *testing.T) {
		c := newVpcDNSDeploymentTestController(t, vpcSubnet, true)
		dep, err := c.genVpcDNSDeployment(vpcDNS)
		require.NoError(t, err)
		annotations := dep.Spec.Template.Annotations
		require.Equal(t, "tenant/vpc-a1-nad", annotations[util.DefaultNetworkAnnotation])
		require.Equal(t, "vpc-a1", annotations[fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, "vpc-a1-nad.tenant.ovn")])
		require.Equal(t, util.DefaultSubnet, annotations[fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, "ovn-nad.default.ovn")])
		require.JSONEq(t, `[{"dst":"10.53.0.1/32","gw":"10.54.0.1"}]`, annotations[fmt.Sprintf(util.RoutesAnnotationTemplate, "ovn-nad.default.ovn")])
	})

	t.Run("non-primary CNI rejects invalid or missing providers", func(t *testing.T) {
		invalid := vpcSubnet.DeepCopy()
		invalid.Spec.Provider = util.OvnProvider
		c := newVpcDNSDeploymentTestController(t, invalid, true)
		_, err := c.genVpcDNSDeployment(vpcDNS)
		require.ErrorContains(t, err, "expected <nad-name>.<nad-namespace>.ovn")

		missing := vpcSubnet.DeepCopy()
		missing.Spec.Provider = "missing.tenant.ovn"
		c = newVpcDNSDeploymentTestController(t, missing, true)
		_, err = c.genVpcDNSDeployment(vpcDNS)
		require.ErrorContains(t, err, "failed to get net-attach-def tenant/missing")
	})

	t.Run("non-primary CNI rejects a provider collision", func(t *testing.T) {
		c := newVpcDNSDeploymentTestController(t, vpcSubnet, true)
		nadProvider = vpcSubnet.Spec.Provider
		_, err := c.genVpcDNSDeployment(vpcDNS)
		require.ErrorContains(t, err, "also the nad-provider")
	})
}
