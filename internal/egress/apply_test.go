package egress

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/google/nftables"
	"github.com/mdlayher/netlink"
	"github.com/mdlayher/netlink/nltest"
	"golang.org/x/sys/unix"

	"github.com/kubeovn/kube-ovn/v2/internal/model"
)

func checkRule(t *testing.T, b *batch, chain string, parts ...expressions) int {
	t.Helper()
	want := slices.Concat(parts...)
	for i, rule := range b.rules[chain] {
		for j := 0; j+len(want) <= len(rule); j++ {
			if reflect.DeepEqual(rule[j:j+len(want)], want) {
				return i
			}
		}
	}
	t.Fatalf("missing expression group in %s: %v", chain, want)
	return -1
}

func TestRejectedBatch(t *testing.T) {
	b := startBatch()
	b.rule(classifyChain, deny())
	sends := 0
	conn, err := nftables.New(nftables.WithTestDial(func(messages []netlink.Message) ([]netlink.Message, error) {
		if len(messages) == 0 {
			return nil, nil
		}
		sends++
		const nft = unix.NFNL_SUBSYS_NFTABLES << 8
		want := []netlink.HeaderType{
			unix.NFNL_MSG_BATCH_BEGIN, nft | unix.NFT_MSG_NEWTABLE, nft | unix.NFT_MSG_DELTABLE,
			nft | unix.NFT_MSG_NEWTABLE, nft | unix.NFT_MSG_NEWCHAIN, nft | unix.NFT_MSG_NEWRULE, unix.NFNL_MSG_BATCH_END,
		}
		var got []netlink.HeaderType
		for _, msg := range messages {
			got = append(got, msg.Header.Type)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("transaction messages %v, want %v", got, want)
		}
		return nltest.Error(int(unix.EINVAL), messages[len(messages)-2:])
	}))
	if err != nil {
		t.Fatal(err)
	}
	if err := b.flush(t.Context(), conn); !errors.Is(err, unix.EINVAL) || sends != 1 {
		t.Fatalf("rejected rule: %v after %d sends", err, sends)
	}
}

func TestNftTransaction(t *testing.T) {
	var got *batch
	commit := func(b *batch, _ context.Context) error { got = b; return nil }
	ctx := t.Context()
	if err := apply(ctx, model.Snapshot{}, commit); err != nil || got == nil || len(got.rules) > 0 {
		t.Fatalf("obsolete nft rules: %v", err)
	}
	s := testGateway()
	s.Segments[0].VRF = "lo"
	s.Segments[0].Table = 1001
	s.Segments[0].Egress.SNAT.Backend = "Host"
	if err := apply(ctx, s, commit); err == nil || !strings.Contains(err.Error(), "does not own table") {
		t.Fatalf("invalid VRF: %v", err)
	}
	checkRule(t, got, classifyChain, input("eg-c"), deny())
	checkRule(t, got, classifyChain, meta(metaSDIFName, []byte("eg-c\x00")), deny())
	checkRule(t, got, classifyChain, output("eg-c"), deny())
	rejected := errors.New("rejected")
	if err := apply(ctx, model.Snapshot{}, func(*batch, context.Context) error { return rejected }); !errors.Is(err, rejected) {
		t.Fatalf("nft failure: %v", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	got = nil
	if err := apply(canceled, s, commit); !errors.Is(err, context.Canceled) || got != nil {
		t.Fatalf("cancelled transaction: %v", err)
	}
	if err := startBatch().commit(canceled); err != context.Canceled {
		t.Fatalf("expected a single cancellation error before opening the socket, got %v", err)
	}
}
