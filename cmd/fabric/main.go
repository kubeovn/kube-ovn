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
	if role == "probe" {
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
	f.StringVar(&controller.Namespace, "namespace", "kube-system", "component namespace")
	f.StringVar(&controller.Backend, "bgp-backend", "frr-k8s", "frr-k8s or gobgp")
	f.StringVar(&controller.FRRNamespace, "frr-namespace", "frr-k8s-system", "FRR-K8s namespace")
	f.StringVar(&controller.Listen, "listen", ":19444", "HTTPS address")
	f.StringVar(&controller.TLSDir, "tls-dir", "/etc/fabric/tls", "server certificate directory")
	f.IntVar(&controller.PeerPort, "bgp-peer-port", 179, "default remote TCP port")
	f.BoolVar(&controller.CNP, "cluster-network-policy", false, "enable ClusterNetworkPolicy")
	f.IntVar(&controller.Window, "window", 256, "initial address window per family")
	port := f.Int("port", 0, "probe target")
	health := f.Int("health-port", 18081, "controller health port")
	bgp := f.Int("bgp-listen-port", 179, "GoBGP TCP port")
	active := f.Bool("bgp-active-only", false, "initiate BGP connections only")
	interval := f.Int("rib-sync-seconds", 60, "BGP resync interval")
	f.StringVar(&cfg.Run, "run", "/run/kubeovn", "socket directory")
	f.IntVar(&ovs.AuxMin, "aux-port-min", 20000, "first auxiliary UDP port")
	f.IntVar(&ovs.AuxMax, "aux-port-max", 20999, "last auxiliary UDP port")
	f.StringVar(&cfg.Data, "data", "/var/lib/kubeovn/state", "node state")
	f.StringVar(&cfg.KubeletRoot, "kubelet-root", "/var/lib/kubelet", "kubelet root")
	f.StringVar(&cfg.Control, "control", "", "controller host:port")
	f.StringVar(&ins.Bin, "bin", "/opt/cni/bin", "CNI binaries")
	f.StringVar(&ins.Conf, "conf", "/etc/cni/net.d", "CNI configurations")
	f.StringVar(&ins.Name, "conflist", "10-fabric.conflist", "CNI config filename")
	f.StringVar(&dp.Data, "db", "/var/lib/kubeovn/db", "OVSDB state")
	f.StringVar(&dp.OVSSchemaDir, "ovs-schema-dir", "/usr/share/openvswitch", "OVS schema directory")
	f.StringVar(&dp.OVNSchemaDir, "ovn-schema-dir", "/usr/share/ovn", "OVN schema directory")
	if err := f.Parse(args); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return errors.New("unexpected positional arguments")
	}
	if controller.Backend != "gobgp" && controller.Backend != "frr-k8s" {
		return errors.New("unknown BGP backend")
	}
	for _, v := range []int{*bgp, *health, controller.PeerPort, ovs.AuxMin, ovs.AuxMax} {
		if v < 1 || v > 65535 {
			return fmt.Errorf("invalid port %d", v)
		}
	}
	if ovs.AuxMin > ovs.AuxMax || *interval < 1 || controller.Window < 1 {
		return errors.New("invalid port range, sync interval or window")
	}
	dp.Run = filepath.Join(cfg.Run, "ovs")
	switch role {
	case "prepare-datapath":
		return dp.Prepare()
	case "init-switch":
		return dp.InitSwitch(ctx)
	case "ovsdb":
		// Allow the switch and the agent to connect through the shared group.
		unix.Umask(0o007)
		return dp.Start(ctx)
	case "installer":
		ins.Run = cfg.Run
		return ins.Start(ctx)
	case "probe":
		return probe(ctx, target, kind, *port, cfg.Run, controller.TLSDir)
	case "agent":
		cfg.Name = os.Getenv("NODE_NAME")
		cfg.Backend = controller.Backend
		cfg.PeerPort = controller.PeerPort
		ovs.DB = db.New(dp.Run)
		defer ovs.DB.Close()
		cfg.OVS = ovs
		if cfg.Backend == "gobgp" {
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
	case "controller", "admission":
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
	config.QPS, config.Burst = 100, 200
	c.Client, err = client.New(config, client.Options{Scheme: s})
	if err != nil {
		return err
	}
	if role == "admission" {
		host, p, err := net.SplitHostPort(c.Listen)
		if err != nil {
			return err
		}
		port, err := strconv.Atoi(p)
		if err != nil || port < 1 || port > 65535 {
			return errors.New("invalid admission port")
		}
		server := webhook.NewServer(webhook.Options{Host: host, Port: port, CertDir: c.TLSDir})
		for _, path := range []string{"/mutate", "/validate"} {
			server.Register(path, &wh.Webhook{Handler: admission.Handler{Reader: c.Client, Writer: c.Client, Mutate: path == "/mutate", Controller: "system:serviceaccount:" + c.Namespace + ":fabric-controller", Backend: c.Backend}})
		}
		server.Register("/healthz", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) }))
		return server.Start(ctx)
	}
	mgr, err := ctrl.NewManager(config, ctrl.Options{Scheme: s, LeaderElection: true, LeaderElectionID: "fabric-controller.kubeovn.io", LeaderElectionNamespace: c.Namespace, Metrics: metrics.Options{BindAddress: "0"}, HealthProbeBindAddress: "127.0.0.1:" + strconv.Itoa(health)})
	if err != nil {
		return err
	}
	if err = c.Setup(mgr); err != nil {
		return err
	}
	if err = mgr.AddHealthzCheck("live", healthz.Ping); err != nil {
		return err
	}
	if err = mgr.AddReadyzCheck("ready", healthz.Ping); err != nil {
		return err
	}
	return mgr.Start(ctx)
}

func probe(ctx context.Context, target, kind string, port int, run, tlsDir string) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	switch target {
	case "agent", "installer":
		cmd := "PING"
		if kind == "ready" {
			cmd = "STATUS"
			if target == "installer" {
				if _, err := os.Stat(filepath.Join(run, "installed")); err != nil {
					return err
				}
			}
		}
		_, err := wire.Call(filepath.Join(run, "cni.sock"), wire.Request{Command: cmd})
		return err
	case "datapath":
		return datapath.Probe(ctx, filepath.Join(run, "ovs"), kind == "ready")
	case "controller", "admission":
		url := "http://127.0.0.1:" + strconv.Itoa(port) + "/healthz"
		hc := http.Client{}
		if target == "admission" {
			data, err := os.ReadFile(filepath.Join(tlsDir, "tls.crt"))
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
			url = "https://127.0.0.1:" + strconv.Itoa(port) + "/healthz"
		} else if kind == "ready" {
			url = "http://127.0.0.1:" + strconv.Itoa(port) + "/readyz"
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
		if resp.StatusCode != 200 {
			return errors.New(resp.Status)
		}
		return nil
	}
	return errors.New("unknown probe target")
}
