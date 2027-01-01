package test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kubeovn/kube-ovn/v2/internal/wire"
)

// Socket starts a CNI server and drains all request handlers before cleanup.
func Socket(t *testing.T, handler wire.Handler) string {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	path := filepath.Join(t.TempDir(), "cni.sock")
	done := make(chan error, 1)
	go func() {
		defer close(done)
		done <- wire.Serve(ctx, path, handler)
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	deadline := time.After(5 * time.Second)
	for {
		if info, err := os.Stat(path); err == nil && info.Mode()&os.ModeSocket != 0 && info.Mode().Perm() == 0o600 {
			return path
		}
		select {
		case err := <-done:
			t.Fatalf("CNI server exited during startup: %v", err)
		case <-deadline:
			t.Fatal("CNI socket did not become ready with mode 0600")
		case <-time.After(time.Millisecond):
		}
	}
}
