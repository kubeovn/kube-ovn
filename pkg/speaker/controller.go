package speaker

import (
	"golang.org/x/exp/collection/set"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	kubeinformers "k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/scheme"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	listerv1 "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	"k8s.io/klog/v2"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	kubeovninformer "github.com/kubeovn/kube-ovn/pkg/client/informers/externalversions"
	kubeovnlister "github.com/kubeovn/kube-ovn/pkg/client/listers/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

const controllerAgentName = "ovn-speaker"

type Controller struct {
	config *Configuration

	podsLister listerv1.PodLister
	podsSynced cache.InformerSynced

	subnetsLister kubeovnlister.SubnetLister
	subnetSynced  cache.InformerSynced

	servicesLister listerv1.ServiceLister
	servicesSynced cache.InformerSynced

	eipLister kubeovnlister.IptablesEIPLister
	eipSynced cache.InformerSynced

	natgatewayLister kubeovnlister.VpcNatGatewayLister
	natgatewaySynced cache.InformerSynced

	informerFactory        kubeinformers.SharedInformerFactory
	podInformerFactory     kubeinformers.SharedInformerFactory
	kubeovnInformerFactory kubeovninformer.SharedInformerFactory
	recorder               record.EventRecorder

	// lastBFDPeerStates caches the most recent BFD session state per peer address.
	// Used by logBFDStatus to suppress repeated logs when state is unchanged.
	lastBFDPeerStates     map[string]string
	lastBFDErrorCounters  bfdErrorCounters
	hasLastBFDStatsSample bool
	lastBFDStatsHasErrors bool

	// lastBGPPeers / lastBFDPeers track the per-peer series exported in the
	// previous metrics collection cycle, keyed by peer address (BGP also keeps
	// the peer ASN needed to delete its label set). They let collectBGPMetrics /
	// collectBFDMetrics delete only the series of peers that disappeared, instead
	// of Reset()-ing every series each cycle, which would expose a brief empty
	// window to a concurrent Prometheus scrape (metric flapping).
	lastBGPPeers map[string]string
	lastBFDPeers set.Set[string]
}

func NewController(config *Configuration) *Controller {
	utilruntime.Must(kubeovnv1.AddToScheme(scheme.Scheme))
	klog.V(4).Info("Creating event broadcaster")
	eventBroadcaster := record.NewBroadcaster()
	eventBroadcaster.StartLogging(klog.Infof)
	eventBroadcaster.StartRecordingToSink(&typedcorev1.EventSinkImpl{Interface: config.KubeClient.CoreV1().Events(corev1.NamespaceAll)})
	recorder := eventBroadcaster.NewRecorder(scheme.Scheme, corev1.EventSource{Component: controllerAgentName})

	informerFactory := kubeinformers.NewSharedInformerFactoryWithOptions(config.KubeClient, 0,
		kubeinformers.WithTransform(util.TrimManagedFields),
		kubeinformers.WithTweakListOptions(func(listOption *metav1.ListOptions) {
			listOption.AllowWatchBookmarks = true
		}))
	podInformerFactory := kubeinformers.NewSharedInformerFactoryWithOptions(config.KubeClient, 0,
		kubeinformers.WithTransform(util.TrimManagedFields),
		kubeinformers.WithTweakListOptions(func(listOption *metav1.ListOptions) {
			listOption.FieldSelector = "spec.hostNetwork=false"
			listOption.AllowWatchBookmarks = true
		}))
	kubeovnInformerFactory := kubeovninformer.NewSharedInformerFactoryWithOptions(config.KubeOvnClient, 0,
		kubeovninformer.WithTransform(util.TrimManagedFields),
		kubeovninformer.WithTweakListOptions(func(listOption *metav1.ListOptions) {
			listOption.AllowWatchBookmarks = true
		}))

	podInformer := podInformerFactory.Core().V1().Pods()
	subnetInformer := kubeovnInformerFactory.Kubeovn().V1().Subnets()
	serviceInformer := informerFactory.Core().V1().Services()
	eipInformer := kubeovnInformerFactory.Kubeovn().V1().IptablesEIPs()
	natgatewayInformer := kubeovnInformerFactory.Kubeovn().V1().VpcNatGateways()

	controller := &Controller{
		config: config,

		podsLister:       podInformer.Lister(),
		podsSynced:       podInformer.Informer().HasSynced,
		subnetsLister:    subnetInformer.Lister(),
		subnetSynced:     subnetInformer.Informer().HasSynced,
		servicesLister:   serviceInformer.Lister(),
		servicesSynced:   serviceInformer.Informer().HasSynced,
		eipLister:        eipInformer.Lister(),
		eipSynced:        eipInformer.Informer().HasSynced,
		natgatewayLister: natgatewayInformer.Lister(),
		natgatewaySynced: natgatewayInformer.Informer().HasSynced,

		informerFactory:        informerFactory,
		podInformerFactory:     podInformerFactory,
		kubeovnInformerFactory: kubeovnInformerFactory,
		recorder:               recorder,
	}

	if config.EnableMetrics != nil && *config.EnableMetrics {
		registerSpeakerMetrics()
	}

	return controller
}

func (c *Controller) Run(stopCh <-chan struct{}) {
	defer utilruntime.HandleCrash()
	c.informerFactory.Start(stopCh)
	c.podInformerFactory.Start(stopCh)
	c.kubeovnInformerFactory.Start(stopCh)

	if !cache.WaitForCacheSync(stopCh, c.podsSynced, c.subnetSynced, c.servicesSynced, c.eipSynced) {
		util.LogFatalAndExit(nil, "failed to wait for caches to sync")
		return
	}

	klog.Info("Started workers")
	trigger := make(chan struct{}, 1)
	if c.config.NatGwMode != nil && *c.config.NatGwMode {
		go watchLocalAddresses(stopCh, trigger, netlinkAddrSubscribe)
	}
	go runReconcileLoop(stopCh, trigger, reconcileInterval, c.Reconcile)

	<-stopCh
	klog.Info("Shutting down workers")
}

func (c *Controller) Reconcile() {
	if c.config.NatGwMode != nil && *c.config.NatGwMode {
		err := c.syncEIPRoutes()
		if err != nil {
			klog.Errorf("failed to reconcile EIPs: %s", err.Error())
		}
	} else {
		c.syncSubnetRoutes()
	}

	c.logBFDStatus()

	if c.config.EnableMetrics != nil && *c.config.EnableMetrics {
		c.collectMetrics()
	}
}
