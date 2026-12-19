package client

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/asn1"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"slices"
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

	tlsConfig, err := newVerifiedKubeOVNTLSConfig(util.SslCACert)
	if err != nil {
		return nil, err
	}
	tlsConfig.CurvePreferences = curvePreferences
	return tlsConfig, nil
}

func newVerifiedKubeOVNTLSConfig(caCertPath string) (*tls.Config, error) {
	if _, err := loadKubeOVNTLSRootCertPool(caCertPath); err != nil {
		return nil, err
	}

	return &tls.Config{
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			cert, err := tls.LoadX509KeyPair(util.SslCertPath, util.SslKeyPath)
			if err != nil {
				return nil, fmt.Errorf("failed to load x509 cert key pair: %w", err)
			}
			return &cert, nil
		},
		ServerName: util.KubeOVNTLSCommonName,
		// VerifyConnection performs full verification in verifyKubeOVNTLSServer.
		// The callback reloads the CA and is required to accept legacy OVS-PKI
		// certificates during rolling upgrades and certificate rotation.
		InsecureSkipVerify: true, // #nosec G402 -- VerifyConnection validates the server certificate.
		VerifyConnection: func(state tls.ConnectionState) error {
			roots, err := loadKubeOVNTLSRootCertPool(caCertPath)
			if err != nil {
				return err
			}
			return verifyKubeOVNTLSServer(state.PeerCertificates, roots, util.KubeOVNTLSCommonName)
		},
	}, nil
}

func loadKubeOVNTLSRootCertPool(caCertPath string) (*x509.CertPool, error) {
	caCert, err := os.ReadFile(caCertPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read ca cert: %w", err)
	}

	certPool := x509.NewCertPool()
	if !certPool.AppendCertsFromPEM(caCert) {
		return nil, errors.New("failed to parse ca cert")
	}
	return certPool, nil
}

func verifyKubeOVNTLSServer(certs []*x509.Certificate, roots *x509.CertPool, serverName string) error {
	if len(certs) == 0 || certs[0] == nil {
		return errors.New("OVN DB server did not provide a certificate")
	}

	leaf := certs[0]
	legacyOVSPKI := issuedByLegacyOVSPKICA(leaf)
	if !permitsServerAuthentication(leaf, legacyOVSPKI) {
		return errors.New("OVN DB server certificate does not permit server authentication")
	}

	intermediates := x509.NewCertPool()
	for _, cert := range certs[1:] {
		if cert != nil {
			intermediates.AddCert(cert)
		}
	}
	options := x509.VerifyOptions{
		Roots:         roots,
		Intermediates: intermediates,
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	legacyIdentity := legacyOVSPKI && matchesLegacyOVSPKIIdentity(leaf, serverName)
	if !legacyIdentity {
		if certificateHasSAN(leaf) {
			options.DNSName = serverName
		} else if leaf.Subject.CommonName != serverName {
			return fmt.Errorf("OVN DB server certificate identity %q does not match %q", leaf.Subject.CommonName, serverName)
		}
	}

	if _, err := leaf.Verify(options); err != nil {
		return fmt.Errorf("failed to verify OVN DB server certificate: %w", err)
	}
	return nil
}

func permitsServerAuthentication(cert *x509.Certificate, legacyOVSPKI bool) bool {
	if slices.Contains(cert.ExtKeyUsage, x509.ExtKeyUsageServerAuth) ||
		slices.Contains(cert.ExtKeyUsage, x509.ExtKeyUsageAny) {
		return true
	}
	// OVS-PKI signs legacy certificates without an EKU extension, which RFC
	// 5280 treats as unrestricted. Other issuers must explicitly permit server
	// authentication.
	return legacyOVSPKI && len(cert.ExtKeyUsage) == 0
}

func issuedByLegacyOVSPKICA(cert *x509.Certificate) bool {
	return slices.Contains(cert.Issuer.Organization, "Open vSwitch") &&
		slices.Contains(cert.Issuer.OrganizationalUnit, "switchca") &&
		strings.HasPrefix(cert.Issuer.CommonName, "OVS switchca CA Certificate (")
}

func matchesLegacyOVSPKIIdentity(cert *x509.Certificate, serverName string) bool {
	legacyName := serverName + " id:"
	if certificateHasSAN(cert) {
		for _, name := range cert.DNSNames {
			if strings.HasPrefix(name, legacyName) {
				return true
			}
		}
		return false
	}
	return strings.HasPrefix(cert.Subject.CommonName, legacyName)
}

func certificateHasSAN(cert *x509.Certificate) bool {
	subjectAltNameOID := asn1.ObjectIdentifier{2, 5, 29, 17}
	for _, extension := range cert.Extensions {
		if extension.Id.Equal(subjectAltNameOID) {
			return true
		}
	}
	return false
}

func tlsCurvePreferencesFromEnv() ([]tls.CurveID, error) {
	names, err := util.CurveNamesFromString(os.Getenv("TLS_CURVE_PREFERENCES"))
	if err != nil {
		return nil, fmt.Errorf("invalid TLS_CURVE_PREFERENCES: %w", err)
	}
	return util.CurvePreferencesFromNames(names)
}
