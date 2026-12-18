package request

import (
	"context"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCNIDaemonUnixDialerHonorsContextCancellation(t *testing.T) {
	client := NewCniServerClient(filepath.Join(t.TempDir(), "missing.sock"))
	transport, ok := client.httpClient.Transport.(*http.Transport)
	require.True(t, ok)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := transport.DialContext(ctx, "unix", "ignored")
	require.ErrorIs(t, err, context.Canceled)
}
