package util

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strings"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
)

const (
	ExternalLBReadyLabelPrefix = "ovn.kubernetes.io/external-lb-"
	ExternalLBPortRole         = "external-lb"
	ExternalLBDiscoveryOption  = "localnet-neighbor-discovery-only"
)

var externalLBInterfacePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,14}$`)

func ExternalLBLocalPortName(subnet string) string {
	// An underscore in the first component keeps this name outside the Pod LSP namespace.
	return "external-lb_" + subnet
}

func ExternalLBInterfaceMAC(node, subnetUID string) net.HardwareAddr {
	digest := sha256.Sum256([]byte(node + "\x00" + subnetUID))
	return net.HardwareAddr{0x02, digest[0], digest[1], digest[2], digest[3], digest[4]}
}

func ExternalLBReadyLabel(iface string) string {
	// Kubernetes label names must end with an alphanumeric character. A dot
	// is not allowed in these interface names, so the suffix cannot collide.
	if strings.HasSuffix(iface, "-") || strings.HasSuffix(iface, "_") {
		iface += ".ready"
	}
	return ExternalLBReadyLabelPrefix + iface
}

func ValidateExternalLBInterface(subnet kubeovnv1.Subnet) error {
	name := subnet.Spec.ExternalLBInterface
	if name == "" {
		return nil
	}
	if !externalLBInterfacePattern.MatchString(name) || name == "lo" || name == "br-int" || name == NodeNic {
		return fmt.Errorf("externalLBInterface %q must be a non-reserved interface name of 1-15 letters, digits, underscores or hyphens", name)
	}
	protocol := CheckProtocol(subnet.Spec.CIDRBlock)
	if !subnet.Spec.EnableExternalLBAddress || subnet.Spec.Vlan == "" ||
		(protocol != kubeovnv1.ProtocolIPv4 && protocol != kubeovnv1.ProtocolIPv6 && protocol != kubeovnv1.ProtocolDual) {
		return errors.New("externalLBInterface requires enableExternalLBAddress and an IPv4, IPv6, or dual-stack underlay subnet")
	}
	if subnet.Spec.Routed || !IsOvnProvider(subnet.Spec.Provider) || subnet.Spec.LogicalGateway || subnet.Spec.U2OInterconnection || subnet.Spec.EnableLb != nil && !*subnet.Spec.EnableLb {
		return errors.New("externalLBInterface requires OVN load balancing without logicalGateway or u2oInterconnection")
	}
	return nil
}

func ValidateExternalLBVPC(subnet *kubeovnv1.Subnet, defaultVPC string) error {
	if subnet.Spec.ExternalLBInterface != "" && subnet.Spec.Vpc != "" && subnet.Spec.Vpc != defaultVPC {
		return errors.New("externalLBInterface requires the default VPC")
	}
	return nil
}
