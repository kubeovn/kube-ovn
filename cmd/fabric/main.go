package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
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
	frrv1beta1 "github.com/metallb/frr-k8s/api/v1beta1"
	"golang.org/x/sys/unix"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metrics "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	wh "sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

const (
	roleController      = "controller"
	roleAdmission       = "admission"
	roleAgent           = "agent"
	roleOVSDB           = "ovsdb"
	roleInstaller       = "installer"
	rolePrepareDatapath = "prepare-datapath"
	roleInitSwitch      = "init-switch"
	roleProbe           = "probe"
	targetDatapath      = "datapath"

	probeReady   = "ready"
	probeLive    = "live"
	healthPath   = "/healthz"
	mutatePath   = "/mutate"
	validatePath = "/validate"
	loopback     = "127.0.0.1:"

	defaultNamespace      = metav1.NamespaceSystem
	defaultFRRNamespace   = "frr-k8s-system"
	defaultListen         = ":19444"
	defaultTLSDir         = "/etc/fabric/tls"
	defaultStateDir       = "/var/lib/kubeovn/state"
	defaultDBDir          = "/var/lib/kubeovn/db"
	defaultKubeletRoot    = "/var/lib/kubelet"
	defaultCNIBin         = "/opt/cni/bin"
	defaultCNIConf        = "/etc/cni/net.d"
	defaultConflist       = "10-fabric.conflist"
	defaultOVSSchemaDir   = "/usr/share/openvswitch"
	defaultOVNSchemaDir   = "/usr/share/ovn"
	defaultWindow         = 256
	defaultHealthPort     = 18081
	defaultRIBSyncSeconds = 60
	defaultAuxMin         = 20000
	defaultAuxMax         = 20999
	ovsdbUmask            = 0o007

	clientQPS    = 100
	clientBurst  = 200
	probeTimeout = 2 * time.Second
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
		return errors.New("expected controller, admission, agent, ovsdb, prepare-datapath, init-switch, installer or probe")
	}
	role, args := args[0], args[1:]
	var target, kind string
	if role == roleProbe {
		if len(args) < 2 {
			return errors.New("expected target and probe type")
		}
		target, kind, args = args[0], args[1], args[2:]
	}
	f := flag.NewFlagSet(role, flag.ContinueOnError)
	var controller control.Controller
	var cfg node.Config
	var ins installer.Config
	var ovs ovn.Client
	var dp datapath.Supervisor
	f.StringVar(&controller.Namespace, "namespace", defaultNamespace, "component namespace")
	f.StringVar(&controller.Backend, "bgp-backend", routing.BackendFRRK8s, "frr-k8s or gobgp")
	f.StringVar(&controller.FRRNamespace, "frr-namespace", defaultFRRNamespace, "FRR-K8s namespace")
	f.StringVar(&controller.Listen, "listen", defaultListen, "HTTPS address")
	f.StringVar(&controller.TLSDir, "tls-dir", defaultTLSDir, "server certificate directory")
	f.IntVar(&controller.PeerPort, "bgp-peer-port", routing.DefaultBGPPort, "default remote TCP port")
	f.BoolVar(&controller.CNP, "cluster-network-policy", false, "enable ClusterNetworkPolicy")
	f.IntVar(&controller.Window, "window", defaultWindow, "initial address window per family")
	port := f.Int("port", 0, "probe target")
	health := f.Int("health-port", defaultHealthPort, "controller health port")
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
	f.StringVar(&dp.OVSSchemaDir, "ovs-schema-dir", defaultOVSSchemaDir, "OVS schema directory")
	f.StringVar(&dp.OVNSchemaDir, "ovn-schema-dir", defaultOVNSchemaDir, "OVN schema directory")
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
	dp.Run = filepath.Join(cfg.Run, datapath.RunSubdir)
	switch role {
	case rolePrepareDatapath:
		return dp.Prepare()
	case roleInitSwitch:
		return dp.InitSwitch(ctx)
	case roleOVSDB:
		// Allow the switch and the agent to connect through the shared group.
		unix.Umask(ovsdbUmask)
		return dp.Start(ctx)
	case roleInstaller:
		ins.Run = cfg.Run
		return ins.Start(ctx)
	case roleProbe:
		return probe(ctx, target, kind, *port, cfg.Run, controller.TLSDir)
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
		config, err := ctrl.GetConfig()
		if err != nil {
			return err
		}
		k, err := kubernetes.NewForConfig(config)
		if err != nil {
			return err
		}
		return cfg.Start(ctx, k)
	case roleController, roleAdmission:
		return serve(ctx, role, &controller, *health)
	default:
		return fmt.Errorf("unknown component %q", role)
	}
}

func serve(ctx context.Context, role string, c *control.Controller, health int) error {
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
	config, err := ctrl.GetConfig()
	if err != nil {
		return err
	}
	config.QPS, config.Burst = clientQPS, clientBurst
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

func probe(ctx context.Context, target, kind string, port int, run, tlsDir string) error {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	switch target {
	case roleAgent, roleInstaller:
		cmd := wire.CommandPing
		if kind == probeReady {
			cmd = wire.CommandStatus
			if target == roleInstaller {
				if _, err := os.Stat(filepath.Join(run, installer.MarkerFile)); err != nil {
					return err
				}
			}
		}
		_, err := wire.Call(filepath.Join(run, wire.SocketName), wire.Request{Command: cmd})
		return err
	case targetDatapath:
		return datapath.Probe(ctx, filepath.Join(run, datapath.RunSubdir), kind == probeReady)
	case roleController, roleAdmission:
		url := "http://" + loopback + strconv.Itoa(port) + healthPath
		hc := http.Client{}
		if target == roleAdmission {
			data, err := os.ReadFile(filepath.Join(tlsDir, core.TLSCertKey))
			if err != nil {
				return err
			}
			block, _ := pem.Decode(data)
			if block == nil {
				return errors.New("invalid certificate")
			}
			// The service certificate names the VIP. Pin its leaf for loopback probes.
			hc.Transport = &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true, VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
				if len(raw) == 0 || !bytes.Equal(raw[0], block.Bytes) {
					return errors.New("wrong probe certificate")
				}
				return nil
			}}}
			url = "https://" + loopback + strconv.Itoa(port) + healthPath
		} else if kind == probeReady {
			url = "http://" + loopback + strconv.Itoa(port) + control.ReadyPath
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return err
		}
		resp, err := hc.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return errors.New(resp.Status)
		}
		return nil
	}
	return errors.New("unknown probe target")
}
