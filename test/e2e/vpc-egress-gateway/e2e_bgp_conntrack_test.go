package multus

import (
	"context"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"
	corev1 "k8s.io/api/core/v1"

	"github.com/kubeovn/kube-ovn/pkg/util"
	"github.com/kubeovn/kube-ovn/test/e2e/framework"
)

const vegHTTPServerPort = "8080"

func verifyBGPReturnPaths(f *framework.Framework, peerName string, prefixes, nextHops []string) {
	ginkgo.GinkgoHelper()
	for _, prefix := range prefixes {
		family := strings.ToLower(util.CheckProtocol(prefix))
		hops := make([]string, 0, 2)
		for _, nextHop := range nextHops {
			if strings.ToLower(util.CheckProtocol(nextHop)) == family {
				hops = append(hops, nextHop)
			}
		}
		framework.ExpectHaveLen(hops, 2, "BGP next hops for "+prefix)
		framework.WaitUntil(2*time.Second, 2*time.Minute, func(_ context.Context) (bool, error) {
			stdout, stderr, err := framework.ExecCommandInContainer(f, f.Namespace.Name, peerName, frrPeerContainerName,
				"vtysh", "-c", fmt.Sprintf("show bgp %s unicast %s json", family, prefix))
			if err != nil {
				framework.Logf("show BGP prefix %s on %s: %v: %s", prefix, peerName, err, stderr)
				return false, nil
			}
			for _, nextHop := range hops {
				if !strings.Contains(stdout, `"`+nextHop+`"`) {
					return false, nil
				}
			}
			return true, nil
		}, "both gateways announce "+prefix)
	}
}

func startConntrackBGPPeer(f *framework.Framework, podName, cidr, routerID string) {
	ginkgo.GinkgoHelper()
	var config strings.Builder
	fmt.Fprintf(&config, `frr defaults traditional
hostname conntrack-peer
router bgp %d
  bgp router-id %s
  no bgp ebgp-requires-policy
  no bgp default ipv4-unicast
`, evpnPeerASN, routerID)
	for prefix := range strings.SplitSeq(cidr, ",") {
		family := strings.ToLower(util.CheckProtocol(prefix))
		group := "VEG-" + family
		fmt.Fprintf(&config, `  neighbor %[1]s peer-group
  neighbor %[1]s remote-as %[2]d
  bgp listen range %[3]s peer-group %[1]s
  address-family %[4]s unicast
    neighbor %[1]s activate
    maximum-paths 2
  exit-address-family
`, group, evpnLocalASN, prefix, family)
	}
	writeFileViaPod(f, f.Namespace.Name, podName, "/etc/frr/frr.conf", config.String())
	_, _, err := framework.ExecShellInContainer(f, f.Namespace.Name, podName, frrPeerContainerName,
		"sed -i 's/^bgpd=no/bgpd=yes/' /etc/frr/daemons && touch /etc/frr/vtysh.conf && nohup /usr/lib/frr/docker-start >/dev/null 2>&1 &")
	framework.ExpectNoError(err, "starting the external FRR peer")
}

func addHTTPServerToPod(pod *corev1.Pod, port string) {
	pod.Spec.Containers = append(pod.Spec.Containers, corev1.Container{
		Name:            "http-server",
		Image:           framework.AgnhostImage,
		ImagePullPolicy: corev1.PullIfNotPresent,
		Command:         []string{"/agnhost"},
		Args:            []string{"netexec", "--http-port=" + port},
	})
}

func waitSharedVIPEVPNRoutes(f *framework.Framework, peerName, peerIP string, gateways []corev1.Pod, vip, backend string) {
	ginkgo.GinkgoHelper()
	ginkgo.By("Waiting for both gateways and the external peer to establish BGP")
	attempt := 0
	framework.WaitUntil(3*time.Second, 3*time.Minute, func(_ context.Context) (bool, error) {
		attempt++
		for _, gateway := range gateways {
			stdout, stderr, err := framework.ExecCommandInContainer(f, f.Namespace.Name, gateway.Name, "frr",
				"vtysh", "-c", "show bgp summary")
			if err != nil {
				framework.Logf("show BGP summary on %s: %v: %s", gateway.Name, err, stderr)
				return false, nil
			}
			if attempt%10 == 0 {
				framework.Logf("BGP summary on %s:\n%s", gateway.Name, stdout)
			}
			if !strings.Contains(stdout, peerIP) || strings.Contains(stdout, "Active") ||
				strings.Contains(stdout, "Connect") || strings.Contains(stdout, "Idle") {
				return false, nil
			}
		}
		stdout, stderr, err := framework.ExecCommandInContainer(f, f.Namespace.Name, peerName, frrPeerContainerName,
			"vtysh", "-c", "show bgp summary")
		if err != nil {
			framework.Logf("show BGP summary on %s: %v: %s", peerName, err, stderr)
			return false, nil
		}
		if attempt%10 == 0 {
			framework.Logf("BGP summary on %s:\n%s", peerName, stdout)
		}
		return !strings.Contains(stdout, "Active") && !strings.Contains(stdout, "Connect") && !strings.Contains(stdout, "Idle"), nil
	}, "BGP sessions for EVPN shared SNAT")

	ginkgo.By("Verifying both gateway and external VRF routes for " + backend + " and shared VIP " + vip)
	attempt = 0
	framework.WaitUntil(3*time.Second, 3*time.Minute, func(_ context.Context) (bool, error) {
		attempt++
		for _, gateway := range gateways {
			stdout, stderr, err := framework.ExecCommandInContainer(f, f.Namespace.Name, gateway.Name, "frr",
				"vtysh", "-c", "show ip route vrf vrf-vpn")
			if err != nil {
				framework.Logf("show VRF routes on %s: %v: %s", gateway.Name, err, stderr)
				return false, nil
			}
			if !routeCoversIP(stdout, backend) {
				if attempt%10 == 0 {
					framework.Logf("VRF routes on %s do not contain %s yet:\n%s", gateway.Name, backend, stdout)
				}
				return false, nil
			}
		}
		stdout, stderr, err := framework.ExecCommandInContainer(f, f.Namespace.Name, peerName, frrPeerContainerName,
			"vtysh", "-c", "show ip route vrf vrf-vpn")
		if err != nil {
			framework.Logf("show VRF routes on %s: %v: %s", peerName, err, stderr)
			return false, nil
		}
		if attempt%10 == 0 {
			framework.Logf("VRF routes on %s:\n%s", peerName, stdout)
		}
		return routeCoversIP(stdout, vip), nil
	}, "EVPN routes for the shared VIP and backend")
}

func routeCoversIP(routes, ip string) bool {
	addr := net.ParseIP(ip)
	if addr == nil {
		return false
	}
	for field := range strings.FieldsSeq(routes) {
		_, prefix, err := net.ParseCIDR(field)
		if err == nil && prefix.Contains(addr) {
			return true
		}
	}
	return false
}

func verifySharedSNATAccess(f *framework.Framework, client string, sharedVIPs, serverIPs []string, gateways []corev1.Pod) {
	ginkgo.GinkgoHelper()
	ginkgo.By("Verifying Pod-to-server traffic through an ActiveActive gateway while each replica records its shared SNAT entry")
	for _, destination := range serverIPs {
		protocol := util.CheckProtocol(destination)
		vip := ""
		for _, candidate := range sharedVIPs {
			if util.CheckProtocol(candidate) == protocol {
				vip = candidate
				break
			}
		}
		if vip == "" {
			continue
		}
		url := "http://" + net.JoinHostPort(destination, vegHTTPServerPort) + "/clientip"
		attempt := 0
		framework.WaitUntil(2*time.Second, 2*time.Minute, func(_ context.Context) (bool, error) {
			attempt++
			output, _, err := framework.KubectlExec(f.Namespace.Name, client, "curl", "-fsS", "--max-time", "5", url)
			if err != nil {
				framework.Logf("GET %s from VPC Pod: %v", url, err)
				return false, nil
			}
			if !strings.Contains(string(output), vip) {
				framework.Logf("server %s returned %q, expected the shared VIP %s as the request source", destination, output, vip)
				return false, nil
			}
			for _, gateway := range gateways {
				stdout, stderr, err := framework.ExecCommandInContainer(f, f.Namespace.Name, gateway.Name, "conntrackd",
					"conntrack", "-L", "-f", strings.ToLower(protocol))
				if err != nil {
					framework.Logf("list NAT entries on %s: %v: %s", gateway.Name, err, stderr)
					return false, err
				}
				if !hasSharedSNATEntry(stdout, vip, destination) {
					if attempt%15 == 0 {
						framework.Logf("gateway %s has no %s conntrack entry with SNAT %s to %s after %d attempts",
							gateway.Name, protocol, vip, destination, attempt)
						logSharedSNATDiagnostics(f, gateway.Name, strings.ToLower(protocol), destination)
					}
					return false, nil
				}
			}
			return true, nil
		}, "the external server sees the shared VIP and both replicas have the "+protocol+" SNAT entry")
	}
}

func hasSharedSNATEntry(output, vip, destination string) bool {
	for line := range strings.SplitSeq(output, "\n") {
		var foundVIP, foundDestination bool
		for field := range strings.FieldsSeq(line) {
			foundVIP = foundVIP || field == "src="+vip || field == "dst="+vip
			foundDestination = foundDestination || field == "src="+destination || field == "dst="+destination
		}
		if foundVIP && foundDestination {
			return true
		}
	}
	return false
}

func logSharedSNATDiagnostics(f *framework.Framework, podName, protocol, destination string) {
	flows, _, _ := framework.ExecCommandInContainer(f, f.Namespace.Name, podName, "conntrackd",
		"conntrack", "-L", "-f", protocol, "-d", destination, "--dport", vegHTTPServerPort)
	lines := strings.Split(strings.TrimSpace(flows), "\n")
	if len(lines) > 3 {
		lines = lines[len(lines)-3:]
	}
	stats, _, _ := framework.ExecCommandInContainer(f, f.Namespace.Name, podName, "conntrackd", "conntrackd", "-s")
	framework.Logf("gateway %s flows to %s:\n%s\nconntrackd statistics:\n%s", podName, destination, strings.Join(lines, "\n"), stats)
}

type conntrackTestFlow struct {
	family, source, destination string
}

func (flow conntrackTestFlow) insert(f *framework.Framework, podName string) {
	ginkgo.GinkgoHelper()
	_, _, err := framework.ExecCommandInContainer(f, f.Namespace.Name, podName, "conntrackd",
		"conntrack", "-I", "-p", "udp", "-s", flow.source, "-d", flow.destination,
		"--sport", "45123", "--dport", "45124", "--reply-src", flow.destination, "--reply-dst", flow.source,
		"--reply-port-src", "45124", "--reply-port-dst", "45123", "--timeout", "300")
	framework.ExpectNoError(err)
}

func (flow conntrackTestFlow) present(f *framework.Framework, podName string) (bool, error) {
	ginkgo.GinkgoHelper()
	stdout, stderr, err := framework.ExecCommandInContainer(f, f.Namespace.Name, podName, "conntrackd",
		"conntrack", "-L", "-f", flow.family, "-p", "udp", "-s", flow.source, "-d", flow.destination,
		"--sport", "45123", "--dport", "45124")
	if err != nil {
		framework.Logf("list synchronized entries on %s: %v: %s", podName, err, stderr)
		return false, fmt.Errorf("list synchronized entries on %s: %w", podName, err)
	}
	return strings.Contains(stdout, "sport=45123 dport=45124"), nil
}
