package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"time"

	"github.com/containernetworking/cni/pkg/skel"
	"github.com/containernetworking/cni/pkg/types"
	"github.com/containernetworking/cni/pkg/version"

	cniexec "github.com/kubeovn/kube-ovn/pkg/cni"
	"github.com/kubeovn/kube-ovn/pkg/netconf"
	"github.com/kubeovn/kube-ovn/pkg/request"
	"github.com/kubeovn/kube-ovn/pkg/util"
	"github.com/kubeovn/kube-ovn/versions"
)

const (
	cniDaemonHeartbeatInterval = 2 * time.Second
	cniDaemonHeartbeatTimeout  = time.Second
)

func main() {
	// this ensures that main runs only on main thread (thread group leader).
	// since namespace ops (unshare, setns) are done for a single thread, we
	// must ensure that the goroutine does not jump from OS thread to thread
	runtime.LockOSThread()

	funcs := skel.CNIFuncs{
		Add: cmdAdd,
		Del: cmdDel,
	}
	about := "CNI kube-ovn plugin " + versions.VERSION
	skel.PluginMainFuncs(funcs, version.All, about)
}

func cmdAdd(args *skel.CmdArgs) error {
	netConf, cniVersion, err := loadNetConf(args.StdinData)
	if err != nil {
		return err
	}
	podName, err := parseValueFromArgs("K8S_POD_NAME", args.Args)
	if err != nil {
		return err
	}
	podNamespace, err := parseValueFromArgs("K8S_POD_NAMESPACE", args.Args)
	if err != nil {
		return err
	}
	applyDefaultProvider(netConf, args)
	podUID, _ := parseValueFromArgs("K8S_POD_UID", args.Args)

	if err = sysctlEnableIPv6(args.Netns); err != nil {
		return err
	}

	client := request.NewCniServerClient(netConf.ServerSocket)
	response, err := client.Add(request.CniRequest{
		CniType:                    netConf.Type,
		PodName:                    podName,
		PodNamespace:               podNamespace,
		PodUID:                     podUID,
		ContainerID:                args.ContainerID,
		NetNs:                      args.Netns,
		IfName:                     args.IfName,
		Provider:                   netConf.Provider,
		Routes:                     netConf.Routes,
		DNS:                        netConf.DNS,
		DeviceID:                   netConf.DeviceID,
		VfDriver:                   netConf.VfDriver,
		VhostUserSocketVolumeName:  netConf.VhostUserSocketVolumeName,
		VhostUserSocketName:        netConf.VhostUserSocketName,
		VhostUserSocketConsumption: netConf.VhostUserSocketConsumption,
		PrepareOnly:                true,
	})
	if err != nil {
		return types.NewError(types.ErrTryAgainLater, "RPC failed", err.Error())
	}

	if response.Plan == nil {
		return types.NewError(types.ErrTryAgainLater, "RPC failed", "daemon returned no CNI plan")
	}
	executorConfig := cniexec.ExecutorConfig{
		EnableArpDetectIPConflict: response.Plan.EnableArpDetectIPConflict,
	}
	lifecycleSupported := true
	probeCtx, cancelProbe := context.WithTimeout(context.Background(), cniDaemonHeartbeatTimeout)
	probeErr := client.Health(probeCtx)
	cancelProbe()
	if errors.Is(probeErr, request.ErrLifecycleUnsupported) {
		lifecycleSupported = false
	}

	var executor *cniexec.Executor
	if lifecycleSupported {
		executor = cniexec.NewExecutorWithHooks(executorConfig, cniexec.ExecutorHooks{
			WaitCNIInterfaceInstalled: client.WaitInterfaceInstalledForExecution,
			WatchCNIInterface:         client.WatchInterfaceForExecution,
		})
	} else {
		executor = cniexec.NewExecutor(executorConfig)
	}

	watchCtx := context.Background()
	var cancelWatch context.CancelCauseFunc
	var watchErrCh chan error
	var healthDone chan struct{}
	if lifecycleSupported {
		watchCtx, cancelWatch = context.WithCancelCause(context.Background())
		watchErrCh = make(chan error, 1)
		go func() {
			watchErr := client.WatchPodWithUID(watchCtx, podName, podNamespace, response.Plan.PodUID)
			if watchErr != nil && !errors.Is(watchErr, context.Canceled) {
				cancelWatch(watchErr)
			}
			watchErrCh <- watchErr
		}()
		healthDone = make(chan struct{})
		go func() {
			defer close(healthDone)
			ticker := time.NewTicker(cniDaemonHeartbeatInterval)
			defer ticker.Stop()
			for {
				select {
				case <-watchCtx.Done():
					return
				case <-ticker.C:
				}

				healthCtx, cancelHealth := context.WithTimeout(watchCtx, cniDaemonHeartbeatTimeout)
				healthErr := client.Health(healthCtx)
				cancelHealth()
				if healthErr != nil && !errors.Is(healthErr, context.Canceled) {
					cancelWatch(fmt.Errorf("CNI daemon became unavailable: %w", healthErr))
					return
				}
			}
		}()
	}

	execution, err := executor.AddContext(watchCtx, response.Plan)
	var watchErr error
	if lifecycleSupported {
		cancelWatch(nil)
		watchErr = <-watchErrCh
		<-healthDone
	}
	if err != nil {
		return types.NewError(types.ErrTryAgainLater, "CNI execution failed", err.Error())
	}
	if lifecycleSupported && watchErr != nil && !errors.Is(watchErr, context.Canceled) {
		return types.NewError(types.ErrTryAgainLater, "CNI Pod watch failed", rollbackConfiguredPlan(executor, response.Plan, execution, watchErr).Error())
	}
	if err = client.Commit(request.CniRequest{Plan: response.Plan, Execution: execution}); err != nil {
		return types.NewError(types.ErrTryAgainLater, "CNI commit failed", rollbackConfiguredPlan(executor, response.Plan, execution, err).Error())
	}

	result, err := cniexec.ResultFromPlan(response.Plan, execution)
	if err != nil {
		return err
	}
	return types.PrintResult(&result, cniVersion)
}

func rollbackConfiguredPlan(executor *cniexec.Executor, plan *request.CNIPlan, execution *request.CNIExecutionResult, cause error) error {
	if cleanupErr := executor.Rollback(plan, execution); cleanupErr != nil {
		return fmt.Errorf("%w (rollback CNI plan: %w)", cause, cleanupErr)
	}
	return cause
}

func cmdDel(args *skel.CmdArgs) error {
	netConf, _, err := loadNetConf(args.StdinData)
	if err != nil {
		return err
	}

	client := request.NewCniServerClient(netConf.ServerSocket)
	podName, err := parseValueFromArgs("K8S_POD_NAME", args.Args)
	if err != nil {
		return err
	}
	podNamespace, err := parseValueFromArgs("K8S_POD_NAMESPACE", args.Args)
	if err != nil {
		return err
	}
	applyDefaultProvider(netConf, args)
	podUID, _ := parseValueFromArgs("K8S_POD_UID", args.Args)
	response, err := client.PrepareDelete(request.CniRequest{
		CniType:                    netConf.Type,
		PodName:                    podName,
		PodNamespace:               podNamespace,
		PodUID:                     podUID,
		ContainerID:                args.ContainerID,
		NetNs:                      args.Netns,
		IfName:                     args.IfName,
		Provider:                   netConf.Provider,
		DeviceID:                   netConf.DeviceID,
		VhostUserSocketVolumeName:  netConf.VhostUserSocketVolumeName,
		VhostUserSocketConsumption: netConf.VhostUserSocketConsumption,
		PrepareOnly:                true,
	})
	if err != nil {
		return types.NewError(types.ErrTryAgainLater, "RPC failed", err.Error())
	}
	if response.Plan == nil {
		return types.NewError(types.ErrTryAgainLater, "RPC failed", "daemon returned no CNI delete plan")
	}
	executor := cniexec.NewExecutor(cniexec.ExecutorConfig{EnableArpDetectIPConflict: response.Plan.EnableArpDetectIPConflict})
	if err = executor.Delete(response.Plan); err != nil {
		return types.NewError(types.ErrTryAgainLater, "CNI deletion failed", err.Error())
	}
	if err = client.Commit(request.CniRequest{Plan: response.Plan}); err != nil {
		return types.NewError(types.ErrTryAgainLater, "CNI commit failed", err.Error())
	}
	return nil
}

func applyDefaultProvider(netConf *netconf.NetConf, args *skel.CmdArgs) {
	if netConf.Provider == "" && netConf.Type == util.CniTypeName && args.IfName == "eth0" {
		netConf.Provider = util.OvnProvider
	}
}

func loadNetConf(bytes []byte) (*netconf.NetConf, string, error) {
	n := &netconf.NetConf{}
	if err := json.Unmarshal(bytes, n); err != nil {
		return nil, "", types.NewError(types.ErrDecodingFailure, "failed to load netconf", err.Error())
	}

	if n.Type != util.CniTypeName && n.IPAM != nil {
		n.Provider = n.IPAM.Provider
		n.ServerSocket = n.IPAM.ServerSocket
		n.Routes = n.IPAM.Routes
	}

	if n.ServerSocket == "" {
		return nil, "", types.NewError(types.ErrInvalidNetworkConfig, "Invalid Configuration", fmt.Sprintf("server_socket is required in cni.conf, %+v", n))
	}

	if n.Provider == "" {
		n.Provider = util.OvnProvider
	}

	n.PostLoad()
	return n, n.CNIVersion, nil
}

func parseValueFromArgs(key, argString string) (string, error) {
	if argString == "" {
		return "", types.NewError(types.ErrInvalidNetworkConfig, "Invalid Configuration", "CNI_ARGS is required")
	}
	for arg := range strings.SplitSeq(argString, ";") {
		if value, found := strings.CutPrefix(arg, key+"="); found && len(value) != 0 {
			return value, nil
		}
	}
	return "", types.NewError(types.ErrInvalidNetworkConfig, "Invalid Configuration", key+" is required in CNI_ARGS")
}
