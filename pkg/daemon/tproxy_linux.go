package daemon

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync"
	"syscall"

	"golang.org/x/exp/collection/sorted"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/klog/v2"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/ovs"
	goTProxy "github.com/kubeovn/kube-ovn/pkg/tproxy"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

var (
	customVPCPodIPToNs         sync.Map
	customVPCPodTCPProbeIPPort sync.Map
)

type tcpProbeResult struct {
	podUID    types.UID
	reachable bool
}

type podNetworkNamespace struct {
	podUID    types.UID
	namespace string
}

func (c *Controller) StartTProxyForwarding() {
	for _, addr := range util.GetDefaultListenAddr() {
		protocol := "tcp"
		if util.CheckProtocol(addr) == kubeovnv1.ProtocolIPv6 {
			protocol = "tcp6"
		}

		go func() {
			tcpListener, err := goTProxy.ListenTCP(protocol, &net.TCPAddr{IP: net.ParseIP(addr), Port: util.TProxyListenPort})
			if err != nil {
				klog.Fatalf("Encountered error while binding listener: %s", err)
				return
			}

			defer func() {
				if err := tcpListener.Close(); err != nil {
					klog.Errorf("Error tcpListener Close err: %v", err)
				}
			}()

			for {
				conn, err := tcpListener.Accept()
				if err != nil {
					klog.Fatalf("Unrecoverable error while accepting connection: %s", err)
					return
				}
				go handleRedirectFlow(conn)
			}
		}()
	}
}

func getTProxyRulePorts(pod *corev1.Pod, podIP string) *sorted.Set[int32] {
	if value, ok := customVPCPodIPToNs.Load(podIP); ok {
		mapping, valid := value.(podNetworkNamespace)
		if !valid || mapping.podUID != pod.UID {
			return sorted.NewSet[int32](cmp.Compare)
		}
	}

	ports, tcpPorts := getProbePorts(pod)
	for port := range tcpPorts.All() {
		value, ok := customVPCPodTCPProbeIPPort.Load(util.JoinHostPort(podIP, port))
		if !ok {
			ports.Delete(port)
			continue
		}
		result, ok := value.(tcpProbeResult)
		if !ok || result.podUID != pod.UID || !result.reachable {
			ports.Delete(port)
		}
	}
	return ports
}

func getProbePorts(pod *corev1.Pod) (*sorted.Set[int32], *sorted.Set[int32]) {
	ports := sorted.NewSet[int32](cmp.Compare)
	tcpPorts := sorted.NewSet[int32](cmp.Compare)
	addContainerPorts := func(container *corev1.Container) {
		for _, probe := range [...]*corev1.Probe{container.StartupProbe, container.LivenessProbe, container.ReadinessProbe} {
			if probe == nil {
				continue
			}
			var port intstr.IntOrString
			switch {
			case probe.TCPSocket != nil:
				port = probe.TCPSocket.Port
			case probe.HTTPGet != nil:
				port = probe.HTTPGet.Port
			case probe.GRPC != nil:
				port = intstr.FromInt32(probe.GRPC.Port)
			default:
				continue
			}
			var resolvedPort int32
			if port.Type == intstr.Int {
				resolvedPort = port.IntVal
			} else {
				for _, p := range container.Ports {
					if p.Name == port.StrVal {
						resolvedPort = p.ContainerPort
						break
					}
				}
			}
			if resolvedPort != 0 {
				ports.Insert(resolvedPort)
				if probe.TCPSocket != nil {
					tcpPorts.Insert(resolvedPort)
				}
			}
		}
	}
	for i := range pod.Spec.Containers {
		addContainerPorts(&pod.Spec.Containers[i])
	}
	for i := range pod.Spec.InitContainers {
		container := &pod.Spec.InitContainers[i]
		if container.RestartPolicy != nil && *container.RestartPolicy == corev1.ContainerRestartPolicyAlways {
			addContainerPorts(container)
		}
	}
	klog.V(3).Infof("probe ports for pod %s/%s: %v", pod.Namespace, pod.Name, func() []int32 {
		items := make([]int32, 0, ports.Len())
		for item := range ports.All() {
			items = append(items, item)
		}
		return items
	}())
	return ports, tcpPorts
}

func (c *Controller) StartTProxyTCPPortProbe() {
	allPods, err := c.podsLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list pods: %v", err)
		return
	}
	pods, err := c.getTProxyConditionPod(allPods, false)
	if err != nil {
		klog.Errorf("failed to get tproxy condition pods: %v", err)
		return
	}

	for _, pod := range pods {
		provider, ok := getPodPrimaryNetworkProvider(pod)
		if !ok {
			continue
		}

		podName := pod.Name
		if vmName := pod.Annotations[fmt.Sprintf(util.VMAnnotationTemplate, provider)]; vmName != "" {
			podName = vmName
		}
		iface := ovs.PodNameToPortName(podName, pod.Namespace, provider)
		nsName, err := c.getInterfacePodNs(iface)
		_, tcpPorts := getProbePorts(pod)
		if err != nil {
			klog.Errorf("failed to get netns for pod %s/%s: %v", pod.Namespace, pod.Name, err)
		} else if nsName == "" {
			klog.Infof("netns for pod %s/%s not found", pod.Namespace, pod.Name)
		}

		if err != nil || nsName == "" {
			for _, podIP := range util.PodIPs(*pod) {
				if nsName == "" {
					customVPCPodIPToNs.Delete(podIP)
				} else if value, ok := customVPCPodIPToNs.Load(podIP); ok {
					mapping, valid := value.(podNetworkNamespace)
					if !valid || mapping.podUID != pod.UID {
						customVPCPodIPToNs.Delete(podIP)
					}
				}
				for _, port := range func() []int32 {
					items := make([]int32, 0, tcpPorts.Len())
					for item := range tcpPorts.All() {
						items = append(items, item)
					}
					return items
				}() {
					customVPCPodTCPProbeIPPort.Store(util.JoinHostPort(podIP, port), tcpProbeResult{podUID: pod.UID})
				}
			}
			continue
		}

		for _, podIP := range util.PodIPs(*pod) {
			customVPCPodIPToNs.Store(podIP, podNetworkNamespace{podUID: pod.UID, namespace: nsName})
			for _, port := range func() []int32 {
				items := make([]int32, 0, tcpPorts.Len())
				for item := range tcpPorts.All() {
					items = append(items, item)
				}
				return items
			}() {
				key := util.JoinHostPort(podIP, port)
				reachable := probePortInNs(podIP, port, true, nil)
				customVPCPodTCPProbeIPPort.Store(key, tcpProbeResult{podUID: pod.UID, reachable: reachable})
			}
		}
	}
}

func (c *Controller) getInterfacePodNs(ifaceID string) (string, error) {
	if c.vswitchTables == nil {
		return "", errors.New("vswitch table provider is not configured")
	}
	return getVswitchInterfacePodNs(c.vswitchTables, ifaceID)
}

func (c *Controller) runTProxyConfigWorker() {
	protocols := getProtocols(c.protocol)
	for _, protocol := range protocols {
		c.reconcileTProxyRoutes(protocol)
	}
}

func (c *Controller) reconcileTProxyRoutes(protocol string) {
	family, err := util.ProtocolToFamily(protocol)
	if err != nil {
		klog.Errorf("get Protocol %s family failed", protocol)
		return
	}

	if err := addRuleIfNotExist(family, TProxyOutputMark, TProxyOutputMask, util.TProxyRouteTable); err != nil {
		klog.Errorf("add output rule failed: %v", err)
		return
	}

	if err := addRuleIfNotExist(family, TProxyPreroutingMark, TProxyPreroutingMask, util.TProxyRouteTable); err != nil {
		klog.Errorf("add prerouting rule failed: %v", err)
		return
	}

	dst := GetDefaultRouteDst(protocol)
	if err := addRouteIfNotExist(family, util.TProxyRouteTable, &dst); err != nil {
		klog.Errorf("add tproxy route failed: %v", err)
		return
	}
}

func (c *Controller) cleanTProxyConfig() {
	protocols := getProtocols(c.protocol)
	for _, protocol := range protocols {
		c.cleanTProxyRoutes(protocol)
		c.cleanTProxyIPTableRules(protocol)
	}
}

func (c *Controller) cleanTProxyRoutes(protocol string) {
	family, err := util.ProtocolToFamily(protocol)
	if err != nil {
		klog.Errorf("get Protocol %s family failed", protocol)
		return
	}

	if err := deleteRuleIfExists(family, TProxyOutputMark); err != nil {
		klog.Errorf("delete tproxy route rule mark %v failed err: %v", TProxyOutputMark, err)
	}

	if err := deleteRuleIfExists(family, TProxyPreroutingMark); err != nil {
		klog.Errorf("delete tproxy route rule mark %v failed err: %v", TProxyPreroutingMark, err)
	}

	dst := GetDefaultRouteDst(protocol)
	if err := delRouteIfExist(family, util.TProxyRouteTable, &dst); err != nil {
		klog.Errorf("delete tproxy route rule mark %v failed err: %v", TProxyPreroutingMark, err)
	}
}

func addRuleIfNotExist(family int, mark, mask uint32, table int) error {
	curRules, err := netlink.RuleListFiltered(family, &netlink.Rule{Mark: mark}, netlink.RT_FILTER_MARK)
	if err != nil {
		return fmt.Errorf("list rules with mark %x failed err: %w", mark, err)
	}

	if len(curRules) != 0 {
		return nil
	}

	rule := netlink.NewRule()
	rule.Mark = mark
	rule.Mask = new(mask)
	rule.Table = table
	rule.Family = family

	if err = netlink.RuleAdd(rule); err != nil && !errors.Is(err, syscall.EEXIST) {
		klog.Errorf("add rule %v failed with err %v", rule, err)
		return err
	}

	return nil
}

func deleteRuleIfExists(family int, mark uint32) error {
	curRules, err := netlink.RuleListFiltered(family, &netlink.Rule{Mark: mark}, netlink.RT_FILTER_MARK)
	if err != nil {
		return fmt.Errorf("list rules with mark %x failed err: %w", mark, err)
	}

	if len(curRules) != 0 {
		for _, r := range curRules {
			if err := netlink.RuleDel(&r); err != nil && !errors.Is(err, syscall.ENOENT) {
				return fmt.Errorf("delete rule %v failed with err: %w", r, err)
			}
		}
	}
	return nil
}

func addRouteIfNotExist(family, table int, dst *net.IPNet) error {
	curRoutes, err := netlink.RouteListFiltered(family, &netlink.Route{Table: table, Dst: dst}, netlink.RT_FILTER_TABLE|netlink.RT_FILTER_DST)
	if err != nil {
		return fmt.Errorf("list routes with table %d failed with err: %w", table, err)
	}

	if len(curRoutes) != 0 {
		return nil
	}

	link, err := netlink.LinkByName("lo")
	if err != nil {
		return errors.New("can't find device lo")
	}

	route := netlink.Route{
		LinkIndex: link.Attrs().Index,
		Dst:       dst,
		Table:     table,
		Scope:     unix.RT_SCOPE_HOST,
		Type:      unix.RTN_LOCAL,
	}

	if err = netlink.RouteReplace(&route); err != nil && !errors.Is(err, syscall.EEXIST) {
		klog.Errorf("add route %v failed with err %v", route, err)
		return err
	}

	return nil
}

func delRouteIfExist(family, table int, dst *net.IPNet) error {
	curRoutes, err := netlink.RouteListFiltered(family, &netlink.Route{Table: table}, netlink.RT_FILTER_TABLE)
	if err != nil {
		klog.Errorf("list routes with table %d failed with err: %v", table, err)
		return err
	}

	if len(curRoutes) == 0 {
		return nil
	}

	link, err := netlink.LinkByName("lo")
	if err != nil {
		return errors.New("can't find device lo")
	}

	route := netlink.Route{
		LinkIndex: link.Attrs().Index,
		Dst:       dst,
		Table:     table,
		Scope:     unix.RT_SCOPE_HOST,
		Type:      unix.RTN_LOCAL,
	}

	if err = netlink.RouteDel(&route); err != nil && !errors.Is(err, syscall.ENOENT) {
		klog.Errorf("del route %v failed with err %v", route, err)
		return err
	}

	return nil
}

func handleRedirectFlow(conn net.Conn) {
	klog.V(5).Infof("accepting TCP connection from %s to %s", conn.RemoteAddr(), conn.LocalAddr())
	defer func() {
		if err := conn.Close(); err != nil {
			klog.Errorf("conn Close err: %v", err)
		}
	}()

	podIPPort := conn.LocalAddr().String()
	podIP, probePort, err := net.SplitHostPort(podIPPort)
	if err != nil {
		klog.Errorf("Get %s Pod IP and Port failed err: %v", podIPPort, err)
		return
	}

	port, err := strconv.ParseInt(probePort, 10, 32)
	if err != nil {
		klog.Errorf("failed to parse port number %q: %v", probePort, err)
		return
	}

	probePortInNs(podIP, int32(port), false, conn) // #nosec G115
}

func probePortInNs(podIP string, probePort int32, isTProxyProbe bool, conn net.Conn) bool {
	value, ok := customVPCPodIPToNs.Load(podIP)
	if !ok {
		klog.V(3).Infof("failed to get netns for pod with ip %s", podIP)
		return false
	}
	mapping, ok := value.(podNetworkNamespace)
	if !ok {
		klog.V(3).Infof("invalid netns mapping for pod with ip %s", podIP)
		return false
	}

	remoteConn, err := goTProxy.DialNamespace(goTProxy.NamespaceSocket, goTProxy.NamespaceRequest{NetNS: mapping.namespace, PodIP: podIP, Port: probePort})
	if err != nil {
		klog.V(3).Infof("failed to dial Pod %s:%d through namespace helper: %v", podIP, probePort, err)
		return false
	}
	defer remoteConn.Close()
	if isTProxyProbe {
		return true
	}

	var streamWait sync.WaitGroup
	streamConn := func(dst io.Writer, src io.Reader) {
		if _, err := io.Copy(dst, src); err != nil {
			klog.Errorf("copy TProxy stream failed: %v", err)
		}
		if tcp, ok := dst.(interface{ CloseWrite() error }); ok {
			_ = tcp.CloseWrite()
		}
	}
	streamWait.Go(func() { streamConn(remoteConn, conn) })
	streamWait.Go(func() { streamConn(conn, remoteConn) })
	streamWait.Wait()
	return true
}

func getProtocols(protocol string) []string {
	var protocols []string
	if protocol == kubeovnv1.ProtocolDual {
		protocols = append(protocols, kubeovnv1.ProtocolIPv4)
		protocols = append(protocols, kubeovnv1.ProtocolIPv6)
	} else {
		protocols = append(protocols, protocol)
	}
	return protocols
}

func GetDefaultRouteDst(protocol string) net.IPNet {
	var dst net.IPNet
	switch protocol {
	case kubeovnv1.ProtocolIPv4:
		dst = net.IPNet{
			IP:   net.IPv4zero,
			Mask: net.CIDRMask(0, 0),
		}
	case kubeovnv1.ProtocolIPv6:
		dst = net.IPNet{
			IP:   net.IPv6zero,
			Mask: net.CIDRMask(0, 0),
		}
	}
	return dst
}
