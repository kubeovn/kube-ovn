package metrics

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"net/http/pprof"
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"

	"github.com/kubeovn/kube-ovn/pkg/util"
)

func TLSVersionFromString(version string) (uint16, error) {
	switch version {
	case "1.0", "TLS 1.0", "TLS10":
		return tls.VersionTLS10, nil
	case "1.1", "TLS 1.1", "TLS11":
		return tls.VersionTLS11, nil
	case "1.2", "TLS 1.2", "TLS12":
		return tls.VersionTLS12, nil
	case "1.3", "TLS 1.3", "TLS13":
		return tls.VersionTLS13, nil
	case "", "auto", "default":
		return 0, nil
	default:
		return 0, fmt.Errorf("unsupported TLS version: %s", version)
	}
}

func CipherSuiteFromName(name string) (uint16, error) {
	for _, c := range tls.CipherSuites() {
		if c.Name == name {
			return c.ID, nil
		}
	}
	for _, c := range tls.InsecureCipherSuites() {
		if c.Name == name {
			return 0, fmt.Errorf("insecure cipher suite: %s", name)
		}
	}
	return 0, fmt.Errorf("unsupported TLS cipher suite: %s", name)
}

func CipherSuitesFromNames(suites []string) ([]uint16, error) {
	if len(suites) == 0 {
		return nil, nil
	}

	cipherSuites := make([]uint16, 0, len(suites))
	for _, suite := range suites {
		cipherSuite, err := CipherSuiteFromName(suite)
		if err != nil {
			return nil, fmt.Errorf("invalid cipher suite %s: %w", suite, err)
		}
		cipherSuites = append(cipherSuites, cipherSuite)
	}
	return cipherSuites, nil
}

var curveIDsByName = map[string]tls.CurveID{
	tls.CurveP256.String():          tls.CurveP256,
	tls.CurveP384.String():          tls.CurveP384,
	tls.CurveP521.String():          tls.CurveP521,
	tls.X25519.String():             tls.X25519,
	tls.X25519MLKEM768.String():     tls.X25519MLKEM768,
	tls.SecP256r1MLKEM768.String():  tls.SecP256r1MLKEM768,
	tls.SecP384r1MLKEM1024.String(): tls.SecP384r1MLKEM1024,
	tls.MLKEM1024.String():          tls.MLKEM1024,
}

func CurveIDFromName(name string) (tls.CurveID, error) {
	if curve, ok := curveIDsByName[name]; ok {
		return curve, nil
	}
	return 0, fmt.Errorf("unsupported TLS curve: %s", name)
}

func CurvePreferencesFromNames(names []string) ([]tls.CurveID, error) {
	if len(names) == 0 {
		return nil, nil
	}

	curves := make([]tls.CurveID, 0, len(names))
	for _, name := range names {
		curve, err := CurveIDFromName(name)
		if err != nil {
			return nil, fmt.Errorf("invalid TLS curve %s: %w", name, err)
		}
		curves = append(curves, curve)
	}
	return curves, nil
}

// Run creates a listener on addr and starts serving metrics.
// The listener is created synchronously before this function blocks on
// serving, so callers can rely on the bind completing before Run returns
// an error or starts serving.
func Run(ctx context.Context, config *rest.Config, addr string, secureServing, withPprof bool, tlsMinVersion, tlsMaxVersion string, tlsCipherSuites, tlsCurvePreferences []string) error {
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("failed to listen on %s: %w", addr, err)
	}
	return ServeWithListener(ctx, config, listener, secureServing, withPprof, tlsMinVersion, tlsMaxVersion, tlsCipherSuites, tlsCurvePreferences)
}

// ServeWithListener starts a metrics server using a pre-created listener.
// This avoids the race condition where the listener creation and address
// transfer happen concurrently, causing bind failures.
func ServeWithListener(ctx context.Context, config *rest.Config, listener net.Listener, secureServing, withPprof bool, tlsMinVersion, tlsMaxVersion string, tlsCipherSuites, tlsCurvePreferences []string) error {
	if config == nil {
		config = ctrl.GetConfigOrDie()
	}

	mux := http.NewServeMux()

	metricsHandler := promhttp.HandlerFor(metrics.Registry, promhttp.HandlerOpts{
		ErrorHandling: promhttp.HTTPErrorOnError,
	})

	// When secureServing is enabled, wrap handlers with auth filter.
	// Health check endpoints are exempt from auth, matching the
	// behavior of the filterProvider used in the controller-runtime path.
	var authFilter func(logr.Logger, http.Handler) (http.Handler, error)
	if secureServing {
		client, err := rest.HTTPClientFor(config)
		if err != nil {
			return fmt.Errorf("failed to create http client: %w", err)
		}
		authFilter, err = filters.WithAuthenticationAndAuthorization(config, client)
		if err != nil {
			return fmt.Errorf("failed to create metrics filter: %w", err)
		}
		log := klog.NewKlogr()
		metricsHandler, err = authFilter(log, metricsHandler)
		if err != nil {
			return fmt.Errorf("failed to apply metrics filter: %w", err)
		}
	}

	mux.Handle("/metrics", metricsHandler)
	mux.HandleFunc("/healthz", util.DefaultHealthCheckHandler)
	mux.HandleFunc("/livez", util.LivezHandler)
	mux.HandleFunc("/readyz", util.DefaultHealthCheckHandler)
	if withPprof {
		pprofHandlers := map[string]http.Handler{
			"/debug/pprof/":        http.HandlerFunc(pprof.Index),
			"/debug/pprof/cmdline": http.HandlerFunc(pprof.Cmdline),
			"/debug/pprof/profile": http.HandlerFunc(pprof.Profile),
			"/debug/pprof/symbol":  http.HandlerFunc(pprof.Symbol),
			"/debug/pprof/trace":   http.HandlerFunc(pprof.Trace),
		}
		for path, h := range pprofHandlers {
			if authFilter != nil {
				log := klog.NewKlogr().WithValues("path", path)
				var err error
				h, err = authFilter(log, h)
				if err != nil {
					return fmt.Errorf("failed to apply auth filter to pprof handler %s: %w", path, err)
				}
			}
			mux.Handle(path, h)
		}
	}

	if secureServing {
		minVersion, err := TLSVersionFromString(tlsMinVersion)
		if err != nil {
			return fmt.Errorf("failed to parse TLS minimum version: %w", err)
		}
		maxVersion, err := TLSVersionFromString(tlsMaxVersion)
		if err != nil {
			return fmt.Errorf("failed to parse TLS maximum version: %w", err)
		}
		cipherSuites, err := CipherSuitesFromNames(tlsCipherSuites)
		if err != nil {
			return fmt.Errorf("failed to parse TLS cipher suites: %w", err)
		}
		if maxVersion != 0 && minVersion > maxVersion {
			return fmt.Errorf("tls: MinVersion (%s) must be less than or equal to MaxVersion (%s)", tlsMinVersion, tlsMaxVersion)
		}
		curvePreferences, err := CurvePreferencesFromNames(tlsCurvePreferences)
		if err != nil {
			return fmt.Errorf("failed to parse TLS curve preferences: %w", err)
		}
		// #nosec G402
		tlsConfig := &tls.Config{
			MinVersion:       minVersion,
			MaxVersion:       maxVersion,
			CipherSuites:     cipherSuites,
			CurvePreferences: curvePreferences,
		}
		getConfigForClient, err := tlsGetConfigForClient(tlsConfig)
		if err != nil {
			return fmt.Errorf("failed to set GetConfigForClient for TLS config: %w", err)
		}
		tlsConfig.GetConfigForClient = getConfigForClient
		listener = tls.NewListener(listener, tlsConfig)
	}

	srv := &http.Server{
		Handler:           mux,
		MaxHeaderBytes:    defaultServerMaxHeaderBytes,
		IdleTimeout:       defaultServerIdleTimeout,
		ReadHeaderTimeout: defaultServerReadHeaderTimeout,
	}

	idleConnsClosed := make(chan struct{})
	go func() { // #nosec G118
		<-ctx.Done()
		klog.Info("Shutting down metrics server")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 1*time.Minute) //nolint:contextcheck
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			klog.Errorf("error shutting down the metrics server: %v", err)
		}
		close(idleConnsClosed)
	}()

	klog.Infof("Serving metrics server on %s", listener.Addr())
	if err := srv.Serve(listener); err != nil && err != http.ErrServerClosed {
		return err
	}

	<-idleConnsClosed
	return nil
}
