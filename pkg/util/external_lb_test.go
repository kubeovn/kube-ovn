package util

import (
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/validate/content"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
)

func TestExternalLBInterface(t *testing.T) {
	subnet := kubeovnv1.Subnet{Spec: kubeovnv1.SubnetSpec{
		ExternalLBInterface: "mlb0", EnableExternalLBAddress: true, Vlan: "vlan1", CIDRBlock: "192.0.2.0/24", Vpc: DefaultVpc,
	}}
	require.NoError(t, ValidateExternalLBInterface(subnet))
	for name, cidr := range map[string]string{
		"IPv4":       "192.0.2.0/24",
		"IPv6":       "2001:db8::/64",
		"dual stack": "192.0.2.0/24,2001:db8::/64",
	} {
		t.Run(name, func(t *testing.T) {
			changed := subnet.DeepCopy()
			changed.Spec.CIDRBlock = cidr
			require.NoError(t, ValidateExternalLBInterface(*changed))
		})
	}
	tests := map[string]func(*kubeovnv1.Subnet){
		"reserved":         func(s *kubeovnv1.Subnet) { s.Spec.ExternalLBInterface = "br-int" },
		"path":             func(s *kubeovnv1.Subnet) { s.Spec.ExternalLBInterface = "../mlb0" },
		"too long":         func(s *kubeovnv1.Subnet) { s.Spec.ExternalLBInterface = "abcdefghijklmnop" },
		"MAC":              func(s *kubeovnv1.Subnet) { s.Spec.CIDRBlock = "mac" },
		"duplicate family": func(s *kubeovnv1.Subnet) { s.Spec.CIDRBlock = "192.0.2.0/24,198.51.100.0/24" },
		"overlay":          func(s *kubeovnv1.Subnet) { s.Spec.Vlan = "" },
		"disabled":         func(s *kubeovnv1.Subnet) { s.Spec.EnableExternalLBAddress = false },
		"logical gateway":  func(s *kubeovnv1.Subnet) { s.Spec.LogicalGateway = true },
		"u2o":              func(s *kubeovnv1.Subnet) { s.Spec.U2OInterconnection = true },
		"routed":           func(s *kubeovnv1.Subnet) { s.Spec.Routed = true },
		"foreign provider": func(s *kubeovnv1.Subnet) { s.Spec.Provider = "example.net" },
		"LB disabled":      func(s *kubeovnv1.Subnet) { s.Spec.EnableLb = new(false) },
	}
	for _, provider := range []string{OvnProvider, "", "nad.namespace.ovn"} {
		t.Run("OVN provider "+provider, func(t *testing.T) {
			changed := subnet.DeepCopy()
			changed.Spec.Provider = provider
			require.NoError(t, ValidateExternalLBInterface(*changed))
		})
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			changed := subnet.DeepCopy()
			mutate(changed)
			require.Error(t, ValidateExternalLBInterface(*changed))
			changed.Spec.ExternalLBInterface = ""
			require.NoError(t, ValidateExternalLBInterface(*changed))
		})
	}
	configured := subnet.DeepCopy()
	configured.Spec.Vpc = "configured-default"
	require.NoError(t, ValidateExternalLBVPC(configured, configured.Spec.Vpc))
	require.ErrorContains(t, ValidateExternalLBVPC(configured, DefaultVpc), "default VPC")
	mac := ExternalLBInterfaceMAC("node1", "uid1")
	require.Equal(t, mac, ExternalLBInterfaceMAC("node1", "uid1"))
	require.NotEqual(t, mac, ExternalLBInterfaceMAC("node2", "uid1"))
	require.NotEqual(t, mac, ExternalLBInterfaceMAC("node1", "uid2"))
	require.Equal(t, byte(2), mac[0]&3, "locally administered unicast MAC")
}

func TestExternalLBReadyLabel(t *testing.T) {
	seen := make(map[string]bool)
	for _, name := range []string{"mlb0", "mlb_", "mlb-", "mlb-ready", "mlb_-ready"} {
		label := ExternalLBReadyLabel(name)
		require.Empty(t, content.IsLabelKey(label), name)
		require.False(t, seen[label], name)
		seen[label] = true
	}
	require.Equal(t, "ovn.kubernetes.io/external-lb-mlb0", ExternalLBReadyLabel("mlb0"))
}
