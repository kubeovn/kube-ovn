package multus

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"
	corev1 "k8s.io/api/core/v1"

	apiv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/util"
	"github.com/kubeovn/kube-ovn/test/e2e/framework"
)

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

func verifyForwardedFlowTracking(f *framework.Framework, peer, subnet, gatewayIPs string, peerIPs []string, gateways []corev1.Pod) {
	ginkgo.GinkgoHelper()
	ginkgo.By("Verifying that both replicas track traffic forwarded between the BGP peer and a VPC Pod")
	target := framework.MakePod(f.Namespace.Name, "conntrack-target-"+framework.RandomSuffix(), nil,
		map[string]string{util.LogicalSwitchAnnotation: subnet}, framework.AgnhostImage, nil, []string{"pause"})
	target = f.PodClient().CreateSync(target)
	ginkgo.DeferCleanup(f.PodClient().DeleteSync, target.Name)

	targetIPv4, targetIPv6 := util.SplitStringIP(strings.Join(util.PodIPs(*target), ","))
	gatewayIPv4, gatewayIPv6 := util.SplitStringIP(gatewayIPs)
	for _, source := range peerIPs {
		protocol := util.CheckProtocol(source)
		destination, nextHop := targetIPv4, gatewayIPv4
		family, prefixLength, echoRequestType := "-4", 32, 8
		if protocol == apiv1.ProtocolIPv6 {
			destination, nextHop = targetIPv6, gatewayIPv6
			family, prefixLength, echoRequestType = "-6", 128, 128
		}
		framework.ExpectNotEmpty(destination)
		// Send requests through a single replica so ECMP cannot populate the
		// other replica's conntrack table independently.
		_, stderr, err := framework.ExecCommandInContainer(f, f.Namespace.Name, peer, frrPeerContainerName,
			"ip", family, "route", "replace", fmt.Sprintf("%s/%d", destination, prefixLength), "via", nextHop)
		framework.ExpectNoError(err, "pin traffic to %s via %s: %s", destination, nextHop, stderr)

		originalTuple := fmt.Sprintf("src=%s dst=%s type=%d code=0 id=", source, destination, echoRequestType)
		framework.WaitUntil(2*time.Second, 2*time.Minute, func(_ context.Context) (bool, error) {
			// Keep the flow active while waiting for multicast replication.
			_, stderr, err := framework.ExecCommandInContainer(f, f.Namespace.Name, peer, frrPeerContainerName,
				"ping", "-I", source, "-c", "1", "-W", "2", destination)
			if err != nil {
				framework.Logf("ping %s from %s: %v: %s", destination, source, err, stderr)
				return false, nil
			}
			echoes := make(map[string]int)
			for _, gateway := range gateways {
				stdout, stderr, err := framework.ExecCommandInContainer(f, f.Namespace.Name, gateway.Name, "conntrackd",
					"conntrack", "-L", "-f", strings.ToLower(protocol), "-s", source, "-d", destination)
				if err != nil {
					framework.Logf("list tracked flows on %s: %v: %s", gateway.Name, err, stderr)
					return false, err
				}
				for line := range strings.Lines(stdout) {
					if _, suffix, ok := strings.Cut(line, originalTuple); ok {
						id, _, _ := strings.Cut(suffix, " ")
						echoes[id]++
					}
				}
			}
			for _, replicas := range echoes {
				if replicas == len(gateways) {
					return true, nil
				}
			}
			return false, nil
		}, "both replicas have the "+protocol+" forwarded flow")
	}
}

func verifySharedSNATFlowTracking(f *framework.Framework, peer, subnet string, sharedVIPs, peerIPs []string, gateways []corev1.Pod) {
	ginkgo.GinkgoHelper()
	ginkgo.By("Verifying that both replicas synchronize the shared VIP SNAT mapping")
	target := framework.MakePod(f.Namespace.Name, "snat-target-"+framework.RandomSuffix(), nil,
		map[string]string{util.LogicalSwitchAnnotation: subnet}, framework.AgnhostImage, nil, []string{"pause"})
	target = f.PodClient().CreateSync(target)
	ginkgo.DeferCleanup(f.PodClient().DeleteSync, target.Name)

	for _, destination := range peerIPs {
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
		framework.WaitUntil(2*time.Second, 2*time.Minute, func(_ context.Context) (bool, error) {
			_, stderr, err := framework.ExecShellInContainer(f, f.Namespace.Name, target.Name, "container",
				"ping -c 1 -W 2 "+destination+" >/dev/null")
			if err != nil {
				framework.Logf("ping %s from VPC Pod: %v: %s", destination, err, stderr)
				return false, nil
			}
			for _, gateway := range gateways {
				stdout, stderr, err := framework.ExecCommandInContainer(f, f.Namespace.Name, gateway.Name, "conntrackd",
					"conntrack", "-L", "-f", strings.ToLower(protocol))
				if err != nil {
					framework.Logf("list NAT entries on %s: %v: %s", gateway.Name, err, stderr)
					return false, err
				}
				if !strings.Contains(stdout, "src="+vip+" dst="+destination) {
					return false, nil
				}
			}
			return true, nil
		}, "both replicas have the "+protocol+" shared-VIP SNAT entry")
	}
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
