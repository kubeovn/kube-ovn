package ipsec

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"github.com/kubeovn/kube-ovn/pkg/fileutil"
)

// protectionReqidSpan is the number of reqids a lease reserves. strongSwan
// maps a kernel ACQUIRE to the first trap with the same reqid, and a fixed
// reqid is only sound when each CHILD_SA configuration is instantiated once.
// Every owned connection therefore gets its own reqid inside the range: the
// in connection base+2n, the out connection base+2n+1.
const protectionReqidSpan = 1 << 16

// protectionReservation is an exclusive node-local mark/reqid lease. It is
// not an SA ownership ledger: an SA using these values alone is not deletable.
// Reqid is the base of the range [Reqid, Reqid+span). A lease written before
// ranges has ReqidSpan 0 and owns only Reqid itself.
type protectionReservation struct {
	Version   int    `json:"version"`
	NodeUID   string `json:"nodeUID"`
	Lease     string `json:"lease"`
	Mark      uint32 `json:"mark"`
	Reqid     uint32 `json:"reqid"`
	ReqidSpan uint32 `json:"reqidSpan,omitzero"`
	Required  bool   `json:"required,omitzero"`
	Released  bool   `json:"released,omitzero"`
	Indexes   [2]int `json:"indexes"`
}

func (r protectionReservation) span() uint32 {
	if r.ReqidSpan == 0 {
		return 1
	}
	return r.ReqidSpan
}

// ownsReqid reports whether a kernel reqid belongs to this lease's range.
func (r protectionReservation) ownsReqid(reqid int) bool {
	return int64(reqid) >= int64(r.Reqid) && int64(reqid) < int64(r.Reqid)+int64(r.span())
}

// validRange accepts the legacy single-reqid lease and the current range, and
// never a range that leaves the 31-bit reqid space.
func (r protectionReservation) validRange() bool {
	return (r.ReqidSpan == 0 || r.ReqidSpan == protectionReqidSpan) && uint64(r.Reqid)+uint64(r.span()) <= 1<<31
}

type protectionOwner struct {
	store       store
	reservation protectionReservation
	kernel      *netlink.Handle
}

func (s store) loadProtection(nodeUID string) (*protectionReservation, error) {
	data, err := readRegularFile(filepath.Join(s.dir, "protection.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var reservation protectionReservation
	if err := json.Unmarshal(data, &reservation); err != nil {
		return nil, err
	}
	if reservation.Version != 1 || reservation.NodeUID == "" || reservation.NodeUID != nodeUID || reservation.Lease == "" || reservation.Mark == 0 || reservation.Reqid == 0 || !reservation.validRange() || reservation.Required && reservation.Released {
		return nil, errors.New("IPsec protection reservation is invalid or belongs to a different Node UID")
	}
	for _, index := range reservation.Indexes {
		if index < 0 || uint64(index) > 1<<32-1 || index != 0 && index&7 != int(netlink.XFRM_DIR_OUT) {
			return nil, errors.New("IPsec protection reservation has an invalid policy index")
		}
	}
	return &reservation, nil
}

func (p *protectionOwner) save() error {
	data, err := json.Marshal(p.reservation)
	if err != nil {
		return err
	}
	return fileutil.AtomicWriteFile(filepath.Join(p.store.dir, "protection.json"), data, 0o600)
}

// prepareProtection requires the existing node owner lock. A fresh lease must
// be disjoint from the kernel inventory before its intent is persisted. Other
// privileged writers must not reuse a lease; they are outside the owner lock.
// It never widens a legacy lease: only the enable path does, through
// extendLegacyRange, so cleanup and disable keep working on a single reqid.
func prepareProtection(s store, nodeUID string, kernel *netlink.Handle) (*protectionOwner, error) {
	if nodeUID == "" || kernel == nil {
		return nil, errors.New("IPsec protection requires a Node UID and kernel handle")
	}
	reservation, err := s.loadProtection(nodeUID)
	if err != nil {
		return nil, err
	}
	p := &protectionOwner{store: s, kernel: kernel}
	if reservation != nil && !replacesReleasedLegacy(*reservation) {
		p.reservation = *reservation
		return p, nil
	}
	policies, states, err := inventoryXFRM(kernel)
	if err != nil {
		return nil, fmt.Errorf("inventory XFRM before protection reservation: %w", err)
	}
	fresh, err := newProtectionReservation(nodeUID, policies, states)
	if err != nil {
		return nil, err
	}
	p.reservation = fresh
	if err := p.save(); err != nil {
		return nil, err
	}
	return p, nil
}

// replacesReleasedLegacy reports a released lease written before reqid ranges.
// Its guards and SAs are gone, so the next enable reserves a fresh range lease.
func replacesReleasedLegacy(reservation protectionReservation) bool {
	return reservation.ReqidSpan == 0 && reservation.Released && !reservation.Required
}

// newProtectionReservation draws a mark and a reqid range that are free in the
// kernel inventory. The caller persists the result.
func newProtectionReservation(nodeUID string, policies []netlink.XfrmPolicy, states []netlink.XfrmState) (protectionReservation, error) {
	for range 64 {
		var data [8]byte
		if _, err := rand.Read(data[:]); err != nil {
			return protectionReservation{}, err
		}
		mark := binary.BigEndian.Uint32(data[:4])
		// Base in [1, 2^31-span]: the whole range stays inside 31 bits.
		reqid := 1 + binary.BigEndian.Uint32(data[4:])%(1<<31-protectionReqidSpan)
		if !protectionAvailable(mark, reqid, protectionReqidSpan, policies, states) {
			continue
		}
		return protectionReservation{Version: 1, NodeUID: nodeUID, Lease: rand.Text(), Mark: mark, Reqid: reqid, ReqidSpan: protectionReqidSpan}, nil
	}
	return protectionReservation{}, errors.New("cannot reserve IPsec protection without conflicting with existing XFRM resources")
}

func inventoryXFRM(kernel *netlink.Handle) ([]netlink.XfrmPolicy, []netlink.XfrmState, error) {
	policies, err := kernel.XfrmPolicyList(netlink.FAMILY_ALL)
	if err != nil {
		return nil, nil, err
	}
	// State key material stays transient and is never logged or persisted.
	states, err := kernel.XfrmStateList(netlink.FAMILY_ALL)
	if err != nil {
		return nil, nil, err
	}
	return policies, states, nil
}

// reqidRangeBusy reports whether a policy template or a state uses a reqid in
// [base, base+span), other than allowed. Zero is never a reserved reqid.
func reqidRangeBusy(base, span uint32, allowed int, policies []netlink.XfrmPolicy, states []netlink.XfrmState) bool {
	busy := func(reqid int) bool {
		return reqid != allowed && int64(reqid) >= int64(base) && int64(reqid) < int64(base)+int64(span)
	}
	for _, policy := range policies {
		for _, template := range policy.Tmpls {
			if busy(template.Reqid) {
				return true
			}
		}
	}
	for _, state := range states {
		if busy(state.Reqid) {
			return true
		}
	}
	return false
}

// extendLegacyRange widens a lease written before reqid ranges. It runs only on
// the enable path. The legacy connections still use the base reqid, so only the
// rest of the new range must be free. A refused extension leaves the lease
// unchanged: disabling IPsec still works on it, and the next enable replaces the
// released lease with a fresh range. The Lease token is unchanged while the
// lease is extended, so receipts stay valid.
func (p *protectionOwner) extendLegacyRange(policies []netlink.XfrmPolicy, states []netlink.XfrmState) error {
	base := p.reservation.Reqid
	if uint64(base)+protectionReqidSpan > 1<<31 {
		return errors.New("IPsec protection lease has no room for a reqid range: disable IPsec, then enable it again")
	}
	if reqidRangeBusy(base, protectionReqidSpan, int(base), policies, states) {
		return errors.New("IPsec protection reqid range is busy: disable IPsec, then enable it again")
	}
	p.reservation.ReqidSpan = protectionReqidSpan
	return p.save()
}

// protectionAvailable requires the whole range [base, base+span) to be free.
func protectionAvailable(mark, base, span uint32, policies []netlink.XfrmPolicy, states []netlink.XfrmState) bool {
	if mark == 0 || base == 0 || span == 0 || uint64(base)+uint64(span) > 1<<31 || reqidRangeBusy(base, span, 0, policies, states) {
		return false
	}
	for _, policy := range policies {
		if policy.Mark != nil {
			if mark&policy.Mark.Mask == policy.Mark.Value&policy.Mark.Mask {
				return false
			}
			continue
		}
		if protectionBypassed(mark, policy) {
			return false
		}
	}
	for _, state := range states {
		if state.Mark != nil && mark&state.Mark.Mask == state.Mark.Value&state.Mark.Mask {
			return false
		}
		if state.OutputMark != nil {
			// netlink represents an output mask of 0xffffffff as zero. An
			// input policy/state mask of zero retains its kernel meaning.
			mask := state.OutputMark.Mask
			if mask == 0 {
				mask = ^uint32(0)
			}
			if mark&mask == state.OutputMark.Value&mask {
				return false
			}
		}
	}
	return true
}

// A higher-priority allow can preempt the guard even when the guard itself is
// intact. Only a required ESP template prevents protected tunnel plaintext.
func protectionBypassed(mark uint32, policy netlink.XfrmPolicy) bool {
	if policy.Dir != netlink.XFRM_DIR_OUT || policy.Action != netlink.XFRM_POLICY_ALLOW || policy.Proto != 0 && policy.Proto != netlink.Proto(unix.IPPROTO_UDP) || policy.DstPort != 0 && policy.DstPort != 6081 && policy.DstPort != 4789 {
		return false
	}
	if policy.Mark != nil && mark&policy.Mark.Mask != policy.Mark.Value&policy.Mark.Mask {
		return false
	}
	for _, template := range policy.Tmpls {
		if template.Proto == netlink.XFRM_PROTO_ESP && template.Optional == 0 {
			return false
		}
	}
	return true
}

func (p *protectionOwner) guard(family, index int) *netlink.XfrmPolicy {
	ip, bits := net.IPv4zero, 32
	if family == 1 {
		ip, bits = net.IPv6zero, 128
	}
	return &netlink.XfrmPolicy{
		Src: new(net.IPNet{IP: ip, Mask: net.CIDRMask(0, bits)}), Dst: new(net.IPNet{IP: ip, Mask: net.CIDRMask(0, bits)}),
		Dir: netlink.XFRM_DIR_OUT, Action: netlink.XFRM_POLICY_BLOCK, Priority: 1<<31 - 1,
		Mark: &netlink.XfrmMark{Value: p.reservation.Mark, Mask: ^uint32(0)}, Index: index,
	}
}

func sameGuard(actual, expected *netlink.XfrmPolicy) bool {
	return actual != nil && actual.Src != nil && actual.Dst != nil && actual.Src.String() == expected.Src.String() && actual.Dst.String() == expected.Dst.String() &&
		actual.Dir == expected.Dir && actual.Action == expected.Action && actual.Priority == expected.Priority &&
		actual.Mark != nil && *actual.Mark == *expected.Mark && actual.Proto == 0 && actual.SrcPort == 0 && actual.DstPort == 0 &&
		actual.Ifid == 0 && actual.Ifindex == 0 && len(actual.Tmpls) == 0 && actual.Index > 0 && actual.Index&7 == int(netlink.XFRM_DIR_OUT) && (expected.Index == 0 || actual.Index == expected.Index)
}

func (p *protectionOwner) readGuard(expected *netlink.XfrmPolicy) (*netlink.XfrmPolicy, error) {
	family := netlink.FAMILY_V4
	if expected.Src.IP.To4() == nil {
		family = netlink.FAMILY_V6
	}
	// XfrmPolicyGet currently parses with FAMILY_ALL, which turns an IPv6
	// wildcard selector into IPv4. A family-filtered dump preserves the
	// selector's actual family and never normalizes a conflicting policy.
	policies, err := p.kernel.XfrmPolicyList(family)
	if err != nil {
		return nil, err
	}
	for _, policy := range policies {
		if expected.Index != 0 {
			if policy.Index == expected.Index {
				return &policy, nil
			}
			continue
		}
		if policy.Src != nil && policy.Dst != nil && policy.Src.String() == expected.Src.String() && policy.Dst.String() == expected.Dst.String() &&
			policy.Dir == expected.Dir && policy.Proto == expected.Proto && policy.SrcPort == expected.SrcPort && policy.DstPort == expected.DstPort &&
			policy.Ifid == expected.Ifid && policy.Ifindex == expected.Ifindex && policy.Mark != nil && *policy.Mark == *expected.Mark {
			return &policy, nil
		}
	}
	return nil, unix.ENOENT
}

// arm persists protection intent before installing either family. It never
// removes protection on normal exit or overwrites a conflicting policy. The
// caller may expose the mark to OVN only after both readbacks succeed.
func (p *protectionOwner) arm() error {
	p.reservation.Required = true
	p.reservation.Released = false
	if err := p.save(); err != nil {
		return err
	}
	// Recheck on recovery and every Arm, not just initial lease allocation.
	// This detects a bypass introduced between Prepare and Arm or while the
	// owner was stopped. Other privileged writers still cannot be serialized.
	policies, err := p.kernel.XfrmPolicyList(netlink.FAMILY_ALL)
	if err != nil {
		return fmt.Errorf("inventory XFRM policies before arming protection: %w", err)
	}
	for _, policy := range policies {
		if protectionBypassed(p.reservation.Mark, policy) {
			return errors.New("IPsec protection is preempted by an existing tunnel bypass policy")
		}
	}
	for family, index := range p.reservation.Indexes {
		guard := p.guard(family, index)
		actual, err := p.readGuard(guard)
		if errors.Is(err, unix.ENOENT) {
			// A missing policy, including after a host reboot, gets a fresh
			// kernel index. Persist the pending insertion for crash recovery.
			p.reservation.Indexes[family] = 0
			if err := p.save(); err != nil {
				return err
			}
			guard.Index = 0
			if err := p.kernel.XfrmPolicyAdd(guard); err != nil {
				return fmt.Errorf("install IPsec protection guard: %w", err)
			}
			actual, err = p.readGuard(guard)
		}
		if err != nil {
			return fmt.Errorf("read IPsec protection guard: %w", err)
		}
		if !sameGuard(actual, guard) {
			return errors.New("IPsec protection guard conflicts with an existing kernel policy")
		}
		p.reservation.Indexes[family] = actual.Index
		if err := p.save(); err != nil {
			return err
		}
	}
	return nil
}

// verify is read-only: probes must never repair a missing guard and then report
// the stale receipt as proof that it had remained installed.
func (p *protectionOwner) verify() error {
	if !p.reservation.Required {
		return errors.New("IPsec protection is not required")
	}
	policies, err := p.kernel.XfrmPolicyList(netlink.FAMILY_ALL)
	if err != nil {
		return err
	}
	for _, policy := range policies {
		if protectionBypassed(p.reservation.Mark, policy) {
			return errors.New("IPsec protection is preempted by an existing tunnel bypass policy")
		}
	}
	for family, index := range p.reservation.Indexes {
		if index == 0 {
			return errors.New("IPsec protection has no confirmed kernel index")
		}
		guard := p.guard(family, index)
		actual, err := p.readGuard(guard)
		if err != nil {
			return err
		}
		if !sameGuard(actual, guard) {
			return errors.New("IPsec protection guard conflicts with an existing kernel policy")
		}
	}
	return nil
}

// release removes only the two guards belonging to this durable lease. It is
// called after the controller has entered Release and the OVS identity/output
// references have already been removed. Any readback failure leaves Required
// and the remaining guard intact for retry.
func (p *protectionOwner) release() error {
	if !p.reservation.Required {
		return nil
	}
	if err := p.verify(); err != nil {
		return err
	}
	for family, index := range p.reservation.Indexes {
		if err := p.kernel.XfrmPolicyDel(p.guard(family, index)); err != nil && !errors.Is(err, unix.ENOENT) {
			return err
		}
		policies, err := p.kernel.XfrmPolicyList(map[int]int{0: netlink.FAMILY_V4, 1: netlink.FAMILY_V6}[family])
		if err != nil {
			return err
		}
		for _, policy := range policies {
			if sameGuard(&policy, p.guard(family, index)) {
				return errors.New("IPsec protection guard remains after release")
			}
		}
	}
	p.reservation.Required = false
	p.reservation.Released = true
	p.reservation.Indexes = [2]int{}
	if err := p.save(); err != nil {
		return err
	}
	return nil
}
