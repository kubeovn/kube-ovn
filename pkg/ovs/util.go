package ovs

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"k8s.io/klog/v2"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

var addressSetNameRegex = regexp.MustCompile(`^[a-zA-Z_.][a-zA-Z_.0-9]*$`)

// PodNameToPortName return the ovn port name for a given pod
func PodNameToPortName(pod, namespace, provider string) string {
	if provider == util.OvnProvider {
		return fmt.Sprintf("%s.%s", pod, namespace)
	}
	return fmt.Sprintf("%s.%s.%s", pod, namespace, provider)
}

func GetLocalnetName(subnet string) string {
	return "localnet." + subnet
}

func trimCommandOutput(raw []byte) string {
	return strings.Trim(strings.TrimSpace(string(raw)), `"`)
}

func splitNonEmptyLines(output string) []string {
	lines := strings.Split(output, "\n")
	result := make([]string, 0, len(lines))
	for _, line := range lines {
		if line = strings.TrimSpace(line); line != "" {
			result = append(result, line)
		}
	}
	return result
}

func LogicalRouterPortName(lr, ls string) string {
	return fmt.Sprintf("%s-%s", lr, ls)
}

func LogicalSwitchPortName(lr, ls string) string {
	return fmt.Sprintf("%s-%s", ls, lr)
}

func GetSgPortGroupName(sgName string) string {
	if sgName == "" {
		return ""
	}
	return strings.ReplaceAll("ovn.sg."+sgName, "-", ".")
}

// GetSgDenyPortGroupName returns the name of the port group that drops and
// logs the traffic that no rule allows, for the ports of a security group
// that logs denied traffic. Security group names cannot contain '_', so the
// name never collides with the port group of another security group.
func GetSgDenyPortGroupName(sgName string) string {
	if sgName == "" {
		return ""
	}
	return GetSgPortGroupName(sgName) + "_deny"
}

func GetSgV4AssociatedName(sgName string) string {
	return strings.ReplaceAll(fmt.Sprintf("ovn.sg.%s.associated.v4", sgName), "-", ".")
}

func GetSgV6AssociatedName(sgName string) string {
	return strings.ReplaceAll(fmt.Sprintf("ovn.sg.%s.associated.v6", sgName), "-", ".")
}

// parseIpv6RaConfigs parses the ipv6 ra config,
// return default Ipv6RaConfigs when raw="",
// the raw config's format is: address_mode=dhcpv6_stateful,max_interval=30,min_interval=5,send_periodic=true,
// list values such as route_info and dnssl are comma separated too: route_info=HIGH-fd00::/64,LOW-fd01::/64
func parseIpv6RaConfigs(raw string) map[string]string {
	// return default Ipv6RaConfigs
	if len(raw) == 0 {
		return map[string]string{
			"address_mode":  "dhcpv6_stateful",
			"max_interval":  "30",
			"min_interval":  "5",
			"send_periodic": "true",
		}
	}

	Ipv6RaConfigs := make(map[string]string)

	// trim blank
	raw = strings.ReplaceAll(raw, " ", "")
	// lastKey is the key of the last accepted option, a field without "="
	// is the next item of its value, e.g. route_info=HIGH-fd00::/64,LOW-fd01::/64
	var lastKey string
	for option := range strings.SplitSeq(raw, ",") {
		if !strings.Contains(option, "=") {
			if lastKey != "" && option != "" {
				Ipv6RaConfigs[lastKey] += "," + option
			}
			continue
		}
		lastKey = ""
		kv := strings.Split(option, "=")
		// TODO: ignore invalidate option, maybe need further validation
		if len(kv) != 2 || len(kv[0]) == 0 || len(kv[1]) == 0 {
			continue
		}
		Ipv6RaConfigs[kv[0]] = kv[1]
		lastKey = kv[0]
	}

	return Ipv6RaConfigs
}

// getIpv6Prefix get ipv6 prefix from networks
func getIpv6Prefix(networks []string) []string {
	ipv6Prefix := make([]string, 0, len(networks))
	for _, network := range networks {
		if kubeovnv1.ProtocolIPv6 == util.CheckProtocol(network) {
			ipv6Prefix = append(ipv6Prefix, strings.Split(network, "/")[1])
		}
	}

	return ipv6Prefix
}

// buildDHCPv4Options constructs the DHCP options string for ipv4
func buildDHCPv4Options(options, gateway, mac string, mtu int, necessaryOptions []string) map[string]string {
	if len(options) == 0 {
		return map[string]string{
			"lease_time": "3600",
			"router":     gateway,
			"server_id":  "169.254.0.254",
			"server_mac": mac,
			"mtu":        strconv.Itoa(mtu),
		}
	}

	parsedOptions := parseDHCPOptions(options)
	for _, opt := range necessaryOptions {
		if _, ok := parsedOptions[opt]; !ok {
			switch opt {
			case "lease_time":
				parsedOptions[opt] = "3600"
			case "router":
				parsedOptions[opt] = gateway
			case "server_id":
				parsedOptions[opt] = "169.254.0.254"
			case "server_mac":
				parsedOptions[opt] = mac
			case "mtu":
				parsedOptions[opt] = strconv.Itoa(mtu)
			}
		}
	}

	return parsedOptions
}

// BuildDHCPv4Options returns the normalized DHCPv4 option map used by OVN.
// It is exported so generic controller table helpers can share the exact
// option defaults without depending on an OVNNbClient method.
func BuildDHCPv4Options(options, gateway, mac string, mtu int, necessaryOptions []string) map[string]string {
	return buildDHCPv4Options(options, gateway, mac, mtu, necessaryOptions)
}

// buildDHCPv6Options constructs the DHCP options string for ipv6
func buildDHCPv6Options(options, mac string, necessaryOptions []string) map[string]string {
	if len(options) == 0 {
		return map[string]string{
			"server_id": mac,
		}
	}

	parsedOptions := parseDHCPOptions(options)
	for _, opt := range necessaryOptions {
		if _, ok := parsedOptions[opt]; !ok {
			if opt == "server_id" {
				parsedOptions[opt] = mac
			}
		}
	}

	return parsedOptions
}

// BuildDHCPv6Options returns the normalized DHCPv6 option map used by OVN.
func BuildDHCPv6Options(options, mac string, necessaryOptions []string) map[string]string {
	return buildDHCPv6Options(options, mac, necessaryOptions)
}

// formatDHCPOptions converts the parsed options map into a string format
// e.g. dns_server="{8.8.8.8,8.8.4.4}", lease_time="3600", mtu="1500", router="192.168.80.1", server_id="169.254.0.254", server_mac="5e:4e:e7:48:3d:7d"
func formatDHCPOptions(options map[string]string) string {
	var sb strings.Builder
	for k, v := range options {
		if sb.Len() > 0 {
			sb.WriteString(",")
		}
		if k == "dns_server" {
			v = strings.ReplaceAll(v, ",", ";")
		}
		fmt.Fprintf(&sb, "%s=%s", k, v)
	}
	return sb.String()
}

// splitDHCPOptions splits the raw option string on commas,
// commas inside braces are part of the value and do not split,
// e.g. router=10.0.0.1,classless_static_route={10.0.0.0/24,10.0.0.1}
func splitDHCPOptions(raw string) []string {
	var options []string
	depth, start := 0, 0
	for i, c := range raw {
		switch c {
		case '{':
			depth++
		case '}':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				options = append(options, raw[start:i])
				start = i + 1
			}
		}
	}
	if depth != 0 {
		// unbalanced braces, fall back to a plain split so that a malformed
		// value does not swallow the options following it
		return strings.Split(raw, ",")
	}
	return append(options, raw[start:])
}

// parseDHCPOptions parses dhcp options,
// the raw option's format is: server_id=192.168.123.50,server_mac=00:00:00:08:0a:11
func parseDHCPOptions(raw string) map[string]string {
	// return default Ipv6RaConfigs
	if len(raw) == 0 {
		return nil
	}

	dhcpOpt := make(map[string]string)

	// trim blank
	raw = strings.ReplaceAll(raw, " ", "")
	for _, option := range splitDHCPOptions(raw) {
		kv := strings.Split(option, "=")
		// TODO: ignore invalidate option, maybe need further validation
		if len(kv) != 2 || len(kv[0]) == 0 || len(kv[1]) == 0 {
			continue
		}
		if kv[0] == "dns_server" {
			kv[1] = strings.ReplaceAll(kv[1], ";", ",")
		}
		dhcpOpt[kv[0]] = kv[1]
	}

	return dhcpOpt
}

// ParseDHCPOptions parses an OVN DHCP option string into its model form.
func ParseDHCPOptions(raw string) map[string]string {
	return parseDHCPOptions(raw)
}

func matchAddressSetName(asName string) bool {
	return addressSetNameRegex.MatchString(asName)
}

type ACLMatch interface {
	Match() (string, error)
	String() string
}

type AndACLMatch struct {
	matches []ACLMatch
}

func NewAndACLMatch(matches ...ACLMatch) ACLMatch {
	return AndACLMatch{
		matches: matches,
	}
}

// Rule generate acl match like 'ip4.src == $test.allow.as && ip4.src != $test.except.as && 12345 <= tcp.dst <= 12500 && outport == @ovn.sg.test_sg && ip'
func (m AndACLMatch) Match() (string, error) {
	var matches []string
	for _, r := range m.matches {
		match, err := r.Match()
		if err != nil {
			klog.Error(err)
			return "", fmt.Errorf("generate match %s: %w", match, err)
		}

		matches = append(matches, match)
	}

	return strings.Join(matches, " && "), nil
}

func (m AndACLMatch) String() string {
	match, _ := m.Match()
	return match
}

type OrACLMatch struct {
	matches []ACLMatch
}

func NewOrACLMatch(matches ...ACLMatch) ACLMatch {
	return OrACLMatch{
		matches: matches,
	}
}

// Match generate acl match like '(ip4.src==10.250.0.0/16 && ip4.dst==10.244.0.0/16) || (ip4.src==10.244.0.0/16 && ip4.dst==10.250.0.0/16)'
func (m OrACLMatch) Match() (string, error) {
	var matches []string
	for _, specification := range m.matches {
		match, err := specification.Match()
		if err != nil {
			klog.Error(err)
			return "", fmt.Errorf("generate match %s: %w", match, err)
		}

		// has more than one rule
		if strings.Contains(match, "&&") || strings.Contains(match, "||") {
			match = "(" + match + ")"
		}

		matches = append(matches, match)
	}

	return strings.Join(matches, " || "), nil
}

func (m OrACLMatch) String() string {
	match, _ := m.Match()
	return match
}

type aclMatch struct {
	key      string
	value    string
	maxValue string
	effect   string
}

func NewACLMatch(key, effect, value, maxValue string) ACLMatch {
	return aclMatch{
		key:      key,
		effect:   effect,
		value:    value,
		maxValue: maxValue,
	}
}

// Match generate acl match like
// 'ip4.src == $test.allow.as'
// or 'ip4.src != $test.except.as'
// or '12345 <= tcp.dst <= 12500'
// or 'tcp.dst == 13500'
// or 'outport == @ovn.sg.test_sg && ip'
func (m aclMatch) Match() (string, error) {
	// key must exist at least
	if len(m.key) == 0 {
		return "", errors.New("acl rule key is required")
	}

	// like 'ip'
	if len(m.effect) == 0 || len(m.value) == 0 {
		return m.key, nil
	}

	// like 'tcp.dst == 13500' or 'ip4.src == $test.allow.as'
	if len(m.maxValue) == 0 {
		return fmt.Sprintf("%s %s %s", m.key, m.effect, m.value), nil
	}

	// like '12345 <= tcp.dst <= 12500'
	return fmt.Sprintf("%s %s %s %s %s", m.value, m.effect, m.key, m.effect, m.maxValue), nil
}

func (m aclMatch) String() string {
	rule, _ := m.Match()
	return rule
}

type groupACLMatch struct {
	match ACLMatch
}

func NewGroupACLMatch(match ACLMatch) ACLMatch {
	return groupACLMatch{
		match: match,
	}
}

func (m groupACLMatch) Match() (string, error) {
	match, err := m.match.Match()
	if err != nil {
		return "", err
	}
	return "(" + match + ")", nil
}

func (m groupACLMatch) String() string {
	match, _ := m.Match()
	return match
}
