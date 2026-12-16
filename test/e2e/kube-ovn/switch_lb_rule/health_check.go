package switch_lb_rule

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	e2epodoutput "k8s.io/kubernetes/test/e2e/framework/pod/output"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/util"
	"github.com/kubeovn/kube-ovn/test/e2e/framework"
)

// healthCheckBackendCommand runs an HTTP server that can be stopped and
// started again without restarting the container: the server is not
// (re)started while /tmp/down exists.
var healthCheckBackendCommand = []string{"sh", "-c", "trap 'exit 0' TERM; while true; do " +
	"if [ ! -e /tmp/down ]; then /agnhost netexec --http-port 80 & wait $!; fi; sleep 1; done"}

// setBackendServing starts or stops the HTTP server of a health check backend pod.
func setBackendServing(namespace, pod string, serving bool) {
	ginkgo.GinkgoHelper()

	cmd := "rm -f /tmp/down"
	if !serving {
		cmd = `touch /tmp/down && { curl -s --max-time 2 "127.0.0.1/exit?code=0" || true; }`
	}
	ginkgo.By(fmt.Sprintf("Setting serving=%v for backend pod %s/%s", serving, namespace, pod))
	_, err := e2epodoutput.RunHostCmd(namespace, pod, cmd)
	framework.ExpectNoError(err)
}

// requestBackend sends a new HTTP request from the client pod and returns the
// hostname of the backend that served it.
func requestBackend(namespace, client, address string, port int32) (string, error) {
	cmd := fmt.Sprintf("curl -q -s --connect-timeout 2 --max-time 3 http://%s/hostname", util.JoinHostPort(address, port))
	output, err := e2epodoutput.RunHostCmd(namespace, client, cmd)
	return strings.TrimSpace(output), err
}

// waitForBackend waits until a new request from the client pod is served by the expected backend.
func waitForBackend(namespace, client, address string, port int32, expected string, timeout time.Duration) {
	ginkgo.GinkgoHelper()

	ginkgo.By(fmt.Sprintf("Waiting for requests from %s to %s to be served by %s", client, util.JoinHostPort(address, port), expected))
	framework.WaitUntil(2*time.Second, timeout, func(_ context.Context) (bool, error) {
		backend, err := requestBackend(namespace, client, address, port)
		return err == nil && backend == expected, nil
	}, fmt.Sprintf("requests are served by %s", expected))
}

// expectStableBackend checks that every new request from the client pod sent
// during the given duration is served by the expected backend.
func expectStableBackend(namespace, client, address string, port int32, expected string, duration time.Duration) {
	ginkgo.GinkgoHelper()

	ginkgo.By(fmt.Sprintf("Checking that requests from %s to %s stay on %s for %v", client, util.JoinHostPort(address, port), expected, duration))
	for deadline := time.Now().Add(duration); time.Now().Before(deadline); time.Sleep(2 * time.Second) {
		backend, err := requestBackend(namespace, client, address, port)
		framework.ExpectNoError(err)
		framework.ExpectEqual(backend, expected)
	}
}

// createVip creates a ClusterIP service to allocate a VIP for a SwitchLBRule and returns the VIP.
func createVip(serviceClient *framework.ServiceClient, name string, targetPort int32) string {
	ginkgo.GinkgoHelper()

	ginkgo.By("Creating service " + name + " to allocate a SwitchLBRule VIP")
	ports := []corev1.ServicePort{{Name: "http", Protocol: corev1.ProtocolTCP, Port: 8080, TargetPort: intstr.FromInt32(targetPort)}}
	svc := framework.MakeService(name, corev1.ServiceTypeClusterIP, nil, nil, ports, corev1.ServiceAffinityNone)
	svc = serviceClient.CreateSync(svc, func(s *corev1.Service) (bool, error) {
		return len(s.Spec.ClusterIPs) != 0, nil
	}, "cluster ips are not empty")
	ginkgo.DeferCleanup(serviceClient.DeleteSync, name)
	return svc.Spec.ClusterIPs[0]
}

var _ = framework.Describe("[group:slr-health-check]", func() {
	f := framework.NewDefaultFramework("slr-health-check")

	var (
		switchLBRuleClient *framework.SwitchLBRuleClient
		podClient          *framework.PodClient
		subnetClient       *framework.SubnetClient
		vpcClient          *framework.VpcClient
		serviceClient      *framework.ServiceClient

		namespaceName, suffix, vpcName, subnetName string
	)

	ginkgo.BeforeEach(func() {
		if !f.IsIPv4() {
			ginkgo.Skip("SwitchLBRule health checks only support IPv4")
		}

		switchLBRuleClient = f.SwitchLBRuleClient()
		podClient = f.PodClient()
		subnetClient = f.SubnetClient()
		vpcClient = f.VpcClient()
		serviceClient = f.ServiceClient()

		suffix = framework.RandomSuffix()
		namespaceName = f.Namespace.Name
		vpcName = generateVpcName(suffix)
		subnetName = generateSubnetName(suffix)

		ginkgo.DeferCleanup(func() {
			ginkgo.By("Deleting subnet " + subnetName)
			subnetClient.DeleteSync(subnetName)
			ginkgo.By("Deleting VPC " + vpcName)
			vpcClient.DeleteSync(vpcName)
		})

		ginkgo.By("Creating custom VPC " + vpcName)
		_ = vpcClient.CreateSync(framework.MakeVpc(vpcName, "", false, false, []string{namespaceName}))

		ginkgo.By("Creating custom subnet " + subnetName)
		cidr := framework.RandomCIDR(f.ClusterIPFamily)
		_ = subnetClient.CreateSync(framework.MakeSubnet(subnetName, "", cidr, "", vpcName, "", nil, nil, nil))
	})

	ginkgo.It("should move sticky clients away from a backend that fails its health check", func() {
		slrName := "slr-hc-" + suffix
		svcName := "vip-" + suffix
		clientName := "client-" + suffix
		backendNames := []string{"backend-a-" + suffix, "backend-b-" + suffix}
		annotations := map[string]string{util.LogicalSwitchAnnotation: subnetName}
		const slrPort, backendPort int32 = 8090, 80

		backendIPs := make(map[string]string, len(backendNames))
		for _, name := range backendNames {
			ginkgo.By("Creating backend pod " + name)
			pod := framework.MakePod(namespaceName, name, nil, annotations, framework.AgnhostImage, healthCheckBackendCommand, nil)
			pod = podClient.CreateSync(pod)
			backendIPs[name] = pod.Status.PodIP
			ginkgo.DeferCleanup(podClient.DeleteSync, name)
		}

		ginkgo.By("Creating client pod " + clientName)
		_ = podClient.CreateSync(framework.MakePod(namespaceName, clientName, nil, annotations, framework.AgnhostImage, nil, nil))
		ginkgo.DeferCleanup(podClient.DeleteSync, clientName)

		vip := createVip(serviceClient, svcName, backendPort)

		ginkgo.By("Creating SwitchLBRule " + slrName + " with ClientIP session affinity")
		slrPorts := []kubeovnv1.SwitchLBRulePort{{Name: "http", Port: slrPort, TargetPort: backendPort, Protocol: "TCP"}}
		endpoints := []string{backendIPs[backendNames[0]], backendIPs[backendNames[1]]}
		slr := framework.MakeSwitchLBRule(slrName, namespaceName, vip, corev1.ServiceAffinityClientIP, annotations, nil, endpoints, slrPorts)
		_ = switchLBRuleClient.Create(slr)
		ginkgo.DeferCleanup(switchLBRuleClient.DeleteSync, slrName)

		ginkgo.By("Waiting for the client to be pinned to a backend")
		var pinned string
		framework.WaitUntil(2*time.Second, 2*time.Minute, func(_ context.Context) (bool, error) {
			backend, err := requestBackend(namespaceName, clientName, vip, slrPort)
			if _, ok := backendIPs[backend]; err == nil && ok {
				pinned = backend
				return true, nil
			}
			return false, nil
		}, "the switch lb rule is reachable")
		expectStableBackend(namespaceName, clientName, vip, slrPort, pinned, 10*time.Second)
		healthy := backendNames[0]
		if pinned == healthy {
			healthy = backendNames[1]
		}

		// A SwitchLBRule without affinity whose only endpoint is the pinned
		// backend shares its health monitor, so after recovery it answers
		// only once OVN considers the backend online again.
		probeSlrName, probeSvcName := "slr-hc-probe-"+suffix, "vip-probe-"+suffix
		probeVip := createVip(serviceClient, probeSvcName, backendPort)
		ginkgo.By("Creating SwitchLBRule " + probeSlrName + " without session affinity for backend " + pinned)
		probeSlr := framework.MakeSwitchLBRule(probeSlrName, namespaceName, probeVip, corev1.ServiceAffinityNone, annotations, nil, []string{backendIPs[pinned]}, slrPorts)
		_ = switchLBRuleClient.Create(probeSlr)
		ginkgo.DeferCleanup(switchLBRuleClient.DeleteSync, probeSlrName)
		waitForBackend(namespaceName, clientName, probeVip, slrPort, pinned, 2*time.Minute)

		ginkgo.By("Making the pinned backend " + pinned + " fail its health check")
		setBackendServing(namespaceName, pinned, false)
		waitForBackend(namespaceName, clientName, vip, slrPort, healthy, 2*time.Minute)
		expectStableBackend(namespaceName, clientName, vip, slrPort, healthy, 10*time.Second)

		ginkgo.By("Recovering backend " + pinned)
		setBackendServing(namespaceName, pinned, true)
		waitForBackend(namespaceName, clientName, probeVip, slrPort, pinned, 2*time.Minute)
		// The sticky client keeps its affinity to the replacement backend.
		expectStableBackend(namespaceName, clientName, vip, slrPort, healthy, 30*time.Second)
	})
})
