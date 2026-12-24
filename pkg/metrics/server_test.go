package metrics

import (
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kubeovn/kube-ovn/pkg/util"
)

func TestMetricsServesMountedCertificate(t *testing.T) {
	const service = "kube-ovn-controller.kube-system.svc"
	dir := t.TempDir()
	t.Setenv(util.EnvMetricsTLSCertDir, dir)
	data, err := util.GenerateKubeOVNTLSSecretData(time.Now(), time.Hour, time.Hour, service)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "tls.crt"), data["cert"], 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "tls.key"), data["key"], 0o600))

	// #nosec G402 -- configured TLS policy under test.
	config := &tls.Config{MinVersion: tls.VersionTLS13}
	config.GetConfigForClient, err = tlsGetConfigForClient(t.Context(), config)
	require.NoError(t, err)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	server.TLS = config
	server.StartTLS()
	t.Cleanup(server.Close)

	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM(data["cacert"]))
	transport := &http.Transport{TLSClientConfig: &tls.Config{
		MinVersion: tls.VersionTLS13,
		RootCAs:    roots,
		ServerName: service,
	}}
	t.Cleanup(transport.CloseIdleConnections)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, nil)
	require.NoError(t, err)
	client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
}

func TestValidateMetricsTLSPolicy(t *testing.T) {
	require.NoError(t, ValidateTLSPolicy(" TLS13 ", "TLS13", nil, []string{"X25519MLKEM768"}))
	require.ErrorContains(t, ValidateTLSPolicy("TLS13", "TLS13", []string{"TLS_AES_128_GCM_SHA256"}, nil), "cannot configure TLS 1.3 cipher")
	require.ErrorContains(t, ValidateTLSPolicy("TLS12", "TLS12", []string{"TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384"}, nil), "RSA certificate")
	require.ErrorContains(t, ValidateTLSPolicy("TLS11", "TLS11", []string{
		"TLS_ECDHE_ECDSA_WITH_AES_128_CBC_SHA",
		"TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256",
	}, nil), "RSA certificate")
}

func TestTLSVersionFromString(t *testing.T) {
	tests := []struct {
		input   string
		want    uint16
		wantErr bool
	}{
		{"1.0", tls.VersionTLS10, false},
		{"1.1", tls.VersionTLS11, false},
		{"1.2", tls.VersionTLS12, false},
		{"1.3", tls.VersionTLS13, false},
		{"TLS 1.0", tls.VersionTLS10, false},
		{"TLS 1.1", tls.VersionTLS11, false},
		{"TLS 1.2", tls.VersionTLS12, false},
		{"TLS 1.3", tls.VersionTLS13, false},
		{"TLS10", tls.VersionTLS10, false},
		{"TLS11", tls.VersionTLS11, false},
		{"TLS12", tls.VersionTLS12, false},
		{"TLS13", tls.VersionTLS13, false},
		{"", 0, false},
		{"auto", 0, false},
		{"default", 0, false},
		{"SSLv3", 0, true},
		{"foobar", 0, true},
	}
	for _, tt := range tests {
		version, err := TLSVersionFromString(tt.input)
		if (err != nil) != tt.wantErr {
			t.Errorf("TLSVersionFromString(%q) error = %v, wantErr %v", tt.input, err, tt.wantErr)
		}
		if version != tt.want {
			t.Errorf("TLSVersionFromString(%q) = %d, want %d", tt.input, version, tt.want)
		}
	}
}

func TestCipherSuiteFromName(t *testing.T) {
	tests := []struct {
		input   string
		want    uint16
		wantErr bool
	}{
		{"TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384", tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384, false},
		{"TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256", tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256, false},
		{"TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256", tls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256, false},
		// insecure cipher suites
		{"TLS_ECDHE_ECDSA_WITH_AES_128_CBC_SHA256", 0, true},
		{"TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA256", 0, true},
		// invalid cipher suites
		{"", 0, true},
		{"foobar", 0, true},
	}
	for _, tt := range tests {
		suite, err := CipherSuiteFromName(tt.input)
		if (err != nil) != tt.wantErr {
			t.Errorf("CipherSuiteFromName(%q) error = %v, wantErr %v", tt.input, err, tt.wantErr)
		}
		if suite != tt.want {
			t.Errorf("CipherSuiteFromName(%q) = %d, want %d", tt.input, suite, tt.want)
		}
	}
}

func TestCipherSuitesFromNames(t *testing.T) {
	tests := []struct {
		input   []string
		want    []uint16
		wantErr bool
	}{
		{nil, nil, false},
		{[]string{}, nil, false},
		{[]string{""}, nil, true},
		{[]string{"foobar"}, nil, true},
		{[]string{"TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA256"}, nil, true},
		{[]string{"TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384"}, []uint16{tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384}, false},
		{[]string{"", "TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384"}, nil, true},
		{[]string{"foobar", "TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384"}, nil, true},
		{
			[]string{
				"TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA256",
				"TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256",
			},
			nil,
			true,
		},
		{
			[]string{
				"TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384",
				"TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256",
			},
			[]uint16{
				tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
				tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256,
			},
			false,
		},
	}
	for _, tt := range tests {
		suites, err := CipherSuitesFromNames(tt.input)
		if (err != nil) != tt.wantErr {
			t.Errorf("CipherSuitesFromNames(%v) error = %v, wantErr %v", tt.input, err, tt.wantErr)
		}
		if !slices.Equal(suites, tt.want) {
			t.Errorf("CipherSuitesFromNames(%v) = %v, want %v", tt.input, suites, tt.want)
		}
	}
}

func TestCurvePreferencesFromNames(t *testing.T) {
	tests := []struct {
		input   []string
		want    []tls.CurveID
		wantErr bool
	}{
		{nil, nil, false},
		{[]string{}, nil, false},
		{[]string{"X25519MLKEM768"}, []tls.CurveID{tls.X25519MLKEM768}, false},
		{[]string{"X25519", "X25519MLKEM768"}, []tls.CurveID{tls.X25519, tls.X25519MLKEM768}, false},
		{[]string{" X25519 "}, []tls.CurveID{tls.X25519}, false},
		{[]string{"X25519", ""}, nil, true},
		{[]string{""}, nil, true},
		{[]string{"foobar"}, nil, true},
	}
	for _, tt := range tests {
		curves, err := CurvePreferencesFromNames(tt.input)
		if (err != nil) != tt.wantErr {
			t.Errorf("CurvePreferencesFromNames(%v) error = %v, wantErr %v", tt.input, err, tt.wantErr)
		}
		if !slices.Equal(curves, tt.want) {
			t.Errorf("CurvePreferencesFromNames(%v) = %v, want %v", tt.input, curves, tt.want)
		}
	}
}
