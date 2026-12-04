package controller

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	kubevirtv1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/kubecli"

	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnnb"
)

func TestVMNetworkPortRetention(t *testing.T) {
	t.Parallel()

	defaultNetwork := kubevirtv1.Network{
		Name: "primary",
		Multus: &kubevirtv1.MultusNetwork{
			NetworkName: "shared", Default: true,
		},
	}
	secondaryA := kubevirtv1.Network{
		Name:   "secondary-a",
		Multus: &kubevirtv1.MultusNetwork{NetworkName: "default/shared"},
	}
	secondaryB := kubevirtv1.Network{
		Name:   "secondary-b",
		Multus: &kubevirtv1.MultusNetwork{NetworkName: "shared"},
	}
	otherNetwork := kubevirtv1.Network{
		Name:   "other",
		Multus: &kubevirtv1.MultusNetwork{NetworkName: "other/shared"},
	}

	for _, tt := range []struct {
		name          string
		networks      []kubevirtv1.Network
		ports         []string
		defaultMultus bool
	}{
		{
			name: "pod network",
			networks: []kubevirtv1.Network{{
				Name: "default", Pod: &kubevirtv1.PodNetwork{},
			}},
		},
		{
			name:     "single secondary",
			networks: []kubevirtv1.Network{secondaryA},
			ports:    []string{"vm.default.shared.default.ovn"},
		},
		{
			name:     "default and secondary share a nad",
			networks: []kubevirtv1.Network{defaultNetwork, secondaryA},
			ports: []string{
				"vm.default.shared.default.ovn",
				"vm.default.shared.default.ovn.pod34a0261db67",
			},
			defaultMultus: true,
		},
		{
			name:     "two secondaries share a nad",
			networks: []kubevirtv1.Network{secondaryA, secondaryB},
			ports: []string{
				"vm.default.shared.default.ovn.pod34a0261db67",
				"vm.default.shared.default.ovn.pod9f3e3d3b484",
			},
		},
		{
			name:     "same nad name in different namespaces",
			networks: []kubevirtv1.Network{secondaryA, otherNetwork},
			ports: []string{
				"vm.default.shared.default.ovn",
				"vm.default.shared.other.ovn",
			},
		},
		{
			name:          "secondary removed from shared nad",
			networks:      []kubevirtv1.Network{defaultNetwork},
			ports:         []string{"vm.default.shared.default.ovn"},
			defaultMultus: true,
		},
		{
			name:     "secondary changed to another nad",
			networks: []kubevirtv1.Network{defaultNetwork, otherNetwork},
			ports: []string{
				"vm.default.shared.default.ovn",
				"vm.default.shared.other.ovn",
			},
			defaultMultus: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ports, defaultMultus := vmAttachmentPortNames("vm", "default", tt.networks)
			require.ElementsMatch(t, tt.ports, ports)
			require.Equal(t, tt.defaultMultus, defaultMultus)

			vm := kubevirtv1.VirtualMachine{
				Name: "vm", Namespace: "default",
				Spec: kubevirtv1.VirtualMachineSpec{Template: vmTemplate(tt.networks, nil)},
			}
			for _, nonPrimary := range []bool{false, true} {
				c := &Controller{config: &Configuration{
					EnableKeepVMIP: true, EnableNonPrimaryCNI: nonPrimary,
					KubevirtClient: mockKubevirtList(t, &kubevirtv1.VirtualMachineList{Items: []kubevirtv1.VirtualMachine{vm}}, nil),
				}}
				keptPorts, err := c.getVMLsps()
				require.NoError(t, err)
				expected := append([]string(nil), tt.ports...)
				if !defaultMultus && !nonPrimary {
					expected = append(expected, "vm.default")
				}
				require.ElementsMatch(t, expected, keptPorts)
			}

			ctrl := gomock.NewController(t)
			vms := kubecli.NewMockVirtualMachineInterface(ctrl)
			vms.EXPECT().Get(gomock.Any(), "vm", gomock.Any()).Return(&vm, nil)
			client := kubecli.NewMockKubevirtClient(ctrl)
			client.EXPECT().VirtualMachine("default").Return(vms)
			c := &Controller{config: &Configuration{KubevirtClient: client}}
			existingPorts := []ovnnb.LogicalSwitchPort{
				{Name: "vm.default.shared.default.ovn"},
				{Name: "vm.default.shared.default.ovn.pod34a0261db67"},
				{Name: "vm.default.shared.default.ovn.pod9f3e3d3b484"},
				{Name: "vm.default.shared.other.ovn"},
				{Name: "vm.default.removed.default.ovn.pode1f79758cc4"},
				{Name: "vm.default"},
			}
			orphaned := c.getVMOrphanedAttachmentPorts("default", "vm", existingPorts)
			if len(tt.ports) == 0 {
				require.Nil(t, orphaned)
				return
			}
			for _, port := range tt.ports {
				require.NotContains(t, orphaned, port)
			}
			require.Contains(t, orphaned, "vm.default.removed.default.ovn.pode1f79758cc4")
			require.Equal(t, defaultMultus, orphaned["vm.default"])
			if tt.name == "secondary removed from shared nad" || tt.name == "secondary changed to another nad" {
				require.Contains(t, orphaned, "vm.default.shared.default.ovn.pod34a0261db67")
			}
		})
	}
}
