package router_lb_rule

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientset "k8s.io/client-go/kubernetes"
	e2enode "k8s.io/kubernetes/test/e2e/framework/node"
	e2epodoutput "k8s.io/kubernetes/test/e2e/framework/pod/output"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/util"
	"github.com/kubeovn/kube-ovn/test/e2e/framework"
	"github.com/kubeovn/kube-ovn/test/e2e/framework/docker"
	"github.com/kubeovn/kube-ovn/test/e2e/framework/iproute"
	"github.com/kubeovn/kube-ovn/test/e2e/framework/kind"
)

const (
	dockerNetworkName = "kube-ovn-vlan"
	backendLabel      = "rlr-backend"
	backendPort       = int32(80)
	rlrFrontPort      = int32(8090)
)

func makeProviderNetwork(providerNetworkName string, exchangeLinkName bool, linkMap map[string]*iproute.Link) *kubeovnv1.ProviderNetwork {
	var defaultInterface string
	customInterfaces := make(map[string][]string)
	for node, link := range linkMap {
		if !strings.ContainsRune(node, '-') {
			continue
		}
		if defaultInterface == "" {
			defaultInterface = link.IfName
		} else if link.IfName != defaultInterface {
			customInterfaces[link.IfName] = append(customInterfaces[link.IfName], node)
		}
	}
	return framework.MakeProviderNetwork(providerNetworkName, exchangeLinkName, defaultInterface, customInterfaces, nil)
}

func curlRLR(f *framework.Framework, clientPodName, eipIP string, port int32) {
	ginkgo.GinkgoHelper()
	cmd := "curl -q -s --connect-timeout 5 --max-time 5 " + util.JoinHostPort(eipIP, port)
	// IPv6 underlay NAT/route/NDP convergence, and OVN LB backend updates right
	// after a StatefulSet scale operation, can take longer than a single probe
	// window and may briefly flap. Wait until the VIP is *consistently* reachable
	// (a few consecutive successes) instead of asserting on the first probe, so a
	// transient timeout during convergence does not fail the test.
	const wantConsecutive = 3
	ginkgo.By(fmt.Sprintf("Waiting for %s:%d to be reachable for %d consecutive requests from pod %s/%s",
		eipIP, port, wantConsecutive, f.Namespace.Name, clientPodName))
	consecutive := 0
	framework.WaitUntil(time.Second, time.Minute, func(_ context.Context) (bool, error) {
		if _, err := e2epodoutput.RunHostCmd(f.Namespace.Name, clientPodName, cmd); err != nil {
			consecutive = 0
			return false, nil
		}
		consecutive++
		return consecutive >= wantConsecutive, nil
	}, fmt.Sprintf("%s:%d is reachable for %d consecutive requests", eipIP, port, wantConsecutive))
}

var _ = framework.SerialDescribe("[group:rlr]", func() {
	f := framework.NewDefaultFramework("rlr")

	var skip bool
	var cs clientset.Interface
	var clusterName string
	var linkMap map[string]*iproute.Link
	var nodeNames []string

	var providerNetworkClient *framework.ProviderNetworkClient
	var vlanClient *framework.VlanClient
	var subnetClient *framework.SubnetClient
	var vpcClient *framework.VpcClient
	var vipClient *framework.VipClient
	var ovnEipClient *framework.OvnEipClient
	var stsClient *framework.StatefulSetClient
	var podClient *framework.PodClient
	var serviceClient *framework.ServiceClient
	var endpointsClient *framework.EndpointsClient
	var rlrClient *framework.RouterLBRuleClient
	var externalGatewayConfigCreated bool

	var (
		namespaceName                                  string
		suffix                                         string
		providerNetworkName, vlanName                  string
		externalSubnetName, vpcName, overlaySubnetName string
		eipName, lrpEipName, newEipName                string
		stsName, stsSvcName, clientPodName             string
		selRlrName                                     string
	)

	ginkgo.BeforeEach(func() {
		cs = f.ClientSet
		providerNetworkClient = f.ProviderNetworkClient()
		vlanClient = f.VlanClient()
		subnetClient = f.SubnetClient()
		vpcClient = f.VpcClient()
		vipClient = f.VipClient()
		ovnEipClient = f.OvnEipClient()
		stsClient = f.StatefulSetClient()
		podClient = f.PodClient()
		serviceClient = f.ServiceClient()
		endpointsClient = f.EndpointClient()
		rlrClient = f.RouterLBRuleClient()

		namespaceName = f.Namespace.Name
		suffix = framework.RandomSuffix()

		providerNetworkName = "external"
		vlanName = "vlan-" + suffix
		externalSubnetName = "external"
		vpcName = "vpc-" + suffix
		overlaySubnetName = "overlay-" + suffix
		eipName = "rlr-eip-" + suffix
		newEipName = "rlr-eip-new-" + suffix
		lrpEipName = vpcName + "-" + externalSubnetName
		stsName = "rlr-sts-" + suffix
		stsSvcName = stsName
		clientPodName = "rlr-client-" + suffix
		selRlrName = "sel-rlr-" + suffix

		if skip {
			ginkgo.Skip("RouterLBRule e2e only runs on Kind clusters")
		}
		externalGatewayConfigCreated = false
		f.SkipVersionPriorTo(1, 17, "RouterLBRule was introduced in v1.17")

		if clusterName == "" {
			ginkgo.By("Getting k8s nodes")
			k8sNodes, err := e2enode.GetReadySchedulableNodes(context.Background(), cs)
			framework.ExpectNoError(err)

			cluster, ok := kind.IsKindProvided(k8sNodes.Items[0].Spec.ProviderID)
			if !ok {
				skip = true
				ginkgo.Skip("RouterLBRule e2e only runs on Kind clusters")
			}
			clusterName = cluster
		}

		ginkgo.By("Ensuring docker network " + dockerNetworkName + " exists")
		dockerNetwork, err := docker.NetworkCreate(dockerNetworkName, f.HasIPv6(), true)
		framework.ExpectNoError(err, "creating docker network "+dockerNetworkName)

		ginkgo.By("Getting Kind nodes")
		nodes, err := kind.ListNodes(clusterName, "")
		framework.ExpectNoError(err)
		framework.ExpectNotEmpty(nodes)

		ginkgo.By("Connecting nodes to the docker network")
		err = kind.NetworkConnect(dockerNetwork.ID, nodes)
		framework.ExpectNoError(err, "connecting nodes to "+dockerNetworkName)

		ginkgo.By("Getting node links for the docker network")
		nodes, err = kind.ListNodes(clusterName, "")
		framework.ExpectNoError(err)

		linkMap = make(map[string]*iproute.Link, len(nodes))
		nodeNames = make([]string, 0, len(nodes))
		for _, node := range nodes {
			links, err := node.ListLinks()
			framework.ExpectNoError(err)
			for _, link := range links {
				if link.Address == node.NetworkSettings.Networks[dockerNetworkName].MacAddress.String() {
					linkMap[node.ID] = &link
					break
				}
			}
			framework.ExpectHaveKey(linkMap, node.ID)
			linkMap[node.Name()] = linkMap[node.ID]
			nodeNames = append(nodeNames, node.Name())
		}
	})

	ginkgo.AfterEach(func() {
		// This suite shares the "kube-ovn-vlan" docker network and the "external"
		// provider network (whose bridge keeps the node uplink eth1) with the
		// [Serial] underlay suite. If an earlier cleanup step fails, the rest of
		// this AfterEach is skipped and eth1 stays trapped in br-external, which
		// then breaks every subsequent underlay spec. Release the provider network
		// and the docker connection from deferred steps so they run even when a
		// preceding deletion fails (a panic in one deferred func still runs the
		// others). The docker disconnect is registered first so it runs last.
		defer func() {
			ginkgo.By("Disconnecting nodes from the docker network")
			dockerNetwork, err := docker.NetworkInspect(dockerNetworkName)
			if err == nil {
				if nodes, err := kind.ListNodes(clusterName, ""); err == nil {
					_ = kind.NetworkDisconnect(dockerNetwork.ID, nodes)
				}
			}
		}()
		defer func() {
			vlanClient.Delete(vlanName)
			providerNetworkClient.DeleteSync(providerNetworkName)
		}()
		cleanupExternalGatewayConfig := func() {
			if !externalGatewayConfigCreated {
				return
			}
			_ = cs.CoreV1().ConfigMaps(framework.KubeOvnNamespace).Delete(
				context.Background(), util.ExternalGatewayConfig, metav1.DeleteOptions{},
			)
			externalGatewayConfigCreated = false
		}
		defer cleanupExternalGatewayConfig()

		ginkgo.By("Cleaning up RouterLBRule resources")
		rlrClient.Delete(selRlrName)
		podClient.DeleteGracefully(clientPodName)
		stsClient.Delete(stsName)
		serviceClient.Delete(stsSvcName)

		framework.ExpectNoError(rlrClient.WaitToDisappear(selRlrName, 0, 2*time.Minute))
		podClient.WaitForNotFound(clientPodName)
		framework.ExpectNoError(stsClient.WaitToDisappear(stsName, 0, 2*time.Minute))

		ovnEipClient.DeleteSync(eipName)
		ovnEipClient.DeleteSync(newEipName)

		// Health-check VIP (named after the subnet) is created by the endpoint-slice
		// controller for OVN LB health checks but not deleted by handleDelRouterLBRule.
		vipClient.DeleteSync(overlaySubnetName)
		subnetClient.DeleteSync(overlaySubnetName)

		// Disable the external gateway before deleting its provider subnet. The
		// default VPC's external EIP otherwise keeps the subnet finalizer alive.
		cleanupExternalGatewayConfig()
		framework.WaitUntil(time.Second, 2*time.Minute, func(ctx context.Context) (bool, error) {
			defaultVpc, err := vpcClient.VpcInterface.Get(ctx, util.DefaultVpc, metav1.GetOptions{})
			if err != nil {
				return false, err
			}
			return !defaultVpc.Spec.EnableExternal && !defaultVpc.Status.EnableExternal, nil
		}, "default VPC external gateway is disabled")

		// The default VPC does not remove its external EIP when the gateway
		// ConfigMap is deleted, so remove it explicitly before deleting the subnet.
		ovnEipClient.DeleteSync("ovn-cluster-external")
		framework.ExpectNoError(ovnEipClient.WaitToDisappear("ovn-cluster-external", 0, 2*time.Minute))

		// Delete the VPC before its auto-created LRP EIP "vpc-<name>-external":
		// while the VPC still has enableExternal=true its controller re-allocates
		// the LRP EIP as fast as the test deletes it, so deleting the LRP EIP first
		// would never converge. Deleting the VPC releases the external connection,
		// after which the LRP EIP can be removed for good.
		vpcClient.DeleteSync(vpcName)
		ovnEipClient.DeleteSync(lrpEipName)

		subnetClient.DeleteSync(externalSubnetName)
	})

	// setupRouterLBRuleUnderlay creates the provider network, vlan and external underlay
	// subnet, and enables the centralized external gateway.
	setupRouterLBRuleUnderlay := func() {
		ginkgo.GinkgoHelper()

		ginkgo.By("Creating provider network " + providerNetworkName)
		pn := makeProviderNetwork(providerNetworkName, false, linkMap)
		_ = providerNetworkClient.CreateSync(pn)

		ginkgo.By("Creating vlan " + vlanName)
		vlan := framework.MakeVlan(vlanName, providerNetworkName, 0)
		_ = vlanClient.Create(vlan)

		ginkgo.By("Getting docker network IPAM config")
		dockerNetwork, err := docker.NetworkInspect(dockerNetworkName)
		framework.ExpectNoError(err)

		var cidrV4, cidrV6, gatewayV4, gatewayV6 string
		for _, config := range dockerNetwork.IPAM.Config {
			switch util.CheckProtocol(config.Subnet.String()) {
			case kubeovnv1.ProtocolIPv4:
				if f.HasIPv4() {
					cidrV4 = config.Subnet.String()
					gatewayV4 = config.Gateway.String()
				}
			case kubeovnv1.ProtocolIPv6:
				if f.HasIPv6() {
					cidrV6 = config.Subnet.String()
					gatewayV6 = config.Gateway.String()
				}
			}
		}
		cidrParts := make([]string, 0, 2)
		gatewayParts := make([]string, 0, 2)
		if f.HasIPv4() {
			framework.ExpectNotEmpty(cidrV4, "docker network must have an IPv4 subnet")
			cidrParts = append(cidrParts, cidrV4)
			gatewayParts = append(gatewayParts, gatewayV4)
		}
		if f.HasIPv6() {
			framework.ExpectNotEmpty(cidrV6, "docker network must have an IPv6 subnet")
			cidrParts = append(cidrParts, cidrV6)
			gatewayParts = append(gatewayParts, gatewayV6)
		}
		excludeIPs := make([]string, 0)
		for _, container := range dockerNetwork.Containers {
			if container.IPv4Address.IsValid() && f.HasIPv4() {
				excludeIPs = append(excludeIPs, container.IPv4Address.Addr().String())
			}
			if container.IPv6Address.IsValid() && f.HasIPv6() {
				excludeIPs = append(excludeIPs, container.IPv6Address.Addr().String())
			}
		}

		ginkgo.By("Creating external underlay subnet " + externalSubnetName)
		externalSubnet := framework.MakeSubnet(externalSubnetName, vlanName, strings.Join(cidrParts, ","), strings.Join(gatewayParts, ","), "", "", excludeIPs, nil, nil)
		_ = subnetClient.CreateSync(externalSubnet)

		// RouterLBRule EIP traffic needs the underlay external gateway. The
		// conformance job starts without the optional external-gateway ConfigMap,
		// so enable a centralized gateway for the nodes attached above.
		ginkgo.By("Enabling the external gateway")
		externalGatewayConfig := &corev1.ConfigMap{
			Name:      util.ExternalGatewayConfig,
			Namespace: framework.KubeOvnNamespace,
			Data: map[string]string{
				"enable-external-gw": "true",
				"external-gw-nodes":  strings.Join(nodeNames, ","),
				"type":               kubeovnv1.GWCentralizedType,
				"external-gw-nic":    pn.Spec.DefaultInterface,
				"external-gw-addr":   strings.Join(gatewayParts, ","),
			},
		}
		_, err = cs.CoreV1().ConfigMaps(framework.KubeOvnNamespace).Create(
			context.Background(), externalGatewayConfig, metav1.CreateOptions{},
		)
		framework.ExpectNoError(err, "creating external gateway config")
		externalGatewayConfigCreated = true
		framework.WaitUntil(time.Second, 2*time.Minute, func(ctx context.Context) (bool, error) {
			k8sNodes, err := e2enode.GetReadySchedulableNodes(ctx, cs)
			if err != nil {
				return false, nil
			}
			for _, node := range k8sNodes.Items {
				if node.Labels[util.ExGatewayLabel] != "true" {
					return false, nil
				}
			}
			return true, nil
		}, "external gateway nodes are ready")
	}

	// setupRouterLBRuleVPC creates the VPC with its overlay subnet and a NAT EIP, and returns
	// the EIP addresses and their VIP annotation value.
	setupRouterLBRuleVPC := func() (eipIPs []string, eipVip string) {
		ginkgo.GinkgoHelper()

		ginkgo.By("Creating VPC " + vpcName + " with enableExternal=true")
		vpc := framework.MakeVpc(vpcName, "", true, false, []string{namespaceName})
		_ = vpcClient.CreateSync(vpc)

		ginkgo.By("Creating overlay subnet " + overlaySubnetName)
		overlayCIDR := framework.RandomCIDR(f.ClusterIPFamily)
		overlaySubnet := framework.MakeSubnet(overlaySubnetName, "", overlayCIDR, "", vpcName, util.OvnProvider, nil, nil, nil)
		_ = subnetClient.CreateSync(overlaySubnet)

		// --- Create NAT EIP ---
		ginkgo.By("Creating NAT OvnEip " + eipName)
		eip := framework.MakeOvnEip(eipName, externalSubnetName, "", "", "", util.OvnEipTypeNAT)
		eip = ovnEipClient.CreateSync(eip)
		eipIPs = make([]string, 0, 2)
		if eip.Status.V4Ip != "" {
			eipIPs = append(eipIPs, eip.Status.V4Ip)
		}
		if eip.Status.V6Ip != "" {
			eipIPs = append(eipIPs, eip.Status.V6Ip)
		}
		framework.ExpectNotEmpty(eipIPs, "EIP must have at least one IP address")
		// eipVip matches the controller's annotation format: "v4" or "v6" or "v4,v6"
		eipVipParts := make([]string, 0, 2)
		if eip.Status.V4Ip != "" {
			eipVipParts = append(eipVipParts, eip.Status.V4Ip)
		}
		if eip.Status.V6Ip != "" {
			eipVipParts = append(eipVipParts, eip.Status.V6Ip)
		}
		eipVip = strings.Join(eipVipParts, ",")

		// --- Wait for LRP EIP auto-created by VPC controller ---
		ginkgo.By("Waiting for LRP EIP " + lrpEipName + " to become ready")
		framework.WaitUntil(2*time.Second, 2*time.Minute, func(_ context.Context) (bool, error) {
			lrpEip, err := ovnEipClient.OvnEipInterface.Get(context.TODO(), lrpEipName, metav1.GetOptions{})
			if err != nil {
				return false, nil
			}
			return lrpEip.Status.Ready, nil
		}, "LRP EIP "+lrpEipName+" is ready")
		return eipIPs, eipVip
	}

	// setupRouterLBRulePods creates the two backend pods and the client pod.
	setupRouterLBRulePods := func() *appsv1.StatefulSet {
		ginkgo.GinkgoHelper()

		ginkgo.By("Creating StatefulSet " + stsName + " in subnet " + overlaySubnetName)
		labels := map[string]string{"app": backendLabel}
		annotations := map[string]string{util.LogicalSwitchAnnotation: overlaySubnetName}
		sts := framework.MakeStatefulSet(stsName, stsSvcName, 2, labels, framework.AgnhostImage)
		sts.Spec.Template.Annotations = annotations
		sts.Spec.Template.Spec.Containers[0].Command = []string{"/agnhost", "netexec", "--http-port", "80"}
		sts = stsClient.CreateSync(sts)

		ginkgo.By("Creating client pod " + clientPodName)
		clientPod := framework.MakePod(namespaceName, clientPodName, nil,
			map[string]string{util.LogicalSwitchAnnotation: overlaySubnetName},
			framework.AgnhostImage, nil, nil)
		podClient.CreateSync(clientPod)
		return sts
	}

	// setupRouterLBRuleBackends prepares the underlay external network, the VPC with its
	// overlay subnet, a NAT EIP, two backend pods and a client pod.
	setupRouterLBRuleBackends := func() (sts *appsv1.StatefulSet, eipIPs []string, eipVip string) {
		ginkgo.GinkgoHelper()

		setupRouterLBRuleUnderlay()
		eipIPs, eipVip = setupRouterLBRuleVPC()
		sts = setupRouterLBRulePods()
		return sts, eipIPs, eipVip
	}

	framework.ConformanceIt("should create Service and Endpoints for selector mode, update on scale, and clean up on delete", func() {
		sts, eipIPs, eipVip := setupRouterLBRuleBackends()

		pods := stsClient.GetPods(sts)
		framework.ExpectHaveLen(pods.Items, 2)

		// =========================================================
		// 1. Selector mode
		// =========================================================
		ginkgo.By("1. Creating RouterLBRule with selector")
		selPorts := []kubeovnv1.RouterLBRulePort{{
			Name:       "http",
			Port:       rlrFrontPort,
			TargetPort: backendPort,
			Protocol:   "TCP",
		}}
		selRule := framework.MakeRouterLBRule(selRlrName, vpcName, eipName, namespaceName,
			"", []string{"app:" + backendLabel}, nil, selPorts)
		selRule = rlrClient.CreateSync(selRule, framework.RouterLBRuleIsReady, "Status.Service is set")

		ginkgo.By("Verifying selector RLR Status.Service")
		expectedSvc := fmt.Sprintf("%s/rlr-%s", namespaceName, selRlrName)
		framework.ExpectEqual(selRule.Status.Service, expectedSvc)

		ginkgo.By("Verifying headless Service rlr-" + selRlrName + " exists")
		svcName := "rlr-" + selRlrName
		svc, err := serviceClient.ServiceInterface.Get(context.TODO(), svcName, metav1.GetOptions{})
		framework.ExpectNoError(err)
		framework.ExpectEqual(svc.Spec.ClusterIP, corev1.ClusterIPNone)
		framework.ExpectEqual(svc.Annotations[util.RouterLBRuleVipsAnnotation], eipVip)
		framework.ExpectEqual(svc.Annotations[util.LogicalRouterAnnotation], vpcName)

		ginkgo.By("Verifying Endpoints contain backend pod IPs")
		framework.WaitUntil(time.Second, time.Minute, func(_ context.Context) (bool, error) {
			eps, err := endpointsClient.EndpointsInterface.Get(context.TODO(), svcName, metav1.GetOptions{})
			if err != nil || len(eps.Subsets) == 0 {
				return false, nil
			}
			return len(eps.Subsets[0].Addresses) == 2, nil
		}, "Endpoints has 2 addresses")

		eps, err := endpointsClient.EndpointsInterface.Get(context.TODO(), svcName, metav1.GetOptions{})
		framework.ExpectNoError(err)
		framework.ExpectHaveLen(eps.Subsets, 1)
		epIPs := make([]string, 0, len(eps.Subsets[0].Addresses))
		for _, addr := range eps.Subsets[0].Addresses {
			epIPs = append(epIPs, addr.IP)
		}
		for _, pod := range pods.Items {
			framework.ExpectContainElement(epIPs, pod.Status.PodIP)
		}
		framework.ExpectEqual(eps.Subsets[0].Ports[0].Port, backendPort)

		ginkgo.By("Checking TCP connectivity via EIP (selector mode)")
		for _, ip := range eipIPs {
			curlRLR(f, clientPodName, ip, rlrFrontPort)
		}

		// =========================================================
		// 2. Scale backends: 2 → 3
		// =========================================================
		ginkgo.By("2. Scaling StatefulSet to 3 replicas")
		newSts := sts.DeepCopy()
		replicas := int32(3)
		newSts.Spec.Replicas = &replicas
		_ = stsClient.PatchSync(sts, newSts)

		framework.WaitUntil(time.Second, 2*time.Minute, func(_ context.Context) (bool, error) {
			eps, err := endpointsClient.EndpointsInterface.Get(context.TODO(), svcName, metav1.GetOptions{})
			if err != nil || len(eps.Subsets) == 0 {
				return false, nil
			}
			return len(eps.Subsets[0].Addresses) == 3, nil
		}, "Endpoints has 3 addresses after scale-up")

		ginkgo.By("Checking TCP connectivity with 3 replicas")
		for _, ip := range eipIPs {
			curlRLR(f, clientPodName, ip, rlrFrontPort)
		}

		ginkgo.By("Scaling StatefulSet back to 1 replica")
		curSts := stsClient.Get(stsName)
		newSts = curSts.DeepCopy()
		one := int32(1)
		newSts.Spec.Replicas = &one
		_ = stsClient.PatchSync(curSts, newSts)

		framework.WaitUntil(time.Second, 2*time.Minute, func(_ context.Context) (bool, error) {
			eps, err := endpointsClient.EndpointsInterface.Get(context.TODO(), svcName, metav1.GetOptions{})
			if err != nil || len(eps.Subsets) == 0 {
				return false, nil
			}
			return len(eps.Subsets[0].Addresses) == 1, nil
		}, "Endpoints has 1 address after scale-down")

		ginkgo.By("Checking TCP connectivity with 1 replica")
		for _, ip := range eipIPs {
			curlRLR(f, clientPodName, ip, rlrFrontPort)
		}

		// =========================================================
		// 3. Detach EIP, verify drop, attach new EIP, verify restore
		// =========================================================
		ginkgo.By("3. Detaching EIP from RLR by clearing Spec.OvnEip")
		curRule := rlrClient.Get(selRlrName)
		detRule := curRule.DeepCopy()
		detRule.Spec.OvnEip = ""
		_ = rlrClient.Patch(curRule, detRule)

		ginkgo.By("Verifying connectivity drops after EIP detach")
		framework.WaitUntil(time.Second, time.Minute, func(_ context.Context) (bool, error) {
			for _, ip := range eipIPs {
				_, err := e2epodoutput.RunHostCmd(namespaceName, clientPodName,
					"curl -q -s --connect-timeout 3 --max-time 3 "+util.JoinHostPort(ip, rlrFrontPort))
				if err == nil {
					return false, nil
				}
			}
			return true, nil
		}, fmt.Sprintf("all EIP IPs %v unreachable after EIP detach", eipIPs))

		ginkgo.By("Creating new EIP " + newEipName)
		newEip := framework.MakeOvnEip(newEipName, externalSubnetName, "", "", "", util.OvnEipTypeNAT)
		newEip = ovnEipClient.CreateSync(newEip)
		newEipIPs := make([]string, 0, 2)
		if newEip.Status.V4Ip != "" {
			newEipIPs = append(newEipIPs, newEip.Status.V4Ip)
		}
		if newEip.Status.V6Ip != "" {
			newEipIPs = append(newEipIPs, newEip.Status.V6Ip)
		}
		framework.ExpectNotEmpty(newEipIPs, "new EIP must have at least one IP address")
		newEipVipParts := make([]string, 0, 2)
		if newEip.Status.V4Ip != "" {
			newEipVipParts = append(newEipVipParts, newEip.Status.V4Ip)
		}
		if newEip.Status.V6Ip != "" {
			newEipVipParts = append(newEipVipParts, newEip.Status.V6Ip)
		}
		newEipVip := strings.Join(newEipVipParts, ",")

		ginkgo.By("Attaching new EIP " + newEipName + " to RLR")
		curRule = rlrClient.Get(selRlrName)
		updRule := curRule.DeepCopy()
		updRule.Spec.OvnEip = newEipName
		_ = rlrClient.Patch(curRule, updRule)

		ginkgo.By("Waiting for Service annotation to reflect new EIP VIP " + newEipVip)
		framework.WaitUntil(time.Second, 2*time.Minute, func(_ context.Context) (bool, error) {
			svc, err := serviceClient.ServiceInterface.Get(context.TODO(), svcName, metav1.GetOptions{})
			if err != nil {
				return false, nil
			}
			return svc.Annotations[util.RouterLBRuleVipsAnnotation] == newEipVip, nil
		}, "Service annotation has new EIP VIP")

		ginkgo.By("Verifying connectivity via new EIP")
		for _, ip := range newEipIPs {
			curlRLR(f, clientPodName, ip, rlrFrontPort)
		}

		// =========================================================
		// 4. Delete new EIP, verify connectivity drops
		// =========================================================
		ginkgo.By("4. Deleting new EIP " + newEipName)
		ovnEipClient.DeleteSync(newEipName)

		ginkgo.By("Verifying connectivity drops after EIP deletion")
		framework.WaitUntil(time.Second, time.Minute, func(_ context.Context) (bool, error) {
			for _, ip := range newEipIPs {
				_, err := e2epodoutput.RunHostCmd(namespaceName, clientPodName,
					"curl -q -s --connect-timeout 3 --max-time 3 "+util.JoinHostPort(ip, rlrFrontPort))
				if err == nil {
					return false, nil
				}
			}
			return true, nil
		}, fmt.Sprintf("all EIP IPs %v unreachable after EIP deletion", newEipIPs))

		// =========================================================
		// 5. Delete cleans up Service
		// =========================================================
		ginkgo.By("5. Deleting selector RLR and verifying Service is removed")
		rlrClient.DeleteSync(selRlrName)

		framework.WaitUntil(time.Second, time.Minute, func(_ context.Context) (bool, error) {
			_, err := serviceClient.ServiceInterface.Get(context.TODO(), "rlr-"+selRlrName, metav1.GetOptions{})
			return err != nil, nil
		}, "Service rlr-"+selRlrName+" is deleted")

		// Direct-endpoint RLR deleted in AfterEach.

		_ = nodeNames // used in BeforeEach linkMap construction
	})

	framework.ConformanceIt("should apply, update in place and reset the OVN health check options", func() {
		f.SkipVersionPriorTo(1, 18, "Configurable RouterLBRule health check options were introduced in v1.18")
		_, eipIPs, _ := setupRouterLBRuleBackends()

		ginkgo.By("Creating RouterLBRule " + selRlrName + " with health check options")
		configured := kubeovnv1.LBRuleHealthCheck{Interval: 7, Timeout: 30, SuccessCount: 2, FailureCount: 4}
		selPorts := []kubeovnv1.RouterLBRulePort{{Name: "http", Port: rlrFrontPort, TargetPort: backendPort, Protocol: "TCP"}}
		rule := framework.MakeRouterLBRule(selRlrName, vpcName, eipName, namespaceName,
			"", []string{"app:" + backendLabel}, nil, selPorts)
		rule.Annotations = map[string]string{util.ServiceHealthCheck: "true"}
		rule.Spec.HealthCheck = configured.DeepCopy()
		_ = rlrClient.CreateSync(rule, framework.RouterLBRuleIsReady, "Status.Service is set")

		vipEndpoints := make([]string, 0, len(eipIPs))
		for _, ip := range eipIPs {
			vipEndpoints = append(vipEndpoints, util.JoinHostPort(ip, rlrFrontPort))
		}
		created := make(map[string]string, len(vipEndpoints))
		for _, vipEndpoint := range vipEndpoints {
			ginkgo.By("Waiting for the OVN health check of " + vipEndpoint + " to use the configured options")
			created[vipEndpoint] = framework.WaitForLoadBalancerHealthCheckOptions(vipEndpoint, framework.LBRuleHealthCheckOptions(configured)).UUID
		}

		ginkgo.By("Updating the interval of RouterLBRule " + selRlrName)
		curRule := rlrClient.Get(selRlrName)
		updRule := curRule.DeepCopy()
		updRule.Spec.HealthCheck.Interval = 9
		_ = rlrClient.Patch(curRule, updRule)
		configured.Interval = 9
		for _, vipEndpoint := range vipEndpoints {
			updated := framework.WaitForLoadBalancerHealthCheckOptions(vipEndpoint, framework.LBRuleHealthCheckOptions(configured))
			framework.ExpectEqual(updated.UUID, created[vipEndpoint], "health check must be updated in place")
		}

		ginkgo.By("Removing the health check options of RouterLBRule " + selRlrName)
		curRule = rlrClient.Get(selRlrName)
		updRule = curRule.DeepCopy()
		updRule.Spec.HealthCheck = nil
		_ = rlrClient.Patch(curRule, updRule)
		for _, vipEndpoint := range vipEndpoints {
			restored := framework.WaitForLoadBalancerHealthCheckOptions(vipEndpoint, framework.LBRuleHealthCheckOptions(framework.DefaultLBRuleHealthCheck()))
			framework.ExpectEqual(restored.UUID, created[vipEndpoint], "health check must be reset in place")
		}

		svc, err := serviceClient.ServiceInterface.Get(context.TODO(), "rlr-"+selRlrName, metav1.GetOptions{})
		framework.ExpectNoError(err)
		for _, key := range util.ServiceHealthCheckOptionAnnotations {
			framework.ExpectNotHaveKey(svc.Annotations, key)
		}
	})
})
