package controller

// Unified Fake Controller for Testing
//
// This file provides a unified approach to creating fake controllers for testing.
// The main function is newFakeControllerWithOptions() which accepts optional parameters
// for subnets, NADs (Network Attachment Definitions), pods, and namespaces.
//
// The fake controller properly initializes:
// - Kubernetes fake client with pods and namespaces
// - NAD fake client with network attachment definitions (populated via API)
// - KubeOVN fake client with subnets (populated via API)
// - All necessary informers with proper synchronization
// - Mock OVN client for OVN operations

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	nadv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	nadfake "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/client/clientset/versioned/fake"
	nadinformers "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/client/informers/externalversions"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/informers"
	coreinformers "k8s.io/client-go/informers/core/v1"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/keymutex"

	mockovs "github.com/kubeovn/kube-ovn/mocks/pkg/ovs"
	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	kubeovnfake "github.com/kubeovn/kube-ovn/pkg/client/clientset/versioned/fake"
	kubeovninformerfactory "github.com/kubeovn/kube-ovn/pkg/client/informers/externalversions"
	kubeovninformer "github.com/kubeovn/kube-ovn/pkg/client/informers/externalversions/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/informer"
	ovnipam "github.com/kubeovn/kube-ovn/pkg/ipam"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func TestMain(m *testing.M) {
	// Disable WatchListClient feature gate because the NAD fake client doesn't
	// implement IsWatchListSemanticsUnSupported(), causing informer reflectors
	// to hang with WatchList (enabled by default since k8s 1.35).
	if err := os.Setenv("KUBE_FEATURE_WatchListClient", "false"); err != nil {
		fmt.Fprintf(os.Stderr, "failed to set KUBE_FEATURE_WatchListClient: %v\n", err)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

func TestDBStatusFailureWindowAllowsTLSRotation(t *testing.T) {
	if got := (dbStatusMaxFailures - 1) * dbStatusInterval; got < 2*time.Minute {
		t.Fatalf("database health check failure window = %v, want at least 2m", got)
	}
	if dbStatusFailureExceeded(dbStatusMaxFailures - 1) {
		t.Fatalf("database health check must not exit before %d failures during TLS rotation", dbStatusMaxFailures)
	}
	if !dbStatusFailureExceeded(dbStatusMaxFailures) {
		t.Fatalf("database health check must exit after %d failures", dbStatusMaxFailures)
	}
}

type fakeControllerInformers struct {
	vpcInformer          kubeovninformer.VpcInformer
	vpcNatGwInformer     kubeovninformer.VpcNatGatewayInformer
	subnetInformer       kubeovninformer.SubnetInformer
	ipInformer           kubeovninformer.IPInformer
	vlanInformer         kubeovninformer.VlanInformer
	configMapInformer    coreinformers.ConfigMapInformer
	serviceInformer      coreinformers.ServiceInformer
	namespaceInformer    coreinformers.NamespaceInformer
	nodeInformer         coreinformers.NodeInformer
	podInformer          coreinformers.PodInformer
	iptablesEipInformer  kubeovninformer.IptablesEIPInformer
	netAttachInformer    cache.SharedIndexInformer
	switchLBRuleInformer kubeovninformer.SwitchLBRuleInformer
}

type fakeController struct {
	fakeController  *Controller
	fakeInformers   *fakeControllerInformers
	kubeClient      *fake.Clientset
	mockOvnClient   *mockovs.MockNbClient
	mockOvnSbClient *mockovs.MockSbClient
}

func alwaysReady() bool { return true }

// FakeControllerOptions holds optional parameters for creating a fake controller
type FakeControllerOptions struct {
	EnableANP             bool
	EnableDNSNameResolver bool
	Subnets               []*kubeovnv1.Subnet
	IPPools               []*kubeovnv1.IPPool
	VpcNatGateways        []*kubeovnv1.VpcNatGateway
	IPs                   []*kubeovnv1.IP
	Vlans                 []*kubeovnv1.Vlan
	ProviderNetworks      []*kubeovnv1.ProviderNetwork
	NetworkAttachments    []*nadv1.NetworkAttachmentDefinition
	Pods                  []*corev1.Pod
	Nodes                 []*corev1.Node
	Namespaces            []*corev1.Namespace
	Services              []*corev1.Service
	EndpointSlices        []*discoveryv1.EndpointSlice
	Vpcs                  []*kubeovnv1.Vpc
	VpcDNSs               []*kubeovnv1.VpcDns
	RouterLBRules         []*kubeovnv1.RouterLBRule
	SwitchLBRules         []*kubeovnv1.SwitchLBRule
	OvnEips               []*kubeovnv1.OvnEip
	OvnDnatRules          []*kubeovnv1.OvnDnatRule
	OvnFipRules           []*kubeovnv1.OvnFip
	OvnSnatRules          []*kubeovnv1.OvnSnatRule
	Vips                  []*kubeovnv1.Vip
	QoSPolicies           []*kubeovnv1.QoSPolicy
	IptablesEips          []*kubeovnv1.IptablesEIP
	IptablesFips          []*kubeovnv1.IptablesFIPRule
	IptablesDnatRules     []*kubeovnv1.IptablesDnatRule
	IptablesSnatRules     []*kubeovnv1.IptablesSnatRule
	StatefulSets          []*appsv1.StatefulSet
	Deployments           []*appsv1.Deployment
	ConfigMaps            []*corev1.ConfigMap
}

// newFakeControllerWithOptions creates a fake controller with optional pre-populated objects
func newFakeControllerWithOptions(t *testing.T, opts *FakeControllerOptions) (*fakeController, error) {
	if opts == nil {
		opts = &FakeControllerOptions{}
	}

	namespaces := opts.Namespaces
	if len(namespaces) == 0 {
		// Create default namespace if none provided
		namespaces = []*corev1.Namespace{{
			Name: metav1.NamespaceDefault,
			Annotations: map[string]string{
				util.LogicalSwitchAnnotation: util.DefaultSubnet,
			},
		}}
	}

	// Create fake Kubernetes client with namespaces, pods, nodes, services, workloads and config maps.
	kubeObjects := make([]runtime.Object, 0, len(namespaces)+len(opts.Pods)+len(opts.Nodes)+len(opts.Services)+
		len(opts.StatefulSets)+len(opts.Deployments)+len(opts.ConfigMaps))
	for _, ns := range namespaces {
		kubeObjects = append(kubeObjects, ns)
	}
	for _, pod := range opts.Pods {
		kubeObjects = append(kubeObjects, pod)
	}
	for _, node := range opts.Nodes {
		kubeObjects = append(kubeObjects, node)
	}
	for _, svc := range opts.Services {
		kubeObjects = append(kubeObjects, svc)
	}
	for _, slice := range opts.EndpointSlices {
		kubeObjects = append(kubeObjects, slice)
	}
	for _, sts := range opts.StatefulSets {
		kubeObjects = append(kubeObjects, sts)
	}
	for _, deploy := range opts.Deployments {
		kubeObjects = append(kubeObjects, deploy)
	}
	for _, cm := range opts.ConfigMaps {
		kubeObjects = append(kubeObjects, cm)
	}
	kubeClient := fake.NewSimpleClientset(kubeObjects...)

	// Create fake NAD client
	nadClient := nadfake.NewSimpleClientset()
	for _, nad := range opts.NetworkAttachments {
		_, err := nadClient.K8sCniCncfIoV1().NetworkAttachmentDefinitions(nad.Namespace).Create(
			context.Background(), nad, metav1.CreateOptions{},
		)
		if err != nil {
			return nil, err
		}
	}

	// Create fake KubeOVN client
	kubeovnClient := kubeovnfake.NewSimpleClientset()
	for _, subnet := range opts.Subnets {
		_, err := kubeovnClient.KubeovnV1().Subnets().Create(
			context.Background(), subnet, metav1.CreateOptions{},
		)
		if err != nil {
			return nil, err
		}
	}
	for _, ippool := range opts.IPPools {
		_, err := kubeovnClient.KubeovnV1().IPPools().Create(
			context.Background(), ippool, metav1.CreateOptions{},
		)
		if err != nil {
			return nil, err
		}
	}
	for _, gw := range opts.VpcNatGateways {
		_, err := kubeovnClient.KubeovnV1().VpcNatGateways().Create(
			context.Background(), gw, metav1.CreateOptions{},
		)
		if err != nil {
			return nil, err
		}
	}
	for _, ip := range opts.IPs {
		_, err := kubeovnClient.KubeovnV1().IPs().Create(
			context.Background(), ip, metav1.CreateOptions{},
		)
		if err != nil {
			return nil, err
		}
	}
	for _, vlan := range opts.Vlans {
		_, err := kubeovnClient.KubeovnV1().Vlans().Create(
			context.Background(), vlan, metav1.CreateOptions{},
		)
		if err != nil {
			return nil, err
		}
	}
	for _, pn := range opts.ProviderNetworks {
		_, err := kubeovnClient.KubeovnV1().ProviderNetworks().Create(
			context.Background(), pn, metav1.CreateOptions{},
		)
		if err != nil {
			return nil, err
		}
	}
	for _, vpc := range opts.Vpcs {
		_, err := kubeovnClient.KubeovnV1().Vpcs().Create(
			context.Background(), vpc, metav1.CreateOptions{},
		)
		if err != nil {
			return nil, err
		}
	}
	for _, vpcDNS := range opts.VpcDNSs {
		_, err := kubeovnClient.KubeovnV1().VpcDnses().Create(
			context.Background(), vpcDNS, metav1.CreateOptions{},
		)
		if err != nil {
			return nil, err
		}
	}
	for _, rlr := range opts.RouterLBRules {
		_, err := kubeovnClient.KubeovnV1().RouterLBRules().Create(
			context.Background(), rlr, metav1.CreateOptions{},
		)
		if err != nil {
			return nil, err
		}
	}
	for _, slr := range opts.SwitchLBRules {
		_, err := kubeovnClient.KubeovnV1().SwitchLBRules().Create(
			context.Background(), slr, metav1.CreateOptions{},
		)
		if err != nil {
			return nil, err
		}
	}
	for _, eip := range opts.OvnEips {
		_, err := kubeovnClient.KubeovnV1().OvnEips().Create(
			context.Background(), eip, metav1.CreateOptions{},
		)
		if err != nil {
			return nil, err
		}
	}
	for _, dnat := range opts.OvnDnatRules {
		_, err := kubeovnClient.KubeovnV1().OvnDnatRules().Create(
			context.Background(), dnat, metav1.CreateOptions{},
		)
		if err != nil {
			return nil, err
		}
	}
	for _, fip := range opts.OvnFipRules {
		_, err := kubeovnClient.KubeovnV1().OvnFips().Create(
			context.Background(), fip, metav1.CreateOptions{},
		)
		if err != nil {
			return nil, err
		}
	}
	for _, snat := range opts.OvnSnatRules {
		_, err := kubeovnClient.KubeovnV1().OvnSnatRules().Create(
			context.Background(), snat, metav1.CreateOptions{},
		)
		if err != nil {
			return nil, err
		}
	}
	for _, vip := range opts.Vips {
		_, err := kubeovnClient.KubeovnV1().Vips().Create(
			context.Background(), vip, metav1.CreateOptions{},
		)
		if err != nil {
			return nil, err
		}
	}
	for _, qos := range opts.QoSPolicies {
		_, err := kubeovnClient.KubeovnV1().QoSPolicies().Create(
			context.Background(), qos, metav1.CreateOptions{},
		)
		if err != nil {
			return nil, err
		}
	}
	for _, eip := range opts.IptablesEips {
		_, err := kubeovnClient.KubeovnV1().IptablesEIPs().Create(
			context.Background(), eip, metav1.CreateOptions{},
		)
		if err != nil {
			return nil, err
		}
	}
	for _, fip := range opts.IptablesFips {
		if _, err := kubeovnClient.KubeovnV1().IptablesFIPRules().Create(context.Background(), fip, metav1.CreateOptions{}); err != nil {
			return nil, err
		}
	}
	for _, dnat := range opts.IptablesDnatRules {
		if _, err := kubeovnClient.KubeovnV1().IptablesDnatRules().Create(context.Background(), dnat, metav1.CreateOptions{}); err != nil {
			return nil, err
		}
	}
	for _, snat := range opts.IptablesSnatRules {
		if _, err := kubeovnClient.KubeovnV1().IptablesSnatRules().Create(context.Background(), snat, metav1.CreateOptions{}); err != nil {
			return nil, err
		}
	}

	kubeWatchesSynced := trackFakeInformerWatches(&kubeClient.Fake)
	nadWatchesSynced := trackFakeInformerWatches(&nadClient.Fake)
	kubeovnWatchesSynced := trackFakeInformerWatches(&kubeovnClient.Fake)

	// Create informer factories
	kubeInformerFactory := informers.NewSharedInformerFactoryWithOptions(
		kubeClient, 0,
		informers.WithTransform(util.TrimManagedFields),
		informers.WithTweakListOptions(func(options *metav1.ListOptions) {
			options.Watch = true
			options.AllowWatchBookmarks = true
		}),
	)
	serviceInformer := kubeInformerFactory.Core().V1().Services()
	namespaceInformer := kubeInformerFactory.Core().V1().Namespaces()
	nodeInformer := kubeInformerFactory.Core().V1().Nodes()
	podInformer := kubeInformerFactory.Core().V1().Pods()
	configMapInformer := kubeInformerFactory.Core().V1().ConfigMaps()
	endpointSliceInformer := kubeInformerFactory.Discovery().V1().EndpointSlices()
	statefulSetInformer := kubeInformerFactory.Apps().V1().StatefulSets()
	deploymentInformer := kubeInformerFactory.Apps().V1().Deployments()

	nadInformerFactory := nadinformers.NewSharedInformerFactoryWithOptions(
		nadClient, 0,
		nadinformers.WithTweakListOptions(func(options *metav1.ListOptions) {
			options.Watch = true
			options.AllowWatchBookmarks = true
		}),
	)
	nadInformer := nadInformerFactory.K8sCniCncfIo().V1().NetworkAttachmentDefinitions()

	kubeovnInformerFactory := kubeovninformerfactory.NewSharedInformerFactoryWithOptions(
		kubeovnClient, 0,
		kubeovninformerfactory.WithTransform(util.TrimManagedFields),
		kubeovninformerfactory.WithTweakListOptions(func(options *metav1.ListOptions) {
			options.Watch = true
			options.AllowWatchBookmarks = true
		}),
	)
	vpcInformer := kubeovnInformerFactory.Kubeovn().V1().Vpcs()
	subnetInformer := kubeovnInformerFactory.Kubeovn().V1().Subnets()
	ipInformer := kubeovnInformerFactory.Kubeovn().V1().IPs()
	vpcNatGwInformer := kubeovnInformerFactory.Kubeovn().V1().VpcNatGateways()
	vlanInformer := kubeovnInformerFactory.Kubeovn().V1().Vlans()
	providerNetworkInformer := kubeovnInformerFactory.Kubeovn().V1().ProviderNetworks()
	ippoolInformer := kubeovnInformerFactory.Kubeovn().V1().IPPools()
	routerLBRuleInformer := kubeovnInformerFactory.Kubeovn().V1().RouterLBRules()
	switchLBRuleInformer := kubeovnInformerFactory.Kubeovn().V1().SwitchLBRules()
	vpcDNSInformer := kubeovnInformerFactory.Kubeovn().V1().VpcDnses()
	ovnEipInformer := kubeovnInformerFactory.Kubeovn().V1().OvnEips()
	ovnDnatRuleInformer := kubeovnInformerFactory.Kubeovn().V1().OvnDnatRules()
	ovnFipInformer := kubeovnInformerFactory.Kubeovn().V1().OvnFips()
	ovnSnatRuleInformer := kubeovnInformerFactory.Kubeovn().V1().OvnSnatRules()
	vipInformer := kubeovnInformerFactory.Kubeovn().V1().Vips()
	qosPolicyInformer := kubeovnInformerFactory.Kubeovn().V1().QoSPolicies()
	iptablesEipInformer := kubeovnInformerFactory.Kubeovn().V1().IptablesEIPs()
	iptablesFipInformer := kubeovnInformerFactory.Kubeovn().V1().IptablesFIPRules()
	iptablesDnatRuleInformer := kubeovnInformerFactory.Kubeovn().V1().IptablesDnatRules()
	iptablesSnatRuleInformer := kubeovnInformerFactory.Kubeovn().V1().IptablesSnatRules()

	fakeInformers := &fakeControllerInformers{
		vpcInformer:          vpcInformer,
		vpcNatGwInformer:     vpcNatGwInformer,
		subnetInformer:       subnetInformer,
		ipInformer:           ipInformer,
		vlanInformer:         vlanInformer,
		configMapInformer:    configMapInformer,
		serviceInformer:      serviceInformer,
		namespaceInformer:    namespaceInformer,
		nodeInformer:         nodeInformer,
		podInformer:          podInformer,
		iptablesEipInformer:  iptablesEipInformer,
		netAttachInformer:    nadInformer.Informer(),
		switchLBRuleInformer: switchLBRuleInformer,
	}

	// Create mock OVN clients
	mockCtrl := gomock.NewController(t)
	mockOvnClient := mockovs.NewMockNbClient(mockCtrl)
	mockOvnSbClient := mockovs.NewMockSbClient(mockCtrl)

	// Create controller with all informers
	ctrl := &Controller{
		servicesLister:                serviceInformer.Lister(),
		namespacesLister:              namespaceInformer.Lister(),
		nodesLister:                   nodeInformer.Lister(),
		podsLister:                    podInformer.Lister(),
		endpointSlicesLister:          endpointSliceInformer.Lister(),
		vpcsLister:                    vpcInformer.Lister(),
		vpcSynced:                     alwaysReady,
		subnetsLister:                 subnetInformer.Lister(),
		subnetSynced:                  alwaysReady,
		ippoolLister:                  ippoolInformer.Lister(),
		ippoolSynced:                  alwaysReady,
		ipsLister:                     ipInformer.Lister(),
		ipSynced:                      alwaysReady,
		vlansLister:                   vlanInformer.Lister(),
		providerNetworksLister:        providerNetworkInformer.Lister(),
		routerLBRuleLister:            routerLBRuleInformer.Lister(),
		routerLBRuleSynced:            alwaysReady,
		switchLBRuleLister:            switchLBRuleInformer.Lister(),
		switchLBRuleSynced:            alwaysReady,
		vpcDNSLister:                  vpcDNSInformer.Lister(),
		vpcDNSSynced:                  alwaysReady,
		ovnEipsLister:                 ovnEipInformer.Lister(),
		ovnEipSynced:                  alwaysReady,
		ovnDnatRulesLister:            ovnDnatRuleInformer.Lister(),
		ovnDnatRuleSynced:             alwaysReady,
		ovnFipsLister:                 ovnFipInformer.Lister(),
		ovnFipSynced:                  alwaysReady,
		ovnSnatRulesLister:            ovnSnatRuleInformer.Lister(),
		ovnSnatRuleSynced:             alwaysReady,
		virtualIpsLister:              vipInformer.Lister(),
		virtualIpsSynced:              alwaysReady,
		netAttachLister:               nadInformer.Lister(),
		netAttachSynced:               alwaysReady,
		vpcNatGatewayLister:           vpcNatGwInformer.Lister(),
		vpcEgressGatewayLister:        kubeovnInformerFactory.Kubeovn().V1().VpcEgressGateways().Lister(),
		qosPoliciesLister:             qosPolicyInformer.Lister(),
		qosPolicySynced:               alwaysReady,
		iptablesEipsLister:            iptablesEipInformer.Lister(),
		iptablesFipsLister:            iptablesFipInformer.Lister(),
		iptablesDnatRulesLister:       iptablesDnatRuleInformer.Lister(),
		iptablesSnatRulesLister:       iptablesSnatRuleInformer.Lister(),
		statefulSetsLister:            statefulSetInformer.Lister(),
		deploymentsLister:             deploymentInformer.Lister(),
		configMapsLister:              configMapInformer.Lister(),
		vpcNatGwKeyMutex:              keymutex.NewHashed(0),
		natGwRoleKeyMutex:             keymutex.NewHashed(0),
		qosNatGwKeyMutex:              keymutex.NewHashed(1),
		epKeyMutex:                    keymutex.NewHashed(0),
		switchLBRuleKeyMutex:          keymutex.NewHashed(0),
		vpcDNSKeyMutex:                keymutex.NewHashed(0),
		svcKeyMutex:                   keymutex.NewHashed(0),
		OVNNbClient:                   mockOvnClient,
		OVNSbClient:                   mockOvnSbClient,
		ipam:                          ovnipam.NewIPAM(),
		recorder:                      record.NewFakeRecorder(100),
		podKeyMutex:                   keymutex.NewHashed(0),
		vpcKeyMutex:                   keymutex.NewHashed(0),
		subnetKeyMutex:                keymutex.NewHashed(0),
		nsKeyMutex:                    keymutex.NewHashed(0),
		addOrUpdateSubnetQueue:        newTypedRateLimitingQueue[string]("AddOrUpdateSubnet", nil),
		addOrUpdateSgQueue:            newTypedRateLimitingQueue[string]("AddOrUpdateSg", nil),
		syncVirtualPortsQueue:         newTypedRateLimitingQueue[string]("SyncVirtualPort", nil),
		updateSubnetStatusQueue:       newTypedRateLimitingQueue[string]("UpdateSubnetStatus", nil),
		updateVirtualParentsQueue:     newTypedRateLimitingQueue[string]("UpdateVirtualParents", nil),
		addOrUpdateVpcNatGatewayQueue: newTypedRateLimitingQueue[string]("AddOrUpdateVpcNatGateway", nil),
		initVpcNatGatewayQueue:        newTypedRateLimitingQueue[string]("InitVpcNatGateway", nil),
		configMapsSynced:              alwaysReady,
		serviceCIDRStore:              util.NewServiceCIDRStore("10.96.0.0/12"),
		updateIptablesEipQueue:        newTypedRateLimitingQueue[string]("UpdateIptablesEip", nil),
	}
	t.Cleanup(ctrl.addOrUpdateSgQueue.ShutDown)

	// the kubevirt informer is created without a client: tests populate its indexer directly
	ctrl.kubevirtInformerFactory = informer.NewKubeVirtInformerFactoryWithOptions(nil, nil)

	ctrl.config = &Configuration{
		ClusterRouter:         util.DefaultVpc,
		DefaultLogicalSwitch:  util.DefaultSubnet,
		NodeSwitch:            "join",
		KubeOvnClient:         kubeovnClient,
		KubeClient:            kubeClient,
		PodNamespace:          metav1.NamespaceSystem,
		AttachNetClient:       nadClient,
		EnableANP:             opts.EnableANP,
		EnableDNSNameResolver: opts.EnableDNSNameResolver,
		// GCInterval=0 disables GC entirely (see gcChassis/gc()); tests that
		// cover that contract override this explicitly, so default to a
		// running controller's non-zero interval like the
		// nodeChassisInitialized default below.
		GCInterval: 360,
	}

	if err := ctrl.setupIndexers(vpcInformer.Informer(), podInformer.Informer(), endpointSliceInformer.Informer(), ipInformer.Informer(), serviceInformer.Informer()); err != nil {
		return nil, err
	}

	// Start informers and wait for sync
	stopCh := make(chan struct{})
	t.Cleanup(func() { close(stopCh) })

	kubeInformerFactory.Start(stopCh)
	nadInformerFactory.Start(stopCh)
	kubeovnInformerFactory.Start(stopCh)

	kubeInformerFactory.WaitForCacheSync(stopCh)
	nadInformerFactory.WaitForCacheSync(stopCh)
	kubeovnInformerFactory.WaitForCacheSync(stopCh)
	// Initial cache sync can finish before the fake tracker registers WATCH.
	// Wait for all three clients so subsequent mutations cannot lose events.
	require.Eventually(t, func() bool {
		return kubeWatchesSynced() && nadWatchesSynced() && kubeovnWatchesSynced()
	}, fakeInformerTimeout, time.Millisecond, "fake informer watches did not start")

	// gcChassis no-ops until initNodeChassis has run once; tests exercise
	// gcChassis directly without going through controller startup, so
	// default this to "initialized" like a running controller past its
	// startup phase. Tests of the gate itself override it explicitly.
	ctrl.nodeChassisInitialized.Store(true)

	return &fakeController{
		fakeController:  ctrl,
		fakeInformers:   fakeInformers,
		kubeClient:      kubeClient,
		mockOvnClient:   mockOvnClient,
		mockOvnSbClient: mockOvnSbClient,
	}, nil
}

// newFakeController creates a basic fake controller
func newFakeController(t *testing.T) *fakeController {
	controller, err := newFakeControllerWithOptions(t, nil)
	require.NoError(t, err)
	return controller
}

func Test_allSubnetReady(t *testing.T) {
	fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Subnets: []*kubeovnv1.Subnet{{
			Name: util.DefaultSubnet,
		}, {
			Name: "join",
		}},
	})
	require.NoError(t, err)
	ctrl := fakeController.fakeController
	mockOvnClient := fakeController.mockOvnClient

	subnets := []string{util.DefaultSubnet, "join"}

	t.Run("all subnet ready", func(t *testing.T) {
		mockOvnClient.EXPECT().LogicalSwitchExists(gomock.Any()).Return(true, nil).Times(2)

		ready, err := ctrl.allSubnetReady(subnets...)
		require.NoError(t, err)
		require.True(t, ready)
	})

	t.Run("some subnets are not ready", func(t *testing.T) {
		mockOvnClient.EXPECT().LogicalSwitchExists(subnets[0]).Return(true, nil)
		mockOvnClient.EXPECT().LogicalSwitchExists(subnets[1]).Return(false, nil)

		ready, err := ctrl.allSubnetReady(subnets...)
		require.NoError(t, err)
		require.False(t, ready)
	})
}

// TestFakeControllerWithOptions demonstrates usage of the unified fake controller
func TestFakeControllerWithOptions(t *testing.T) {
	// Example: creating a fake controller with NADs, subnets, and pods
	opts := &FakeControllerOptions{
		Subnets: []*kubeovnv1.Subnet{{
			Name: "net1-subnet",
			Spec: kubeovnv1.SubnetSpec{CIDRBlock: "192.168.1.0/24"},
		}},
		NetworkAttachments: []*nadv1.NetworkAttachmentDefinition{{
			Name:      "net1",
			Namespace: metav1.NamespaceDefault,
			Spec: nadv1.NetworkAttachmentDefinitionSpec{
				Config: `{"cniVersion": "0.3.1", "name": "net1", "type": "kube-ovn"}`,
			},
		}},
		Pods: []*corev1.Pod{{
			Name:      "test-pod",
			Namespace: metav1.NamespaceDefault,
			Annotations: map[string]string{
				nadv1.NetworkAttachmentAnnot: `[{"name": "net1"}]`,
			},
		}},
	}

	fakeCtrl, err := newFakeControllerWithOptions(t, opts)
	require.NoError(t, err)
	ctrl := fakeCtrl.fakeController

	// Verify that the fake controller was created successfully
	require.NotNil(t, ctrl)
	require.NotNil(t, ctrl.config)
	require.NotNil(t, ctrl.config.AttachNetClient)
	require.NotNil(t, ctrl.config.KubeOvnClient)

	// Verify that NADs can be retrieved
	nadClient := ctrl.config.AttachNetClient.K8sCniCncfIoV1().NetworkAttachmentDefinitions(metav1.NamespaceDefault)
	retrievedNAD, err := nadClient.Get(context.Background(), "net1", metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, "net1", retrievedNAD.Name)

	// Verify that subnets can be retrieved
	subnetClient := ctrl.config.KubeOvnClient.KubeovnV1().Subnets()
	retrievedSubnet, err := subnetClient.Get(context.Background(), "net1-subnet", metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, "net1-subnet", retrievedSubnet.Name)
}
