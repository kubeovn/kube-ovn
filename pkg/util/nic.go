package util

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

const (
	nicNameHashLength   = 12
	nicNameMaxLength    = 15
	nicNameSuffixLength = 2
)

// GenerateNicName returns deterministic host and container interface names.
// Legacy names are preserved for inputs that the previous generator could handle.
func GenerateNicName(containerID, ifName string) (string, string) {
	if ifName == "eth0" {
		if len(containerID) >= nicNameMaxLength-nicNameSuffixLength-1 {
			prefix := containerID[:nicNameMaxLength-nicNameSuffixLength-1]
			return prefix + "_h", prefix + "_c"
		}
		return generateHashedNicName(containerID, ifName)
	}

	normalizedName := ifName
	// KubeVirt v1.0.0 uses 14-character interface names beginning with "pod".
	// Only the middle seven characters distinguish its network interfaces.
	if strings.HasPrefix(ifName, "pod") && len(ifName) == 14 {
		normalizedName = ifName[3 : len(ifName)-4]
	}

	prefixLength := nicNameMaxLength - nicNameSuffixLength - 1 - len(normalizedName)
	if prefixLength < 0 || len(containerID) < prefixLength {
		return generateHashedNicName(containerID, ifName)
	}

	prefix := containerID[:prefixLength]
	return prefix + "_" + normalizedName + "_h", prefix + "_" + normalizedName + "_c"
}

func generateHashedNicName(containerID, ifName string) (string, string) {
	sum := sha256.Sum256([]byte(containerID + "\x00" + ifName))
	prefix := hex.EncodeToString(sum[:])[:nicNameHashLength]
	return prefix + "_h", prefix + "_c"
}
