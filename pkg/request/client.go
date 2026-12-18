package request

import (
	"context"
	"net"
	"net/http"
	"time"

	"github.com/parnurzeal/gorequest"
)

// Prepare ADD can spend up to roughly 40 seconds in the daemon's bounded
// address/route and IP CR retries; keep a small margin without allowing a
// wedged daemon connection to block the CNI process indefinitely.
const cniDaemonRequestTimeout = 45 * time.Second

// NewCniServerClient returns a new cniserver client
func NewCniServerClient(socketAddress string) CniServerClient {
	request := gorequest.New()
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var dialer net.Dialer
		return dialer.DialContext(ctx, "unix", socketAddress)
	}}
	request.Transport = transport
	request.Client.Timeout = cniDaemonRequestTimeout
	return CniServerClient{SuperAgent: request, httpClient: &http.Client{Transport: transport}}
}
