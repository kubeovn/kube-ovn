package cni

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"github.com/kubeovn/kube-ovn/pkg/ovsdb/vswitch"
	"github.com/kubeovn/kube-ovn/pkg/request"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func TestConfigureCustomPodRoutesResolvesNextHop(t *testing.T) {
	for _, tt := range []struct {
		name        string
		onLink      request.Route
		dependent   request.Route
		unreachable error
	}{
		{
			name:        "IPv4",
			onLink:      request.Route{Destination: "198.18.0.0/24"},
			dependent:   request.Route{Destination: "198.19.0.0/24", Gateway: "198.18.0.1"},
			unreachable: unix.ENETUNREACH,
		},
		{
			name:        "IPv6",
			onLink:      request.Route{Destination: "2001:db8:100::/64"},
			dependent:   request.Route{Destination: "2001:db8:200::/64", Gateway: "2001:db8:100::1"},
			unreachable: unix.EHOSTUNREACH,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for _, reversed := range []bool{false, true} {
				routes := []request.Route{tt.onLink, tt.dependent}
				if reversed {
					routes[0], routes[1] = routes[1], routes[0]
				}
				var installed []string
				onLinkInstalled := false
				err := configureCustomPodRoutes(routes, 7, func(route *netlink.Route) error {
					require.Equal(t, 7, route.LinkIndex)
					if route.Gw == nil {
						require.Equal(t, netlink.SCOPE_LINK, route.Scope)
						onLinkInstalled = true
					} else if !onLinkInstalled {
						return fmt.Errorf("replace route: %w", tt.unreachable)
					}
					installed = append(installed, route.Dst.String())
					return nil
				})
				require.NoError(t, err)
				want := []string{tt.onLink.Destination, tt.dependent.Destination}
				if reversed {
					want = append(want, tt.onLink.Destination)
				}
				require.Equal(t, want, installed)
			}
		})
	}
}

func TestConfigureCustomPodRoutesKeepsReplacementOrder(t *testing.T) {
	routes := []request.Route{
		{Destination: "198.19.0.1/24", Gateway: "192.0.2.1"},
		{Destination: "198.19.0.0/24"},
	}
	var scopes []netlink.Scope
	err := configureCustomPodRoutes(routes, 7, func(route *netlink.Route) error {
		require.Equal(t, "198.19.0.0/24", route.Dst.String())
		scopes = append(scopes, route.Scope)
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, []netlink.Scope{netlink.SCOPE_UNIVERSE, netlink.SCOPE_LINK}, scopes)
}

func TestConfigureCustomPodRoutesReturnsUnreachableGateway(t *testing.T) {
	routes := []request.Route{
		{Destination: "198.19.0.0/24", Gateway: "192.0.2.1"},
		{Destination: "198.18.0.0/24"},
	}
	err := configureCustomPodRoutes(routes, 7, func(route *netlink.Route) error {
		require.Equal(t, "192.0.2.1", route.Gw.String())
		return unix.ENETUNREACH
	})
	require.ErrorIs(t, err, unix.ENETUNREACH)
}

func TestGatewayCheckPreservesARPWithIngressDeny(t *testing.T) {
	original := waitGatewayNetworkReady
	t.Cleanup(func() { waitGatewayNetworkReady = original })
	waitGatewayNetworkReady = func(_, _, _ string, preferARP, _ bool, maxRetry int, _ <-chan struct{}) error {
		require.Equal(t, gatewayCheckMaxRetry, maxRetry)
		if !preferARP {
			return errors.New("ingress policy denies ICMP")
		}
		return nil
	}
	require.NoError(t, (executionHandler{}).checkGatewayReady(context.Background(), gatewayCheckModePing, "eth0", "10.16.0.2/16", "10.16.0.1", true))
}

func TestCNIInterfaceMonitorCancelsWhenOVNPortIsRemoved(t *testing.T) {
	removed := make(chan struct{})
	handler := executionHandler{Config: &executionConfig{WatchCNIInterface: func(_ context.Context, name, containerID, interfaceUUID string) error {
		require.Equal(t, "host-eth0", name)
		require.Equal(t, "container", containerID)
		require.Equal(t, "interface", interfaceUUID)
		<-removed
		return request.ErrCNIInterfaceRemoved
	}}}
	ctx, stop := handler.watchCNIInterface(context.Background(), "host-eth0", "container", "interface")
	require.NotNil(t, stop)
	defer stop()
	close(removed)

	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("address conflict detection context was not canceled")
	}
	require.ErrorContains(t, cniWatchFailure(ctx), request.ErrCNIInterfaceRemoved.Error())
}

func TestGatewayCheckDoesNotWaitForRemovedOVNInterface(t *testing.T) {
	original := waitGatewayNetworkReady
	t.Cleanup(func() { waitGatewayNetworkReady = original })

	waitCalled := false
	waitGatewayNetworkReady = func(_, _, _ string, _, _ bool, _ int, _ <-chan struct{}) error {
		waitCalled = true
		return nil
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(errors.New("logical switch port for OVS interface host-eth0 is no longer installed"))
	err := (executionHandler{}).checkGatewayReady(ctx, gatewayCheckModePing, "eth0", "10.16.0.2/16", "10.16.0.1", true)
	require.ErrorContains(t, err, "logical switch port for OVS interface host-eth0 is no longer installed")
	require.False(t, waitCalled)
}

func TestGatewayCheckPropagatesCanceledContext(t *testing.T) {
	original := waitGatewayNetworkReady
	t.Cleanup(func() { waitGatewayNetworkReady = original })

	waitGatewayNetworkReady = func(_, _, _ string, _, _ bool, _ int, done <-chan struct{}) error {
		select {
		case <-done:
			return errors.New("operation canceled")
		default:
			return errors.New("gateway check was called with an open cancellation channel")
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := (executionHandler{}).checkGatewayReady(ctx, gatewayCheckModePing, "eth0", "10.16.0.2/16", "10.16.0.1", true)
	require.ErrorContains(t, err, "operation canceled")
}

func TestGatewayCheckPropagatesCancellationAfterSuccessfulWait(t *testing.T) {
	original := waitGatewayNetworkReady
	t.Cleanup(func() { waitGatewayNetworkReady = original })

	ctx, cancel := context.WithCancelCause(context.Background())
	waitGatewayNetworkReady = func(_, _, _ string, _, _ bool, _ int, _ <-chan struct{}) error {
		cancel(request.ErrCNIInterfaceRemoved)
		return nil
	}

	err := (executionHandler{}).checkGatewayReady(ctx, gatewayCheckModePing, "eth0", "10.16.0.2/16", "10.16.0.1", true)
	require.ErrorIs(t, err, request.ErrCNIInterfaceRemoved)
}

func TestWaitCNIInterfaceInstalledFallsBackWhenWatcherMissing(t *testing.T) {
	called := false
	handler := executionHandler{Config: &executionConfig{}, interfaceLookup: func(_ context.Context, name string) (*vswitch.Interface, error) {
		called = true
		require.Equal(t, "host-eth0", name)
		return &vswitch.Interface{UUID: "interface", Name: name, ExternalIDs: map[string]string{"ovn-installed": "true", "container_id": "container"}}, nil
	}}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	require.NoError(t, handler.waitCNIInterfaceInstalled(ctx, "host-eth0", "container", "interface"))
	require.True(t, called)
}

func TestWaitCNIInterfaceInstalledCancelsBlockedOVSLookup(t *testing.T) {
	started := make(chan struct{})
	handler := executionHandler{Config: &executionConfig{}, interfaceLookup: func(ctx context.Context, _ string) (*vswitch.Interface, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- handler.waitCNIInterfaceInstalled(ctx, "host-eth0", "container", "interface")
	}()

	<-started
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("cancellation did not interrupt the OVS interface lookup")
	}
}

func TestLocalnetWaitPropagatesCancellationIntoOVSLookup(t *testing.T) {
	started := make(chan struct{})
	handler := executionHandler{interfaceLookup: func(ctx context.Context, _ string) (*vswitch.Interface, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	cause := errors.New("localnet Pod removed")
	ctx, cancel := context.WithCancelCause(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- handler.waitForLocalnetPatchPort(ctx, "subnet")
	}()

	<-started
	cancel(cause)
	select {
	case err := <-done:
		require.ErrorIs(t, err, cause)
	case <-time.After(time.Second):
		t.Fatal("cancellation did not interrupt the localnet OVS lookup")
	}
}

func TestWatchCNIInterfaceFallsBackWhenWatcherMissing(t *testing.T) {
	handler := executionHandler{Config: &executionConfig{}, interfaceLookup: func(_ context.Context, name string) (*vswitch.Interface, error) {
		return &vswitch.Interface{Name: name, ExternalIDs: map[string]string{"ovn-installed": "true"}}, nil
	}}

	ctx, stop := handler.watchCNIInterface(context.Background(), "host-eth0", "", "")
	stop()
	require.ErrorIs(t, context.Cause(ctx), context.Canceled)
}

type fakeReleaseVfNetNS struct {
	doErr error
}

func (f *fakeReleaseVfNetNS) Do(func(ns.NetNS) error) error { return f.doErr }
func (f *fakeReleaseVfNetNS) Set() error                    { return nil }
func (f *fakeReleaseVfNetNS) Path() string                  { return "fake" }
func (f *fakeReleaseVfNetNS) Fd() uintptr                   { return 0 }
func (f *fakeReleaseVfNetNS) Close() error                  { return nil }

func TestReleaseVfSkipsMissingPodNetNS(t *testing.T) {
	handler := executionHandler{}
	for _, podNetns := range []string{"", filepath.Join(t.TempDir(), "missing")} {
		t.Run(podNetns, func(t *testing.T) {
			err := handler.releaseVf("pod", "namespace", podNetns, "net1", util.OffloadType, "0000:65:00.1")
			if err != nil {
				t.Fatalf("releaseVf() error = %v", err)
			}
		})
	}
}

func TestReleaseVfKeepsUnexpectedPodNetNSError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "regular-file")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	err := (executionHandler{}).releaseVf("pod", "namespace", path, "net1", util.OffloadType, "0000:65:00.1")
	if err == nil {
		t.Fatal("releaseVf() error = nil, want an error for a non-namespace path")
	}
}

func TestReleaseVfReturnsNetNSOperationError(t *testing.T) {
	originalGetNS := getNetNSForReleaseVf
	originalGetCurrentNS := getCurrentNetNSForReleaseVf
	t.Cleanup(func() {
		getNetNSForReleaseVf = originalGetNS
		getCurrentNetNSForReleaseVf = originalGetCurrentNS
	})

	wantErr := errors.New("netns operation failed")
	podNS := &fakeReleaseVfNetNS{doErr: wantErr}
	hostNS := &fakeReleaseVfNetNS{}
	getNetNSForReleaseVf = func(string) (ns.NetNS, error) { return podNS, nil }
	getCurrentNetNSForReleaseVf = func() (ns.NetNS, error) { return hostNS, nil }

	err := (executionHandler{}).releaseVf("pod", "namespace", "fake", "net1", util.OffloadType, "0000:65:00.1")
	require.ErrorIs(t, err, wantErr)
}
