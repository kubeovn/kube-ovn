package main

import (
	"context"
	"encoding/pem"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	current "github.com/containernetworking/cni/pkg/types/100"
	"github.com/kubeovn/kube-ovn/v2/internal/wire"
	"github.com/kubeovn/kube-ovn/v2/test"
)

func TestInvalidFlags(t *testing.T) {
	for _, tc := range []struct{ args, want string }{
		{"", "expected controller"},
		{"probe agent", "expected target"},
		{"other", "unknown component"},
		{"probe other ready", "unknown probe target"},
		{"agent extra", "unexpected positional"},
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

func TestAgentAndInstallerProbes(t *testing.T) {
	path := test.Socket(t, func(_ context.Context, r wire.Request, _ *wire.Sandbox) (*current.Result, error) {
		switch r.Command {
		case "STATUS":
			return nil, errors.New("waiting for topology")
		case "PING":
			return nil, nil
		default:
			return nil, errors.New("unexpected probe command")
		}
	})
	dir := filepath.Dir(path)
	for _, target := range []string{"agent", "installer"} {
		if err := run(t.Context(), []string{"probe", target, "live", "--run", dir, "--bgp-backend=gobgp", "--bgp-peer-port=65535", "--bgp-listen-port=1"}); err != nil {
			t.Fatal(err)
		}
		if target == "installer" {
			if err := probe(t.Context(), target, "ready", 0, dir, ""); !os.IsNotExist(err) {
				t.Fatalf("missing marker: %v", err)
			}
			if err := os.WriteFile(filepath.Join(dir, "installed"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := probe(t.Context(), target, "ready", 0, dir, ""); err == nil || err.Error() != "waiting for topology" {
			t.Fatalf("%s readiness: %v", target, err)
		}
	}
}

func TestHTTPProbes(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) })
	plain := httptest.NewServer(mux)
	defer plain.Close()
	port := plain.Listener.Addr().(*net.TCPAddr).Port
	if err := run(t.Context(), []string{"probe", "controller", "live", "--port", strconv.Itoa(port)}); err != nil {
		t.Fatal(err)
	}
	if err := probe(t.Context(), "controller", "ready", port, "", ""); err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("ready: %v", err)
	}
	server := httptest.NewTLSServer(mux)
	defer server.Close()
	dir := t.TempDir()
	check := func() error {
		return probe(t.Context(), "admission", "ready", server.Listener.Addr().(*net.TCPAddr).Port, "", dir)
	}
	if err := check(); !os.IsNotExist(err) {
		t.Fatalf("missing certificate: %v", err)
	}
	for _, tc := range []struct {
		cert []byte
		want string
	}{
		{[]byte("invalid"), "invalid certificate"},
		{pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("other")}), "wrong probe certificate"},
		{pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), ""},
	} {
		if err := os.WriteFile(filepath.Join(dir, "tls.crt"), tc.cert, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := check(); (err == nil) != (tc.want == "") || err != nil && !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("TLS probe: %v, want %q", err, tc.want)
		}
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
