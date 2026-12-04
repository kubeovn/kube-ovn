package controller

import (
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/cache"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	kubeovnlisters "github.com/kubeovn/kube-ovn/pkg/client/listers/kubeovn/v1"
)

func TestInitIPAMRestoresVipAddresses(t *testing.T) {
	const (
		subnetName = "subnet"
		provider   = "ovn"
		mac        = "7a:98:22:2a:d7:8b"
	)
	tests := []struct {
		name     string
		protocol string
		cidr     string
		gateway  string
		v4ip     string
		v6ip     string
	}{
		{
			name:     "dual-stack",
			protocol: kubeovnv1.ProtocolDual,
			cidr:     "10.0.1.0/24,fd00:abba:0:802::/64",
			gateway:  "10.0.1.1,fd00:abba:0:802::1",
			v4ip:     "10.0.1.7",
			v6ip:     "fd00:abba:0:802::7",
		},
		{
			name:     "ipv6-only",
			protocol: kubeovnv1.ProtocolIPv6,
			cidr:     "fd00:abba:0:802::/64",
			gateway:  "fd00:abba:0:802::1",
			v6ip:     "fd00:abba:0:802::7",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			subnet := &kubeovnv1.Subnet{
				Name: subnetName,
				Spec: kubeovnv1.SubnetSpec{
					Provider:  provider,
					Protocol:  tt.protocol,
					CIDRBlock: tt.cidr,
					Gateway:   tt.gateway,
				},
			}
			vip := &kubeovnv1.Vip{
				Name:   "vip",
				Spec:   kubeovnv1.VipSpec{Subnet: subnetName},
				Status: kubeovnv1.VipStatus{V4ip: tt.v4ip, V6ip: tt.v6ip, Mac: mac},
			}
			fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
				Subnets: []*kubeovnv1.Subnet{subnet},
				Vips:    []*kubeovnv1.Vip{vip},
			})
			require.NoError(t, err)
			c := fc.fakeController

			require.NoError(t, c.InitIPAM())

			addresses := c.ipam.GetPodAddress(vip.Name)
			got := make(map[string]string, len(addresses))
			for _, address := range addresses {
				got[address.IP] = address.Mac
			}
			if tt.v4ip != "" {
				require.Equal(t, mac, got[tt.v4ip])
			}
			if tt.v6ip != "" {
				require.Equal(t, mac, got[tt.v6ip])
			}

			// The vip's IPv6 address must not be handed to anyone else.
			_, _, _, err = c.ipam.GetStaticAddress("pod", "pod-nic", tt.v6ip, nil, subnetName, true)
			require.Error(t, err)
			_, newV6, _, err := c.ipam.GetRandomAddress("pod", "pod-nic", nil, subnetName, "", nil, true)
			require.NoError(t, err)
			require.NotEqual(t, tt.v6ip, newV6)
		})
	}
}

func TestInitIPAMRestoresOvnEipAddresses(t *testing.T) {
	const (
		subnetName = "external"
		mac        = "7a:98:22:2a:d7:8c"
	)
	subnet := &kubeovnv1.Subnet{
		Name: subnetName,
		Spec: kubeovnv1.SubnetSpec{
			Provider:  "ovn",
			Protocol:  kubeovnv1.ProtocolDual,
			CIDRBlock: "172.18.0.0/24,fc00:f853:ccd:e793::/64",
			Gateway:   "172.18.0.1,fc00:f853:ccd:e793::1",
		},
	}
	eip := &kubeovnv1.OvnEip{
		Name:   "eip",
		Spec:   kubeovnv1.OvnEipSpec{ExternalSubnet: subnetName},
		Status: kubeovnv1.OvnEipStatus{V4Ip: "172.18.0.7", V6Ip: "fc00:f853:ccd:e793::7", MacAddress: mac},
	}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Subnets: []*kubeovnv1.Subnet{subnet},
	})
	require.NoError(t, err)
	c := fc.fakeController
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, indexer.Add(eip))
	c.ovnEipsLister = kubeovnlisters.NewOvnEipLister(indexer)

	require.NoError(t, c.InitIPAM())

	addresses := c.ipam.GetPodAddress(eip.Name)
	got := make(map[string]string, len(addresses))
	for _, address := range addresses {
		got[address.IP] = address.Mac
	}
	require.Equal(t, mac, got[eip.Status.V4Ip])
	require.Equal(t, mac, got[eip.Status.V6Ip])

	_, _, _, err = c.ipam.GetStaticAddress("pod", "pod-nic", eip.Status.V6Ip, nil, subnetName, true)
	require.Error(t, err)
}
