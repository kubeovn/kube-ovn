package multus

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"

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
			stdout, _, err := framework.ExecCommandInContainer(f, f.Namespace.Name, peerName, frrPeerContainerName,
				"vtysh", "-c", fmt.Sprintf("show bgp %s unicast %s json", family, prefix))
			if err != nil {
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

type conntrackTestFlow struct {
	family, source, destination string
}

func (flow conntrackTestFlow) insert(f *framework.Framework, podName string) {
	ginkgo.GinkgoHelper()
	_, _, err := framework.ExecCommandInContainer(f, f.Namespace.Name, podName, "conntrackd",
		"conntrack", "-I", "-f", flow.family, "-p", "udp", "-s", flow.source, "-d", flow.destination,
		"--sport", "45123", "--dport", "45124", "--reply-src", flow.destination, "--reply-dst", flow.source,
		"--reply-port-src", "45124", "--reply-port-dst", "45123", "--timeout", "300")
	framework.ExpectNoError(err)
}

func (flow conntrackTestFlow) present(f *framework.Framework, podName string) bool {
	ginkgo.GinkgoHelper()
	stdout, _, err := framework.ExecCommandInContainer(f, f.Namespace.Name, podName, "conntrackd",
		"conntrack", "-L", "-f", flow.family, "-p", "udp", "-s", flow.source, "-d", flow.destination,
		"--sport", "45123", "--dport", "45124")
	return err == nil && strings.Contains(stdout, "sport=45123 dport=45124")
}
