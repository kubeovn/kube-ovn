package frr

import (
	"crypto/sha256"
	_ "embed"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"text/template"
	"time"

	"k8s.io/klog/v2"
)

//go:embed frr-egw.conf.tmpl
var frrConfigTemplate string

//go:embed frr-daemons.conf
var frrDaemonsConfig string

type Config struct {
	LocalASN           string
	PeerASN            string
	RouterID           string
	Neighbours         []string
	VNI                string
	RouteTargets       []string
	EnableEVPN         bool
	Password           string //nolint:gosec // BGP password is runtime configuration, not a hardcoded secret.
	HoldTime           string
	KeepaliveTime      string
	ConnectTime        string
	EbgpMultiHop       bool
	ReturnPrefixesIPv4 []string
	ReturnPrefixesIPv6 []string
	EVPNRD             string
}

func (c Config) HasReturnPrefixes() bool {
	return len(c.ReturnPrefixesIPv4)+len(c.ReturnPrefixesIPv6) != 0
}

func (c Config) NeighboursForFamily(family int) []string {
	peers := slices.Clone(c.Neighbours)
	return slices.DeleteFunc(peers, func(peer string) bool {
		ip, err := netip.ParseAddr(peer)
		return err != nil || ip.Is4() != (family == 4)
	})
}

func CmdMain() {
	if err := renderFRRConfig(); err != nil {
		klog.Fatalf("failed to render FRR config: %v", err)
	}
	klog.Info("FRR configuration rendered successfully")
}

func renderFRRConfig() error {
	config := Config{
		LocalASN: os.Getenv("LOCAL_ASN"),
		PeerASN:  os.Getenv("PEER_ASN"),
		RouterID: os.Getenv("ROUTER_ID"),
		VNI:      os.Getenv("VNI"),
	}

	if neighbours := os.Getenv("NEIGHBOURS"); neighbours != "" {
		config.Neighbours = strings.Split(neighbours, ",")
		for i := range config.Neighbours {
			config.Neighbours[i] = strings.TrimSpace(config.Neighbours[i])
		}
	}

	if routeTargets := os.Getenv("ROUTE_TARGETS"); routeTargets != "" {
		config.RouteTargets = strings.Split(routeTargets, ",")
		for i := range config.RouteTargets {
			config.RouteTargets[i] = strings.TrimSpace(config.RouteTargets[i])
		}
	}

	config.EnableEVPN = config.VNI != ""

	var err error
	if config.ReturnPrefixesIPv4, err = readReturnPrefixes("BGP_RETURN_PREFIXES_IPV4", true); err != nil {
		return err
	}
	if config.ReturnPrefixesIPv6, err = readReturnPrefixes("BGP_RETURN_PREFIXES_IPV6", false); err != nil {
		return err
	}

	config.Password = os.Getenv("BGP_PASSWORD")
	if holdTime := os.Getenv("BGP_HOLD_TIME"); holdTime != "" {
		seconds, err := parseDurationToSeconds(holdTime)
		if err != nil {
			return fmt.Errorf("failed to parse BGP_HOLD_TIME %q: %w", holdTime, err)
		}
		config.HoldTime = seconds
	}
	if keepaliveTime := os.Getenv("BGP_KEEPALIVE_TIME"); keepaliveTime != "" {
		seconds, err := parseDurationToSeconds(keepaliveTime)
		if err != nil {
			return fmt.Errorf("failed to parse BGP_KEEPALIVE_TIME %q: %w", keepaliveTime, err)
		}
		config.KeepaliveTime = seconds
	}
	if connectTime := os.Getenv("BGP_CONNECT_TIME"); connectTime != "" {
		seconds, err := parseDurationToSeconds(connectTime)
		if err != nil {
			return fmt.Errorf("failed to parse BGP_CONNECT_TIME %q: %w", connectTime, err)
		}
		config.ConnectTime = seconds
	}
	if ebgpMultiHop := os.Getenv("BGP_EBGP_MULTIHOP"); ebgpMultiHop != "" {
		config.EbgpMultiHop = ebgpMultiHop == "true"
	}

	if config.RouterID == "" {
		config.RouterID = routerIDForPodIP(getFirstPodIP())
		if config.RouterID == "" {
			return errors.New("ROUTER_ID not set and unable to determine pod IP")
		}
	}
	if config.EnableEVPN && config.HasReturnPrefixes() {
		config.EVPNRD, err = evpnRouteDistinguisher(config.LocalASN, getFirstPodIP())
		if err != nil {
			return err
		}
	}

	if err := validateConfig(&config); err != nil {
		return fmt.Errorf("invalid configuration: %w", err)
	}

	if err := os.MkdirAll("/etc/frr", 0o755); err != nil {
		return fmt.Errorf("failed to create /etc/frr directory: %w", err)
	}

	if err := renderTemplateToFile(frrConfigTemplate, "/etc/frr/frr.conf", config); err != nil {
		return fmt.Errorf("failed to render frr.conf: %w", err)
	}

	if err := os.WriteFile("/etc/frr/daemons", []byte(frrDaemonsConfig), 0o600); err != nil {
		return fmt.Errorf("failed to write daemons config: %w", err)
	}

	f, err := os.OpenFile("/etc/frr/vtysh.conf", os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("failed to touch vtysh.conf: %w", err)
	}
	f.Close()

	return nil
}

func evpnRouteDistinguisher(asn, podIP string) (string, error) {
	addr, err := netip.ParseAddr(podIP)
	if err != nil || addr.Zone() != "" || addr.Is4In6() {
		return "", fmt.Errorf("invalid Pod IP %q for EVPN route distinguisher", podIP)
	}
	var id uint32
	if addr.Is4() {
		id = binary.BigEndian.Uint32(addr.AsSlice())
	} else {
		sum := sha256.Sum256(addr.AsSlice())
		id = binary.BigEndian.Uint32(sum[:4])
	}
	return fmt.Sprintf("%s:%d", asn, id), nil
}

func readReturnPrefixes(name string, ipv4 bool) ([]string, error) {
	value := os.Getenv(name)
	if value == "" {
		return nil, nil
	}
	var prefixes []string
	for raw := range strings.SplitSeq(value, ",") {
		prefix, err := netip.ParsePrefix(raw)
		if err != nil || prefix.Addr().Is4In6() || prefix.Addr().Is4() != ipv4 || prefix.Bits() == 0 {
			return nil, fmt.Errorf("invalid return prefix %q in %s", raw, name)
		}
		prefixes = append(prefixes, prefix.Masked().String())
	}
	return prefixes, nil
}

func validateConfig(config *Config) error {
	if config.LocalASN == "" {
		return errors.New("LOCAL_ASN is required")
	}
	if _, err := strconv.ParseUint(config.LocalASN, 10, 32); err != nil {
		return fmt.Errorf("LOCAL_ASN must be a valid uint32: %w", err)
	}

	if config.PeerASN == "" {
		return errors.New("PEER_ASN is required")
	}
	if _, err := strconv.ParseUint(config.PeerASN, 10, 32); err != nil {
		return fmt.Errorf("PEER_ASN must be a valid uint32: %w", err)
	}

	if config.RouterID == "" {
		return errors.New("ROUTER_ID is required")
	}
	if routerID, err := netip.ParseAddr(config.RouterID); err != nil || !routerID.Is4() {
		return errors.New("ROUTER_ID must be a valid IPv4 address")
	}

	if len(config.Neighbours) == 0 {
		return errors.New("NEIGHBOURS is required")
	}
	for _, neighbour := range config.Neighbours {
		if net.ParseIP(neighbour) == nil {
			return fmt.Errorf("invalid neighbour IP: %s", neighbour)
		}
	}

	if config.VNI != "" {
		if _, err := strconv.ParseUint(config.VNI, 10, 32); err != nil {
			return fmt.Errorf("VNI must be a valid uint32: %w", err)
		}
		if len(config.RouteTargets) == 0 {
			return errors.New("ROUTE_TARGETS is required when VNI is set")
		}
	}
	if config.EnableEVPN && config.HasReturnPrefixes() && config.EVPNRD == "" {
		return errors.New("EVPN_RD is required for shared VIP advertisements")
	}

	return nil
}

func renderTemplateToFile(templateContent, outputPath string, data any) error {
	tmpl, err := template.New("frr").Parse(templateContent)
	if err != nil {
		return fmt.Errorf("failed to parse template: %w", err)
	}

	f, err := os.OpenFile(outputPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o640)
	if err != nil {
		return fmt.Errorf("failed to create file %s: %w", outputPath, err)
	}
	defer f.Close()

	if err := tmpl.Execute(f, data); err != nil {
		return fmt.Errorf("failed to execute template: %w", err)
	}

	return nil
}

func getFirstPodIP() string {
	var ipv6 string
	for candidate := range strings.SplitSeq(os.Getenv("POD_IPS"), ",") {
		addr, err := netip.ParseAddr(candidate)
		if err != nil {
			continue
		}
		if addr.Is4() {
			return addr.String()
		}
		if ipv6 == "" {
			ipv6 = addr.String()
		}
	}
	if podIP := os.Getenv("POD_IP"); podIP != "" {
		return podIP
	}
	if ipv6 != "" {
		return ipv6
	}

	addrs, err := net.InterfaceAddrs()
	if err != nil {
		klog.Errorf("failed to get interface addresses: %v", err)
		return ""
	}

	for _, addr := range addrs {
		if ipNet, ok := addr.(*net.IPNet); ok && !ipNet.IP.IsLoopback() {
			if ipNet.IP.To4() != nil {
				return ipNet.IP.String()
			}
		}
	}

	return ""
}

func routerIDForPodIP(podIP string) string {
	addr, err := netip.ParseAddr(podIP)
	if err != nil {
		return ""
	}
	if addr.Unmap().Is4() {
		return addr.Unmap().String()
	}
	// BGP uses a 32-bit identifier even with an IPv6 transport.
	sum := sha256.Sum256(addr.AsSlice())
	return netip.AddrFrom4([4]byte{1 + sum[0]%223, sum[1], sum[2], sum[3]}).String()
}

func parseDurationToSeconds(durationStr string) (string, error) {
	duration, err := time.ParseDuration(durationStr)
	if err != nil {
		return "", fmt.Errorf("invalid duration format %s: %w", durationStr, err)
	}

	seconds := int64(duration.Seconds())
	if seconds < 0 || seconds > 65535 {
		return "", fmt.Errorf("duration %s is out of valid range [0, 65535] seconds", durationStr)
	}

	return strconv.FormatInt(seconds, 10), nil
}
