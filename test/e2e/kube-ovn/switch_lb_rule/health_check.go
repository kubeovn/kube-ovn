package switch_lb_rule

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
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

// healthCheckBackendCommand runs an HTTP and UDP server that can be stopped
// and started again without restarting the container: the server is not
// (re)started while /tmp/down exists.
var healthCheckBackendCommand = []string{"sh", "-c", "trap 'exit 0' TERM; while true; do " +
	"if [ ! -e /tmp/down ]; then /agnhost netexec --http-port 80 --udp-port 80 & wait $!; fi; sleep 1; done"}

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

// blackholeBackend makes a backend pod drop all its incoming traffic, like a
// backend that stopped responding: its health check fails, and the packets of
// its established connections are lost instead of being reset.
func blackholeBackend(namespace, pod string) {
	ginkgo.GinkgoHelper()

	ginkgo.By("Dropping all incoming traffic of backend pod " + namespace + "/" + pod)
	cmd := "tc qdisc add dev eth0 ingress && tc filter add dev eth0 parent ffff: protocol all u32 match u32 0 0 action drop"
	_, err := e2epodoutput.RunHostCmd(namespace, pod, cmd)
	framework.ExpectNoError(err)
}

// persistentTCPClientOutput is the file of the client pod that receives the
// HTTP responses of the persistent TCP connection, followed by
// persistentTCPClientExit and the exit status of nc once the connection ends.
const (
	persistentTCPClientOutput = "/tmp/persistent-tcp.out"
	persistentTCPClientExit   = "persistent TCP connection closed, nc exit status"
)

// startPersistentTCPClient opens a TCP connection from the client pod to the
// address in the background and sends an HTTP keep-alive request for the
// backend hostname every second over it, until the connection ends.
func startPersistentTCPClient(namespace, client, address string, port int32) {
	ginkgo.GinkgoHelper()

	ginkgo.By(fmt.Sprintf("Opening a persistent TCP connection from %s to %s", client, util.JoinHostPort(address, port)))
	request := `while true; do printf 'GET /hostname HTTP/1.1\r\nHost: backend\r\n\r\n'; sleep 1; done`
	script := fmt.Sprintf(`%s | nc %s %d > %s 2>&1; echo "%s $?" >> %s`,
		request, address, port, persistentTCPClientOutput, persistentTCPClientExit, persistentTCPClientOutput)
	// Create the output file before the client starts, so that it can be read
	// right away.
	cmd := fmt.Sprintf(": > %s && { nohup sh -c %s </dev/null >/dev/null 2>&1 & }", persistentTCPClientOutput, shellQuote(script))
	_, err := e2epodoutput.RunHostCmd(namespace, client, cmd)
	framework.ExpectNoError(err)
}

// shellQuote quotes s as a single shell word.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// persistentTCPClientState returns the number of requests of the persistent
// TCP connection of the client pod that each backend served, and whether the
// connection ended. The response bodies are the backend hostnames, without
// trailing newline.
func persistentTCPClientState(namespace, client string, backendNames []string) (map[string]int, bool) {
	ginkgo.GinkgoHelper()

	output, err := e2epodoutput.RunHostCmd(namespace, client, "cat "+persistentTCPClientOutput)
	framework.ExpectNoError(err)
	served := make(map[string]int, len(backendNames))
	for _, name := range backendNames {
		if count := strings.Count(output, name); count != 0 {
			served[name] = count
		}
	}
	return served, strings.Contains(output, persistentTCPClientExit)
}

// tcpCounters returns the TCP counters of the network namespace of the pod,
// from /proc/net/snmp and /proc/net/netstat, by "Tcp:" or "TcpExt:" prefixed
// name, e.g. "Tcp:EstabResets".
func tcpCounters(namespace, pod string) map[string]int {
	ginkgo.GinkgoHelper()

	output, err := e2epodoutput.RunHostCmd(namespace, pod, "cat /proc/net/snmp /proc/net/netstat")
	framework.ExpectNoError(err)
	headers := make(map[string][]string, 2)
	counters := make(map[string]int)
	for line := range strings.Lines(output) {
		fields := strings.Fields(line)
		if len(fields) == 0 || (fields[0] != "Tcp:" && fields[0] != "TcpExt:") {
			continue
		}
		header, ok := headers[fields[0]]
		if !ok {
			headers[fields[0]] = fields
			continue
		}
		framework.ExpectHaveLen(fields, len(header), "%s values:\n%s", fields[0], output)
		for i := 1; i < len(fields); i++ {
			value, err := strconv.Atoi(fields[i])
			framework.ExpectNoError(err)
			counters[fields[0]+header[i]] = value
		}
	}
	framework.ExpectHaveKey(counters, "Tcp:EstabResets", "TCP counters:\n%s", output)
	return counters
}

// tcpLocalAborts returns the number of TCP connections that the pod's network
// namespace aborted itself (TcpExt TCPAbortOn* counters, e.g. retransmission
// timeout or close with unread data), as opposed to resets by the peer.
func tcpLocalAborts(counters map[string]int) int {
	aborts := 0
	for name, value := range counters {
		if strings.HasPrefix(name, "TcpExt:TCPAbortOn") {
			aborts += value
		}
	}
	return aborts
}

// udpRequestBackend sends a UDP request from the client pod and returns the
// hostname of the backend that answered it. A non-zero source port keeps
// requests in the same conntrack entry; zero lets nc choose an ephemeral port.
func udpRequestBackend(namespace, client, address string, port, sourcePort int32) (string, error) {
	sourcePortArg := ""
	if sourcePort != 0 {
		sourcePortArg = fmt.Sprintf("-p %d ", sourcePort)
	}
	cmd := fmt.Sprintf("echo hostname | nc -u -w 1 %s%s %d", sourcePortArg, address, port)
	output, err := e2epodoutput.RunHostCmd(namespace, client, cmd)
	return strings.TrimSpace(output), err
}

// udpBackendMatches reports whether backend is one of backends and, if
// expected is not empty, whether it is the expected one.
func udpBackendMatches(backend, expected string, backends map[string]string) bool {
	_, ok := backends[backend]
	return ok && cmp.Or(expected, backend) == backend
}

// tryUDPBackend sends one UDP request from the client pod and returns the
// backend that answered it, and whether that backend is an acceptable one.
// Errors are expected while a backend is down, so the caller retries instead
// of failing.
func tryUDPBackend(namespace, client, address string, port, sourcePort int32, expected string, backends map[string]string) (string, bool) {
	backend, err := udpRequestBackend(namespace, client, address, port, sourcePort)
	if err != nil {
		return "", false
	}
	return backend, udpBackendMatches(backend, expected, backends)
}

// waitForUDPBackend waits until a UDP request from the client pod is answered
// by the expected backend, or by any backend of backends if expected is empty,
// and returns that backend.
func waitForUDPBackend(namespace, client, address string, port, sourcePort int32, expected string, backends map[string]string, timeout time.Duration) string {
	ginkgo.GinkgoHelper()

	target := cmp.Or(expected, "any backend")
	source := "ephemeral source ports"
	if sourcePort != 0 {
		source = fmt.Sprintf("source port %d", sourcePort)
	}
	ginkgo.By(fmt.Sprintf("Waiting for UDP requests from %s using %s to %s to be answered by %s", client, source, util.JoinHostPort(address, port), target))
	var answered string
	framework.WaitUntil(time.Second, timeout, func(_ context.Context) (bool, error) {
		backend, ok := tryUDPBackend(namespace, client, address, port, sourcePort, expected, backends)
		if ok {
			answered = backend
		}
		return ok, nil
	}, "UDP requests are answered by "+target)
	return answered
}

// expectStableUDPBackend checks that every UDP request from the fixed source
// port of the client pod sent during the given duration is answered by the
// expected backend.
func expectStableUDPBackend(namespace, client, address string, port, sourcePort int32, expected string, duration time.Duration) {
	ginkgo.GinkgoHelper()

	ginkgo.By(fmt.Sprintf("Checking that UDP requests from %s:%d to %s stay on %s for %v", client, sourcePort, util.JoinHostPort(address, port), expected, duration))
	for deadline := time.Now().Add(duration); time.Now().Before(deadline); time.Sleep(time.Second) {
		backend, err := udpRequestBackend(namespace, client, address, port, sourcePort)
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

// tryPinnedBackend sends one HTTP request from the client pod and returns the
// backend that served it, and whether that backend is one of backends.
// Errors are expected until the SwitchLBRule is ready, so the caller retries
// instead of failing.
func tryPinnedBackend(namespace, client, address string, port int32, backends map[string]string) (string, bool) {
	backend, err := requestBackend(namespace, client, address, port)
	if err != nil {
		return "", false
	}
	_, ok := backends[backend]
	return backend, ok
}

// waitForPinnedBackend waits until HTTP requests from the client pod are
// served by one of backends and returns that backend.
func waitForPinnedBackend(namespace, client, address string, port int32, backends map[string]string) string {
	ginkgo.GinkgoHelper()

	ginkgo.By("Waiting for the client to be pinned to a backend")
	var pinned string
	framework.WaitUntil(2*time.Second, 2*time.Minute, func(_ context.Context) (bool, error) {
		backend, ok := tryPinnedBackend(namespace, client, address, port, backends)
		if ok {
			pinned = backend
		}
		return ok, nil
	}, "the switch lb rule is reachable")
	return pinned
}

// otherBackend returns the backend of the two backendNames that is not current.
func otherBackend(backendNames []string, current string) string {
	if current == backendNames[0] {
		return backendNames[1]
	}
	return backendNames[0]
}

// healthCheckSuite holds the clients and the per-test names shared by the
// SwitchLBRule health check tests.
type healthCheckSuite struct {
	switchLBRuleClient *framework.SwitchLBRuleClient
	podClient          *framework.PodClient
	serviceClient      *framework.ServiceClient

	namespace, suffix string
	annotations       map[string]string
}

// createBackends creates the health check backend pods and returns their IPs
// by pod name. With netAdmin, the backends can drop their incoming traffic.
func (s *healthCheckSuite) createBackends(names []string, netAdmin bool) map[string]string {
	ginkgo.GinkgoHelper()

	backendIPs := make(map[string]string, len(names))
	for _, name := range names {
		ginkgo.By("Creating backend pod " + name)
		pod := framework.MakePod(s.namespace, name, nil, s.annotations, framework.AgnhostImage, healthCheckBackendCommand, nil)
		if netAdmin {
			pod.Spec.Containers[0].SecurityContext = &corev1.SecurityContext{Capabilities: &corev1.Capabilities{Add: []corev1.Capability{"NET_ADMIN"}}}
		}
		pod = s.podClient.CreateSync(pod)
		backendIPs[name] = pod.Status.PodIP
		ginkgo.DeferCleanup(s.podClient.DeleteSync, name)
	}
	return backendIPs
}

// createClient creates the client pod that sends requests to the SwitchLBRules.
func (s *healthCheckSuite) createClient(name string) {
	ginkgo.GinkgoHelper()

	ginkgo.By("Creating client pod " + name)
	_ = s.podClient.CreateSync(framework.MakePod(s.namespace, name, nil, s.annotations, framework.AgnhostImage, nil, nil))
	ginkgo.DeferCleanup(s.podClient.DeleteSync, name)
}

// createSwitchLBRule creates a SwitchLBRule and deletes it when the test ends.
func (s *healthCheckSuite) createSwitchLBRule(name, vip string, affinity corev1.ServiceAffinity, endpoints []string, ports []kubeovnv1.SwitchLBRulePort) {
	ginkgo.GinkgoHelper()

	slr := framework.MakeSwitchLBRule(name, s.namespace, vip, affinity, s.annotations, nil, endpoints, ports)
	_ = s.switchLBRuleClient.Create(slr)
	ginkgo.DeferCleanup(s.switchLBRuleClient.DeleteSync, name)
}

// createUDPProbeRules creates, for each backend, a SwitchLBRule without
// affinity whose only endpoint is that backend. It shares the backend's
// health monitor, so it answers only while OVN considers the backend online.
// Use ephemeral source ports so retries during health-check convergence do
// not keep reusing the same conntrack entry.
func (s *healthCheckSuite) createUDPProbeRules(clientName string, backendNames []string, backendIPs map[string]string, ports []kubeovnv1.SwitchLBRulePort) {
	ginkgo.GinkgoHelper()

	for i, name := range backendNames {
		probeSlrName := fmt.Sprintf("slr-hc-udp-probe-%d-%s", i, s.suffix)
		probeVip := createVip(s.serviceClient, fmt.Sprintf("vip-udp-probe-%d-%s", i, s.suffix), ports[0].TargetPort)
		ginkgo.By("Creating SwitchLBRule " + probeSlrName + " without session affinity for backend " + name)
		s.createSwitchLBRule(probeSlrName, probeVip, corev1.ServiceAffinityNone, []string{backendIPs[name]}, ports)
		_ = waitForUDPBackend(s.namespace, clientName, probeVip, ports[0].Port, 0, name, backendIPs, 3*time.Minute)
	}
}

// testStickyClientFailover checks that a client pinned by ClientIP session
// affinity moves to the healthy backend when its backend fails its health
// check, and stays there after the backend recovers.
func (s *healthCheckSuite) testStickyClientFailover() {
	ginkgo.GinkgoHelper()

	slrName := "slr-hc-" + s.suffix
	clientName := "client-" + s.suffix
	backendNames := []string{"backend-a-" + s.suffix, "backend-b-" + s.suffix}
	const slrPort, backendPort int32 = 8090, 80

	backendIPs := s.createBackends(backendNames, false)
	s.createClient(clientName)
	vip := createVip(s.serviceClient, "vip-"+s.suffix, backendPort)

	ginkgo.By("Creating SwitchLBRule " + slrName + " with ClientIP session affinity")
	slrPorts := []kubeovnv1.SwitchLBRulePort{{Name: "http", Port: slrPort, TargetPort: backendPort, Protocol: "TCP"}}
	endpoints := []string{backendIPs[backendNames[0]], backendIPs[backendNames[1]]}
	s.createSwitchLBRule(slrName, vip, corev1.ServiceAffinityClientIP, endpoints, slrPorts)

	pinned := waitForPinnedBackend(s.namespace, clientName, vip, slrPort, backendIPs)
	expectStableBackend(s.namespace, clientName, vip, slrPort, pinned, 10*time.Second)
	healthy := otherBackend(backendNames, pinned)

	// A SwitchLBRule without affinity whose only endpoint is the pinned
	// backend shares its health monitor, so after recovery it answers
	// only once OVN considers the backend online again.
	probeSlrName := "slr-hc-probe-" + s.suffix
	probeVip := createVip(s.serviceClient, "vip-probe-"+s.suffix, backendPort)
	ginkgo.By("Creating SwitchLBRule " + probeSlrName + " without session affinity for backend " + pinned)
	s.createSwitchLBRule(probeSlrName, probeVip, corev1.ServiceAffinityNone, []string{backendIPs[pinned]}, slrPorts)
	waitForBackend(s.namespace, clientName, probeVip, slrPort, pinned, 2*time.Minute)

	ginkgo.By("Making the pinned backend " + pinned + " fail its health check")
	setBackendServing(s.namespace, pinned, false)
	waitForBackend(s.namespace, clientName, vip, slrPort, healthy, 2*time.Minute)
	expectStableBackend(s.namespace, clientName, vip, slrPort, healthy, 10*time.Second)

	ginkgo.By("Recovering backend " + pinned)
	setBackendServing(s.namespace, pinned, true)
	waitForBackend(s.namespace, clientName, probeVip, slrPort, pinned, 2*time.Minute)
	// The sticky client keeps its affinity to the replacement backend.
	expectStableBackend(s.namespace, clientName, vip, slrPort, healthy, 30*time.Second)
}

// testUDPFlowFailover checks that a UDP flow from a fixed source port, whose
// conntrack entry never expires, moves to the healthy backend when its
// backend fails its health check.
func (s *healthCheckSuite) testUDPFlowFailover(affinity corev1.ServiceAffinity) {
	ginkgo.GinkgoHelper()

	slrName := "slr-hc-udp-" + s.suffix
	clientName := "client-" + s.suffix
	backendNames := []string{"backend-a-" + s.suffix, "backend-b-" + s.suffix}
	const slrPort, backendPort, sourcePort int32 = 8090, 80, 40053

	backendIPs := s.createBackends(backendNames, false)
	s.createClient(clientName)
	slrPorts := []kubeovnv1.SwitchLBRulePort{{Name: "dns", Port: slrPort, TargetPort: backendPort, Protocol: "UDP"}}
	s.createUDPProbeRules(clientName, backendNames, backendIPs, slrPorts)

	vip := createVip(s.serviceClient, "vip-udp-"+s.suffix, backendPort)
	ginkgo.By(fmt.Sprintf("Creating SwitchLBRule %s with UDP port and session affinity %s", slrName, affinity))
	endpoints := []string{backendIPs[backendNames[0]], backendIPs[backendNames[1]]}
	s.createSwitchLBRule(slrName, vip, affinity, endpoints, slrPorts)

	// Do not use the failover flow to wait for the new load balancer to become
	// active. Retrying one source port during initial health-check convergence
	// can create a conntrack entry that keeps that flow pinned before any
	// backend is active. Fresh source ports validate the load balancer without
	// changing the conntrack entry later tested for failover.
	ginkgo.By("Waiting for the new SwitchLBRule to answer UDP requests from fresh source ports")
	_ = waitForUDPBackend(s.namespace, clientName, vip, slrPort, 0, "", backendIPs, 3*time.Minute)

	current := waitForUDPBackend(s.namespace, clientName, vip, slrPort, sourcePort, "", backendIPs, 3*time.Minute)
	expectStableUDPBackend(s.namespace, clientName, vip, slrPort, sourcePort, current, 10*time.Second)
	healthy := otherBackend(backendNames, current)

	// The flow keeps sending from the same source port, so its
	// conntrack entry never expires: only the conntrack flush of the
	// offline backend lets it reach the healthy backend.
	ginkgo.By("Making backend " + current + " of the UDP flow fail its health check")
	setBackendServing(s.namespace, current, false)
	_ = waitForUDPBackend(s.namespace, clientName, vip, slrPort, sourcePort, healthy, backendIPs, 2*time.Minute)
	expectStableUDPBackend(s.namespace, clientName, vip, slrPort, sourcePort, healthy, 10*time.Second)
}

// testEstablishedTCPFailover checks that an established TCP connection leaves
// a backend that stops responding and fails its health check, although the
// conntrack entry of the connection outlives the health check. Once the
// conntrack entries of the backend are flushed, the next retransmission is
// load balanced to the healthy backend, which resets the connection. Without
// the flush, the client would wait for the TCP retransmissions or the
// conntrack entry to time out. New connections go to the healthy backend.
func (s *healthCheckSuite) testEstablishedTCPFailover(affinity corev1.ServiceAffinity) {
	ginkgo.GinkgoHelper()

	slrName := "slr-hc-tcp-" + s.suffix
	clientName := "client-" + s.suffix
	backendNames := []string{"backend-a-" + s.suffix, "backend-b-" + s.suffix}
	const slrPort, backendPort int32 = 8090, 80

	backendIPs := s.createBackends(backendNames, true)
	s.createClient(clientName)
	vip := createVip(s.serviceClient, "vip-tcp-"+s.suffix, backendPort)

	ginkgo.By(fmt.Sprintf("Creating SwitchLBRule %s with session affinity %s", slrName, affinity))
	slrPorts := []kubeovnv1.SwitchLBRulePort{{Name: "http", Port: slrPort, TargetPort: backendPort, Protocol: "TCP"}}
	endpoints := []string{backendIPs[backendNames[0]], backendIPs[backendNames[1]]}
	s.createSwitchLBRule(slrName, vip, affinity, endpoints, slrPorts)
	_ = waitForPinnedBackend(s.namespace, clientName, vip, slrPort, backendIPs)

	startPersistentTCPClient(s.namespace, clientName, vip, slrPort)
	var current string
	ginkgo.By("Waiting for requests of the persistent TCP connection to be served")
	framework.WaitUntil(time.Second, time.Minute, func(_ context.Context) (bool, error) {
		served, closed := persistentTCPClientState(s.namespace, clientName, backendNames)
		if closed || len(served) > 1 {
			return false, fmt.Errorf("persistent TCP connection closed or served by several backends: %v", served)
		}
		for backend := range served {
			current = backend
		}
		return served[current] >= 3, nil
	}, "the persistent TCP connection serves requests")
	healthy := otherBackend(backendNames, current)

	// The backend drops the packets of the connection, so it neither answers
	// nor resets it. Linux retransmits at most every two minutes, and the
	// conntrack entry of a connection with unacknowledged data expires after
	// five minutes: within four minutes, only the conntrack flush of the
	// offline backend lets a retransmission reach the healthy backend, which
	// resets the connection.
	counters := tcpCounters(s.namespace, clientName)
	blackholeBackend(s.namespace, current)
	// Wait for the response to a request that reached the backend just before
	// the drop. Later requests cannot reach it.
	time.Sleep(2 * time.Second)
	before, closed := persistentTCPClientState(s.namespace, clientName, backendNames)
	framework.ExpectFalse(closed, "the persistent TCP connection closed before the backend dropped its traffic")
	ginkgo.By("Waiting for the persistent TCP connection to " + current + " to be reset")
	framework.WaitUntil(2*time.Second, 4*time.Minute, func(_ context.Context) (bool, error) {
		_, closed := persistentTCPClientState(s.namespace, clientName, backendNames)
		return closed, nil
	}, "the persistent TCP connection is closed")
	after, _ := persistentTCPClientState(s.namespace, clientName, backendNames)
	// Only the failed backend served the connection, and no request was
	// served after it dropped its traffic.
	framework.ExpectConsistOf(slices.Collect(maps.Keys(after)), []string{current})
	framework.ExpectEqual(after, before)
	// EstabResets counts connections closed straight from ESTABLISHED. With no
	// new local abort, the connection was reset by the peer.
	final := tcpCounters(s.namespace, clientName)
	framework.ExpectEqual(final["Tcp:EstabResets"], counters["Tcp:EstabResets"]+1, "the persistent TCP connection is reset")
	framework.ExpectEqual(tcpLocalAborts(final), tcpLocalAborts(counters), "the persistent TCP connection is not aborted locally")

	waitForBackend(s.namespace, clientName, vip, slrPort, healthy, 2*time.Minute)
	expectStableBackend(s.namespace, clientName, vip, slrPort, healthy, 10*time.Second)
}

var _ = framework.Describe("[group:slr-health-check]", func() {
	f := framework.NewDefaultFramework("slr-health-check")

	var (
		subnetClient *framework.SubnetClient
		vpcClient    *framework.VpcClient
		suite        *healthCheckSuite

		vpcName, subnetName string
	)

	ginkgo.BeforeEach(func() {
		f.SkipVersionPriorTo(1, 18, "SwitchLBRule health check handling of offline backends was introduced in v1.18")
		if !f.IsIPv4() {
			ginkgo.Skip("SwitchLBRule health checks only support IPv4")
		}

		subnetClient = f.SubnetClient()
		vpcClient = f.VpcClient()

		suffix := framework.RandomSuffix()
		namespaceName := f.Namespace.Name
		vpcName = generateVpcName(suffix)
		subnetName = generateSubnetName(suffix)
		suite = &healthCheckSuite{
			switchLBRuleClient: f.SwitchLBRuleClient(),
			podClient:          f.PodClient(),
			serviceClient:      f.ServiceClient(),
			namespace:          namespaceName,
			suffix:             suffix,
			annotations:        map[string]string{util.LogicalSwitchAnnotation: subnetName},
		}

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
		suite.testStickyClientFailover()
	})

	for _, affinity := range []corev1.ServiceAffinity{corev1.ServiceAffinityNone, corev1.ServiceAffinityClientIP} {
		ginkgo.It(fmt.Sprintf("should move a fixed source port UDP flow away from a backend that fails its health check with session affinity %s", affinity), func() {
			suite.testUDPFlowFailover(affinity)
		})
		ginkgo.It(fmt.Sprintf("should move an established TCP connection away from a backend that fails its health check with session affinity %s", affinity), func() {
			suite.testEstablishedTCPFailover(affinity)
		})
	}
})
