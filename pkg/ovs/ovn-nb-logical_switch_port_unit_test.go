package ovs

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBuildLogicalSwitchPortMACOnly(t *testing.T) {
	const mac = "02:00:00:4a:45:11"

	lsp := buildLogicalSwitchPort(
		"vm.ns.mac101.ns.ovn",
		"mac101",
		"",
		mac,
		"vm",
		"ns",
		true,
		"",
		"",
		false,
		nil,
		"",
	)

	require.Equal(t, []string{mac, "unknown"}, lsp.Addresses)
	require.Empty(t, lsp.PortSecurity)
}
