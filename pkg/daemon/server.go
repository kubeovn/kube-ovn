package daemon

import (
	"fmt"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/emicklei/go-restful/v3"
	"k8s.io/klog/v2"

	"github.com/kubeovn/kube-ovn/pkg/request"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

const (
	requestLogFormat  = "[%s] Incoming %s %s %s request"
	responseLogFormat = "[%s] Outgoing response %s %s with %d status code in %vms"
)

// NewCNIListener binds the unix socket synchronously and returns the
// listener plus a cleanup that removes the socket file. Binding before
// the health server starts lets the liveness probe dial the socket
// without racing the daemon's own startup.
func NewCNIListener(config *Configuration) (net.Listener, func(), error) {
	return listen(config.BindSocket)
}

// RunCNIServer serves CNI requests on the supplied listener. The
// listener must come from NewCNIListener so that bind has completed
// before the caller starts announcing readiness.
func RunCNIServer(config *Configuration, controller *Controller, listener net.Listener) {
	nodeName = config.NodeName
	csh := createCniServerHandler(config, controller)
	server := http.Server{
		Handler:           createHandler(csh),
		ReadHeaderTimeout: 3 * time.Second,
	}
	klog.Infof("start listen on %s", config.BindSocket)
	util.LogFatalAndExit(server.Serve(listener), "failed to serve on %s", config.BindSocket)
}

func createHandler(csh *cniServerHandler) http.Handler {
	wsContainer := restful.NewContainer()
	wsContainer.EnableContentEncoding(true)

	ws := new(restful.WebService)
	ws.Path("/api/v1").
		Consumes(restful.MIME_JSON).
		Produces(restful.MIME_JSON)
	wsContainer.Add(ws)

	ws.Route(
		ws.POST("/add").
			To(csh.handleAdd).
			Reads(request.CniRequest{}),
	)
	ws.Route(
		ws.POST("/del").
			To(csh.handleDel).
			Reads(request.CniRequest{}),
	)
	ws.Route(
		ws.POST("/commit").
			To(csh.handleCommit).
			Reads(request.CniRequest{}),
	)
	ws.Route(
		ws.POST("/watch").
			To(csh.handleWatch).
			Reads(request.PodWatchRequest{}),
	)
	ws.Route(
		ws.POST("/wait-interface-installed").
			To(csh.handleWaitInterfaceInstalled).
			Reads(request.InterfaceWatchRequest{}),
	)
	ws.Route(
		ws.POST("/watch-interface").
			To(csh.handleWatchInterface).
			Reads(request.InterfaceWatchRequest{}),
	)
	ws.Route(
		ws.GET("/health").
			To(csh.handleHealth),
	)

	ws.Filter(requestAndResponseLogger)

	return wsContainer
}

// web-service filter function used for request and response logging.
func requestAndResponseLogger(request *restful.Request, response *restful.Response,
	chain *restful.FilterChain,
) {
	klog.Info(formatRequestLog(request))
	start := time.Now()
	chain.ProcessFilter(request, response)
	elapsed := float64(time.Since(start) / time.Millisecond)
	cniOperationHistogram.WithLabelValues(
		nodeName,
		getRequestURI(request),
		strconv.Itoa(response.StatusCode()),
	).Observe(elapsed / 1000)
	klog.Info(formatResponseLog(response, request, elapsed))
}

// formatRequestLog formats request log string.
func formatRequestLog(request *restful.Request) string {
	return fmt.Sprintf(requestLogFormat, time.Now().Format(time.RFC3339), request.Request.Proto,
		request.Request.Method, getRequestURI(request))
}

// formatResponseLog formats response log string.
func formatResponseLog(response *restful.Response, request *restful.Request, reqTime float64) string {
	return fmt.Sprintf(responseLogFormat, time.Now().Format(time.RFC3339),
		request.Request.Method, getRequestURI(request), response.StatusCode(), reqTime)
}

// getRequestURI get the request uri
func getRequestURI(request *restful.Request) (uri string) {
	if request.Request.URL != nil {
		uri = request.Request.URL.RequestURI()
	}
	return uri
}
