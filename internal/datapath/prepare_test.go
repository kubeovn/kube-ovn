package datapath

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

func TestPrepare(t *testing.T) {
	s := Config{Run: t.TempDir(), Data: t.TempDir()}
	var families []string
	lookup := func(name string) (*netlink.GenlFamily, error) {
		families = append(families, name)
		return &netlink.GenlFamily{Name: name}, nil
	}
	for range 2 {
		families = nil
		if err := s.prepare(lookup); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(families, []string{"ovs_datapath", "ovs_vport", "ovs_flow", "ovs_packet"}) {
			t.Fatalf("unexpected OVS family lookups: %v", families)
		}
		for _, path := range []string{s.Run, s.Data} {
			info, err := os.Stat(path)
			if err != nil || info.Mode()&(os.ModeSticky|os.ModePerm) != os.ModeSticky|0o770 {
				t.Fatalf("mount %s: %v, %v", path, info, err)
			}
		}
	}
	s.Data = filepath.Join(s.Run, "missing")
	if err := s.prepare(lookup); !os.IsNotExist(err) {
		t.Fatalf("missing mount: %v", err)
	}
}

func TestPrepareKernelFailure(t *testing.T) {
	for _, tc := range []struct {
		family string
		err    error
	}{
		{"ovs_datapath", unix.ENOENT},
		{"ovs_flow", unix.EPERM},
	} {
		t.Run(tc.family, func(t *testing.T) {
			s := Config{Run: t.TempDir(), Data: t.TempDir()}
			err := s.prepare(func(name string) (*netlink.GenlFamily, error) {
				if name == tc.family {
					return nil, tc.err
				}
				return &netlink.GenlFamily{Name: name}, nil
			})
			if !errors.Is(err, tc.err) || !strings.Contains(err.Error(), tc.family) {
				t.Fatalf("expected error for %s: %v", tc.family, err)
			}
			if strings.Contains(err.Error(), "modprobe openvswitch") != (tc.err == unix.ENOENT) {
				t.Fatalf("unexpected remediation: %v", err)
			}
			for _, path := range []string{s.Run, s.Data} {
				info, err := os.Stat(path)
				if err != nil || info.Mode()&os.ModeSticky != 0 {
					t.Fatalf("mount changed before kernel check: %s: %v, %v", path, info, err)
				}
			}
		})
	}
}
