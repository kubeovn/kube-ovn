package request

import (
	"context"
	"net"
	"net/http"

	"github.com/parnurzeal/gorequest"
)

// NewCniServerClient returns a new cniserver client
func NewCniServerClient(socketAddress string) CniServerClient {
	request := gorequest.New()
	transport := &http.Transport{DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
		return net.Dial("unix", socketAddress)
	}}
	request.Transport = transport
	return CniServerClient{SuperAgent: request, httpClient: &http.Client{Transport: transport}}
}
