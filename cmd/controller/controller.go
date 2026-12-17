package main

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strconv"

	v1 "k8s.io/api/authorization/v1"
	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
	"k8s.io/client-go/tools/record"
	"k8s.io/klog/v2"
	libcap "kernel.org/pub/linux/libs/security/libcap/cap"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/manager/signals"

	"github.com/kubeovn/kube-ovn/pkg/apis/kubeovn"
	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/controller"
	controllerruntime "github.com/kubeovn/kube-ovn/pkg/controller/runtime"
	"github.com/kubeovn/kube-ovn/pkg/metrics"
	"github.com/kubeovn/kube-ovn/pkg/util"
	"github.com/kubeovn/kube-ovn/versions"
)

const ovnLeaderResource = "kube-ovn-controller"

func CmdMain() {
	defer klog.Flush()

	klog.Info(versions.String())

	currentCaps := libcap.GetProc()
	klog.Infof("current capabilities: %s", currentCaps.String())

	config, err := controller.ParseFlags()
	if err != nil {
		util.LogFatalAndExit(err, "failed to parse config")
	}

	perm, err := strconv.ParseUint(config.LogPerm, 8, 32)
	if err != nil {
		util.LogFatalAndExit(err, "failed to parse log-perm")
	}
	util.InitLogFilePerm("kube-ovn-controller", os.FileMode(perm))

	if err := checkPermission(config); err != nil {
		util.LogFatalAndExit(err, "failed to check permission")
	}
	utilruntime.Must(kubeovnv1.AddToScheme(scheme.Scheme))

	ctrl.SetLogger(klog.NewKlogr())
	ctx := signals.SetupSignalHandler()
	if err := controller.MarkIPsecSignerCompatibility(ctx, config); err != nil {
		util.LogFatalAndExit(err, "failed to acknowledge IPsec signer compatibility")
	}
	go func() {
		metricsAddrs := util.GetDefaultListenAddr()
		servePprofInMetricsServer := config.EnableMetrics && slices.Contains(metricsAddrs, "0.0.0.0")
		metrics.StartPprofServerIfNeeded(ctx, config.EnablePprof, servePprofInMetricsServer, "127.0.0.1", int(config.PprofPort))
		metrics.StartMetricsOrHealthServer(ctx, config.EnableMetrics, metricsAddrs, int(config.PprofPort), config.KubeRestConfig, config.SecureServing, servePprofInMetricsServer, config.TLSMinVersion, config.TLSMaxVersion, config.TLSCipherSuites, config.TLSCurvePreferences)

		<-ctx.Done()
	}()

	recorder := record.NewBroadcaster().NewRecorder(scheme.Scheme, apiv1.EventSource{
		Component: ovnLeaderResource,
		Host:      os.Getenv(util.EnvNodeName),
	})
	rl, err := resourcelock.NewFromKubeconfig(resourcelock.LeasesResourceLock,
		config.PodNamespace,
		ovnLeaderResource,
		resourcelock.ResourceLockConfig{
			Identity:      config.PodName,
			EventRecorder: recorder,
		},
		config.KubeRestConfig,
		config.LeaderElection.RenewDeadline)
	if err != nil {
		klog.Fatalf("error creating lock: %v", err)
	}

	leaderelection.RunOrDie(ctx, leaderelection.LeaderElectionConfig{
		Lock:          rl,
		LeaseDuration: config.LeaderElection.LeaseDuration,
		RenewDeadline: config.LeaderElection.RenewDeadline,
		RetryPeriod:   config.LeaderElection.RetryPeriod,
		Callbacks: leaderelection.LeaderCallbacks{
			OnStartedLeading: func(ctx context.Context) {
				if config.ControllerRuntimeMode == controller.ControllerRuntimeModeSubnetWriter {
					controller.RunWithRuntime(ctx, config, func(ctx context.Context, backend *controller.Controller) error {
						return controllerruntime.RunWithSubnetWriter(ctx, config, backend)
					})
					return
				}
				if config.ControllerRuntimeMode == controller.ControllerRuntimeModeSubnetStatus {
					controller.RunWithRuntime(ctx, config, func(ctx context.Context, backend *controller.Controller) error {
						return controllerruntime.RunWithSubnetStatus(ctx, config, backend)
					})
					return
				}
				if config.ControllerRuntimeMode == controller.ControllerRuntimeModeIPPool {
					controller.RunWithRuntime(ctx, config, func(ctx context.Context, backend *controller.Controller) error {
						return controllerruntime.RunWithIPPool(ctx, config, backend)
					})
					return
				}
				if config.ControllerRuntimeMode == controller.ControllerRuntimeModeManager ||
					config.ControllerRuntimeMode == controller.ControllerRuntimeModeVlan {
					// The legacy controller still owns every resource that has not
					// migrated. The runtime manager is layered on top of it while the
					// outer leader lease remains the single ownership boundary.
					go controller.Run(ctx, config)
					if err := controllerruntime.Run(ctx, config); err != nil {
						util.LogFatalAndExit(err, "controller-runtime manager failed")
					}
					return
				}
				controller.Run(ctx, config)
			},
			OnStoppedLeading: func() {
				select {
				case <-ctx.Done():
					klog.InfoS("Requested to terminate, exiting")
					os.Exit(0)
				default:
					klog.ErrorS(nil, "leaderelection lost")
					klog.FlushAndExit(klog.ExitFlushTimeout, 1)
				}
			},
		},
		WatchDog:        nil,
		ReleaseOnCancel: true,
		Name:            ovnLeaderResource,
	})
}

func checkPermission(config *controller.Configuration) error {
	resources := []string{"vpcs", "subnets", "ips", "vlans", "vpc-nat-gateways"}
	for _, res := range resources {
		req := &v1.SelfSubjectAccessReview{
			Spec: v1.SelfSubjectAccessReviewSpec{
				ResourceAttributes: &v1.ResourceAttributes{
					Verb:     "watch",
					Group:    kubeovn.GroupName,
					Resource: res,
				},
			},
		}
		resp, err := config.KubeClient.AuthorizationV1().SelfSubjectAccessReviews().Create(context.Background(), req, metav1.CreateOptions{})
		if err != nil {
			klog.Errorf("failed to get permission for resource %s, %v", res, err)
			return err
		}
		if !resp.Status.Allowed {
			return fmt.Errorf("no permission to watch resource %s, %s", res, resp.Status.Reason)
		}
	}
	return nil
}
