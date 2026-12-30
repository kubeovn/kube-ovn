package ovn_eip

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	nadv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	nad "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/client/clientset/versioned"
	dockernetwork "github.com/moby/moby/api/types/network"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"
	"k8s.io/kubernetes/test/e2e"
	k8sframework "k8s.io/kubernetes/test/e2e/framework"
	"k8s.io/kubernetes/test/e2e/framework/config"
	e2enode "k8s.io/kubernetes/test/e2e/framework/node"

	apiv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/util"
	"github.com/kubeovn/kube-ovn/test/e2e/framework"
	"github.com/kubeovn/kube-ovn/test/e2e/framework/docker"
	"github.com/kubeovn/kube-ovn/test/e2e/framework/kind"
)

const (
	dockerExtNet1Name      = "kube-ovn-ext-net1"
	vpcNatGWConfigMapName  = "ovn-vpc-nat-gw-config"
	vpcNatConfigName       = "ovn-vpc-nat-config"
	networkAttachDefName   = "ovn-vpc-external-network"
	externalSubnetProvider = "ovn-vpc-external-network.kube-system"
)

// externalNetworkOwnership records which halves of the external network this suite created. Both
// carry a cluster-wide fixed name, so a half that was already there belongs to somebody else and is
// neither ours to reclaim nor ours to delete.
type externalNetworkOwnership struct {
	nad    bool
	subnet bool
}

// setupNetworkAttachmentDefinition makes the external network this suite runs on available and
// reports what it had to create.
func setupNetworkAttachmentDefinition(
	f *framework.Framework,
	dockerExtNetNetwork *dockernetwork.Inspect,
	attachNetClient *framework.NetworkAttachmentDefinitionClient,
	subnetClient *framework.SubnetClient,
	externalNetworkName string,
	nicName string,
	provider string,
	dockerExtNetName string,
) externalNetworkOwnership {
	ginkgo.GinkgoHelper()

	ginkgo.By("Getting docker network " + dockerExtNetName)
	network, err := docker.NetworkInspect(dockerExtNetName)
	framework.ExpectNoError(err, "getting docker network "+dockerExtNetName)

	ownership := externalNetworkOwnership{
		nad: setupExternalNetworkNad(attachNetClient, externalNetworkName, nicName, provider),
	}
	ownership.subnet = setupExternalNetworkSubnet(f, subnetClient, dockerExtNetNetwork, network, externalNetworkName, provider)
	return ownership
}

// setupExternalNetworkNad creates the macvlan NAD of the external network unless it is already
// there, and reports whether it created it.
func setupExternalNetworkNad(attachNetClient *framework.NetworkAttachmentDefinitionClient, externalNetworkName, nicName, provider string) bool {
	ginkgo.GinkgoHelper()
	ginkgo.By("Getting or creating network attachment definition " + externalNetworkName)

	// Create network attachment configuration using structured data
	type ipamConfig struct {
		Type         string `json:"type"`
		ServerSocket string `json:"server_socket"`
		Provider     string `json:"provider"`
	}
	type nadConfig struct {
		CNIVersion string     `json:"cniVersion"`
		Type       string     `json:"type"`
		Master     string     `json:"master"`
		Mode       string     `json:"mode"`
		IPAM       ipamConfig `json:"ipam"`
	}

	config := nadConfig{
		CNIVersion: "0.3.0",
		Type:       "macvlan",
		Master:     nicName,
		Mode:       "bridge",
		IPAM: ipamConfig{
			Type:         "kube-ovn",
			ServerSocket: "/run/openvswitch/kube-ovn-daemon.sock",
			Provider:     provider,
		},
	}

	attachConfBytes, err := json.Marshal(config)
	framework.ExpectNoError(err, "marshaling network attachment configuration")

	nad, err := attachNetClient.NetworkAttachmentDefinitionInterface.Get(context.TODO(), externalNetworkName, metav1.GetOptions{})
	if err != nil && k8serrors.IsNotFound(err) {
		attachNet := framework.MakeNetworkAttachmentDefinition(externalNetworkName, framework.KubeOvnNamespace, string(attachConfBytes))
		nad = attachNetClient.Create(attachNet)
		ginkgo.By("Created network attachment definition " + nad.Name)
		return true
	}
	framework.ExpectNoError(err, "getting network attachment definition "+externalNetworkName)
	ginkgo.By("Got network attachment definition " + nad.Name)
	return false
}

// setupExternalNetworkSubnet creates the underlay subnet of the external network unless it is
// already there, and reports whether it created it.
func setupExternalNetworkSubnet(
	f *framework.Framework,
	subnetClient *framework.SubnetClient,
	dockerExtNetNetwork *dockernetwork.Inspect,
	network *dockernetwork.Inspect,
	externalNetworkName, provider string,
) bool {
	ginkgo.GinkgoHelper()

	ginkgo.By("Creating underlay macvlan subnet " + externalNetworkName)
	var cidrV4, cidrV6, gatewayV4, gatewayV6 string
	for _, config := range dockerExtNetNetwork.IPAM.Config {
		switch util.CheckProtocol(config.Subnet.Addr().String()) {
		case apiv1.ProtocolIPv4:
			if f.HasIPv4() {
				cidrV4 = config.Subnet.String()
				gatewayV4 = config.Gateway.String()
			}
		case apiv1.ProtocolIPv6:
			if f.HasIPv6() {
				cidrV6 = config.Subnet.String()
				gatewayV6 = config.Gateway.String()
			}
		}
	}
	cidr := make([]string, 0, 2)
	gateway := make([]string, 0, 2)
	if f.HasIPv4() {
		cidr = append(cidr, cidrV4)
		gateway = append(gateway, gatewayV4)
	}
	if f.HasIPv6() {
		cidr = append(cidr, cidrV6)
		gateway = append(gateway, gatewayV6)
	}
	excludeIPs := make([]string, 0, len(network.Containers)*2)
	for _, container := range network.Containers {
		if container.IPv4Address.IsValid() && f.HasIPv4() {
			excludeIPs = append(excludeIPs, container.IPv4Address.Addr().String())
		}
		if container.IPv6Address.IsValid() && f.HasIPv6() {
			excludeIPs = append(excludeIPs, container.IPv6Address.Addr().String())
		}
	}

	_, err := subnetClient.SubnetInterface.Get(context.TODO(), externalNetworkName, metav1.GetOptions{})
	if err != nil && k8serrors.IsNotFound(err) {
		macvlanSubnet := framework.MakeSubnet(externalNetworkName, "", strings.Join(cidr, ","), strings.Join(gateway, ","), "", provider, excludeIPs, nil, nil)
		_ = subnetClient.CreateSync(macvlanSubnet)
		return true
	}
	framework.ExpectNoError(err, "getting subnet "+externalNetworkName)
	return false
}

func setupVpcNatGwTestEnvironment(
	f *framework.Framework,
	dockerExtNetNetwork *dockernetwork.Inspect,
	attachNetClient *framework.NetworkAttachmentDefinitionClient,
	subnetClient *framework.SubnetClient,
	vpcClient *framework.VpcClient,
	vpcNatGwClient *framework.VpcNatGatewayClient,
	vpcName string,
	overlaySubnetName string,
	vpcNatGwName string,
	natGwQosPolicy string,
	overlaySubnetV4Cidr string,
	overlaySubnetV4Gw string,
	lanIP string,
	dockerExtNetName string,
	externalNetworkName string,
	nicName string,
	provider string,
	skipNADSetup bool,
	annotations map[string]string,
	gwNamespace string,
	replicas int32,
) {
	ginkgo.GinkgoHelper()

	if !skipNADSetup {
		_ = setupNetworkAttachmentDefinition(
			f, dockerExtNetNetwork, attachNetClient,
			subnetClient, externalNetworkName, nicName, provider, dockerExtNetName,
		)
	}

	ginkgo.By("Getting config map " + vpcNatGWConfigMapName)
	_, err := f.ClientSet.CoreV1().ConfigMaps(framework.KubeOvnNamespace).Get(context.Background(), vpcNatGWConfigMapName, metav1.GetOptions{})
	framework.ExpectNoError(err, "failed to get ConfigMap")

	ginkgo.By("Creating custom vpc " + vpcName)
	vpc := framework.MakeVpc(vpcName, lanIP, false, false, nil)
	_ = vpcClient.CreateSync(vpc)
	ginkgo.DeferCleanup(func() {
		ginkgo.By("Cleaning up custom vpc " + vpcName)
		vpcClient.DeleteSync(vpcName)
	})

	ginkgo.By("Creating custom overlay subnet " + overlaySubnetName)
	overlaySubnet := framework.MakeSubnet(overlaySubnetName, "", overlaySubnetV4Cidr, overlaySubnetV4Gw, vpcName, "", nil, nil, nil)
	_ = subnetClient.CreateSync(overlaySubnet)
	ginkgo.DeferCleanup(func() {
		ginkgo.By("Cleaning up custom overlay subnet " + overlaySubnetName)
		subnetClient.DeleteSync(overlaySubnetName)
	})

	ginkgo.By("Creating custom vpc nat gw " + vpcNatGwName)
	vpcNatGw := framework.MakeVpcNatGatewayWithAnnotations(vpcNatGwName, vpcName, overlaySubnetName, lanIP, externalNetworkName, natGwQosPolicy, annotations)
	if gwNamespace != "" {
		vpcNatGw.Spec.Namespace = gwNamespace
	}
	if replicas > 0 {
		vpcNatGw.Spec.Replicas = replicas
	}
	_ = vpcNatGwClient.CreateSync(vpcNatGw, f.ClientSet)
	ginkgo.DeferCleanup(func() {
		ginkgo.By("Cleaning up custom vpc nat gw " + vpcNatGwName)
		vpcNatGwClient.DeleteSync(vpcNatGwName)
	})
}

// waitForIptablesEIPReady waits for an IptablesEIP to be ready
func waitForIptablesEIPReady(eipClient *framework.IptablesEIPClient, eipName string, timeout time.Duration) *apiv1.IptablesEIP {
	ginkgo.GinkgoHelper()
	var eip *apiv1.IptablesEIP
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		eip = eipClient.Get(eipName)
		if eip != nil && eip.Status.IP != "" && eip.Status.Ready {
			framework.Logf("IptablesEIP %s is ready with IP: %s", eipName, eip.Status.IP)
			return eip
		}
		time.Sleep(2 * time.Second)
	}
	framework.Failf("Timeout waiting for IptablesEIP %s to be ready", eipName)
	return nil
}

// deleteSharedExternalSubnet removes the external subnet this run created, once its addresses are
// released.
func deleteSharedExternalSubnet(subnetClient *framework.SubnetClient, externalSubnetName string) {
	ginkgo.GinkgoHelper()

	// The gateway Pods release their attachment addresses asynchronously after they are gone, and a
	// subnet cannot be deleted while any of its addresses is still in use.
	ginkgo.By("Waiting for the addresses of subnet " + externalSubnetName + " to be released")
	gomega.Eventually(func() bool {
		subnet := subnetClient.Get(externalSubnetName)
		return subnet.Status.V4UsingIPs.EqualInt64(0) && subnet.Status.V6UsingIPs.EqualInt64(0)
	}, 2*time.Minute, 2*time.Second).Should(gomega.BeTrue(),
		"the shared subnet should have no address in use before it is deleted")

	ginkgo.By("Cleaning up shared macvlan underlay subnet " + externalSubnetName)
	subnetClient.DeleteSync(externalSubnetName)
}

// subnetIPsChangedBy reports whether the subnet address counters moved by delta addresses compared
// to the given baseline, for whichever families the subnet has. The counters are written by the
// controller asynchronously after an IptablesEIP takes or releases its address, so a test has to
// wait for them instead of sampling once.
func subnetIPsChangedBy(base, current *apiv1.Subnet, delta int) bool {
	v4 := base.Status.V4AvailableIPs.AddInt(delta).Equal(current.Status.V4AvailableIPs) &&
		base.Status.V4UsingIPs.AddInt(-delta).Equal(current.Status.V4UsingIPs)
	v6 := base.Status.V6AvailableIPs.AddInt(delta).Equal(current.Status.V6AvailableIPs) &&
		base.Status.V6UsingIPs.AddInt(-delta).Equal(current.Status.V6UsingIPs)
	switch current.Spec.Protocol {
	case apiv1.ProtocolIPv4:
		return v4
	case apiv1.ProtocolIPv6:
		return v6
	default:
		return v4 && v6
	}
}

// verifySubnetStatusAfterEIPOperation verifies subnet status after EIP operation
func verifySubnetStatusAfterEIPOperation(subnetClient *framework.SubnetClient, subnetName string,
	protocol, operation, shouldContainIP string,
) {
	ginkgo.GinkgoHelper()

	subnet := subnetClient.Get(subnetName)
	framework.Logf("Verifying subnet %s status after %s: Protocol=%s", subnetName, operation, protocol)

	switch protocol {
	case apiv1.ProtocolIPv4:
		framework.Logf("V4 Status: Available=%.0f, Using=%.0f",
			subnet.Status.V4AvailableIPs, subnet.Status.V4UsingIPs)
		if shouldContainIP != "" {
			framework.ExpectTrue(strings.Contains(subnet.Status.V4UsingIPRange, shouldContainIP),
				"IP %s should be in V4UsingIPRange after %s", shouldContainIP, operation)
		}
	case apiv1.ProtocolIPv6:
		framework.Logf("V6 Status: Available=%.0f, Using=%.0f",
			subnet.Status.V6AvailableIPs, subnet.Status.V6UsingIPs)
		if shouldContainIP != "" {
			framework.ExpectTrue(strings.Contains(subnet.Status.V6UsingIPRange, shouldContainIP),
				"IP %s should be in V6UsingIPRange after %s", shouldContainIP, operation)
		}
	case apiv1.ProtocolDual:
		framework.Logf("Dual Stack Status: V4Available=%.0f, V4Using=%.0f, V6Available=%.0f, V6Using=%.0f",
			subnet.Status.V4AvailableIPs, subnet.Status.V4UsingIPs,
			subnet.Status.V6AvailableIPs, subnet.Status.V6UsingIPs)
	}
}

// curlBackendHostnames curls http://eip:port/hostname from clientPod `times` times and
// returns the multiset of backend hostnames (agnhost /hostname) that answered, proving
// which backends actually served the traffic that traversed the NAT gateway DNAT.
func curlBackendHostnames(namespace, clientPod, eip, port string, times int) map[string]int {
	cmd := []string{fmt.Sprintf("for i in $(seq 1 %d); do curl -s -m 5 http://%s:%s/hostname; echo; done", times, eip, port)}
	stdout, _, err := framework.KubectlExec(namespace, clientPod, cmd...)
	hits := map[string]int{}
	if err != nil {
		return hits
	}
	for line := range strings.SplitSeq(strings.TrimSpace(string(stdout)), "\n") {
		if h := strings.TrimSpace(line); h != "" {
			hits[h]++
		}
	}
	return hits
}

// getNatGwPodName returns the name of the first NAT gateway pod found by labels.
func getNatGwPodName(f *framework.Framework, name, namespace string) string {
	ginkgo.GinkgoHelper()
	if namespace == "" {
		namespace = framework.KubeOvnNamespace
	}
	labels := util.GenNatGwLabels(name)
	selector := metav1.FormatLabelSelector(&metav1.LabelSelector{MatchLabels: labels})
	pods, err := f.ClientSet.CoreV1().Pods(namespace).List(context.Background(), metav1.ListOptions{LabelSelector: selector})
	framework.ExpectNoError(err)
	framework.ExpectTrue(len(pods.Items) > 0, "no NAT gateway pods found for "+name)
	return pods.Items[0].Name
}

// iptablesSaveNat returns the iptables-save output from the NAT gateway pod,
// using the exact same detection logic as nat-gateway.sh to determine whether
// to use iptables-legacy-save or iptables-save (nft backend).
func iptablesSaveNat(natGwPodName string) string {
	// Replicate nat-gateway.sh detection: if iptables-legacy -t nat -S INPUT 1 succeeds,
	// rules were written via iptables-legacy, so use iptables-legacy-save to read them.
	// NOTE: KubectlExec joins args with space and passes to "/bin/sh -c", so pass
	// the entire script as a single string to avoid double shell wrapping.
	cmd := []string{"if iptables-legacy -t nat -S INPUT 1 2>/dev/null; then iptables-legacy-save -t nat; else iptables-save -t nat; fi"}
	stdout, _, err := framework.KubectlExec(framework.KubeOvnNamespace, natGwPodName, cmd...)
	framework.ExpectNoError(err, "failed to exec iptables-save in NAT gateway pod %s", natGwPodName)
	return string(stdout)
}

// nftDnatMapRuleExists checks if the nft map-based DNAT rule exists in the NAT gateway pod.
// Architecture: table kube-ovn → named vmap "service-ips" → per-identity chain "dnat-XXXXXXXX"
// The per-identity chain contains: numgen random mod N dnat to ip addr . port map { backends }
func nftDnatMapRuleExists(natGwPodName, eip, externalPort, protocol string, backends []string) bool {
	// List the entire table to see all chains and their rules
	cmd := []string{"nft list table ip kube-ovn 2>/dev/null || true"}
	stdout, _, err := framework.KubectlExec(framework.KubeOvnNamespace, natGwPodName, cmd...)
	if err != nil {
		return false
	}
	output := string(stdout)

	// Check if the vmap element for this identity exists (eip . proto . port : goto chain).
	if !strings.Contains(output, fmt.Sprintf("%s . %s . %s : goto", eip, strings.ToLower(protocol), externalPort)) {
		return false
	}

	// Check if the rule contains the expected number of backends (mod N)
	modPattern := fmt.Sprintf(`numgen random mod %d map`, len(backends))
	if !strings.Contains(output, modPattern) {
		return false
	}

	// Check if all backends are present in the rule
	for _, backend := range backends {
		if !strings.Contains(output, backend) {
			return false
		}
	}
	return true
}

// nftDnatMapIdentityAbsent checks that the nft map element for a share DNAT identity is gone. It is
// stricter than nftDnatMapRuleExists with nil backends, which also returns false when the identity is
// still programmed with a different backend set.
func nftDnatMapIdentityAbsent(natGwPodName, vip, externalPort, protocol string) bool {
	cmd := []string{"nft list table ip kube-ovn 2>/dev/null || true"}
	stdout, _, err := framework.KubectlExec(framework.KubeOvnNamespace, natGwPodName, cmd...)
	if err != nil {
		return false
	}
	return !strings.Contains(string(stdout), fmt.Sprintf("%s . %s . %s : goto", vip, strings.ToLower(protocol), externalPort))
}

// nftDnatAffinityRuleExists checks that a share DNAT identity is programmed with client-IP
// session affinity (kube-proxy nftables pattern): per-endpoint affinity sets, a source-IP
// affinity lookup, a numgen random vmap dispatch, and per-endpoint "dnat to ip:port" rules.
// backends must be "ip:port" strings.
func nftDnatAffinityRuleExists(natGwPodName, eip, externalPort, protocol string, backends []string) bool {
	cmd := []string{"nft list table ip kube-ovn 2>/dev/null || true"}
	stdout, _, err := framework.KubectlExec(framework.KubeOvnNamespace, natGwPodName, cmd...)
	if err != nil {
		return false
	}
	output := string(stdout)

	nftProto := strings.ToLower(protocol)
	vmapEntry := fmt.Sprintf("%s . %s . %s : goto", eip, nftProto, externalPort)
	if !strings.Contains(output, vmapEntry) {
		return false
	}
	// affinity uses a numgen random vmap of gotos (not a dnat map) plus source-IP lookups
	if !strings.Contains(output, fmt.Sprintf("numgen random mod %d vmap", len(backends))) {
		return false
	}
	if !strings.Contains(output, "ip saddr @aff-") {
		return false
	}
	// each backend is DNAT'd from its own per-endpoint chain
	for _, backend := range backends {
		if !strings.Contains(output, "dnat to "+backend) {
			return false
		}
	}
	return true
}

// natGwLoAddrExists checks whether a VIP is held on lo inside the NAT gateway pod. Holding the
// ClusterIP there is what makes the gateway own the internal VIP locally.
//
// The address is looked up by the label the gateway script tags these VIPs with, which is also what
// scopes the set it reconciles: an address that ends up on lo without that label would never be
// released, so the label is part of what this asserts.
func natGwLoAddrExists(natGwPodName, vip string) bool {
	stdout, _, err := framework.KubectlExec(framework.KubeOvnNamespace, natGwPodName, "ip -4 addr show dev lo label lo:ko-vip")
	if err != nil {
		return false
	}
	return strings.Contains(string(stdout), vip+"/32")
}

// vipHairpinRuleExists checks the per-identity hairpin SNAT rule of a share DNAT VIP: traffic that
// entered the gateway from the VPC and was DNAT'd back into the VPC is SNAT'd to the gateway's own
// VPC address, so the backend's reply returns to the instance holding the conntrack (and not to a
// VIP address that another replica might own).
func vipHairpinRuleExists(natGwPodName, vip, port, protocol, sourceIP string) bool {
	output := iptablesSaveNat(natGwPodName)
	if !strings.Contains(output, ":HAIRPIN_SNAT") && !strings.Contains(output, "-N HAIRPIN_SNAT") {
		return false
	}
	pattern := fmt.Sprintf(
		`-A HAIRPIN_SNAT .*-p %s .*-m conntrack --ctstate DNAT --ctorigdst \b%s\b --ctorigdstport \b%s\b .* -j SNAT --to-source \b%s\b`,
		protocol, regexp.QuoteMeta(vip), port, regexp.QuoteMeta(sourceIP),
	)
	return regexp.MustCompile(pattern).MatchString(output)
}

// observeSourceIP curls the agnhost /clientip endpoint of a VIP from a client pod and returns the
// source address the backend observed for the request.
func observeSourceIP(namespace, clientPod, vip, port string) string {
	cmd := []string{"curl", "-s", "-m", "10", fmt.Sprintf("http://%s:%s/clientip", vip, port)}
	stdout, _, err := framework.KubectlExec(namespace, clientPod, cmd...)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(stdout))
}

// natGwVipPolicyRouteExists checks that traffic destined for the VIP is rerouted to the NAT gateway
// from inside the VPC, which is what makes the VIP reachable without leaving the VPC.
func natGwVipPolicyRouteExists(vpcName, vip, nextHop string) bool {
	stdout, _, err := framework.NBExec(fmt.Sprintf("ovn-nbctl lr-policy-list %s", vpcName))
	if err != nil {
		framework.Logf("failed to list policies of vpc %s: %v", vpcName, err)
		return false
	}
	output := string(stdout)
	return strings.Contains(output, "ip4.dst == "+vip) && strings.Contains(output, nextHop)
}

// backendHitCount returns how many requests got an answer, i.e. the sum of the per backend hits.
// curlBackendHostnames only records requests that returned a hostname, so asserting that this equals
// the number of attempts proves that no request timed out or failed to connect.
func backendHitCount(hits map[string]int) int {
	total := 0
	for _, count := range hits {
		total += count
	}
	return total
}

// natGwInstances returns the running NAT gateway instances with their VPC (LAN) address, keyed by
// pod name. An HA gateway has one per replica, and every one of them has to hold the VIPs.
func natGwInstances(f *framework.Framework, gwName string) map[string]string {
	selector := metav1.FormatLabelSelector(&metav1.LabelSelector{MatchLabels: util.GenNatGwLabels(gwName)})
	pods, err := f.ClientSet.CoreV1().Pods(framework.KubeOvnNamespace).List(context.Background(), metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		framework.Logf("failed to list NAT gateway %s pods: %v", gwName, err)
		return nil
	}
	instances := map[string]string{}
	for _, pod := range pods.Items {
		if pod.Status.Phase != corev1.PodRunning || pod.DeletionTimestamp != nil {
			continue
		}
		ready := false
		for _, cond := range pod.Status.Conditions {
			if cond.Type == corev1.PodReady && cond.Status == corev1.ConditionTrue {
				ready = true
			}
		}
		if !ready {
			continue
		}
		if ip := pod.Annotations[util.IPAddressAnnotation]; ip != "" {
			instances[pod.Name] = ip
		}
	}
	return instances
}

// natGwVipPolicyRouteLine returns the policy route line of the VIP (match and next hops), or "" when
// the route is absent.
func natGwVipPolicyRouteLine(vpcName, vip string) string {
	stdout, _, err := framework.NBExec(fmt.Sprintf("ovn-nbctl lr-policy-list %s", vpcName))
	if err != nil {
		framework.Logf("failed to list policies of vpc %s: %v", vpcName, err)
		return ""
	}
	for line := range strings.SplitSeq(string(stdout), "\n") {
		if strings.Contains(line, "ip4.dst == "+vip) {
			return line
		}
	}
	return ""
}

// natGwVipPolicyRouteNextHops returns the next hops of a policy route line printed by
// ovn-nbctl lr-policy-list: the addresses after the reroute action, which may be comma separated.
// Other tokens are skipped, such as the "bfd" marker of a policy with BFD sessions.
//
// TODO: this depends on the human readable column layout of lr-policy-list. Parse a machine
// readable form (--format=json or --format=csv with explicit columns) if that layout ever changes.
func natGwVipPolicyRouteNextHops(line string) []string {
	const action = "reroute"
	_, after, ok := strings.Cut(line, action)
	if !ok {
		return nil
	}
	var nextHops []string
	for field := range strings.FieldsSeq(after) {
		for hop := range strings.SplitSeq(field, ",") {
			if net.ParseIP(hop) != nil {
				nextHops = append(nextHops, hop)
			}
		}
	}
	slices.Sort(nextHops)
	return nextHops
}

// natGwInternalPolicyNextHops returns the sorted next hops of the policy route that sends the
// traffic of an internal CIDR to the NAT gateway, nil when the route is absent. The standby policy
// of an ActiveBackup gateway has the same match at a lower priority: it is not this route.
func natGwInternalPolicyNextHops(vpcName, cidr string) []string {
	stdout, _, err := framework.NBExec(fmt.Sprintf("ovn-nbctl lr-policy-list %s", vpcName))
	if err != nil {
		framework.Logf("failed to list policies of vpc %s: %v", vpcName, err)
		return nil
	}
	priority := strconv.Itoa(util.NatGatewayPolicyPriority)
	for line := range strings.SplitSeq(string(stdout), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 0 && fields[0] == priority && strings.Contains(line, "ip4.src == "+cidr) && strings.Contains(line, "reroute") {
			return natGwVipPolicyRouteNextHops(line)
		}
	}
	return nil
}

// natGwActiveBackupStandby returns the standby once both replicas are ready and the active
// replica alone holds the EIP and is the next hop of the internal subnet.
func natGwActiveBackupStandby(vpcName, cidr, eipIP, active string, instances map[string]string) (string, error) {
	activeIP, ok := instances[active]
	if len(instances) != 2 || !ok {
		return "", fmt.Errorf("waiting for 2 ready replicas including the active one %q, got %v", active, instances)
	}
	var standby string
	for name := range instances {
		stdout, _, err := framework.KubectlExec(framework.KubeOvnNamespace, name, "ip", "-4", "-o", "addr", "show")
		if err != nil {
			return "", fmt.Errorf("listing addresses of pod %s: %w", name, err)
		}
		holdsEIP := strings.Contains(string(stdout), " "+eipIP+"/")
		if holdsEIP != (name == active) {
			return "", fmt.Errorf("pod %s holds EIP %s: %t, active replica is %s", name, eipIP, holdsEIP, active)
		}
		if name != active {
			standby = name
		}
	}
	if nextHops := natGwInternalPolicyNextHops(vpcName, cidr); !slices.Equal(nextHops, []string{activeIP}) {
		return "", fmt.Errorf("next hops of %s are %v, expected the active replica %s", cidr, nextHops, activeIP)
	}
	return standby, nil
}

func checkNatGwStandbyBFD(vpcName, gatewayName, standby, standbyIP string) error {
	// The controller requires the standby's BFD session to be up even when its Pod is Ready.
	cmd := fmt.Sprintf("ovn-nbctl --format=csv --data=bare --no-heading --columns=status find BFD logical_port=bfd@%s dst_ip=%s external_ids:vpc-nat-gateway=%s",
		vpcName, standbyIP, gatewayName)
	stdout, _, err := framework.NBExec(cmd)
	if err != nil {
		return fmt.Errorf("querying OVN BFD status for standby %s (%s): %w", standby, standbyIP, err)
	}
	status := strings.TrimSpace(string(stdout))
	framework.Logf("OVN BFD status for standby %s (%s) is %q", standby, standbyIP, status)
	if status != "up" {
		return fmt.Errorf("OVN BFD status for standby %s (%s) is %q, want up", standby, standbyIP, status)
	}
	return nil
}

// nanGwInstanceIPs returns the sorted VPC addresses of the given instances.
func natGwInstanceIPs(instances map[string]string) []string {
	ips := make([]string, 0, len(instances))
	for _, ip := range instances {
		ips = append(ips, ip)
	}
	slices.Sort(ips)
	return ips
}

// hairpinSnatChainExists checks if the HAIRPIN_SNAT chain exists in the NAT gateway pod.
// Returns false on older versions that don't support this feature.
func hairpinSnatChainExists(natGwPodName string) bool {
	output := iptablesSaveNat(natGwPodName)
	return strings.Contains(output, ":HAIRPIN_SNAT") || strings.Contains(output, "-N HAIRPIN_SNAT")
}

// hairpinSnatRuleExists checks if hairpin SNAT rule exists in the NAT gateway pod
// for the given EIP.
// Returns true if rule exists, false otherwise (including when HAIRPIN_SNAT chain doesn't exist).
func hairpinSnatRuleExists(natGwPodName, eip string) bool {
	output := iptablesSaveNat(natGwPodName)
	if !strings.Contains(output, ":HAIRPIN_SNAT") && !strings.Contains(output, "-N HAIRPIN_SNAT") {
		return false
	}

	// Use regex with \b word boundaries for precise matching, and allow
	// optional trailing args like --random-fully after the EIP.
	hairpinRulePattern := fmt.Sprintf(
		`-A HAIRPIN_SNAT -o \b.*\b -m mark --mark 0x1/0x1 -m conntrack --ctstate DNAT --ctorigdst \b%s\b -j SNAT --to-source \b%s\b`,
		regexp.QuoteMeta(eip), regexp.QuoteMeta(eip),
	)
	re := regexp.MustCompile(hairpinRulePattern)
	return re.MatchString(output)
}

// fipDnatRuleExists checks if the FIP DNAT rule exists in the NAT gateway pod.
// iptables-save format: -A EXCLUSIVE_DNAT -d <eip>/32 -j DNAT --to-destination <internalIp>
func fipDnatRuleExists(natGwPodName, eip, internalIP string) bool {
	output := iptablesSaveNat(natGwPodName)
	pattern := fmt.Sprintf(`-A EXCLUSIVE_DNAT -d \b%s/32\b .* --to-destination \b%s\b`,
		regexp.QuoteMeta(eip), regexp.QuoteMeta(internalIP))
	re := regexp.MustCompile(pattern)
	return re.MatchString(output)
}

// fipSnatRuleExists checks if the FIP SNAT rule exists in the NAT gateway pod.
// iptables-save format: -A EXCLUSIVE_SNAT -s <internalIp>/32 -j SNAT --to-source <eip>
func fipSnatRuleExists(natGwPodName, eip, internalIP string) bool {
	output := iptablesSaveNat(natGwPodName)
	pattern := fmt.Sprintf(`-A EXCLUSIVE_SNAT -s \b%s/32\b .* --to-source \b%s\b`,
		regexp.QuoteMeta(internalIP), regexp.QuoteMeta(eip))
	re := regexp.MustCompile(pattern)
	return re.MatchString(output)
}

// dnatRuleExists checks if the DNAT rule exists in the NAT gateway pod.
// iptables-save format: -A SHARED_DNAT -d <eip>/32 -p <protocol> -m <protocol> --dport <externalPort> -j DNAT --to-destination <internalIp>:<internalPort>
// Note: iptables-save inserts "-m <protocol>" after "-p <protocol>", use .* to absorb it.
func dnatRuleExists(natGwPodName, eip, externalPort, protocol, internalIP, internalPort string) bool {
	output := iptablesSaveNat(natGwPodName)
	pattern := fmt.Sprintf(`-A SHARED_DNAT -d \b%s/32\b -p %s .* --dport %s -j DNAT --to-destination \b%s:%s\b`,
		regexp.QuoteMeta(eip), regexp.QuoteMeta(protocol),
		regexp.QuoteMeta(externalPort), regexp.QuoteMeta(internalIP), regexp.QuoteMeta(internalPort))
	re := regexp.MustCompile(pattern)
	return re.MatchString(output)
}

// snatRuleExists checks if the SNAT rule exists in the NAT gateway pod.
// iptables-save format: -A SHARED_SNAT -s <internalCIDR> ... -j SNAT --to-source <eip>
func snatRuleExists(natGwPodName, eip, internalCIDR string) bool {
	output := iptablesSaveNat(natGwPodName)
	pattern := fmt.Sprintf(`-A SHARED_SNAT\b.*-s %s\b.*--to-source %s\b`,
		regexp.QuoteMeta(internalCIDR), regexp.QuoteMeta(eip))
	re := regexp.MustCompile(pattern)
	return re.MatchString(output)
}

// snatRulePosition returns the 1-based index of the SHARED_SNAT rule matching
// (eip, internalCIDR) as it appears in iptables-save output. Returns 0 if the
// rule is not present. Used to verify ordering (longest-prefix-first) across
// multiple SNAT rules on the same NAT gateway.
func snatRulePosition(natGwPodName, eip, internalCIDR string) int {
	output := iptablesSaveNat(natGwPodName)
	pattern := fmt.Sprintf(`-s %s\b.*--to-source %s\b`,
		regexp.QuoteMeta(internalCIDR), regexp.QuoteMeta(eip))
	re := regexp.MustCompile(pattern)
	idx := 0
	for line := range strings.SplitSeq(output, "\n") {
		if !strings.HasPrefix(line, "-A SHARED_SNAT ") {
			continue
		}
		idx++
		if re.MatchString(line) {
			return idx
		}
	}
	return 0
}

// This suite requires exclusive use of its kind cluster: specs share the external network,
// which is removed only after their individual cleanups have finished.
var _ = framework.OrderedDescribe("[group:iptables-vpc-nat-gw]", func() {
	f := framework.NewDefaultFramework("iptables-vpc-nat-gw")

	var skip bool
	var cs clientset.Interface
	var attachNetClient *framework.NetworkAttachmentDefinitionClient
	var clusterName, vpcName, vpcNatGwName, overlaySubnetName string
	var vpcClient *framework.VpcClient
	var vpcNatGwClient *framework.VpcNatGatewayClient
	var subnetClient *framework.SubnetClient
	var vipClient *framework.VipClient
	var iptablesEIPClient *framework.IptablesEIPClient
	var iptablesFIPClient *framework.IptablesFIPClient
	var iptablesSnatRuleClient *framework.IptablesSnatClient
	var iptablesDnatRuleClient *framework.IptablesDnatClient
	var podClient *framework.PodClient

	var dockerExtNet1Network *dockernetwork.Inspect
	var net1NicName string

	ginkgo.BeforeAll(func() {
		// Initialize clients manually for BeforeAll without calling f.BeforeEach()
		// since f.BeforeEach() is designed to be called per-test
		var err error
		config, err := k8sframework.LoadConfig()
		framework.ExpectNoError(err, "loading kubeconfig")

		cs, err = clientset.NewForConfig(config)
		framework.ExpectNoError(err, "creating kubernetes clientset")

		// Initialize framework clients needed for BeforeAll
		if f.KubeOVNClientSet == nil {
			f.KubeOVNClientSet, err = framework.LoadKubeOVNClientSet()
			framework.ExpectNoError(err, "creating kube-ovn clientset")
		}
		if f.AttachNetClient == nil {
			nadClient, err := nad.NewForConfig(config)
			framework.ExpectNoError(err, "creating network attachment definition clientset")
			f.AttachNetClient = nadClient
		}

		attachNetClient = f.NetworkAttachmentDefinitionClientNS(framework.KubeOvnNamespace)
		subnetClient = f.SubnetClient()
		vpcClient = f.VpcClient()
		vpcNatGwClient = f.VpcNatGatewayClient()
		iptablesEIPClient = f.IptablesEIPClient()
		vipClient = f.VipClient()
		iptablesFIPClient = f.IptablesFIPClient()
		iptablesSnatRuleClient = f.IptablesSnatClient()
		iptablesDnatRuleClient = f.IptablesDnatClient()

		if skip {
			ginkgo.Skip("underlay spec only runs on kind clusters")
		}
		f.SkipVersionPriorTo(1, 15, "Skip e2e tests for Kube-OVN versions prior to 1.15 temporarily")

		if clusterName == "" {
			ginkgo.By("Getting k8s nodes")
			k8sNodes, err := e2enode.GetReadySchedulableNodes(context.Background(), cs)
			framework.ExpectNoError(err)

			cluster, ok := kind.IsKindProvided(k8sNodes.Items[0].Spec.ProviderID)
			if !ok {
				skip = true
				ginkgo.Skip("underlay spec only runs on kind clusters")
			}
			clusterName = cluster
		}

		ginkgo.By("Ensuring docker network " + dockerExtNet1Name + " exists")
		network1, err := docker.NetworkCreate(dockerExtNet1Name, true, true)
		framework.ExpectNoError(err, "creating docker network "+dockerExtNet1Name)
		dockerExtNet1Network = network1

		ginkgo.By("Getting kind nodes")
		nodes, err := kind.ListNodes(clusterName, "")
		framework.ExpectNoError(err, "getting nodes in kind cluster")
		framework.ExpectNotEmpty(nodes)

		ginkgo.By("Connecting nodes to the docker network")
		err = kind.NetworkConnect(dockerExtNet1Network.ID, nodes)
		framework.ExpectNoError(err, "connecting nodes to network "+dockerExtNet1Name)

		ginkgo.By("Getting node links that belong to the docker network")
		nodes, err = kind.ListNodes(clusterName, "")
		framework.ExpectNoError(err, "getting nodes in kind cluster")

		ginkgo.By("Validating node links")
		gomega.Eventually(func() error {
			network1, err := docker.NetworkInspect(dockerExtNet1Name)
			if err != nil {
				return fmt.Errorf("failed to inspect docker network %s: %w", dockerExtNet1Name, err)
			}

			for _, node := range nodes {
				container, exists := network1.Containers[node.ID]
				if !exists || container.MacAddress.String() == "" {
					return fmt.Errorf("node %s not ready in network containers (exists=%v, MAC=%s)", node.ID, exists, container.MacAddress.String())
				}

				links, err := node.ListLinks()
				if err != nil {
					return fmt.Errorf("failed to list links on node %s: %w", node.Name(), err)
				}

				net1Mac := container.MacAddress
				var eth0Exist, net1Exist bool
				for _, link := range links {
					if link.IfName == "eth0" {
						eth0Exist = true
					}
					if link.Address == net1Mac.String() {
						net1NicName = link.IfName
						net1Exist = true
					}
				}

				if !eth0Exist {
					return fmt.Errorf("eth0 not found on node %s", node.Name())
				}
				if !net1Exist {
					return fmt.Errorf("net1 interface with MAC %s not found on node %s", net1Mac.String(), node.Name())
				}
				framework.Logf("Node %s has eth0 and net1 with MAC %s", node.Name(), net1Mac.String())
			}
			return nil
		}, 30*time.Second, 500*time.Millisecond).Should(gomega.Succeed(), "timed out waiting for all nodes to have their network interfaces ready")

		ginkgo.By("Creating shared NAD and subnet for all tests")
		ownership := setupNetworkAttachmentDefinition(
			f, dockerExtNet1Network, attachNetClient,
			subnetClient, networkAttachDefName, net1NicName,
			externalSubnetProvider, dockerExtNet1Name,
		)

		ginkgo.DeferCleanup(func() {
			// The nodes were connected to the docker network by this suite whatever the state of
			// the external network, so they are disconnected again in either case.
			defer func() {
				ginkgo.By("Getting nodes")
				nodes, err := kind.ListNodes(clusterName, "")
				framework.ExpectNoError(err, "getting nodes in cluster")
				if dockerExtNet1Network != nil {
					ginkgo.By("Disconnecting nodes from the docker network")
					err = kind.NetworkDisconnect(dockerExtNet1Network.ID, nodes)
					framework.ExpectNoError(err, "disconnecting nodes from network "+dockerExtNet1Name)
				}
			}()

			// Specs clean up their own named resources before this shared network is removed.
			// If they leave allocations behind, report the failure rather than deleting by subnet.
			if ownership.subnet {
				deleteSharedExternalSubnet(subnetClient, networkAttachDefName)
			}
			// The NAD is tracked separately: the two halves can be created by different runs.
			if ownership.nad {
				ginkgo.By("Cleaning up shared nad " + networkAttachDefName)
				attachNetClient.Delete(networkAttachDefName)
			} else {
				framework.Logf("external nad %s already existed, leaving it untouched", networkAttachDefName)
			}
		})
	})

	ginkgo.BeforeEach(func() {
		randomSuffix := framework.RandomSuffix()
		vpcName = "vpc-" + randomSuffix
		vpcNatGwName = "gw-" + randomSuffix
		overlaySubnetName = "overlay-subnet-" + randomSuffix
		podClient = f.PodClient()
	})

	framework.ConformanceIt("[1] change gateway image, custom annotations and custom namespace", func() {
		f.SkipVersionPriorTo(1, 16, "VpcNatGateway image override and custom annotations were introduced in v1.16")
		overlaySubnetV4Cidr := "10.0.2.0/24"
		overlaySubnetV4Gw := "10.0.2.1"
		lanIP := "10.0.2.254"
		natgwQoS := ""
		cm, err := f.ClientSet.CoreV1().ConfigMaps(framework.KubeOvnNamespace).Get(context.Background(), vpcNatConfigName, metav1.GetOptions{})
		framework.ExpectNoError(err)
		oldImage := cm.Data["image"]
		cm.Data["image"] = "docker.io/kubeovn/vpc-nat-gateway:v1.14.25"
		cm, err = f.ClientSet.CoreV1().ConfigMaps(framework.KubeOvnNamespace).Update(context.Background(), cm, metav1.UpdateOptions{})
		framework.ExpectNoError(err)

		// Recover the image via DeferCleanup so a failure later in this spec still
		// restores the shared ConfigMap instead of leaking v1.14.25 into subsequent specs.
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Recovering NAT gateway image to " + oldImage)
			cur, err := f.ClientSet.CoreV1().ConfigMaps(framework.KubeOvnNamespace).Get(context.Background(), vpcNatConfigName, metav1.GetOptions{})
			if err != nil {
				framework.Logf("failed to get configmap %s for image recovery: %v", vpcNatConfigName, err)
				return
			}
			cur.Data["image"] = oldImage
			if _, err := f.ClientSet.CoreV1().ConfigMaps(framework.KubeOvnNamespace).Update(context.Background(), cur, metav1.UpdateOptions{}); err != nil {
				framework.Logf("failed to recover NAT gateway image: %v", err)
			}
		})

		// Custom namespace for the NAT gateway pod is a v1.17+ feature; on older
		// versions the pod always lives in the controller PodNamespace.
		// Register the namespace cleanup BEFORE setupVpcNatGwTestEnvironment so it is
		// deleted last (after gw/vpc/subnet cleanup) due to Ginkgo's LIFO DeferCleanup.
		var customNs string
		expectedPodNs := framework.KubeOvnNamespace
		if !f.VersionPriorTo(1, 17) {
			customNs = "ns-" + framework.RandomSuffix()
			expectedPodNs = customNs
			ginkgo.By("Creating custom namespace " + customNs + " for NAT gateway pod")
			_ = f.NamespaceClient().Create(framework.MakeNamespace(customNs, nil, nil))
			ginkgo.DeferCleanup(func() {
				ginkgo.By("Cleaning up custom namespace " + customNs)
				f.NamespaceClient().DeleteSync(customNs)
			})
		}

		// Test custom annotations on VpcNatGateway
		customAnnotations := map[string]string{
			"e2e-test.kubeovn.io/custom-annotation": "test-value",
		}
		setupVpcNatGwTestEnvironment(
			f, dockerExtNet1Network, attachNetClient,
			subnetClient, vpcClient, vpcNatGwClient,
			vpcName, overlaySubnetName+"image", vpcNatGwName, natgwQoS,
			overlaySubnetV4Cidr, overlaySubnetV4Gw, lanIP,
			dockerExtNet1Name, networkAttachDefName, net1NicName,
			externalSubnetProvider,
			true, // skipNADSetup: shared NAD created in BeforeAll
			customAnnotations,
			customNs, // gwNamespace: empty falls back to PodNamespace on pre-v1.17
			0,
		)
		ginkgo.By("Verifying NAT gateway pod is in namespace " + expectedPodNs)
		labels := util.GenNatGwLabels(vpcNatGwName)
		selector := metav1.FormatLabelSelector(&metav1.LabelSelector{MatchLabels: labels})
		var pod corev1.Pod
		gomega.Eventually(func(g gomega.Gomega) {
			pods, err := f.ClientSet.CoreV1().Pods(expectedPodNs).List(context.Background(), metav1.ListOptions{LabelSelector: selector})
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(pods.Items).NotTo(gomega.BeEmpty(), "no NAT gateway pods found")
			pod = pods.Items[0]
			g.Expect(pod.Spec.Containers).NotTo(gomega.BeEmpty())
			g.Expect(pod.Spec.Containers[0].Image).To(gomega.Equal(cm.Data["image"]))
		}, 2*time.Minute, time.Second).Should(gomega.Succeed(), "the gateway Pod should use the configured image")
		framework.ExpectEqual(pod.Namespace, expectedPodNs)

		// Verify custom annotations are present on the pod
		ginkgo.By("Verifying custom annotations on NAT gateway pod")
		for k, v := range customAnnotations {
			framework.ExpectHaveKeyWithValue(pod.Annotations, k, v)
		}

		// IptablesEIP spec.namespace plumbing and auto-backfill from the referenced
		// VpcNatGateway are also v1.17+ features.
		if !f.VersionPriorTo(1, 17) {
			// Create an IptablesEIP with spec.namespace pointing to customNs,
			// verify it becomes ready and its namespace matches the gw pod namespace.
			ginkgo.By("Creating IptablesEIP with spec.namespace=" + customNs)
			nsEipName := "ns-eip-" + framework.RandomSuffix()
			nsEip := framework.MakeIptablesEIP(nsEipName, "", "", "", vpcNatGwName, "", "")
			nsEip.Spec.Namespace = customNs
			_ = iptablesEIPClient.CreateSync(nsEip)
			ginkgo.DeferCleanup(func() {
				ginkgo.By("Cleaning up ns eip " + nsEipName)
				iptablesEIPClient.DeleteSync(nsEipName)
			})
			ginkgo.By("Verifying IptablesEIP is ready and its namespace matches " + customNs)
			nsEipCR := waitForIptablesEIPReady(iptablesEIPClient, nsEipName, 60*time.Second)
			framework.ExpectNotNil(nsEipCR, "IptablesEIP with custom namespace should be ready")
			framework.ExpectEqual(nsEipCR.Spec.Namespace, customNs,
				"IptablesEIP spec.namespace should match the custom namespace of the NAT gateway pod")

			// Create an IptablesEIP WITHOUT spec.namespace set; the controller should auto-backfill
			// it from the referenced VpcNatGateway's spec.namespace.
			ginkgo.By("Creating IptablesEIP without spec.namespace to verify auto-backfill from VpcNatGateway")
			autoNsEipName := "auto-ns-eip-" + framework.RandomSuffix()
			autoNsEip := framework.MakeIptablesEIP(autoNsEipName, "", "", "", vpcNatGwName, "", "")
			_ = iptablesEIPClient.CreateSync(autoNsEip)
			ginkgo.DeferCleanup(func() {
				ginkgo.By("Cleaning up auto ns eip " + autoNsEipName)
				iptablesEIPClient.DeleteSync(autoNsEipName)
			})
			ginkgo.By("Verifying IptablesEIP spec.namespace is auto-backfilled to " + customNs)
			gomega.Eventually(func() string {
				return iptablesEIPClient.Get(autoNsEipName).Spec.Namespace
			}, 30*time.Second, 2*time.Second).Should(gomega.Equal(customNs),
				"controller should auto-backfill spec.namespace from the referenced VpcNatGateway")
		}

		// Cleanup is handled by DeferCleanup in setupVpcNatGwTestEnvironment
	})

	framework.ConformanceIt("dynamically allocates and persists the non-HA LAN IP", func() {
		f.SkipVersionPriorTo(1, 18, "Dynamic VpcNatGateway LAN IP allocation was introduced in v1.18")
		// The overlay subnet follows the cluster IP family so the persisted LAN IP
		// covers IPv4, IPv6, and the dual-stack IPv4-preferred selection.
		var overlayCIDR, overlayGW string
		if f.HasIPv4() {
			overlayCIDR, overlayGW = "10.0.20.0/24", "10.0.20.1"
		}
		if f.HasIPv6() {
			v6CIDR, v6GW := "fd00:10:0:20::/112", "fd00:10:0:20::1"
			if overlayCIDR == "" {
				overlayCIDR, overlayGW = v6CIDR, v6GW
			} else {
				overlayCIDR, overlayGW = overlayCIDR+","+v6CIDR, overlayGW+","+v6GW
			}
		}
		setupVpcNatGwTestEnvironment(
			f, dockerExtNet1Network, attachNetClient,
			subnetClient, vpcClient, vpcNatGwClient,
			vpcName, overlaySubnetName+"-dynamic", vpcNatGwName, "",
			overlayCIDR, overlayGW, "",
			dockerExtNet1Name, networkAttachDefName, net1NicName,
			externalSubnetProvider,
			true, // the shared NAD is created in BeforeAll
			nil, "", 1,
		)

		ginkgo.By("Waiting for the observed LAN IP to be persisted to spec")
		var persistedLANIP string
		gomega.Eventually(func() bool {
			gw := vpcNatGwClient.Get(vpcNatGwName)
			persistedLANIP = gw.Status.LanIP
			return persistedLANIP != "" && gw.Spec.LanIP == persistedLANIP
		}, 2*time.Minute, time.Second).Should(gomega.BeTrue())

		ginkgo.By("Verifying the persisted LAN IP matches the subnet protocol")
		framework.ExpectNotContainSubstring(persistedLANIP, ",")
		if f.HasIPv4() {
			framework.ExpectEqual(util.CheckProtocol(persistedLANIP), apiv1.ProtocolIPv4)
		} else {
			framework.ExpectEqual(util.CheckProtocol(persistedLANIP), apiv1.ProtocolIPv6)
		}

		ginkgo.By("Verifying the StatefulSet is controller-owned by the VpcNatGateway")
		gw := vpcNatGwClient.Get(vpcNatGwName)
		sts, err := f.ClientSet.AppsV1().StatefulSets(framework.KubeOvnNamespace).Get(
			context.Background(), util.GenNatGwName(vpcNatGwName), metav1.GetOptions{},
		)
		framework.ExpectNoError(err)
		owner := metav1.GetControllerOf(sts)
		framework.ExpectNotNil(owner)
		framework.ExpectEqual(owner.Kind, util.KindVpcNatGateway)
		framework.ExpectEqual(owner.UID, gw.UID)

		ginkgo.By("Recreating the gateway Pod and verifying the persisted LAN IP is retained")
		// The template is updated after the LAN IP is persisted, so wait for it: a Pod recreated
		// before that would be allocated a fresh address and be recreated once more.
		ipAnnotation := fmt.Sprintf(util.IPAddressAnnotationTemplate, util.OvnProvider)
		gomega.Eventually(func() string {
			sts, err := f.ClientSet.AppsV1().StatefulSets(framework.KubeOvnNamespace).Get(
				context.Background(), util.GenNatGwName(vpcNatGwName), metav1.GetOptions{},
			)
			framework.ExpectNoError(err)
			return sts.Spec.Template.Annotations[ipAnnotation]
		}, 2*time.Minute, time.Second).Should(gomega.Equal(persistedLANIP))

		podName := getNatGwPodName(f, vpcNatGwName, "")
		oldPod, err := f.ClientSet.CoreV1().Pods(framework.KubeOvnNamespace).Get(context.Background(), podName, metav1.GetOptions{})
		framework.ExpectNoError(err)
		framework.ExpectNoError(f.ClientSet.CoreV1().Pods(framework.KubeOvnNamespace).Delete(
			context.Background(), podName, metav1.DeleteOptions{},
		))
		gomega.Eventually(func() bool {
			pod, err := f.ClientSet.CoreV1().Pods(framework.KubeOvnNamespace).Get(context.Background(), podName, metav1.GetOptions{})
			if err != nil || pod.UID == oldPod.UID || pod.Annotations[util.VpcNatGatewayInitAnnotation] != "true" {
				return false
			}
			return slices.Contains(strings.Split(pod.Annotations[util.IPAddressAnnotation], ","), persistedLANIP)
		}, 2*time.Minute, time.Second).Should(gomega.BeTrue())
	})

	framework.ConformanceIt("[2] iptables EIP FIP SNAT DNAT", func() {
		// Test-specific variables
		randomSuffix := framework.RandomSuffix()
		fipVipName := "fip-vip-" + randomSuffix
		fipEipName := "fip-eip-" + randomSuffix
		fipName := "fip-" + randomSuffix
		dnatVipName := "dnat-vip-" + randomSuffix
		dnatEipName := "dnat-eip-" + randomSuffix
		dnatName := "dnat-" + randomSuffix
		snatEipName := "snat-eip-" + randomSuffix
		snatName := "snat-" + randomSuffix
		// sharing case
		sharedVipName := "shared-vip-" + randomSuffix
		sharedEipName := "shared-eip-" + randomSuffix
		sharedEipSnatName := "shared-eip-snat-" + randomSuffix
		sharedEipFipShouldOkName := "shared-eip-fip-should-ok-" + randomSuffix
		sharedEipFipShouldFailName := "shared-eip-fip-should-fail-" + randomSuffix

		overlaySubnetV4Cidr := "10.0.1.0/24"
		overlaySubnetV4Gw := "10.0.1.1"
		lanIP := "10.0.1.254"
		natgwQoS := ""
		setupVpcNatGwTestEnvironment(
			f, dockerExtNet1Network, attachNetClient,
			subnetClient, vpcClient, vpcNatGwClient,
			vpcName, overlaySubnetName, vpcNatGwName, natgwQoS,
			overlaySubnetV4Cidr, overlaySubnetV4Gw, lanIP,
			dockerExtNet1Name, networkAttachDefName, net1NicName,
			externalSubnetProvider,
			true, // skipNADSetup: shared NAD created in BeforeAll
			nil,  // no custom annotations
			"",   // gwNamespace: use default (PodNamespace)
			0,
		)

		ginkgo.By("Creating iptables vip for fip")
		fipVip := framework.MakeVip(f.Namespace.Name, fipVipName, overlaySubnetName, "", "", "", nil)
		_ = vipClient.CreateSync(fipVip)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up fip vip " + fipVipName)
			vipClient.DeleteSync(fipVipName)
		})
		fipVip = vipClient.Get(fipVipName)
		ginkgo.By("Creating iptables eip for fip")
		fipEip := framework.MakeIptablesEIP(fipEipName, "", "", "", vpcNatGwName, "", "")
		_ = iptablesEIPClient.CreateSync(fipEip)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up fip eip " + fipEipName)
			iptablesEIPClient.DeleteSync(fipEipName)
		})

		ginkgo.By("Creating iptables fip")
		fip := framework.MakeIptablesFIPRule(fipName, fipEipName, fipVip.Status.V4ip)
		_ = iptablesFIPClient.CreateSync(fip)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up fip " + fipName)
			iptablesFIPClient.DeleteSync(fipName)
		})

		ginkgo.By("Creating iptables eip for snat")
		snatEip := framework.MakeIptablesEIP(snatEipName, "", "", "", vpcNatGwName, "", "")
		_ = iptablesEIPClient.CreateSync(snatEip)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up snat eip " + snatEipName)
			iptablesEIPClient.DeleteSync(snatEipName)
		})

		ginkgo.By("Creating iptables snat")
		snat := framework.MakeIptablesSnatRule(snatName, snatEipName, overlaySubnetV4Cidr)
		_ = iptablesSnatRuleClient.CreateSync(snat)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up snat " + snatName)
			iptablesSnatRuleClient.DeleteSync(snatName)
		})

		// Verify hairpin SNAT rule is automatically created for each EIP
		ginkgo.By("[hairpin SNAT] Verifying hairpin SNAT rule exists after EIP creation")
		vpcNatGwPodName := getNatGwPodName(f, vpcNatGwName, "")

		ginkgo.By("Verifying FIP iptables rules exist in NAT gateway pod")
		fipEip = iptablesEIPClient.Get(fipEipName)
		framework.ExpectNotEmpty(fipEip.Status.IP, "fipEip.Status.IP should not be empty")
		gomega.Eventually(func() bool {
			return fipDnatRuleExists(vpcNatGwPodName, fipEip.Status.IP, fipVip.Status.V4ip)
		}, 30*time.Second, 2*time.Second).Should(gomega.BeTrue(),
			"FIP DNAT rule should exist in iptables after FIP creation")
		gomega.Eventually(func() bool {
			return fipSnatRuleExists(vpcNatGwPodName, fipEip.Status.IP, fipVip.Status.V4ip)
		}, 30*time.Second, 2*time.Second).Should(gomega.BeTrue(),
			"FIP SNAT rule should exist in iptables after FIP creation")

		// Verify SNAT iptables rule exists after creation
		ginkgo.By("Verifying SNAT iptables rule exists in NAT gateway pod")
		snatEip = iptablesEIPClient.Get(snatEipName)
		framework.ExpectNotEmpty(snatEip.Status.IP, "snatEip.Status.IP should not be empty")
		gomega.Eventually(func() bool {
			return snatRuleExists(vpcNatGwPodName, snatEip.Status.IP, overlaySubnetV4Cidr)
		}, 30*time.Second, 2*time.Second).Should(gomega.BeTrue(),
			"SNAT rule should exist in iptables after SNAT creation")
		if !hairpinSnatChainExists(vpcNatGwPodName) {
			framework.Logf("HAIRPIN_SNAT chain not found, skipping hairpin EIP verification (feature requires v1.15+)")
		} else {
			gomega.Eventually(func() bool {
				return hairpinSnatRuleExists(vpcNatGwPodName, snatEip.Status.IP)
			}, 30*time.Second, 2*time.Second).Should(gomega.BeTrue(),
				"Hairpin SNAT rule should be created after EIP creation")

			// Verify real data-path: internal pod accessing another internal pod via FIP EIP
			// Packet flow: client -> NAT GW (DNAT to serverIP + hairpin SNAT to EIP) -> server -> NAT GW (un-SNAT/DNAT) -> client
			ginkgo.By("[hairpin SNAT] Verifying data-path connectivity: internal pod accessing another internal pod via FIP EIP")
			serverPodName := "server-" + randomSuffix
			clientPodName := "client-" + randomSuffix
			hairpinFipEipName := "hairpin-fip-eip-" + randomSuffix
			hairpinFipName := "hairpin-fip-" + randomSuffix

			// [hairpin SNAT] Create server pod in overlay subnet with auto-assigned IP
			serverAnnotations := map[string]string{
				util.LogicalSwitchAnnotation: overlaySubnetName,
			}
			serverPort := "8080"
			serverArgs := []string{"netexec", "--http-port", serverPort}
			serverPod := framework.MakePod(f.Namespace.Name, serverPodName, nil, serverAnnotations, framework.AgnhostImage, nil, serverArgs)
			_ = podClient.CreateSync(serverPod)
			ginkgo.DeferCleanup(func() {
				ginkgo.By("Cleaning up server pod " + serverPodName)
				podClient.DeleteSync(serverPodName)
			})

			// Get server pod's auto-assigned IP for FIP binding
			createdServerPod := podClient.GetPod(serverPodName)
			serverPodIP := createdServerPod.Annotations[util.IPAddressAnnotation]
			framework.ExpectNotEmpty(serverPodIP, "server pod should have an IP assigned")
			framework.Logf("Server pod %s has IP %s", serverPodName, serverPodIP)

			// [hairpin SNAT] Create a dedicated EIP and FIP for the server pod
			hairpinFipEip := framework.MakeIptablesEIP(hairpinFipEipName, "", "", "", vpcNatGwName, "", "")
			_ = iptablesEIPClient.CreateSync(hairpinFipEip)
			ginkgo.DeferCleanup(func() {
				ginkgo.By("Cleaning up hairpin FIP EIP " + hairpinFipEipName)
				iptablesEIPClient.DeleteSync(hairpinFipEipName)
			})
			hairpinFipEip = iptablesEIPClient.Get(hairpinFipEipName)
			framework.ExpectNotEmpty(hairpinFipEip.Status.IP, "hairpin FIP EIP should have an IP assigned")

			gomega.Eventually(func() bool {
				return hairpinSnatRuleExists(vpcNatGwPodName, hairpinFipEip.Status.IP)
			}, 30*time.Second, 2*time.Second).Should(gomega.BeTrue(),
				"Hairpin SNAT rule should be created for FIP EIP")

			hairpinFip := framework.MakeIptablesFIPRule(hairpinFipName, hairpinFipEipName, serverPodIP)
			_ = iptablesFIPClient.CreateSync(hairpinFip)
			ginkgo.DeferCleanup(func() {
				ginkgo.By("Cleaning up hairpin FIP " + hairpinFipName)
				iptablesFIPClient.DeleteSync(hairpinFipName)
			})

			// [hairpin SNAT] Create client pod in same subnet
			clientAnnotations := map[string]string{
				util.LogicalSwitchAnnotation: overlaySubnetName,
			}
			clientPod := framework.MakePod(f.Namespace.Name, clientPodName, nil, clientAnnotations, framework.AgnhostImage, nil, []string{"pause"})
			_ = podClient.CreateSync(clientPod)
			ginkgo.DeferCleanup(func() {
				ginkgo.By("Cleaning up client pod " + clientPodName)
				podClient.DeleteSync(clientPodName)
			})

			// [hairpin SNAT] Test connectivity: client -> FIP EIP -> server (same subnet)
			ginkgo.By("[hairpin SNAT] Checking data-path: client pod -> FIP EIP " + hairpinFipEip.Status.IP + " -> server pod")
			cmd := []string{"curl", "-m", "10", fmt.Sprintf("http://%s:%s/clientip", hairpinFipEip.Status.IP, serverPort)}
			output, _, err := framework.KubectlExec(f.Namespace.Name, clientPodName, cmd...)
			framework.ExpectNoError(err, "[hairpin SNAT] client pod should reach server pod via FIP EIP")
			framework.Logf("[hairpin SNAT] connectivity verified, response: %s", string(output))
			gomega.Expect(string(output)).To(gomega.ContainSubstring(hairpinFipEip.Status.IP),
				"[hairpin SNAT] server should see request from SNAT EIP, not client pod IP")
		}

		ginkgo.By("Creating iptables vip for dnat")
		dnatVip := framework.MakeVip(f.Namespace.Name, dnatVipName, overlaySubnetName, "", "", "", nil)
		_ = vipClient.CreateSync(dnatVip)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up dnat vip " + dnatVipName)
			vipClient.DeleteSync(dnatVipName)
		})
		dnatVip = vipClient.Get(dnatVipName)

		ginkgo.By("Creating iptables eip for dnat")
		dnatEip := framework.MakeIptablesEIP(dnatEipName, "", "", "", vpcNatGwName, "", "")
		_ = iptablesEIPClient.CreateSync(dnatEip)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up dnat eip " + dnatEipName)
			iptablesEIPClient.DeleteSync(dnatEipName)
		})

		ginkgo.By("Creating iptables dnat")
		dnat := framework.MakeIptablesDnatRule(dnatName, dnatEipName, "80", "tcp", dnatVip.Status.V4ip, "8080")
		_ = iptablesDnatRuleClient.CreateSync(dnat)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up dnat " + dnatName)
			iptablesDnatRuleClient.DeleteSync(dnatName)
		})

		// Verify DNAT iptables rule exists after creation
		ginkgo.By("Verifying DNAT iptables rule exists in NAT gateway pod")
		vpcNatGwPodName = getNatGwPodName(f, vpcNatGwName, "")
		dnatEip = iptablesEIPClient.Get(dnatEipName)
		framework.ExpectNotEmpty(dnatEip.Status.IP, "dnatEip.Status.IP should not be empty")
		gomega.Eventually(func() bool {
			return dnatRuleExists(vpcNatGwPodName, dnatEip.Status.IP, "80", "tcp", dnatVip.Status.V4ip, "8080")
		}, 30*time.Second, 2*time.Second).Should(gomega.BeTrue(),
			"DNAT rule should exist in iptables after DNAT creation")

		// share eip case
		ginkgo.By("Creating share vip")
		shareVip := framework.MakeVip(f.Namespace.Name, sharedVipName, overlaySubnetName, "", "", "", nil)
		_ = vipClient.CreateSync(shareVip)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up shared vip " + sharedVipName)
			vipClient.DeleteSync(sharedVipName)
		})
		fipVip = vipClient.Get(fipVipName)

		ginkgo.By("Creating share iptables eip")
		shareEip := framework.MakeIptablesEIP(sharedEipName, "", "", "", vpcNatGwName, "", "")
		_ = iptablesEIPClient.CreateSync(shareEip)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up shared eip " + sharedEipName)
			iptablesEIPClient.DeleteSync(sharedEipName)
		})

		ginkgo.By("Creating the first iptables fip with share eip vip should be ok")
		shareFipShouldOk := framework.MakeIptablesFIPRule(sharedEipFipShouldOkName, sharedEipName, fipVip.Status.V4ip)
		_ = iptablesFIPClient.CreateSync(shareFipShouldOk)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up shared fip (should ok) " + sharedEipFipShouldOkName)
			iptablesFIPClient.DeleteSync(sharedEipFipShouldOkName)
		})

		ginkgo.By("Creating the second iptables fip with share eip vip should be failed")
		shareFipShouldFail := framework.MakeIptablesFIPRule(sharedEipFipShouldFailName, sharedEipName, fipVip.Status.V4ip)
		_ = iptablesFIPClient.Create(shareFipShouldFail)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up shared fip (should fail) " + sharedEipFipShouldFailName)
			iptablesFIPClient.DeleteSync(sharedEipFipShouldFailName)
		})

		// No DNAT is created on this eip: a FIP installs "-A EXCLUSIVE_DNAT -d <eip> -j DNAT", and
		// DNAT_FILTER jumps to EXCLUSIVE_DNAT before SHARED_DNAT (nat-gateway.sh), so a
		// port-scoped DNAT rule on the same eip would never see a packet. That is what the
		// webhook rejects, and it is why this eip is shared by a FIP and a SNAT only; DNAT on its
		// own eip is covered by the dnat case above.

		ginkgo.By("Creating iptables snat with share eip vip")
		shareSnat := framework.MakeIptablesSnatRule(sharedEipSnatName, sharedEipName, overlaySubnetV4Cidr)
		_ = iptablesSnatRuleClient.CreateSync(shareSnat)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up shared snat " + sharedEipSnatName)
			iptablesSnatRuleClient.DeleteSync(sharedEipSnatName)
		})

		// Verify hairpin SNAT rule is created for the shared SNAT (different EIP).
		// Hairpin mirrors EIP 1:1: each EIP creates its own hairpin rule.
		ginkgo.By("Getting share eip")
		shareEip = iptablesEIPClient.Get(sharedEipName)
		framework.ExpectNotEmpty(shareEip.Status.IP, "shareEip.Status.IP should not be empty")
		if hairpinSnatChainExists(vpcNatGwPodName) {
			ginkgo.By("[hairpin SNAT] Verifying hairpin SNAT rule exists for the shared SNAT EIP")
			gomega.Eventually(func() bool {
				return hairpinSnatRuleExists(vpcNatGwPodName, shareEip.Status.IP)
			}, 30*time.Second, 2*time.Second).Should(gomega.BeTrue(),
				"Hairpin SNAT rule should be created for shared SNAT EIP")
		}

		ginkgo.By("Get share snat")
		shareSnat = iptablesSnatRuleClient.Get(sharedEipSnatName)
		ginkgo.By("Get share fip should ok")
		shareFipShouldOk = iptablesFIPClient.Get(sharedEipFipShouldOkName)
		ginkgo.By("Get share fip should fail")
		shareFipShouldFail = iptablesFIPClient.Get(sharedEipFipShouldFailName)

		ginkgo.By("Check share eip should has the external ip label")
		framework.ExpectHaveKeyWithValue(shareEip.Labels, util.EipV4IpLabel, shareEip.Spec.V4ip)
		ginkgo.By("Check share snat should has the external ip label")
		framework.ExpectHaveKeyWithValue(shareSnat.Labels, util.EipV4IpLabel, shareEip.Spec.V4ip)
		ginkgo.By("Check share fip should ok should has the external ip label")
		framework.ExpectHaveKeyWithValue(shareFipShouldOk.Labels, util.EipV4IpLabel, shareEip.Spec.V4ip)
		ginkgo.By("Check share fip should fail should not be ready")
		framework.ExpectEqual(shareFipShouldFail.Status.Ready, false)

		// make sure eip is shared
		// Use Eventually: after SNAT CreateSync returns the controller may not have finished
		// patching EIP.Status.Nat yet (informer cache lag between patchSnatLabel and
		// patchEipStatus). The controller schedules a delayed reset to correct this.
		nats := []string{util.FipUsingEip, util.SnatUsingEip}
		expectedNat := strings.Join(nats, ",")
		ginkgo.By("Waiting for shareEip Status.Nat to reflect all nat types: " + expectedNat)
		gomega.Eventually(func() string {
			shareEip = iptablesEIPClient.Get(sharedEipName)
			return shareEip.Status.Nat
		}, 10*time.Second, 2*time.Second).Should(gomega.Equal(expectedNat))

		// Delete SNAT and EIP to verify iptables rule and hairpin cleanup.
		// Deletion must happen unconditionally; hairpin verification is conditional on chain support.
		snatEipIP := snatEip.Status.IP
		ginkgo.By("Deleting SNAT and its EIP to verify rule cleanup")
		iptablesSnatRuleClient.DeleteSync(snatName)
		iptablesEIPClient.DeleteSync(snatEipName)

		// Verify hairpin SNAT rule cleanup when EIP is deleted.
		// Hairpin lifecycle is 1:1 with EIP: created together, deleted together.
		if hairpinSnatChainExists(vpcNatGwPodName) {
			ginkgo.By("[hairpin SNAT] Verifying hairpin rule for the deleted SNAT EIP is removed")
			gomega.Eventually(func() bool {
				return hairpinSnatRuleExists(vpcNatGwPodName, snatEipIP)
			}, 30*time.Second, 2*time.Second).Should(gomega.BeFalse(),
				"Hairpin SNAT rule should be deleted after EIP deletion")
			ginkgo.By("[hairpin SNAT] Verifying hairpin rule for the shared SNAT EIP still exists")
			gomega.Expect(hairpinSnatRuleExists(vpcNatGwPodName, shareEip.Status.IP)).To(gomega.BeTrue(),
				"Hairpin SNAT rule for the shared SNAT EIP should NOT be affected by deleting a different SNAT")
		}

		// Verify SNAT iptables rule is removed after deletion (always, regardless of hairpin support)
		ginkgo.By("Verifying SNAT iptables rule is removed from NAT gateway pod after deletion")
		gomega.Eventually(func() bool {
			return snatRuleExists(vpcNatGwPodName, snatEip.Status.IP, overlaySubnetV4Cidr)
		}, 30*time.Second, 2*time.Second).Should(gomega.BeFalse(),
			"SNAT rule should be removed from iptables after SNAT deletion")

		// Verify FIP iptables rules are removed after deletion
		ginkgo.By("Deleting FIP to verify iptables rule cleanup")
		iptablesFIPClient.DeleteSync(fipName)
		ginkgo.By("Verifying FIP iptables rules are removed from NAT gateway pod after deletion")
		gomega.Eventually(func() bool {
			return fipDnatRuleExists(vpcNatGwPodName, fipEip.Status.IP, fipVip.Status.V4ip)
		}, 30*time.Second, 2*time.Second).Should(gomega.BeFalse(),
			"FIP DNAT rule should be removed from iptables after FIP deletion")
		gomega.Eventually(func() bool {
			return fipSnatRuleExists(vpcNatGwPodName, fipEip.Status.IP, fipVip.Status.V4ip)
		}, 30*time.Second, 2*time.Second).Should(gomega.BeFalse(),
			"FIP SNAT rule should be removed from iptables after FIP deletion")

		// Verify DNAT iptables rule is removed after deletion
		ginkgo.By("Deleting DNAT to verify iptables rule cleanup")
		iptablesDnatRuleClient.DeleteSync(dnatName)
		ginkgo.By("Verifying DNAT iptables rule is removed from NAT gateway pod after deletion")
		gomega.Eventually(func() bool {
			return dnatRuleExists(vpcNatGwPodName, dnatEip.Status.IP, "80", "tcp", dnatVip.Status.V4ip, "8080")
		}, 30*time.Second, 2*time.Second).Should(gomega.BeFalse(),
			"DNAT rule should be removed from iptables after DNAT deletion")

		// All cleanup is handled by DeferCleanup above, no need for manual cleanup
	})

	framework.ConformanceIt("[nftable-lb-svc] LoadBalancer service backed by nft share DNAT on vpc nat gateway", func() {
		f.SkipVersionPriorTo(1, 17, "nftable LoadBalancer service on vpc nat gateway (--enable-gw-nftable-lb-svc) was introduced in v1.17")

		randomSuffix := framework.RandomSuffix()
		lbEipName := "nftlb-eip-" + randomSuffix
		lbSvcName := "nftlb-svc-" + randomSuffix
		srv1Name := "nftlb-srv1-" + randomSuffix
		srv2Name := "nftlb-srv2-" + randomSuffix
		appLabel := "nftlb-app-" + randomSuffix

		overlaySubnetV4Cidr := "10.0.7.0/24"
		overlaySubnetV4Gw := "10.0.7.1"
		lanIP := "10.0.7.254"
		natgwQoS := ""
		setupVpcNatGwTestEnvironment(
			f, dockerExtNet1Network, attachNetClient,
			subnetClient, vpcClient, vpcNatGwClient,
			vpcName, overlaySubnetName, vpcNatGwName, natgwQoS,
			overlaySubnetV4Cidr, overlaySubnetV4Gw, lanIP,
			dockerExtNet1Name, networkAttachDefName, net1NicName,
			externalSubnetProvider,
			true, // skipNADSetup: shared NAD created in BeforeAll
			nil,  // no custom annotations
			"",   // gwNamespace: use default (PodNamespace)
			0,
		)

		ginkgo.By("Creating iptables eip for nftable lb service")
		lbEip := framework.MakeIptablesEIP(lbEipName, "", "", "", vpcNatGwName, "", "")
		_ = iptablesEIPClient.CreateSync(lbEip)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up nftable lb eip " + lbEipName)
			iptablesEIPClient.DeleteSync(lbEipName)
		})
		lbEip = iptablesEIPClient.Get(lbEipName)
		framework.ExpectNotEmpty(lbEip.Status.IP, "nftable lb eip should have an IPv4 address")

		ginkgo.By("Creating two backend server pods in the overlay subnet")
		serverPort := "8080"
		serverArgs := []string{"netexec", "--http-port", serverPort}
		podLabels := map[string]string{"app": appLabel}
		podAnnotations := map[string]string{util.LogicalSwitchAnnotation: overlaySubnetName}

		srv1 := framework.MakePod(f.Namespace.Name, srv1Name, podLabels, podAnnotations, framework.AgnhostImage, nil, serverArgs)
		_ = podClient.CreateSync(srv1)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up server pod " + srv1Name)
			podClient.DeleteSync(srv1Name)
		})
		srv2 := framework.MakePod(f.Namespace.Name, srv2Name, podLabels, podAnnotations, framework.AgnhostImage, nil, serverArgs)
		_ = podClient.CreateSync(srv2)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up server pod " + srv2Name)
			podClient.DeleteSync(srv2Name)
		})

		srv1IP := podClient.GetPod(srv1Name).Annotations[util.IPAddressAnnotation]
		srv2IP := podClient.GetPod(srv2Name).Annotations[util.IPAddressAnnotation]
		framework.ExpectNotEmpty(srv1IP, "server pod 1 should have an IP assigned")
		framework.ExpectNotEmpty(srv2IP, "server pod 2 should have an IP assigned")

		ginkgo.By("Creating a LoadBalancer service referencing the eip")
		serviceClient := f.ServiceClient()
		ports := []corev1.ServicePort{
			{
				Name:       "http",
				Protocol:   corev1.ProtocolTCP,
				Port:       80,
				TargetPort: intstr.FromInt32(8080),
			},
		}
		svc := framework.MakeService(lbSvcName, corev1.ServiceTypeLoadBalancer,
			map[string]string{util.EipAnnotation: lbEipName, util.VpcNatGatewayAnnotation: vpcNatGwName}, podLabels, ports, corev1.ServiceAffinityNone)
		_ = serviceClient.Create(svc)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up nftable lb service " + lbSvcName)
			serviceClient.DeleteSync(lbSvcName)
		})

		vpcNatGwPodName := util.GenNatGwPodName(vpcNatGwName)

		ginkgo.By("Verifying share DNAT rules are auto-created for both backends")
		lbRuleSelector := fmt.Sprintf("%s=%s,%s=%s", util.NftableLbSvcNsLabel, f.Namespace.Name, util.NftableLbSvcNameLabel, lbSvcName)
		gomega.Eventually(func() int {
			rules, err := f.KubeOVNClientSet.KubeovnV1().IptablesDnatRules().List(context.Background(), metav1.ListOptions{LabelSelector: lbRuleSelector})
			if err != nil {
				framework.Logf("failed to list nftable lb dnat rules: %v", err)
				return -1
			}
			return len(rules.Items)
		}, 60*time.Second, 2*time.Second).Should(gomega.Equal(2),
			"controller should create one accounting record per service port and ready backend; each record describes both VIPs")

		ginkgo.By("Verifying the service reports the EIP as its LoadBalancer ingress IP")
		gomega.Eventually(func() string {
			s := serviceClient.Get(lbSvcName)
			if len(s.Status.LoadBalancer.Ingress) == 0 {
				return ""
			}
			return s.Status.LoadBalancer.Ingress[0].IP
		}, 60*time.Second, 2*time.Second).Should(gomega.Equal(lbEip.Status.IP),
			"the LoadBalancer service ingress IP should be set to the referenced EIP's IPv4 address")

		ginkgo.By("Verifying nft DNAT map rule exists with both backends")
		gomega.Eventually(func() bool {
			return nftDnatMapRuleExists(vpcNatGwPodName, lbEip.Status.IP, "80", "tcp",
				[]string{srv1IP + " . 8080", srv2IP + " . 8080"})
		}, 60*time.Second, 2*time.Second).Should(gomega.BeTrue(),
			"nft DNAT map rule should list both service backends")

		ginkgo.By("Verifying the gateway serves the Service internal VIP (its ClusterIP) with the same backends")
		clusterIP := serviceClient.Get(lbSvcName).Spec.ClusterIP
		framework.ExpectNotEmpty(clusterIP, "the service should have a ClusterIP")
		gomega.Eventually(func() bool {
			return natGwLoAddrExists(vpcNatGwPodName, clusterIP)
		}, 60*time.Second, 2*time.Second).Should(gomega.BeTrue(),
			"the gateway should hold the internal VIP on lo")
		gomega.Eventually(func() bool {
			return nftDnatMapRuleExists(vpcNatGwPodName, clusterIP, "80", "tcp",
				[]string{srv1IP + " . 8080", srv2IP + " . 8080"})
		}, 60*time.Second, 2*time.Second).Should(gomega.BeTrue(),
			"the internal VIP should be a share DNAT identity with the same backends as the Service")

		ginkgo.By("Verifying the VPC routes both VIPs to the gateway")
		for _, vip := range []string{lbEip.Status.IP, clusterIP} {
			gomega.Eventually(func() bool {
				return natGwVipPolicyRouteExists(vpcName, vip, lanIP)
			}, 60*time.Second, 2*time.Second).Should(gomega.BeTrue(),
				"VPC traffic destined for VIP %s should be routed to the gateway at %s", vip, lanIP)
		}

		ginkgo.By("Verifying VPC-internal access to both VIPs is served and hairpinned by the gateway")
		// This traffic goes through the policy route, share DNAT and hairpin SNAT of the gateway.
		// The backend then sees the gateway LAN address as the source, not the client pod.
		clientName := "nftlb-client-" + randomSuffix
		clientPod := framework.MakePod(f.Namespace.Name, clientName, nil, podAnnotations, framework.AgnhostImage, nil, []string{"pause"})
		_ = podClient.CreateSync(clientPod)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up client pod " + clientName)
			podClient.DeleteSync(clientName)
		})
		for _, vip := range []string{lbEip.Status.IP, clusterIP} {
			gomega.Eventually(func() bool {
				hits := curlBackendHostnames(f.Namespace.Name, clientName, vip, "80", 20)
				// every one of the consecutive requests has to succeed (no timeout, no refused
				// connection) and both backends have to serve
				return hits[srv1Name] > 0 && hits[srv2Name] > 0 && backendHitCount(hits) == 20
			}, 90*time.Second, 5*time.Second).Should(gomega.BeTrue(),
				"20 consecutive requests from inside the VPC to VIP %s should all succeed and reach both backends", vip)
			// Once converged, one more burst without a retry: a steady failure rate must not be
			// hidden by Eventually happening to observe a clean burst.
			steadyHits := curlBackendHostnames(f.Namespace.Name, clientName, vip, "80", 20)
			gomega.Expect(backendHitCount(steadyHits)).To(gomega.Equal(20),
				"a second burst of 20 requests to VIP %s must not lose a single request (hits: %v)", vip, steadyHits)
			gomega.Eventually(func() string {
				return observeSourceIP(f.Namespace.Name, clientName, vip, "80")
			}, 30*time.Second, 2*time.Second).Should(gomega.ContainSubstring(lanIP),
				"the backend should see the hairpin SNAT source %s for VIP %s, not the client pod", lanIP, vip)
		}

		ginkgo.By("Verifying both VIPs have a per-identity hairpin SNAT rule on the gateway")
		for _, vip := range []string{lbEip.Status.IP, clusterIP} {
			for _, port := range []struct {
				number   string
				protocol string
			}{{"80", "tcp"}} {
				gomega.Eventually(func() bool {
					return vipHairpinRuleExists(vpcNatGwPodName, vip, port.number, port.protocol, lanIP)
				}, 60*time.Second, 2*time.Second).Should(gomega.BeTrue(),
					"the gateway should hairpin SNAT %s of VIP %s to its own VPC address", port.protocol, vip)
			}
		}

		ginkgo.By("Deleting one backend pod and verifying the rule set shrinks to one backend")
		podClient.DeleteSync(srv2Name)
		gomega.Eventually(func() int {
			rules, err := f.KubeOVNClientSet.KubeovnV1().IptablesDnatRules().List(context.Background(), metav1.ListOptions{LabelSelector: lbRuleSelector})
			if err != nil {
				framework.Logf("failed to list nftable lb dnat rules: %v", err)
				return -1
			}
			return len(rules.Items)
		}, 60*time.Second, 2*time.Second).Should(gomega.Equal(1),
			"controller should remove the share DNAT rules of the deleted backend")

		gomega.Eventually(func() bool {
			return nftDnatMapRuleExists(vpcNatGwPodName, lbEip.Status.IP, "80", "tcp",
				[]string{srv1IP + " . 8080"})
		}, 60*time.Second, 2*time.Second).Should(gomega.BeTrue(),
			"nft DNAT map rule should be rebuilt with the remaining backend")

		gomega.Eventually(func() bool {
			return nftDnatMapRuleExists(vpcNatGwPodName, clusterIP, "80", "tcp",
				[]string{srv1IP + " . 8080"})
		}, 60*time.Second, 2*time.Second).Should(gomega.BeTrue(),
			"the internal VIP should shrink together with the EIP")

		ginkgo.By("Removing the eip annotation and verifying only the EIP identity is cleared")
		curSvc := serviceClient.Get(lbSvcName)
		modifiedSvc := curSvc.DeepCopy()
		delete(modifiedSvc.Annotations, util.EipAnnotation)
		_ = serviceClient.Patch(curSvc, modifiedSvc)
		gomega.Eventually(func() int {
			rules, err := f.KubeOVNClientSet.KubeovnV1().IptablesDnatRules().List(context.Background(), metav1.ListOptions{LabelSelector: lbRuleSelector})
			if err != nil {
				framework.Logf("failed to list nftable lb dnat rules: %v", err)
				return -1
			}
			return len(rules.Items)
		}, 60*time.Second, 2*time.Second).Should(gomega.Equal(1),
			"the ClusterIP identity should retain the remaining backend after the EIP identity is disabled")
		gomega.Eventually(func() int {
			return len(serviceClient.Get(lbSvcName).Status.LoadBalancer.Ingress)
		}, 60*time.Second, 2*time.Second).Should(gomega.Equal(0),
			"disabling the EIP identity should clear the published LoadBalancer ingress IP")

		ginkgo.By("Verifying the EIP identity is released while the ClusterIP identity remains")
		gomega.Eventually(func() bool {
			return nftDnatMapRuleExists(vpcNatGwPodName, lbEip.Status.IP, "80", "tcp", nil)
		}, 60*time.Second, 2*time.Second).Should(gomega.BeFalse(),
			"disabling the EIP identity should delete its nft map")
		gomega.Eventually(func() bool {
			return nftDnatMapRuleExists(vpcNatGwPodName, clusterIP, "80", "tcp", []string{srv1IP + " . 8080"})
		}, 60*time.Second, 2*time.Second).Should(gomega.BeTrue(),
			"the ClusterIP identity should continue serving the remaining backend")
		gomega.Eventually(func() bool {
			return natGwLoAddrExists(vpcNatGwPodName, clusterIP)
		}, 60*time.Second, 2*time.Second).Should(gomega.BeTrue(),
			"the gateway should keep the ClusterIP on lo")
		gomega.Eventually(func() bool {
			return vipHairpinRuleExists(vpcNatGwPodName, lbEip.Status.IP, "80", "tcp", lanIP)
		}, 60*time.Second, 2*time.Second).Should(gomega.BeFalse(),
			"disabling the EIP identity should remove its hairpin rule")
		gomega.Eventually(func() bool {
			return natGwVipPolicyRouteExists(vpcName, lbEip.Status.IP, lanIP)
		}, 60*time.Second, 2*time.Second).Should(gomega.BeFalse(),
			"disabling the EIP identity should remove its VIP route")
		gomega.Expect(vipHairpinRuleExists(vpcNatGwPodName, clusterIP, "80", "tcp", lanIP)).To(gomega.BeTrue(),
			"the ClusterIP identity should keep its hairpin rule")
		gomega.Expect(natGwVipPolicyRouteExists(vpcName, clusterIP, lanIP)).To(gomega.BeTrue(),
			"the ClusterIP identity should keep its VIP route")

		ginkgo.By("Removing the gateway annotation and verifying the ClusterIP identity is cleared")
		curSvc = serviceClient.Get(lbSvcName)
		modifiedSvc = curSvc.DeepCopy()
		delete(modifiedSvc.Annotations, util.VpcNatGatewayAnnotation)
		_ = serviceClient.Patch(curSvc, modifiedSvc)
		gomega.Eventually(func() bool {
			return nftDnatMapRuleExists(vpcNatGwPodName, clusterIP, "80", "tcp", nil)
		}, 60*time.Second, 2*time.Second).Should(gomega.BeFalse(),
			"leaving gateway mode should delete the ClusterIP identity")
		gomega.Eventually(func() bool {
			return natGwLoAddrExists(vpcNatGwPodName, clusterIP)
		}, 60*time.Second, 2*time.Second).Should(gomega.BeFalse(),
			"leaving gateway mode should release the ClusterIP from lo")
		gomega.Eventually(func() bool {
			return vipHairpinRuleExists(vpcNatGwPodName, clusterIP, "80", "tcp", lanIP)
		}, 60*time.Second, 2*time.Second).Should(gomega.BeFalse(),
			"leaving gateway mode should remove the ClusterIP hairpin rule")
		gomega.Eventually(func() bool {
			return natGwVipPolicyRouteExists(vpcName, clusterIP, lanIP)
		}, 60*time.Second, 2*time.Second).Should(gomega.BeFalse(),
			"leaving gateway mode should remove the ClusterIP VIP route")

		ginkgo.By("Deleting the service and verifying all generated rules are cleaned up")
		serviceClient.DeleteSync(lbSvcName)
		gomega.Eventually(func() int {
			rules, err := f.KubeOVNClientSet.KubeovnV1().IptablesDnatRules().List(context.Background(), metav1.ListOptions{LabelSelector: lbRuleSelector})
			if err != nil {
				framework.Logf("failed to list nftable lb dnat rules: %v", err)
				return -1
			}
			return len(rules.Items)
		}, 60*time.Second, 2*time.Second).Should(gomega.Equal(0),
			"controller should delete all generated share DNAT rules when the service is removed")

		gomega.Eventually(func() bool {
			return nftDnatMapRuleExists(vpcNatGwPodName, lbEip.Status.IP, "80", "tcp", nil)
		}, 60*time.Second, 2*time.Second).Should(gomega.BeFalse(),
			"nft DNAT map rule should be removed after the service is deleted")
	})

	framework.ConformanceIt("[nftable-lb-svc-ha] an HA gateway programs both VIPs on every instance and routes them to all of them", func() {
		f.SkipVersionPriorTo(1, 17, "nftable LoadBalancer service on vpc nat gateway (--enable-gw-nftable-lb-svc) was introduced in v1.17")

		randomSuffix := framework.RandomSuffix()
		lbEipName := "nftlbha-eip-" + randomSuffix
		lbSvcName := "nftlbha-svc-" + randomSuffix
		srv1Name := "nftlbha-srv1-" + randomSuffix
		srv2Name := "nftlbha-srv2-" + randomSuffix
		clientName := "nftlbha-client-" + randomSuffix
		appLabel := "nftlbha-app-" + randomSuffix
		const backendPort = "8080"

		overlaySubnetV4Cidr := "10.0.7.0/24"
		overlaySubnetV4Gw := "10.0.7.1"
		lanIP := "10.0.7.254"
		// replicas=2 runs the gateway as a Deployment. In HA mode spec.lanIp is ignored and every
		// replica allocates its own VPC address, so the VPC's default route to lanIP is not what
		// carries the traffic here: the /32 VIP policy routes under test are, which is exactly the
		// behavior this spec pins down.
		// TODO: the shared setup helper always creates the VPC with that static default route to
		// lanIP, which no replica owns in HA mode. It is harmless here (the routes are asserted to
		// carry exactly the live instances, and the traffic uses them), but an HA aware setup that
		// leaves the VPC default route empty would describe the environment better.
		setupVpcNatGwTestEnvironment(
			f, dockerExtNet1Network, attachNetClient,
			subnetClient, vpcClient, vpcNatGwClient,
			vpcName, overlaySubnetName, vpcNatGwName, "",
			overlaySubnetV4Cidr, overlaySubnetV4Gw, lanIP,
			dockerExtNet1Name, networkAttachDefName, net1NicName,
			externalSubnetProvider,
			true, // skipNADSetup: shared NAD created in BeforeAll
			nil,  // no custom annotations
			"",   // gwNamespace: use default (PodNamespace)
			2,
		)

		ginkgo.By("Creating iptables eip for the HA nftable lb service")
		lbEip := framework.MakeIptablesEIP(lbEipName, "", "", "", vpcNatGwName, "", "")
		_ = iptablesEIPClient.CreateSync(lbEip)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up HA nftable lb eip " + lbEipName)
			iptablesEIPClient.DeleteSync(lbEipName)
		})
		lbEip = iptablesEIPClient.Get(lbEipName)
		framework.ExpectNotEmpty(lbEip.Status.IP, "HA nftable lb eip should have an IPv4 address")

		ginkgo.By("Creating two backend pod and a client pod in the overlay subnet")
		podLabels := map[string]string{"app": appLabel}
		podAnnotations := map[string]string{util.LogicalSwitchAnnotation: overlaySubnetName}
		serverArgs := []string{"netexec", "--http-port", backendPort}
		for _, name := range []string{srv1Name, srv2Name} {
			pod := framework.MakePod(f.Namespace.Name, name, podLabels, podAnnotations, framework.AgnhostImage, nil, serverArgs)
			_ = podClient.CreateSync(pod)
			ginkgo.DeferCleanup(func() {
				ginkgo.By("Cleaning up server pod " + name)
				podClient.DeleteSync(name)
			})
		}
		clientPod := framework.MakePod(f.Namespace.Name, clientName, nil, podAnnotations, framework.AgnhostImage, nil, []string{"pause"})
		_ = podClient.CreateSync(clientPod)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up client pod " + clientName)
			podClient.DeleteSync(clientName)
		})
		srv1IP := podClient.GetPod(srv1Name).Annotations[util.IPAddressAnnotation]
		srv2IP := podClient.GetPod(srv2Name).Annotations[util.IPAddressAnnotation]
		framework.ExpectNotEmpty(srv1IP, "server pod 1 should have an IP assigned")
		framework.ExpectNotEmpty(srv2IP, "server pod 2 should have an IP assigned")

		ginkgo.By("Creating a LoadBalancer service referencing the eip")
		serviceClient := f.ServiceClient()
		ports := []corev1.ServicePort{{
			Name:       "http",
			Protocol:   corev1.ProtocolTCP,
			Port:       80,
			TargetPort: intstr.FromInt32(8080),
		}}
		svc := framework.MakeService(lbSvcName, corev1.ServiceTypeLoadBalancer,
			map[string]string{util.EipAnnotation: lbEipName, util.VpcNatGatewayAnnotation: vpcNatGwName}, podLabels, ports, corev1.ServiceAffinityNone)
		_ = serviceClient.Create(svc)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up HA nftable lb service " + lbSvcName)
			serviceClient.DeleteSync(lbSvcName)
		})
		clusterIP := serviceClient.Get(lbSvcName).Spec.ClusterIP
		framework.ExpectNotEmpty(clusterIP, "the service should have a ClusterIP")
		backends := []string{srv1IP + " . " + backendPort, srv2IP + " . " + backendPort}

		ginkgo.By("Verifying both gateway instances hold both share DNAT identities")
		gomega.Eventually(func() bool {
			instances := natGwInstances(f, vpcNatGwName)
			if len(instances) != 2 {
				return false
			}
			for podName := range instances {
				for _, vip := range []string{lbEip.Status.IP, clusterIP} {
					if !nftDnatMapRuleExists(podName, vip, "80", "tcp", backends) {
						return false
					}
				}
			}
			return true
		}, 2*time.Minute, 5*time.Second).Should(gomega.BeTrue(),
			"every gateway instance must program both VIPs with the service backends")

		ginkgo.By("Verifying every VIP route carries exactly the live gateway instances as next hops")
		for _, vip := range []string{lbEip.Status.IP, clusterIP} {
			gomega.Eventually(func() bool {
				instances := natGwInstances(f, vpcNatGwName)
				if len(instances) != 2 {
					return false
				}
				return slices.Equal(natGwVipPolicyRouteNextHops(natGwVipPolicyRouteLine(vpcName, vip)), natGwInstanceIPs(instances))
			}, 2*time.Minute, 5*time.Second).Should(gomega.BeTrue(),
				"the VIP route of %s must reuse exactly every ready gateway instance (ECMP)", vip)
		}

		// TODO: the hairpin SNAT of an HA gateway is proven implicitly here (a request DNAT'd by one
		// replica only completes if that replica SNAT'd it, because the backend's reply would otherwise
		// bypass the gateway). An explicit assertion that the backend sees one of the live instances'
		// VPC addresses would state the same property directly.
		ginkgo.By("Verifying in-VPC traffic works through the HA gateway on both VIPs")
		for _, vip := range []string{lbEip.Status.IP, clusterIP} {
			gomega.Eventually(func() bool {
				hits := curlBackendHostnames(f.Namespace.Name, clientName, vip, "80", 20)
				return hits[srv1Name] > 0 && hits[srv2Name] > 0 && backendHitCount(hits) == 20
			}, 2*time.Minute, 5*time.Second).Should(gomega.BeTrue(),
				"20 consecutive requests to VIP %s must all succeed and reach both backends", vip)
			steadyHits := curlBackendHostnames(f.Namespace.Name, clientName, vip, "80", 20)
			gomega.Expect(backendHitCount(steadyHits)).To(gomega.Equal(20),
				"a second burst of 20 requests to VIP %s must not lose a single request (hits: %v)", vip, steadyHits)
		}

		ginkgo.By("Deleting one gateway instance and verifying the VIPs converge to the remaining one")
		var deleted string
		instances := natGwInstances(f, vpcNatGwName)
		for podName := range instances {
			deleted = podName
			break
		}
		framework.ExpectNotEmpty(deleted, "at least one gateway instance should be running")
		framework.ExpectNoError(f.ClientSet.CoreV1().Pods(framework.KubeOvnNamespace).Delete(
			context.Background(), deleted, metav1.DeleteOptions{},
		))

		// Wait for the replacement to be ready before checking convergence, otherwise the route still
		// lists the terminating instance and "it contains the live IPs" would hold vacuously.
		gomega.Eventually(func() bool {
			instances := natGwInstances(f, vpcNatGwName)
			_, terminating := instances[deleted]
			return len(instances) == 2 && !terminating
		}, 3*time.Minute, 5*time.Second).Should(gomega.BeTrue(),
			"the deleted gateway instance %s should be replaced by a ready one", deleted)

		for _, vip := range []string{lbEip.Status.IP, clusterIP} {
			gomega.Eventually(func() bool {
				instances := natGwInstances(f, vpcNatGwName)
				if len(instances) == 0 {
					return false
				}
				return slices.Equal(natGwVipPolicyRouteNextHops(natGwVipPolicyRouteLine(vpcName, vip)), natGwInstanceIPs(instances))
			}, 3*time.Minute, 5*time.Second).Should(gomega.BeTrue(),
				"the VIP route of %s must carry exactly the live gateway instances after %s is deleted", vip, deleted)
		}

		ginkgo.By("Verifying in-VPC traffic still works after the instance is replaced")
		gomega.Eventually(func() bool {
			hits := curlBackendHostnames(f.Namespace.Name, clientName, clusterIP, "80", 20)
			return hits[srv1Name] > 0 && hits[srv2Name] > 0 && backendHitCount(hits) == 20
		}, 3*time.Minute, 5*time.Second).Should(gomega.BeTrue(),
			"the internal VIP must keep serving 20 consecutive requests after a gateway instance is replaced")
	})

	framework.ConformanceIt("[nftable-lb-svc-clusterip] a ClusterIP service is served by its gateway, through the internal VIP alone", func() {
		f.SkipVersionPriorTo(1, 17, "nftable ClusterIP service on vpc nat gateway (--enable-gw-nftable-svc-cluster-ip) was introduced in v1.17")

		randomSuffix := framework.RandomSuffix()
		svcName := "nftcip-svc-" + randomSuffix
		srv1Name := "nftcip-srv1-" + randomSuffix
		srv2Name := "nftcip-srv2-" + randomSuffix
		clientName := "nftcip-client-" + randomSuffix
		appLabel := "nftcip-app-" + randomSuffix

		overlaySubnetV4Cidr := "10.0.12.0/24"
		overlaySubnetV4Gw := "10.0.12.1"
		lanIP := "10.0.12.254"
		setupVpcNatGwTestEnvironment(
			f, dockerExtNet1Network, attachNetClient,
			subnetClient, vpcClient, vpcNatGwClient,
			vpcName, overlaySubnetName, vpcNatGwName, "",
			overlaySubnetV4Cidr, overlaySubnetV4Gw, lanIP,
			dockerExtNet1Name, networkAttachDefName, net1NicName,
			externalSubnetProvider,
			true, // skipNADSetup: shared NAD created in BeforeAll
			nil,  // no custom annotations
			"",   // gwNamespace: use default (PodNamespace)
			0,
		)

		vpcNatGwPodName := util.GenNatGwPodName(vpcNatGwName)

		ginkgo.By("Creating two backend server pods in the overlay subnet")
		podLabels := map[string]string{"app": appLabel}
		podAnnotations := map[string]string{util.LogicalSwitchAnnotation: overlaySubnetName}
		serverArgs := []string{"netexec", "--http-port", "8080"}

		clientPod := framework.MakePod(f.Namespace.Name, clientName, nil, podAnnotations, framework.AgnhostImage, nil, []string{"pause"})
		_ = podClient.CreateSync(clientPod)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up client pod " + clientName)
			podClient.DeleteSync(clientName)
		})

		srvIPs := map[string]string{}
		for _, name := range []string{srv1Name, srv2Name} {
			srv := framework.MakePod(f.Namespace.Name, name, podLabels, podAnnotations, framework.AgnhostImage, nil, serverArgs)
			_ = podClient.CreateSync(srv)
			ginkgo.DeferCleanup(func() {
				ginkgo.By("Cleaning up server pod " + name)
				podClient.DeleteSync(name)
			})
			srvIPs[name] = podClient.GetPod(name).Annotations[util.IPAddressAnnotation]
			framework.ExpectNotEmpty(srvIPs[name], "server pod %s should have an IP assigned", name)
		}

		ginkgo.By("Creating a ClusterIP service that names its gateway, with no eip")
		serviceClient := f.ServiceClient()
		ports := []corev1.ServicePort{{
			Name:       "http",
			Protocol:   corev1.ProtocolTCP,
			Port:       80,
			TargetPort: intstr.FromInt32(8080),
		}}
		svc := framework.MakeService(svcName, corev1.ServiceTypeClusterIP,
			map[string]string{util.VpcNatGatewayAnnotation: vpcNatGwName}, podLabels, ports, corev1.ServiceAffinityNone)
		_ = serviceClient.Create(svc)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up ClusterIP service " + svcName)
			serviceClient.DeleteSync(svcName)
		})

		clusterIP := serviceClient.Get(svcName).Spec.ClusterIP
		framework.ExpectNotEmpty(clusterIP, "the service should have a ClusterIP")

		ginkgo.By("Verifying one share DNAT rule serves only the internal VIP, on the named gateway")
		lbRuleSelector := fmt.Sprintf("%s=%s,%s=%s", util.NftableLbSvcNsLabel, f.Namespace.Name, util.NftableLbSvcNameLabel, svcName)
		ownedRules := func() []apiv1.IptablesDnatRule {
			rules, err := f.KubeOVNClientSet.KubeovnV1().IptablesDnatRules().List(context.Background(), metav1.ListOptions{LabelSelector: lbRuleSelector})
			if err != nil {
				framework.Logf("failed to list nftable lb dnat rules: %v", err)
				return nil
			}
			return rules.Items
		}
		// one rule per ready backend (and per servicePort), all serving the same internal VIP
		gomega.Eventually(func() int { return len(ownedRules()) }, 60*time.Second, 2*time.Second).
			Should(gomega.Equal(2), "one share DNAT rule per servicePort and ready backend")
		backends := map[string]bool{}
		for _, rule := range ownedRules() {
			gomega.Expect(rule.Spec.ClusterIP).To(gomega.Equal(clusterIP), "the rule serves the internal VIP")
			gomega.Expect(rule.Spec.EIP).To(gomega.BeEmpty(), "a ClusterIP service has no public address")
			gomega.Expect(rule.Labels[util.VpcNatGatewayNameLabel]).To(gomega.Equal(vpcNatGwName), "the accounting label identifies the serving gateway")
			gomega.Expect(rule.Spec.Type).To(gomega.Equal(apiv1.DnatRuleTypeShare))
			gomega.Expect(rule.Spec.ExternalPort).To(gomega.Equal("80"))
			gomega.Expect(rule.Spec.InternalPort).To(gomega.Equal("8080"))
			backends[rule.Spec.InternalIP] = true
		}
		gomega.Expect(backends).To(gomega.HaveLen(2), "both ready backends have to be programmed")

		ginkgo.By("Verifying the gateway holds the internal VIP and programs it as a share DNAT identity")
		gomega.Eventually(func() bool {
			return natGwLoAddrExists(vpcNatGwPodName, clusterIP)
		}, 60*time.Second, 2*time.Second).Should(gomega.BeTrue(),
			"the gateway should hold the ClusterIP on lo")
		gomega.Eventually(func() bool {
			return nftDnatMapRuleExists(vpcNatGwPodName, clusterIP, "80", "tcp",
				[]string{srvIPs[srv1Name] + " . 8080", srvIPs[srv2Name] + " . 8080"})
		}, 60*time.Second, 2*time.Second).Should(gomega.BeTrue(),
			"the internal VIP should be a share DNAT identity with every ready backend")
		gomega.Eventually(func() bool {
			return natGwVipPolicyRouteExists(vpcName, clusterIP, lanIP)
		}, 60*time.Second, 2*time.Second).Should(gomega.BeTrue(),
			"VPC traffic destined for the internal VIP should be routed to the gateway")

		ginkgo.By("Verifying in-VPC traffic reaches both backends through the gateway")
		gomega.Eventually(func() bool {
			hits := curlBackendHostnames(f.Namespace.Name, clientName, clusterIP, "80", 20)
			return hits[srv1Name] > 0 && hits[srv2Name] > 0 && backendHitCount(hits) == 20
		}, 120*time.Second, 5*time.Second).Should(gomega.BeTrue(),
			"20 consecutive requests to the ClusterIP must all succeed and reach both backends")

		ginkgo.By("Verifying a manual share record is rejected or stays inert")
		manualEipName := "nftcip-eip-" + randomSuffix
		manualRuleName := "nftcip-manual-" + randomSuffix
		manualEip := framework.MakeIptablesEIP(manualEipName, "", "", "", vpcNatGwName, "", "")
		_ = iptablesEIPClient.CreateSync(manualEip)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up the hand-managed eip " + manualEipName)
			iptablesEIPClient.DeleteSync(manualEipName)
		})
		manualEip = iptablesEIPClient.Get(manualEipName)
		framework.ExpectNotEmpty(manualEip.Status.IP, "the hand-managed eip should have an IPv4 address")
		manualRule := framework.MakeShareIptablesDnatRule(manualRuleName, manualEipName, "8081", "tcp", srvIPs[srv1Name], "8080")
		_, createErr := iptablesDnatRuleClient.CreateRaw(manualRule)
		if createErr != nil {
			gomega.Expect(createErr.Error()).To(gomega.ContainSubstring("reserved for nftable LB Service accounting records"))
		} else {
			ginkgo.DeferCleanup(func() {
				ginkgo.By("Cleaning up the inert hand-managed share dnat record " + manualRuleName)
				iptablesDnatRuleClient.DeleteSync(manualRuleName)
			})
			gomega.Consistently(func() bool {
				rule := iptablesDnatRuleClient.Get(manualRuleName)
				return rule.Status.Ready
			}, 10*time.Second, time.Second).Should(gomega.BeFalse(),
				"a hand-created share record must not program gateway NAT")
		}
		gomega.Consistently(func() bool {
			return natGwLoAddrExists(vpcNatGwPodName, clusterIP)
		}, 15*time.Second, 3*time.Second).Should(gomega.BeTrue(),
			"the Service ClusterIP must remain held on its gateway")
		gomega.Eventually(func() bool {
			return natGwVipPolicyRouteExists(vpcName, clusterIP, lanIP)
		}, 60*time.Second, 2*time.Second).Should(gomega.BeTrue(),
			"the Service VIP route must remain programmed")

		ginkgo.By("Removing the gateway annotation and verifying every piece of state is released")
		curSvc := serviceClient.Get(svcName)
		modifiedSvc := curSvc.DeepCopy()
		delete(modifiedSvc.Annotations, util.VpcNatGatewayAnnotation)
		_ = serviceClient.Patch(curSvc, modifiedSvc)
		gomega.Eventually(func() int { return len(ownedRules()) }, 60*time.Second, 2*time.Second).
			Should(gomega.Equal(0), "leaving nftable-lb-svc mode should delete all generated rules")
		gomega.Eventually(func() bool {
			return natGwLoAddrExists(vpcNatGwPodName, clusterIP)
		}, 60*time.Second, 2*time.Second).Should(gomega.BeFalse(),
			"leaving nftable-lb-svc mode should release the ClusterIP from lo")
		gomega.Eventually(func() bool {
			return natGwVipPolicyRouteExists(vpcName, clusterIP, lanIP)
		}, 60*time.Second, 2*time.Second).Should(gomega.BeFalse(),
			"the VIP route should be removed once no rule references it")
	})

	framework.ConformanceIt("[nftable-lb-svc-clusterip-ha] an HA gateway holds and serves a ClusterIP service on every instance", func() {
		f.SkipVersionPriorTo(1, 17, "nftable ClusterIP service on vpc nat gateway (--enable-gw-nftable-svc-cluster-ip) was introduced in v1.17")

		randomSuffix := framework.RandomSuffix()
		svcName := "nftcipha-svc-" + randomSuffix
		srv1Name := "nftcipha-srv1-" + randomSuffix
		srv2Name := "nftcipha-srv2-" + randomSuffix
		clientName := "nftcipha-client-" + randomSuffix
		appLabel := "nftcipha-app-" + randomSuffix
		const backendPort = "8080"

		overlaySubnetV4Cidr := "10.0.13.0/24"
		overlaySubnetV4Gw := "10.0.13.1"
		lanIP := "10.0.13.254"
		// replicas=2 runs the gateway as a Deployment, so every instance has its own VPC address
		// and the VIP has to be held and served by all of them (see the LoadBalancer HA spec).
		setupVpcNatGwTestEnvironment(
			f, dockerExtNet1Network, attachNetClient,
			subnetClient, vpcClient, vpcNatGwClient,
			vpcName, overlaySubnetName, vpcNatGwName, "",
			overlaySubnetV4Cidr, overlaySubnetV4Gw, lanIP,
			dockerExtNet1Name, networkAttachDefName, net1NicName,
			externalSubnetProvider,
			true, // skipNADSetup: shared NAD created in BeforeAll
			nil,  // no custom annotations
			"",   // gwNamespace: use default (PodNamespace)
			2,
		)

		ginkgo.By("Creating two backend pods and a client pod in the overlay subnet")
		podLabels := map[string]string{"app": appLabel}
		podAnnotations := map[string]string{util.LogicalSwitchAnnotation: overlaySubnetName}
		serverArgs := []string{"netexec", "--http-port", backendPort}
		srvIPs := map[string]string{}
		for _, name := range []string{srv1Name, srv2Name} {
			pod := framework.MakePod(f.Namespace.Name, name, podLabels, podAnnotations, framework.AgnhostImage, nil, serverArgs)
			_ = podClient.CreateSync(pod)
			ginkgo.DeferCleanup(func() {
				ginkgo.By("Cleaning up server pod " + name)
				podClient.DeleteSync(name)
			})
			srvIPs[name] = podClient.GetPod(name).Annotations[util.IPAddressAnnotation]
			framework.ExpectNotEmpty(srvIPs[name], "server pod %s should have an IP assigned", name)
		}
		clientPod := framework.MakePod(f.Namespace.Name, clientName, nil, podAnnotations, framework.AgnhostImage, nil, []string{"pause"})
		_ = podClient.CreateSync(clientPod)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up client pod " + clientName)
			podClient.DeleteSync(clientName)
		})

		ginkgo.By("Creating a ClusterIP service that names its gateway, with no eip")
		serviceClient := f.ServiceClient()
		ports := []corev1.ServicePort{{
			Name:       "http",
			Protocol:   corev1.ProtocolTCP,
			Port:       80,
			TargetPort: intstr.FromInt32(8080),
		}}
		svc := framework.MakeService(svcName, corev1.ServiceTypeClusterIP,
			map[string]string{util.VpcNatGatewayAnnotation: vpcNatGwName}, podLabels, ports, corev1.ServiceAffinityNone)
		_ = serviceClient.Create(svc)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up ClusterIP service " + svcName)
			serviceClient.DeleteSync(svcName)
		})
		clusterIP := serviceClient.Get(svcName).Spec.ClusterIP
		framework.ExpectNotEmpty(clusterIP, "the service should have a ClusterIP")
		backends := []string{srvIPs[srv1Name] + " . " + backendPort, srvIPs[srv2Name] + " . " + backendPort}

		ginkgo.By("Verifying every gateway instance holds the VIP and programs it with all backends")
		// A request can be hashed to any instance, so each of them has to hold the address and
		// carry the share DNAT identity: one instance missing its state drops the connections
		// ECMP sends to it.
		gomega.Eventually(func() bool {
			instances := natGwInstances(f, vpcNatGwName)
			if len(instances) != 2 {
				return false
			}
			for podName := range instances {
				if !natGwLoAddrExists(podName, clusterIP) {
					return false
				}
				if !nftDnatMapRuleExists(podName, clusterIP, "80", "tcp", backends) {
					return false
				}
			}
			return true
		}, 2*time.Minute, 5*time.Second).Should(gomega.BeTrue(),
			"every gateway instance must hold the ClusterIP and program it with both backends")

		ginkgo.By("Verifying the VIP route carries exactly the live gateway instances as next hops")
		gomega.Eventually(func() bool {
			instances := natGwInstances(f, vpcNatGwName)
			if len(instances) != 2 {
				return false
			}
			return slices.Equal(natGwVipPolicyRouteNextHops(natGwVipPolicyRouteLine(vpcName, clusterIP)), natGwInstanceIPs(instances))
		}, 2*time.Minute, 5*time.Second).Should(gomega.BeTrue(),
			"the VIP route must reuse exactly every ready gateway instance (ECMP)")

		ginkgo.By("Verifying in-VPC traffic to the ClusterIP is served through the HA gateway")
		gomega.Eventually(func() bool {
			hits := curlBackendHostnames(f.Namespace.Name, clientName, clusterIP, "80", 20)
			return hits[srv1Name] > 0 && hits[srv2Name] > 0 && backendHitCount(hits) == 20
		}, 2*time.Minute, 5*time.Second).Should(gomega.BeTrue(),
			"20 consecutive requests to the ClusterIP must all succeed and reach both backends")

		ginkgo.By("Deleting one gateway instance and verifying the VIP converges to the replacement")
		var deleted string
		for podName := range natGwInstances(f, vpcNatGwName) {
			deleted = podName
			break
		}
		framework.ExpectNotEmpty(deleted, "at least one gateway instance should be running")
		framework.ExpectNoError(f.ClientSet.CoreV1().Pods(framework.KubeOvnNamespace).Delete(
			context.Background(), deleted, metav1.DeleteOptions{},
		))

		// Wait for the replacement to be ready, otherwise the route would still list the
		// terminating instance and "it contains the live IPs" would hold vacuously.
		gomega.Eventually(func() bool {
			instances := natGwInstances(f, vpcNatGwName)
			_, terminating := instances[deleted]
			return len(instances) == 2 && !terminating
		}, 3*time.Minute, 5*time.Second).Should(gomega.BeTrue(),
			"the deleted gateway instance %s should be replaced by a ready one", deleted)

		gomega.Eventually(func() bool {
			instances := natGwInstances(f, vpcNatGwName)
			if len(instances) == 0 {
				return false
			}
			return slices.Equal(natGwVipPolicyRouteNextHops(natGwVipPolicyRouteLine(vpcName, clusterIP)), natGwInstanceIPs(instances))
		}, 3*time.Minute, 5*time.Second).Should(gomega.BeTrue(),
			"the VIP route must carry exactly the live gateway instances after %s is deleted", deleted)

		ginkgo.By("Verifying the ClusterIP keeps serving traffic after the instance is replaced")
		gomega.Eventually(func() bool {
			hits := curlBackendHostnames(f.Namespace.Name, clientName, clusterIP, "80", 20)
			return hits[srv1Name] > 0 && hits[srv2Name] > 0 && backendHitCount(hits) == 20
		}, 3*time.Minute, 5*time.Second).Should(gomega.BeTrue(),
			"the ClusterIP must keep serving 20 consecutive requests after a gateway instance is replaced")
	})

	framework.ConformanceIt("[nftable-lb-svc-dualnic] dual-NIC backend: the gateway-VPC NIC IP is used, not the default-VPC endpoint IP", func() {
		f.SkipVersionPriorTo(1, 17, "nftable LoadBalancer service on vpc nat gateway (--enable-gw-nftable-lb-svc) was introduced in v1.17")

		randomSuffix := framework.RandomSuffix()
		lbEipName := "nftlb2-eip-" + randomSuffix
		lbSvcName := "nftlb2-svc-" + randomSuffix
		srvName := "nftlb2-srv-" + randomSuffix
		appLabel := "nftlb2-app-" + randomSuffix
		attachNadName := "nftlb2-nad-" + randomSuffix
		attachSubnetName := "nftlb2-attach-" + randomSuffix

		overlaySubnetV4Cidr := "10.0.7.0/24"
		overlaySubnetV4Gw := "10.0.7.1"
		lanIP := "10.0.7.254"
		setupVpcNatGwTestEnvironment(
			f, dockerExtNet1Network, attachNetClient,
			subnetClient, vpcClient, vpcNatGwClient,
			vpcName, overlaySubnetName, vpcNatGwName, "",
			overlaySubnetV4Cidr, overlaySubnetV4Gw, lanIP,
			dockerExtNet1Name, networkAttachDefName, net1NicName,
			externalSubnetProvider,
			true, nil, "", 0,
		)

		ginkgo.By("Creating iptables eip for nftable lb service")
		lbEip := framework.MakeIptablesEIP(lbEipName, "", "", "", vpcNatGwName, "", "")
		_ = iptablesEIPClient.CreateSync(lbEip)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up nftable lb eip " + lbEipName)
			iptablesEIPClient.DeleteSync(lbEipName)
		})
		lbEip = iptablesEIPClient.Get(lbEipName)
		framework.ExpectNotEmpty(lbEip.Status.IP, "nftable lb eip should have an IPv4 address")

		// A NIC attached to a kube-ovn subnet in the gateway's VPC. The backend's primary NIC
		// stays in the default VPC (reachable by kube-proxy, not by the gateway), so the
		// controller must DNAT to this gateway-VPC NIC instead of the k8s endpoint IP.
		attachProvider := fmt.Sprintf("%s.%s.%s", attachNadName, f.Namespace.Name, util.OvnProvider)
		nadClient := f.NetworkAttachmentDefinitionClient()

		ginkgo.By("Creating attachment NAD " + attachNadName)
		attachNad := framework.MakeOVNNetworkAttachmentDefinition(attachNadName, f.Namespace.Name, attachProvider, nil)
		_ = nadClient.Create(attachNad)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up attachment nad " + attachNadName)
			nadClient.Delete(attachNadName)
		})

		ginkgo.By("Creating attachment subnet " + attachSubnetName + " in vpc " + vpcName)
		attachSubnet := framework.MakeSubnet(attachSubnetName, "", "10.0.8.0/24", "10.0.8.1", vpcName, attachProvider, nil, nil, nil)
		_ = subnetClient.CreateSync(attachSubnet)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up attachment subnet " + attachSubnetName)
			subnetClient.DeleteSync(attachSubnetName)
		})

		ginkgo.By("Creating a dual-NIC backend pod (primary in default VPC, secondary in the gateway VPC)")
		serverPort := "8080"
		serverArgs := []string{"netexec", "--http-port", serverPort}
		podLabels := map[string]string{"app": appLabel}
		podAnnotations := map[string]string{nadv1.NetworkAttachmentAnnot: fmt.Sprintf("%s/%s", f.Namespace.Name, attachNadName)}
		srv := framework.MakePod(f.Namespace.Name, srvName, podLabels, podAnnotations, framework.AgnhostImage, nil, serverArgs)
		_ = podClient.CreateSync(srv)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up server pod " + srvName)
			podClient.DeleteSync(srvName)
		})

		srvPod := podClient.GetPod(srvName)
		primaryIP := srvPod.Annotations[util.IPAddressAnnotation]
		gwVpcIP := srvPod.Annotations[fmt.Sprintf(util.IPAddressAnnotationTemplate, attachProvider)]
		framework.ExpectNotEmpty(primaryIP, "backend primary (default-VPC) IP should be assigned")
		framework.ExpectNotEmpty(gwVpcIP, "backend gateway-VPC NIC IP should be assigned")
		framework.Logf("dual-NIC backend: primary(default-vpc)=%s gateway-vpc=%s", primaryIP, gwVpcIP)

		ginkgo.By("Creating a LoadBalancer service referencing the eip")
		serviceClient := f.ServiceClient()
		ports := []corev1.ServicePort{{
			Name:       "http",
			Protocol:   corev1.ProtocolTCP,
			Port:       80,
			TargetPort: intstr.FromInt32(8080),
		}}
		svc := framework.MakeService(lbSvcName, corev1.ServiceTypeLoadBalancer,
			map[string]string{util.EipAnnotation: lbEipName, util.VpcNatGatewayAnnotation: vpcNatGwName}, podLabels, ports, corev1.ServiceAffinityNone)
		_ = serviceClient.Create(svc)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up nftable lb service " + lbSvcName)
			serviceClient.DeleteSync(lbSvcName)
		})

		ginkgo.By("Verifying exactly one share DNAT rule is generated")
		lbRuleSelector := fmt.Sprintf("%s=%s,%s=%s", util.NftableLbSvcNsLabel, f.Namespace.Name, util.NftableLbSvcNameLabel, lbSvcName)
		gomega.Eventually(func() int {
			rules, err := f.KubeOVNClientSet.KubeovnV1().IptablesDnatRules().List(context.Background(), metav1.ListOptions{LabelSelector: lbRuleSelector})
			if err != nil {
				framework.Logf("failed to list nftable lb dnat rules: %v", err)
				return -1
			}
			return len(rules.Items)
		}, 60*time.Second, 2*time.Second).Should(gomega.Equal(1),
			"controller should create one share DNAT rule for the single backend")

		ginkgo.By("Verifying the rule targets the gateway-VPC NIC IP, not the default-VPC endpoint IP")
		rules, err := f.KubeOVNClientSet.KubeovnV1().IptablesDnatRules().List(context.Background(), metav1.ListOptions{LabelSelector: lbRuleSelector})
		framework.ExpectNoError(err)
		gomega.Expect(rules.Items).To(gomega.HaveLen(1))
		gomega.Expect(rules.Items[0].Spec.InternalIP).To(gomega.Equal(gwVpcIP),
			"share DNAT must target the gateway-VPC NIC IP")
		gomega.Expect(rules.Items[0].Spec.InternalIP).NotTo(gomega.Equal(primaryIP),
			"share DNAT must not target the default-VPC endpoint IP the gateway cannot reach")
	})

	framework.ConformanceIt("[nftable-lb-svc-conflict] a second service on the same EIP:port is rejected", func() {
		f.SkipVersionPriorTo(1, 17, "nftable LoadBalancer service on vpc nat gateway (--enable-gw-nftable-lb-svc) was introduced in v1.17")

		randomSuffix := framework.RandomSuffix()
		lbEipName := "nftlbc-eip-" + randomSuffix
		winnerSvcName := "nftlbc-a-" + randomSuffix
		rejectedSvcName := "nftlbc-z-" + randomSuffix
		srvName := "nftlbc-srv-" + randomSuffix
		appLabel := "nftlbc-app-" + randomSuffix

		overlaySubnetV4Cidr := "10.0.8.0/24"
		overlaySubnetV4Gw := "10.0.8.1"
		lanIP := "10.0.8.254"
		natgwQoS := ""
		setupVpcNatGwTestEnvironment(
			f, dockerExtNet1Network, attachNetClient,
			subnetClient, vpcClient, vpcNatGwClient,
			vpcName, overlaySubnetName, vpcNatGwName, natgwQoS,
			overlaySubnetV4Cidr, overlaySubnetV4Gw, lanIP,
			dockerExtNet1Name, networkAttachDefName, net1NicName,
			externalSubnetProvider,
			true, // skipNADSetup: shared NAD created in BeforeAll
			nil,  // no custom annotations
			"",   // gwNamespace: use default (PodNamespace)
			0,
		)

		ginkgo.By("Creating iptables eip for the conflict test")
		lbEip := framework.MakeIptablesEIP(lbEipName, "", "", "", vpcNatGwName, "", "")
		_ = iptablesEIPClient.CreateSync(lbEip)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up conflict eip " + lbEipName)
			iptablesEIPClient.DeleteSync(lbEipName)
		})
		lbEip = iptablesEIPClient.Get(lbEipName)
		framework.ExpectNotEmpty(lbEip.Status.IP, "conflict test eip should have an IPv4 address")

		ginkgo.By("Creating a backend server pod in the overlay subnet")
		serverArgs := []string{"netexec", "--http-port", "8080"}
		podLabels := map[string]string{"app": appLabel}
		podAnnotations := map[string]string{util.LogicalSwitchAnnotation: overlaySubnetName}
		srv := framework.MakePod(f.Namespace.Name, srvName, podLabels, podAnnotations, framework.AgnhostImage, nil, serverArgs)
		_ = podClient.CreateSync(srv)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up server pod " + srvName)
			podClient.DeleteSync(srvName)
		})
		srvIP := podClient.GetPod(srvName).Annotations[util.IPAddressAnnotation]
		framework.ExpectNotEmpty(srvIP, "server pod should have an IP assigned")

		ports := []corev1.ServicePort{{
			Name:       "http",
			Protocol:   corev1.ProtocolTCP,
			Port:       80,
			TargetPort: intstr.FromInt32(8080),
		}}
		serviceClient := f.ServiceClient()

		ginkgo.By("Creating the winning LoadBalancer service referencing the eip and port")
		winnerSvc := framework.MakeService(winnerSvcName, corev1.ServiceTypeLoadBalancer,
			map[string]string{util.EipAnnotation: lbEipName, util.VpcNatGatewayAnnotation: vpcNatGwName}, podLabels, ports, corev1.ServiceAffinityNone)
		_ = serviceClient.Create(winnerSvc)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up winner service " + winnerSvcName)
			serviceClient.DeleteSync(winnerSvcName)
		})

		ownedEipRuleCount := func(svcName string) func() int {
			selector := fmt.Sprintf("%s=%s,%s=%s", util.NftableLbSvcNsLabel, f.Namespace.Name, util.NftableLbSvcNameLabel, svcName)
			return func() int {
				rules, err := f.KubeOVNClientSet.KubeovnV1().IptablesDnatRules().List(context.Background(), metav1.ListOptions{LabelSelector: selector})
				if err != nil {
					framework.Logf("failed to list nftable lb dnat rules: %v", err)
					return -1
				}
				count := 0
				for _, rule := range rules.Items {
					if rule.Spec.EIP != "" {
						count++
					}
				}
				return count
			}
		}

		vpcNatGwPodName := util.GenNatGwPodName(vpcNatGwName)
		ginkgo.By("Verifying the winner (smaller name) programs the identity")
		gomega.Eventually(ownedEipRuleCount(winnerSvcName), 60*time.Second, 2*time.Second).Should(gomega.Equal(1),
			"the lexicographically smaller service should own the contested identity")
		ginkgo.By("Verifying the winner's nft map already holds its backend before the loser exists")
		gomega.Eventually(func() bool {
			return nftDnatMapRuleExists(vpcNatGwPodName, lbEip.Status.IP, "80", "tcp", []string{srvIP + " . 8080"})
		}, 60*time.Second, 2*time.Second).Should(gomega.BeTrue(),
			"the winner should program the contested identity before any competitor reconciles")

		// A second Service declaring the same EIP and external port would program the same share
		// DNAT identity, which maps to one backend set. The webhook rejects it outright, and the
		// controller arbitrates whatever races past admission; the webhook is an optional
		// component, so both outcomes are asserted (the identity stays with the winner either way).
		ginkgo.By("Creating a second service on the same eip and port")
		rejectedSvc := framework.MakeService(rejectedSvcName, corev1.ServiceTypeLoadBalancer,
			map[string]string{util.EipAnnotation: lbEipName, util.VpcNatGatewayAnnotation: vpcNatGwName}, podLabels, ports, corev1.ServiceAffinityNone)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up rejected service " + rejectedSvcName)
			serviceClient.Delete(rejectedSvcName)
		})
		_, createErr := f.ClientSet.CoreV1().Services(f.Namespace.Name).Create(context.Background(), rejectedSvc, metav1.CreateOptions{})
		if createErr != nil {
			gomega.Expect(createErr.Error()).To(gomega.ContainSubstring("already used by service " + f.Namespace.Name + "/" + winnerSvcName))
		}

		ginkgo.By("Verifying the second service programs nothing and the winner keeps the identity")
		gomega.Consistently(ownedEipRuleCount(rejectedSvcName), 15*time.Second, 3*time.Second).Should(gomega.Equal(0),
			"the loser of the contested identity must not program it")
		gomega.Consistently(func() bool {
			return nftDnatMapRuleExists(vpcNatGwPodName, lbEip.Status.IP, "80", "tcp", []string{srvIP + " . 8080"})
		}, 15*time.Second, 3*time.Second).Should(gomega.BeTrue(),
			"the winner must keep the identity it already programmed")
	})

	// Several LoadBalancer Services share one gateway: two of them share an EIP on different
	// ports, a third uses another EIP. Each (vip, port) identity must carry only its own backends,
	// and a change to one Service must leave the others alone, which is what makes the gateway
	// usable for more than one Service at a time.
	framework.ConformanceIt("[nftable-lb-svc-coexist] services of one gateway keep their own identities and backends", func() {
		f.SkipVersionPriorTo(1, 17, "nftable LoadBalancer service on vpc nat gateway (--enable-gw-nftable-lb-svc) was introduced in v1.17")

		randomSuffix := framework.RandomSuffix()
		sharedEipName := "nftlbx-eip-a-" + randomSuffix
		otherEipName := "nftlbx-eip-b-" + randomSuffix
		svcAName := "nftlbx-a-" + randomSuffix
		svcBName := "nftlbx-b-" + randomSuffix
		svcCName := "nftlbx-c-" + randomSuffix

		overlaySubnetV4Cidr := "10.0.17.0/24"
		overlaySubnetV4Gw := "10.0.17.1"
		lanIP := "10.0.17.254"
		setupVpcNatGwTestEnvironment(
			f, dockerExtNet1Network, attachNetClient,
			subnetClient, vpcClient, vpcNatGwClient,
			vpcName, overlaySubnetName, vpcNatGwName, "",
			overlaySubnetV4Cidr, overlaySubnetV4Gw, lanIP,
			dockerExtNet1Name, networkAttachDefName, net1NicName,
			externalSubnetProvider,
			true, // skipNADSetup: shared NAD created in BeforeAll
			nil,  // no custom annotations
			"",   // gwNamespace: use default (PodNamespace)
			0,
		)

		ginkgo.By("Creating two iptables eips on the same gateway")
		eipIP := make(map[string]string, 2)
		for _, name := range []string{sharedEipName, otherEipName} {
			_ = iptablesEIPClient.CreateSync(framework.MakeIptablesEIP(name, "", "", "", vpcNatGwName, "", ""))
			ginkgo.DeferCleanup(func() {
				ginkgo.By("Cleaning up coexist eip " + name)
				iptablesEIPClient.DeleteSync(name)
			})
			eip := iptablesEIPClient.Get(name)
			framework.ExpectNotEmpty(eip.Status.IP, "coexist test eip should have an IPv4 address")
			eipIP[name] = eip.Status.IP
		}

		ginkgo.By("Creating one backend server pod per service")
		serverArgs := []string{"netexec", "--http-port", "8080"}
		podAnnotations := map[string]string{util.LogicalSwitchAnnotation: overlaySubnetName}
		backendIP := make(map[string]string, 3)
		labelsOf := make(map[string]map[string]string, 3)
		for _, svcName := range []string{svcAName, svcBName, svcCName} {
			srvName, appLabel := svcName+"-srv", svcName+"-app"
			labelsOf[svcName] = map[string]string{"app": appLabel}
			_ = podClient.CreateSync(framework.MakePod(f.Namespace.Name, srvName, labelsOf[svcName], podAnnotations, framework.AgnhostImage, nil, serverArgs))
			ginkgo.DeferCleanup(func() {
				ginkgo.By("Cleaning up server pod " + srvName)
				podClient.DeleteSync(srvName)
			})
			backendIP[svcName] = podClient.GetPod(srvName).Annotations[util.IPAddressAnnotation]
			framework.ExpectNotEmpty(backendIP[svcName], "server pod of "+svcName+" should have an IP assigned")
		}

		serviceClient := f.ServiceClient()
		makePort := func(port int32) []corev1.ServicePort {
			return []corev1.ServicePort{{
				Name: "http", Protocol: corev1.ProtocolTCP, Port: port, TargetPort: intstr.FromInt32(8080),
			}}
		}
		// svcA and svcB share one EIP on different ports; svcC uses the other EIP on svcA's port.
		type coexistSvc struct {
			name string
			eip  string
			port int32
		}
		services := []coexistSvc{
			{svcAName, sharedEipName, 80},
			{svcBName, sharedEipName, 81},
			{svcCName, otherEipName, 80},
		}
		clusterIP := make(map[string]string, len(services))
		for _, svc := range services {
			ginkgo.By("Creating LoadBalancer service " + svc.name)
			_ = serviceClient.Create(framework.MakeService(svc.name, corev1.ServiceTypeLoadBalancer,
				map[string]string{util.EipAnnotation: svc.eip, util.VpcNatGatewayAnnotation: vpcNatGwName},
				labelsOf[svc.name], makePort(svc.port), corev1.ServiceAffinityNone))
			ginkgo.DeferCleanup(func() {
				ginkgo.By("Cleaning up coexist service " + svc.name)
				serviceClient.DeleteSync(svc.name)
			})
			clusterIP[svc.name] = serviceClient.Get(svc.name).Spec.ClusterIP
			framework.ExpectNotEmpty(clusterIP[svc.name], "service "+svc.name+" should have a ClusterIP")
		}

		vpcNatGwPodName := util.GenNatGwPodName(vpcNatGwName)
		// A one-backend map only matches when the identity holds exactly that backend: the helper
		// also checks "numgen random mod 1", so a map polluted with a peer's backend fails here.
		ownBackend := func(svcName string) []string { return []string{backendIP[svcName] + " . 8080"} }

		ginkgo.By("Verifying every service programs its own identity with only its own backend")
		for _, svc := range services {
			gomega.Eventually(func() bool {
				return nftDnatMapRuleExists(vpcNatGwPodName, eipIP[svc.eip], strconv.Itoa(int(svc.port)), "tcp", ownBackend(svc.name))
			}, 90*time.Second, 2*time.Second).Should(gomega.BeTrue(),
				"service %s should own eip identity %s:%d with its own backend", svc.name, eipIP[svc.eip], svc.port)
			gomega.Eventually(func() bool {
				return nftDnatMapRuleExists(vpcNatGwPodName, clusterIP[svc.name], strconv.Itoa(int(svc.port)), "tcp", ownBackend(svc.name))
			}, 90*time.Second, 2*time.Second).Should(gomega.BeTrue(),
				"service %s should own its ClusterIP identity with its own backend", svc.name)
			gomega.Eventually(func() bool {
				return natGwLoAddrExists(vpcNatGwPodName, clusterIP[svc.name])
			}, 60*time.Second, 2*time.Second).Should(gomega.BeTrue(),
				"the gateway should hold the ClusterIP of %s on lo", svc.name)
			gomega.Eventually(func() string {
				ingress := serviceClient.Get(svc.name).Status.LoadBalancer.Ingress
				if len(ingress) == 0 {
					return ""
				}
				return ingress[0].IP
			}, 60*time.Second, 2*time.Second).Should(gomega.Equal(eipIP[svc.eip]),
				"service %s should publish its own eip as the ingress IP", svc.name)
			gomega.Expect(natGwVipPolicyRouteExists(vpcName, clusterIP[svc.name], lanIP)).To(gomega.BeTrue(),
				"the ClusterIP of %s should be routed to the gateway", svc.name)
		}

		// A port change moves svcA to another identity on the EIP it shares with svcB: the old
		// identity has to go, and the peer's identity on the same EIP must survive the teardown.
		ginkgo.By("Moving " + svcAName + " to another port of the shared eip")
		curSvc := serviceClient.Get(svcAName)
		modifiedSvc := curSvc.DeepCopy()
		modifiedSvc.Spec.Ports = makePort(82)
		_ = serviceClient.Patch(curSvc, modifiedSvc)

		gomega.Eventually(func() bool {
			return nftDnatMapRuleExists(vpcNatGwPodName, eipIP[sharedEipName], "82", "tcp", ownBackend(svcAName))
		}, 90*time.Second, 2*time.Second).Should(gomega.BeTrue(), "the new identity of the changed service should be programmed")
		gomega.Eventually(func() bool {
			return nftDnatMapIdentityAbsent(vpcNatGwPodName, eipIP[sharedEipName], "80", "tcp")
		}, 90*time.Second, 2*time.Second).Should(gomega.BeTrue(), "the old identity of the changed service should be released")
		gomega.Consistently(func() bool {
			return nftDnatMapRuleExists(vpcNatGwPodName, eipIP[sharedEipName], "81", "tcp", ownBackend(svcBName)) &&
				nftDnatMapRuleExists(vpcNatGwPodName, eipIP[otherEipName], "80", "tcp", ownBackend(svcCName)) &&
				natGwLoAddrExists(vpcNatGwPodName, clusterIP[svcBName]) &&
				natGwLoAddrExists(vpcNatGwPodName, clusterIP[svcCName])
		}, 15*time.Second, 3*time.Second).Should(gomega.BeTrue(),
			"a port change of one service must not disturb its peers, not even the one sharing its eip")

		ginkgo.By("Deleting " + svcAName + " and verifying only its own state is released")
		serviceClient.DeleteSync(svcAName)
		gomega.Eventually(func() bool {
			return nftDnatMapIdentityAbsent(vpcNatGwPodName, eipIP[sharedEipName], "82", "tcp") &&
				nftDnatMapIdentityAbsent(vpcNatGwPodName, clusterIP[svcAName], "82", "tcp") &&
				!natGwLoAddrExists(vpcNatGwPodName, clusterIP[svcAName]) &&
				!natGwVipPolicyRouteExists(vpcName, clusterIP[svcAName], lanIP)
		}, 90*time.Second, 2*time.Second).Should(gomega.BeTrue(),
			"the deleted service should release its identity, its lo address and its VIP route")
		gomega.Consistently(func() bool {
			return nftDnatMapRuleExists(vpcNatGwPodName, eipIP[sharedEipName], "81", "tcp", ownBackend(svcBName)) &&
				nftDnatMapRuleExists(vpcNatGwPodName, eipIP[otherEipName], "80", "tcp", ownBackend(svcCName)) &&
				natGwVipPolicyRouteExists(vpcName, eipIP[sharedEipName], lanIP) &&
				natGwVipPolicyRouteExists(vpcName, clusterIP[svcBName], lanIP) &&
				natGwVipPolicyRouteExists(vpcName, clusterIP[svcCName], lanIP)
		}, 15*time.Second, 3*time.Second).Should(gomega.BeTrue(),
			"deleting one service must leave its peers programmed, including the route of the eip it shared")
	})

	// The gateway is the referenced side of the binding: when it goes away, the Service that
	// pointed at it must release everything it holds, otherwise it keeps a published ingress IP, a
	// finalizer and accounting records that hold its EIP in use, with no event left to wake it.
	framework.ConformanceIt("[nftable-lb-svc-gw-gone] deleting the gateway releases the services bound to it", func() {
		f.SkipVersionPriorTo(1, 17, "nftable LoadBalancer service on vpc nat gateway (--enable-gw-nftable-lb-svc) was introduced in v1.17")

		randomSuffix := framework.RandomSuffix()
		lbEipName := "nftlbg-eip-" + randomSuffix
		lbSvcName := "nftlbg-svc-" + randomSuffix
		srvName := "nftlbg-srv-" + randomSuffix
		appLabel := "nftlbg-app-" + randomSuffix

		overlaySubnetV4Cidr := "10.0.18.0/24"
		overlaySubnetV4Gw := "10.0.18.1"
		lanIP := "10.0.18.254"
		setupVpcNatGwTestEnvironment(
			f, dockerExtNet1Network, attachNetClient,
			subnetClient, vpcClient, vpcNatGwClient,
			vpcName, overlaySubnetName, vpcNatGwName, "",
			overlaySubnetV4Cidr, overlaySubnetV4Gw, lanIP,
			dockerExtNet1Name, networkAttachDefName, net1NicName,
			externalSubnetProvider,
			true, // skipNADSetup: shared NAD created in BeforeAll
			nil,  // no custom annotations
			"",   // gwNamespace: use default (PodNamespace)
			0,
		)

		ginkgo.By("Creating iptables eip for the gateway deletion test")
		lbEip := framework.MakeIptablesEIP(lbEipName, "", "", "", vpcNatGwName, "", "")
		_ = iptablesEIPClient.CreateSync(lbEip)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up gateway deletion eip " + lbEipName)
			iptablesEIPClient.DeleteSync(lbEipName)
		})
		lbEip = iptablesEIPClient.Get(lbEipName)
		framework.ExpectNotEmpty(lbEip.Status.IP, "the test eip should have an IPv4 address")

		ginkgo.By("Creating a backend server pod in the overlay subnet")
		podLabels := map[string]string{"app": appLabel}
		srv := framework.MakePod(f.Namespace.Name, srvName, podLabels,
			map[string]string{util.LogicalSwitchAnnotation: overlaySubnetName},
			framework.AgnhostImage, nil, []string{"netexec", "--http-port", "8080"})
		_ = podClient.CreateSync(srv)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up server pod " + srvName)
			podClient.DeleteSync(srvName)
		})

		ginkgo.By("Creating a LoadBalancer service bound to the gateway")
		serviceClient := f.ServiceClient()
		ports := []corev1.ServicePort{{
			Name: "http", Protocol: corev1.ProtocolTCP, Port: 80, TargetPort: intstr.FromInt32(8080),
		}}
		svc := framework.MakeService(lbSvcName, corev1.ServiceTypeLoadBalancer,
			map[string]string{util.EipAnnotation: lbEipName, util.VpcNatGatewayAnnotation: vpcNatGwName},
			podLabels, ports, corev1.ServiceAffinityNone)
		_ = serviceClient.Create(svc)
		ginkgo.DeferCleanup(func() {
			// Wait for the Service to be gone, not just requested: its records hold the eip in
			// use, and the eip cleanup registered before this one runs right after it.
			ginkgo.By("Cleaning up service " + lbSvcName)
			serviceClient.DeleteSync(lbSvcName)
		})

		lbRuleSelector := fmt.Sprintf("%s=%s,%s=%s", util.NftableLbSvcNsLabel, f.Namespace.Name, util.NftableLbSvcNameLabel, lbSvcName)
		ownedRules := func() int {
			rules, err := f.KubeOVNClientSet.KubeovnV1().IptablesDnatRules().List(context.Background(), metav1.ListOptions{LabelSelector: lbRuleSelector})
			if err != nil {
				framework.Logf("failed to list nftable lb dnat rules: %v", err)
				return -1
			}
			return len(rules.Items)
		}

		ginkgo.By("Waiting for the service to be programmed")
		gomega.Eventually(ownedRules, 90*time.Second, 2*time.Second).Should(gomega.Equal(1),
			"the service should own one accounting record per ready backend")
		gomega.Eventually(func() string {
			ingress := serviceClient.Get(lbSvcName).Status.LoadBalancer.Ingress
			if len(ingress) == 0 {
				return ""
			}
			return ingress[0].IP
		}, 60*time.Second, 2*time.Second).Should(gomega.Equal(lbEip.Status.IP))
		gomega.Expect(serviceClient.Get(lbSvcName).Finalizers).To(gomega.ContainElement(util.KubeOVNControllerFinalizer),
			"a programmed service is claimed by the controller finalizer")

		// The webhook refuses to orphan a Service: it rejects deleting a gateway that still has
		// EIPs or ClusterIP records on it, and rejects deleting an EIP a record still uses. Where
		// it is installed this state is therefore unreachable, which is the intended protection;
		// where it is not, the Service has to converge on its own.
		ginkgo.By("Deleting the gateway the service is bound to")
		err := vpcNatGwClient.VpcNatGatewayInterface.Delete(context.Background(), vpcNatGwName, metav1.DeleteOptions{})
		if err != nil {
			framework.ExpectContainSubstring(err.Error(), "cannot be deleted",
				"the only acceptable rejection is the webhook protecting the bound service")
			framework.Logf("the webhook rejected the deletion, the service cannot be orphaned: %v", err)
			return
		}
		ginkgo.By("Deleting the eip of the gone gateway")
		iptablesEIPClient.Delete(lbEipName)

		ginkgo.By("Verifying the service releases its records, its ingress ip and its finalizer")
		gomega.Eventually(ownedRules, 120*time.Second, 2*time.Second).Should(gomega.Equal(0),
			"the records of a gone gateway must be deleted, they hold the eip in use")
		gomega.Eventually(func() int {
			return len(serviceClient.Get(lbSvcName).Status.LoadBalancer.Ingress)
		}, 120*time.Second, 2*time.Second).Should(gomega.Equal(0),
			"the ingress ip of a gone gateway must not stay published")
		gomega.Eventually(func() []string {
			return serviceClient.Get(lbSvcName).Finalizers
		}, 120*time.Second, 2*time.Second).ShouldNot(gomega.ContainElement(util.KubeOVNControllerFinalizer),
			"the service must be released so it can be deleted")

		ginkgo.By("Verifying the gateway and its eip are gone")
		gomega.Expect(vpcNatGwClient.WaitToDisappear(vpcNatGwName, 2*time.Second, 120*time.Second)).To(gomega.Succeed())
		gomega.Expect(iptablesEIPClient.WaitToDisappear(lbEipName, 2*time.Second, 120*time.Second)).To(gomega.Succeed())
	})

	framework.ConformanceIt("[nftable-lb-svc-ledger] a record deletion request cannot empty the accounting ledger", func() {
		f.SkipVersionPriorTo(1, 17, "nftable LoadBalancer service on vpc nat gateway (--enable-gw-nftable-lb-svc) was introduced in v1.17")

		randomSuffix := framework.RandomSuffix()
		lbEipName := "nftlbgl-eip-" + randomSuffix
		lbSvcName := "nftlbgl-svc-" + randomSuffix
		srvName := "nftlbgl-srv-" + randomSuffix
		appLabel := "nftlbgl-app-" + randomSuffix
		const backendPort = "8080"

		overlaySubnetV4Cidr := "10.0.15.0/24"
		overlaySubnetV4Gw := "10.0.15.1"
		lanIP := "10.0.15.254"
		setupVpcNatGwTestEnvironment(
			f, dockerExtNet1Network, attachNetClient,
			subnetClient, vpcClient, vpcNatGwClient,
			vpcName, overlaySubnetName, vpcNatGwName, "",
			overlaySubnetV4Cidr, overlaySubnetV4Gw, lanIP,
			dockerExtNet1Name, networkAttachDefName, net1NicName,
			externalSubnetProvider,
			true, // skipNADSetup: shared NAD created in BeforeAll
			nil,  // no custom annotations
			"",   // gwNamespace: use default (PodNamespace)
			0,
		)
		vpcNatGwPodName := util.GenNatGwPodName(vpcNatGwName)

		ginkgo.By("Creating an eip and a backend server pod for the ledger test")
		lbEip := framework.MakeIptablesEIP(lbEipName, "", "", "", vpcNatGwName, "", "")
		_ = iptablesEIPClient.CreateSync(lbEip)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up ledger-test eip " + lbEipName)
			iptablesEIPClient.DeleteSync(lbEipName)
		})
		lbEip = iptablesEIPClient.Get(lbEipName)
		framework.ExpectNotEmpty(lbEip.Status.IP, "ledger test eip should have an IPv4 address")

		podLabels := map[string]string{"app": appLabel}
		podAnnotations := map[string]string{util.LogicalSwitchAnnotation: overlaySubnetName}
		srv := framework.MakePod(f.Namespace.Name, srvName, podLabels, podAnnotations, framework.AgnhostImage, nil, []string{"netexec", "--http-port", backendPort})
		_ = podClient.CreateSync(srv)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up server pod " + srvName)
			podClient.DeleteSync(srvName)
		})
		srvIP := podClient.GetPod(srvName).Annotations[util.IPAddressAnnotation]
		framework.ExpectNotEmpty(srvIP, "server pod should have an IP assigned")

		ginkgo.By("Creating a LoadBalancer service and waiting for its data plane")
		serviceClient := f.ServiceClient()
		ports := []corev1.ServicePort{{
			Name:       "http",
			Protocol:   corev1.ProtocolTCP,
			Port:       80,
			TargetPort: intstr.FromInt32(8080),
		}}
		svc := framework.MakeService(lbSvcName, corev1.ServiceTypeLoadBalancer,
			map[string]string{util.EipAnnotation: lbEipName, util.VpcNatGatewayAnnotation: vpcNatGwName}, podLabels, ports, corev1.ServiceAffinityNone)
		_ = serviceClient.Create(svc)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up ledger-test service " + lbSvcName)
			serviceClient.DeleteSync(lbSvcName)
		})
		clusterIP := serviceClient.Get(lbSvcName).Spec.ClusterIP
		framework.ExpectNotEmpty(clusterIP, "the service should have a ClusterIP")

		gomega.Eventually(func() bool {
			return nftDnatMapRuleExists(vpcNatGwPodName, lbEip.Status.IP, "80", "tcp", []string{srvIP + " . " + backendPort})
		}, 60*time.Second, 2*time.Second).Should(gomega.BeTrue(),
			"the EIP identity should be programmed before the ledger is tampered with")
		gomega.Eventually(func() bool {
			return nftDnatMapRuleExists(vpcNatGwPodName, clusterIP, "80", "tcp", []string{srvIP + " . " + backendPort})
		}, 60*time.Second, 2*time.Second).Should(gomega.BeTrue(),
			"the ClusterIP identity should be programmed before the ledger is tampered with")

		lbRuleSelector := fmt.Sprintf("%s=%s,%s=%s", util.NftableLbSvcNsLabel, f.Namespace.Name, util.NftableLbSvcNameLabel, lbSvcName)
		listRecords := func() []apiv1.IptablesDnatRule {
			rules, err := f.KubeOVNClientSet.KubeovnV1().IptablesDnatRules().List(context.Background(), metav1.ListOptions{LabelSelector: lbRuleSelector})
			framework.ExpectNoError(err)
			return rules.Items
		}

		ginkgo.By("Waiting for the ledger, which is written after the data plane")
		gomega.Eventually(func() int { return len(listRecords()) }, 60*time.Second, 2*time.Second).ShouldNot(gomega.BeZero(),
			"the service should have accounting records")

		ginkgo.By("Requesting deletion of every accounting record: the finalizer must hold the ledger")
		records := listRecords()
		for _, rule := range records {
			framework.ExpectNoError(f.KubeOVNClientSet.KubeovnV1().IptablesDnatRules().Delete(context.Background(), rule.Name, metav1.DeleteOptions{}),
				"failed to delete accounting record %s", rule.Name)
		}
		gomega.Consistently(func() bool {
			held := listRecords()
			if len(held) == 0 {
				return false
			}
			for _, rule := range held {
				if rule.DeletionTimestamp.IsZero() || !slices.Contains(rule.Finalizers, util.NftableLbSvcRecordFinalizer) {
					return false
				}
			}
			return true
		}, 15*time.Second, 3*time.Second).Should(gomega.BeTrue(),
			"a deletion request must leave the record terminating under the controller finalizer instead of emptying the ledger")

		ginkgo.By("Changing the service port 80 to 81: the surviving ledger still reclaims the old port")
		curSvc := serviceClient.Get(lbSvcName)
		modifiedSvc := curSvc.DeepCopy()
		modifiedSvc.Spec.Ports = []corev1.ServicePort{{
			Name:       "http",
			Protocol:   corev1.ProtocolTCP,
			Port:       81,
			TargetPort: intstr.FromInt32(8080),
		}}
		_ = serviceClient.Patch(curSvc, modifiedSvc)

		gomega.Eventually(func() bool {
			return nftDnatMapIdentityAbsent(vpcNatGwPodName, lbEip.Status.IP, "80", "tcp")
		}, 90*time.Second, 2*time.Second).Should(gomega.BeTrue(),
			"the old EIP port identity must be reclaimed even though its record was marked for deletion")
		gomega.Eventually(func() bool {
			return nftDnatMapIdentityAbsent(vpcNatGwPodName, clusterIP, "80", "tcp")
		}, 90*time.Second, 2*time.Second).Should(gomega.BeTrue(),
			"the old ClusterIP port identity must be reclaimed")
		gomega.Eventually(func() bool {
			return nftDnatMapRuleExists(vpcNatGwPodName, lbEip.Status.IP, "81", "tcp", []string{srvIP + " . " + backendPort})
		}, 90*time.Second, 2*time.Second).Should(gomega.BeTrue(),
			"the new port must be programmed")
		gomega.Eventually(func() bool {
			for _, rule := range listRecords() {
				if rule.Spec.ExternalPort == "80" {
					return false
				}
			}
			return len(listRecords()) > 0
		}, 60*time.Second, 2*time.Second).Should(gomega.BeTrue(),
			"the stale port records must be released once the identity is no longer desired")

		ginkgo.By("Deleting the service reclaims the whole data plane")
		serviceClient.DeleteSync(lbSvcName)
		gomega.Eventually(func() bool {
			return nftDnatMapIdentityAbsent(vpcNatGwPodName, lbEip.Status.IP, "81", "tcp")
		}, 90*time.Second, 2*time.Second).Should(gomega.BeTrue())
		gomega.Eventually(func() bool {
			return nftDnatMapIdentityAbsent(vpcNatGwPodName, clusterIP, "81", "tcp")
		}, 90*time.Second, 2*time.Second).Should(gomega.BeTrue())
		gomega.Eventually(func() bool {
			return natGwVipPolicyRouteExists(vpcName, lbEip.Status.IP, lanIP)
		}, 60*time.Second, 2*time.Second).Should(gomega.BeFalse())
		gomega.Eventually(listRecords, 60*time.Second, 2*time.Second).Should(gomega.BeEmpty(),
			"the ledger must be released together with the service")
	})

	framework.ConformanceIt("[nftable-lb-svc-ledger-eip] a protected ledger keeps the EIP in use until the service releases it", func() {
		f.SkipVersionPriorTo(1, 17, "nftable LoadBalancer service on vpc nat gateway (--enable-gw-nftable-lb-svc) was introduced in v1.17")

		randomSuffix := framework.RandomSuffix()
		lbEipName := "nftlbgl2-eip-" + randomSuffix
		lbSvcName := "nftlbgl2-svc-" + randomSuffix
		srvName := "nftlbgl2-srv-" + randomSuffix
		appLabel := "nftlbgl2-app-" + randomSuffix
		const backendPort = "8080"

		overlaySubnetV4Cidr := "10.0.16.0/24"
		overlaySubnetV4Gw := "10.0.16.1"
		lanIP := "10.0.16.254"
		setupVpcNatGwTestEnvironment(
			f, dockerExtNet1Network, attachNetClient,
			subnetClient, vpcClient, vpcNatGwClient,
			vpcName, overlaySubnetName, vpcNatGwName, "",
			overlaySubnetV4Cidr, overlaySubnetV4Gw, lanIP,
			dockerExtNet1Name, networkAttachDefName, net1NicName,
			externalSubnetProvider,
			true, // skipNADSetup: shared NAD created in BeforeAll
			nil,  // no custom annotations
			"",   // gwNamespace: use default (PodNamespace)
			0,
		)
		vpcNatGwPodName := util.GenNatGwPodName(vpcNatGwName)

		ginkgo.By("Creating an eip and a backend server pod for the ledger-eip test")
		lbEip := framework.MakeIptablesEIP(lbEipName, "", "", "", vpcNatGwName, "", "")
		_ = iptablesEIPClient.CreateSync(lbEip)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up ledger-eip eip " + lbEipName)
			_ = f.KubeOVNClientSet.KubeovnV1().IptablesEIPs().Delete(context.Background(), lbEipName, metav1.DeleteOptions{})
		})
		lbEip = iptablesEIPClient.Get(lbEipName)
		framework.ExpectNotEmpty(lbEip.Status.IP, "ledger-eip test eip should have an IPv4 address")

		podLabels := map[string]string{"app": appLabel}
		podAnnotations := map[string]string{util.LogicalSwitchAnnotation: overlaySubnetName}
		srv := framework.MakePod(f.Namespace.Name, srvName, podLabels, podAnnotations, framework.AgnhostImage, nil, []string{"netexec", "--http-port", backendPort})
		_ = podClient.CreateSync(srv)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up server pod " + srvName)
			podClient.DeleteSync(srvName)
		})
		srvIP := podClient.GetPod(srvName).Annotations[util.IPAddressAnnotation]
		framework.ExpectNotEmpty(srvIP, "server pod should have an IP assigned")

		ginkgo.By("Creating a LoadBalancer service and waiting for its EIP identity")
		serviceClient := f.ServiceClient()
		ports := []corev1.ServicePort{{
			Name:       "http",
			Protocol:   corev1.ProtocolTCP,
			Port:       80,
			TargetPort: intstr.FromInt32(8080),
		}}
		svc := framework.MakeService(lbSvcName, corev1.ServiceTypeLoadBalancer,
			map[string]string{util.EipAnnotation: lbEipName, util.VpcNatGatewayAnnotation: vpcNatGwName}, podLabels, ports, corev1.ServiceAffinityNone)
		_ = serviceClient.Create(svc)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up ledger-eip service " + lbSvcName)
			serviceClient.DeleteSync(lbSvcName)
		})
		gomega.Eventually(func() bool {
			return nftDnatMapRuleExists(vpcNatGwPodName, lbEip.Status.IP, "80", "tcp", []string{srvIP + " . " + backendPort})
		}, 60*time.Second, 2*time.Second).Should(gomega.BeTrue(),
			"the EIP identity should be programmed before the ledger is tampered with")

		lbRuleSelector := fmt.Sprintf("%s=%s,%s=%s", util.NftableLbSvcNsLabel, f.Namespace.Name, util.NftableLbSvcNameLabel, lbSvcName)
		listRecords := func() []apiv1.IptablesDnatRule {
			rules, err := f.KubeOVNClientSet.KubeovnV1().IptablesDnatRules().List(context.Background(), metav1.ListOptions{LabelSelector: lbRuleSelector})
			framework.ExpectNoError(err)
			return rules.Items
		}

		ginkgo.By("Waiting for the ledger, which is written after the data plane")
		gomega.Eventually(func() int { return len(listRecords()) }, 60*time.Second, 2*time.Second).ShouldNot(gomega.BeZero(),
			"the service should have accounting records")

		ginkgo.By("Requesting deletion of every accounting record: the finalizer must hold the ledger")
		for _, rule := range listRecords() {
			framework.ExpectNoError(f.KubeOVNClientSet.KubeovnV1().IptablesDnatRules().Delete(context.Background(), rule.Name, metav1.DeleteOptions{}))
		}
		gomega.Consistently(func() int { return len(listRecords()) }, 10*time.Second, 2*time.Second).ShouldNot(gomega.BeZero(),
			"the protected ledger must survive a deletion request")

		// Two ways the ledger keeps the EIP: the webhook refuses the request outright, and the
		// controller holds the finalizer. Which one applies depends on whether the webhook is
		// installed, so the request is allowed to be rejected here and is repeated at the end.
		ginkgo.By("Requesting deletion of the EIP: it must stay in use while the ledger references it")
		eipDeleteErr := f.KubeOVNClientSet.KubeovnV1().IptablesEIPs().Delete(context.Background(), lbEipName, metav1.DeleteOptions{})
		if eipDeleteErr != nil {
			framework.ExpectContainSubstring(eipDeleteErr.Error(), "still in use",
				"the only acceptable rejection is the webhook protecting the ledger")
		}
		gomega.Consistently(func() bool {
			_, err := f.KubeOVNClientSet.KubeovnV1().IptablesEIPs().Get(context.Background(), lbEipName, metav1.GetOptions{})
			return err == nil
		}, 10*time.Second, 2*time.Second).Should(gomega.BeTrue(),
			"the EIP must stay while the protected ledger references it")
		gomega.Expect(nftDnatMapRuleExists(vpcNatGwPodName, lbEip.Status.IP, "80", "tcp", []string{srvIP + " . " + backendPort})).To(gomega.BeTrue(),
			"the EIP identity must stay programmed while the ledger is protected")

		ginkgo.By("Deleting the service releases the ledger and the EIP identity")
		serviceClient.DeleteSync(lbSvcName)

		gomega.Eventually(func() bool {
			return nftDnatMapIdentityAbsent(vpcNatGwPodName, lbEip.Status.IP, "80", "tcp")
		}, 90*time.Second, 2*time.Second).Should(gomega.BeTrue(),
			"deleting the service must delete the EIP nft map")
		gomega.Eventually(func() bool {
			return vipHairpinRuleExists(vpcNatGwPodName, lbEip.Status.IP, "80", "tcp", lanIP)
		}, 90*time.Second, 2*time.Second).Should(gomega.BeFalse(),
			"deleting the service must delete the EIP hairpin rule")
		gomega.Eventually(func() bool {
			return natGwVipPolicyRouteExists(vpcName, lbEip.Status.IP, lanIP)
		}, 90*time.Second, 2*time.Second).Should(gomega.BeFalse(),
			"deleting the service must delete the EIP VIP route")
		gomega.Eventually(listRecords, 90*time.Second, 2*time.Second).Should(gomega.BeEmpty(),
			"deleting the service must release the protected records")

		ginkgo.By("The EIP is released once the service released the ledger")
		if eipDeleteErr != nil {
			// Admission refused the request while the ledger held the EIP; it is accepted now.
			gomega.Eventually(func() error {
				return f.KubeOVNClientSet.KubeovnV1().IptablesEIPs().Delete(context.Background(), lbEipName, metav1.DeleteOptions{})
			}, 90*time.Second, 2*time.Second).Should(gomega.Succeed())
		}
		// The request the EIP already has has to complete on its own: it converges from its own
		// state and does not depend on the request being repeated.
		gomega.Eventually(func() bool {
			_, err := f.KubeOVNClientSet.KubeovnV1().IptablesEIPs().Get(context.Background(), lbEipName, metav1.GetOptions{})
			return k8serrors.IsNotFound(err)
		}, 90*time.Second, 2*time.Second).Should(gomega.BeTrue())
	})

	framework.ConformanceIt("[nftable-lb-svc-affinity] LoadBalancer service with ClientIP session affinity programs per-backend affinity sets", func() {
		f.SkipVersionPriorTo(1, 17, "nftable LoadBalancer service on vpc nat gateway (--enable-gw-nftable-lb-svc) was introduced in v1.17")

		randomSuffix := framework.RandomSuffix()
		lbEipName := "nftlba-eip-" + randomSuffix
		lbSvcName := "nftlba-svc-" + randomSuffix
		srv1Name := "nftlba-srv1-" + randomSuffix
		srv2Name := "nftlba-srv2-" + randomSuffix
		clientName := "nftlba-client-" + randomSuffix
		appLabel := "nftlba-app-" + randomSuffix

		overlaySubnetV4Cidr := "10.0.9.0/24"
		overlaySubnetV4Gw := "10.0.9.1"
		lanIP := "10.0.9.254"
		natgwQoS := ""
		setupVpcNatGwTestEnvironment(
			f, dockerExtNet1Network, attachNetClient,
			subnetClient, vpcClient, vpcNatGwClient,
			vpcName, overlaySubnetName, vpcNatGwName, natgwQoS,
			overlaySubnetV4Cidr, overlaySubnetV4Gw, lanIP,
			dockerExtNet1Name, networkAttachDefName, net1NicName,
			externalSubnetProvider,
			true, // skipNADSetup: shared NAD created in BeforeAll
			nil,  // no custom annotations
			"",   // gwNamespace: use default (PodNamespace)
			0,
		)

		ginkgo.By("Creating iptables eip for the affinity test")
		lbEip := framework.MakeIptablesEIP(lbEipName, "", "", "", vpcNatGwName, "", "")
		_ = iptablesEIPClient.CreateSync(lbEip)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up affinity eip " + lbEipName)
			iptablesEIPClient.DeleteSync(lbEipName)
		})
		lbEip = iptablesEIPClient.Get(lbEipName)
		framework.ExpectNotEmpty(lbEip.Status.IP, "affinity test eip should have an IPv4 address")

		ginkgo.By("Creating two backend server pods in the overlay subnet")
		serverArgs := []string{"netexec", "--http-port", "8080"}
		podLabels := map[string]string{"app": appLabel}
		podAnnotations := map[string]string{util.LogicalSwitchAnnotation: overlaySubnetName}
		srv1 := framework.MakePod(f.Namespace.Name, srv1Name, podLabels, podAnnotations, framework.AgnhostImage, nil, serverArgs)
		_ = podClient.CreateSync(srv1)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up server pod " + srv1Name)
			podClient.DeleteSync(srv1Name)
		})
		srv2 := framework.MakePod(f.Namespace.Name, srv2Name, podLabels, podAnnotations, framework.AgnhostImage, nil, serverArgs)
		_ = podClient.CreateSync(srv2)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up server pod " + srv2Name)
			podClient.DeleteSync(srv2Name)
		})
		srv1IP := podClient.GetPod(srv1Name).Annotations[util.IPAddressAnnotation]
		srv2IP := podClient.GetPod(srv2Name).Annotations[util.IPAddressAnnotation]
		framework.ExpectNotEmpty(srv1IP, "server pod 1 should have an IP assigned")
		framework.ExpectNotEmpty(srv2IP, "server pod 2 should have an IP assigned")

		ginkgo.By("Creating a client pod in the overlay subnet")
		clientPod := framework.MakePod(f.Namespace.Name, clientName, nil, podAnnotations, framework.AgnhostImage, nil, []string{"pause"})
		_ = podClient.CreateSync(clientPod)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up client pod " + clientName)
			podClient.DeleteSync(clientName)
		})

		ginkgo.By("Creating a LoadBalancer service with ClientIP session affinity")
		serviceClient := f.ServiceClient()
		ports := []corev1.ServicePort{{
			Name:       "http",
			Protocol:   corev1.ProtocolTCP,
			Port:       80,
			TargetPort: intstr.FromInt32(8080),
		}}
		svc := framework.MakeService(lbSvcName, corev1.ServiceTypeLoadBalancer,
			map[string]string{util.EipAnnotation: lbEipName, util.VpcNatGatewayAnnotation: vpcNatGwName}, podLabels, ports, corev1.ServiceAffinityClientIP)
		affinityTimeout := int32(600)
		svc.Spec.SessionAffinityConfig = &corev1.SessionAffinityConfig{
			ClientIP: &corev1.ClientIPConfig{TimeoutSeconds: &affinityTimeout},
		}
		_ = serviceClient.Create(svc)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up affinity lb service " + lbSvcName)
			serviceClient.DeleteSync(lbSvcName)
		})

		vpcNatGwPodName := util.GenNatGwPodName(vpcNatGwName)
		lbRuleSelector := fmt.Sprintf("%s=%s,%s=%s", util.NftableLbSvcNsLabel, f.Namespace.Name, util.NftableLbSvcNameLabel, lbSvcName)

		ginkgo.By("Verifying the generated share DNAT rules carry ClientIP session affinity")
		gomega.Eventually(func() bool {
			rules, err := f.KubeOVNClientSet.KubeovnV1().IptablesDnatRules().List(context.Background(), metav1.ListOptions{LabelSelector: lbRuleSelector})
			if err != nil || len(rules.Items) != 2 {
				return false
			}
			for _, rule := range rules.Items {
				if rule.Spec.SessionAffinity != apiv1.DnatSessionAffinityClientIP || rule.Spec.SessionAffinityTimeoutSeconds != affinityTimeout {
					return false
				}
			}
			return true
		}, 60*time.Second, 2*time.Second).Should(gomega.BeTrue(),
			"generated rules should carry sessionAffinity=ClientIP with the configured timeout")

		ginkgo.By("Verifying the nft affinity structure exists in the NAT gateway pod")
		gomega.Eventually(func() bool {
			return nftDnatAffinityRuleExists(vpcNatGwPodName, lbEip.Status.IP, "80", "tcp",
				[]string{srv1IP + ":8080", srv2IP + ":8080"})
		}, 60*time.Second, 2*time.Second).Should(gomega.BeTrue(),
			"nft ruleset should contain per-backend affinity sets and a source-IP affinity lookup")

		ginkgo.By("Verifying real traffic from one client sticks to a single backend (ClientIP affinity)")
		gomega.Eventually(func() bool {
			// at least one backend must answer before we assert stickiness
			hits := curlBackendHostnames(f.Namespace.Name, clientName, lbEip.Status.IP, "80", 5)
			return len(hits) > 0
		}, 60*time.Second, 5*time.Second).Should(gomega.BeTrue(),
			"client should be able to reach a backend through the EIP")
		hits := curlBackendHostnames(f.Namespace.Name, clientName, lbEip.Status.IP, "80", 20)
		framework.Logf("ClientIP affinity backend hits: %v", hits)
		gomega.Expect(hits).To(gomega.HaveLen(1),
			"with ClientIP affinity, all requests from one client must land on the same backend")
	})

	framework.ConformanceIt("[nftable-lb-svc-dataplane] LoadBalancer service distributes real traffic across backends via the EIP", func() {
		f.SkipVersionPriorTo(1, 17, "nftable LoadBalancer service on vpc nat gateway (--enable-gw-nftable-lb-svc) was introduced in v1.17")

		randomSuffix := framework.RandomSuffix()
		lbEipName := "nftlbd-eip-" + randomSuffix
		lbSvcName := "nftlbd-svc-" + randomSuffix
		srv1Name := "nftlbd-srv1-" + randomSuffix
		srv2Name := "nftlbd-srv2-" + randomSuffix
		clientName := "nftlbd-client-" + randomSuffix
		appLabel := "nftlbd-app-" + randomSuffix
		const backendPort = "8080"

		overlaySubnetV4Cidr := "10.0.10.0/24"
		overlaySubnetV4Gw := "10.0.10.1"
		lanIP := "10.0.10.254"
		setupVpcNatGwTestEnvironment(
			f, dockerExtNet1Network, attachNetClient,
			subnetClient, vpcClient, vpcNatGwClient,
			vpcName, overlaySubnetName, vpcNatGwName, "",
			overlaySubnetV4Cidr, overlaySubnetV4Gw, lanIP,
			dockerExtNet1Name, networkAttachDefName, net1NicName,
			externalSubnetProvider,
			true, // skipNADSetup: shared NAD created in BeforeAll
			nil,  // no custom annotations
			"",   // gwNamespace: use default (PodNamespace)
			0,
		)
		vpcNatGwPodName := util.GenNatGwPodName(vpcNatGwName)

		ginkgo.By("Creating iptables eip for the data-plane test")
		lbEip := framework.MakeIptablesEIP(lbEipName, "", "", "", vpcNatGwName, "", "")
		_ = iptablesEIPClient.CreateSync(lbEip)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up data-plane eip " + lbEipName)
			iptablesEIPClient.DeleteSync(lbEipName)
		})
		lbEip = iptablesEIPClient.Get(lbEipName)
		framework.ExpectNotEmpty(lbEip.Status.IP, "data-plane test eip should have an IPv4 address")

		ginkgo.By("Creating two backend server pods and a client pod in the overlay subnet")
		serverArgs := []string{"netexec", "--http-port", backendPort}
		podLabels := map[string]string{"app": appLabel}
		podAnnotations := map[string]string{util.LogicalSwitchAnnotation: overlaySubnetName}
		srv1 := framework.MakePod(f.Namespace.Name, srv1Name, podLabels, podAnnotations, framework.AgnhostImage, nil, serverArgs)
		_ = podClient.CreateSync(srv1)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up server pod " + srv1Name)
			podClient.DeleteSync(srv1Name)
		})
		srv2 := framework.MakePod(f.Namespace.Name, srv2Name, podLabels, podAnnotations, framework.AgnhostImage, nil, serverArgs)
		_ = podClient.CreateSync(srv2)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up server pod " + srv2Name)
			podClient.DeleteSync(srv2Name)
		})
		clientPod := framework.MakePod(f.Namespace.Name, clientName, nil, podAnnotations, framework.AgnhostImage, nil, []string{"pause"})
		_ = podClient.CreateSync(clientPod)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up client pod " + clientName)
			podClient.DeleteSync(clientName)
		})
		srv1IP := podClient.GetPod(srv1Name).Annotations[util.IPAddressAnnotation]
		srv2IP := podClient.GetPod(srv2Name).Annotations[util.IPAddressAnnotation]
		framework.ExpectNotEmpty(srv1IP, "server pod 1 should have an IP assigned")
		framework.ExpectNotEmpty(srv2IP, "server pod 2 should have an IP assigned")

		ginkgo.By("Creating a LoadBalancer service referencing the eip")
		serviceClient := f.ServiceClient()
		ports := []corev1.ServicePort{{
			Name:       "http",
			Protocol:   corev1.ProtocolTCP,
			Port:       80,
			TargetPort: intstr.FromInt32(8080),
		}}
		svc := framework.MakeService(lbSvcName, corev1.ServiceTypeLoadBalancer,
			map[string]string{util.EipAnnotation: lbEipName, util.VpcNatGatewayAnnotation: vpcNatGwName}, podLabels, ports, corev1.ServiceAffinityNone)
		_ = serviceClient.Create(svc)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up data-plane lb service " + lbSvcName)
			serviceClient.DeleteSync(lbSvcName)
		})

		ginkgo.By("Waiting for the nft map to contain both backends")
		gomega.Eventually(func() bool {
			return nftDnatMapRuleExists(vpcNatGwPodName, lbEip.Status.IP, "80", "tcp",
				[]string{srv1IP + " . " + backendPort, srv2IP + " . " + backendPort})
		}, 60*time.Second, 2*time.Second).Should(gomega.BeTrue(),
			"nft map should contain both service backends")

		ginkgo.By("Verifying real traffic through the EIP reaches BOTH backends without a single failure")
		gomega.Eventually(func() bool {
			hits := curlBackendHostnames(f.Namespace.Name, clientName, lbEip.Status.IP, "80", 20)
			return hits[srv1Name] > 0 && hits[srv2Name] > 0 && backendHitCount(hits) == 20
		}, 90*time.Second, 5*time.Second).Should(gomega.BeTrue(),
			"20 consecutive requests to the LoadBalancer EIP should all succeed and reach both backends")
		// Once converged, one more burst without a retry (see the [nftable-lb-svc] spec).
		steadyHits := curlBackendHostnames(f.Namespace.Name, clientName, lbEip.Status.IP, "80", 20)
		gomega.Expect(backendHitCount(steadyHits)).To(gomega.Equal(20),
			"a second burst of 20 requests to the LoadBalancer EIP must not lose a single request (hits: %v)", steadyHits)
	})

	framework.ConformanceIt("[3] manage IptablesEIP lifecycle with finalizer and update subnet status", func() {
		f.SkipVersionPriorTo(1, 14, "This feature was introduced in v1.14")

		overlaySubnetV4Cidr := "10.0.3.0/24"
		overlaySubnetV4Gw := "10.0.3.1"
		lanIP := "10.0.3.254"
		natgwQoS := ""
		setupVpcNatGwTestEnvironment(
			f, dockerExtNet1Network, attachNetClient,
			subnetClient, vpcClient, vpcNatGwClient,
			vpcName, overlaySubnetName, vpcNatGwName, natgwQoS,
			overlaySubnetV4Cidr, overlaySubnetV4Gw, lanIP,
			dockerExtNet1Name, networkAttachDefName, net1NicName,
			externalSubnetProvider,
			true, // skipNADSetup: shared NAD created in BeforeAll
			nil,  // no custom annotations
			"",   // gwNamespace: use default (PodNamespace)
			0,
		)

		ginkgo.By("1. Get initial external subnet status")
		externalSubnetName := util.GetExternalNetwork(networkAttachDefName)
		initialSubnet := subnetClient.Get(externalSubnetName)
		initialV4AvailableIPs := initialSubnet.Status.V4AvailableIPs
		initialV4UsingIPs := initialSubnet.Status.V4UsingIPs
		initialV6AvailableIPs := initialSubnet.Status.V6AvailableIPs
		initialV6UsingIPs := initialSubnet.Status.V6UsingIPs
		initialV4AvailableIPRange := initialSubnet.Status.V4AvailableIPRange
		initialV4UsingIPRange := initialSubnet.Status.V4UsingIPRange
		initialV6AvailableIPRange := initialSubnet.Status.V6AvailableIPRange
		initialV6UsingIPRange := initialSubnet.Status.V6UsingIPRange

		ginkgo.By("2. Create IptablesEIP to trigger IP allocation")
		eipName := "test-eip-finalizer-" + framework.RandomSuffix()
		eip := framework.MakeIptablesEIP(eipName, "", "", "", vpcNatGwName, "", "")
		_ = iptablesEIPClient.CreateSync(eip)

		ginkgo.By("3. Wait for IptablesEIP CR to be ready")
		eipCR := waitForIptablesEIPReady(iptablesEIPClient, eipName, 60*time.Second)
		framework.ExpectNotNil(eipCR, "IptablesEIP CR should be created and ready")
		framework.ExpectNotEmpty(eipCR.Status.IP, "IptablesEIP should have IP assigned")

		ginkgo.By("4. Wait for IptablesEIP CR finalizer to be added")
		for range 60 {
			eipCR = iptablesEIPClient.Get(eipName)
			if eipCR != nil && len(eipCR.Finalizers) > 0 {
				break
			}
			time.Sleep(1 * time.Second)
		}
		framework.ExpectNotNil(eipCR, "IptablesEIP CR should exist")
		framework.ExpectContainElement(eipCR.Finalizers, util.KubeOVNControllerFinalizer,
			"IptablesEIP CR should have finalizer after creation")

		ginkgo.By("5. Wait for external subnet status to be updated after IptablesEIP creation")
		// The address counters are written by the controller after the EIP got its address, so the
		// update has to be waited for: sampling once after a fixed sleep makes this flaky.
		gomega.Eventually(func() bool {
			return subnetIPsChangedBy(initialSubnet, subnetClient.Get(externalSubnetName), -1)
		}, 60*time.Second, 2*time.Second).Should(gomega.BeTrue(),
			"the external subnet should account the address the IptablesEIP took")

		ginkgo.By("6. Verify external subnet status after IptablesEIP CR creation")
		afterCreateSubnet := subnetClient.Get(externalSubnetName)
		verifySubnetStatusAfterEIPOperation(subnetClient, externalSubnetName,
			afterCreateSubnet.Spec.Protocol, "IptablesEIP creation", eipCR.Status.IP)

		// Verify IP count and range changes
		switch afterCreateSubnet.Spec.Protocol {
		case apiv1.ProtocolIPv4:
			framework.ExpectTrue(initialV4AvailableIPs.SubInt(1).Equal(afterCreateSubnet.Status.V4AvailableIPs),
				"V4AvailableIPs should decrease by 1 after IptablesEIP creation")
			framework.ExpectTrue(initialV4UsingIPs.AddInt(1).Equal(afterCreateSubnet.Status.V4UsingIPs),
				"V4UsingIPs should increase by 1 after IptablesEIP creation")
			framework.ExpectNotEqual(initialV4AvailableIPRange, afterCreateSubnet.Status.V4AvailableIPRange,
				"V4AvailableIPRange should change after IptablesEIP creation")
			framework.ExpectNotEqual(initialV4UsingIPRange, afterCreateSubnet.Status.V4UsingIPRange,
				"V4UsingIPRange should change after IptablesEIP creation")
		case apiv1.ProtocolIPv6:
			framework.ExpectTrue(initialV6AvailableIPs.SubInt(1).Equal(afterCreateSubnet.Status.V6AvailableIPs),
				"V6AvailableIPs should decrease by 1 after IptablesEIP creation")
			framework.ExpectTrue(initialV6UsingIPs.AddInt(1).Equal(afterCreateSubnet.Status.V6UsingIPs),
				"V6UsingIPs should increase by 1 after IptablesEIP creation")
			framework.ExpectNotEqual(initialV6AvailableIPRange, afterCreateSubnet.Status.V6AvailableIPRange,
				"V6AvailableIPRange should change after IptablesEIP creation")
			framework.ExpectNotEqual(initialV6UsingIPRange, afterCreateSubnet.Status.V6UsingIPRange,
				"V6UsingIPRange should change after IptablesEIP creation")
		default:
			// Dual stack
			framework.ExpectTrue(initialV4AvailableIPs.SubInt(1).Equal(afterCreateSubnet.Status.V4AvailableIPs),
				"V4AvailableIPs should decrease by 1 after IptablesEIP creation")
			framework.ExpectTrue(initialV4UsingIPs.AddInt(1).Equal(afterCreateSubnet.Status.V4UsingIPs),
				"V4UsingIPs should increase by 1 after IptablesEIP creation")
			framework.ExpectTrue(initialV6AvailableIPs.SubInt(1).Equal(afterCreateSubnet.Status.V6AvailableIPs),
				"V6AvailableIPs should decrease by 1 after IptablesEIP creation")
			framework.ExpectTrue(initialV6UsingIPs.AddInt(1).Equal(afterCreateSubnet.Status.V6UsingIPs),
				"V6UsingIPs should increase by 1 after IptablesEIP creation")
			framework.ExpectNotEqual(initialV4AvailableIPRange, afterCreateSubnet.Status.V4AvailableIPRange,
				"V4AvailableIPRange should change after IptablesEIP creation")
			framework.ExpectNotEqual(initialV4UsingIPRange, afterCreateSubnet.Status.V4UsingIPRange,
				"V4UsingIPRange should change after IptablesEIP creation")
			framework.ExpectNotEqual(initialV6AvailableIPRange, afterCreateSubnet.Status.V6AvailableIPRange,
				"V6AvailableIPRange should change after IptablesEIP creation")
			framework.ExpectNotEqual(initialV6UsingIPRange, afterCreateSubnet.Status.V6UsingIPRange,
				"V6UsingIPRange should change after IptablesEIP creation")
		}

		// Store the status after creation for later comparison
		afterCreateV4AvailableIPs := afterCreateSubnet.Status.V4AvailableIPs
		afterCreateV4UsingIPs := afterCreateSubnet.Status.V4UsingIPs
		afterCreateV6AvailableIPs := afterCreateSubnet.Status.V6AvailableIPs
		afterCreateV6UsingIPs := afterCreateSubnet.Status.V6UsingIPs
		afterCreateV4AvailableIPRange := afterCreateSubnet.Status.V4AvailableIPRange
		afterCreateV4UsingIPRange := afterCreateSubnet.Status.V4UsingIPRange
		afterCreateV6AvailableIPRange := afterCreateSubnet.Status.V6AvailableIPRange
		afterCreateV6UsingIPRange := afterCreateSubnet.Status.V6UsingIPRange

		ginkgo.By("7. Delete the IptablesEIP to trigger IP release")
		iptablesEIPClient.DeleteSync(eipName)

		ginkgo.By("8. Wait for IptablesEIP CR to be deleted")
		deleted := false
		for range 30 {
			_, err := f.KubeOVNClientSet.KubeovnV1().IptablesEIPs().Get(context.Background(), eipName, metav1.GetOptions{})
			if err != nil && k8serrors.IsNotFound(err) {
				deleted = true
				break
			}
			time.Sleep(1 * time.Second)
		}
		framework.ExpectTrue(deleted, "IptablesEIP CR should be deleted")

		ginkgo.By("9. Wait for external subnet status to be updated after IptablesEIP deletion")
		gomega.Eventually(func() bool {
			return subnetIPsChangedBy(afterCreateSubnet, subnetClient.Get(externalSubnetName), 1)
		}, 60*time.Second, 2*time.Second).Should(gomega.BeTrue(),
			"the external subnet should release the address the IptablesEIP held")

		ginkgo.By("10. Verify external subnet status after IptablesEIP CR deletion")
		afterDeleteSubnet := subnetClient.Get(externalSubnetName)
		verifySubnetStatusAfterEIPOperation(subnetClient, externalSubnetName,
			afterDeleteSubnet.Spec.Protocol, "IptablesEIP deletion", "")

		// Verify IP count and range restoration
		switch afterDeleteSubnet.Spec.Protocol {
		case apiv1.ProtocolIPv4:
			// Verify IP count is restored
			framework.ExpectTrue(afterCreateV4AvailableIPs.AddInt(1).Equal(afterDeleteSubnet.Status.V4AvailableIPs),
				"V4AvailableIPs should increase by 1 after IptablesEIP deletion")
			framework.ExpectTrue(afterCreateV4UsingIPs.SubInt(1).Equal(afterDeleteSubnet.Status.V4UsingIPs),
				"V4UsingIPs should decrease by 1 after IptablesEIP deletion")

			// Verify IP range changed
			framework.ExpectNotEqual(afterCreateV4AvailableIPRange, afterDeleteSubnet.Status.V4AvailableIPRange,
				"V4AvailableIPRange should change after IptablesEIP deletion")
			framework.ExpectNotEqual(afterCreateV4UsingIPRange, afterDeleteSubnet.Status.V4UsingIPRange,
				"V4UsingIPRange should change after IptablesEIP deletion")

			// Verify counts match initial state
			framework.ExpectEqual(initialV4AvailableIPs, afterDeleteSubnet.Status.V4AvailableIPs,
				"V4AvailableIPs should return to initial value after IptablesEIP deletion")
			framework.ExpectEqual(initialV4UsingIPs, afterDeleteSubnet.Status.V4UsingIPs,
				"V4UsingIPs should return to initial value after IptablesEIP deletion")
		case apiv1.ProtocolIPv6:
			// Verify IP count is restored
			framework.ExpectTrue(afterCreateV6AvailableIPs.AddInt(1).Equal(afterDeleteSubnet.Status.V6AvailableIPs),
				"V6AvailableIPs should increase by 1 after IptablesEIP deletion")
			framework.ExpectTrue(afterCreateV6UsingIPs.SubInt(1).Equal(afterDeleteSubnet.Status.V6UsingIPs),
				"V6UsingIPs should decrease by 1 after IptablesEIP deletion")

			// Verify IP range changed
			framework.ExpectNotEqual(afterCreateV6AvailableIPRange, afterDeleteSubnet.Status.V6AvailableIPRange,
				"V6AvailableIPRange should change after IptablesEIP deletion")
			framework.ExpectNotEqual(afterCreateV6UsingIPRange, afterDeleteSubnet.Status.V6UsingIPRange,
				"V6UsingIPRange should change after IptablesEIP deletion")

			// Verify counts match initial state
			framework.ExpectEqual(initialV6AvailableIPs, afterDeleteSubnet.Status.V6AvailableIPs,
				"V6AvailableIPs should return to initial value after IptablesEIP deletion")
			framework.ExpectEqual(initialV6UsingIPs, afterDeleteSubnet.Status.V6UsingIPs,
				"V6UsingIPs should return to initial value after IptablesEIP deletion")
		default:
			// Dual stack
			framework.ExpectTrue(afterCreateV4AvailableIPs.AddInt(1).Equal(afterDeleteSubnet.Status.V4AvailableIPs),
				"V4AvailableIPs should increase by 1 after IptablesEIP deletion")
			framework.ExpectTrue(afterCreateV4UsingIPs.SubInt(1).Equal(afterDeleteSubnet.Status.V4UsingIPs),
				"V4UsingIPs should decrease by 1 after IptablesEIP deletion")
			framework.ExpectTrue(afterCreateV6AvailableIPs.AddInt(1).Equal(afterDeleteSubnet.Status.V6AvailableIPs),
				"V6AvailableIPs should increase by 1 after IptablesEIP deletion")
			framework.ExpectTrue(afterCreateV6UsingIPs.SubInt(1).Equal(afterDeleteSubnet.Status.V6UsingIPs),
				"V6UsingIPs should decrease by 1 after IptablesEIP deletion")

			framework.ExpectNotEqual(afterCreateV4AvailableIPRange, afterDeleteSubnet.Status.V4AvailableIPRange,
				"V4AvailableIPRange should change after IptablesEIP deletion")
			framework.ExpectNotEqual(afterCreateV4UsingIPRange, afterDeleteSubnet.Status.V4UsingIPRange,
				"V4UsingIPRange should change after IptablesEIP deletion")
			framework.ExpectNotEqual(afterCreateV6AvailableIPRange, afterDeleteSubnet.Status.V6AvailableIPRange,
				"V6AvailableIPRange should change after IptablesEIP deletion")
			framework.ExpectNotEqual(afterCreateV6UsingIPRange, afterDeleteSubnet.Status.V6UsingIPRange,
				"V6UsingIPRange should change after IptablesEIP deletion")

			framework.ExpectEqual(initialV4AvailableIPs, afterDeleteSubnet.Status.V4AvailableIPs,
				"V4AvailableIPs should return to initial value after IptablesEIP deletion")
			framework.ExpectEqual(initialV4UsingIPs, afterDeleteSubnet.Status.V4UsingIPs,
				"V4UsingIPs should return to initial value after IptablesEIP deletion")
			framework.ExpectEqual(initialV6AvailableIPs, afterDeleteSubnet.Status.V6AvailableIPs,
				"V6AvailableIPs should return to initial value after IptablesEIP deletion")
			framework.ExpectEqual(initialV6UsingIPs, afterDeleteSubnet.Status.V6UsingIPs,
				"V6UsingIPs should return to initial value after IptablesEIP deletion")
		}

		ginkgo.By("11. Test completed: IptablesEIP CR creation and deletion properly updates external subnet status via finalizer handlers")
	})

	framework.ConformanceIt("[4] prevent IptablesEIP finalizer removal when used by NAT rules", func() {
		f.SkipVersionPriorTo(1, 14, "This feature was introduced in v1.14")

		overlaySubnetV4Cidr := "10.0.4.0/24"
		overlaySubnetV4Gw := "10.0.4.1"
		lanIP := "10.0.4.254"
		natgwQoS := ""
		setupVpcNatGwTestEnvironment(
			f, dockerExtNet1Network, attachNetClient,
			subnetClient, vpcClient, vpcNatGwClient,
			vpcName, overlaySubnetName, vpcNatGwName, natgwQoS,
			overlaySubnetV4Cidr, overlaySubnetV4Gw, lanIP,
			dockerExtNet1Name, networkAttachDefName, net1NicName,
			externalSubnetProvider,
			true, // skipNADSetup: shared NAD created in BeforeAll
			nil,  // no custom annotations
			"",   // gwNamespace: use default (PodNamespace)
			0,
		)

		ginkgo.By("1. Create a VIP for FIP")
		vipName := "test-vip-" + framework.RandomSuffix()
		vip := framework.MakeVip(f.Namespace.Name, vipName, overlaySubnetName, "", "", "", nil)
		_ = vipClient.CreateSync(vip)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up vip " + vipName)
			vipClient.DeleteSync(vipName)
		})
		vip = vipClient.Get(vipName)

		ginkgo.By("2. Create IptablesEIP")
		eipName := "test-eip-with-fip-" + framework.RandomSuffix()
		eip := framework.MakeIptablesEIP(eipName, "", "", "", vpcNatGwName, "", "")
		_ = iptablesEIPClient.CreateSync(eip)

		ginkgo.By("3. Wait for IptablesEIP to be ready")
		eipCR := waitForIptablesEIPReady(iptablesEIPClient, eipName, 60*time.Second)
		framework.ExpectNotNil(eipCR, "IptablesEIP CR should be created and ready")

		ginkgo.By("4. Create IptablesFIP using the EIP")
		fipName := "test-fip-" + framework.RandomSuffix()
		fip := framework.MakeIptablesFIPRule(fipName, eipName, vip.Status.V4ip)
		_ = iptablesFIPClient.CreateSync(fip)

		ginkgo.By("5. Wait for EIP status to show it's being used by FIP")
		for range 60 {
			eipCR = iptablesEIPClient.Get(eipName)
			if eipCR != nil && strings.Contains(eipCR.Status.Nat, util.FipUsingEip) {
				break
			}
			time.Sleep(1 * time.Second)
		}
		framework.ExpectTrue(strings.Contains(eipCR.Status.Nat, util.FipUsingEip),
			"EIP status.Nat should contain 'fip' when used by FIP rule")

		// An EIP in use is kept two ways, and which one applies depends on whether the webhook is
		// installed: it refuses the request outright, or the controller holds the finalizer.
		ginkgo.By("6. Delete the IptablesEIP (it must not disappear while the FIP exists)")
		eipDeleteErr := f.KubeOVNClientSet.KubeovnV1().IptablesEIPs().Delete(context.Background(), eipName, metav1.DeleteOptions{})
		if eipDeleteErr != nil {
			framework.ExpectContainSubstring(eipDeleteErr.Error(), "still in use",
				"the only acceptable rejection is admission protecting the eip in use")
		}

		ginkgo.By("7. Verify EIP deletion remains blocked while the FIP exists")
		gomega.Consistently(func(g gomega.Gomega) {
			eip, err := iptablesEIPClient.IptablesEIPInterface.Get(context.Background(), eipName, metav1.GetOptions{})
			g.Expect(err).NotTo(gomega.HaveOccurred())
			if eipDeleteErr == nil {
				g.Expect(eip.DeletionTimestamp).NotTo(gomega.BeNil())
			}
			g.Expect(eip.Finalizers).To(gomega.ContainElement(util.KubeOVNControllerFinalizer))
		}, 5*time.Second, time.Second).Should(gomega.Succeed(), "the EIP must remain protected throughout the observation window")

		ginkgo.By("8. Delete the FIP to unblock EIP deletion")
		iptablesFIPClient.DeleteSync(fipName)

		ginkgo.By("9. Wait for FIP to be deleted")
		fipDeleted := false
		for range 30 {
			_, err := f.KubeOVNClientSet.KubeovnV1().IptablesFIPRules().Get(context.Background(), fipName, metav1.GetOptions{})
			if err != nil && k8serrors.IsNotFound(err) {
				fipDeleted = true
				break
			}
			time.Sleep(1 * time.Second)
		}
		framework.ExpectTrue(fipDeleted, "FIP should be deleted")

		ginkgo.By("10. Wait for EIP status.Nat to be cleared or EIP to be deleted")
		for range 30 {
			eipCR, err := f.KubeOVNClientSet.KubeovnV1().IptablesEIPs().Get(context.Background(), eipName, metav1.GetOptions{})
			if err != nil && k8serrors.IsNotFound(err) {
				// EIP already deleted, which is expected
				break
			}
			framework.ExpectNoError(err, "Failed to get IptablesEIP")
			if eipCR.Status.Nat == "" {
				break
			}
			time.Sleep(1 * time.Second)
		}

		if eipDeleteErr != nil {
			ginkgo.By("10b. Requesting deletion again: admission accepts it once the FIP is gone")
			gomega.Eventually(func() error {
				return f.KubeOVNClientSet.KubeovnV1().IptablesEIPs().Delete(context.Background(), eipName, metav1.DeleteOptions{})
			}, 60*time.Second, 2*time.Second).Should(gomega.Succeed())
		}

		ginkgo.By("11. Verify EIP is now deleted after FIP is removed")
		eipDeleted := false
		for range 30 {
			_, err := f.KubeOVNClientSet.KubeovnV1().IptablesEIPs().Get(context.Background(), eipName, metav1.GetOptions{})
			if err != nil && k8serrors.IsNotFound(err) {
				eipDeleted = true
				break
			}
			time.Sleep(1 * time.Second)
		}
		framework.ExpectTrue(eipDeleted, "IptablesEIP should be deleted after FIP is removed")

		// VIP cleanup is handled by DeferCleanup above
		ginkgo.By("12. Test completed: IptablesEIP finalizer correctly blocks deletion when used by NAT rules")
	})

	framework.ConformanceIt("[5] VPC NAT Gateway with no IPAM NAD and noDefaultEIP", func() {
		f.SkipVersionPriorTo(1, 15, "This feature was introduced in v1.15")

		overlaySubnetV4Cidr := "10.0.5.0/24"
		overlaySubnetV4Gw := "10.0.5.1"
		lanIP := "10.0.5.254"
		natgwQoS := ""

		ginkgo.By("1. Updating shared NAD to no-IPAM configuration")
		// Get the existing NAD and save its original config
		nad, err := attachNetClient.NetworkAttachmentDefinitionInterface.Get(context.TODO(), networkAttachDefName, metav1.GetOptions{})
		framework.ExpectNoError(err, "getting network attachment definition "+networkAttachDefName)
		originalNadConfig := nad.Spec.Config
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Restoring shared NAD " + networkAttachDefName + " to original configuration")
			nadToRestore, err := attachNetClient.NetworkAttachmentDefinitionInterface.Get(context.TODO(), networkAttachDefName, metav1.GetOptions{})
			if err != nil {
				if k8serrors.IsNotFound(err) {
					return
				}
				framework.Logf("failed to get NAD %s for restoration: %v", networkAttachDefName, err)
				return
			}
			nadToRestore.Spec.Config = originalNadConfig
			_, err = attachNetClient.Update(context.TODO(), nadToRestore, metav1.UpdateOptions{})
			if err != nil {
				framework.Logf("failed to restore NAD %s config: %v", networkAttachDefName, err)
			}
		})

		// Update NAD config to remove IPAM section
		type nadConfigNoIPAM struct {
			CNIVersion string `json:"cniVersion"`
			Type       string `json:"type"`
			Master     string `json:"master"`
			Mode       string `json:"mode"`
		}

		configNoIPAM := nadConfigNoIPAM{
			CNIVersion: "0.3.0",
			Type:       "macvlan",
			Master:     net1NicName,
			Mode:       "bridge",
		}

		attachConfBytes, err := json.Marshal(configNoIPAM)
		framework.ExpectNoError(err, "marshaling network attachment configuration")
		nad.Spec.Config = string(attachConfBytes)

		ginkgo.By("Updating NAD " + networkAttachDefName + " to no-IPAM config")
		_, err = attachNetClient.Update(context.TODO(), nad, metav1.UpdateOptions{})
		framework.ExpectNoError(err, "updating network attachment definition")

		ginkgo.By("2. Creating custom vpc " + vpcName)
		vpc := framework.MakeVpc(vpcName, lanIP, false, false, nil)
		_ = vpcClient.CreateSync(vpc)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up custom vpc " + vpcName)
			vpcClient.DeleteSync(vpcName)
		})

		ginkgo.By("3. Creating custom overlay subnet " + overlaySubnetName)
		overlaySubnet := framework.MakeSubnet(overlaySubnetName, "", overlaySubnetV4Cidr, overlaySubnetV4Gw, vpcName, "", nil, nil, nil)
		_ = subnetClient.CreateSync(overlaySubnet)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up custom overlay subnet " + overlaySubnetName)
			subnetClient.DeleteSync(overlaySubnetName)
		})

		ginkgo.By("4. Creating custom vpc nat gw with noDefaultEIP=true " + vpcNatGwName)
		vpcNatGw := framework.MakeVpcNatGatewayWithNoDefaultEIP(vpcNatGwName, vpcName, overlaySubnetName, lanIP, networkAttachDefName, natgwQoS, true)
		_ = vpcNatGwClient.CreateSync(vpcNatGw, f.ClientSet)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up custom vpc nat gw " + vpcNatGwName)
			vpcNatGwClient.DeleteSync(vpcNatGwName)
		})

		ginkgo.By("5. Verifying VPC NAT Gateway is created")
		createdGw := vpcNatGwClient.Get(vpcNatGwName)
		framework.ExpectNotNil(createdGw, "VPC NAT Gateway should be created")
		framework.ExpectTrue(createdGw.Spec.NoDefaultEIP, "noDefaultEIP should be true")

		ginkgo.By("6. Verifying no default EIP is created")
		gomega.Consistently(func(g gomega.Gomega) {
			eips, err := f.KubeOVNClientSet.KubeovnV1().IptablesEIPs().List(context.Background(), metav1.ListOptions{})
			g.Expect(err).NotTo(gomega.HaveOccurred())
			for _, eip := range eips.Items {
				g.Expect(eip.Spec.NatGwDp).NotTo(gomega.Equal(vpcNatGwName),
					"no default EIP should be created when noDefaultEIP is true")
			}
		}, 10*time.Second, time.Second).Should(gomega.Succeed())

		ginkgo.By("7. Testing manual EIP creation")
		eipName := "manual-eip-" + framework.RandomSuffix()
		eip := framework.MakeIptablesEIP(eipName, "", "", "", vpcNatGwName, networkAttachDefName, "")
		_ = iptablesEIPClient.CreateSync(eip)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up manual eip " + eipName)
			iptablesEIPClient.DeleteSync(eipName)
		})

		ginkgo.By("8. Verifying manually created EIP")
		eipCR := waitForIptablesEIPReady(iptablesEIPClient, eipName, 60*time.Second)
		framework.ExpectNotNil(eipCR, "Manual EIP should be created successfully")
		framework.ExpectNotEmpty(eipCR.Status.IP, "Manual EIP should have IP assigned")

		ginkgo.By("9. Testing VIP and FIP with manual EIP")
		vipName := "test-vip-no-ipam-" + framework.RandomSuffix()
		vip := framework.MakeVip(f.Namespace.Name, vipName, overlaySubnetName, "", "", "", nil)
		_ = vipClient.CreateSync(vip)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up vip " + vipName)
			vipClient.DeleteSync(vipName)
		})
		vip = vipClient.Get(vipName)

		fipName := "test-fip-no-ipam-" + framework.RandomSuffix()
		fip := framework.MakeIptablesFIPRule(fipName, eipName, vip.Status.V4ip)
		_ = iptablesFIPClient.CreateSync(fip)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up fip " + fipName)
			iptablesFIPClient.DeleteSync(fipName)
		})

		ginkgo.By("10. Verifying FIP is created successfully")
		createdFip := iptablesFIPClient.Get(fipName)
		framework.ExpectNotNil(createdFip, "FIP should be created successfully")
		framework.ExpectTrue(createdFip.Status.Ready, "FIP should be ready")

		// All cleanup is handled by DeferCleanup above
		ginkgo.By("11. Test completed: VPC NAT Gateway with no IPAM NAD and noDefaultEIP works correctly")
	})

	framework.ConformanceIt("[6] HA VPC NAT Gateway with 2 replicas", func() {
		f.SkipVersionPriorTo(1, 17, "HA NAT gateway support was introduced in v1.17")

		// NAT gateway pods are in kube-system namespace
		natGwPodClient := f.PodClientNS(framework.KubeOvnNamespace)
		deploymentClient := f.DeploymentClientNS(framework.KubeOvnNamespace)

		overlaySubnetV4Cidr := "10.0.7.0/24"
		overlaySubnetV4Gw := "10.0.7.1"
		bfdIP := "10.0.7.254"
		haVpcName := "ha-test-vpc-" + framework.RandomSuffix()
		haOverlaySubnetName := "ha-test-overlay-subnet-" + framework.RandomSuffix()
		haVpcNatGwName := "ha-test-natgw-" + framework.RandomSuffix()

		// Helper function to get current NAT gateway pod names
		// Pods may restart when configuration changes, so fetch fresh names each time
		getNatGwPodNames := func() []string {
			deploymentName := util.GenNatGwName(haVpcNatGwName)
			deploy := deploymentClient.Get(deploymentName)
			pods, err := deploymentClient.GetAllPods(deploy)
			if err != nil || len(pods.Items) == 0 {
				return nil
			}
			var podNames []string
			for _, pod := range pods.Items {
				if pod.Status.Phase == "Running" {
					podNames = append(podNames, pod.Name)
				}
			}
			return podNames
		}

		// Create VPC with BFD enabled and no static route
		ginkgo.By("Creating custom HA VPC with BFD enabled " + haVpcName)
		vpc := framework.MakeVpc(haVpcName, "", false, true, nil)
		vpc.Spec.BFDPort = &apiv1.BFDPort{
			Enabled: true,
			IP:      bfdIP,
		}
		_ = vpcClient.CreateSync(vpc)

		ginkgo.By("Creating custom overlay subnet " + haOverlaySubnetName)
		overlaySubnet := framework.MakeSubnet(haOverlaySubnetName, "", overlaySubnetV4Cidr, overlaySubnetV4Gw, haVpcName, "", nil, nil, nil)
		_ = subnetClient.CreateSync(overlaySubnet)

		ginkgo.By("Creating custom vpc nat gw " + haVpcNatGwName)
		vpcNatGw := framework.MakeVpcNatGatewayWithAnnotations(haVpcNatGwName, haVpcName, haOverlaySubnetName, "", networkAttachDefName, "", nil)
		vpcNatGw.Spec.Replicas = 2
		_ = vpcNatGwClient.CreateSync(vpcNatGw, f.ClientSet)

		ginkgo.By("1. Setting NAT gateway HA mode")
		natGw := vpcNatGwClient.Get(haVpcNatGwName)
		modifiedNatGw := natGw.DeepCopy()
		modifiedNatGw.Spec.BFD.Enabled = true
		modifiedNatGw.Spec.BFD.MinRX = 1000
		modifiedNatGw.Spec.BFD.MinTX = 1000
		modifiedNatGw.Spec.BFD.Multiplier = 3
		modifiedNatGw.Spec.InternalSubnets = []string{haOverlaySubnetName}
		vpcNatGwClient.PatchSync(natGw, modifiedNatGw, 4*time.Minute)

		ginkgo.By("2. Verifying NAT gateway becomes a Deployment with 2 replicas")
		deploymentName := util.GenNatGwName(haVpcNatGwName)
		gomega.Eventually(func() bool {
			deploy, err := deploymentClient.DeploymentInterface.Get(context.TODO(), deploymentName, metav1.GetOptions{})
			if err != nil {
				framework.Logf("Failed to get deployment %s: %v", deploymentName, err)
				return false
			}
			return deploy.Spec.Replicas != nil && *deploy.Spec.Replicas == 2
		}, 2*time.Minute, 5*time.Second).Should(gomega.BeTrue(),
			"NAT gateway should become a Deployment with 2 replicas")

		ginkgo.By("3. Waiting for both NAT gateway pods to be ready")
		gomega.Eventually(func() bool {
			deploy := deploymentClient.Get(deploymentName)
			pods, err := deploymentClient.GetAllPods(deploy)
			if err != nil {
				framework.Logf("Failed to get pods for deployment: %v", err)
				return false
			}
			if len(pods.Items) != 2 {
				framework.Logf("Expected 2 pods, got %d", len(pods.Items))
				for _, pod := range pods.Items {
					framework.Logf("Found pod %s", pod.Name)
				}
				return false
			}
			for _, pod := range pods.Items {
				if pod.Status.Phase != "Running" {
					framework.Logf("Pod %s not running: %s", pod.Name, pod.Status.Phase)
					return false
				}
				if pod.Annotations[util.VpcNatGatewayInitAnnotation] != "true" {
					framework.Logf("Pod %s not initialized yet", pod.Name)
					return false
				}
			}
			return true
		}, 4*time.Minute, 5*time.Second).Should(gomega.BeTrue(),
			"Both NAT gateway pods should be ready")

		ginkgo.By("4. Creating EIPs for testing")
		randomSuffix := framework.RandomSuffix()
		eipName1 := "ha-eip1-" + randomSuffix
		eipName2 := "ha-eip2-" + randomSuffix
		eip1 := framework.MakeIptablesEIP(eipName1, "", "", "", haVpcNatGwName, "", "")
		eip1 = iptablesEIPClient.CreateSync(eip1)

		eip2 := framework.MakeIptablesEIP(eipName2, "", "", "", haVpcNatGwName, "", "")
		eip2 = iptablesEIPClient.CreateSync(eip2)

		ginkgo.By("5. Creating VIPs for DNAT/FIP testing")
		fipVipName := "ha-fip-vip-" + randomSuffix
		dnatVipName := "ha-dnat-vip-" + randomSuffix
		fipVip := framework.MakeVip(f.Namespace.Name, fipVipName, haOverlaySubnetName, "", "", "", nil)
		_ = vipClient.CreateSync(fipVip)
		fipVip = vipClient.Get(fipVipName)

		dnatVip := framework.MakeVip(f.Namespace.Name, dnatVipName, haOverlaySubnetName, "", "", "", nil)
		_ = vipClient.CreateSync(dnatVip)
		dnatVip = vipClient.Get(dnatVipName)

		ginkgo.By("6. Creating FIP rule")
		fipName := "ha-fip-" + randomSuffix
		fip := framework.MakeIptablesFIPRule(fipName, eipName1, fipVip.Status.V4ip)
		_ = iptablesFIPClient.CreateSync(fip)

		// The DNAT goes on the second eip: the first one carries a FIP, whose
		// "-A EXCLUSIVE_DNAT -d <eip> -j DNAT" rule is reached before SHARED_DNAT and would
		// swallow every packet of a port-scoped DNAT on the same address.
		ginkgo.By("7. Creating DNAT rule")
		dnatName := "ha-dnat-" + randomSuffix
		dnat := framework.MakeIptablesDnatRule(dnatName, eipName2, "80", "tcp", dnatVip.Status.V4ip, "8080")
		_ = iptablesDnatRuleClient.CreateSync(dnat)

		ginkgo.By("8. Creating SNAT rule")
		snatName := "ha-snat-" + randomSuffix
		snatCIDR := "10.0.7.0/25"
		snat := framework.MakeIptablesSnatRule(snatName, eipName2, snatCIDR)
		_ = iptablesSnatRuleClient.CreateSync(snat)

		ginkgo.By("9. Verifying FIP/DNAT/SNAT iptables rules exist on BOTH NAT gateway pods")
		natGwPods := getNatGwPodNames()
		framework.ExpectNotEmpty(natGwPods, "NAT gateway pods should exist")
		for _, podName := range natGwPods {
			framework.Logf("Checking iptables rules on pod %s", podName)

			gomega.Eventually(func() bool {
				return fipDnatRuleExists(podName, eip1.Status.IP, fipVip.Status.V4ip)
			}, 30*time.Second, 2*time.Second).Should(gomega.BeTrue(),
				"FIP DNAT rule should exist on pod %s", podName)

			gomega.Eventually(func() bool {
				return fipSnatRuleExists(podName, eip1.Status.IP, fipVip.Status.V4ip)
			}, 30*time.Second, 2*time.Second).Should(gomega.BeTrue(),
				"FIP SNAT rule should exist on pod %s", podName)

			gomega.Eventually(func() bool {
				return dnatRuleExists(podName, eip2.Status.IP, "80", "tcp", dnatVip.Status.V4ip, "8080")
			}, 30*time.Second, 2*time.Second).Should(gomega.BeTrue(),
				"DNAT rule should exist on pod %s", podName)

			gomega.Eventually(func() bool {
				return snatRuleExists(podName, eip2.Status.IP, snatCIDR)
			}, 30*time.Second, 2*time.Second).Should(gomega.BeTrue(),
				"SNAT rule should exist on pod %s", podName)
		}

		ginkgo.By("10. Verifying EIP IPs are added on both NAT gateway pods")
		natGwPods = getNatGwPodNames()
		for _, podName := range natGwPods {
			framework.Logf("Checking EIP IPs on pod %s", podName)

			gomega.Eventually(func() bool {
				cmd := []string{"ip", "addr", "show"}
				stdout, _, err := framework.KubectlExec(framework.KubeOvnNamespace, podName, cmd...)
				if err != nil {
					framework.Logf("Failed to exec ip addr on pod %s: %v", podName, err)
					return false
				}
				output := string(stdout)
				return strings.Contains(output, eip1.Status.IP) && strings.Contains(output, eip2.Status.IP)
			}, 30*time.Second, 2*time.Second).Should(gomega.BeTrue(),
				"Both EIP IPs should be configured on pod %s", podName)
		}

		ginkgo.By("11. Verifying BFD sessions are established and UP for each NAT gateway instance")
		vpc = vpcClient.Get(haVpcName)
		natGwPods = getNatGwPodNames()
		for _, podName := range natGwPods {
			framework.Logf("Checking BFD session for pod %s", podName)

			// Get pod's LAN IP and verify BFD session is UP
			gomega.Eventually(func() bool {
				podObj := natGwPodClient.GetPod(podName)
				if podObj.Annotations[util.LogicalRouterAnnotation] != haVpcName {
					framework.Logf("Pod %s not attached to VPC %s yet", podName, haVpcName)
					return false
				}
				podIP := podObj.Annotations[util.IPAddressAnnotation]
				if podIP == "" {
					framework.Logf("Pod %s has no IP yet", podName)
					return false
				}

				// Check if BFD session exists and is UP in OVN
				// Output format: dst_ip,status (one line per BFD endpoint)
				cmd := fmt.Sprintf("ovn-nbctl --format=csv --data=bare --no-heading --columns=dst_ip,status,logical_port find BFD logical_port=bfd@%s", vpc.Name)
				stdout, _, err := framework.NBExec(cmd)
				if err != nil {
					framework.Logf("Failed to query BFD sessions: %v", err)
					return false
				}
				output := string(stdout)

				// Parse output to find this pod's BFD session and check status
				// Expected format: <ip>,<status> (e.g., "10.0.7.100,up")
				lines := strings.SplitSeq(strings.TrimSpace(output), "\n")
				for line := range lines {
					parts := strings.Split(line, ",")
					if len(parts) == 3 && strings.TrimSpace(parts[0]) == podIP {
						status := strings.TrimSpace(parts[1])
						if status == "up" {
							framework.Logf("BFD session for pod %s (IP: %s) is UP", podName, podIP)
							return true
						}
						framework.Logf("BFD session for pod %s (IP: %s) exists but status is: %s", podName, podIP, status)
						return false
					}
				}
				framework.Logf("BFD session for pod %s (IP: %s) not found in output: %s", podName, podIP, output)
				return false
			}, 2*time.Minute, 5*time.Second).Should(gomega.BeTrue(),
				"BFD session should exist and be UP for pod %s", podName)
		}

		ginkgo.By("12. Verifying policy routes are added for each NAT gateway instance")
		natGwPods = getNatGwPodNames()
		for _, podName := range natGwPods {
			framework.Logf("Checking policy routes for pod %s", podName)

			gomega.Eventually(func() bool {
				podObj := natGwPodClient.GetPod(podName)
				podIP := podObj.Annotations[util.IPAddressAnnotation]
				if podIP == "" {
					return false
				}

				// Check for policy routes pointing to this pod's IP
				cmd := fmt.Sprintf("ovn-nbctl lr-policy-list %s", haVpcName)
				stdout, _, err := framework.NBExec(cmd)
				if err != nil {
					framework.Logf("Failed to list routes: %v", err)
					return false
				}
				output := string(stdout)
				// Should have routes with this pod as nexthop
				return strings.Contains(output, podIP)
			}, 2*time.Minute, 5*time.Second).Should(gomega.BeTrue(),
				"Policy routes should exist for pod %s", podName)
		}

		ginkgo.By("Cleaning up: Deleting SNAT rule")
		iptablesSnatRuleClient.DeleteSync(snatName)

		ginkgo.By("Cleaning up: Deleting DNAT rule")
		iptablesDnatRuleClient.DeleteSync(dnatName)

		ginkgo.By("Cleaning up: Deleting FIP rule")
		iptablesFIPClient.DeleteSync(fipName)

		ginkgo.By("Cleaning up: Deleting VIPs")
		vipClient.DeleteSync(dnatVipName)
		vipClient.DeleteSync(fipVipName)

		ginkgo.By("Cleaning up: Deleting EIPs")
		iptablesEIPClient.DeleteSync(eipName2)
		iptablesEIPClient.DeleteSync(eipName1)

		ginkgo.By("13. Deleting NAT gateway and verifying cleanup")
		vpcNatGwClient.DeleteSync(haVpcNatGwName)

		ginkgo.By("14. Verifying Deployment is deleted")
		gomega.Eventually(func() bool {
			_, err := deploymentClient.DeploymentInterface.Get(context.TODO(), deploymentName, metav1.GetOptions{})
			return k8serrors.IsNotFound(err)
		}, 2*time.Minute, 5*time.Second).Should(gomega.BeTrue(),
			"Deployment should be deleted")

		ginkgo.By("15. Verifying BFD sessions are removed")
		gomega.Eventually(func() bool {
			cmd := fmt.Sprintf("ovn-nbctl --format=csv --data=bare --no-heading --columns=dst_ip,status,logical_port find BFD logical_port=bfd@%s", haVpcName)
			stdout, _, err := framework.NBExec(cmd)
			if err != nil {
				framework.Logf("Failed to query BFD sessions: %v", err)
				return false
			}
			// Should have no BFD sessions
			return strings.TrimSpace(string(stdout)) == ""
		}, 2*time.Minute, 5*time.Second).Should(gomega.BeTrue(),
			"All BFD sessions should be removed")

		ginkgo.By("16. Verifying policy routes are removed")
		gomega.Eventually(func() bool {
			// Verify that no routes exist for the HA VPC (besides the default routes)
			cmd := fmt.Sprintf("ovn-nbctl lr-policy-list %s", haVpcName)
			stdout, _, err := framework.NBExec(cmd)
			if err != nil {
				framework.Logf("Failed to list routes: %v", err)
				return false
			}
			output := strings.TrimSpace(string(stdout))
			// When NAT gateway is deleted, only the subnet routes should remain
			// The policy routes added for NAT gateway pod IPs should be gone
			// We can check that there are no bfd routes (which are the NAT GW routes)
			return !strings.Contains(output, "bfd")
		}, 2*time.Minute, 5*time.Second).Should(gomega.BeTrue(),
			"All static routes for NAT gateway instances should be removed")

		ginkgo.By("Cleaning up: Deleting overlay subnet (after NAT Gateway)")
		subnetClient.DeleteSync(haOverlaySubnetName)

		ginkgo.By("Cleaning up: Deleting VPC (after subnet)")
		vpcClient.DeleteSync(haVpcName)
	})

	framework.ConformanceIt("[6a] HA VPC NAT Gateway conntrack synchronization between replicas", func() {
		f.SkipVersionPriorTo(1, 18, "Conntrack synchronization between HA NAT gateway replicas was introduced in v1.18")

		// NAT gateway pods are in kube-system namespace
		natGwPodClient := f.PodClientNS(framework.KubeOvnNamespace)
		deploymentClient := f.DeploymentClientNS(framework.KubeOvnNamespace)

		overlaySubnetV4Cidr := "10.0.7.0/24"
		overlaySubnetV4Gw := "10.0.7.1"
		ctVpcName := "ct-test-vpc-" + framework.RandomSuffix()
		ctOverlaySubnetName := "ct-test-overlay-subnet-" + framework.RandomSuffix()
		ctVpcNatGwName := "ct-test-natgw-" + framework.RandomSuffix()

		// Running gateway pods, sorted by name so that the replicas can be told apart.
		runningNatGwPods := func() []corev1.Pod {
			deploy := deploymentClient.Get(util.GenNatGwName(ctVpcNatGwName))
			pods, err := deploymentClient.GetAllPods(deploy)
			if err != nil {
				framework.Logf("Failed to get pods for deployment: %v", err)
				return nil
			}
			var running []corev1.Pod
			for _, pod := range pods.Items {
				if pod.Status.Phase == corev1.PodRunning && pod.DeletionTimestamp == nil {
					running = append(running, pod)
				}
			}
			slices.SortFunc(running, func(a, b corev1.Pod) int { return strings.Compare(a.Name, b.Name) })
			return running
		}

		// A replica synchronizes once its conntrackd container answers its readiness probe.
		conntrackdReady := func(pod corev1.Pod) bool {
			if pod.Annotations[util.VpcNatGatewayInitAnnotation] != "true" {
				framework.Logf("Pod %s not initialized yet", pod.Name)
				return false
			}
			for _, status := range pod.Status.ContainerStatuses {
				if status.Name == "conntrackd" {
					return status.Ready
				}
			}
			framework.Logf("Pod %s has no conntrackd container", pod.Name)
			return false
		}

		ginkgo.By("Creating custom HA VPC " + ctVpcName)
		vpc := framework.MakeVpc(ctVpcName, "", false, false, nil)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up custom vpc " + ctVpcName)
			vpcClient.DeleteSync(ctVpcName)
		})
		_ = vpcClient.CreateSync(vpc)

		ginkgo.By("Creating custom overlay subnet " + ctOverlaySubnetName)
		overlaySubnet := framework.MakeSubnet(ctOverlaySubnetName, "", overlaySubnetV4Cidr, overlaySubnetV4Gw, ctVpcName, "", nil, nil, nil)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up custom overlay subnet " + ctOverlaySubnetName)
			subnetClient.DeleteSync(ctOverlaySubnetName)
		})
		_ = subnetClient.CreateSync(overlaySubnet)

		ginkgo.By("1. Creating HA vpc nat gw with conntrack synchronization " + ctVpcNatGwName)
		vpcNatGw := framework.MakeVpcNatGatewayWithAnnotations(ctVpcNatGwName, ctVpcName, ctOverlaySubnetName, "", networkAttachDefName, "", nil)
		vpcNatGw.Spec.Replicas = 2
		vpcNatGw.Spec.ConntrackSync.Enabled = true
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up custom vpc nat gw " + ctVpcNatGwName)
			vpcNatGwClient.DeleteSync(ctVpcNatGwName)
		})
		_ = vpcNatGwClient.CreateSync(vpcNatGw, f.ClientSet)

		ginkgo.By("2. Waiting for both replicas to run conntrackd")
		gomega.Eventually(func() bool {
			pods := runningNatGwPods()
			if len(pods) != 2 {
				framework.Logf("Expected 2 running pods, got %d", len(pods))
				return false
			}
			for _, pod := range pods {
				if !conntrackdReady(pod) {
					return false
				}
			}
			return true
		}, 4*time.Minute, 5*time.Second).Should(gomega.BeTrue(),
			"Both NAT gateway replicas should run a ready conntrackd container")

		ginkgo.By("3. Verifying the gateway reports its synchronization settings")
		gomega.Eventually(func() bool {
			gw := vpcNatGwClient.Get(ctVpcNatGwName)
			framework.Logf("Conntrack sync status of %s: %+v", ctVpcNatGwName, gw.Status.ConntrackSync)
			return gw.Status.ConntrackSync.Enabled && gw.Status.ConntrackSync.Ready &&
				gw.Status.ConntrackSync.MulticastGroup == util.GenNatGwConntrackSyncGroup(string(gw.UID)) &&
				gw.Status.ConntrackSync.Port == util.NatGwConntrackSyncDefaultPort
		}, 2*time.Minute, 5*time.Second).Should(gomega.BeTrue(),
			"The gateway should report the derived multicast group and a ready synchronization")

		ginkgo.By("4. Creating an EIP and a SNAT rule for the overlay subnet")
		randomSuffix := framework.RandomSuffix()
		eipName := "ct-eip-" + randomSuffix
		eip := framework.MakeIptablesEIP(eipName, "", "", "", ctVpcNatGwName, "", "")
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up eip " + eipName)
			iptablesEIPClient.DeleteSync(eipName)
		})
		_ = iptablesEIPClient.CreateSync(eip)
		eip = iptablesEIPClient.Get(eipName)

		snatName := "ct-snat-" + randomSuffix
		snat := framework.MakeIptablesSnatRule(snatName, eipName, overlaySubnetV4Cidr)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up snat " + snatName)
			iptablesSnatRuleClient.DeleteSync(snatName)
		})
		_ = iptablesSnatRuleClient.CreateSync(snat)

		// The conntrack table is shared with the gateway container, which is the one kubectl exec
		// lands in: the entries conntrackd receives are visible from there.
		internalIP, remoteIP, natPort := "10.0.7.100", "10.99.0.2", "54321"
		flowSynced := func(podName string) bool {
			stdout, _, err := framework.KubectlExec(framework.KubeOvnNamespace, podName,
				"conntrack", "-L", "-p", "tcp", "--orig-src", internalIP)
			if err != nil {
				framework.Logf("Failed to list conntrack entries on pod %s: %v", podName, err)
				return false
			}
			framework.Logf("Conntrack entries of pod %s: %s", podName, string(stdout))
			return strings.Contains(string(stdout), "dst="+eip.Status.IP)
		}

		ginkgo.By("5. Opening a NATed flow on the first replica")
		pods := runningNatGwPods()
		framework.ExpectEqual(len(pods), 2, "Both NAT gateway replicas should be running")
		flowOwner, peer := pods[0].Name, pods[1].Name
		// The entry an SNATed connection leaves behind: the reply comes back to the EIP. --src-nat
		// flags the entry as source NATed, like the kernel does for an iptables SNAT: conntrackd only
		// sends the NAT address of flagged entries, so without it the peer would rebuild the reply
		// tuple from the original one and the EIP would be lost.
		_, _, err := framework.KubectlExec(framework.KubeOvnNamespace, flowOwner,
			"conntrack", "-I", "-s", internalIP, "-d", remoteIP, "-r", remoteIP, "-q", eip.Status.IP,
			"-p", "tcp", "--sport", natPort, "--dport", "80",
			"--reply-port-src", "80", "--reply-port-dst", natPort,
			"--state", "ESTABLISHED", "-u", "SEEN_REPLY", "-t", "600", "--src-nat", eip.Status.IP)
		framework.ExpectNoError(err, "Failed to open a flow on pod %s", flowOwner)

		ginkgo.By("6. Verifying the flow reaches the other replica")
		gomega.Eventually(func() bool {
			return flowSynced(peer)
		}, 60*time.Second, 2*time.Second).Should(gomega.BeTrue(),
			"Replica %s should learn the flow NATed by %s", peer, flowOwner)

		ginkgo.By("7. Deleting the replica holding the flow")
		natGwPodClient.DeleteSync(flowOwner)

		ginkgo.By("8. Verifying the flow survives and the replacement replica recovers it")
		gomega.Eventually(func() bool {
			pods := runningNatGwPods()
			if len(pods) != 2 {
				framework.Logf("Expected 2 running pods, got %d", len(pods))
				return false
			}
			for _, pod := range pods {
				if pod.Name == flowOwner {
					framework.Logf("Pod %s is still running", flowOwner)
					return false
				}
				if !conntrackdReady(pod) {
					return false
				}
				// The surviving replica still translates the flow, and the replacement one
				// asked it for the table it started without.
				if !flowSynced(pod.Name) {
					return false
				}
			}
			return true
		}, 4*time.Minute, 5*time.Second).Should(gomega.BeTrue(),
			"The flow should be known by the surviving replica and by the replacement one")
	})

	framework.ConformanceIt("[6b] HA VPC NAT Gateway active/backup failover", func() {
		f.SkipVersionPriorTo(1, 18, "Active/backup HA NAT gateways were introduced in v1.18")

		// NAT gateway pods are in kube-system namespace
		natGwPodClient := f.PodClientNS(framework.KubeOvnNamespace)

		overlaySubnetV4Cidr := "10.0.7.0/24"
		overlaySubnetV4Gw := "10.0.7.1"
		bfdIP := "10.0.7.254"
		abVpcName := "ab-test-vpc-" + framework.RandomSuffix()
		abOverlaySubnetName := "ab-test-overlay-subnet-" + framework.RandomSuffix()
		abVpcNatGwName := "ab-test-natgw-" + framework.RandomSuffix()

		ginkgo.By("Creating custom HA VPC with BFD enabled " + abVpcName)
		vpc := framework.MakeVpc(abVpcName, "", false, true, nil)
		vpc.Spec.BFDPort = &apiv1.BFDPort{Enabled: true, IP: bfdIP}
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up custom vpc " + abVpcName)
			vpcClient.DeleteSync(abVpcName)
		})
		_ = vpcClient.CreateSync(vpc)

		ginkgo.By("Creating custom overlay subnet " + abOverlaySubnetName)
		overlaySubnet := framework.MakeSubnet(abOverlaySubnetName, "", overlaySubnetV4Cidr, overlaySubnetV4Gw, abVpcName, "", nil, nil, nil)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up custom overlay subnet " + abOverlaySubnetName)
			subnetClient.DeleteSync(abOverlaySubnetName)
		})
		_ = subnetClient.CreateSync(overlaySubnet)

		ginkgo.By("1. Creating an active/backup vpc nat gw with BFD " + abVpcNatGwName)
		vpcNatGw := framework.MakeVpcNatGatewayWithAnnotations(abVpcNatGwName, abVpcName, abOverlaySubnetName, "", networkAttachDefName, "", nil)
		vpcNatGw.Spec.Replicas = 2
		vpcNatGw.Spec.HAMode = apiv1.VpcNatGatewayHAModeActiveBackup
		vpcNatGw.Spec.BFD = apiv1.VpcNatGatewayBFDConfig{Enabled: true, MinRX: 1000, MinTX: 1000, Multiplier: 3}
		vpcNatGw.Spec.InternalSubnets = []string{abOverlaySubnetName}
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up custom vpc nat gw " + abVpcNatGwName)
			vpcNatGwClient.DeleteSync(abVpcNatGwName)
		})
		_ = vpcNatGwClient.CreateSync(vpcNatGw, f.ClientSet)

		ginkgo.By("2. Creating an EIP")
		eipName := "ab-eip-" + framework.RandomSuffix()
		eip := framework.MakeIptablesEIP(eipName, "", "", "", abVpcNatGwName, "", "")
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Cleaning up eip " + eipName)
			iptablesEIPClient.DeleteSync(eipName)
		})
		_ = iptablesEIPClient.CreateSync(eip)
		eipIP := iptablesEIPClient.Get(eipName).Status.IP

		checkReplicas := func(expectedActive string) (string, string, error) {
			active := vpcNatGwClient.Get(abVpcNatGwName).Status.ActiveInstance
			if expectedActive != "" && active != expectedActive {
				return "", "", fmt.Errorf("active replica is %q, expected %s", active, expectedActive)
			}
			instances := natGwInstances(f, abVpcNatGwName)
			standby, err := natGwActiveBackupStandby(abVpcName, overlaySubnetV4Cidr, eipIP, active, instances)
			if err != nil {
				return "", "", err
			}
			if err := checkNatGwStandbyBFD(abVpcName, abVpcNatGwName, standby, instances[standby]); err != nil {
				return "", "", err
			}
			return active, standby, nil
		}

		ginkgo.By("3. Verifying the active replica holds the EIP and the standby BFD session is up")
		var firstActive string
		gomega.Eventually(func() error {
			var err error
			firstActive, _, err = checkReplicas("")
			return err
		}, 4*time.Minute, 5*time.Second).Should(gomega.Succeed(), "The gateway should be ready for failover")

		ginkgo.By("4. Deleting the active replica " + firstActive)
		natGwPodClient.DeleteSync(firstActive)

		ginkgo.By("5. Verifying a healthy replica takes over and keeps the role")
		// A transient BFD failure can let the replacement win after the original standby was
		// elected. Pin whichever replica wins once the full state converges, then require
		// consecutive checks to keep observing the same active replica.
		var failoverActive string
		gomega.Eventually(func() error {
			active, _, err := checkReplicas("")
			if err != nil {
				failoverActive = ""
				return err
			}
			if failoverActive != "" && active != failoverActive {
				err := fmt.Errorf("active replica changed from %s to %s during failover", failoverActive, active)
				failoverActive = active
				return err
			}
			failoverActive = active
			return nil
		}, 4*time.Minute, 5*time.Second).MustPassRepeatedly(2).Should(gomega.Succeed(),
			"the active replica should keep the EIP and active route, with the standby BFD session up, across consecutive checks")
	})

	framework.ConformanceIt("[7] FIP/DNAT/SNAT spec update with iptables rule verification", func() {
		f.SkipVersionPriorTo(1, 16, "FIP/DNAT/SNAT spec update was introduced in v1.16")

		overlaySubnetV4Cidr := "10.0.6.0/24"
		overlaySubnetV4Gw := "10.0.6.1"
		lanIP := "10.0.6.254"
		setupVpcNatGwTestEnvironment(
			f, dockerExtNet1Network, attachNetClient,
			subnetClient, vpcClient, vpcNatGwClient,
			vpcName, overlaySubnetName, vpcNatGwName, "",
			overlaySubnetV4Cidr, overlaySubnetV4Gw, lanIP,
			dockerExtNet1Name, networkAttachDefName, net1NicName,
			externalSubnetProvider,
			true, nil,
			"", // gwNamespace: use default (PodNamespace)
			0,
		)
		vpcNatGwPodName := getNatGwPodName(f, vpcNatGwName, "")

		// ===================== FIP spec update =====================
		ginkgo.By("1. Creating two VIPs for FIP (old and new InternalIP)")
		randomSuffix := framework.RandomSuffix()
		oldFipVipName := "old-fip-vip-" + randomSuffix
		newFipVipName := "new-fip-vip-" + randomSuffix
		oldFipVip := framework.MakeVip(f.Namespace.Name, oldFipVipName, overlaySubnetName, "", "", "", nil)
		_ = vipClient.CreateSync(oldFipVip)
		ginkgo.DeferCleanup(func() { vipClient.DeleteSync(oldFipVipName) })
		oldFipVip = vipClient.Get(oldFipVipName)

		newFipVip := framework.MakeVip(f.Namespace.Name, newFipVipName, overlaySubnetName, "", "", "", nil)
		_ = vipClient.CreateSync(newFipVip)
		ginkgo.DeferCleanup(func() { vipClient.DeleteSync(newFipVipName) })
		newFipVip = vipClient.Get(newFipVipName)

		ginkgo.By("2. Creating two EIPs for FIP (old and new EIP)")
		oldFipEipName := "old-fip-eip-" + randomSuffix
		newFipEipName := "new-fip-eip-" + randomSuffix
		oldFipEip := framework.MakeIptablesEIP(oldFipEipName, "", "", "", vpcNatGwName, "", "")
		_ = iptablesEIPClient.CreateSync(oldFipEip)
		ginkgo.DeferCleanup(func() { iptablesEIPClient.DeleteSync(oldFipEipName) })
		oldFipEip = iptablesEIPClient.Get(oldFipEipName)

		newFipEip := framework.MakeIptablesEIP(newFipEipName, "", "", "", vpcNatGwName, "", "")
		_ = iptablesEIPClient.CreateSync(newFipEip)
		ginkgo.DeferCleanup(func() { iptablesEIPClient.DeleteSync(newFipEipName) })
		newFipEip = iptablesEIPClient.Get(newFipEipName)

		ginkgo.By("3. Creating FIP with old EIP and old InternalIP")
		fipName := "fip-update-" + randomSuffix
		fip := framework.MakeIptablesFIPRule(fipName, oldFipEipName, oldFipVip.Status.V4ip)
		_ = iptablesFIPClient.CreateSync(fip)
		ginkgo.DeferCleanup(func() { iptablesFIPClient.DeleteSync(fipName) })

		ginkgo.By("4. Verifying old FIP iptables rules exist")
		gomega.Eventually(func() bool {
			return fipDnatRuleExists(vpcNatGwPodName, oldFipEip.Status.IP, oldFipVip.Status.V4ip)
		}, 30*time.Second, 2*time.Second).Should(gomega.BeTrue(),
			"FIP DNAT rule should exist with old EIP and old InternalIP")
		gomega.Eventually(func() bool {
			return fipSnatRuleExists(vpcNatGwPodName, oldFipEip.Status.IP, oldFipVip.Status.V4ip)
		}, 30*time.Second, 2*time.Second).Should(gomega.BeTrue(),
			"FIP SNAT rule should exist with old EIP and old InternalIP")

		ginkgo.By("5. Updating FIP: changing both EIP and InternalIP simultaneously")
		fip = iptablesFIPClient.Get(fipName)
		modifiedFip := fip.DeepCopy()
		modifiedFip.Spec.EIP = newFipEipName
		modifiedFip.Spec.InternalIP = newFipVip.Status.V4ip
		iptablesFIPClient.PatchSync(fip, modifiedFip, nil, 2*time.Minute)

		ginkgo.By("6. Verifying old FIP iptables rules are removed")
		gomega.Eventually(func() bool {
			return fipDnatRuleExists(vpcNatGwPodName, oldFipEip.Status.IP, oldFipVip.Status.V4ip)
		}, 30*time.Second, 2*time.Second).Should(gomega.BeFalse(),
			"Old FIP DNAT rule should be removed after spec update")
		gomega.Eventually(func() bool {
			return fipSnatRuleExists(vpcNatGwPodName, oldFipEip.Status.IP, oldFipVip.Status.V4ip)
		}, 30*time.Second, 2*time.Second).Should(gomega.BeFalse(),
			"Old FIP SNAT rule should be removed after spec update")

		ginkgo.By("7. Verifying new FIP iptables rules exist")
		gomega.Eventually(func() bool {
			return fipDnatRuleExists(vpcNatGwPodName, newFipEip.Status.IP, newFipVip.Status.V4ip)
		}, 30*time.Second, 2*time.Second).Should(gomega.BeTrue(),
			"New FIP DNAT rule should exist after spec update")
		gomega.Eventually(func() bool {
			return fipSnatRuleExists(vpcNatGwPodName, newFipEip.Status.IP, newFipVip.Status.V4ip)
		}, 30*time.Second, 2*time.Second).Should(gomega.BeTrue(),
			"New FIP SNAT rule should exist after spec update")

		ginkgo.By("8. Verifying FIP Status reflects new values (dimension 2)")
		// Gateway replay can invalidate Ready after PatchSync returns. Check the
		// applied values and readiness together on each observation.
		gomega.Eventually(func() (*apiv1.IptablesFIPRule, error) {
			return iptablesFIPClient.IptablesFIPRuleInterface.Get(context.Background(), fipName, metav1.GetOptions{})
		}, 2*time.Minute, time.Second).Should(gomega.SatisfyAll(
			gomega.HaveField("Status.Ready", gomega.BeTrue()),
			gomega.HaveField("Status.NatGwDp", gomega.Equal(vpcNatGwName)),
			gomega.HaveField("Status.V4ip", gomega.Equal(newFipEip.Status.IP)),
			gomega.HaveField("Status.InternalIP", gomega.Equal(newFipVip.Status.V4ip)),
			gomega.HaveField("Labels", gomega.HaveKeyWithValue(util.EipV4IpLabel, newFipEip.Spec.V4ip)),
			gomega.HaveField("Annotations", gomega.HaveKeyWithValue(util.VpcEipAnnotation, newFipEip.Name)),
		), "the applied NAT status and EIP reference should converge after the spec update")

		// ===================== DNAT spec update =====================
		ginkgo.By("10. Creating VIPs for DNAT (old and new InternalIP)")
		oldDnatVipName := "old-dnat-vip-" + randomSuffix
		newDnatVipName := "new-dnat-vip-" + randomSuffix
		oldDnatVip := framework.MakeVip(f.Namespace.Name, oldDnatVipName, overlaySubnetName, "", "", "", nil)
		_ = vipClient.CreateSync(oldDnatVip)
		ginkgo.DeferCleanup(func() { vipClient.DeleteSync(oldDnatVipName) })
		oldDnatVip = vipClient.Get(oldDnatVipName)

		newDnatVip := framework.MakeVip(f.Namespace.Name, newDnatVipName, overlaySubnetName, "", "", "", nil)
		_ = vipClient.CreateSync(newDnatVip)
		ginkgo.DeferCleanup(func() { vipClient.DeleteSync(newDnatVipName) })
		newDnatVip = vipClient.Get(newDnatVipName)

		ginkgo.By("11. Creating EIPs for DNAT")
		dnatEipName := "dnat-eip-" + randomSuffix
		dnatEip := framework.MakeIptablesEIP(dnatEipName, "", "", "", vpcNatGwName, "", "")
		_ = iptablesEIPClient.CreateSync(dnatEip)
		ginkgo.DeferCleanup(func() { iptablesEIPClient.DeleteSync(dnatEipName) })
		dnatEip = iptablesEIPClient.Get(dnatEipName)

		dnatEip2Name := "dnat-eip2-" + randomSuffix
		dnatEip2 := framework.MakeIptablesEIP(dnatEip2Name, "", "", "", vpcNatGwName, "", "")
		_ = iptablesEIPClient.CreateSync(dnatEip2)
		ginkgo.DeferCleanup(func() { iptablesEIPClient.DeleteSync(dnatEip2Name) })
		dnatEip2 = iptablesEIPClient.Get(dnatEip2Name)

		ginkgo.By("12. Creating DNAT with old InternalIP and port 80->8080")
		dnatName := "dnat-update-" + randomSuffix
		dnat := framework.MakeIptablesDnatRule(dnatName, dnatEipName, "80", "tcp", oldDnatVip.Status.V4ip, "8080")
		_ = iptablesDnatRuleClient.CreateSync(dnat)
		ginkgo.DeferCleanup(func() { iptablesDnatRuleClient.DeleteSync(dnatName) })

		ginkgo.By("13. Verifying old DNAT iptables rule exists")
		gomega.Eventually(func() bool {
			return dnatRuleExists(vpcNatGwPodName, dnatEip.Status.IP, "80", "tcp", oldDnatVip.Status.V4ip, "8080")
		}, 30*time.Second, 2*time.Second).Should(gomega.BeTrue(),
			"DNAT rule should exist with old values")

		ginkgo.By("14. Updating DNAT: changing InternalIP and InternalPort")
		dnat = iptablesDnatRuleClient.Get(dnatName)
		modifiedDnat := dnat.DeepCopy()
		modifiedDnat.Spec.InternalIP = newDnatVip.Status.V4ip
		modifiedDnat.Spec.InternalPort = "9090"
		iptablesDnatRuleClient.PatchSync(dnat, modifiedDnat, nil, 2*time.Minute)

		ginkgo.By("15. Verifying old DNAT iptables rule is removed")
		gomega.Eventually(func() bool {
			return dnatRuleExists(vpcNatGwPodName, dnatEip.Status.IP, "80", "tcp", oldDnatVip.Status.V4ip, "8080")
		}, 30*time.Second, 2*time.Second).Should(gomega.BeFalse(),
			"Old DNAT rule should be removed after spec update")

		ginkgo.By("16. Verifying new DNAT iptables rule exists")
		gomega.Eventually(func() bool {
			return dnatRuleExists(vpcNatGwPodName, dnatEip.Status.IP, "80", "tcp", newDnatVip.Status.V4ip, "9090")
		}, 30*time.Second, 2*time.Second).Should(gomega.BeTrue(),
			"New DNAT rule should exist after spec update")

		ginkgo.By("17. Verifying DNAT Status reflects new values")
		gomega.Eventually(func() (*apiv1.IptablesDnatRule, error) {
			return iptablesDnatRuleClient.IptablesDnatRuleInterface.Get(context.Background(), dnatName, metav1.GetOptions{})
		}, 2*time.Minute, time.Second).Should(gomega.SatisfyAll(
			gomega.HaveField("Status.Ready", gomega.BeTrue()),
			gomega.HaveField("Status.NatGwDp", gomega.Equal(vpcNatGwName)),
			gomega.HaveField("Status.V4ip", gomega.Equal(dnatEip.Status.IP)),
			gomega.HaveField("Status.InternalIP", gomega.Equal(newDnatVip.Status.V4ip)),
			gomega.HaveField("Status.InternalPort", gomega.Equal("9090")),
			gomega.HaveField("Status.ExternalPort", gomega.Equal("80")),
			gomega.HaveField("Status.Protocol", gomega.Equal("tcp")),
			gomega.HaveField("Labels", gomega.HaveKeyWithValue(util.EipV4IpLabel, dnatEip.Spec.V4ip)),
			gomega.HaveField("Annotations", gomega.HaveKeyWithValue(util.VpcEipAnnotation, dnatEip.Name)),
		), "the applied NAT status and EIP reference should converge after the spec update")

		// --- DNAT second update: change EIP + ExternalPort + Protocol (identity side) ---
		ginkgo.By("17a. Updating DNAT: changing EIP to dnatEip2, ExternalPort, and Protocol (all identity fields)")
		dnat = iptablesDnatRuleClient.Get(dnatName)
		modifiedDnat2 := dnat.DeepCopy()
		modifiedDnat2.Spec.EIP = dnatEip2Name
		modifiedDnat2.Spec.ExternalPort = "443"
		modifiedDnat2.Spec.Protocol = "udp"
		iptablesDnatRuleClient.PatchSync(dnat, modifiedDnat2, nil, 2*time.Minute)

		ginkgo.By("17b. Verifying old DNAT rule (from first update) is removed")
		gomega.Eventually(func() bool {
			return dnatRuleExists(vpcNatGwPodName, dnatEip.Status.IP, "80", "tcp", newDnatVip.Status.V4ip, "9090")
		}, 30*time.Second, 2*time.Second).Should(gomega.BeFalse(),
			"Previous DNAT rule should be removed after identity change")

		ginkgo.By("17c. Verifying new DNAT rule with updated identity exists")
		gomega.Eventually(func() bool {
			return dnatRuleExists(vpcNatGwPodName, dnatEip2.Status.IP, "443", "udp", newDnatVip.Status.V4ip, "9090")
		}, 30*time.Second, 2*time.Second).Should(gomega.BeTrue(),
			"New DNAT rule should exist with new EIP, ExternalPort, Protocol")

		ginkgo.By("17d. Verifying DNAT Status reflects all new values")
		gomega.Eventually(func() (*apiv1.IptablesDnatRule, error) {
			return iptablesDnatRuleClient.IptablesDnatRuleInterface.Get(context.Background(), dnatName, metav1.GetOptions{})
		}, 2*time.Minute, time.Second).Should(gomega.SatisfyAll(
			gomega.HaveField("Status.Ready", gomega.BeTrue()),
			gomega.HaveField("Status.NatGwDp", gomega.Equal(vpcNatGwName)),
			gomega.HaveField("Status.V4ip", gomega.Equal(dnatEip2.Status.IP)),
			gomega.HaveField("Status.InternalIP", gomega.Equal(newDnatVip.Status.V4ip)),
			gomega.HaveField("Status.InternalPort", gomega.Equal("9090")),
			gomega.HaveField("Status.ExternalPort", gomega.Equal("443")),
			gomega.HaveField("Status.Protocol", gomega.Equal("udp")),
			gomega.HaveField("Labels", gomega.HaveKeyWithValue(util.EipV4IpLabel, dnatEip2.Spec.V4ip)),
			gomega.HaveField("Annotations", gomega.HaveKeyWithValue(util.VpcEipAnnotation, dnatEip2.Name)),
		), "the applied NAT status and EIP reference should converge after the spec update")

		// ===================== SNAT spec update =====================
		ginkgo.By("18. Creating EIPs for SNAT (old, new, and third)")
		oldSnatEipName := "old-snat-eip-" + randomSuffix
		newSnatEipName := "new-snat-eip-" + randomSuffix
		snatEip3Name := "snat-eip3-" + randomSuffix
		oldSnatEip := framework.MakeIptablesEIP(oldSnatEipName, "", "", "", vpcNatGwName, "", "")
		_ = iptablesEIPClient.CreateSync(oldSnatEip)
		ginkgo.DeferCleanup(func() { iptablesEIPClient.DeleteSync(oldSnatEipName) })
		oldSnatEip = iptablesEIPClient.Get(oldSnatEipName)

		newSnatEip := framework.MakeIptablesEIP(newSnatEipName, "", "", "", vpcNatGwName, "", "")
		_ = iptablesEIPClient.CreateSync(newSnatEip)
		ginkgo.DeferCleanup(func() { iptablesEIPClient.DeleteSync(newSnatEipName) })
		newSnatEip = iptablesEIPClient.Get(newSnatEipName)

		snatEip3 := framework.MakeIptablesEIP(snatEip3Name, "", "", "", vpcNatGwName, "", "")
		_ = iptablesEIPClient.CreateSync(snatEip3)
		ginkgo.DeferCleanup(func() { iptablesEIPClient.DeleteSync(snatEip3Name) })
		snatEip3 = iptablesEIPClient.Get(snatEip3Name)

		ginkgo.By("19. Creating SNAT with old EIP and CIDR 10.0.6.0/25")
		snatName := "snat-update-" + randomSuffix
		oldSnatCIDR := "10.0.6.0/25"
		newSnatCIDR := "10.0.6.128/25"
		snat := framework.MakeIptablesSnatRule(snatName, oldSnatEipName, oldSnatCIDR)
		_ = iptablesSnatRuleClient.CreateSync(snat)
		ginkgo.DeferCleanup(func() { iptablesSnatRuleClient.DeleteSync(snatName) })

		ginkgo.By("20. Verifying old SNAT iptables rule exists")
		gomega.Eventually(func() bool {
			return snatRuleExists(vpcNatGwPodName, oldSnatEip.Status.IP, oldSnatCIDR)
		}, 30*time.Second, 2*time.Second).Should(gomega.BeTrue(),
			"SNAT rule should exist with old EIP and old CIDR")

		ginkgo.By("21. Updating SNAT: changing both EIP and InternalCIDR")
		snat = iptablesSnatRuleClient.Get(snatName)
		modifiedSnat := snat.DeepCopy()
		modifiedSnat.Spec.EIP = newSnatEipName
		modifiedSnat.Spec.InternalCIDR = newSnatCIDR
		iptablesSnatRuleClient.PatchSync(snat, modifiedSnat, nil, 2*time.Minute)

		ginkgo.By("22. Verifying old SNAT iptables rule is removed")
		gomega.Eventually(func() bool {
			return snatRuleExists(vpcNatGwPodName, oldSnatEip.Status.IP, oldSnatCIDR)
		}, 30*time.Second, 2*time.Second).Should(gomega.BeFalse(),
			"Old SNAT rule should be removed after spec update")

		ginkgo.By("23. Verifying new SNAT iptables rule exists")
		gomega.Eventually(func() bool {
			return snatRuleExists(vpcNatGwPodName, newSnatEip.Status.IP, newSnatCIDR)
		}, 30*time.Second, 2*time.Second).Should(gomega.BeTrue(),
			"New SNAT rule should exist after spec update")

		ginkgo.By("24. Verifying SNAT Status reflects new values")
		gomega.Eventually(func() (*apiv1.IptablesSnatRule, error) {
			return iptablesSnatRuleClient.IptablesSnatRuleInterface.Get(context.Background(), snatName, metav1.GetOptions{})
		}, 2*time.Minute, time.Second).Should(gomega.SatisfyAll(
			gomega.HaveField("Status.Ready", gomega.BeTrue()),
			gomega.HaveField("Status.NatGwDp", gomega.Equal(vpcNatGwName)),
			gomega.HaveField("Status.V4ip", gomega.Equal(newSnatEip.Status.IP)),
			gomega.HaveField("Status.InternalCIDR", gomega.Equal(newSnatCIDR)),
			gomega.HaveField("Labels", gomega.HaveKeyWithValue(util.EipV4IpLabel, newSnatEip.Spec.V4ip)),
			gomega.HaveField("Annotations", gomega.HaveKeyWithValue(util.VpcEipAnnotation, newSnatEip.Name)),
		), "the applied NAT status and EIP reference should converge after the spec update")

		// --- SNAT second update: change only EIP, keep InternalCIDR unchanged ---
		ginkgo.By("24a. Updating SNAT: changing only EIP, keeping InternalCIDR=" + newSnatCIDR)
		snat = iptablesSnatRuleClient.Get(snatName)
		modifiedSnat2 := snat.DeepCopy()
		modifiedSnat2.Spec.EIP = snatEip3Name
		iptablesSnatRuleClient.PatchSync(snat, modifiedSnat2, nil, 2*time.Minute)

		ginkgo.By("24b. Verifying old SNAT rule (newSnatEip + newSnatCIDR) is removed")
		gomega.Eventually(func() bool {
			return snatRuleExists(vpcNatGwPodName, newSnatEip.Status.IP, newSnatCIDR)
		}, 30*time.Second, 2*time.Second).Should(gomega.BeFalse(),
			"Previous SNAT rule should be removed after EIP-only change")

		ginkgo.By("24c. Verifying new SNAT rule with third EIP exists")
		gomega.Eventually(func() bool {
			return snatRuleExists(vpcNatGwPodName, snatEip3.Status.IP, newSnatCIDR)
		}, 30*time.Second, 2*time.Second).Should(gomega.BeTrue(),
			"New SNAT rule should exist with third EIP and same CIDR")

		ginkgo.By("24d. Verifying SNAT Status and labels reflect third EIP")
		gomega.Eventually(func() (*apiv1.IptablesSnatRule, error) {
			return iptablesSnatRuleClient.IptablesSnatRuleInterface.Get(context.Background(), snatName, metav1.GetOptions{})
		}, 2*time.Minute, time.Second).Should(gomega.SatisfyAll(
			gomega.HaveField("Status.Ready", gomega.BeTrue()),
			gomega.HaveField("Status.NatGwDp", gomega.Equal(vpcNatGwName)),
			gomega.HaveField("Status.V4ip", gomega.Equal(snatEip3.Status.IP)),
			gomega.HaveField("Status.InternalCIDR", gomega.Equal(newSnatCIDR)),
			gomega.HaveField("Labels", gomega.HaveKeyWithValue(util.EipV4IpLabel, snatEip3.Spec.V4ip)),
			gomega.HaveField("Annotations", gomega.HaveKeyWithValue(util.VpcEipAnnotation, snatEip3.Name)),
		), "the applied NAT status and EIP reference should converge after the spec update")
	})

	framework.ConformanceIt("[7] SHARED_SNAT rules are ordered by longest-prefix-first", func() {
		// When multiple IptablesSnatRule share overlapping CIDRs, iptables evaluates
		// SHARED_SNAT rules top-down (first-match wins). A less-specific rule (e.g.,
		// /16) placed before a more-specific one (e.g., /24) would shadow the /24,
		// producing the wrong SNAT source IP. The NAT gateway script therefore
		// inserts each new rule at a position computed from existing prefix lengths
		// so the chain is kept sorted by descending prefix length.
		f.SkipVersionPriorTo(1, 18, "Longest-prefix-first SNAT ordering was introduced in v1.18")

		overlaySubnetV4Cidr := "10.0.7.0/24"
		overlaySubnetV4Gw := "10.0.7.1"
		lanIP := "10.0.7.254"
		setupVpcNatGwTestEnvironment(
			f, dockerExtNet1Network, attachNetClient,
			subnetClient, vpcClient, vpcNatGwClient,
			vpcName, overlaySubnetName, vpcNatGwName, "",
			overlaySubnetV4Cidr, overlaySubnetV4Gw, lanIP,
			dockerExtNet1Name, networkAttachDefName, net1NicName,
			externalSubnetProvider,
			true, nil,
			"", // gwNamespace: use default (PodNamespace)
			0,
		)
		vpcNatGwPodName := getNatGwPodName(f, vpcNatGwName, "")

		randomSuffix := framework.RandomSuffix()
		// Use CIDRs that are unrelated to any real subnet; they only drive the
		// iptables -s match, so the SNAT rule works regardless of whether pods
		// actually exist in these ranges. The three CIDRs are chosen so each
		// strictly contains the next one, making ordering observable.
		cidr16 := "172.31.0.0/16"
		cidr20 := "172.31.0.0/20"
		cidr24 := "172.31.0.0/24"

		eip16Name := "order-eip-16-" + randomSuffix
		eip20Name := "order-eip-20-" + randomSuffix
		eip24Name := "order-eip-24-" + randomSuffix
		snat16Name := "order-snat-16-" + randomSuffix
		snat20Name := "order-snat-20-" + randomSuffix
		snat24Name := "order-snat-24-" + randomSuffix

		ginkgo.By("Creating three EIPs for overlapping SNAT rules")
		eip16 := framework.MakeIptablesEIP(eip16Name, "", "", "", vpcNatGwName, "", "")
		_ = iptablesEIPClient.CreateSync(eip16)
		ginkgo.DeferCleanup(func() { iptablesEIPClient.DeleteSync(eip16Name) })
		eip16 = iptablesEIPClient.Get(eip16Name)

		eip20 := framework.MakeIptablesEIP(eip20Name, "", "", "", vpcNatGwName, "", "")
		_ = iptablesEIPClient.CreateSync(eip20)
		ginkgo.DeferCleanup(func() { iptablesEIPClient.DeleteSync(eip20Name) })
		eip20 = iptablesEIPClient.Get(eip20Name)

		eip24 := framework.MakeIptablesEIP(eip24Name, "", "", "", vpcNatGwName, "", "")
		_ = iptablesEIPClient.CreateSync(eip24)
		ginkgo.DeferCleanup(func() { iptablesEIPClient.DeleteSync(eip24Name) })
		eip24 = iptablesEIPClient.Get(eip24Name)

		// Create rules in the worst order for iptables first-match semantics:
		// broadest first, then increasingly specific. Without prefix-based
		// ordering the /16 would sit at the top and shadow the /20 and /24.
		ginkgo.By("Creating SNAT rule with CIDR " + cidr16 + " (broadest) first")
		snat16 := framework.MakeIptablesSnatRule(snat16Name, eip16Name, cidr16)
		_ = iptablesSnatRuleClient.CreateSync(snat16)
		ginkgo.DeferCleanup(func() { iptablesSnatRuleClient.DeleteSync(snat16Name) })
		gomega.Eventually(func() bool {
			return snatRuleExists(vpcNatGwPodName, eip16.Status.IP, cidr16)
		}, 30*time.Second, 2*time.Second).Should(gomega.BeTrue(),
			"broadest SNAT rule should be installed")

		ginkgo.By("Creating SNAT rule with CIDR " + cidr20)
		snat20 := framework.MakeIptablesSnatRule(snat20Name, eip20Name, cidr20)
		_ = iptablesSnatRuleClient.CreateSync(snat20)
		ginkgo.DeferCleanup(func() { iptablesSnatRuleClient.DeleteSync(snat20Name) })
		gomega.Eventually(func() bool {
			return snatRuleExists(vpcNatGwPodName, eip20.Status.IP, cidr20)
		}, 30*time.Second, 2*time.Second).Should(gomega.BeTrue(),
			"mid-prefix SNAT rule should be installed")

		ginkgo.By("Creating SNAT rule with CIDR " + cidr24 + " (most specific) last")
		snat24 := framework.MakeIptablesSnatRule(snat24Name, eip24Name, cidr24)
		_ = iptablesSnatRuleClient.CreateSync(snat24)
		ginkgo.DeferCleanup(func() { iptablesSnatRuleClient.DeleteSync(snat24Name) })
		gomega.Eventually(func() bool {
			return snatRuleExists(vpcNatGwPodName, eip24.Status.IP, cidr24)
		}, 30*time.Second, 2*time.Second).Should(gomega.BeTrue(),
			"most-specific SNAT rule should be installed")

		ginkgo.By("Verifying SHARED_SNAT chain is ordered /24 -> /20 -> /16")
		gomega.Eventually(func() bool {
			p24 := snatRulePosition(vpcNatGwPodName, eip24.Status.IP, cidr24)
			p20 := snatRulePosition(vpcNatGwPodName, eip20.Status.IP, cidr20)
			p16 := snatRulePosition(vpcNatGwPodName, eip16.Status.IP, cidr16)
			framework.Logf("SHARED_SNAT positions: /24=%d /20=%d /16=%d", p24, p20, p16)
			return p24 > 0 && p20 > 0 && p16 > 0 && p24 < p20 && p20 < p16
		}, 30*time.Second, 2*time.Second).Should(gomega.BeTrue(),
			"more-specific SNAT rules must appear before less-specific ones in SHARED_SNAT")

		ginkgo.By("Removing the middle (/20) rule and verifying remaining order /24 -> /16 is preserved")
		iptablesSnatRuleClient.DeleteSync(snat20Name)
		gomega.Eventually(func() bool {
			return !snatRuleExists(vpcNatGwPodName, eip20.Status.IP, cidr20)
		}, 30*time.Second, 2*time.Second).Should(gomega.BeTrue(),
			"/20 SNAT rule should be removed")
		gomega.Eventually(func() bool {
			p24 := snatRulePosition(vpcNatGwPodName, eip24.Status.IP, cidr24)
			p16 := snatRulePosition(vpcNatGwPodName, eip16.Status.IP, cidr16)
			return p24 > 0 && p16 > 0 && p24 < p16
		}, 30*time.Second, 2*time.Second).Should(gomega.BeTrue(),
			"remaining SNAT rules must retain longest-prefix-first ordering after deletion")

		// Bare-IP InternalCIDR (e.g., "10.0.0.5" without "/len") is a supported
		// input shape per validateSnatRule in vpc_nat_gw_nat.go. iptables normalizes
		// it to /32 in iptables-save output, so the host rule must sort before the
		// /24 rule (most specific first).
		//
		// The chosen IP has a small leading octet (10) on purpose. If the shell
		// extracts new_prefix via `${internalCIDR##*/}` on a bare IP (the original
		// bug), awk parses "10.0.0.5" as 10, so existing /16 and /24 rules all
		// satisfy `existing_prefix >= 10` and the host rule ends up at the tail of
		// the chain (shadowed). A bare IP with a large leading octet such as
		// 172.31.0.5 would be parsed as ~172 by awk and accidentally sort first,
		// masking the regression — hence 10.0.0.5 here.
		ginkgo.By("Creating a host SNAT rule with bare IPv4 InternalCIDR")
		eipHostName := "order-eip-host-" + randomSuffix
		snatHostName := "order-snat-host-" + randomSuffix
		bareHostIP := "10.0.0.5"
		normalizedHostCIDR := bareHostIP + "/32"
		eipHost := framework.MakeIptablesEIP(eipHostName, "", "", "", vpcNatGwName, "", "")
		_ = iptablesEIPClient.CreateSync(eipHost)
		ginkgo.DeferCleanup(func() { iptablesEIPClient.DeleteSync(eipHostName) })
		eipHost = iptablesEIPClient.Get(eipHostName)

		snatHost := framework.MakeIptablesSnatRule(snatHostName, eipHostName, bareHostIP)
		_ = iptablesSnatRuleClient.CreateSync(snatHost)
		ginkgo.DeferCleanup(func() { iptablesSnatRuleClient.DeleteSync(snatHostName) })
		gomega.Eventually(func() bool {
			return snatRuleExists(vpcNatGwPodName, eipHost.Status.IP, normalizedHostCIDR)
		}, 30*time.Second, 2*time.Second).Should(gomega.BeTrue(),
			"host SNAT rule should be installed and normalized to /32 in iptables")

		ginkgo.By("Verifying bare-IP host rule sorts before the /24 rule (treated as /32)")
		gomega.Eventually(func() bool {
			pHost := snatRulePosition(vpcNatGwPodName, eipHost.Status.IP, normalizedHostCIDR)
			p24 := snatRulePosition(vpcNatGwPodName, eip24.Status.IP, cidr24)
			p16 := snatRulePosition(vpcNatGwPodName, eip16.Status.IP, cidr16)
			framework.Logf("SHARED_SNAT positions: host=%d /24=%d /16=%d", pHost, p24, p16)
			return pHost > 0 && p24 > 0 && p16 > 0 && pHost < p24 && p24 < p16
		}, 30*time.Second, 2*time.Second).Should(gomega.BeTrue(),
			"bare-IP SNAT rule must be treated as /32 and sort before less-specific rules")
	})
})

func init() {
	klog.SetOutput(ginkgo.GinkgoWriter)

	// Register flags.
	config.CopyFlags(config.Flags, flag.CommandLine)
	k8sframework.RegisterCommonFlags(flag.CommandLine)
	k8sframework.RegisterClusterFlags(flag.CommandLine)
}

func TestE2E(t *testing.T) {
	k8sframework.AfterReadingAllFlags(&k8sframework.TestContext)
	e2e.RunE2ETests(t)
}

func TestNatGwVipPolicyRouteNextHops(t *testing.T) {
	// Lines as printed by ovn-nbctl lr-policy-list
	tests := []struct {
		name string
		line string
		want []string
	}{
		{name: "policy with BFD sessions", line: "     29200                             ip4.src == 10.0.7.0/24         reroute                  10.0.7.3               bfd", want: []string{"10.0.7.3"}},
		{name: "ECMP policy", line: "     29210                             ip4.dst == 10.96.0.10         reroute                  10.0.7.3, 10.0.7.2", want: []string{"10.0.7.2", "10.0.7.3"}},
		{name: "drop policy", line: "     29190                             ip4.src == 10.0.7.0/24            drop"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gomega.NewWithT(t).Expect(natGwVipPolicyRouteNextHops(tt.line)).To(gomega.Equal(tt.want))
		})
	}
}
