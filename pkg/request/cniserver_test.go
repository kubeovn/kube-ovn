package request

import (
	"encoding/json"
	"net"
	"net/http"
	"path/filepath"
	"testing"
)

func TestHostCNIConfDir(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "cni.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/v1/host-cni-conf-dir" {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(HostCNIConfDirResponse{HostCNIConfDir: "/custom/cni/net.d"})
		}),
	}
	go func() { _ = server.Serve(listener) }()
	defer func() { _ = server.Close() }()

	got, err := NewCniServerClient(socket).HostCNIConfDir()
	if err != nil {
		t.Fatalf("HostCNIConfDir() error: %v", err)
	}
	if got != "/custom/cni/net.d" {
		t.Fatalf("HostCNIConfDir() = %q, want %q", got, "/custom/cni/net.d")
	}
}
