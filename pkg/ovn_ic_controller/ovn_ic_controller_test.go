package ovn_ic_controller

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOVNICSSLArgs(t *testing.T) {
	t.Setenv("TLS_CURVE_PREFERENCES", " X25519, X25519MLKEM768 ")

	args, err := ovnICSSLArgs()
	require.NoError(t, err)
	require.Equal(t, []string{"--ovn-ic-ssl-groups=X25519:X25519MLKEM768"}, args)
}

func TestOVNICSSLArgsRejectsInvalidGroups(t *testing.T) {
	t.Setenv("TLS_CURVE_PREFERENCES", "not-a-group")

	_, err := ovnICSSLArgs()
	require.Error(t, err)
}
