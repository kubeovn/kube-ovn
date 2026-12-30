package request

import (
	"context"
	"io"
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

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestWaitInterfaceInstalledMapsGoneToInterfaceRemoved(t *testing.T) {
	client := NewCniServerClient(filepath.Join(t.TempDir(), "missing.sock"))
	client.httpClient.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusGone,
			Body:       io.NopCloser(http.NoBody),
			Header:     make(http.Header),
		}, nil
	})

	err := client.WaitInterfaceInstalled(context.Background(), "host-eth0")
	require.ErrorIs(t, err, ErrCNIInterfaceRemoved)
}

func TestHealthMapsNotFoundToLifecycleUnsupported(t *testing.T) {
	client := NewCniServerClient(filepath.Join(t.TempDir(), "missing.sock"))
	client.httpClient.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusNotFound,
			Body:       io.NopCloser(http.NoBody),
			Header:     make(http.Header),
		}, nil
	})

	err := client.Health(context.Background())
	require.ErrorIs(t, err, ErrLifecycleUnsupported)
}
