package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	current "github.com/containernetworking/cni/pkg/types/100"

	"github.com/kubeovn/kube-ovn/v2/internal/wire"
	"github.com/kubeovn/kube-ovn/v2/test"
)

func TestInvalidFlags(t *testing.T) {
	for _, tc := range []struct{ args, want string }{
		{"", "expected controller"},

		{"other", "unknown component"},

		{"agent extra", "unexpected positional"},
		{"agent --client-qps=50", "client-qps and client-burst"},
		{"agent --client-burst=50", "client-qps and client-burst"},
		{"admission --client-qps=-1", "client-qps and client-burst"},
		{"controller --client-burst=0", "client-qps and client-burst"},
		{"controller --window=0", "invalid port range"},
		{"agent --rib-sync-seconds=-1", "invalid port range"},
		{"agent --aux-port-min=51 --aux-port-max=50", "invalid port range"},
		{"controller --bgp-backend=unknown", "unknown BGP backend"},
		{"controller --health-port=65536", "invalid port 65536"},
		{"controller --bgp-peer-port=0", "invalid port 0"},
		{"agent --bgp-listen-port=-1", "invalid port -1"},
		{"installer --conflist=../x.conflist", "invalid conflist"},
	} {
		if err := run(t.Context(), strings.Fields(tc.args)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: %v, want %q", tc.args, err, tc.want)
		}
	}
}

func checkStatus(t *testing.T, h http.Handler, path string, want int) {
	t.Helper()
	resp := httptest.NewRecorder()
	h.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, path, nil))
	if resp.Code != want {
		t.Errorf("%s: %d, want %d", path, resp.Code, want)
	}
}

func TestAgentAndInstallerProbes(t *testing.T) {
	var ready atomic.Bool
	path := test.Socket(t, func(_ context.Context, r wire.Request, _ *wire.Sandbox) (*current.Result, error) {
		switch r.Command {
		case wire.CommandStatus:
			if !ready.Load() {
				return nil, errors.New("waiting for topology")
			}
		case wire.CommandPing:
		default:
			return nil, errors.New("unexpected command")
		}
		return nil, nil
	})
	dir := filepath.Dir(path)
	agent, installer := nodeHealth(roleAgent, dir), nodeHealth(roleInstaller, dir)
	for _, h := range []http.Handler{agent, installer} {
		checkStatus(t, h, "/healthz", 200)
		checkStatus(t, h, "/readyz", 503)
	}
	ready.Store(true)
	checkStatus(t, agent, "/readyz", 200)
	checkStatus(t, installer, "/readyz", 503)
	if err := os.WriteFile(filepath.Join(dir, "installed"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	checkStatus(t, installer, "/readyz", 200)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	checkStatus(t, agent, "/healthz", 503)
	checkStatus(t, agent, "/readyz", 503)
	checkStatus(t, installer, "/healthz", 200)
	checkStatus(t, installer, "/readyz", 503)
}

func TestDatapathProbes(t *testing.T) {
	dir, databases := test.Databases(t)
	h := datapathHealth(dir, databases)
	for _, path := range []string{"/healthz", "/healthz/ovs", "/healthz/nb", "/healthz/sb"} {
		checkStatus(t, h, path, 200)
	}
	for _, path := range []string{"/healthz/controller", "/healthz/northd", "/healthz/vswitchd", "/readyz"} {
		checkStatus(t, h, path, 503)
	}
	checkStatus(t, h, "/healthz/unknown", 404)
}

func TestHealthListenerLifecycle(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	port := listener.Addr().(*net.TCPAddr).Port
	h := http.NotFoundHandler()
	if err := serveHealth(t.Context(), port, h, func(context.Context) error { t.Error("component launched without its own health socket"); return nil }); err == nil {
		t.Fatal("occupied port accepted")
	}
	failed := errors.New("startup failed")
	if err := serveHealth(t.Context(), 0, h, func(context.Context) error { return failed }); !errors.Is(err, failed) {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := serveHealth(ctx, 0, h, nil); err != nil {
		t.Fatal(err)
	}
}

func TestComponentStartupValidation(t *testing.T) {
	// Provide a local kubeconfig so controller-runtime never reads user credentials.
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	cfg := filepath.Join(t.TempDir(), "kubeconfig")
	data := `apiVersion: v1
kind: Config
clusters:
  - name: test
    cluster:
      server: ` + server.URL + `
contexts:
  - name: test
    context:
      cluster: test
      user: test
current-context: test
users:
  - name: test
`
	if err := os.WriteFile(cfg, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KUBECONFIG", cfg)
	t.Setenv("NODE_NAME", "")
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"admission", "--listen=127.0.0.1:65536"}, "invalid admission port"},
		{[]string{"admission", "--listen=127.0.0.1"}, "missing port"},
		{[]string{"agent", "--bgp-backend=gobgp", "--data", t.TempDir(), "--control=127.0.0.1:19444"}, "NODE_NAME"},
		{[]string{"agent", "--bgp-backend=frr-k8s"}, "NODE_NAME"},
	} {
		if err := run(t.Context(), tc.args); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v: got %v, want %s", tc.args, err, tc.want)
		}
	}
}
