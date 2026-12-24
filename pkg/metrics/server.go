package metrics

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/pprof"
	"slices"
	"strings"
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
	return util.TLSVersionValue(version)
}

func CipherSuiteFromName(name string) (uint16, error) {
	suite, err := util.SecureTLSCipherSuite(name)
	if err != nil {
		return 0, err
	}
	return suite.ID, nil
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

func CurveIDFromName(name string) (tls.CurveID, error) {
	return util.CurveIDFromName(name)
}

func CurvePreferencesFromNames(names []string) ([]tls.CurveID, error) {
	return util.CurvePreferencesFromNames(names)
}

// ValidateTLSPolicy checks whether Go can apply the configured metrics policy.
func ValidateTLSPolicy(minVersion, maxVersion string, cipherSuites, curvePreferences []string) error {
	if err := util.ValidateTLSPolicy(minVersion, maxVersion, cipherSuites, curvePreferences); err != nil {
		return err
	}
	minimum, _ := TLSVersionFromString(minVersion)
	maximum, _ := TLSVersionFromString(maxVersion)
	hasCompatibleRSA := false
	for _, name := range cipherSuites {
		suite, _ := util.SecureTLSCipherSuite(name)
		if slices.Contains(suite.SupportedVersions, tls.VersionTLS13) {
			return fmt.Errorf("secure metrics serving cannot configure TLS 1.3 cipher suite %s in Go", name)
		}
		if strings.HasPrefix(name, "TLS_ECDHE_RSA_") && slices.ContainsFunc(suite.SupportedVersions, func(version uint16) bool {
			return version >= minimum && version <= maximum
		}) {
			hasCompatibleRSA = true
		}
	}
	if maximum != 0 && maximum < tls.VersionTLS13 && len(cipherSuites) != 0 && !hasCompatibleRSA {
		return errors.New("secure metrics serving requires a cipher suite compatible with its RSA certificate")
	}
	return nil
}

// Run creates a listener on addr and starts serving metrics.
// The listener is created synchronously before this function blocks on
// serving, so callers can rely on the bind completing before Run returns
// an error or starts serving.
func Run(ctx context.Context, config *rest.Config, addr string, secureServing, withPprof bool, tlsMinVersion, tlsMaxVersion string, tlsCipherSuites, tlsCurvePreferences []string) error {
	if secureServing {
		if err := ValidateTLSPolicy(tlsMinVersion, tlsMaxVersion, tlsCipherSuites, tlsCurvePreferences); err != nil {
			return fmt.Errorf("invalid TLS policy: %w", err)
		}
	}
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("failed to listen on %s: %w", addr, err)
	}
	defer listener.Close()
	return ServeWithListener(ctx, config, listener, secureServing, withPprof, tlsMinVersion, tlsMaxVersion, tlsCipherSuites, tlsCurvePreferences)
}

// ServeWithListener starts a metrics server using a pre-created listener.
// This avoids the race condition where the listener creation and address
// transfer happen concurrently, causing bind failures.
func ServeWithListener(ctx context.Context, config *rest.Config, listener net.Listener, secureServing, withPprof bool, tlsMinVersion, tlsMaxVersion string, tlsCipherSuites, tlsCurvePreferences []string) error {
	if secureServing {
		if err := ValidateTLSPolicy(tlsMinVersion, tlsMaxVersion, tlsCipherSuites, tlsCurvePreferences); err != nil {
			return fmt.Errorf("invalid TLS policy: %w", err)
		}
	}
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
		getConfigForClient, err := tlsGetConfigForClient(ctx, tlsConfig)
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
