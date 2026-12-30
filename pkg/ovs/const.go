package ovs

import (
	"fmt"
	"os"

	"github.com/kubeovn/kube-ovn/pkg/util"
)

func CmdSSLArgs() ([]string, error) {
	args := []string{
		"-C", util.SslCACert,
		"-p", util.SslKeyPath,
		"-c", util.SslCertPath,
	}

	groups, err := util.NormalizeCurvePreferences(os.Getenv("TLS_CURVE_PREFERENCES"))
	if err != nil {
		return nil, fmt.Errorf("invalid TLS_CURVE_PREFERENCES: %w", err)
	}
	if groups != "" {
		args = append(args, "--ssl-groups="+groups)
	}
	return args, nil
}
