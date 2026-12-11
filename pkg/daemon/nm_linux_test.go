package daemon

import (
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	godbus "github.com/godbus/dbus/v5"
	"github.com/kubeovn/gonetworkmanager/v3"
	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"

	"github.com/kubeovn/kube-ovn/pkg/nmhelper"
)

// With the switch off, cni-server must not touch NetworkManager: no D-Bus
// connection, and no netlink lookup (it would fail for missing0).
func TestNetworkManagerSyncerDisabled(t *testing.T) {
	connections := systemBus(t)
	syncer := newNetworkManagerSyncer(false)
	syncer.Run(func(string, string, bool) (int, error) {
		t.Error("the disabled syncer must not handle NetworkManager events")
		return 0, nil
	})
	require.NoError(t, syncer.AddDevice("missing0", "br-missing0"))
	require.NoError(t, syncer.SetManaged("missing0", false))
	syncer.RemoveDevice("missing0")
	require.Zero(t, connections.Load())

	// The switch on connects, so the check above can see a connection.
	newNetworkManagerSyncer(true).Run(func(string, string, bool) (int, error) { return 0, nil })
	require.Eventually(t, func() bool { return connections.Load() == 1 }, 5*time.Second, 10*time.Millisecond)
}

// With the switch on, SetManaged must fail while cni-server cannot reach
// NetworkManager, so that ProviderNetwork setup does not go ahead without the
// helper's write, and must connect again on the next call, because
// NetworkManager may start after cni-server.
func TestNetworkManagerSyncerRetriesConnection(t *testing.T) {
	t.Setenv("DBUS_SYSTEM_BUS_ADDRESS", "unix:path="+filepath.Join(t.TempDir(), "missing.sock"))
	syncer := newNetworkManagerSyncer(true)
	syncer.Run(func(string, string, bool) (int, error) { return 0, nil })
	err := syncer.SetManaged("eth0", false)
	require.ErrorIs(t, err, errNetworkManagerUnavailable)
	require.ErrorContains(t, err, "cannot use NetworkManager on this node: failed to connect to system bus: ")
	require.ErrorContains(t, err, "; start NetworkManager or disable the helper")

	connections := systemBus(t)
	for i := int32(1); i <= 2; i++ {
		require.ErrorIs(t, syncer.SetManaged("eth0", false), errNetworkManagerUnavailable)
		require.Eventually(t, func() bool { return connections.Load() == i }, 5*time.Second, 10*time.Millisecond)
	}
}

// signalOnlyManager is a NetworkManager client that only has signals.
type signalOnlyManager struct {
	gonetworkmanager.NetworkManager
	signals     chan *godbus.Signal
	unsubscribe atomic.Int32
}

func (m *signalOnlyManager) Subscribe() <-chan *godbus.Signal { return m.signals }
func (m *signalOnlyManager) Unsubscribe()                     { m.unsubscribe.Add(1) }

// When the system bus drops, godbus closes the signal channels. The watch must
// then stop instead of dereferencing the nil event, forget the dead connection,
// and connect again on its own, without waiting for a SetManaged call, so that
// IP configuration changes are watched again once the bus is back.
func TestNetworkManagerWatchStopsWhenSignalChannelCloses(t *testing.T) {
	connections := systemBus(t)
	manager := &signalOnlyManager{signals: make(chan *godbus.Signal)}
	syncer := newNetworkManagerSyncer(true)
	syncer.reconnectMin = time.Millisecond
	syncer.reconnectMax = 5 * time.Millisecond
	t.Cleanup(func() { close(syncer.done) })
	syncer.manager = manager
	syncer.watch(manager)

	close(manager.signals)
	require.Eventually(t, func() bool { return manager.unsubscribe.Load() == 1 }, 5*time.Second, 10*time.Millisecond)

	// The fake bus drops every connection, so the syncer keeps retrying.
	require.Eventually(t, func() bool { return connections.Load() >= 2 }, 5*time.Second, 10*time.Millisecond)
	syncer.connectLock.Lock()
	require.Nil(t, syncer.manager, "the dead connection must be forgotten")
	syncer.connectLock.Unlock()
}

// Once a reconnect attempt works, the syncer keeps that connection and stops
// retrying.
func TestNetworkManagerReconnectStopsOnceConnected(t *testing.T) {
	manager := &signalOnlyManager{signals: make(chan *godbus.Signal)}
	syncer := newNetworkManagerSyncer(true)
	syncer.reconnectMin = time.Millisecond
	syncer.reconnectMax = time.Millisecond
	t.Cleanup(func() { close(syncer.done) })
	// A connection made elsewhere (for example by SetManaged) also counts.
	syncer.manager = manager

	finished := make(chan struct{})
	go func() {
		syncer.reconnect()
		close(finished)
	}()
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("reconnect kept retrying although a connection was up")
	}
}

// Cleanup renames the NIC back while cni-server cannot reach NetworkManager, and
// setup still fails closed.
func TestChangeProviderNicNameWithoutNetworkManager(t *testing.T) {
	const helperEnv = "KUBE_OVN_NM_RENAME_TEST_HELPER"
	if os.Getenv(helperEnv) != "1" {
		// Keep network devices in a disposable network namespace.
		args := []string{"--user", "--map-root-user", "--net"}
		if output, err := exec.Command("unshare", append(args, "true")...).CombinedOutput(); err != nil {
			t.Skipf("user/network namespaces are unavailable: %v: %s", err, output)
		}
		binary, err := os.Executable()
		require.NoError(t, err)
		cmd := exec.Command("unshare", append(args, binary, "-test.run=^TestChangeProviderNicNameWithoutNetworkManager$", "-test.v")...)
		cmd.Env = append(os.Environ(), helperEnv+"=1")
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", output)
		t.Logf("%s", output)
		return
	}

	t.Setenv("DBUS_SYSTEM_BUS_ADDRESS", "unix:path="+filepath.Join(t.TempDir(), "missing.sock"))
	require.NoError(t, netlink.LinkAdd(&netlink.Dummy{Name: "br-test"}))
	controller := &Controller{nmSyncer: newNetworkManagerSyncer(true)}

	_, err := controller.changeProviderNicName("br-test", "eth-test", false)
	require.ErrorIs(t, err, errNetworkManagerUnavailable)
	_, err = netlink.LinkByName("br-test")
	require.NoError(t, err, "setup must not rename the NIC without NetworkManager")

	exchanged, err := controller.changeProviderNicName("br-test", "eth-test", true)
	require.NoError(t, err)
	require.True(t, exchanged)
	_, err = netlink.LinkByName("eth-test")
	require.NoError(t, err)
}

func TestSetUnmanagedThroughHelper(t *testing.T) {
	if uid := os.Geteuid(); uid != 0 && uid != 65534 {
		t.Skip("NetworkManager helper accepts only root or nobody")
	}
	dir, err := os.MkdirTemp("", "nm-helper-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(dir)) })
	socket := filepath.Join(dir, "nm-helper.sock")
	listener, err := net.ListenUnix("unixpacket", &net.UnixAddr{Name: socket, Net: "unixpacket"})
	require.NoError(t, err)
	calls := make(chan string, 2)
	done := make(chan error, 1)
	go func() {
		done <- nmhelper.Serve(listener, func(iface string) error {
			calls <- iface
			if iface == "missing0" {
				return errors.New("no device found")
			}
			return nil
		})
	}()
	t.Cleanup(func() { _ = listener.Close(); require.ErrorIs(t, <-done, net.ErrClosed) })

	require.NoError(t, setUnmanaged(socket, "enp2s0"))
	require.Equal(t, "enp2s0", <-calls)
	err = setUnmanaged(socket, "missing0")
	require.EqualError(t, err, `failed to set missing0 unmanaged: NetworkManager helper replied "no device found"`)
	require.Equal(t, "missing0", <-calls)
}

// The write fails when the helper is unreachable; runs as any UID.
func TestSetUnmanagedHelperUnreachable(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "nm-helper.sock")
	require.ErrorContains(t, setUnmanaged(socket, "enp2s0"), "failed to set enp2s0 unmanaged: dial unixpacket "+socket)
}

// systemBus points DBUS_SYSTEM_BUS_ADDRESS at a socket that counts and closes
// every connection.
func systemBus(t *testing.T) *atomic.Int32 {
	t.Helper()
	dir, err := os.MkdirTemp("", "nm-bus-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(dir)) })
	socket := filepath.Join(dir, "bus.sock")
	listener, err := net.Listen("unix", socket)
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	t.Setenv("DBUS_SYSTEM_BUS_ADDRESS", "unix:path="+socket)
	var connections atomic.Int32
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			connections.Add(1)
			_ = conn.Close()
		}
	}()
	return &connections
}
