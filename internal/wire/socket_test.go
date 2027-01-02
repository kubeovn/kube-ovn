package wire_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/containernetworking/cni/pkg/types"
	current "github.com/containernetworking/cni/pkg/types/100"
	"golang.org/x/sys/unix"

	"github.com/kubeovn/kube-ovn/v2/internal/wire"
	"github.com/kubeovn/kube-ovn/v2/test"
)

func TestConcurrentCalls(t *testing.T) {
	path := test.Socket(t, func(ctx context.Context, r wire.Request, s *wire.Sandbox) (*current.Result, error) {
		if _, ok := ctx.Deadline(); !ok || s != nil {
			return nil, errors.New("unexpected request context or sandbox")
		}
		if r.Command == "STATUS" {
			return nil, errors.New("node not ready")
		}
		return &current.Result{CNIVersion: "1.1.0", Interfaces: []*current.Interface{{Name: r.IfName}}}, nil
	})
	var clients sync.WaitGroup
	for i := range 12 {
		clients.Go(func() {
			name := fmt.Sprintf("eth%d", i)
			res, err := wire.Call(path, wire.Request{Command: "DEL", IfName: name})
			if err != nil || res == nil || len(res.Interfaces) != 1 || res.Interfaces[0].Name != name {
				t.Errorf("%s reply: %+v, %v", name, res, err)
			}
		})
	}
	clients.Wait()
	if _, err := wire.Call(path, wire.Request{Command: "STATUS"}); err == nil || err.Error() != "node not ready" {
		t.Fatalf("lost server error: %v", err)
	}
	for _, ns := range []string{"/proc/self/ns/mnt", t.TempDir(), path + ".missing"} {
		if _, err := wire.Call(path, wire.Request{Command: "ADD", Netns: ns}); err == nil {
			t.Errorf("accepted %s", ns)
		}
	}
}

func TestProbeCancellation(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	path := test.Socket(t, func(context.Context, wire.Request, *wire.Sandbox) (*current.Result, error) {
		close(started)
		<-release
		return nil, nil
	})
	defer close(release)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := wire.CallContext(ctx, path, wire.Request{Command: wire.CommandPing})
		done <- err
	}()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("probe ended before reaching handler: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("probe never reached handler")
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("canceled probe succeeded")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("probe ignored cancellation")
	}
}

func TestMultiPacketResult(t *testing.T) {
	const count = 4096
	result := &current.Result{CNIVersion: "1.1.0"}
	for i := range count {
		dst := net.IPNet{IP: net.IPv4(10, 1, byte(i>>8), byte(i)), Mask: net.CIDRMask(32, 32)}
		result.Routes = append(result.Routes, &types.Route{Dst: dst, GW: net.IPv4(10, 0, 0, 1), Priority: i})
	}
	path := test.Socket(t, func(context.Context, wire.Request, *wire.Sandbox) (*current.Result, error) {
		return result, nil
	})
	got, err := wire.Call(path, wire.Request{Command: "DEL"})
	if err != nil || len(got.Routes) != count || got.Routes[count-1].Priority != count-1 {
		t.Fatalf("incomplete route response: %v", err)
	}
}

func TestReceiveSandbox(t *testing.T) {
	path := test.Socket(t, func(_ context.Context, r wire.Request, s *wire.Sandbox) (*current.Result, error) {
		if s == nil || !s.Namespace.IsOpen() || s.RouteFD < 0 {
			return nil, errors.New("missing descriptors")
		}
		return &current.Result{CNIVersion: "1.1.0"}, nil
	})
	ns, err := os.Open("/proc/self/ns/net")
	if err != nil {
		t.Fatal(err)
	}
	defer ns.Close()
	socket := func(protocol int) int {
		fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, protocol)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { unix.Close(fd) })
		return fd
	}
	netfd := int(ns.Fd())
	route := socket(unix.NETLINK_ROUTE)
	generic := socket(unix.NETLINK_GENERIC)
	const add = `{"Command":"ADD"}`
	for _, tc := range []struct {
		name, packet string
		fds          []int
		want         string
	}{
		{"malformed", "!", nil, "invalid character"},
		{"missing", add, nil, "expected a network namespace"},
		{"incomplete", add, []int{netfd}, "expected a network namespace"},
		{"reversed", add, []int{route, netfd}, "invalid network namespace"},
		{"wrong family", add, []int{netfd, netfd}, "invalid sandbox socket family"},
		{"wrong protocol", add, []int{netfd, generic}, "invalid sandbox socket protocol"},
		{"too many", add, []int{netfd, route, route}, "truncated CNI request"},
		{"unexpected", `{"Command":"DEL"}`, []int{netfd}, "unexpected sandbox descriptors"},
		{"add", add, []int{netfd, route}, ""},
		{"check", `{"Command":"CHECK"}`, []int{netfd, route}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if len(tc.fds) == 2 && tc.fds[0] == netfd {
				test.RequireNamespaceType(t, netfd)
			}
			c, err := net.DialUnix("unixpacket", nil, &net.UnixAddr{Name: path, Net: "unixpacket"})
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			if err := c.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
				t.Fatal(err)
			}
			if _, _, err := c.WriteMsgUnix([]byte(tc.packet), unix.UnixRights(tc.fds...), nil); err != nil {
				t.Fatal(err)
			}
			var reply wire.Response
			data := make([]byte, 4096)
			n, err := c.Read(data)
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(data[:n], &reply); err != nil {
				t.Fatalf("decode %q: %v", data[:n], err)
			}
			if !strings.Contains(reply.Error, tc.want) || (reply.Result != nil) != (tc.want == "") {
				t.Fatalf("got %+v, want error containing %q", reply, tc.want)
			}
		})
	}
}

func TestRefuseExistingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cni.sock")
	if err := os.WriteFile(path, []byte("unmanaged"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := wire.Serve(ctx, path, nil); err == nil || !strings.Contains(err.Error(), "non-socket") {
		t.Fatalf("existing file: %v", err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "unmanaged" {
		t.Fatal("existing file modified", err)
	}
}
