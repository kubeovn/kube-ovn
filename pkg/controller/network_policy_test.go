package controller

import (
	"fmt"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	networkinglister "k8s.io/client-go/listers/networking/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/keymutex"

	"golang.org/x/exp/collection/set"

	nadv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	"github.com/stretchr/testify/require"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/ovs"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func TestNetworkPolicyPortVariants(t *testing.T) {
	tcp := corev1.ProtocolTCP
	endPort := int32(90)
	numericPort := intstr.FromInt(80)
	namedPort := intstr.FromString("http")
	namedRange := intstr.FromString("https")
	numeric, named := networkPolicyPortVariants([]netv1.NetworkPolicyPort{
		{Port: &numericPort, Protocol: &tcp},
		{Port: &namedPort, Protocol: &tcp},
		{Port: &namedRange, EndPort: &endPort, Protocol: &tcp},
		{Protocol: &tcp},
	})
	if len(numeric) != 2 || numeric[0].Port.IntVal != 80 || numeric[1].Port != nil {
		t.Fatalf("unexpected numeric ports: %#v", numeric)
	}
	if len(named) != 1 || named[0].Port.StrVal != "http" {
		t.Fatalf("unexpected named ports: %#v", named)
	}
}

func TestIsNamespaceMatchNetworkPolicyDoesNotMutateCachedNamespace(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		policy *netv1.NetworkPolicy
		want   bool
	}{
		{
			name: "ingress empty selector",
			policy: &netv1.NetworkPolicy{Spec: netv1.NetworkPolicySpec{
				Ingress: []netv1.NetworkPolicyIngressRule{{From: []netv1.NetworkPolicyPeer{{NamespaceSelector: &metav1.LabelSelector{}}}}},
			}},
			want: true,
		},
		{
			name: "ingress non-matching selector",
			policy: &netv1.NetworkPolicy{Spec: netv1.NetworkPolicySpec{
				Ingress: []netv1.NetworkPolicyIngressRule{{From: []netv1.NetworkPolicyPeer{{NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"tenant": "team-a"}}}}}},
			}},
			want: false,
		},
		{
			name: "egress empty selector",
			policy: &netv1.NetworkPolicy{Spec: netv1.NetworkPolicySpec{
				Egress: []netv1.NetworkPolicyEgressRule{{To: []netv1.NetworkPolicyPeer{{NamespaceSelector: &metav1.LabelSelector{}}}}},
			}},
			want: true,
		},
		{
			name: "egress non-matching selector",
			policy: &netv1.NetworkPolicy{Spec: netv1.NetworkPolicySpec{
				Egress: []netv1.NetworkPolicyEgressRule{{To: []netv1.NetworkPolicyPeer{{NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"tenant": "team-a"}}}}}},
			}},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ns := &corev1.Namespace{Name: "team-a"}
			require.Equal(t, tt.want, isNamespaceMatchNetworkPolicy(ns, tt.policy))
			require.Nil(t, ns.Labels, "matching must not mutate the informer cache object")
		})
	}
}

func TestNetworkPolicyNamedPortVariantsUseSelectedPodsAndProviders(t *testing.T) {
	port := int32(8080)
	pod := &corev1.Pod{
		Name:      "selected",
		Namespace: metav1.NamespaceDefault,
		Labels:    map[string]string{"app": "web"},
		Annotations: map[string]string{
			util.LogicalSwitchAnnotation:                                    util.DefaultSubnet,
			fmt.Sprintf(util.AllocatedAnnotationTemplate, util.OvnProvider): "true",
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Ports: []corev1.ContainerPort{{Name: "http", ContainerPort: port}}}}},
	}
	fake, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Pods: []*corev1.Pod{pod},
		Subnets: []*kubeovnv1.Subnet{{
			Name: util.DefaultSubnet,
			Spec: kubeovnv1.SubnetSpec{Provider: util.OvnProvider, Protocol: kubeovnv1.ProtocolIPv4},
		}},
	})
	require.NoError(t, err)
	controller := fake.fakeController
	controller.namedPort = NewNamedPort()
	controller.namedPort.AddNamedPortByPod(pod)
	protocol := corev1.ProtocolTCP
	named := intstr.FromString("http")
	np := &netv1.NetworkPolicy{
		Name:      "allow-http",
		Namespace: metav1.NamespaceDefault,
		Spec: netv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}},
			Ingress:     []netv1.NetworkPolicyIngressRule{{Ports: []netv1.NetworkPolicyPort{{Port: &named, Protocol: &protocol}}}},
		},
	}

	variants, err := controller.networkPolicyNamedPortVariants(np, allowProviders(util.OvnProvider))
	require.NoError(t, err)
	require.Len(t, variants, 1)
	require.Equal(t, "http", variants[0].name)
	require.Equal(t, port, variants[0].port)
	require.Equal(t, []string{ovs.PodNameToPortName(pod.Name, pod.Namespace, util.OvnProvider)}, variants[0].ports)

	variants, err = controller.networkPolicyNamedPortVariants(np, allowProviders("other.default.ovn"))
	require.NoError(t, err)
	require.Empty(t, variants)

	rangePort := intstr.FromString("http")
	np.Spec.Ingress[0].Ports[0].EndPort = new(int32(9000))
	np.Spec.Ingress[0].Ports[0].Port = &rangePort
	variants, err = controller.networkPolicyNamedPortVariants(np, nil)
	require.NoError(t, err)
	require.Empty(t, variants)

	require.Equal(t, "http\x00TCP", networkPolicyNamedPortVariantKey("http", corev1.ProtocolTCP))
}

func TestNetworkPolicyNamedPortVariantsWithoutIndex(t *testing.T) {
	controller := &Controller{namedPort: NewNamedPort()}
	np := &netv1.NetworkPolicy{Namespace: metav1.NamespaceDefault}
	variants, err := controller.networkPolicyNamedPortVariants(np, nil)
	require.NoError(t, err)
	require.Empty(t, variants)
}

func TestNetworkPolicyNamedPortAddressSetNameSanitizesPrefix(t *testing.T) {
	name := networkPolicyNamedPortAddressSetName("egress-tcp.cnp.egress", kubeovnv1.ProtocolIPv4, 5, "web", namedPortKey{
		protocol: corev1.ProtocolTCP,
		port:     80,
	})
	require.Equal(t, "egress.tcp.cnp.egress.IPv4.5.named.db6b339eeb58", name)
}

func TestNamedOnlyPolicyDoesNotAllowOtherPorts(t *testing.T) {
	pod := &corev1.Pod{
		Name: "server", Namespace: metav1.NamespaceDefault,
		Labels: map[string]string{"app": "server"},
		Annotations: map[string]string{
			util.LogicalSwitchAnnotation:                                    util.DefaultSubnet,
			fmt.Sprintf(util.AllocatedAnnotationTemplate, util.OvnProvider): "true",
			fmt.Sprintf(util.IPAddressAnnotationTemplate, util.OvnProvider): "10.16.0.2",
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Ports: []corev1.ContainerPort{{Name: "http", ContainerPort: 8080}}}}},
	}
	fake, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Pods: []*corev1.Pod{pod},
		Subnets: []*kubeovnv1.Subnet{{Name: util.DefaultSubnet, Spec: kubeovnv1.SubnetSpec{
			Provider: util.OvnProvider, Protocol: kubeovnv1.ProtocolIPv4,
		}}},
	})
	require.NoError(t, err)
	c := fake.fakeController
	nb := newInMemoryOVNNbClient(t)
	c.OVNNbClient = nb
	c.OVNNbTables = nb
	c.npKeyMutex = keymutex.NewHashed(0)
	c.namedPort = NewNamedPort()
	c.namedPort.AddNamedPortByPod(pod)
	require.NoError(t, c.OVNNbClient.CreateBareLogicalSwitch(util.DefaultSubnet))
	require.NoError(t, c.OVNNbClient.CreateBareLogicalSwitchPort(util.DefaultSubnet, ovs.PodNameToPortName(pod.Name, pod.Namespace, util.OvnProvider), "10.16.0.2", "00:00:00:00:00:02"))
	policy := &netv1.NetworkPolicy{
		Name: "allow-http", Namespace: metav1.NamespaceDefault,
		Spec: netv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"app": "server"}},
			Ingress:     []netv1.NetworkPolicyIngressRule{{Ports: []netv1.NetworkPolicyPort{{Port: new(intstr.FromString("http"))}}}},
		},
	}
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	require.NoError(t, indexer.Add(policy))
	c.npsLister = networkinglister.NewNetworkPolicyLister(indexer)
	require.NoError(t, c.handleUpdateNp("default/allow-http"))
	acls, err := nb.ListAcls("to-lport", nil)
	require.NoError(t, err)
	allowCount := 0
	for _, acl := range acls {
		if acl.Action == "allow-related" && acl.Priority == 2001 {
			allowCount++
			require.Contains(t, acl.Match, "tcp.dst == 8080")
		}
	}
	require.Positive(t, allowCount)

	ipBlock := netv1.NetworkPolicyPeer{IPBlock: &netv1.IPBlock{CIDR: "10.0.0.0/8"}}
	ingressIPBlock := policy.DeepCopy()
	ingressIPBlock.Spec.Ingress[0].From = []netv1.NetworkPolicyPeer{ipBlock}
	require.NoError(t, indexer.Update(ingressIPBlock))
	require.NoError(t, c.handleUpdateNp("default/allow-http"))
	acls, err = nb.ListAcls("to-lport", nil)
	require.NoError(t, err)
	for _, acl := range acls {
		if acl.Action == "allow-related" && acl.Priority == 2001 {
			require.Contains(t, acl.Match, "tcp.dst == 8080")
		}
	}

	egressIPBlock := ingressIPBlock.DeepCopy()
	egressIPBlock.Spec.Ingress = nil
	egressIPBlock.Spec.Egress = []netv1.NetworkPolicyEgressRule{{
		To:    []netv1.NetworkPolicyPeer{ipBlock},
		Ports: []netv1.NetworkPolicyPort{{Port: new(intstr.FromString("http"))}},
	}}
	egressIPBlock.Spec.PolicyTypes = []netv1.PolicyType{netv1.PolicyTypeEgress}
	require.NoError(t, indexer.Update(egressIPBlock))
	require.NoError(t, c.handleUpdateNp("default/allow-http"))
	acls, err = nb.ListAcls("from-lport", nil)
	require.NoError(t, err)
	for _, acl := range acls {
		require.NotContains(t, acl.Match, "10.0.0.0/8")
	}

	egressAll := egressIPBlock.DeepCopy()
	egressAll.Spec.Egress[0].To = nil
	require.NoError(t, indexer.Update(egressAll))
	require.NoError(t, c.handleUpdateNp("default/allow-http"))
	acls, err = nb.ListAcls("from-lport", nil)
	require.NoError(t, err)
	allowCount = 0
	for _, acl := range acls {
		if acl.Action == "allow-related" && acl.Priority == 2001 && strings.Contains(acl.Match, "tcp.dst == 8080") {
			allowCount++
		}
	}
	require.Positive(t, allowCount)
}

func allowProviders(providers ...string) *policyProviders {
	return &policyProviders{allow: set.Of(providers...), deny: set.Of[string]()}
}

type parsePolicyForCase struct {
	name          string
	annotation    *string
	wantProviders *policyProviders
}

func runParsePolicyForCases(t *testing.T, tests []parsePolicyForCase) {
	t.Helper()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			np := &netv1.NetworkPolicy{
				Name:      "np",
				Namespace: "default",
			}
			if tt.annotation != nil {
				np.Annotations = map[string]string{
					util.NetworkPolicyForAnnotation: *tt.annotation,
				}
			}

			providers := parsePolicyFor(np)
			if tt.wantProviders == nil {
				require.Nil(t, providers)
				return
			}
			require.Equal(t, tt.wantProviders, providers)
		})
	}
}

func TestParsePolicyFor(t *testing.T) {
	t.Parallel()

	runParsePolicyForCases(t, []parsePolicyForCase{
		{name: "annotation omitted", annotation: nil, wantProviders: nil},
		{name: "ovn only", annotation: new("ovn"), wantProviders: allowProviders(util.OvnProvider)},
		{name: "duplicate ovn", annotation: new("ovn, ovn"), wantProviders: allowProviders(util.OvnProvider)},
		{name: "secondary only", annotation: new("ns1/net1"), wantProviders: allowProviders("net1.ns1." + util.OvnProvider)},
		{name: "secondary with dotted name", annotation: new("ns1/net.1"), wantProviders: allowProviders("net.1.ns1." + util.OvnProvider)},
		{
			name:          "ovn and secondary",
			annotation:    new(" ovn , ns1/net1 "),
			wantProviders: allowProviders(util.OvnProvider, "net1.ns1."+util.OvnProvider),
		},
		{name: "ovn and invalid", annotation: new("ovn, foo"), wantProviders: allowProviders(util.OvnProvider)},
		{name: "invalid all", annotation: new("all"), wantProviders: allowProviders()},
		{name: "invalid default", annotation: new("default"), wantProviders: allowProviders()},
		{name: "invalid no entries", annotation: new(","), wantProviders: allowProviders()},
		{name: "invalid token", annotation: new("foo"), wantProviders: allowProviders()},
		{name: "invalid extra slash", annotation: new("ns1/net1/extra"), wantProviders: allowProviders()},
		{name: "invalid uppercase", annotation: new("NS1/Net1"), wantProviders: allowProviders()},
		{name: "invalid dotted namespace", annotation: new("ns.1/net1"), wantProviders: allowProviders()},
	})
}

func TestParsePolicyForExclusions(t *testing.T) {
	t.Parallel()

	netA := "net-a.default." + util.OvnProvider
	netB := "net-b.default." + util.OvnProvider
	abcDef := "def.abc." + util.OvnProvider
	runParsePolicyForCases(t, []parsePolicyForCase{
		{name: "deny secondary only", annotation: new("!default/net-a"), wantProviders: &policyProviders{deny: set.Of(netA)}},
		{name: "deny ovn only", annotation: new("!OVN"), wantProviders: &policyProviders{deny: set.Of(util.OvnProvider)}},
		{name: "deny with space after bang", annotation: new("! default/net-a"), wantProviders: &policyProviders{deny: set.Of(netA)}},
		{
			name:          "allow and deny mixed",
			annotation:    new("!ovn,default/net-a,default/net-b,!abc/def"),
			wantProviders: &policyProviders{allow: set.Of(netA, netB), deny: set.Of(util.OvnProvider, abcDef)},
		},
		{name: "deny and invalid", annotation: new("foo,!default/net-a"), wantProviders: &policyProviders{deny: set.Of(netA)}},
		{name: "invalid deny", annotation: new("!,!foo,!/net-a"), wantProviders: allowProviders()},
		{name: "malformed deny extra slash", annotation: new("!default/net-a/extra"), wantProviders: allowProviders()},
		{name: "malformed deny uppercase", annotation: new("!Default/Net-A"), wantProviders: allowProviders()},
		{name: "malformed deny empty name", annotation: new("!default/"), wantProviders: allowProviders()},
		{name: "malformed deny double bang", annotation: new("!!default/net-a"), wantProviders: allowProviders()},
		{
			name:          "malformed deny ignored next to allow",
			annotation:    new("default/net-a,!default/net-b/extra"),
			wantProviders: allowProviders(netA),
		},
	})
}

func TestNetpolAppliesToProvider(t *testing.T) {
	t.Parallel()
	netA, netB := "net-a.default.ovn", "net-b.default.ovn"

	providers := allowProviders("ovn", "net1.ns1.ovn")
	require.True(t, netpolAppliesToProvider("ovn", providers))
	require.False(t, netpolAppliesToProvider("net2.ns2.ovn", providers))
	require.True(t, netpolAppliesToProvider("ovn", nil))
	require.False(t, netpolAppliesToProvider("ovn", allowProviders()))

	denyOnly := &policyProviders{deny: set.Of(netA)}
	require.False(t, netpolAppliesToProvider(netA, denyOnly))
	require.True(t, netpolAppliesToProvider(netB, denyOnly))
	require.True(t, netpolAppliesToProvider("ovn", denyOnly))

	mixed := &policyProviders{allow: set.Of(netA, netB), deny: set.Of("ovn", netB)}
	require.True(t, netpolAppliesToProvider(netA, mixed))
	require.False(t, netpolAppliesToProvider(netB, mixed), "deny wins over allow")
	require.False(t, netpolAppliesToProvider("ovn", mixed))
	require.False(t, netpolAppliesToProvider("def.abc.ovn", mixed))
}

func TestPolicyProvidersCacheKey(t *testing.T) {
	t.Parallel()

	var nilProviders *policyProviders
	require.Equal(t, `mode=all allow=[] deny=[]`, nilProviders.cacheKey())
	require.Equal(t, `mode=only allow=["a" "b"] deny=["c"]`,
		(&policyProviders{allow: set.Of("b", "a"), deny: set.Of("c")}).cacheKey())
	require.Equal(t,
		(&policyProviders{allow: set.Of("ovn")}).cacheKey(),
		(&policyProviders{allow: set.Of("ovn"), deny: set.Of[string]()}).cacheKey(),
		"nil and empty deny sets select the same networks")

	// Every selection below picks a different set of networks, including ones
	// whose provider names contain the separators of the former flat encoding.
	selections := map[string]*policyProviders{
		"unrestricted":                nil,
		"no valid entries":            allowProviders(),
		"allow ovn":                   allowProviders("ovn"),
		"all except ovn":              {deny: set.Of("ovn")},
		"allow literal !ovn and *":    {allow: set.Of("!ovn", "*"), deny: set.Of[string]()},
		"allow ovn deny ovn":          {allow: set.Of("ovn"), deny: set.Of("ovn")},
		"allow a deny b":              {allow: set.Of("a"), deny: set.Of("b")},
		"allow literal a,!b":          {allow: set.Of("a,!b"), deny: set.Of[string]()},
		"allow a and b":               allowProviders("a", "b"),
		"allow literal a,b":           allowProviders("a,b"),
		"all except a and b":          {deny: set.Of("a", "b")},
		"all except literal a,b":      {deny: set.Of("a,b")},
		"allow literal quoted deny=x": allowProviders(`x" deny=["y`),
		"allow x deny y":              {allow: set.Of("x"), deny: set.Of("y")},
	}
	seen := make(map[string]string, len(selections))
	for name, providers := range selections {
		key := providers.cacheKey()
		other, dup := seen[key]
		require.Falsef(t, dup, "selections %q and %q share cache key %s", name, other, key)
		seen[key] = name
	}
}

// newMultiInterfaceNadController returns a fake controller holding one pod that
// is attached to the default network and twice to NAD default/net1 through the
// interfaces eth1 and eth2, which gives the providers net1.default.ovn.eth1 and
// net1.default.ovn.eth2.
func newMultiInterfaceNadController(t *testing.T) (*Controller, *corev1.Pod) {
	t.Helper()
	nadProvider := "net1." + metav1.NamespaceDefault + "." + util.OvnProvider
	annotations := map[string]string{
		nadv1.NetworkAttachmentAnnot:                                       `[{"name":"net1","interface":"eth1"},{"name":"net1","interface":"eth2"}]`,
		util.LogicalSwitchAnnotation:                                       util.DefaultSubnet,
		fmt.Sprintf(util.AllocatedAnnotationTemplate, util.OvnProvider):    "true",
		fmt.Sprintf(util.IPAddressAnnotationTemplate, util.OvnProvider):    "10.16.0.10",
		fmt.Sprintf(util.AllocatedAnnotationTemplate, nadProvider+".eth1"): "true",
		fmt.Sprintf(util.IPAddressAnnotationTemplate, nadProvider+".eth1"): "192.168.1.11",
		fmt.Sprintf(util.AllocatedAnnotationTemplate, nadProvider+".eth2"): "true",
		fmt.Sprintf(util.IPAddressAnnotationTemplate, nadProvider+".eth2"): "192.168.1.12",
	}
	pod := &corev1.Pod{
		Name:        "multi-if",
		Namespace:   metav1.NamespaceDefault,
		Labels:      map[string]string{"app": "multi-if"},
		Annotations: annotations,
		Spec:        corev1.PodSpec{Containers: []corev1.Container{{Ports: []corev1.ContainerPort{{Name: "http", ContainerPort: 8080}}}}},
	}
	fake, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Pods: []*corev1.Pod{pod},
		NetworkAttachments: []*nadv1.NetworkAttachmentDefinition{{
			Name:      "net1",
			Namespace: metav1.NamespaceDefault,
			Spec: nadv1.NetworkAttachmentDefinitionSpec{
				Config: `{"cniVersion": "0.3.1", "name": "net1", "type": "kube-ovn", "provider": "` + nadProvider + `"}`,
			},
		}},
		Subnets: []*kubeovnv1.Subnet{
			{
				Name: util.DefaultSubnet,
				Spec: kubeovnv1.SubnetSpec{Provider: util.OvnProvider, Protocol: kubeovnv1.ProtocolIPv4, CIDRBlock: "10.16.0.0/16"},
			},
			{
				Name: "net1-subnet",
				Spec: kubeovnv1.SubnetSpec{Provider: nadProvider, Protocol: kubeovnv1.ProtocolIPv4, CIDRBlock: "192.168.1.0/24"},
			},
		},
	})
	require.NoError(t, err)
	return fake.fakeController, pod
}

func TestNetworkPolicyNadMatchesEveryInterface(t *testing.T) {
	controller, pod := newMultiInterfaceNadController(t)
	nadProvider := "net1." + metav1.NamespaceDefault + "." + util.OvnProvider
	primaryPort := ovs.PodNameToPortName(pod.Name, pod.Namespace, util.OvnProvider)
	eth1Port := ovs.PodNameToPortName(pod.Name, pod.Namespace, nadProvider+".eth1")
	eth2Port := ovs.PodNameToPortName(pod.Name, pod.Namespace, nadProvider+".eth2")
	selector := &metav1.LabelSelector{MatchLabels: pod.Labels}
	peer := netv1.NetworkPolicyPeer{PodSelector: selector}
	excludeNad := &policyProviders{deny: set.Of(nadProvider)}
	onlyNad := allowProviders(nadProvider)

	ports, _, err := controller.fetchSelectedPorts(pod.Namespace, selector, excludeNad)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{primaryPort}, ports, "exclusion must cover every interface of the NAD")
	ports, _, err = controller.fetchSelectedPorts(pod.Namespace, selector, onlyNad)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{eth1Port, eth2Port}, ports, "inclusion must cover every interface of the NAD")

	addresses, _, err := controller.fetchPolicySelectedAddresses(pod.Namespace, kubeovnv1.ProtocolIPv4, peer, excludeNad)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"10.16.0.10"}, addresses)
	addresses, _, err = controller.fetchPolicySelectedAddresses(pod.Namespace, kubeovnv1.ProtocolIPv4, peer, onlyNad)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"192.168.1.11", "192.168.1.12"}, addresses)

	ports, err = controller.fetchSelectedNamedPortLSPs(pod.Namespace, selector, excludeNad, set.Of(pod.Name))
	require.NoError(t, err)
	require.ElementsMatch(t, []string{primaryPort}, ports)
	ports, err = controller.fetchSelectedNamedPortLSPs(pod.Namespace, selector, onlyNad, set.Of(pod.Name))
	require.NoError(t, err)
	require.ElementsMatch(t, []string{eth1Port, eth2Port}, ports)
}
