package util

import (
	"strings"
	"testing"
)

func TestGenerateNicNamePreservesLegacyNames(t *testing.T) {
	t.Parallel()

	containerID := strings.Repeat("a", 64)
	tests := []struct {
		name      string
		ifName    string
		host      string
		container string
	}{
		{
			name:      "default interface",
			ifName:    "eth0",
			host:      containerID[:12] + "_h",
			container: containerID[:12] + "_c",
		},
		{
			name:      "named interface",
			ifName:    "net1",
			host:      containerID[:8] + "_net1_h",
			container: containerID[:8] + "_net1_c",
		},
		{
			name:      "KubeVirt interface",
			ifName:    "pod1234567net1",
			host:      containerID[:5] + "_1234567_h",
			container: containerID[:5] + "_1234567_c",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			host, container := GenerateNicName(containerID, tt.ifName)
			if host != tt.host || container != tt.container {
				t.Fatalf("GenerateNicName() = (%q, %q), want (%q, %q)", host, container, tt.host, tt.container)
			}
		})
	}
}

func TestGenerateNicNameFitsLinuxInterfaceLimit(t *testing.T) {
	t.Parallel()

	containerIDs := []string{"short", strings.Repeat("a", 12), strings.Repeat("a", 64)}
	for _, containerID := range containerIDs {
		for ifNameLength := 1; ifNameLength <= nicNameMaxLength; ifNameLength++ {
			ifName := strings.Repeat("n", ifNameLength)
			host, container := GenerateNicName(containerID, ifName)
			if len(host) > nicNameMaxLength || len(container) > nicNameMaxLength {
				t.Fatalf("GenerateNicName(%q, %q) produced overlong names: %q, %q", containerID, ifName, host, container)
			}
			if host == container {
				t.Fatalf("GenerateNicName(%q, %q) returned identical names %q", containerID, ifName, host)
			}
		}
	}
}

func TestGenerateNicNameHashesPreviouslyPanickingEth0Inputs(t *testing.T) {
	t.Parallel()

	for length := 8; length < 12; length++ {
		containerID := strings.Repeat("a", length)
		host, _ := GenerateNicName(containerID, "eth0")
		if host == containerID[:8]+"_eth0_h" {
			t.Fatalf("GenerateNicName(%q, %q) used the colliding legacy format %q", containerID, "eth0", host)
		}

		if length == 8 {
			continue
		}
		otherHost, _ := GenerateNicName(strings.Repeat("a", 8)+strings.Repeat("b", length-8), "eth0")
		if otherHost == host {
			t.Fatalf("short container IDs with the same eight-byte prefix produced the same name %q", host)
		}
	}
}

func TestGenerateNicNameHashIsStableAndDistinct(t *testing.T) {
	t.Parallel()

	containerID := strings.Repeat("a", 64)
	ifName := strings.Repeat("n", nicNameMaxLength)
	host, container := GenerateNicName(containerID, ifName)
	if host != "fb085767684b_h" || container != "fb085767684b_c" {
		t.Fatalf("GenerateNicName() = (%q, %q), want stable names", host, container)
	}
	if nextHost, nextContainer := GenerateNicName(containerID, ifName); nextHost != host || nextContainer != container {
		t.Fatalf("GenerateNicName() is not deterministic: got (%q, %q), then (%q, %q)", host, container, nextHost, nextContainer)
	}

	otherHost, _ := GenerateNicName(strings.Repeat("b", 64), ifName)
	if otherHost == host {
		t.Fatalf("different container IDs produced the same hashed host interface name %q", host)
	}

	sameContainerOtherHost, _ := GenerateNicName(containerID, strings.Repeat("m", nicNameMaxLength))
	if sameContainerOtherHost == host {
		t.Fatalf("different interface names produced the same hashed host interface name %q", host)
	}
}
