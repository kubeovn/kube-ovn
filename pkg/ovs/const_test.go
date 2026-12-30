package ovs

import (
	"crypto/tls"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kubeovn/kube-ovn/pkg/util"
)

func TestCmdSSLArgs(t *testing.T) {
	t.Setenv("TLS_CURVE_PREFERENCES", " X25519, X25519MLKEM768 ")

	args, err := CmdSSLArgs()
	require.NoError(t, err)
	require.Equal(t, []string{
		"-C", util.SslCACert,
		"-p", util.SslKeyPath,
		"-c", util.SslCertPath,
		"--ssl-groups=X25519:" + tls.X25519MLKEM768.String(),
	}, args)
}

func TestCmdSSLArgsRejectsInvalidGroups(t *testing.T) {
	t.Setenv("TLS_CURVE_PREFERENCES", "not-a-group")

	_, err := CmdSSLArgs()
	require.Error(t, err)
}
