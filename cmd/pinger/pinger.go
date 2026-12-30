package pinger

import (
	_ "net/http/pprof" // #nosec
	"os"
	"strconv"

	"k8s.io/klog/v2"
	libcap "kernel.org/pub/linux/libs/security/libcap/cap"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/manager/signals"

	"github.com/kubeovn/kube-ovn/pkg/metrics"
	"github.com/kubeovn/kube-ovn/pkg/pinger"
	"github.com/kubeovn/kube-ovn/pkg/util"
	"github.com/kubeovn/kube-ovn/versions"
)

func CmdMain() {
	defer klog.Flush()
	klog.Info(versions.String())

	currentCaps := libcap.GetProc()
	klog.Infof("current capabilities: %s", currentCaps.String())

	config, err := pinger.ParseFlags()
	if err != nil {
		util.LogFatalAndExit(err, "failed to parse config")
	}

	perm, err := strconv.ParseUint(config.LogPerm, 8, 32)
	if err != nil {
		util.LogFatalAndExit(err, "failed to parse log-perm")
	}
	util.InitLogFilePerm("kube-ovn-pinger", os.FileMode(perm))

	ctrl.SetLogger(klog.NewKlogr())
	ctx := signals.SetupSignalHandler()
	if config.Mode == "server" {
		if config.EnableMetrics {
			go func() {
				pinger.InitPingerMetrics()
				metrics.InitKlogMetrics()
				if err := metrics.Run(ctx, nil, util.JoinHostPort("0.0.0.0", config.Port), false, false, "", "", nil, nil); err != nil {
					util.LogFatalAndExit(err, "failed to run metrics server")
				}
				<-ctx.Done()
			}()
		}

		if config.EnableVerboseConnCheck {
			addr := util.JoinHostPort("0.0.0.0", config.UDPConnCheckPort)
			if err = util.UDPConnectivityListen(addr); err != nil {
				util.LogFatalAndExit(err, "failed to start UDP listen on addr %s", addr)
			}

			addr = util.JoinHostPort("0.0.0.0", config.TCPConnCheckPort)
			if err = util.TCPConnectivityListen(addr); err != nil {
				util.LogFatalAndExit(err, "failed to start TCP listen on addr %s", addr)
			}
		}
	}
	pinger.StartPinger(config, ctx.Done())
}
