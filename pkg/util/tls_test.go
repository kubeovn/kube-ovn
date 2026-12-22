package util

import (
	"crypto/tls"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCurveNamesFromString(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		want    []string
		wantIDs []tls.CurveID
		wantErr bool
	}{
		{name: "empty"},
		{name: "OpenSSL NIST name", value: "P-256", want: []string{"P-256"}, wantIDs: []tls.CurveID{tls.CurveP256}},
		{name: "Go NIST name", value: "CurveP256", want: []string{"P-256"}, wantIDs: []tls.CurveID{tls.CurveP256}},
		{name: "OpenSSL NIST alias", value: "secp384r1", want: []string{"P-384"}, wantIDs: []tls.CurveID{tls.CurveP384}},
		{name: "ordered list", value: " P-521, X25519MLKEM768 ", want: []string{"P-521", "X25519MLKEM768"}, wantIDs: []tls.CurveID{tls.CurveP521, tls.X25519MLKEM768}},
		{name: "empty item", value: "X25519,,X25519MLKEM768", wantErr: true},
		{name: "trailing empty item", value: "X25519,", wantErr: true},
		{name: "unsupported", value: "not-a-group", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			names, err := CurveNamesFromString(tt.value)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, names)

			ids, err := CurvePreferencesFromNames(tt.want)
			require.NoError(t, err)
			require.Equal(t, tt.wantIDs, ids)
		})
	}
}

func TestNormalizeCurvePreferences(t *testing.T) {
	groups, err := NormalizeCurvePreferences("CurveP256, X25519MLKEM768")
	require.NoError(t, err)
	require.Equal(t, "P-256:X25519MLKEM768", groups)
}

func TestCurveValidationTrimsNamesButRejectsEmptyEntries(t *testing.T) {
	curve, err := CurveIDFromName(" P-256 ")
	require.NoError(t, err)
	require.Equal(t, tls.CurveP256, curve)

	names, err := CurveNamesFromString(" X25519, X25519MLKEM768 ")
	require.NoError(t, err)
	require.Equal(t, []string{"X25519", "X25519MLKEM768"}, names)

	_, err = CurveNamesFromString("   ")
	require.Error(t, err)
}
