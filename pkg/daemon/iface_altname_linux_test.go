package daemon

import (
	"errors"
	"net"
	"regexp"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/kubeovn/kube-ovn/pkg/util"
)

func TestLinkIndexByAltName(t *testing.T) {
	links := []netlink.Link{
		&netlink.Device{Index: 2, Name: "eth0"},
		&netlink.Vlan{Index: 7, Name: "vlan100", AltNames: []string{"tunnel-net", "backup-net"}},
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

// fakeAltNames gives the loopback interface the alternative names, so the lookup
// can be tested without CAP_NET_ADMIN.
func fakeAltNames(t *testing.T, names ...string) {
	t.Helper()
	lo, err := net.InterfaceByName("lo")
	require.NoError(t, err)
	fakeListLinks(t, []netlink.Link{&netlink.Device{Index: lo.Index, Name: lo.Name, AltNames: names}}, nil)
}

func fakeListLinks(t *testing.T, links []netlink.Link, err error) {
	t.Helper()
	original := listLinks
	listLinks = func() ([]netlink.Link, error) { return links, err }
	t.Cleanup(func() { listLinks = original })
}

func TestFindInterfaceFallsBackToAltName(t *testing.T) {
	fakeAltNames(t, "tunnel-net")
	for _, name := range []string{"tunnel-net", "missing0,tunnel-net", "tunnel.*"} {
		iface, err := findInterface(name)
		require.NoError(t, err, name)
		require.Equal(t, "lo", iface.Name, name)
	}
	_, err := findInterface("missing0")
	require.Error(t, err)
}

func TestFindInterfaceByAltNameErrors(t *testing.T) {
	anyName := func(string) bool { return true }

	fakeListLinks(t, nil, errors.New("list failed"))
	require.Nil(t, findInterfaceByAltName(anyName))

	// The link disappeared between the listing and the lookup.
	fakeListLinks(t, []netlink.Link{&netlink.Device{Index: 1 << 30, AltNames: []string{"tunnel-net"}}}, nil)
	require.Nil(t, findInterfaceByAltName(anyName))
}

func TestFindTunnelInterface(t *testing.T) {
	fakeAltNames(t, "tunnel-net")

	iface, err := findTunnelInterface("tunnel-net", nil)
	require.NoError(t, err)
	require.Equal(t, "lo", iface.Name)

	iface, err = findTunnelInterface("nic0", map[string]string{"nic0": "lo"})
	require.NoError(t, err)
	require.Equal(t, "lo", iface.Name)

	// The mapping applies to the primary name behind an altname.
	_, err = findTunnelInterface("tunnel-net", map[string]string{"lo": "br-missing0"})
	require.ErrorContains(t, err, "br-missing0")

	_, err = findTunnelInterface("missing0", nil)
	require.Error(t, err)
}

func TestInitNicConfigResolvesTunnelAltName(t *testing.T) {
	fakeAltNames(t, "tunnel-net")

	for name, wantErr := range map[string]string{
		// Loopback addresses are never used, which shows the altname was resolved.
		"tunnel-net": "has no valid IP address",
		"missing0":   "network interface missing0 not exist",
	} {
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name:        "node1",
			Annotations: map[string]string{util.TunnelInterfaceAnnotation: name},
		}}
		config := &Configuration{NodeName: node.Name, KubeClient: fake.NewClientset(node)}
		require.ErrorContains(t, config.initNicConfig(nil), wantErr, name)
	}
}

// Requires CAP_NET_ADMIN, e.g. `unshare -Urn go test ./pkg/daemon/`.
func TestFindInterfaceByAltName(t *testing.T) {
	const primary, short, long = "kovntest0", "kovn-alt", "kovn-alternative-name"
	link := &netlink.Dummy{Name: primary}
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
	br := &netlink.Dummy{Name: bridge}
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
