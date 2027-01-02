package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	frrv1beta1 "github.com/metallb/frr-k8s/api/v1beta1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metrics "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	wh "sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/admission"
	"github.com/kubeovn/kube-ovn/v2/internal/control"
	"github.com/kubeovn/kube-ovn/v2/internal/datapath"
	"github.com/kubeovn/kube-ovn/v2/internal/db"
	"github.com/kubeovn/kube-ovn/v2/internal/installer"
	"github.com/kubeovn/kube-ovn/v2/internal/node"
	"github.com/kubeovn/kube-ovn/v2/internal/ovn"
	"github.com/kubeovn/kube-ovn/v2/internal/routing"
	"github.com/kubeovn/kube-ovn/v2/internal/wire"
)

const (
	roleController      = "controller"
	roleAdmission       = "admission"
	roleAgent           = "agent"
	roleDatapath        = "datapath"
	roleInstaller       = "installer"
	rolePrepareDatapath = "prepare-datapath"
	roleInitSwitch      = "init-switch"

	probeReady   = "ready"
	probeLive    = "live"
	healthPath   = "/healthz"
	mutatePath   = "/mutate"
	validatePath = "/validate"
	loopback     = "127.0.0.1:"

	defaultNamespace           = metav1.NamespaceSystem
	defaultFRRNamespace        = "frr-k8s-system"
	defaultListen              = ":19444"
	defaultTLSDir              = "/etc/fabric/tls"
	defaultStateDir            = "/var/lib/kubeovn/state"
	defaultDBDir               = "/var/lib/kubeovn/db"
	defaultKubeletRoot         = "/var/lib/kubelet"
	defaultCNIBin              = "/opt/cni/bin"
	defaultCNIConf             = "/etc/cni/net.d"
	defaultConflist            = "10-fabric.conflist"
	defaultTemplates           = "/usr/share/fabric/templates"
	defaultWindow              = 256
	defaultHealthPort          = 18081
	defaultAgentHealthPort     = 18082
	defaultInstallerHealthPort = 18083
	defaultDatapathHealthPort  = 18084
	defaultRIBSyncSeconds      = 60
	defaultAuxMin              = 20000
	defaultAuxMax              = 20999

	defaultClientQPS   = 100
	defaultClientBurst = 200
	probeTimeout       = 2 * time.Second
)

func main() {
	ctrl.SetLogger(zap.New())
	if err := run(ctrl.SetupSignalHandler(), os.Args[1:]); err != nil {
		slog.Error("fabric", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New("expected controller, admission, agent, datapath, prepare-datapath, init-switch or installer")
	}
	role, args := args[0], args[1:]
	f := flag.NewFlagSet(role, flag.ContinueOnError)
	var controller control.Controller
	var cfg node.Config
	var ins installer.Config
	var ovs ovn.Client
	var dp datapath.Config
	f.StringVar(&controller.Namespace, "namespace", defaultNamespace, "component namespace")
	f.StringVar(&controller.Backend, "bgp-backend", routing.BackendFRRK8s, "frr-k8s or gobgp")
	f.StringVar(&controller.FRRNamespace, "frr-namespace", defaultFRRNamespace, "FRR-K8s namespace")
	f.StringVar(&controller.Listen, "listen", defaultListen, "HTTPS address")
	f.StringVar(&controller.TLSDir, "tls-dir", defaultTLSDir, "server certificate directory")
	f.IntVar(&controller.PeerPort, "bgp-peer-port", routing.DefaultBGPPort, "default remote TCP port")
	f.BoolVar(&controller.CNP, "cluster-network-policy", false, "enable ClusterNetworkPolicy")
	f.IntVar(&controller.Window, "window", defaultWindow, "initial address window per family")

	qps, burst := defaultClientQPS, defaultClientBurst
	healthPort := defaultHealthPort
	switch role {
	case roleAgent:
		// Inherit controller-runtime limits unless the operator sets both flags.
		qps, burst = 0, 0
		healthPort = defaultAgentHealthPort
	case roleInstaller:
		healthPort = defaultInstallerHealthPort
	case roleDatapath:
		healthPort = defaultDatapathHealthPort
	}
	f.IntVar(&qps, "client-qps", qps, "Kubernetes API requests per second")
	f.IntVar(&burst, "client-burst", burst, "Kubernetes API request burst")
	health := f.Int("health-port", healthPort, "loopback health port")
	bgp := f.Int("bgp-listen-port", routing.DefaultBGPPort, "GoBGP TCP port")
	active := f.Bool("bgp-active-only", false, "initiate BGP connections only")
	interval := f.Int("rib-sync-seconds", defaultRIBSyncSeconds, "BGP resync interval")
	f.StringVar(&cfg.Run, "run", wire.DefaultRunDir, "socket directory")
	f.IntVar(&ovs.AuxMin, "aux-port-min", defaultAuxMin, "first auxiliary UDP port")
	f.IntVar(&ovs.AuxMax, "aux-port-max", defaultAuxMax, "last auxiliary UDP port")
	f.StringVar(&cfg.Data, "data", defaultStateDir, "node state")
	f.StringVar(&cfg.KubeletRoot, "kubelet-root", defaultKubeletRoot, "kubelet root")
	f.StringVar(&cfg.Control, "control", "", "controller host:port")
	f.StringVar(&ins.Bin, "bin", defaultCNIBin, "CNI binaries")
	f.StringVar(&ins.Conf, "conf", defaultCNIConf, "CNI configurations")
	f.StringVar(&ins.Name, "conflist", defaultConflist, "CNI config filename")
	f.StringVar(&dp.Data, "db", defaultDBDir, "OVSDB state")
	f.StringVar(&dp.Templates, "db-templates", defaultTemplates, "empty database templates")
	if err := f.Parse(args); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return errors.New("unexpected positional arguments")
	}
	if controller.Backend != routing.BackendGoBGP && controller.Backend != routing.BackendFRRK8s {
		return errors.New("unknown BGP backend")
	}
	for _, v := range []int{*bgp, *health, controller.PeerPort, ovs.AuxMin, ovs.AuxMax} {
		if v < 1 || v > math.MaxUint16 {
			return fmt.Errorf("invalid port %d", v)
		}
	}
	if ovs.AuxMin > ovs.AuxMax || *interval < 1 || controller.Window < 1 {
		return errors.New("invalid port range, sync interval or window")
	}
	var config *rest.Config
	if role == roleAgent || role == roleController || role == roleAdmission {
		inherit := role == roleAgent && qps == 0 && burst == 0
		if !inherit && (qps < 1 || burst < 1) {
			return errors.New("client-qps and client-burst must both be positive")
		}
		var err error
		config, err = ctrl.GetConfig()
		if err != nil {
			return err
		}
		if !inherit {
			config.QPS, config.Burst = float32(qps), burst
		}
	}
	dp.Run = filepath.Join(cfg.Run, datapath.RunSubdir)
	switch role {
	case rolePrepareDatapath:
		return dp.Prepare()
	case roleInitSwitch:
		return dp.InitSwitch(ctx)
	case roleDatapath:
		if err := dp.Seed(); err != nil {
			return err
		}
		databases := db.New(dp.Run)
		defer databases.Close()
		return serveHealth(ctx, *health, datapathHealth(dp.Run, databases), nil)
	case roleInstaller:
		ins.Run = cfg.Run
		return serveHealth(ctx, *health, nodeHealth(role, cfg.Run), ins.Start)
	case roleAgent:
		cfg.Name = os.Getenv("NODE_NAME")
		cfg.Backend = controller.Backend
		cfg.PeerPort = controller.PeerPort
		ovs.DB = db.New(dp.Run)
		defer ovs.DB.Close()
		cfg.OVS = ovs
		if cfg.Backend == routing.BackendGoBGP {
			cfg.BGP = routing.NewAgent(uint16(*bgp), *active, time.Duration(*interval)*time.Second)
			if err := cfg.BGP.SetStateDir(cfg.Data); err != nil {
				return err
			}
		}
		k, err := kubernetes.NewForConfig(config)
		if err != nil {
			return err
		}
		return serveHealth(ctx, *health, nodeHealth(role, cfg.Run), func(ctx context.Context) error { return cfg.Start(ctx, k) })
	case roleController, roleAdmission:
		return serve(ctx, role, &controller, config, *health)
	default:
		return fmt.Errorf("unknown component %q", role)
	}
}

func serve(ctx context.Context, role string, c *control.Controller, config *rest.Config, health int) error {
	s := runtime.NewScheme()
	if err := scheme.AddToScheme(s); err != nil {
		return err
	}
	if err := api.AddToScheme(s); err != nil {
		return err
	}
	if err := frrv1beta1.AddToScheme(s); err != nil {
		return err
	}
	var err error
	c.Client, err = client.New(config, client.Options{Scheme: s})
	if err != nil {
		return err
	}
	if role == roleAdmission {
		host, p, err := net.SplitHostPort(c.Listen)
		if err != nil {
			return err
		}
		port, err := strconv.Atoi(p)
		if err != nil || port < 1 || port > math.MaxUint16 {
			return errors.New("invalid admission port")
		}
		server := webhook.NewServer(webhook.Options{Host: host, Port: port, CertDir: c.TLSDir})
		for _, path := range []string{mutatePath, validatePath} {
			server.Register(path, &wh.Webhook{Handler: admission.Handler{
				Reader:     c.Client,
				Writer:     c.Client,
				Mutate:     path == mutatePath,
				Controller: control.ServiceAccountPrefix + c.Namespace + ":" + control.ControllerIdentity,
				Backend:    c.Backend,
			}})
		}
		server.Register(healthPath, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
		return server.Start(ctx)
	}
	mgr, err := ctrl.NewManager(config, ctrl.Options{
		Scheme:                  s,
		LeaderElection:          true,
		LeaderElectionID:        control.ControllerIdentity + "." + api.GroupName,
		LeaderElectionNamespace: c.Namespace,
		Metrics:                 metrics.Options{BindAddress: "0"},
		HealthProbeBindAddress:  loopback + strconv.Itoa(health),
	})
	if err != nil {
		return err
	}
	if err = c.Setup(mgr); err != nil {
		return err
	}
	if err = mgr.AddHealthzCheck(probeLive, healthz.Ping); err != nil {
		return err
	}
	if err = mgr.AddReadyzCheck(probeReady, healthz.Ping); err != nil {
		return err
	}
	return mgr.Start(ctx)
}
