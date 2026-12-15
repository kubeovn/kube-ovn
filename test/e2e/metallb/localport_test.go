package kubevirt

import (
	"context"
	"net"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/kubeovn/kube-ovn/pkg/util"
	"github.com/kubeovn/kube-ovn/test/e2e/framework"
	"github.com/kubeovn/kube-ovn/test/e2e/framework/docker"
	"github.com/kubeovn/kube-ovn/test/e2e/framework/kind"
)

const localportInterface = "mlb0"

type localportTestEnvironment struct {
	f                   *framework.Framework
	nodes               map[string]*kind.Node
	names               []string
	macs                map[string]string
	service             *corev1.Service
	containerID         string
	clientIPv4          string
	clientIPv6          string
	clusterName         string
	providerNetworkName string
}

func (t *localportTestEnvironment) createService(deployName, serviceName, subnetName, ipPoolName string, annotations map[string]string) *corev1.Service {
	podLabels := map[string]string{"app": "localport-lb"}
	deploy := framework.MakeDeployment(deployName, 2, podLabels, annotations, "backend", framework.AgnhostImage, "")
	deploy.Spec.Template.Spec.Affinity = &corev1.Affinity{
		PodAntiAffinity: &corev1.PodAntiAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{
				LabelSelector: &metav1.LabelSelector{MatchLabels: podLabels},
				TopologyKey:   "kubernetes.io/hostname",
			}},
		},
	}
	deploy.Spec.Template.Spec.Containers[0].Args = []string{"netexec", "--http-port", "80"}
	_ = t.f.DeploymentClient().CreateSync(deploy)

	service := framework.MakeService(serviceName, corev1.ServiceTypeLoadBalancer, nil, podLabels, []corev1.ServicePort{{
		Name: "http", Port: 80, TargetPort: intstr.FromInt(80), Protocol: corev1.ProtocolTCP,
	}}, "")
	service.Annotations = map[string]string{
		util.ServiceExternalIPFromSubnetAnnotation: subnetName,
		"metallb.io/address-pool":                  ipPoolName,
	}
	switch {
	case t.f.IsDual():
		service.Spec.IPFamilyPolicy = new(corev1.IPFamilyPolicyPreferDualStack)
		service.Spec.IPFamilies = []corev1.IPFamily{corev1.IPv4Protocol, corev1.IPv6Protocol}
	case t.f.IsIPv6():
		service.Spec.IPFamilyPolicy = new(corev1.IPFamilyPolicySingleStack)
		service.Spec.IPFamilies = []corev1.IPFamily{corev1.IPv6Protocol}
	default:
		service.Spec.IPFamilyPolicy = new(corev1.IPFamilyPolicySingleStack)
		service.Spec.IPFamilies = []corev1.IPFamily{corev1.IPv4Protocol}
	}
	service.Spec.ExternalTrafficPolicy = corev1.ServiceExternalTrafficPolicyTypeLocal
	expectedIngress := 1
	if t.f.IsDual() {
		expectedIngress = 2
	}
	service = t.f.ServiceClient().CreateSync(service, func(s *corev1.Service) (bool, error) {
		return len(s.Status.LoadBalancer.Ingress) == expectedIngress, nil
	}, "LoadBalancer addresses should be allocated")
	if t.f.IsDual() {
		families := map[string]bool{}
		for _, ingress := range service.Status.LoadBalancer.Ingress {
			families[util.CheckProtocol(ingress.IP)] = true
		}
		framework.ExpectEqual(families, map[string]bool{"IPv4": true, "IPv6": true})
	}
	t.service = service
	return service
}

func (t *localportTestEnvironment) waitInterface(nodeName string) {
	ginkgo.GinkgoHelper()
	var mac string
	exec := func(cmd ...string) (string, error) {
		output, stderr, err := t.nodes[nodeName].Exec(cmd...)
		if err != nil {
			framework.Logf("Checking speaker interface on node %s: %v (%s)", nodeName, err, stderr)
		}
		return strings.TrimSpace(string(output)), err
	}
	framework.WaitUntil(time.Second, time.Minute, func(ctx context.Context) (bool, error) {
		node, err := t.f.ClientSet.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
		if err != nil {
			framework.ExpectNoError(err, "getting node %s", nodeName)
		}
		if node.Labels[util.ExternalLBReadyLabel(localportInterface)] != "true" {
			return false, nil
		}
		output, err := exec("ip", "-o", "addr", "show", "dev", localportInterface)
		if err != nil || output != "" {
			return false, nil
		}
		settings := map[string]string{}
		if !t.f.IsIPv6() {
			settings["ipv4/conf/mlb0/arp_ignore"] = "8"
			settings["ipv4/conf/mlb0/proxy_arp"] = "0"
			settings["ipv4/conf/mlb0/proxy_arp_pvlan"] = "0"
			settings["ipv4/conf/mlb0/forwarding"] = "0"
		}
		if !t.f.IsIPv4() {
			settings["ipv6/conf/mlb0/proxy_ndp"] = "0"
		}
		for name, expected := range settings {
			output, err = exec("cat", "/proc/sys/net/"+name)
			if err != nil || output != expected {
				return false, nil
			}
		}
		output, err = exec("ip", "-d", "link", "show", "dev", localportInterface)
		if err != nil || !strings.Contains(output, "addrgenmode none") {
			return false, nil
		}
		mac, err = exec("cat", "/sys/class/net/mlb0/address")
		return err == nil && mac != "", nil
	}, "addressless protected speaker interface on "+nodeName)
	if previous := t.macs[nodeName]; previous != "" {
		framework.ExpectEqual(mac, previous, "speaker MAC should survive repair on "+nodeName)
	}
	for other, existing := range t.macs {
		if other != nodeName {
			framework.ExpectNotEqual(mac, existing, "speaker MACs must be unique across nodes")
		}
	}
	t.macs[nodeName] = mac
}

func (t *localportTestEnvironment) waitAllInterfaces() {
	ginkgo.GinkgoHelper()
	for name := range t.nodes {
		t.waitInterface(name)
	}
}

func (t *localportTestEnvironment) waitInterfaceRemoved(nodeName string) {
	ginkgo.GinkgoHelper()
	framework.WaitUntil(time.Second, time.Minute, func(ctx context.Context) (bool, error) {
		node, err := t.f.ClientSet.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		output, stderr, err := t.nodes[nodeName].Exec("find", "/sys/class/net", "-maxdepth", "1", "-name", localportInterface)
		if err != nil {
			framework.ExpectNoError(err, "checking speaker interface on node %s: %s", nodeName, stderr)
		}
		return len(output) == 0 && node.Labels[util.ExternalLBReadyLabel(localportInterface)] == "", nil
	}, "speaker interface and readiness label removed from "+nodeName)
}

func (t *localportTestEnvironment) checkLogicalPort(subnetName string, present bool) {
	ginkgo.GinkgoHelper()
	name := util.ExternalLBLocalPortName(subnetName)
	framework.WaitUntil(time.Second, time.Minute, func(_ context.Context) (bool, error) {
		output, stderr, err := framework.NBExec("ovn-nbctl", "--bare", "--columns=name", "find", "Logical_Switch_Port", "name="+name)
		framework.ExpectNoError(err, "%s", stderr)
		return (strings.TrimSpace(string(output)) == name) == present, nil
	}, "shared localport presence should match the subnet mode")
	if present {
		for column, expected := range map[string]string{"type": "localport", "addresses": "[unknown]", "options:localnet-neighbor-discovery-only": "true"} {
			output, stderr, err := framework.NBExec("ovn-nbctl", "get", "Logical_Switch_Port", name, column)
			framework.ExpectNoError(err, "%s", stderr)
			framework.ExpectEqual(strings.Trim(strings.TrimSpace(string(output)), "\""), expected)
		}
	}
}

func (t *localportTestEnvironment) checkBackendlessTraffic(nodeName, subnetName string) {
	ginkgo.GinkgoHelper()
	vips := t.vipAddresses()
	passed := false
	defer func() {
		if !passed {
			for _, vip := range vips {
				family := "4"
				if util.CheckProtocol(vip) == "IPv6" {
					family = "6"
				}
				_, stderr, err := docker.Exec(t.containerID, nil, "ip", "-"+family, "neigh", "show", "to", vip)
				if err != nil {
					framework.Logf("Reading the neighbor entry for %s after failure: %v (%s)", vip, err, stderr)
				}
			}
			flows, stderr, err := framework.SBExec("ovn-sbctl", "--timeout=5", "lflow-list", subnetName)
			if err != nil {
				framework.Logf("Reading logical flows for %s after failure: %v (%s)", subnetName, err, stderr)
			} else {
				framework.Logf("Logical flows for %s after failure:\n%s", subnetName, flows)
			}
		}
	}()
	// This scenario tests fresh ARP resolution and remote backend access.
	// The earlier Local-policy handoff already tests an existing neighbor.
	for _, vip := range vips {
		family, prefixLen := "4", "32"
		if util.CheckProtocol(vip) == "IPv6" {
			family, prefixLen = "6", "128"
		}
		_, stderr, err := docker.Exec(t.containerID, nil, "ip", "-"+family, "neigh", "flush", "to", vip+"/"+prefixLen)
		framework.ExpectNoError(err, "refreshing the test client's neighbor entry for %s: %s", vip, stderr)
	}
	framework.ExpectEqual(t.checkTraffic(), nodeName)
	passed = true
}

func (t *localportTestEnvironment) vipAddresses() []string {
	vips := make([]string, 0, len(t.service.Status.LoadBalancer.Ingress))
	for _, ingress := range t.service.Status.LoadBalancer.Ingress {
		vips = append(vips, ingress.IP)
	}
	framework.ExpectNotEmpty(vips, "service should have at least one VIP")
	return vips
}

func (t *localportTestEnvironment) checkTraffic() string {
	ginkgo.GinkgoHelper()
	vips := t.vipAddresses()
	var vipNode string
	// The legacy helper identifies the leader by its physical NIC MAC. This
	// mode uses an independent MAC, so verify the leader and local backend here.
	for _, vip := range vips {
		checkReachable(t.f, t.containerID, t.clientIPv4, t.clientIPv6, vip, "80", t.clusterName, true, false)
	}
	framework.WaitUntil(time.Second, time.Minute, func(_ context.Context) (bool, error) {
		statuses, err := t.f.MetallbClientSet.ListServiceL2Statuses()
		if err != nil {
			framework.Logf("Listing MetalLB ServiceL2Statuses: %v", err)
			return false, nil
		}
		var announcingNodes []string
		for _, status := range statuses.Items {
			if status.Status.ServiceNamespace == t.f.Namespace.Name && status.Status.ServiceName == t.service.Name {
				announcingNodes = append(announcingNodes, status.Status.Node)
			}
		}
		if len(announcingNodes) != 1 || t.macs[announcingNodes[0]] == "" {
			return false, nil
		}
		vipNode = announcingNodes[0]
		for _, vip := range vips {
			output, stderr, err := docker.Exec(t.containerID, nil, "ip", "neigh", "show", vip)
			if err != nil {
				framework.Logf("Reading the neighbor entry for %s: %v (%s)", vip, err, stderr)
				return false, nil
			}
			if !strings.Contains(string(output), "lladdr "+t.macs[vipNode]+" ") {
				return false, nil
			}
		}
		return true, nil
	}, "external client should learn the single announcing speaker's MAC")
	for _, vip := range vips {
		framework.WaitUntil(time.Second, time.Minute, func(ctx context.Context) (bool, error) {
			address := net.JoinHostPort(vip, "80")
			output, stderr, err := docker.Exec(t.containerID, nil, "curl", "-q", "-sf", "--connect-timeout", "2", "--max-time", "2", address+"/hostname")
			if err != nil {
				framework.Logf("Checking the backend for %s: %v (%s)", vip, err, stderr)
				return false, nil
			}
			backend, err := t.f.ClientSet.CoreV1().Pods(t.f.Namespace.Name).Get(ctx, strings.TrimSpace(string(output)), metav1.GetOptions{})
			if err != nil {
				framework.Logf("Getting the backend pod %q: %v", output, err)
				return false, nil
			}
			return t.service.Spec.ExternalTrafficPolicy == corev1.ServiceExternalTrafficPolicyTypeCluster || backend.Spec.NodeName == vipNode, nil
		}, "backend selection should respect ExternalTrafficPolicy")
		waitUnderlayServiceFlowCleaned(t.names, t.providerNetworkName, vip, 80, 30*time.Second)
	}
	return vipNode
}

func (t *localportTestEnvironment) checkRecovery(nodeName string) {
	ginkgo.GinkgoHelper()
	families := map[string]bool{}
	for _, vip := range t.vipAddresses() {
		families[util.CheckProtocol(vip)] = true
	}
	ginkgo.By("Removing accidentally assigned speaker addresses")
	for protocol := range families {
		address := "198.51.100.254/32"
		if protocol == "IPv6" {
			address = "2001:db8:ffff::ffff/128"
		}
		_, stderr, err := t.nodes[nodeName].Exec("ip", "addr", "add", address, "dev", localportInterface)
		framework.ExpectNoError(err, "%s", stderr)
	}
	t.waitInterface(nodeName)
	t.checkTraffic()

	ginkgo.By("Recreating a deleted OVS internal port with the same MAC")
	pods, err := t.f.ClientSet.CoreV1().Pods(framework.KubeOvnNamespace).List(context.Background(), metav1.ListOptions{
		LabelSelector: "app=ovs", FieldSelector: "spec.nodeName=" + nodeName,
	})
	framework.ExpectNoError(err)
	framework.ExpectHaveLen(pods.Items, 1)
	_, stderr, err := framework.KubectlExec(framework.KubeOvnNamespace, pods.Items[0].Name, "ovs-vsctl", "--if-exists", "del-port", "br-int", localportInterface)
	framework.ExpectNoError(err, "%s", stderr)
	t.waitInterface(nodeName)
	t.checkTraffic()

	ginkgo.By("Preserving the interfaces and their MACs across a CNI daemon restart")
	client := t.f.DaemonSetClientNS(framework.KubeOvnNamespace)
	client.RestartSync(client.Get("kube-ovn-cni"))
	t.waitAllInterfaces()
	t.checkTraffic()
}

func (t *localportTestEnvironment) checkProviderExclusion(nodeName string) {
	ginkgo.GinkgoHelper()
	ginkgo.By("Withdrawing the speaker interface on an excluded provider node")
	client := t.f.ProviderNetworkClient()
	original := client.Get(t.providerNetworkName)
	modified := original.DeepCopy()
	modified.Spec.ExcludeNodes = append(modified.Spec.ExcludeNodes, nodeName)
	client.Patch(original, modified)
	defer func() {
		ginkgo.By("Restoring the provider node and its speaker interface")
		current := client.Get(t.providerNetworkName)
		restored := current.DeepCopy()
		restored.Spec.ExcludeNodes = original.Spec.ExcludeNodes
		// The restore patch is accepted by the API, and waitInterface below
		// observes the controller's actual recovery result. Waiting for a
		// ResourceVersion change is racy here because restoring the original
		// exclusion can leave the provider network status unchanged.
		client.Patch(current, restored)
		t.waitInterface(nodeName)
		t.checkTraffic()
	}()
	t.waitInterfaceRemoved(nodeName)
	t.checkTraffic()
}

func (t *localportTestEnvironment) allowSpeakerOnBackendlessNode(backends []corev1.Pod) string {
	ginkgo.GinkgoHelper()
	var nodeName string
	for _, name := range t.names {
		if name != backends[0].Spec.NodeName && name != backends[1].Spec.NodeName {
			nodeName = name
			break
		}
	}
	framework.ExpectNotEmpty(nodeName, "Cluster-policy coverage requires a node without a backend")
	nodes := t.f.ClientSet.CoreV1().Nodes()
	node, err := nodes.Get(context.Background(), nodeName, metav1.GetOptions{})
	framework.ExpectNoError(err)
	if value, excluded := node.Labels[corev1.LabelNodeExcludeBalancers]; excluded {
		// Kind excludes control-plane nodes from external load balancers.
		ginkgo.DeferCleanup(func() {
			framework.ExpectNoError(util.PatchLabels(nodes, nodeName, util.KVPatch{corev1.LabelNodeExcludeBalancers: value}))
		})
		framework.ExpectNoError(util.PatchLabels(nodes, nodeName, util.KVPatch{corev1.LabelNodeExcludeBalancers: nil}))
	}
	return nodeName
}
