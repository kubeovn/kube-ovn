package daemon

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	nadutils "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/utils"
	"github.com/ovn-kubernetes/libovsdb/model"
	"golang.org/x/exp/collection/set"
	v1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/scheme"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	listerv1 "k8s.io/client-go/listers/core/v1"
	netv1lister "k8s.io/client-go/listers/networking/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"
	k8sexec "k8s.io/utils/exec"
	kubevirtv1 "kubevirt.io/api/core/v1"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	kubeovninformer "github.com/kubeovn/kube-ovn/pkg/client/informers/externalversions"
	kubeovnlister "github.com/kubeovn/kube-ovn/pkg/client/listers/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/ovs"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/table"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/vswitch"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

type podWatchKey struct {
	namespace string
	name      string
	uid       string
}

type interfaceStateWatch struct {
	present bool
	version uint64
	target  interfaceWatchTarget
}

type interfaceWatchTarget struct {
	containerID   string
	interfaceUUID string
}

// Controller watch pod and namespace changes to update iptables, ipset and ovs qos
type Controller struct {
	config *Configuration

	providerNetworksLister          kubeovnlister.ProviderNetworkLister
	providerNetworksSynced          cache.InformerSynced
	addOrUpdateProviderNetworkQueue workqueue.TypedRateLimitingInterface[string]
	deleteProviderNetworkQueue      workqueue.TypedRateLimitingInterface[*kubeovnv1.ProviderNetwork]
	// Serialize both queues so bridge setup cannot race with teardown or shared mapping updates.
	providerNetworkMutex sync.Mutex

	vlansLister kubeovnlister.VlanLister
	vlansSynced cache.InformerSynced

	subnetsLister kubeovnlister.SubnetLister
	subnetsSynced cache.InformerSynced
	subnetQueue   workqueue.TypedRateLimitingInterface[*subnetEvent]

	ovnEipsLister kubeovnlister.OvnEipLister
	ovnEipsSynced cache.InformerSynced

	podsLister     listerv1.PodLister
	podsSynced     cache.InformerSynced
	updatePodQueue workqueue.TypedRateLimitingInterface[string]
	podWatchMutex  sync.Mutex
	podWatchers    map[podWatchKey]map[chan struct{}]struct{}

	interfaceWatchMutex      sync.Mutex
	interfaceInstallWatchers map[string]map[chan struct{}]interfaceWatchTarget
	interfaceRemoveWatchers  map[string]map[chan struct{}]interfaceWatchTarget
	interfaceStateWatchers   map[string]map[chan bool]*interfaceStateWatch
	interfaceReconcileDue    atomic.Bool
	interfaceWatchGeneration uint64

	nodesLister     listerv1.NodeLister
	nodesSynced     cache.InformerSynced
	updateNodeQueue workqueue.TypedRateLimitingInterface[string]

	servicesLister listerv1.ServiceLister
	servicesSynced cache.InformerSynced
	serviceQueue   workqueue.TypedRateLimitingInterface[*serviceEvent]

	serviceCIDRStore           *util.ServiceCIDRStore
	serviceCIDRLister          netv1lister.ServiceCIDRLister
	serviceCIDRSynced          cache.InformerSynced
	serviceCIDRInformerFactory informers.SharedInformerFactory

	recorder               record.EventRecorder
	exGatewayConfigMissing atomic.Bool
	nodeFailuresMutex      sync.Mutex
	nodeFailures           set.Set[nodeFailureKey]

	protocol              string
	gatewayBackendManager *gatewayBackendManager

	lastTunnelPeerIPsMutex sync.RWMutex
	lastTunnelPeerIPs      []string

	iptablesMutex  sync.RWMutex
	lastTunnelPort map[string]int

	ControllerRuntime

	k8sExec k8sexec.Interface

	// channel used for fdb sync
	fdbSyncChan   chan struct{}
	fdbSyncMutex  sync.Mutex
	vswitchClient ovs.Vswitch
	vswitchTables table.Provider
}

func newTypedRateLimitingQueue[T comparable](name string, rateLimiter workqueue.TypedRateLimiter[T]) workqueue.TypedRateLimitingInterface[T] {
	if rateLimiter == nil {
		rateLimiter = workqueue.DefaultTypedControllerRateLimiter[T]()
	}
	return workqueue.NewTypedRateLimitingQueueWithConfig(rateLimiter, workqueue.TypedRateLimitingQueueConfig[T]{Name: name})
}

// NewController init a daemon controller
func NewController(config *Configuration,
	stopCh <-chan struct{},
	podInformerFactory, nodeInformerFactory informers.SharedInformerFactory,
	kubeovnInformerFactory kubeovninformer.SharedInformerFactory,
) (*Controller, error) {
	if err := kubeovnv1.AddToScheme(scheme.Scheme); err != nil {
		return nil, fmt.Errorf("failed to register Kube-OVN API types for event recording: %w", err)
	}
	eventBroadcaster := record.NewBroadcaster()
	eventBroadcaster.StartLogging(klog.Infof)
	eventBroadcaster.StartRecordingToSink(&typedcorev1.EventSinkImpl{Interface: config.KubeClient.CoreV1().Events(v1.NamespaceAll)})
	recorder := eventBroadcaster.NewRecorder(scheme.Scheme, v1.EventSource{Component: config.NodeName})
	providerNetworkInformer := kubeovnInformerFactory.Kubeovn().V1().ProviderNetworks()
	vlanInformer := kubeovnInformerFactory.Kubeovn().V1().Vlans()
	subnetInformer := kubeovnInformerFactory.Kubeovn().V1().Subnets()
	ovnEipInformer := kubeovnInformerFactory.Kubeovn().V1().OvnEips()
	podInformer := podInformerFactory.Core().V1().Pods()
	nodeInformer := nodeInformerFactory.Core().V1().Nodes()
	servicesInformer := nodeInformerFactory.Core().V1().Services()

	controller := &Controller{
		config: config,

		providerNetworksLister:          providerNetworkInformer.Lister(),
		providerNetworksSynced:          providerNetworkInformer.Informer().HasSynced,
		addOrUpdateProviderNetworkQueue: newTypedRateLimitingQueue[string]("AddOrUpdateProviderNetwork", nil),
		deleteProviderNetworkQueue:      newTypedRateLimitingQueue[*kubeovnv1.ProviderNetwork]("DeleteProviderNetwork", nil),

		vlansLister: vlanInformer.Lister(),
		vlansSynced: vlanInformer.Informer().HasSynced,

		subnetsLister: subnetInformer.Lister(),
		subnetsSynced: subnetInformer.Informer().HasSynced,
		subnetQueue:   newTypedRateLimitingQueue[*subnetEvent]("Subnet", nil),

		ovnEipsLister: ovnEipInformer.Lister(),
		ovnEipsSynced: ovnEipInformer.Informer().HasSynced,

		podsLister:     podInformer.Lister(),
		podsSynced:     podInformer.Informer().HasSynced,
		updatePodQueue: newTypedRateLimitingQueue[string]("UpdatePod", nil),
		podWatchers:    make(map[podWatchKey]map[chan struct{}]struct{}),

		interfaceInstallWatchers: make(map[string]map[chan struct{}]interfaceWatchTarget),
		interfaceRemoveWatchers:  make(map[string]map[chan struct{}]interfaceWatchTarget),
		interfaceStateWatchers:   make(map[string]map[chan bool]*interfaceStateWatch),

		nodesLister:     nodeInformer.Lister(),
		nodesSynced:     nodeInformer.Informer().HasSynced,
		updateNodeQueue: newTypedRateLimitingQueue[string]("UpdateNode", nil),

		servicesLister: servicesInformer.Lister(),
		servicesSynced: servicesInformer.Informer().HasSynced,
		serviceQueue:   newTypedRateLimitingQueue[*serviceEvent]("Service", nil),

		serviceCIDRStore: util.NewServiceCIDRStore(config.ServiceClusterIPRange),
		serviceCIDRInformerFactory: informers.NewSharedInformerFactoryWithOptions(
			config.KubeClient, 0,
			informers.WithTweakListOptions(func(listOption *metav1.ListOptions) {
				listOption.AllowWatchBookmarks = true
			}),
		),

		recorder: recorder,
		k8sExec:  k8sexec.New(),

		fdbSyncChan: make(chan struct{}, 1),
	}
	if err := controller.initVswitch(); err != nil {
		return nil, err
	}

	node, err := config.KubeClient.CoreV1().Nodes().Get(context.Background(), config.NodeName, metav1.GetOptions{})
	if err != nil {
		util.LogFatalAndExit(err, "failed to get node %s info", config.NodeName)
	}
	controller.protocol = util.CheckProtocol(node.Annotations[util.IPAddressAnnotation])

	if err = controller.initRuntime(); err != nil {
		return nil, err
	}
	iptablesBackend := &iptablesGatewayBackend{controller: controller}
	controller.gatewayBackendManager = newGatewayBackendManager(iptablesBackend)
	controller.gatewayBackendManager.current = iptablesBackend
	modeValue := config.GatewayNetfilterMode
	if modeValue == "" {
		modeValue = string(gatewayNetfilterModeIPTables)
	}
	mode, err := parseGatewayNetfilterMode(modeValue)
	if err != nil {
		return nil, err
	}
	controller.gatewayBackendManager.mode = mode
	controller.gatewayBackendManager.coldStart = mode == gatewayNetfilterModeAuto
	endpoint := config.KubeProxyModeEndpoint
	if endpoint == "" {
		endpoint = "http://localhost:10249/proxyMode"
	}
	timeout := config.GatewayNetfilterDetectTimeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	controller.gatewayBackendManager.detector = newProxyModeDetector(endpoint, timeout, controller.detectKubeProxyModeFromConfig)
	controller.gatewayBackendManager.factories[gatewayNetfilterModeNFTables] = func() (gatewayNetfilterBackend, error) {
		return newNFTGatewayBackend(controller)
	}
	controller.gatewayBackendManager.warning = func(reason, message string) {
		if err := controller.recordGatewayNetfilterWarning(reason, message); err != nil {
			klog.ErrorS(err, "Failed to record gateway netfilter warning", "reason", reason)
		}
	}

	podInformerFactory.Start(stopCh)
	nodeInformerFactory.Start(stopCh)
	kubeovnInformerFactory.Start(stopCh)
	controller.StartServiceCIDRInformerFactory(stopCh)

	if !cache.WaitForCacheSync(stopCh,
		controller.providerNetworksSynced, controller.vlansSynced, controller.subnetsSynced,
		controller.podsSynced, controller.nodesSynced, controller.servicesSynced) {
		util.LogFatalAndExit(nil, "failed to wait for caches to sync")
	}

	if _, err = providerNetworkInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    controller.enqueueAddProviderNetwork,
		UpdateFunc: controller.enqueueUpdateProviderNetwork,
		DeleteFunc: controller.enqueueDeleteProviderNetwork,
	}); err != nil {
		return nil, err
	}
	if _, err = vlanInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		UpdateFunc: controller.enqueueUpdateVlan,
	}); err != nil {
		return nil, err
	}
	if _, err = subnetInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    controller.enqueueAddSubnet,
		UpdateFunc: controller.enqueueUpdateSubnet,
		DeleteFunc: controller.enqueueDeleteSubnet,
	}); err != nil {
		return nil, err
	}
	if _, err = servicesInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    controller.enqueueAddService,
		DeleteFunc: controller.enqueueDeleteService,
		UpdateFunc: controller.enqueueUpdateService,
	}); err != nil {
		util.LogFatalAndExit(err, "failed to add service event handler")
	}

	if _, err = podInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		UpdateFunc: controller.handlePodUpdate,
		DeleteFunc: controller.notifyPodDeleted,
	}); err != nil {
		return nil, err
	}
	if _, err = nodeInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		UpdateFunc: controller.enqueueUpdateNode,
	}); err != nil {
		return nil, err
	}

	return controller, nil
}

func (c *Controller) initVswitch() error {
	provider := c.config.VswitchTables
	vswitchAddr := c.config.OvsSocket
	if vswitchAddr == "" {
		vswitchAddr = "unix:/var/run/openvswitch/db.sock"
	}
	if provider == nil {
		vswitchClient, err := ovs.NewVswitchClient(vswitchAddr, 1, 3)
		if err != nil {
			return fmt.Errorf("failed to create vswitch client: %w", err)
		}
		provider = vswitchClient
		c.config.VswitchTables = provider
	}

	c.vswitchTables = provider
	if vswitchClient, ok := provider.(ovs.Vswitch); ok {
		c.vswitchClient = vswitchClient
	}
	c.monitorCNIInterfaces()
	c.podQoSOps = ovsPodQoSOperations{provider: provider}
	return nil
}

func (c *Controller) recordGatewayNetfilterWarning(reason, message string) error {
	node, err := c.nodesLister.Get(c.config.NodeName)
	if err != nil {
		return fmt.Errorf("get node %q for gateway netfilter warning: %w", c.config.NodeName, err)
	}
	c.recorder.Event(node, v1.EventTypeWarning, reason, message)
	return nil
}

func (c *Controller) enqueueUpdateNode(oldObj, newObj any) {
	oldNode := oldObj.(*v1.Node)
	newNode := newObj.(*v1.Node)
	if newNode.Name != c.config.NodeName {
		return
	}
	c.recordProviderNetworkInitSuccessEvents(oldNode, newNode)
	if oldNode.Annotations[util.NodeNetworksAnnotation] != newNode.Annotations[util.NodeNetworksAnnotation] {
		klog.V(3).Infof("enqueue update node %s for node networks change", newNode.Name)
		c.updateNodeQueue.Add(newNode.Name)
	}
}

func (c *Controller) recordProviderNetworkInitSuccessEvents(oldNode, newNode *v1.Node) {
	providerNetworks, err := c.providerNetworksLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list provider networks while recording node %s initialization events: %v", newNode.Name, err)
		return
	}

	for _, pn := range providerNetworks {
		if !pn.DeletionTimestamp.IsZero() {
			continue
		}

		readyLabel := fmt.Sprintf(util.ProviderNetworkReadyTemplate, pn.Name)
		interfaceLabel := fmt.Sprintf(util.ProviderNetworkInterfaceTemplate, pn.Name)
		mtuLabel := fmt.Sprintf(util.ProviderNetworkMtuTemplate, pn.Name)
		if newNode.Labels[readyLabel] != "true" {
			continue
		}
		nic, mtu := newNode.Labels[interfaceLabel], newNode.Labels[mtuLabel]
		if oldNode.Labels[readyLabel] == "true" && oldNode.Labels[interfaceLabel] == nic && oldNode.Labels[mtuLabel] == mtu {
			continue
		}

		c.recorder.Eventf(pn, v1.EventTypeNormal, "InitOVSBridgeSucceeded",
			"Initialized provider network: node=%s interface=%s mtu=%s", newNode.Name, nic, mtu)
	}
}

func (c *Controller) enqueueAddProviderNetwork(obj any) {
	key := cache.MetaObjectToName(obj.(*kubeovnv1.ProviderNetwork)).String()
	klog.V(3).Infof("enqueue add provider network %s", key)
	c.addOrUpdateProviderNetworkQueue.Add(key)
}

func (c *Controller) enqueueUpdateProviderNetwork(_, newObj any) {
	key := cache.MetaObjectToName(newObj.(*kubeovnv1.ProviderNetwork)).String()
	klog.V(3).Infof("enqueue update provider network %s", key)
	c.addOrUpdateProviderNetworkQueue.Add(key)
}

func (c *Controller) enqueueDeleteProviderNetwork(obj any) {
	var pn *kubeovnv1.ProviderNetwork
	switch t := obj.(type) {
	case *kubeovnv1.ProviderNetwork:
		pn = t
	case cache.DeletedFinalStateUnknown:
		p, ok := t.Obj.(*kubeovnv1.ProviderNetwork)
		if !ok {
			klog.Warningf("unexpected object type: %T", t.Obj)
			return
		}
		pn = p
	default:
		klog.Warningf("unexpected type: %T", obj)
		return
	}

	key := cache.MetaObjectToName(pn).String()
	klog.V(3).Infof("enqueue delete provider network %s", key)
	c.deleteProviderNetworkQueue.Add(pn)
}

func (c *Controller) runAddOrUpdateProviderNetworkWorker() {
	for c.processNextAddOrUpdateProviderNetworkWorkItem() {
	}
}

func (c *Controller) runDeleteProviderNetworkWorker() {
	for c.processNextDeleteProviderNetworkWorkItem() {
	}
}

func (c *Controller) processNextAddOrUpdateProviderNetworkWorkItem() bool {
	key, shutdown := c.addOrUpdateProviderNetworkQueue.Get()
	if shutdown {
		return false
	}

	err := func(key string) error {
		defer c.addOrUpdateProviderNetworkQueue.Done(key)
		if err := c.handleAddOrUpdateProviderNetwork(key); err != nil {
			return fmt.Errorf("error syncing %q: %w, requeuing", key, err)
		}
		c.addOrUpdateProviderNetworkQueue.Forget(key)
		return nil
	}(key)
	if err != nil {
		utilruntime.HandleError(err)
		c.addOrUpdateProviderNetworkQueue.AddRateLimited(key)
		return true
	}
	return true
}

func (c *Controller) processNextDeleteProviderNetworkWorkItem() bool {
	obj, shutdown := c.deleteProviderNetworkQueue.Get()
	if shutdown {
		return false
	}

	err := func(obj *kubeovnv1.ProviderNetwork) error {
		defer c.deleteProviderNetworkQueue.Done(obj)
		if err := c.handleDeleteProviderNetwork(obj); err != nil {
			return fmt.Errorf("error syncing %q: %w, requeuing", obj.Name, err)
		}
		c.deleteProviderNetworkQueue.Forget(obj)
		return nil
	}(obj)
	if err != nil {
		utilruntime.HandleError(err)
		c.deleteProviderNetworkQueue.AddRateLimited(obj)
		return true
	}
	return true
}

func (c *Controller) handleAddOrUpdateProviderNetwork(key string) error {
	c.providerNetworkMutex.Lock()
	defer c.providerNetworkMutex.Unlock()

	klog.V(3).Infof("handle update provider network %s", key)
	node, err := c.nodesLister.Get(c.config.NodeName)
	if err != nil {
		klog.Error(err)
		return err
	}
	pn, err := c.providerNetworksLister.Get(key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		return err
	}

	// Skip initialization if the provider network is being deleted.
	// Without this check, a requeue from a previous error could trigger re-init
	// during deletion, adding the NIC as a port to a dying bridge. This creates
	// stale OVS netdev cache entries that block exchange-link-name bridge creation.
	if !pn.DeletionTimestamp.IsZero() {
		klog.V(3).Infof("provider network %s is being deleted, skip init", key)
		return nil
	}

	nic := providerNetworkNic(pn, node.Name)
	excluded, err := util.IsNodeExcludedFromProviderNetwork(node, pn)
	if err != nil {
		klog.Error(err)
		return c.recordProviderNetworkInitError(pn, nic, err)
	}

	if excluded {
		c.recordProviderNetworkErr(pn.Name, "")
		return c.cleanProviderNetwork(pn.DeepCopy(), node)
	}
	if err = c.initProviderNetwork(pn.DeepCopy(), node); err != nil {
		return c.recordProviderNetworkInitError(pn, nic, err)
	}
	return nil
}

func (c *Controller) recordProviderNetworkInitError(pn *kubeovnv1.ProviderNetwork, nic string, err error) error {
	c.recorder.Eventf(pn, v1.EventTypeWarning, "InitOVSBridgeFailed",
		"Failed to initialize provider network: node=%s interface=%s error=%v", c.config.NodeName, nic, err)
	return err
}

func providerNetworkNic(pn *kubeovnv1.ProviderNetwork, nodeName string) string {
	for _, item := range pn.Spec.CustomInterfaces {
		if slices.Contains(item.Nodes, nodeName) {
			return item.Interface
		}
	}
	return pn.Spec.DefaultInterface
}

// initProviderNetwork configures the provider network on the local node.
// node must not be mutated; it is backed by the shared informer cache.
func (c *Controller) initProviderNetwork(pn *kubeovnv1.ProviderNetwork, node *v1.Node) error {
	nic := providerNetworkNic(pn, node.Name)

	patch := util.KVPatch{
		fmt.Sprintf(util.ProviderNetworkReadyTemplate, pn.Name):     nil,
		fmt.Sprintf(util.ProviderNetworkInterfaceTemplate, pn.Name): nil,
		fmt.Sprintf(util.ProviderNetworkMtuTemplate, pn.Name):       nil,
		fmt.Sprintf(util.ProviderNetworkExcludeTemplate, pn.Name):   nil,
	}

	vlans := make(set.Set[string], len(pn.Status.Vlans)+1)
	for _, vlanName := range pn.Status.Vlans {
		vlan, err := c.vlansLister.Get(vlanName)
		if err != nil {
			if k8serrors.IsNotFound(err) {
				klog.Infof("vlan %s not found", vlanName)
				continue
			}
			klog.Errorf("failed to get vlan %q: %v", vlanName, err)
			return err
		}
		vlans.Insert(strconv.Itoa(vlan.Spec.ID))
	}
	// always add trunk 0 so that the ovs bridge can communicate with the external network
	vlans.Insert("0")

	// Auto-create VLAN subinterface if enabled and nic contains VLAN ID
	if pn.Spec.AutoCreateVlanSubinterfaces && strings.Contains(nic, ".") {
		parts := strings.SplitN(nic, ".", 2)
		parentIf := parts[0]
		if !util.CheckInterfaceExists(nic) {
			klog.Infof("Auto-create enabled: creating default VLAN subinterface %s on %s", nic, parentIf)
			if err := c.createVlanSubinterfaces([]string{nic}, parentIf, pn.Name); err != nil {
				klog.Errorf("Failed to create default VLAN subinterface %s: %v", nic, err)
				return err
			}
		} else {
			klog.V(3).Infof("Default VLAN subinterface %s already exists, skipping creation", nic)
		}
	}

	if err := c.cleanupAutoCreatedVlanInterfaces(pn.Name, nic); err != nil {
		klog.Errorf("Failed to cleanup auto-created VLAN interfaces for provider %s: %v", pn.Name, err)
		return err
	}

	var mtu int
	var err error
	klog.V(3).Infof("ovs init provider network %s", pn.Name)
	// Configure the provider interface with all associated VLANs in trunk.
	if mtu, err = c.ovsInitProviderNetwork(pn.Name, nic, slices.Sorted(vlans.All()), pn.Spec.ExchangeLinkName, c.config.MacLearningFallback); err != nil {
		delete(patch, fmt.Sprintf(util.ProviderNetworkExcludeTemplate, pn.Name))
		if err1 := util.PatchLabels(c.config.KubeClient.CoreV1().Nodes(), node.Name, patch); err1 != nil {
			klog.Errorf("failed to patch annotations of node %s: %v", node.Name, err1)
		}
		c.recordProviderNetworkErr(pn.Name, err.Error())
		return err
	}

	patch[fmt.Sprintf(util.ProviderNetworkReadyTemplate, pn.Name)] = "true"
	patch[fmt.Sprintf(util.ProviderNetworkInterfaceTemplate, pn.Name)] = nic
	patch[fmt.Sprintf(util.ProviderNetworkMtuTemplate, pn.Name)] = strconv.Itoa(mtu)
	if err = util.PatchLabels(c.config.KubeClient.CoreV1().Nodes(), node.Name, patch); err != nil {
		klog.Errorf("failed to patch labels of node %s: %v", node.Name, err)
		return err
	}
	c.recordProviderNetworkErr(pn.Name, "")
	return nil
}

func (c *Controller) recordProviderNetworkErr(providerNetwork, errMsg string) {
	// The pod informer skips hostNetwork pods, so the kube-ovn-cni pod is never in podsLister.
	pod, err := c.config.KubeClient.CoreV1().Pods(c.config.PodNamespace).Get(context.Background(), c.config.PodName, metav1.GetOptions{})
	if err != nil {
		klog.Errorf("failed to get pod %s/%s, %v", c.config.PodNamespace, c.config.PodName, err)
		return
	}

	patch := util.KVPatch{}
	if pod.Annotations[fmt.Sprintf(util.ProviderNetworkErrMessageTemplate, providerNetwork)] != errMsg {
		if errMsg == "" {
			patch[fmt.Sprintf(util.ProviderNetworkErrMessageTemplate, providerNetwork)] = nil
		} else {
			patch[fmt.Sprintf(util.ProviderNetworkErrMessageTemplate, providerNetwork)] = errMsg
		}
		if err = util.PatchAnnotations(c.config.KubeClient.CoreV1().Pods(pod.Namespace), pod.Name, patch); err != nil {
			klog.Errorf("failed to patch pod %s/%s: %v", pod.Namespace, pod.Name, err)
			return
		}
	}
}

// cleanProviderNetwork tears down the provider network from the local node.
// node must not be mutated; it is backed by the shared informer cache.
func (c *Controller) cleanProviderNetwork(pn *kubeovnv1.ProviderNetwork, node *v1.Node) error {
	patch := util.KVPatch{
		fmt.Sprintf(util.ProviderNetworkReadyTemplate, pn.Name):     nil,
		fmt.Sprintf(util.ProviderNetworkInterfaceTemplate, pn.Name): nil,
		fmt.Sprintf(util.ProviderNetworkMtuTemplate, pn.Name):       nil,
		fmt.Sprintf(util.ProviderNetworkExcludeTemplate, pn.Name):   "true",
	}
	if err := util.PatchLabels(c.config.KubeClient.CoreV1().Nodes(), node.Name, patch); err != nil {
		klog.Errorf("failed to patch labels of node %s: %v", node.Name, err)
		return err
	}

	if err := c.ovsCleanProviderNetwork(pn.Name, providerNetworkNic(pn, node.Name)); err != nil {
		return err
	}

	return c.cleanupAutoCreatedVlanInterfaces(pn.Name, "")
}

func (c *Controller) handleDeleteProviderNetwork(pn *kubeovnv1.ProviderNetwork) error {
	c.providerNetworkMutex.Lock()
	defer c.providerNetworkMutex.Unlock()

	current, err := c.providerNetworksLister.Get(pn.Name)
	if err != nil && !k8serrors.IsNotFound(err) {
		klog.Error(err)
		return err
	}
	if err == nil && current.UID != pn.UID {
		// A queued delete for an older object must not tear down its replacement.
		klog.V(3).Infof("provider network %s has been recreated, skip stale delete", pn.Name)
		return nil
	}

	if err := c.ovsCleanProviderNetwork(pn.Name, providerNetworkNic(pn, c.config.NodeName)); err != nil {
		klog.Error(err)
		return err
	}

	if err := c.cleanupAutoCreatedVlanInterfaces(pn.Name, ""); err != nil {
		klog.Errorf("Failed to cleanup auto-created VLAN interfaces for provider %s: %v", pn.Name, err)
		return err
	}

	node, err := c.nodesLister.Get(c.config.NodeName)
	if err != nil {
		klog.Error(err)
		return err
	}
	if len(node.Labels) == 0 {
		return nil
	}

	patch := util.KVPatch{
		fmt.Sprintf(util.ProviderNetworkReadyTemplate, pn.Name):     nil,
		fmt.Sprintf(util.ProviderNetworkInterfaceTemplate, pn.Name): nil,
		fmt.Sprintf(util.ProviderNetworkMtuTemplate, pn.Name):       nil,
		fmt.Sprintf(util.ProviderNetworkExcludeTemplate, pn.Name):   nil,
	}
	if err = util.PatchLabels(c.config.KubeClient.CoreV1().Nodes(), node.Name, patch); err != nil {
		klog.Errorf("failed to patch labels of node %s: %v", node.Name, err)
		return err
	}

	return nil
}

func (c *Controller) enqueueUpdateVlan(oldObj, newObj any) {
	oldVlan := oldObj.(*kubeovnv1.Vlan)
	newVlan := newObj.(*kubeovnv1.Vlan)
	if oldVlan.Spec.ID != newVlan.Spec.ID {
		klog.V(3).Infof("enqueue update provider network %q", newVlan.Spec.Provider)
		c.addOrUpdateProviderNetworkQueue.Add(newVlan.Spec.Provider)
	}
}

type subnetEvent struct {
	oldObj, newObj any
}

type serviceEvent struct {
	oldObj, newObj any
}

func (c *Controller) enqueueAddSubnet(obj any) {
	c.subnetQueue.Add(&subnetEvent{newObj: obj})
}

func (c *Controller) enqueueUpdateSubnet(oldObj, newObj any) {
	c.subnetQueue.Add(&subnetEvent{oldObj: oldObj, newObj: newObj})
}

func (c *Controller) enqueueDeleteSubnet(obj any) {
	switch t := obj.(type) {
	case *kubeovnv1.Subnet:
		c.subnetQueue.Add(&subnetEvent{oldObj: t})
	case cache.DeletedFinalStateUnknown:
		subnet, ok := t.Obj.(*kubeovnv1.Subnet)
		if !ok {
			klog.Warningf("unexpected object type in tombstone: %T", t.Obj)
			return
		}
		c.subnetQueue.Add(&subnetEvent{oldObj: subnet})
	default:
		klog.Warningf("unexpected type: %T", obj)
	}
}

func (c *Controller) runSubnetWorker() {
	for c.processNextSubnetWorkItem() {
	}
}

func (c *Controller) enqueueAddService(obj any) {
	c.serviceQueue.Add(&serviceEvent{newObj: obj})
}

func (c *Controller) enqueueUpdateService(oldObj, newObj any) {
	c.serviceQueue.Add(&serviceEvent{oldObj: oldObj, newObj: newObj})
}

func (c *Controller) enqueueDeleteService(obj any) {
	switch t := obj.(type) {
	case *v1.Service:
		c.serviceQueue.Add(&serviceEvent{oldObj: t})
	case cache.DeletedFinalStateUnknown:
		svc, ok := t.Obj.(*v1.Service)
		if !ok {
			klog.Warningf("unexpected object type in tombstone: %T", t.Obj)
			return
		}
		c.serviceQueue.Add(&serviceEvent{oldObj: svc})
	default:
		klog.Warningf("unexpected type: %T", obj)
	}
}

func (c *Controller) runAddOrUpdateServiceWorker() {
	for c.processNextServiceWorkItem() {
	}
}

func (c *Controller) processNextSubnetWorkItem() bool {
	obj, shutdown := c.subnetQueue.Get()
	if shutdown {
		return false
	}

	err := func(obj *subnetEvent) error {
		defer c.subnetQueue.Done(obj)
		c.requestFdbSync()
		if err := c.reconcileRouters(obj); err != nil {
			c.subnetQueue.AddRateLimited(obj)
			return fmt.Errorf("error syncing %v: %w, requeuing", obj, err)
		}
		c.subnetQueue.Forget(obj)
		return nil
	}(obj)
	if err != nil {
		utilruntime.HandleError(err)
		return true
	}
	return true
}

func (c *Controller) processNextServiceWorkItem() bool {
	obj, shutdown := c.serviceQueue.Get()
	if shutdown {
		return false
	}

	err := func(obj *serviceEvent) error {
		defer c.serviceQueue.Done(obj)
		if err := c.reconcileServices(obj); err != nil {
			c.serviceQueue.AddRateLimited(obj)
			return fmt.Errorf("error syncing %v: %w, requeuing", obj, err)
		}
		c.serviceQueue.Forget(obj)
		return nil
	}(obj)
	if err != nil {
		utilruntime.HandleError(err)
		return true
	}
	return true
}

func (c *Controller) enqueueUpdatePod(oldObj, newObj any) {
	oldPod := oldObj.(*v1.Pod)
	newPod := newObj.(*v1.Pod)
	key := cache.MetaObjectToName(newPod).String()

	if oldPod.Annotations[util.IngressRateAnnotation] != newPod.Annotations[util.IngressRateAnnotation] ||
		oldPod.Annotations[util.EgressRateAnnotation] != newPod.Annotations[util.EgressRateAnnotation] ||
		oldPod.Annotations[util.IngressBurstAnnotation] != newPod.Annotations[util.IngressBurstAnnotation] ||
		oldPod.Annotations[util.EgressBurstAnnotation] != newPod.Annotations[util.EgressBurstAnnotation] ||
		oldPod.Annotations[util.NetemQosLatencyAnnotation] != newPod.Annotations[util.NetemQosLatencyAnnotation] ||
		oldPod.Annotations[util.NetemQosJitterAnnotation] != newPod.Annotations[util.NetemQosJitterAnnotation] ||
		oldPod.Annotations[util.NetemQosLimitAnnotation] != newPod.Annotations[util.NetemQosLimitAnnotation] ||
		oldPod.Annotations[util.NetemQosLossAnnotation] != newPod.Annotations[util.NetemQosLossAnnotation] ||
		oldPod.Annotations[util.MirrorControlAnnotation] != newPod.Annotations[util.MirrorControlAnnotation] ||
		oldPod.Annotations[util.IPAddressAnnotation] != newPod.Annotations[util.IPAddressAnnotation] {
		c.updatePodQueue.Add(key)
		return
	}

	attachNets, err := nadutils.ParsePodNetworkAnnotation(newPod)
	if err != nil {
		return
	}
	for _, multiNet := range attachNets {
		provider := fmt.Sprintf("%s.%s.%s", multiNet.Name, multiNet.Namespace, util.OvnProvider)
		if newPod.Annotations[fmt.Sprintf(util.AllocatedAnnotationTemplate, provider)] == "true" {
			if oldPod.Annotations[fmt.Sprintf(util.IngressRateAnnotationTemplate, provider)] != newPod.Annotations[fmt.Sprintf(util.IngressRateAnnotationTemplate, provider)] ||
				oldPod.Annotations[fmt.Sprintf(util.EgressRateAnnotationTemplate, provider)] != newPod.Annotations[fmt.Sprintf(util.EgressRateAnnotationTemplate, provider)] ||
				oldPod.Annotations[fmt.Sprintf(util.IngressBurstAnnotationTemplate, provider)] != newPod.Annotations[fmt.Sprintf(util.IngressBurstAnnotationTemplate, provider)] ||
				oldPod.Annotations[fmt.Sprintf(util.EgressBurstAnnotationTemplate, provider)] != newPod.Annotations[fmt.Sprintf(util.EgressBurstAnnotationTemplate, provider)] ||
				oldPod.Annotations[fmt.Sprintf(util.NetemQosLatencyAnnotationTemplate, provider)] != newPod.Annotations[fmt.Sprintf(util.NetemQosLatencyAnnotationTemplate, provider)] ||
				oldPod.Annotations[fmt.Sprintf(util.NetemQosJitterAnnotationTemplate, provider)] != newPod.Annotations[fmt.Sprintf(util.NetemQosJitterAnnotationTemplate, provider)] ||
				oldPod.Annotations[fmt.Sprintf(util.NetemQosLimitAnnotationTemplate, provider)] != newPod.Annotations[fmt.Sprintf(util.NetemQosLimitAnnotationTemplate, provider)] ||
				oldPod.Annotations[fmt.Sprintf(util.NetemQosLossAnnotationTemplate, provider)] != newPod.Annotations[fmt.Sprintf(util.NetemQosLossAnnotationTemplate, provider)] ||
				oldPod.Annotations[fmt.Sprintf(util.MirrorControlAnnotationTemplate, provider)] != newPod.Annotations[fmt.Sprintf(util.MirrorControlAnnotationTemplate, provider)] {
				c.updatePodQueue.Add(key)
			}
		}
	}
}

func (c *Controller) handlePodUpdate(oldObj, newObj any) {
	oldPod, oldOK := oldObj.(*v1.Pod)
	newPod, newOK := newObj.(*v1.Pod)
	if oldOK && newOK && oldPod.UID != newPod.UID {
		c.notifyPodDeleted(oldPod)
	}
	c.enqueueUpdatePod(oldObj, newObj)
	if newOK && !newPod.DeletionTimestamp.IsZero() {
		c.notifyPodDeleted(newPod)
	}
}

// watchPod registers a short-lived watcher for a CNI operation. Registration
// and the lister check are protected by the same mutex used by informer event
// callbacks, so a deletion cannot slip between the check and registration.
func (c *Controller) watchPod(namespace, name, uid string) (<-chan struct{}, func()) {
	ch := make(chan struct{})
	key := podWatchKey{namespace: namespace, name: name, uid: uid}

	c.podWatchMutex.Lock()
	defer c.podWatchMutex.Unlock()

	pod, err := c.podsLister.Pods(namespace).Get(name)
	if err != nil || !pod.DeletionTimestamp.IsZero() || uid != "" && string(pod.UID) != uid {
		close(ch)
		return ch, func() {}
	}
	watchers := c.podWatchers[key]
	if watchers == nil {
		watchers = make(map[chan struct{}]struct{})
		if c.podWatchers == nil {
			c.podWatchers = make(map[podWatchKey]map[chan struct{}]struct{})
		}
		c.podWatchers[key] = watchers
	}
	watchers[ch] = struct{}{}

	var once sync.Once
	return ch, func() {
		once.Do(func() {
			c.podWatchMutex.Lock()
			defer c.podWatchMutex.Unlock()
			watchers := c.podWatchers[key]
			delete(watchers, ch)
			if len(watchers) == 0 {
				delete(c.podWatchers, key)
			}
		})
	}
}

// notifyPodDeleted wakes all CNI operations waiting on a Pod that has entered
// termination or disappeared from the informer cache.
func (c *Controller) notifyPodDeleted(obj any) {
	key, ok := podIdentity(obj)
	if !ok {
		return
	}
	if key.uid == "" {
		liveUID := ""
		if c.podsLister != nil {
			if pod, err := c.podsLister.Pods(key.namespace).Get(key.name); err == nil && pod.DeletionTimestamp.IsZero() {
				liveUID = string(pod.UID)
			}
		}
		c.podWatchMutex.Lock()
		for watcherKey, watchers := range c.podWatchers {
			if watcherKey.namespace != key.namespace || watcherKey.name != key.name {
				continue
			}
			if liveUID != "" && (watcherKey.uid == "" || watcherKey.uid == liveUID) {
				continue
			}
			delete(c.podWatchers, watcherKey)
			for ch := range watchers {
				close(ch)
			}
		}
		c.podWatchMutex.Unlock()
		return
	}

	c.podWatchMutex.Lock()
	keys := []podWatchKey{key}
	if key.uid != "" {
		// Preserve the name-only watch contract used by older CNI clients.
		keys = append(keys, podWatchKey{namespace: key.namespace, name: key.name})
	}
	for _, key := range keys {
		watchers := c.podWatchers[key]
		delete(c.podWatchers, key)
		for ch := range watchers {
			close(ch)
		}
	}
	c.podWatchMutex.Unlock()
}

func podIdentity(obj any) (podWatchKey, bool) {
	switch pod := obj.(type) {
	case *v1.Pod:
		return podWatchKey{namespace: pod.Namespace, name: pod.Name, uid: string(pod.UID)}, true
	case cache.DeletedFinalStateUnknown:
		if pod.Obj == nil {
			return podIdentity(pod.Key)
		}
		return podIdentity(pod.Obj)
	case *cache.DeletedFinalStateUnknown:
		if pod.Obj == nil {
			return podIdentity(pod.Key)
		}
		return podIdentity(pod.Obj)
	case string:
		namespace, name, err := cache.SplitMetaNamespaceKey(pod)
		return podWatchKey{namespace: namespace, name: name}, err == nil
	default:
		return podWatchKey{}, false
	}
}

func cniInterfaceInstalled(iface *vswitch.Interface) bool {
	return iface != nil && iface.ExternalIDs["ovn-installed"] == "true"
}

func cniInterfaceContainerID(iface *vswitch.Interface) string {
	if iface == nil {
		return ""
	}
	return iface.ExternalIDs["container_id"]
}

// watchCNIInterface reads the cache before registering and retries if any cache
// callback ran meanwhile. This avoids holding the watcher mutex across cache I/O
// without allowing an installation transition to slip between check and register.
func (c *Controller) watchCNIInterface(ctx context.Context, name, containerID, interfaceUUID string, wantInstalled bool) (<-chan struct{}, func(), error) {
	ch := make(chan struct{})
	target := interfaceWatchTarget{containerID: containerID, interfaceUUID: interfaceUUID}
	for {
		c.interfaceWatchMutex.Lock()
		generation := c.interfaceWatchGeneration
		c.interfaceWatchMutex.Unlock()

		installed, err := c.isCNIInterfaceInstalled(ctx, name, containerID, interfaceUUID, false)
		if err != nil {
			return nil, nil, err
		}

		c.interfaceWatchMutex.Lock()
		if generation != c.interfaceWatchGeneration {
			c.interfaceWatchMutex.Unlock()
			continue
		}
		if installed == wantInstalled {
			close(ch)
			c.interfaceWatchMutex.Unlock()
			return ch, func() {}, nil
		}

		watchersByInterface := c.interfaceRemoveWatchers
		if wantInstalled {
			watchersByInterface = c.interfaceInstallWatchers
		}
		watchers := watchersByInterface[name]
		if watchers == nil {
			watchers = make(map[chan struct{}]interfaceWatchTarget)
			if watchersByInterface == nil {
				watchersByInterface = make(map[string]map[chan struct{}]interfaceWatchTarget)
				if wantInstalled {
					c.interfaceInstallWatchers = watchersByInterface
				} else {
					c.interfaceRemoveWatchers = watchersByInterface
				}
			}
			watchersByInterface[name] = watchers
		}
		watchers[ch] = target
		c.interfaceWatchMutex.Unlock()

		var once sync.Once
		return ch, func() {
			once.Do(func() {
				c.interfaceWatchMutex.Lock()
				defer c.interfaceWatchMutex.Unlock()
				watchers := watchersByInterface[name]
				delete(watchers, ch)
				if len(watchers) == 0 {
					delete(watchersByInterface, name)
				}
			})
		}, nil
	}
}

func (c *Controller) waitCNIInterfaceInstalled(name string) (<-chan struct{}, func(), error) {
	return c.watchCNIInterface(context.Background(), name, "", "", true)
}

func (c *Controller) watchCNIInterfaceRemoved(ctx context.Context, name, containerID, interfaceUUID string) (<-chan struct{}, func(), error) {
	return c.watchCNIInterface(ctx, name, containerID, interfaceUUID, false)
}

func (c *Controller) isCNIInterfaceInstalled(ctx context.Context, name, containerID, interfaceUUID string, allowLegacy bool) (bool, error) {
	_, installed, err := c.cniInterfaceState(ctx, name, containerID, interfaceUUID, allowLegacy)
	return installed, err
}

func (c *Controller) cniInterfaceState(ctx context.Context, name, containerID, interfaceUUID string, allowLegacy bool) (present, installed bool, err error) {
	interfaces, err := c.cniInterfaceRows(ctx, name)
	if err != nil {
		return false, false, err
	}
	var legacyPresent, legacyInstalled, legacyUninstalled bool
	var exactUninstalled bool
	for i := range interfaces {
		if interfaceUUID != "" && interfaces[i].UUID != interfaceUUID {
			continue
		}
		if interfaceUUID != "" {
			present = true
			if cniInterfaceInstalled(&interfaces[i]) {
				installed = true
			} else {
				exactUninstalled = true
			}
			continue
		}
		actualContainerID := cniInterfaceContainerID(&interfaces[i])
		if containerID != "" && actualContainerID != "" && actualContainerID != containerID {
			continue
		}
		if containerID != "" && actualContainerID == "" {
			if allowLegacy {
				legacyPresent = true
				if cniInterfaceInstalled(&interfaces[i]) {
					legacyInstalled = true
				} else {
					legacyUninstalled = true
				}
			}
			continue
		}
		present = true
		if cniInterfaceInstalled(&interfaces[i]) {
			installed = true
		} else {
			exactUninstalled = true
		}
	}
	if !present {
		return legacyPresent, legacyInstalled && !legacyUninstalled, nil
	}
	return present, installed && !exactUninstalled, nil
}

func (c *Controller) waitCNIInterfaceInstalledAtCommit(ctx context.Context, name, containerID, interfaceUUID string) (bool, error) {
	const (
		waitTimeout = 2 * time.Second
		pollEvery   = 50 * time.Millisecond
	)
	ticker := time.NewTicker(pollEvery)
	defer ticker.Stop()
	timeout := time.NewTimer(waitTimeout)
	defer timeout.Stop()
	for {
		installed, err := c.isCNIInterfaceInstalled(ctx, name, containerID, interfaceUUID, true)
		if err != nil || installed {
			return installed, err
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-timeout.C:
			return false, nil
		case <-ticker.C:
		}
	}
}

func (c *Controller) cniInterfaceRows(ctx context.Context, name string) ([]vswitch.Interface, error) {
	if c.vswitchTables == nil {
		return nil, errors.New("OVS table provider is not configured")
	}
	var interfaces []vswitch.Interface
	if err := c.vswitchTables.Table(&vswitch.Interface{}).Filter(ctx, func(iface *vswitch.Interface) bool {
		return iface.Name == name
	}, &interfaces); err != nil {
		return nil, fmt.Errorf("read OVS interface %s from cache: %w", name, err)
	}
	return interfaces, nil
}

func (c *Controller) watchCNIInterfaceState(ctx context.Context, name, containerID, interfaceUUID string) (<-chan bool, func(), error) {
	ch := make(chan bool, 1)
	for {
		c.interfaceWatchMutex.Lock()
		generation := c.interfaceWatchGeneration
		c.interfaceWatchMutex.Unlock()

		present, installed, err := c.cniInterfaceState(ctx, name, containerID, interfaceUUID, false)
		if err != nil {
			return nil, nil, err
		}

		c.interfaceWatchMutex.Lock()
		if generation != c.interfaceWatchGeneration {
			c.interfaceWatchMutex.Unlock()
			continue
		}
		if installed {
			ch <- true
			close(ch)
			c.interfaceWatchMutex.Unlock()
			return ch, func() {}, nil
		}
		if c.interfaceStateWatchers == nil {
			c.interfaceStateWatchers = make(map[string]map[chan bool]*interfaceStateWatch)
		}
		watchers := c.interfaceStateWatchers[name]
		if watchers == nil {
			watchers = make(map[chan bool]*interfaceStateWatch)
			c.interfaceStateWatchers[name] = watchers
		}
		watchers[ch] = &interfaceStateWatch{present: present, target: interfaceWatchTarget{containerID: containerID, interfaceUUID: interfaceUUID}}
		c.interfaceWatchMutex.Unlock()

		var once sync.Once
		return ch, func() {
			once.Do(func() {
				c.interfaceWatchMutex.Lock()
				defer c.interfaceWatchMutex.Unlock()
				watchers := c.interfaceStateWatchers[name]
				delete(watchers, ch)
				if len(watchers) == 0 {
					delete(c.interfaceStateWatchers, name)
				}
			})
		}, nil
	}
}

func (c *Controller) notifyCNIInterfaceInstalled(name string) {
	c.notifyCNIInterfaceInstalledFor(name, interfaceWatchTarget{})
}

func (c *Controller) notifyCNIInterfaceInstalledFor(name string, target interfaceWatchTarget) {
	c.notifyCNIInterfaceWatchers(name, target, true)
}

func (c *Controller) notifyCNIInterfaceInstalledIfCurrent(name string, target interfaceWatchTarget) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	interfaces, err := c.cniInterfaceRows(ctx, name)
	if err != nil {
		klog.Errorf("failed to validate installation of OVS interface %s: %v", name, err)
		c.scheduleCNIInterfaceReconcile()
		return
	}
	for i := range interfaces {
		if interfaceTargetMatches(target, &interfaces[i]) && cniInterfaceInstalled(&interfaces[i]) {
			c.notifyCNIInterfaceInstalledFor(name, target)
			return
		}
	}
}

func (c *Controller) notifyCNIInterfaceRemoved(name string) {
	c.notifyCNIInterfaceRemovedFor(name, interfaceWatchTarget{})
}

func (c *Controller) notifyCNIInterfaceRemovedFor(name string, target interfaceWatchTarget) {
	c.notifyCNIInterfaceWatchers(name, target, false)
}

// Delayed cache callbacks can refer to an interface UUID that has already been
// replaced by another interface with the same deterministic name. Only
// propagate a removal when the current cache does not hold that exact instance.
func (c *Controller) notifyCNIInterfaceRemovedIfCurrent(name string, target interfaceWatchTarget) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	interfaces, err := c.cniInterfaceRows(ctx, name)
	if err != nil {
		klog.Errorf("failed to validate removal of OVS interface %s: %v", name, err)
		c.scheduleCNIInterfaceReconcile()
		return
	}
	for i := range interfaces {
		if interfaceTargetMatches(target, &interfaces[i]) && cniInterfaceInstalled(&interfaces[i]) {
			return
		}
	}
	c.notifyCNIInterfaceRemovedFor(name, target)
}

func interfaceWatchTargetFor(iface *vswitch.Interface) interfaceWatchTarget {
	return interfaceWatchTarget{containerID: cniInterfaceContainerID(iface), interfaceUUID: iface.UUID}
}

func interfaceTargetMatches(target interfaceWatchTarget, iface *vswitch.Interface) bool {
	if iface == nil {
		return false
	}
	if target.interfaceUUID != "" {
		return iface.UUID == target.interfaceUUID
	}
	if target.containerID != "" {
		return cniInterfaceContainerID(iface) == target.containerID
	}
	return true
}

func interfaceWatchTargetsMatch(expected, actual interfaceWatchTarget) bool {
	if expected.interfaceUUID != "" {
		return expected.interfaceUUID == actual.interfaceUUID
	}
	if expected.containerID != "" {
		return expected.containerID == actual.containerID
	}
	return true
}

func (c *Controller) notifyCNIInterfaceWatchers(name string, target interfaceWatchTarget, installed bool) {
	c.interfaceWatchMutex.Lock()
	c.interfaceWatchGeneration++
	stateWatchers := c.interfaceStateWatchers[name]
	if installed {
		for ch, watch := range stateWatchers {
			if !interfaceWatchTargetsMatch(watch.target, target) {
				continue
			}
			ch <- true
			close(ch)
			delete(stateWatchers, ch)
		}
		if len(stateWatchers) == 0 {
			delete(c.interfaceStateWatchers, name)
		}
	} else {
		for ch, watch := range stateWatchers {
			if !watch.present || !interfaceWatchTargetsMatch(watch.target, target) {
				continue
			}
			ch <- false
			close(ch)
			delete(stateWatchers, ch)
		}
		if len(stateWatchers) == 0 {
			delete(c.interfaceStateWatchers, name)
		}
	}
	if installed {
		watchers := c.interfaceInstallWatchers[name]
		for ch, watcherTarget := range watchers {
			if !interfaceWatchTargetsMatch(watcherTarget, target) {
				continue
			}
			close(ch)
			delete(watchers, ch)
		}
		if len(watchers) == 0 {
			delete(c.interfaceInstallWatchers, name)
		}
	} else {
		for _, watchersByInterface := range []map[string]map[chan struct{}]interfaceWatchTarget{
			c.interfaceInstallWatchers,
			c.interfaceRemoveWatchers,
		} {
			watchers := watchersByInterface[name]
			for ch, watcherTarget := range watchers {
				if !interfaceWatchTargetsMatch(watcherTarget, target) {
					continue
				}
				close(ch)
				delete(watchers, ch)
			}
			if len(watchers) == 0 {
				delete(watchersByInterface, name)
			}
		}
	}
	c.interfaceWatchMutex.Unlock()
}

type vswitchCacheProvider interface {
	Cache() table.Cache
}

// monitorCNIInterfaces reuses the daemon's OVSDB monitor cache and fans state
// changes out to short-lived CNI watchers instead of polling per CNI ADD.
func (c *Controller) monitorCNIInterfaces() {
	provider, ok := c.vswitchTables.(vswitchCacheProvider)
	if !ok {
		return
	}
	cache := provider.Cache()
	if cache == nil {
		return
	}
	cache.AddEventHandler(&table.EventHandlerFuncs{
		AddFunc: func(_ string, row model.Model) {
			if iface, ok := row.(*vswitch.Interface); ok {
				target := interfaceWatchTargetFor(iface)
				if cniInterfaceInstalled(iface) {
					c.notifyCNIInterfaceInstalledIfCurrent(iface.Name, target)
				} else {
					c.markCNIInterfacePresent(iface.Name, target)
				}
			}
			c.scheduleCNIInterfaceReconcile()
		},
		UpdateFunc: func(_ string, oldModel, newModel model.Model) {
			if iface, ok := newModel.(*vswitch.Interface); ok {
				target := interfaceWatchTargetFor(iface)
				if cniInterfaceInstalled(iface) {
					c.notifyCNIInterfaceInstalledIfCurrent(iface.Name, target)
				} else if oldIface, ok := oldModel.(*vswitch.Interface); ok && cniInterfaceInstalled(oldIface) {
					c.notifyCNIInterfaceRemovedIfCurrent(iface.Name, target)
				} else {
					c.markCNIInterfacePresent(iface.Name, target)
				}
			}
		},
		DeleteFunc: func(_ string, row model.Model) {
			if iface, ok := row.(*vswitch.Interface); ok {
				c.notifyCNIInterfaceRemovedIfCurrent(iface.Name, interfaceWatchTargetFor(iface))
			}
		},
	})
}

func (c *Controller) markCNIInterfacePresent(name string, target interfaceWatchTarget) {
	c.interfaceWatchMutex.Lock()
	c.interfaceWatchGeneration++
	for _, watch := range c.interfaceStateWatchers[name] {
		if !interfaceWatchTargetsMatch(watch.target, target) {
			continue
		}
		watch.version++
		watch.present = true
	}
	c.interfaceWatchMutex.Unlock()
}

const cniInterfaceReconcileDelay = 250 * time.Millisecond

// Reconnects purge and repopulate the cache without delete events. Coalesce the
// resulting add burst, then compare the repopulated cache once with all active
// watchers instead of scanning the table for every add and every watcher.
func (c *Controller) scheduleCNIInterfaceReconcile() {
	if !c.interfaceReconcileDue.CompareAndSwap(false, true) {
		return
	}

	time.AfterFunc(cniInterfaceReconcileDelay, func() {
		c.interfaceReconcileDue.Store(false)
		c.reconcileCNIInterfaceWatchers()
	})
}

func (c *Controller) reconcileCNIInterfaceWatchers() {
	type removeWatcherSnapshot struct {
		name   string
		target interfaceWatchTarget
		ch     chan struct{}
	}
	type stateWatcherSnapshot struct {
		name    string
		ch      chan bool
		watch   *interfaceStateWatch
		version uint64
	}

	c.interfaceWatchMutex.Lock()
	removeSnapshots := make([]removeWatcherSnapshot, 0)
	for name, watchers := range c.interfaceRemoveWatchers {
		for ch, target := range watchers {
			removeSnapshots = append(removeSnapshots, removeWatcherSnapshot{name: name, target: target, ch: ch})
		}
	}
	stateSnapshots := make([]stateWatcherSnapshot, 0)
	for name, watchers := range c.interfaceStateWatchers {
		for ch, watch := range watchers {
			stateSnapshots = append(stateSnapshots, stateWatcherSnapshot{name: name, ch: ch, watch: watch, version: watch.version})
		}
	}
	c.interfaceWatchMutex.Unlock()
	if len(removeSnapshots) == 0 && len(stateSnapshots) == 0 {
		return
	}
	if c.vswitchTables == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var interfaces []vswitch.Interface
	if err := c.vswitchTables.Table(&vswitch.Interface{}).Filter(ctx, func(*vswitch.Interface) bool { return true }, &interfaces); err != nil {
		klog.Errorf("failed to reconcile OVS interface watchers: %v", err)
		return
	}
	type interfaceState struct {
		present   bool
		installed bool
	}
	type interfaceKey struct {
		name        string
		containerID string
	}
	byUUID := make(map[string]interfaceState, len(interfaces))
	byContainer := make(map[interfaceKey]interfaceState, len(interfaces))
	byName := make(map[string]interfaceState, len(interfaces))
	for i := range interfaces {
		update := func(state interfaceState) interfaceState {
			state.present = true
			state.installed = state.installed || cniInterfaceInstalled(&interfaces[i])
			return state
		}
		name := interfaces[i].Name
		byName[name] = update(byName[name])
		if interfaces[i].UUID != "" {
			byUUID[interfaces[i].UUID] = update(byUUID[interfaces[i].UUID])
		}
		containerID := cniInterfaceContainerID(&interfaces[i])
		if containerID == "" {
			continue
		}
		key := interfaceKey{name: name, containerID: containerID}
		byContainer[key] = update(byContainer[key])
	}

	c.interfaceWatchMutex.Lock()
	defer c.interfaceWatchMutex.Unlock()
	c.interfaceWatchGeneration++
	for _, snapshot := range removeSnapshots {
		watchers := c.interfaceRemoveWatchers[snapshot.name]
		state := byName[snapshot.name]
		if snapshot.target.interfaceUUID != "" {
			state = byUUID[snapshot.target.interfaceUUID]
		} else if snapshot.target.containerID != "" {
			state = byContainer[interfaceKey{name: snapshot.name, containerID: snapshot.target.containerID}]
		}
		if _, ok := watchers[snapshot.ch]; !ok || state.installed {
			continue
		}
		delete(watchers, snapshot.ch)
		close(snapshot.ch)
		if len(watchers) == 0 {
			delete(c.interfaceRemoveWatchers, snapshot.name)
		}
	}
	for _, snapshot := range stateSnapshots {
		watchers := c.interfaceStateWatchers[snapshot.name]
		watch, ok := watchers[snapshot.ch]
		if !ok || watch != snapshot.watch || watch.version != snapshot.version {
			continue
		}
		state := byName[snapshot.name]
		if watch.target.interfaceUUID != "" {
			state = byUUID[watch.target.interfaceUUID]
		} else if watch.target.containerID != "" {
			state = byContainer[interfaceKey{name: snapshot.name, containerID: watch.target.containerID}]
		}
		if state.present && !state.installed && !watch.present {
			watch.present = true
			watch.version++
		}
		switch {
		case state.installed:
			snapshot.ch <- true
		case !state.present && watch.present:
			snapshot.ch <- false
		default:
			continue
		}
		close(snapshot.ch)
		delete(watchers, snapshot.ch)
		if len(watchers) == 0 {
			delete(c.interfaceStateWatchers, snapshot.name)
		}
	}
}

func (c *Controller) runUpdatePodWorker() {
	for c.processNextUpdatePodWorkItem() {
	}
}

func (c *Controller) processNextUpdatePodWorkItem() bool {
	key, shutdown := c.updatePodQueue.Get()
	if shutdown {
		return false
	}

	err := func(key string) error {
		defer c.updatePodQueue.Done(key)
		if err := c.handleUpdatePod(key); err != nil {
			c.updatePodQueue.AddRateLimited(key)
			return fmt.Errorf("error syncing %q: %w, requeuing", key, err)
		}
		c.updatePodQueue.Forget(key)
		return nil
	}(key)
	if err != nil {
		utilruntime.HandleError(err)
		return true
	}
	return true
}

// isVMLauncherPodAlive checks whether any KubeVirt launcher pod exists for the given VMI name.
// It tries multiple lookup strategies to handle different KubeVirt versions:
//  1. VirtualMachineInstanceIDLabel (vmi.kubevirt.io/id) — unique, available in KubeVirt >= 1.7
//  2. DeprecatedVirtualMachineNameLabel (vm.kubevirt.io/name) — may not be unique when VM hostname is set
//  3. DomainAnnotation (kubevirt.io/domain) — always the real VMI name, handles names > 63 chars
func (c *Controller) isVMLauncherPodAlive(namespace, vmiName, iface string) bool {
	// Try the new unique label first (KubeVirt >= 1.7)
	selector := labels.SelectorFromSet(map[string]string{kubevirtv1.VirtualMachineInstanceIDLabel: vmiName})
	launcherPods, err := c.podsLister.Pods(namespace).List(selector)
	if err != nil {
		klog.Errorf("failed to list launcher pods by %s for vmi %s/%s: %v",
			kubevirtv1.VirtualMachineInstanceIDLabel, namespace, vmiName, err)
		return false
	}
	if len(launcherPods) > 0 {
		klog.V(5).Infof("found %d launcher pod(s) by %s for vmi %s/%s, keeping ovs interface %s",
			len(launcherPods), kubevirtv1.VirtualMachineInstanceIDLabel, namespace, vmiName, iface)
		return true
	}

	// Fall back to the deprecated label for older KubeVirt versions
	selector = labels.SelectorFromSet(map[string]string{kubevirtv1.DeprecatedVirtualMachineNameLabel: vmiName})
	launcherPods, err = c.podsLister.Pods(namespace).List(selector)
	if err != nil {
		klog.Errorf("failed to list launcher pods by %s for vmi %s/%s: %v",
			kubevirtv1.DeprecatedVirtualMachineNameLabel, namespace, vmiName, err)
		return false
	}
	if len(launcherPods) > 0 {
		klog.V(5).Infof("found %d launcher pod(s) by %s for vmi %s/%s, keeping ovs interface %s",
			len(launcherPods), kubevirtv1.DeprecatedVirtualMachineNameLabel, namespace, vmiName, iface)
		return true
	}

	// Final fallback: for VMI names > 63 chars where VirtualMachineInstanceIDLabel is hashed,
	// match by kubevirt.io/domain annotation which always contains the real VMI name.
	// Use the deprecated label as a selector to narrow down to virt-launcher pods only,
	// then match the annotation for the exact VMI name.
	selector = labels.Everything()
	if req, err := labels.NewRequirement(kubevirtv1.DeprecatedVirtualMachineNameLabel, selection.Exists, nil); err == nil {
		selector = selector.Add(*req)
	}
	candidates, err := c.podsLister.Pods(namespace).List(selector)
	if err != nil {
		klog.Errorf("failed to list virt-launcher pods in namespace %s for vmi annotation lookup: %v", namespace, err)
		return false
	}
	for _, p := range candidates {
		if p.Annotations[kubevirtv1.DomainAnnotation] == vmiName {
			klog.V(5).Infof("found launcher pod %s by %s annotation for vmi %s/%s, keeping ovs interface %s",
				p.Name, kubevirtv1.DomainAnnotation, namespace, vmiName, iface)
			return true
		}
	}

	return false
}

func (c *Controller) gcInterfaces() {
	if c.vswitchTables == nil {
		klog.Error("failed to garbage collect OVS interfaces: table provider is not configured")
		return
	}
	var interfaces []vswitch.Interface
	err := c.vswitchTables.Table(&vswitch.Interface{}).Filter(context.Background(), func(iface *vswitch.Interface) bool {
		if iface.LinkState != nil && *iface.LinkState == vswitch.InterfaceLinkStateUp {
			return false
		}
		return iface.ExternalIDs["pod_name"] != "" && iface.ExternalIDs["pod_namespace"] != ""
	}, &interfaces)
	if err != nil {
		klog.Errorf("failed to list interface pod map from OVSDB: %v", err)
		return
	}
	for i := range interfaces {
		iface := &interfaces[i]
		pod := fmt.Sprintf("%s/%s/%s", iface.ExternalIDs["pod_namespace"], iface.ExternalIDs["pod_name"], interfaceErrorText(iface))
		c.gcInterface(iface.Name, pod)
	}
}

func interfaceErrorText(iface *vswitch.Interface) string {
	if iface == nil || iface.Error == nil {
		return ""
	}
	return *iface.Error
}

func (c *Controller) gcInterface(iface, pod string) {
	parts := strings.Split(pod, "/")
	if len(parts) < 3 {
		klog.Errorf("malformed pod string %q for interface %s, expected format 'namespace/name/errText'", pod, iface)
		return
	}

	podNamespace, podName, errText := parts[0], parts[1], parts[2]
	if strings.Contains(errText, "No such device") {
		klog.Infof("pod %s/%s not found, delete ovs interface %s", podNamespace, podName, iface)
		if err := c.cleanVswitchInterface(iface); err != nil {
			klog.Errorf("failed to clean ovs interface %s: %v", iface, err)
		}
		return
	}

	if _, err := c.podsLister.Pods(podNamespace).Get(podName); err != nil {
		if !k8serrors.IsNotFound(err) {
			klog.Errorf("failed to get pod %s/%s: %v", podNamespace, podName, err)
			return
		}

		// Pod not found by name. Check if this might be a KubeVirt VM.
		// For KubeVirt VMs, the pod_name in OVS external_ids is set to the VMI name (not the launcher pod name).
		// Try to find launcher pods using KubeVirt labels/annotations.
		if c.isVMLauncherPodAlive(podNamespace, podName, iface) {
			return
		}

		// No pod on this node and no launcher pod found - safe to delete
		klog.Infof("pod %s/%s not found on this node, delete ovs interface %s", podNamespace, podName, iface)
		if err := c.cleanVswitchInterface(iface); err != nil {
			klog.Errorf("failed to clean ovs interface %s: %v", iface, err)
		}
	}
}

type interfaceCleaner interface {
	CleanInterface(string) error
}

func (c *Controller) cleanVswitchInterface(name string) error {
	if c.vswitchTables == nil {
		return errors.New("vswitch table provider is not configured")
	}
	cleaner, ok := c.vswitchTables.(interfaceCleaner)
	if !ok {
		return errors.New("vswitch table provider does not support interface cleanup")
	}
	return cleaner.CleanInterface(name)
}

func (c *Controller) runUpdateNodeWorker() {
	for c.processNextUpdateNodeWorkItem() {
	}
}

func (c *Controller) processNextUpdateNodeWorkItem() bool {
	key, shutdown := c.updateNodeQueue.Get()
	if shutdown {
		return false
	}

	err := func(key string) error {
		defer c.updateNodeQueue.Done(key)
		if err := c.handleUpdateNode(key); err != nil {
			c.updateNodeQueue.AddRateLimited(key)
			return fmt.Errorf("error syncing node %q: %w, requeuing", key, err)
		}
		c.updateNodeQueue.Forget(key)
		return nil
	}(key)
	if err != nil {
		utilruntime.HandleError(err)
		return true
	}
	return true
}

func (c *Controller) handleUpdateNode(key string) error {
	node, err := c.nodesLister.Get(key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		return err
	}

	klog.Infof("updating node networks for node %s", key)
	return c.reconcileNodeNetworkStage(node, "updateNodeNetworks", func() error {
		return c.config.UpdateNodeNetworks(node)
	})
}

// Run starts controller
func (c *Controller) Run(stopCh <-chan struct{}) {
	defer utilruntime.HandleCrash()
	defer c.addOrUpdateProviderNetworkQueue.ShutDown()
	defer c.deleteProviderNetworkQueue.ShutDown()
	defer c.subnetQueue.ShutDown()
	defer c.serviceQueue.ShutDown()
	defer c.updatePodQueue.ShutDown()
	defer c.updateNodeQueue.ShutDown()
	defer c.closeVswitch()

	go wait.Until(c.gcInterfaces, time.Minute, stopCh)
	go wait.Until(c.reconcileACLSamplingCollectorSet, time.Minute, stopCh)
	if c.config.EnableRecompute {
		go wait.Until(recompute, 10*time.Minute, stopCh)
	}
	go wait.Until(rotateLog, 1*time.Hour, stopCh)

	klog.Info("Started workers")
	go wait.Until(c.loopOvn0Check, 5*time.Second, stopCh)
	go wait.Until(c.loopTunnelCheck, 5*time.Second, stopCh)
	go wait.Until(c.runAddOrUpdateProviderNetworkWorker, time.Second, stopCh)
	go wait.Until(c.runAddOrUpdateServiceWorker, time.Second, stopCh)
	go wait.Until(c.runDeleteProviderNetworkWorker, time.Second, stopCh)
	go wait.Until(c.runSubnetWorker, time.Second, stopCh)
	go wait.Until(c.runUpdatePodWorker, time.Second, stopCh)
	go wait.Until(c.runUpdateNodeWorker, time.Second, stopCh)
	go wait.Until(c.runGateway, 3*time.Second, stopCh)
	go wait.Until(c.loopEncapIPCheck, 3*time.Second, stopCh)
	go wait.Until(c.ovnMetricsUpdate, 3*time.Second, stopCh)
	go wait.Until(func() {
		if err := c.reconcileRouters(nil); err != nil {
			klog.Errorf("failed to reconcile %s routes: %v", util.NodeNic, err)
		}
	}, 3*time.Second, stopCh)

	if c.config.EnableTProxy {
		go c.StartTProxyForwarding()
		go wait.Until(c.runTProxyConfigWorker, 3*time.Second, stopCh)
		// A TCP probe only checks connection establishment. Intercept it only while
		// the Pod port is reachable, so the listener cannot make a closed port appear healthy.
		go wait.Until(c.StartTProxyTCPPortProbe, 1*time.Second, stopCh)
	} else {
		c.cleanTProxyConfig()
	}

	// Start OpenFlow sync loop
	go c.runFlowSync(stopCh)

	// start fdb sync loop
	go c.runFdbSync(stopCh)

	<-stopCh
	klog.Info("Shutting down workers")
}

func recompute() {
	output, err := ovs.Appctl(ovs.OvnController, "inc-engine/recompute")
	if err != nil {
		klog.Errorf("failed to trigger force recompute for %s: %q", ovs.OvnController, output)
	}
}
