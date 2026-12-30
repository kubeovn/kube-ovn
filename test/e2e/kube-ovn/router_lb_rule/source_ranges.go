package router_lb_rule

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"
	e2epodoutput "k8s.io/kubernetes/test/e2e/framework/pod/output"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/util"
	"github.com/kubeovn/kube-ovn/test/e2e/framework"
	"github.com/kubeovn/kube-ovn/test/e2e/framework/docker"
)

const (
	curlCommand = "curl -q -s --connect-timeout 2 --max-time 2 "

	accessStableProbes = 3
	accessTimeout      = 2 * time.Minute

	longConnectionRequests = 20
	longConnectionTimeout  = time.Minute
)

// sourceClient sends requests to the VIP from a known source address.
type sourceClient struct {
	name string
	// addresses holds the addresses seen on the external subnet, IPv4 first.
	addresses []string
	run       func(cmd string) (string, error)
}

// newExternalClient starts a container that reaches the external subnet through its localnet port.
func newExternalClient(f *framework.Framework, name string) sourceClient {
	ginkgo.GinkgoHelper()

	container, err := docker.ContainerCreate(name, f.KubeOVNImage, dockerNetworkName, []string{"sleep", "infinity"})
	framework.ExpectNoError(err, "creating container "+name)
	ginkgo.DeferCleanup(func() {
		framework.ExpectNoError(docker.ContainerRemove(container.ID), "removing container "+name)
	})

	endpoint := container.NetworkSettings.Networks[dockerNetworkName]
	framework.ExpectNotNil(endpoint, "container %s is not attached to %s", name, dockerNetworkName)
	var addresses []string
	if f.HasIPv4() {
		addresses = append(addresses, endpoint.IPAddress.String())
	}
	if f.HasIPv6() {
		addresses = append(addresses, endpoint.GlobalIPv6Address.String())
	}
	return sourceClient{
		name:      name,
		addresses: addresses,
		run: func(cmd string) (string, error) {
			stdout, _, err := docker.Exec(container.ID, nil, "sh", "-c", cmd)
			return string(stdout), err
		},
	}
}

func newPodClient(namespace, name string) sourceClient {
	return sourceClient{
		name: name,
		run: func(cmd string) (string, error) {
			return e2epodoutput.RunHostCmd(namespace, name, cmd)
		},
	}
}

func (c sourceClient) hostCIDRs() []string {
	cidrs := make([]string, 0, len(c.addresses))
	for _, address := range c.addresses {
		prefix := "/32"
		if util.CheckProtocol(address) == kubeovnv1.ProtocolIPv6 {
			prefix = "/128"
		}
		cidrs = append(cidrs, address+prefix)
	}
	return cidrs
}

func (c sourceClient) canReach(ip string, port int32) bool {
	_, err := c.run(curlCommand + util.JoinHostPort(ip, port))
	return err == nil
}

// expectAccess waits until every client is consistently allowed or blocked on all VIPs.
func expectAccess(ips []string, port int32, allowed, blocked []sourceClient) {
	ginkgo.GinkgoHelper()

	check := func(clients []sourceClient, reachable bool) {
		ginkgo.GinkgoHelper()
		for _, client := range clients {
			for _, ip := range ips {
				desc := fmt.Sprintf("%s reaches %s: %t", client.name, util.JoinHostPort(ip, port), reachable)
				ginkgo.By("Waiting until " + desc)
				consecutive := 0
				framework.WaitUntil(500*time.Millisecond, accessTimeout, func(_ context.Context) (bool, error) {
					if client.canReach(ip, port) != reachable {
						consecutive = 0
						return false, nil
					}
					consecutive++
					return consecutive >= accessStableProbes, nil
				}, desc)
			}
		}
	}
	check(allowed, true)
	check(blocked, false)
}

type longConnection struct {
	client string
	result chan longConnectionResult
}

type longConnectionResult struct {
	output string
	err    error
}

// startLongConnection sends one request per second over a single TCP connection.
func (c sourceClient) startLongConnection(ip string, port int32) longConnection {
	connection := longConnection{client: c.name, result: make(chan longConnectionResult, 1)}
	cmd := fmt.Sprintf(`curl -q -s --rate 1/s --max-time 5 -w '\n' "http://%s/clientip?n=[1-%d]"`,
		util.JoinHostPort(ip, port), longConnectionRequests)
	go func() {
		output, err := c.run(cmd)
		connection.result <- longConnectionResult{output: output, err: err}
	}()
	return connection
}

// expectUninterrupted relies on the client port, which changes if curl has to reconnect.
func (l longConnection) expectUninterrupted() {
	ginkgo.GinkgoHelper()

	var result longConnectionResult
	select {
	case result = <-l.result:
	case <-time.After(longConnectionTimeout):
		framework.Failf("timed out waiting for the long connection of %s", l.client)
	}
	framework.ExpectNoError(result.err)
	sources := strings.Fields(result.output)
	framework.ExpectHaveLen(sources, longConnectionRequests)
	framework.ExpectHaveLen(slices.Compact(sources), 1, "the connection of %s was re-established", l.client)
}

// listSourceGuards returns the ACL matches that filter the given VIPs and port.
func listSourceGuards(ips []string, port int32) []string {
	ginkgo.GinkgoHelper()

	stdout, _, err := framework.NBExec("ovn-nbctl --format=csv --data=bare --no-heading --columns=match find ACL external_ids:kube-ovn.io/lb-ingress-guard=true")
	framework.ExpectNoError(err)
	var guards []string
	for line := range strings.Lines(string(stdout)) {
		match := strings.Trim(strings.TrimSpace(line), `"`)
		if slices.ContainsFunc(ips, func(ip string) bool {
			return strings.Contains(match, fmt.Sprintf(".dst == %s && tcp.dst == %d", ip, port))
		}) {
			guards = append(guards, match)
		}
	}
	return guards
}

func waitSourceGuards(ips []string, port int32, count int) {
	ginkgo.GinkgoHelper()
	framework.WaitUntil(time.Second, time.Minute, func(_ context.Context) (bool, error) {
		return len(listSourceGuards(ips, port)) == count, nil
	}, fmt.Sprintf("%d source range ACLs exist for port %d", count, port))
}

func nonEmpty(values ...string) []string {
	return slices.DeleteFunc(values, func(value string) bool { return value == "" })
}
