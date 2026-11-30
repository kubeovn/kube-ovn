package daemon

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestProviderBridgePorts(t *testing.T) {
	t.Parallel()

	require.Empty(t, providerBridgePorts(""))
	require.Equal(t, []string{"eth0", "br-underlay-vlan20"}, providerBridgePorts("eth0\nbr-underlay-vlan20"))
}
