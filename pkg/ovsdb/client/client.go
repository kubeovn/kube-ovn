package client

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/cenkalti/backoff/v7"
	"github.com/go-logr/logr"
	"github.com/go-logr/zapr"
	"github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"k8s.io/klog/v2"

	"github.com/kubeovn/kube-ovn/pkg/ovsdb/table"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

var namedUUIDCounter uint32

var logger logr.Logger

func init() {
	buff := make([]byte, 4)
	if _, err := rand.Reader.Read(buff); err != nil {
		panic(err)
	}
	namedUUIDCounter = binary.LittleEndian.Uint32(buff)

	zc := zap.NewProductionConfig()
	zc.Level = zap.NewAtomicLevelAt(zapcore.Level(-3))
	if value := os.Getenv("KUBE_OVN_LIBOVSDB_LOG_VERBOSITY"); value != "" {
		verbosity, err := strconv.Atoi(value)
		if err != nil || verbosity < 0 || verbosity > 5 {
			klog.Warningf("invalid KUBE_OVN_LIBOVSDB_LOG_VERBOSITY %q; keeping verbosity 3", value)
		} else {
			zc.Level = zap.NewAtomicLevelAt(zapcore.Level(-verbosity))
			// Diagnostic transactions must not be dropped by production log sampling.
			zc.Sampling = nil
		}
	}
	zc.EncoderConfig.EncodeLevel = func(l zapcore.Level, enc zapcore.PrimitiveArrayEncoder) {
		if l < zapcore.InfoLevel {
			l = zapcore.InfoLevel
		}
		enc.AppendString(l.String())
	}
	z, err := zc.Build()
	if err != nil {
		panic(err)
	}
	logger = zapr.NewLogger(z).WithName("libovsdb")
}

func NamedUUID() string {
	return fmt.Sprintf("u%010d", atomic.AddUint32(&namedUUIDCounter, 1))
}

type initialMonitorClient interface {
	NewMonitor(...client.MonitorOption) *client.Monitor
	Monitor(context.Context, *client.Monitor) (client.MonitorCookie, error)
}

func hasMultipleEndpoints(addr string) bool {
	endpointCount := 0
	for range strings.SplitSeq(addr, ",") {
		endpointCount++
		if endpointCount > 1 {
			return true
		}
	}
	return false
}

// monitorWithTimeout bounds the initial monitor RPC so cache update errors cannot block startup forever.
func monitorWithTimeout(c initialMonitorClient, monitors []client.MonitorOption, timeout time.Duration) error {
	monitor := c.NewMonitor(monitors...)
	monitor.Method = ovsdb.ConditionalMonitorRPC
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	_, err := c.Monitor(ctx, monitor)
	return err
}

func monitorBackendWithTimeout(c table.Backend, monitors []table.MonitorOption, timeout time.Duration) error {
	monitor := c.NewMonitor(monitors...)
	monitor.Method = ovsdb.ConditionalMonitorRPC
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	_, err := c.Monitor(ctx, monitor)
	return err
}

// NewOvsDbClient creates a new ovsdb client
func NewOvsDbClient(
	db string,
	addr string,
	dbModel model.ClientDBModel,
	monitors []table.MonitorOption,
	ovsDbConTimeout int,
	ovsDbInactivityTimeout int,
) (table.Backend, error) {
	klog.Infof("creating ovsdb client for %s database at %s", db, addr)

	var ssl bool
	var options []client.Option
	multipleEndpoints := hasMultipleEndpoints(addr)
	for ep := range strings.SplitSeq(addr, ",") {
		if !ssl && strings.HasPrefix(ep, client.SSL) {
			ssl = true
		}
		options = append(options, client.WithEndpoint(ep))
	}
	var backOff backoff.BackOff
	if multipleEndpoints {
		// multiple endpoints, use zero backoff to try next endpoint immediately
		backOff = &backoff.ZeroBackOff{}
	} else {
		// single endpoint, use exponential backoff for reconnects
		bo := backoff.NewExponentialBackOff()
		bo.InitialInterval = 1 * time.Second
		bo.MaxInterval = 10 * time.Second
		backOff = bo
	}
	if ssl {
		tlsConfig, err := newKubeOVNTLSConfig()
		if err != nil {
			klog.Error(err)
			return nil, err
		}
		options = append(options, client.WithTLSConfig(tlsConfig))
	}

	dbLogger := logger.WithValues("db", db)
	connectTimeout := time.Duration(ovsDbConTimeout) * time.Second
	inactivityTimeout := time.Duration(ovsDbInactivityTimeout) * time.Second
	// libovsdb checks the actual backend's model on every connection and watches
	// leadership only for clustered databases. A single address may be an HA LB.
	options = append(options, client.WithLeaderOnly(true), client.WithLogger(&dbLogger))
	if inactivityTimeout > 0 {
		// Reading and parsing the DB after reconnect at scale can (unsurprisingly)
		// take longer than a normal ovsdb operation. Give it a bit more time so
		// we don't time out and enter a reconnect loop. In addition it also enables
		// inactivity check on the ovsdb connection.
		options = append(options, client.WithInactivityCheck(inactivityTimeout, connectTimeout, backOff))
	} else {
		options = append(options, client.WithReconnect(connectTimeout, backOff))
	}
	c, err := client.NewOVSDBClient(dbModel, options...)
	if err != nil {
		klog.Error(err)
		return nil, err
	}

	klog.Infof("connecting to %s database server %s", db, addr)
	ctx, cancel := context.WithTimeout(context.Background(), connectTimeout)
	defer cancel()
	if err = c.Connect(ctx); err != nil {
		klog.Errorf("failed to connect to %s database server %s: %v", db, addr, err)
		return nil, err
	}
	backend := table.Wrap(c)

	if len(monitors) != 0 {
		klog.Infof("setting up monitors for %s database on server %s", db, addr)
		if err = monitorBackendWithTimeout(backend, monitors, connectTimeout); err != nil {
			backend.Close()
			klog.Errorf("failed to monitor database on %s server %s: %v", db, addr, err)
			return nil, err
		}
	}

	return backend, nil
}

func newKubeOVNTLSConfig() (*tls.Config, error) {
	curvePreferences, err := tlsCurvePreferencesFromEnv()
	if err != nil {
		return nil, err
	}

	caCert, err := os.ReadFile(util.SslCACert)
	if err != nil {
		return nil, fmt.Errorf("failed to read ca cert: %w", err)
	}
	certPool := x509.NewCertPool()
	certPool.AppendCertsFromPEM(caCert)

	return &tls.Config{
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			cert, err := tls.LoadX509KeyPair(util.SslCertPath, util.SslKeyPath)
			if err != nil {
				return nil, fmt.Errorf("failed to load x509 cert key pair: %w", err)
			}
			return &cert, nil
		},
		RootCAs:            certPool,
		InsecureSkipVerify: true, // #nosec G402
		CurvePreferences:   curvePreferences,
	}, nil
}

func tlsCurvePreferencesFromEnv() ([]tls.CurveID, error) {
	value := strings.TrimSpace(os.Getenv("TLS_CURVE_PREFERENCES"))
	if value == "" {
		return nil, nil
	}

	names := strings.Split(value, ",")
	for i := range names {
		names[i] = strings.TrimSpace(names[i])
		if names[i] == "" {
			return nil, fmt.Errorf("TLS_CURVE_PREFERENCES contains an empty value")
		}
	}
	return util.CurvePreferencesFromNames(names)
}
