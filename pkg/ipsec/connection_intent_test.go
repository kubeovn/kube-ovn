package ipsec

import (
	"encoding/json/v2"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kubeovn/kube-ovn/pkg/fileutil"
)

func connectionRuntimeFixture(t *testing.T) *runtimeManager {
	t.Helper()
	r := &runtimeManager{store: store{dir: t.TempDir()}, expected: runtimeConfiguration{NodeUID: "node-uid"}}
	p := &protectionOwner{store: r.store, reservation: protectionReservation{Version: 1, NodeUID: "node-uid", Lease: "node-lease", Mark: 759811, Reqid: 759811, ReqidSpan: protectionReqidSpan, Required: true, Indexes: [2]int{759801, 759809}}}
	require.NoError(t, p.save())
	return r
}

func TestConnectionSessionsDoNotReuseNamesAcrossRuntimeRestarts(t *testing.T) {
	r := connectionRuntimeFixture(t)
	first, err := r.prepareConnectionSession()
	require.NoError(t, err)
	second, err := r.prepareConnectionSession()
	require.NoError(t, err)
	require.NotEqual(t, first.Prefix, second.Prefix)
	require.NotEqual(t, first.intentPath(r.store), second.intentPath(r.store), "a restart cannot overwrite older ownership evidence")
	for _, session := range []*connectionSession{first, second} {
		path := filepath.Join(filepath.Dir(session.intentPath(r.store)), "session.json")
		data, err := readRegularFile(path)
		require.NoError(t, err)
		var saved connectionSession
		require.NoError(t, json.Unmarshal(data, &saved))
		require.Equal(t, *session, saved)
		info, err := os.Stat(path)
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
		require.Equal(t, "node-uid", saved.NodeUID)
		require.Equal(t, "node-lease", saved.Lease)
	}
}

func TestConnectionSessionRejectsUnboundLeaseAndSymlinkDirectory(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*testing.T, *runtimeManager)
	}{
		{"changed-node", func(_ *testing.T, r *runtimeManager) { r.expected.NodeUID = "replacement-uid" }},
		{"missing-identity", func(_ *testing.T, r *runtimeManager) { r.expected.NodeUID = "" }},
		{"missing-lease", func(t *testing.T, r *runtimeManager) {
			require.NoError(t, os.Remove(filepath.Join(r.store.dir, "protection.json")))
		}},
		{"symlink-directory", func(t *testing.T, r *runtimeManager) {
			require.NoError(t, os.Symlink(t.TempDir(), filepath.Join(r.store.dir, "connections")))
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := connectionRuntimeFixture(t)
			test.change(t, r)
			session, err := r.prepareConnectionSession()
			require.Error(t, err)
			require.Nil(t, session)
		})
	}
}

func TestConnectionIntentReqidMustBeOwnedByItsDirection(t *testing.T) {
	r, intent, name := saIntentFixture(t, "192.0.2.1", "192.0.2.2")
	session := intent.connectionSession
	base := session.Reqid
	write := func(t *testing.T, claimReqid uint32, connection string) {
		t.Helper()
		claim := intent.Connections[name]
		claim.Reqid = claimReqid
		intent.Connections = map[string]connectionClaim{connection: claim}
		data, err := json.Marshal(intent)
		require.NoError(t, err)
		require.NoError(t, fileutil.AtomicWriteFile(session.intentPath(r.store), data, 0o600))
	}
	out := name
	in := session.Prefix + "ovn-peer2-0-in-3"

	write(t, base+1, out)
	_, err := session.loadIntent(r.store)
	require.NoError(t, err, "the out connection takes the odd offset")
	write(t, base, in)
	_, err = session.loadIntent(r.store)
	require.NoError(t, err, "the in connection takes the even offset")
	for _, scenario := range []struct {
		name       string
		reqid      uint32
		connection string
	}{
		{"out-on-even-offset", base, out},
		{"in-on-odd-offset", base + 1, in},
		{"past-the-range", base + protectionReqidSpan, out},
		{"before-the-range", base - 1, out},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			write(t, scenario.reqid, scenario.connection)
			_, err := session.loadIntent(r.store)
			require.Error(t, err)
		})
	}
}

func TestConnectionSessionWithoutRangeKeepsTheSingleReqid(t *testing.T) {
	r, intent, name := saIntentFixture(t, "192.0.2.1", "192.0.2.2")
	legacy := intent.connectionSession
	legacy.ReqidSpan = 0
	intent.connectionSession = legacy
	claim := intent.Connections[name]
	claim.Reqid = legacy.Reqid
	intent.Connections = map[string]connectionClaim{name: claim}
	data, err := json.Marshal(intent)
	require.NoError(t, err)
	require.NoError(t, fileutil.AtomicWriteFile(legacy.intentPath(r.store), data, 0o600))
	_, err = legacy.loadIntent(r.store)
	require.NoError(t, err)
}

func TestConnectionSessionRequiresTheReqidRange(t *testing.T) {
	r := connectionRuntimeFixture(t)
	lease, err := r.store.loadProtection("node-uid")
	require.NoError(t, err)
	lease.ReqidSpan = 0
	require.NoError(t, (&protectionOwner{store: r.store, reservation: *lease}).save())
	session, err := r.prepareConnectionSession()
	require.Error(t, err)
	require.Nil(t, session)
}
