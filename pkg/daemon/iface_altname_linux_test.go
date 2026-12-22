package daemon

import (
	"errors"
	"regexp"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

func TestLinkIndexByAltName(t *testing.T) {
	links := []netlink.Link{
		&netlink.Device{LinkAttrs: netlink.LinkAttrs{Index: 2, Name: "eth0"}},
		&netlink.Vlan{LinkAttrs: netlink.LinkAttrs{Index: 7, Name: "vlan100", AltNames: []string{"tunnel-net", "backup-net"}}},
	}
	exact := func(want string) func(string) bool {
		return func(name string) bool { return name == want }
	}

	for _, match := range []func(string) bool{
		exact("tunnel-net"),
		exact("backup-net"),
		regexp.MustCompile("(eth9)|(tunnel.*)").MatchString,
	} {
		index, ok := linkIndexByAltName(links, match)
		require.True(t, ok)
		require.Equal(t, 7, index)
	}

	// Primary names are matched separately, so they are not alternative names.
	for _, name := range []string{"vlan100", "eth0", "tunnel"} {
		_, ok := linkIndexByAltName(links, exact(name))
		require.False(t, ok, name)
	}
}

// Requires CAP_NET_ADMIN, e.g. `unshare -Urn go test ./pkg/daemon/`.
func TestFindInterfaceByAltName(t *testing.T) {
	const primary, short, long = "kovntest0", "kovn-alt", "kovn-alternative-name"
	link := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: primary}}
	if err := netlink.LinkAdd(link); errors.Is(err, unix.EPERM) {
		t.Skip("requires CAP_NET_ADMIN")
	} else {
		require.NoError(t, err)
	}
	t.Cleanup(func() { require.NoError(t, netlink.LinkDel(link)) })
	require.NoError(t, netlink.LinkAddAltName(link, short))
	require.NoError(t, netlink.LinkAddAltName(link, long))

	for _, name := range []string{primary, short, long, "missing0," + short, "kovn-al.*"} {
		iface, err := findInterface(name)
		require.NoError(t, err, name)
		require.Equal(t, primary, iface.Name, name)
	}

	_, err := findInterface("missing0")
	require.Error(t, err)

	const bridge = "br-kovntest0"
	br := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: bridge}}
	require.NoError(t, netlink.LinkAdd(br))
	t.Cleanup(func() { require.NoError(t, netlink.LinkDel(br)) })

	// A bridged NIC resolves to its bridge however it is referred to.
	mappings := map[string]string{primary: bridge}
	for _, name := range []string{primary, short, long, "kovn-al.*", bridge} {
		iface, err := findTunnelInterface(name, mappings)
		require.NoError(t, err, name)
		require.Equal(t, bridge, iface.Name, name)
	}
	iface, err := findTunnelInterface(short, nil)
	require.NoError(t, err)
	require.Equal(t, primary, iface.Name)
}
