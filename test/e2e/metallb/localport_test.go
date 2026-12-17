package kubevirt

import (
	"context"
	"encoding/json"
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
	framework.WaitUntil(time.Second, time.Minute, func(_ context.Context) (bool, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		node, err := t.f.ClientSet.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
		if err != nil {
			return false, nil
		}
		if node.Labels[util.ExternalLBReadyLabel(localportInterface)] != "true" {
			return false, nil
		}
		output, err := exec("ip", "-j", "address", "show", "dev", localportInterface)
		if err != nil {
			return false, nil
		}
		var links []struct {
			Addresses []struct {
				Family    string `json:"family"`
				Local     string `json:"local"`
				PrefixLen int    `json:"prefixlen"`
				Scope     string `json:"scope"`
			} `json:"addr_info"`
		}
		if err := json.Unmarshal([]byte(output), &links); err != nil {
			return false, nil
		}
		addressCount := 0
		for _, link := range links {
			for _, address := range link.Addresses {
				addressCount++
				if !t.f.HasIPv6() || address.Family != "inet6" || address.Scope != "link" ||
					address.PrefixLen != 64 || !strings.HasPrefix(address.Local, "fe80:") {
					return false, nil
				}
			}
		}
		expectedAddresses := 0
		if t.f.HasIPv6() {
			expectedAddresses = 1
		}
		if addressCount != expectedAddresses {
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
	}, "service-addressless protected speaker interface on "+nodeName)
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
	framework.WaitUntil(time.Second, time.Minute, func(_ context.Context) (bool, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		node, err := t.f.ClientSet.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
		if err != nil {
			return false, nil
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
			// Trigger neighbor discovery without making reachability part of
			// the announcement wait. The connection may time out until the
			// chosen speaker has installed the VIP on its localport.
			address := net.JoinHostPort(vip, "80")
			_, _, _ = docker.Exec(t.containerID, nil, "curl", "-q", "-s", "-g", "--connect-timeout", "1", "--max-time", "1", address)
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
		checkReachable(t.f, t.containerID, t.clientIPv4, t.clientIPv6, vip, "80", t.clusterName, true, false)
	}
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

func (t *localportTestEnvironment) waitReachable() {
	ginkgo.GinkgoHelper()
	for _, vip := range t.vipAddresses() {
		family, prefixLen := "4", "32"
		if util.CheckProtocol(vip) == "IPv6" {
			family, prefixLen = "6", "128"
		}
		_, _, _ = docker.Exec(t.containerID, nil, "ip", "-"+family, "neigh", "flush", "to", vip+"/"+prefixLen)
		address := net.JoinHostPort(vip, "80")
		framework.WaitUntil(2*time.Second, 3*time.Minute, func(_ context.Context) (bool, error) {
			_, _, err := docker.Exec(t.containerID, nil, "curl", "-q", "-s", "-g", "--connect-timeout", "2", "--max-time", "2", address+"/hostname")
			return err == nil, nil
		}, "health probe should be reachable for "+vip)
		checkReachable(t.f, t.containerID, t.clientIPv4, t.clientIPv6, vip, "80", t.clusterName, true, false)
	}
}
