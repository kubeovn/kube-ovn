// SPDX-License-Identifier: Apache-2.0

package util

import (
	"crypto/tls"
	"errors"
	"fmt"
	"strings"
)

var curveIDsByName = map[string]tls.CurveID{
	"CurveP256":                     tls.CurveP256,
	"P-256":                         tls.CurveP256,
	"prime256v1":                    tls.CurveP256,
	"secp256r1":                     tls.CurveP256,
	"CurveP384":                     tls.CurveP384,
	"P-384":                         tls.CurveP384,
	"secp384r1":                     tls.CurveP384,
	"CurveP521":                     tls.CurveP521,
	"P-521":                         tls.CurveP521,
	"secp521r1":                     tls.CurveP521,
	tls.X25519.String():             tls.X25519,
	tls.X25519MLKEM768.String():     tls.X25519MLKEM768,
	tls.SecP256r1MLKEM768.String():  tls.SecP256r1MLKEM768,
	tls.SecP384r1MLKEM1024.String(): tls.SecP384r1MLKEM1024,
	tls.MLKEM1024.String():          tls.MLKEM1024,
}

var opensslCurveNames = map[tls.CurveID]string{
	tls.CurveP256:          "P-256",
	tls.CurveP384:          "P-384",
	tls.CurveP521:          "P-521",
	tls.X25519:             tls.X25519.String(),
	tls.X25519MLKEM768:     tls.X25519MLKEM768.String(),
	tls.SecP256r1MLKEM768:  tls.SecP256r1MLKEM768.String(),
	tls.SecP384r1MLKEM1024: tls.SecP384r1MLKEM1024.String(),
	tls.MLKEM1024:          tls.MLKEM1024.String(),
}

func CurveIDFromName(name string) (tls.CurveID, error) {
	name = strings.TrimSpace(name)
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

func CurveNamesFromString(value string) ([]string, error) {
	if value == "" {
		return nil, nil
	}

	names := strings.Split(value, ",")
	for i := range names {
		names[i] = strings.TrimSpace(names[i])
		if names[i] == "" {
			return nil, errors.New("empty TLS key exchange group")
		}
		curve, err := CurveIDFromName(names[i])
		if err != nil {
			return nil, err
		}
		names[i] = opensslCurveNames[curve]
	}
	return names, nil
}

func NormalizeCurvePreferences(value string) (string, error) {
	names, err := CurveNamesFromString(value)
	if err != nil {
		return "", err
	}
	return strings.Join(names, ":"), nil
}

func TLSVersionValue(version string) (uint16, error) {
	switch strings.TrimSpace(version) {
	case "", "auto", "default":
		return 0, nil
	case "1.0", "TLS 1.0", "TLS10":
		return tls.VersionTLS10, nil
	case "1.1", "TLS 1.1", "TLS11":
		return tls.VersionTLS11, nil
	case "1.2", "TLS 1.2", "TLS12":
		return tls.VersionTLS12, nil
	case "1.3", "TLS 1.3", "TLS13":
		return tls.VersionTLS13, nil
	default:
		return 0, fmt.Errorf("unsupported TLS version: %s", version)
	}
}

// ValidateTLSPolicy checks the common policy that is rendered to both Go and
// OpenSSL implementations before any listener or client is replaced.
func ValidateTLSPolicy(minVersion, maxVersion string, cipherSuites, curvePreferences []string) error {
	minimum, err := TLSVersionValue(minVersion)
	if err != nil {
		return fmt.Errorf("invalid TLS minimum version: %w", err)
	}
	maximum, err := TLSVersionValue(maxVersion)
	if err != nil {
		return fmt.Errorf("invalid TLS maximum version: %w", err)
	}
	if maximum != 0 && minimum > maximum {
		return fmt.Errorf("TLS minimum version %s is greater than maximum version %s", minVersion, maxVersion)
	}

	secureSuites := make(map[string]uint16, len(tls.CipherSuites()))
	for _, suite := range tls.CipherSuites() {
		secureSuites[suite.Name] = suite.ID
	}
	insecureSuites := make(map[string]struct{}, len(tls.InsecureCipherSuites()))
	for _, suite := range tls.InsecureCipherSuites() {
		insecureSuites[suite.Name] = struct{}{}
	}
	for _, name := range cipherSuites {
		if _, ok := secureSuites[name]; ok {
			continue
		}
		if _, ok := insecureSuites[name]; ok {
			return fmt.Errorf("TLS cipher suite %s is insecure", name)
		}
		return fmt.Errorf("unsupported TLS cipher suite: %s", name)
	}
	if _, err := CurvePreferencesFromNames(curvePreferences); err != nil {
		return err
	}
	return nil
}
