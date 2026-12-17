package ipsec

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

func TestProtectionReservationRejectsAliasesAndBypasses(t *testing.T) {
	const mark, reqid = uint32(0xab01), uint32(4000)
	for _, scenario := range []struct {
		name     string
		policies []netlink.XfrmPolicy
		states   []netlink.XfrmState
		allowed  bool
	}{
		{name: "empty", allowed: true},
		{name: "masked-policy-alias", policies: []netlink.XfrmPolicy{{Mark: &netlink.XfrmMark{Value: 0xab00, Mask: 0xffffff00}}}},
		{name: "template-reqid-alias", policies: []netlink.XfrmPolicy{{Tmpls: []netlink.XfrmPolicyTmpl{{Reqid: int(reqid)}}}}},
		{name: "state-reqid-alias", states: []netlink.XfrmState{{Reqid: int(reqid)}}},
		{name: "state-mark-alias", states: []netlink.XfrmState{{Mark: &netlink.XfrmMark{Value: mark, Mask: ^uint32(0)}}}},
		{name: "state-output-mark-alias", states: []netlink.XfrmState{{OutputMark: &netlink.XfrmMark{Value: mark, Mask: ^uint32(0)}}}},
		{name: "state-default-output-mark-alias", states: []netlink.XfrmState{{OutputMark: &netlink.XfrmMark{Value: mark}}}},
		{name: "state-disjoint-default-output-mark", states: []netlink.XfrmState{{OutputMark: &netlink.XfrmMark{Value: 1}}}, allowed: true},
		{name: "global-bypass", policies: []netlink.XfrmPolicy{{Dir: netlink.XFRM_DIR_OUT, Action: netlink.XFRM_POLICY_ALLOW}}},
		{name: "geneve-bypass", policies: []netlink.XfrmPolicy{{Dir: netlink.XFRM_DIR_OUT, Action: netlink.XFRM_POLICY_ALLOW, Proto: netlink.Proto(unix.IPPROTO_UDP), DstPort: 6081}}},
		{name: "vxlan-optional-esp", policies: []netlink.XfrmPolicy{{Dir: netlink.XFRM_DIR_OUT, Action: netlink.XFRM_POLICY_ALLOW, DstPort: 4789, Tmpls: []netlink.XfrmPolicyTmpl{{Proto: netlink.XFRM_PROTO_ESP, Optional: 1}}}}},
		{name: "required-esp", policies: []netlink.XfrmPolicy{{Dir: netlink.XFRM_DIR_OUT, Action: netlink.XFRM_POLICY_ALLOW, Tmpls: []netlink.XfrmPolicyTmpl{{Proto: netlink.XFRM_PROTO_ESP, Reqid: 123}}}}, allowed: true},
		{name: "unrelated-tcp", policies: []netlink.XfrmPolicy{{Dir: netlink.XFRM_DIR_OUT, Action: netlink.XFRM_POLICY_ALLOW, Proto: netlink.Proto(unix.IPPROTO_TCP)}}, allowed: true},
		{name: "unrelated-ike", policies: []netlink.XfrmPolicy{{Dir: netlink.XFRM_DIR_OUT, Action: netlink.XFRM_POLICY_ALLOW, DstPort: 500}}, allowed: true},
		{name: "disjoint-marked-bypass", policies: []netlink.XfrmPolicy{{Dir: netlink.XFRM_DIR_OUT, Action: netlink.XFRM_POLICY_ALLOW, Mark: &netlink.XfrmMark{Value: 1, Mask: ^uint32(0)}}}, allowed: true},
		{name: "unrelated-block", policies: []netlink.XfrmPolicy{{Dir: netlink.XFRM_DIR_OUT, Action: netlink.XFRM_POLICY_BLOCK}}, allowed: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			require.Equal(t, scenario.allowed, protectionAvailable(mark, reqid, protectionReqidSpan, scenario.policies, scenario.states))
		})
	}
	require.False(t, protectionAvailable(0, reqid, protectionReqidSpan, nil, nil))
	require.False(t, protectionAvailable(mark, 0, protectionReqidSpan, nil, nil))
}

func TestProtectionReqidRangeOwnership(t *testing.T) {
	lease := protectionReservation{Reqid: 4000, ReqidSpan: protectionReqidSpan}
	require.True(t, lease.ownsReqid(4000))
	require.True(t, lease.ownsReqid(4000+protectionReqidSpan-1))
	require.False(t, lease.ownsReqid(3999))
	require.False(t, lease.ownsReqid(4000+protectionReqidSpan), "the first reqid past the range is foreign")
	legacy := protectionReservation{Reqid: 4000}
	require.True(t, legacy.ownsReqid(4000))
	require.False(t, legacy.ownsReqid(4001))
}

func TestProtectionAvailableRefusesAnyReqidInsideTheRange(t *testing.T) {
	const mark, base = uint32(0xab01), uint32(4000)
	const span = uint32(protectionReqidSpan)
	for _, reqid := range []int{int(base), int(base) + 1, int(base+span) - 1} {
		require.False(t, protectionAvailable(mark, base, span, nil, []netlink.XfrmState{{Reqid: reqid}}), "state %d", reqid)
		require.False(t, protectionAvailable(mark, base, span, []netlink.XfrmPolicy{{Tmpls: []netlink.XfrmPolicyTmpl{{Reqid: reqid}}}}, nil), "template %d", reqid)
	}
	foreign := []netlink.XfrmPolicy{{Tmpls: []netlink.XfrmPolicyTmpl{{Reqid: int(base + span)}}}}
	require.True(t, protectionAvailable(mark, base, span, foreign, []netlink.XfrmState{{Reqid: int(base) - 1}}))
	require.False(t, protectionAvailable(mark, 1<<31-span+1, span, nil, nil), "the range must stay inside 31 bits")
}

func legacyOwner(t *testing.T) (store, *protectionOwner) {
	t.Helper()
	s := store{dir: t.TempDir()}
	owner := &protectionOwner{store: s, reservation: protectionReservation{Version: 1, NodeUID: "node-uid", Lease: "legacy-lease", Mark: 123, Reqid: 4000, Required: true, Indexes: [2]int{9, 17}}}
	require.NoError(t, owner.save())
	return s, owner
}

func TestLegacyLeaseExtendsWhenTheRestOfTheRangeIsFree(t *testing.T) {
	s, owner := legacyOwner(t)
	// The legacy connections still use the base reqid: that reqid is not a conflict.
	require.NoError(t, owner.extendLegacyRange(nil, []netlink.XfrmState{{Reqid: 4000}}))
	require.Equal(t, uint32(protectionReqidSpan), owner.reservation.ReqidSpan)
	reloaded, err := s.loadProtection("node-uid")
	require.NoError(t, err)
	require.Equal(t, owner.reservation, *reloaded, "the lease token and indexes are unchanged")
}

func TestLegacyLeaseRefusesBusyRangeWithoutWriting(t *testing.T) {
	s, owner := legacyOwner(t)
	before, err := os.ReadFile(filepath.Join(s.dir, "protection.json"))
	require.NoError(t, err)
	busyState := []netlink.XfrmState{{Reqid: 4000 + 7}}
	busyPolicy := []netlink.XfrmPolicy{{Tmpls: []netlink.XfrmPolicyTmpl{{Reqid: 4000 + protectionReqidSpan - 1}}}}
	require.Error(t, owner.extendLegacyRange(nil, busyState))
	require.Error(t, owner.extendLegacyRange(busyPolicy, nil))
	require.Zero(t, owner.reservation.ReqidSpan)
	after, err := os.ReadFile(filepath.Join(s.dir, "protection.json"))
	require.NoError(t, err)
	require.Equal(t, before, after, "a refused extension must not persist")

	top := &protectionOwner{store: s, reservation: protectionReservation{Version: 1, NodeUID: "node-uid", Lease: "legacy-lease", Mark: 123, Reqid: 1<<31 - 100}}
	require.Error(t, top.extendLegacyRange(nil, nil), "no room under 2^31")
}

func TestRefusedLegacyExtensionStillAllowsDisable(t *testing.T) {
	_, owner := legacyOwner(t)
	busy := []netlink.XfrmState{{Reqid: 4000 + 7}}
	require.Error(t, owner.extendLegacyRange(nil, busy))
	require.Zero(t, owner.reservation.ReqidSpan, "the lease keeps its single reqid")
	// Disable checks the live inventory with the single-reqid lease: the guards
	// are present and no state or template uses the base reqid.
	guards := []netlink.XfrmPolicy{*owner.guard(0, owner.reservation.Indexes[0]), *owner.guard(1, owner.reservation.Indexes[1])}
	require.NoError(t, drainedInventory(owner.reservation, "boot-id", nil, nil, guards))
}

func TestProtectionStorageRejectsInvalidReqidRanges(t *testing.T) {
	for _, scenario := range []struct {
		name  string
		reqid uint32
		span  uint32
	}{
		{"unknown-span", 4000, 1000},
		{"range-past-31-bits", 1<<31 - 100, protectionReqidSpan},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			s := store{dir: t.TempDir()}
			owner := &protectionOwner{store: s, reservation: protectionReservation{Version: 1, NodeUID: "node-uid", Lease: "lease", Mark: 123, Reqid: scenario.reqid, ReqidSpan: scenario.span, Required: true}}
			require.NoError(t, owner.save())
			_, err := s.loadProtection("node-uid")
			require.Error(t, err)
		})
	}
}

func TestProtectionStorageRejectsInvalidOwnerOrSymlink(t *testing.T) {
	for _, scenario := range []string{"valid", "version", "node", "lease", "mark", "reqid", "large-reqid", "negative-index", "large-index", "wrong-direction", "symlink"} {
		t.Run(scenario, func(t *testing.T) {
			s := store{dir: t.TempDir()}
			owner := &protectionOwner{store: s, reservation: protectionReservation{Version: 1, NodeUID: "node-uid", Lease: "fixture-lease", Mark: 123, Reqid: 456, Required: true, Indexes: [2]int{9, 17}}}
			switch scenario {
			case "version":
				owner.reservation.Version = 2
			case "node":
				owner.reservation.NodeUID = "replaced-node-uid"
			case "lease":
				owner.reservation.Lease = ""
			case "mark":
				owner.reservation.Mark = 0
			case "reqid":
				owner.reservation.Reqid = 0
			case "large-reqid":
				owner.reservation.Reqid = 1 << 31
			case "negative-index":
				owner.reservation.Indexes[0] = -1
			case "large-index":
				if ^uint(0)>>32 == 0 {
					t.Skip("requires a 64-bit policy index fixture")
				}
				index := uint64(1<<32 + 1)
				owner.reservation.Indexes[0] = int(index)
			case "wrong-direction":
				owner.reservation.Indexes[0] = 10
			}
			require.NoError(t, owner.save())
			if scenario == "symlink" {
				path := filepath.Join(s.dir, "protection.json")
				require.NoError(t, os.Rename(path, path+".target"))
				require.NoError(t, os.Symlink(path+".target", path))
			}
			loaded, err := s.loadProtection("node-uid")
			if scenario == "valid" {
				require.NoError(t, err)
				require.Equal(t, owner.reservation, *loaded)
			} else {
				require.Error(t, err)
				require.Nil(t, loaded)
			}
		})
	}
}

func TestProtectionReadbackRejectsPreemptingAllow(t *testing.T) {
	const mark = uint32(123)
	for _, scenario := range []struct {
		name     string
		policy   netlink.XfrmPolicy
		bypassed bool
	}{
		{name: "unmarked-allow", policy: netlink.XfrmPolicy{Dir: netlink.XFRM_DIR_OUT, Action: netlink.XFRM_POLICY_ALLOW}, bypassed: true},
		{name: "own-mark-allow", policy: netlink.XfrmPolicy{Dir: netlink.XFRM_DIR_OUT, Action: netlink.XFRM_POLICY_ALLOW, Mark: &netlink.XfrmMark{Value: mark, Mask: ^uint32(0)}}, bypassed: true},
		{name: "disjoint-mark", policy: netlink.XfrmPolicy{Dir: netlink.XFRM_DIR_OUT, Action: netlink.XFRM_POLICY_ALLOW, Mark: &netlink.XfrmMark{Value: 456, Mask: ^uint32(0)}}},
		{name: "own-required-esp", policy: netlink.XfrmPolicy{Dir: netlink.XFRM_DIR_OUT, Action: netlink.XFRM_POLICY_ALLOW, Mark: &netlink.XfrmMark{Value: mark, Mask: ^uint32(0)}, Tmpls: []netlink.XfrmPolicyTmpl{{Proto: netlink.XFRM_PROTO_ESP}}}},
		{name: "own-optional-esp", policy: netlink.XfrmPolicy{Dir: netlink.XFRM_DIR_OUT, Action: netlink.XFRM_POLICY_ALLOW, Mark: &netlink.XfrmMark{Value: mark, Mask: ^uint32(0)}, Tmpls: []netlink.XfrmPolicyTmpl{{Proto: netlink.XFRM_PROTO_ESP, Optional: 1}}}, bypassed: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			require.Equal(t, scenario.bypassed, protectionBypassed(mark, scenario.policy))
		})
	}
}

func TestReleasedLegacyLeaseIsReplacedByARangeOnEnable(t *testing.T) {
	released := protectionReservation{Version: 1, NodeUID: "node-uid", Lease: "legacy-lease", Mark: 123, Reqid: 4000, Released: true}
	require.True(t, replacesReleasedLegacy(released))
	armed := released
	armed.Released, armed.Required = false, true
	require.False(t, replacesReleasedLegacy(armed), "an armed legacy lease is extended, not replaced")
	ranged := released
	ranged.ReqidSpan = protectionReqidSpan
	require.False(t, replacesReleasedLegacy(ranged))

	fresh, err := newProtectionReservation("node-uid", nil, nil)
	require.NoError(t, err)
	require.Equal(t, uint32(protectionReqidSpan), fresh.ReqidSpan)
	require.NotEqual(t, released.Lease, fresh.Lease, "the replacement is a new lease token")
	require.False(t, fresh.Released)
	require.True(t, fresh.validRange())
}
