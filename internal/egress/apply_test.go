package egress

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kubeovn/kube-ovn/v2/internal/model"
)

func TestGatewayCleanupObjects(t *testing.T) {
	s := testGateway()
	g := names(s, s.Segments[0])
	s.Segments = append(s.Segments, s.Segments[0])
	if !slices.Equal(Switches(s), []string{g.inside, g.outside}) || !slices.Equal(Routers(s), []string{g.router}) {
		t.Fatalf("gateway cleanup: %v, %v", Switches(s), Routers(s))
	}
	s.Segments[0].Egress.SNAT.Backend = "Host"
	if len(Switches(s))+len(Routers(s)) != 0 {
		t.Fatal("host backend claimed OVN gateway objects")
	}
}

func TestNftTransaction(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	nft := filepath.Join(dir, "nft")
	out := filepath.Join(dir, "rules")
	t.Setenv("NFT_OUTPUT", out)
	script := `#!/bin/sh
[ "$1" = -f ] && [ "$2" = - ] || exit 2
/bin/cat > "$NFT_OUTPUT"
`
	if err := os.WriteFile(nft, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	read := func() string {
		t.Helper()
		data, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	ctx := t.Context()
	if err := Apply(ctx, model.Snapshot{}); err != nil || read() != removeTable {
		t.Fatalf("obsolete nft rules: %v", err)
	}
	s := testGateway()
	s.Segments[0].VRF = "lo"
	s.Segments[0].Table = 1001
	s.Segments[0].Egress.SNAT.Backend = "Host"
	if err := Apply(ctx, s); err == nil || !strings.Contains(err.Error(), "does not own table") {
		t.Fatalf("gateway with invalid VRF: %v", err)
	}
	rules := read()
	for _, guard := range []string{`iifname "eg-c" counter drop`, `oifname "eg-c" counter drop`} {
		if !strings.Contains(rules, guard) {
			t.Fatalf("missing barrier %s", guard)
		}
	}
	if err := os.WriteFile(nft, []byte("#!/bin/sh\necho rejected >&2\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := Apply(ctx, model.Snapshot{}); err == nil || !strings.Contains(err.Error(), "rejected") {
		t.Fatalf("nft failure: %v", err)
	}
}
