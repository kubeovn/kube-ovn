package daemon

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	listerv1 "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	kubeovnfake "github.com/kubeovn/kube-ovn/pkg/client/clientset/versioned/fake"
	kubeovninformerfactory "github.com/kubeovn/kube-ovn/pkg/client/informers/externalversions"
	kubeovnlister "github.com/kubeovn/kube-ovn/pkg/client/listers/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

type errSubnetLister struct{}

func (errSubnetLister) List(labels.Selector) ([]*kubeovnv1.Subnet, error) {
	return nil, errors.New("list failed")
}

func (errSubnetLister) Get(string) (*kubeovnv1.Subnet, error) {
	return nil, errors.New("get failed")
}

func TestGetCidrByProtocol(t *testing.T) {
	cases := []struct {
		name     string
		cidr     string
		protocol string
		wantErr  bool
		expected string
	}{{
		name:     "ipv4 only",
		cidr:     "1.1.1.0/24",
		protocol: kubeovnv1.ProtocolIPv4,
		expected: "1.1.1.0/24",
	}, {
		name:     "ipv6 only",
		cidr:     "2001:db8::/120",
		protocol: kubeovnv1.ProtocolIPv6,
		expected: "2001:db8::/120",
	}, {
		name:     "get ipv4 from ipv6",
		cidr:     "2001:db8::/120",
		protocol: kubeovnv1.ProtocolIPv4,
	}, {
		name:     "get ipv4 from dual stack",
		cidr:     "1.1.1.0/24,2001:db8::/120",
		protocol: kubeovnv1.ProtocolIPv4,
		expected: "1.1.1.0/24",
	}, {
		name:     "get ipv6 from ipv4",
		cidr:     "1.1.1.0/24",
		protocol: kubeovnv1.ProtocolIPv6,
	}, {
		name:     "get ipv6 from dual stack",
		cidr:     "1.1.1.0/24,2001:db8::/120",
		protocol: kubeovnv1.ProtocolIPv6,
		expected: "2001:db8::/120",
	}, {
		name:     "invalid cidr",
		cidr:     "foo bar",
		protocol: kubeovnv1.ProtocolIPv4,
		wantErr:  true,
	}}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := getCidrByProtocol(c.cidr, c.protocol)
			if (err != nil) != c.wantErr {
				t.Errorf("getCidrByProtocol(%q, %q) error = %v, wantErr = %v", c.cidr, c.protocol, err, c.wantErr)
			}
			require.Equal(t, c.expected, got)
		})
	}
}

func TestProviderExistsRequiresSubnetForNamedOvnProvider(t *testing.T) {
	subnets := []*kubeovnv1.Subnet{{
		Name: util.DefaultSubnet,
		Spec: kubeovnv1.SubnetSpec{Provider: util.OvnProvider},
	}, {
		Name: "attach-subnet",
		Spec: kubeovnv1.SubnetSpec{Provider: "attachnet-a.default.ovn"},
	}}

	kubeovnClient := kubeovnfake.NewSimpleClientset()
	informerFactory := kubeovninformerfactory.NewSharedInformerFactory(kubeovnClient, 0)
	subnetInformer := informerFactory.Kubeovn().V1().Subnets()
	for _, subnet := range subnets {
		require.NoError(t, subnetInformer.Informer().GetStore().Add(subnet))
	}

	handler := cniServerHandler{Controller: &Controller{subnetsLister: subnetInformer.Lister()}}

	_, ok := handler.providerExists(util.OvnProvider, "", nil)
	require.True(t, ok)

	subnet, ok := handler.providerExists("attachnet-a.default.ovn", "", nil)
	require.True(t, ok)
	require.NotNil(t, subnet)
	require.Equal(t, "attach-subnet", subnet.Name)

	_, ok = handler.providerExists("attachnet-b.default.ovn", "", nil)
	require.False(t, ok)
}

func TestProviderExistsAllowsOnSubnetListError(t *testing.T) {
	handler := cniServerHandler{Controller: &Controller{subnetsLister: errSubnetLister{}}}

	subnet, ok := handler.providerExists("attachnet-a.default.ovn", "", nil)
	require.True(t, ok)
	require.Nil(t, subnet)
}

func TestProviderExistsAllowsLegacyOvnSubnetSelectedByLogicalSwitch(t *testing.T) {
	const provider = "attachnet.default.ovn"
	subnet := &kubeovnv1.Subnet{
		Name: "legacy-attachment",
		Spec: kubeovnv1.SubnetSpec{Provider: util.OvnProvider},
	}
	kubeovnClient := kubeovnfake.NewSimpleClientset()
	informerFactory := kubeovninformerfactory.NewSharedInformerFactory(kubeovnClient, 0)
	subnetInformer := informerFactory.Kubeovn().V1().Subnets()
	require.NoError(t, subnetInformer.Informer().GetStore().Add(subnet))
	handler := cniServerHandler{Controller: &Controller{subnetsLister: subnetInformer.Lister()}}

	annotations := map[string]string{
		fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, provider): subnet.Name,
	}
	resolved, ok := handler.providerExists(provider, "", annotations)
	require.True(t, ok)
	require.Equal(t, subnet.Name, resolved.Name)

	interfaceAnnotations := map[string]string{
		fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, provider+".net1"): subnet.Name,
	}
	resolved, ok = handler.providerExists(provider, "net1", interfaceAnnotations)
	require.True(t, ok)
	require.Equal(t, subnet.Name, resolved.Name)

	suffixedProvider := provider + ".net1"
	resolved, ok = handler.providerExists(suffixedProvider, "net1", map[string]string{
		fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, suffixedProvider): subnet.Name,
	})
	require.True(t, ok)
	require.Equal(t, subnet.Name, resolved.Name)
}

func TestGetTProxyConditionPodSkipsTerminating(t *testing.T) {
	subnet := &kubeovnv1.Subnet{
		Name: "custom-subnet",
		Spec: kubeovnv1.SubnetSpec{Vpc: "custom-vpc"},
	}
	kubeovnClient := kubeovnfake.NewSimpleClientset()
	informerFactory := kubeovninformerfactory.NewSharedInformerFactory(kubeovnClient, 0)
	subnetInformer := informerFactory.Kubeovn().V1().Subnets()
	require.NoError(t, subnetInformer.Informer().GetStore().Add(subnet))

	pod := &v1.Pod{
		Namespace: "default",
		Name:      "live",
		Annotations: map[string]string{
			fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, util.OvnProvider): subnet.Name,
		},
	}
	terminating := pod.DeepCopy()
	terminating.Name = "terminating"
	terminating.DeletionTimestamp = new(metav1.Time)
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	require.NoError(t, indexer.Add(pod))
	require.NoError(t, indexer.Add(terminating))

	c := &Controller{
		podsLister:    listerv1.NewPodLister(indexer),
		subnetsLister: subnetInformer.Lister(),
		config:        &Configuration{ClusterRouter: util.DefaultVpc},
	}
	filtered, err := c.getTProxyConditionPod(true)
	require.NoError(t, err)
	require.Len(t, filtered, 1)
	require.Equal(t, "live", filtered[0].Name)
}

func TestGetEgressNatIPByNode(t *testing.T) {
	t.Parallel()

	newSubnet := func(gatewayNode string, enableEcmp bool, activateGateway string) *kubeovnv1.Subnet {
		return &kubeovnv1.Subnet{
			Name: "test-subnet",
			Spec: kubeovnv1.SubnetSpec{
				Vpc:         util.DefaultVpc,
				CIDRBlock:   "10.16.0.0/16,fd00:10:16::/64",
				NatOutgoing: true,
				GatewayType: kubeovnv1.GWCentralizedType,
				GatewayNode: gatewayNode,
				EnableEcmp:  enableEcmp,
			},
			Status: kubeovnv1.SubnetStatus{ActivateGateway: activateGateway},
		}
	}

	tests := []struct {
		name     string
		subnets  []*kubeovnv1.Subnet
		nodeName string
		expected map[string]string
	}{
		{
			name:     "dual stack egress ips with ecmp",
			subnets:  []*kubeovnv1.Subnet{newSubnet("worker:172.18.0.2,worker:fd00::2", true, "")},
			nodeName: "worker",
			expected: map[string]string{"10.16.0.0/16": "172.18.0.2", "fd00:10:16::/64": "fd00::2"},
		},
		{
			name:     "ipv6 egress ip is not truncated at the first colon",
			subnets:  []*kubeovnv1.Subnet{newSubnet("worker:fd00::2", true, "")},
			nodeName: "worker",
			expected: map[string]string{"fd00:10:16::/64": "fd00::2"},
		},
		{
			name:     "active gateway without ecmp",
			subnets:  []*kubeovnv1.Subnet{newSubnet("worker:172.18.0.2,worker:fd00::2", false, "worker")},
			nodeName: "worker",
			expected: map[string]string{"10.16.0.0/16": "172.18.0.2", "fd00:10:16::/64": "fd00::2"},
		},
		{
			name:     "inactive gateway without ecmp",
			subnets:  []*kubeovnv1.Subnet{newSubnet("worker:172.18.0.2,worker:fd00::2", false, "other")},
			nodeName: "worker",
			expected: map[string]string{},
		},
		{
			name:     "gateway node without an egress ip",
			subnets:  []*kubeovnv1.Subnet{newSubnet("worker", true, "")},
			nodeName: "worker",
			expected: map[string]string{},
		},
		{
			name:     "egress ip belongs to another node",
			subnets:  []*kubeovnv1.Subnet{newSubnet("other:172.18.0.3,other:fd00::3", true, "")},
			nodeName: "worker",
			expected: map[string]string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, nil)
			for _, subnet := range tt.subnets {
				require.NoError(t, indexer.Add(subnet))
			}
			c := &Controller{
				config:        &Configuration{ClusterRouter: util.DefaultVpc},
				subnetsLister: kubeovnlister.NewSubnetLister(indexer),
			}
			got, err := c.getEgressNatIPByNode(tt.nodeName)
			require.NoError(t, err)
			require.Equal(t, tt.expected, got)
		})
	}
}
