package switch_lb_rule

import (
	"context"
	"time"

	"github.com/onsi/ginkgo/v2"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/util"
	"github.com/kubeovn/kube-ovn/test/e2e/framework"
)

var _ = framework.Describe("[group:slr-health-check-options]", func() {
	f := framework.NewDefaultFramework("slr-hc-options")

	var (
		switchLBRuleClient *framework.SwitchLBRuleClient
		stsClient          *framework.StatefulSetClient
		subnetClient       *framework.SubnetClient
		vpcClient          *framework.VpcClient
		serviceClient      *framework.ServiceClient

		namespaceName, suffix   string
		vpcName, subnetName     string
		slrName, svcName, label string
		stsName                 string
	)

	ginkgo.BeforeEach(func() {
		f.SkipVersionPriorTo(1, 18, "Configurable SwitchLBRule health check options were introduced in v1.18")
		if !f.IsIPv4() {
			ginkgo.Skip("IPv6 is not supported for SwitchLBRule healthchecks yet")
		}

		switchLBRuleClient = f.SwitchLBRuleClient()
		stsClient = f.StatefulSetClient()
		subnetClient = f.SubnetClient()
		vpcClient = f.VpcClient()
		serviceClient = f.ServiceClient()

		suffix = framework.RandomSuffix()
		namespaceName = f.Namespace.Name
		vpcName = generateVpcName(suffix)
		subnetName = generateSubnetName(suffix)
		slrName = "slr-hc-" + suffix
		svcName = generateServiceName(slrName)
		stsName = "sts-hc-" + suffix
		label = "app-hc-" + suffix

		ginkgo.DeferCleanup(func() {
			ginkgo.By("Deleting switch-lb-rule " + slrName)
			switchLBRuleClient.DeleteSync(slrName)
			ginkgo.By("Deleting statefulset " + stsName)
			stsClient.Delete(stsName)
			framework.ExpectNoError(stsClient.WaitToDisappear(stsName, 0, 2*time.Minute))
			ginkgo.By("Deleting subnet " + subnetName)
			subnetClient.DeleteSync(subnetName)
			ginkgo.By("Deleting VPC " + vpcName)
			vpcClient.DeleteSync(vpcName)
		})

		ginkgo.By("Creating custom VPC " + vpcName)
		vpc := framework.MakeVpc(vpcName, "", false, false, []string{namespaceName})
		_ = vpcClient.CreateSync(vpc)

		ginkgo.By("Creating custom subnet " + subnetName)
		subnet := framework.MakeSubnet(subnetName, "", framework.RandomCIDR(f.ClusterIPFamily), "", vpcName, "", nil, nil, nil)
		_ = subnetClient.CreateSync(subnet)
	})

	framework.ConformanceIt("should apply, update in place and reset the OVN health check options", func() {
		svc := createHealthCheckBackends(stsClient, serviceClient, stsName, svcName, subnetName, label)
		vipEndpoint := util.JoinHostPort(svc.Spec.ClusterIPs[0], 8080)

		ginkgo.By("Creating SwitchLBRule " + slrName + " with health check options")
		configured := kubeovnv1.LBRuleHealthCheck{Interval: 7, Timeout: 30, SuccessCount: 2, FailureCount: 4}
		slrPorts := []kubeovnv1.SwitchLBRulePort{{Name: "http", Port: 8080, TargetPort: 80, Protocol: "TCP"}}
		slr := framework.MakeSwitchLBRule(slrName, namespaceName, svc.Spec.ClusterIPs[0], corev1.ServiceAffinityNone,
			map[string]string{util.LogicalSwitchAnnotation: subnetName},
			[]string{"app:" + label}, nil, slrPorts)
		slr.Spec.HealthCheck = configured.DeepCopy()
		_ = switchLBRuleClient.Create(slr)

		ginkgo.By("Waiting for the OVN health check of " + vipEndpoint + " to use the configured options")
		created := framework.WaitForLoadBalancerHealthCheckOptions(vipEndpoint, framework.LBRuleHealthCheckOptions(configured))
		svc, err := serviceClient.ServiceInterface.Get(context.TODO(), svcName, metav1.GetOptions{})
		framework.ExpectNoError(err)
		framework.ExpectHaveKeyWithValue(svc.Annotations, util.ServiceHealthCheckIntervalAnnotation, "7")

		ginkgo.By("Updating the failure count of SwitchLBRule " + slrName)
		patchSwitchLBRuleHealthCheck(switchLBRuleClient, slrName, func(hc *kubeovnv1.LBRuleHealthCheck) *kubeovnv1.LBRuleHealthCheck {
			hc.FailureCount = 6
			return hc
		})
		configured.FailureCount = 6
		updated := framework.WaitForLoadBalancerHealthCheckOptions(vipEndpoint, framework.LBRuleHealthCheckOptions(configured))
		framework.ExpectEqual(updated.UUID, created.UUID, "health check must be updated in place")

		ginkgo.By("Removing the health check options of SwitchLBRule " + slrName)
		patchSwitchLBRuleHealthCheck(switchLBRuleClient, slrName, func(*kubeovnv1.LBRuleHealthCheck) *kubeovnv1.LBRuleHealthCheck {
			return nil
		})
		restored := framework.WaitForLoadBalancerHealthCheckOptions(vipEndpoint, framework.LBRuleHealthCheckOptions(framework.DefaultLBRuleHealthCheck()))
		framework.ExpectEqual(restored.UUID, created.UUID, "health check must be reset in place")

		svc, err = serviceClient.ServiceInterface.Get(context.TODO(), svcName, metav1.GetOptions{})
		framework.ExpectNoError(err)
		for _, key := range util.ServiceHealthCheckOptionAnnotations {
			framework.ExpectNotHaveKey(svc.Annotations, key)
		}
	})
})

// createHealthCheckBackends creates the backend StatefulSet and the Service that provides the VIP.
func createHealthCheckBackends(stsClient *framework.StatefulSetClient, serviceClient *framework.ServiceClient,
	stsName, svcName, subnetName, label string,
) *corev1.Service {
	ginkgo.By("Creating statefulset " + stsName)
	labels := map[string]string{"app": label}
	sts := framework.MakeStatefulSet(stsName, stsName, 1, labels, framework.AgnhostImage)
	sts.Spec.Template.Annotations = map[string]string{util.LogicalSwitchAnnotation: subnetName}
	sts.Spec.Template.Spec.Containers[0].Command = []string{"/agnhost", "netexec", "--http-port", "80"}
	_ = stsClient.CreateSync(sts)

	ginkgo.By("Creating service to get VIP")
	ports := []corev1.ServicePort{{
		Name:       "http",
		Protocol:   corev1.ProtocolTCP,
		Port:       8080,
		TargetPort: intstr.FromInt32(80),
	}}
	svc := framework.MakeService(svcName, corev1.ServiceTypeClusterIP,
		map[string]string{util.LogicalSwitchAnnotation: subnetName},
		labels, ports, corev1.ServiceAffinityNone)
	return serviceClient.CreateSync(svc, func(s *corev1.Service) (bool, error) {
		return len(s.Spec.ClusterIPs) != 0, nil
	}, "cluster ips are not empty")
}

// patchSwitchLBRuleHealthCheck replaces the health check of a SwitchLBRule with the result of mutate.
func patchSwitchLBRuleHealthCheck(client *framework.SwitchLBRuleClient, name string,
	mutate func(*kubeovnv1.LBRuleHealthCheck) *kubeovnv1.LBRuleHealthCheck,
) {
	slr := client.Get(name)
	modified := slr.DeepCopy()
	modified.Spec.HealthCheck = mutate(modified.Spec.HealthCheck)
	_ = client.Patch(slr, modified)
}
