package main

import (
	"fmt"
	"strings"
)

const ipv4Pattern = `(?:(?:[01]?\d{1,2}|2[0-4]\d|25[0-5])\.){3}(?:[01]?\d{1,2}|2[0-4]\d|25[0-5])`

// ipv6Pattern allows the same group counts with a hexadecimal or dotted tail.
// The dotted tail occupies the space of two hexadecimal groups.
func ipv6Pattern() string {
	const group = `[0-9A-Fa-f]{1,4}`
	patterns := []string{
		`(?:` + group + `:){7}` + group,
		`(?:` + group + `:){6}` + ipv4Pattern,
	}
	for left := range 8 {
		prefix := "::"
		if left > 0 {
			prefix = fmt.Sprintf("(?:%s:){%d}:", group, left)
		}
		// "::" must replace at least one group, leaving at most seven explicit groups.
		if left == 7 {
			patterns = append(patterns, prefix)
			continue
		}
		patterns = append(patterns, fmt.Sprintf("%s(?:(?:%s:){0,%d}%s)?", prefix, group, 6-left, group))
		if left <= 5 {
			patterns = append(patterns, fmt.Sprintf("%s(?:%s:){0,%d}%s", prefix, group, 5-left, ipv4Pattern))
		}
	}
	return "(?:" + strings.Join(patterns, "|") + ")"
}

func ipv4MappedPattern() string {
	const zeroGroup = `(?:0{1,4}:)`
	prefixes := []string{zeroGroup + "{5}", "::" + zeroGroup + "{0,4}"}
	for left := 1; left <= 4; left++ {
		prefixes = append(prefixes, fmt.Sprintf("%s{%d}:%s{0,%d}", zeroGroup, left, zeroGroup, 4-left))
	}
	return "(?:" + strings.Join(prefixes, "|") + `)[fF]{4}:(?:[0-9A-Fa-f]{1,4}:[0-9A-Fa-f]{1,4}|` + ipv4Pattern + ")"
}

// Use OpenAPI alternatives so the composite formats also work on Kubernetes
// versions without the CEL IP and CIDR libraries.
func addAddressValidations(validations map[string]map[string]map[string]any) {
	ipv6 := ipv6Pattern()
	// IPAM classifies IPv4-mapped addresses as IPv4.
	mapped := ipv4MappedPattern()
	ipv4 := "(?:" + ipv4Pattern + "|" + mapped + ")"
	const rangeSeparator = `\.\.`
	singleIP := []map[string]any{{"format": "ipv4"}, {"format": "ipv6"}}
	poolAddress := map[string]any{
		"anyOf": append(singleIP,
			map[string]any{"format": "cidr"},
			map[string]any{"pattern": "^" + ipv4 + rangeSeparator + ipv4 + "$"},
			map[string]any{
				"pattern": "^" + ipv6 + rangeSeparator + ipv6 + "$",
				"not":     map[string]string{"pattern": "^" + mapped + rangeSeparator + "|" + rangeSeparator + mapped + "$"},
			},
		),
	}
	validations["ippools"] = map[string]map[string]any{"spec.ips[]": poolAddress}

	dualStack := map[string]any{
		"anyOf": append(singleIP,
			map[string]any{"pattern": "^" + ipv4 + "," + ipv6 + "$"},
			map[string]any{"pattern": "^" + ipv6 + "," + ipv4 + "$"},
		),
		"not": map[string]string{"pattern": "^" + ipv4 + "," + ipv4 + "$"},
	}
	validations["vpc-egress-gateways"]["spec.externalIPs[]"] = dualStack
	validations["vpc-egress-gateways"]["spec.internalIPs[]"] = dualStack

	withPrefix := `\s*(?:` + ipv4Pattern + `(?:/(?:[0-9]|[12][0-9]|3[0-2]))?|` +
		ipv6 + `(?:/(?:[0-9]|[1-9][0-9]|1[01][0-9]|12[0-8]))?)\s*`
	validations["vpcs"]["spec.bfdPort.ip"] = map[string]any{
		"anyOf": []map[string]string{
			{"format": "cidr"},
			{"pattern": "^(?:" + withPrefix + "(?:," + withPrefix + ")*)?$"},
		},
	}
}
