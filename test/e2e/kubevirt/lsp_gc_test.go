package kubevirt

import (
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	v1 "kubevirt.io/api/core/v1"

	"github.com/onsi/ginkgo/v2"

	"github.com/kubeovn/kube-ovn/pkg/ipam"
	"github.com/kubeovn/kube-ovn/pkg/ovs"
	"github.com/kubeovn/kube-ovn/pkg/util"
	"github.com/kubeovn/kube-ovn/test/e2e/framework"
)

var _ = framework.SerialDescribe("[group:kubevirt] VM port garbage collection", func() {
	f := framework.NewDefaultFramework("kubevirt-lsp-gc")

	framework.DisruptiveIt("should reclaim an orphaned VM NIC without releasing the remaining NIC's address", func() {
		f.SkipVersionPriorTo(1, 17, "This VM port garbage collection regression requires Kube-OVN v1.17 or later.")

		namespace := f.Namespace.Name
		subnetName := "subnet-" + framework.RandomSuffix()
		nadName := "nad-" + framework.RandomSuffix()
		vmName := "vm-" + framework.RandomSuffix()
		provider := fmt.Sprintf("%s.%s.ovn", nadName, namespace)
		primaryPort := ovs.PodNameToPortName(vmName, namespace, util.OvnProvider)
		attachmentPort := ovs.PodNameToPortName(vmName, namespace, provider)
		subnets, nads, vms := f.SubnetClient(), f.NetworkAttachmentDefinitionClientNS(namespace), f.VMClient()
		pods, ips := f.PodClient(), f.IPClient()
		const gcTimeout = 2 * time.Minute

		ginkgo.By("Creating a VM whose primary and Multus NICs use the same subnet")
		ginkgo.DeferCleanup(subnets.DeleteSync, subnetName)
		subnets.CreateSync(framework.MakeSubnet(subnetName, "", framework.RandomCIDR(f.ClusterIPFamily), "", "", util.OvnProvider, nil, nil, nil))
		ginkgo.DeferCleanup(nads.Delete, nadName)
		nads.Create(framework.MakeOVNNetworkAttachmentDefinition(nadName, namespace, provider, nil))
		vm := framework.MakeVMWithMultusNetwork(vmName, image, "small", new(v1.RunStrategyAlways), nadName)
		vm.Spec.Template.ObjectMeta.Annotations = map[string]string{
			util.LogicalSwitchAnnotation:                                subnetName,
			fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, provider): subnetName,
		}
		ginkgo.DeferCleanup(func() {
			vms.DeleteSync(vmName)
			for _, port := range []string{primaryPort, attachmentPort} {
				framework.ExpectNoError(ips.WaitToDisappear(port, time.Second, gcTimeout))
			}
		})
		vms.CreateSync(vm)
		launcher := getVMPod(pods, vmName)
		primaryIP, attachmentIP := ips.Get(primaryPort), ips.Get(attachmentPort)
		framework.ExpectEqual(primaryIP.Spec.Subnet, subnetName)
		framework.ExpectEqual(attachmentIP.Spec.Subnet, subnetName)
		framework.ExpectNotEmpty(primaryIP.Spec.IPAddress)
		framework.ExpectNotEmpty(attachmentIP.Spec.IPAddress)
		framework.ExpectNotEqual(primaryIP.Spec.IPAddress, attachmentIP.Spec.IPAddress)
		framework.ExpectMAC(primaryIP.Spec.MacAddress)

		ginkgo.By("Stopping the VM and shortening the controller GC interval")
		vms.StopSync(vmName)
		pods.WaitForNotFound(launcher.Name)
		// Roll out after the launcher disappears, with both NICs still in the VM template.
		// The new controller can restore both allocations without a pending Pod deletion.
		shortenControllerGCInterval(f)
		primaryUUID := vmPortUUID(primaryPort)
		framework.ExpectNotEmpty(primaryUUID)
		framework.ExpectNotEmpty(vmPortUUID(attachmentPort))
		framework.ExpectEqual(ips.Get(attachmentPort).UID, attachmentIP.UID)

		ginkgo.By("Removing the attachment from the stopped VM and waiting for periodic GC")
		vms.Patch(vmName, types.JSONPatchType, []byte(`[
			{"op":"remove","path":"/spec/template/spec/networks/1"},
			{"op":"remove","path":"/spec/template/spec/domain/devices/interfaces/1"}
		]`))
		framework.ExpectNoError(ips.WaitToDisappear(attachmentPort, time.Second, gcTimeout))
		framework.ExpectEqual(vmPortUUID(attachmentPort), "")
		framework.ExpectEqual(vmPortUUID(primaryPort), primaryUUID)
		retained := ips.Get(primaryPort)
		framework.ExpectEqual(retained.UID, primaryIP.UID)
		framework.ExpectEqual(retained.Spec.IPAddress, primaryIP.Spec.IPAddress)
		framework.ExpectEqual(retained.Spec.MacAddress, primaryIP.Spec.MacAddress)

		ginkgo.By("Reusing the reclaimed address from another Pod")
		reuse := framework.MakePod(namespace, "reuse-"+framework.RandomSuffix(), nil, map[string]string{
			util.LogicalSwitchAnnotation: subnetName,
			util.IPAddressAnnotation:     attachmentIP.Spec.IPAddress,
		}, "", nil, nil)
		ginkgo.DeferCleanup(pods.DeleteSync, reuse.Name)
		pods.CreateSync(reuse)
		reusePort := ovs.PodNameToPortName(reuse.Name, namespace, util.OvnProvider)
		framework.ExpectEqual(ips.Get(reusePort).Spec.IPAddress, attachmentIP.Spec.IPAddress)

		for _, reservation := range []struct{ name, annotation, value string }{
			{"IP", util.IPAddressAnnotation, primaryIP.Spec.IPAddress},
			{"MAC", util.MacAddressAnnotation, primaryIP.Spec.MacAddress},
		} {
			ginkgo.By("Verifying IPAM rejects a request for the retained VM " + reservation.name)
			conflict := framework.MakePod(namespace, "conflict-"+framework.RandomSuffix(), nil, map[string]string{
				util.LogicalSwitchAnnotation: subnetName,
				reservation.annotation:       reservation.value,
			}, "", nil, nil)
			ginkgo.DeferCleanup(pods.DeleteSync, conflict.Name)
			pods.Create(conflict)
			events := f.EventClient().WaitToHaveEvent(util.KindPod, conflict.Name, corev1.EventTypeWarning, "AcquireAddressFailed", "kube-ovn-controller", "")
			framework.ExpectTrue(slices.ContainsFunc(events, func(event corev1.Event) bool {
				return strings.Contains(event.Message, ipam.ErrConflict.Error())
			}), "expected an IPAM %s conflict, got %v", reservation.name, events)
		}
	})
})

func shortenControllerGCInterval(f *framework.Framework) {
	ginkgo.GinkgoHelper()
	deployments := f.DeploymentClientNS(framework.KubeOvnNamespace)
	original := deployments.Get("kube-ovn-controller")
	modified := original.DeepCopy()
	index := slices.IndexFunc(modified.Spec.Template.Spec.Containers, func(container corev1.Container) bool {
		return container.Name == "kube-ovn-controller"
	})
	framework.ExpectTrue(index >= 0, "expected a kube-ovn-controller container")
	container := &modified.Spec.Template.Spec.Containers[index]
	originalArgs := slices.Clone(container.Args)
	container.Args = append(slices.DeleteFunc(container.Args, func(arg string) bool {
		return strings.HasPrefix(arg, "--gc-interval=")
	}), "--gc-interval=5")
	ginkgo.DeferCleanup(func() {
		current := deployments.Get(original.Name)
		restored := current.DeepCopy()
		for i := range restored.Spec.Template.Spec.Containers {
			if restored.Spec.Template.Spec.Containers[i].Name == container.Name {
				restored.Spec.Template.Spec.Containers[i].Args = originalArgs
				deployments.PatchSync(current, restored)
				return
			}
		}
		framework.Failf("controller container %q disappeared during the test", container.Name)
	})
	deployments.PatchSync(original, modified)
}

func vmPortUUID(name string) string {
	ginkgo.GinkgoHelper()
	output, _, err := framework.NBExec("ovn-nbctl --data=bare --no-heading --columns=_uuid find Logical_Switch_Port name=" + name)
	framework.ExpectNoError(err, "find logical switch port %s", name)
	return strings.TrimSpace(string(output))
}
