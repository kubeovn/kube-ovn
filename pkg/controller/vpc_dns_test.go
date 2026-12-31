package controller

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	nadv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	corelisters "k8s.io/client-go/listers/core/v1"
	ktesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/keymutex"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	kubeovnlister "github.com/kubeovn/kube-ovn/pkg/client/listers/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func newTestDNSDeployment(namespace, name, k8sApp, containerName, image string) *appsv1.Deployment {
	return &appsv1.Deployment{
		Namespace: namespace,
		Name:      name,
		Labels:    map[string]string{CorednsLabelKey: k8sApp},
		Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: containerName, Image: image}},
		}}},
	}
}

// saveVpcDNSGlobals restores the package level vpc-dns config when the test ends
func saveVpcDNSGlobals(t *testing.T) {
	t.Helper()
	image, vip, nad, provider, version, host, port, enabled := corednsImage, corednsVip, nadName, nadProvider, cmVersion, k8sServiceHost, k8sServicePort, enableCoreDNS
	applied, synced := appliedEnableCoreDNS, vpcDNSConfigSynced
	t.Cleanup(func() {
		corednsImage, corednsVip, nadName, nadProvider, cmVersion, k8sServiceHost, k8sServicePort, enableCoreDNS = image, vip, nad, provider, version, host, port, enabled
		appliedEnableCoreDNS, vpcDNSConfigSynced = applied, synced
	})
}

func newVpcDNSTestController(t *testing.T, kubeObjects []runtime.Object, configMaps ...*corev1.ConfigMap) *Controller {
	t.Helper()
	cmIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	for _, cm := range configMaps {
		require.NoError(t, cmIndexer.Add(cm))
	}
	return &Controller{
		config: &Configuration{
			PodNamespace: metav1.NamespaceSystem,
			KubeClient:   fake.NewClientset(kubeObjects...),
		},
		configMapsLister: corelisters.NewConfigMapLister(cmIndexer),
		vpcDNSLister:     kubeovnlister.NewVpcDnsLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})),
		vpcDNSKeyMutex:   keymutex.NewHashed(0),
	}
}

func TestGetDefaultCoreDNSImage(t *testing.T) {
	ns := metav1.NamespaceSystem
	tests := []struct {
		name        string
		objects     []runtime.Object
		expected    string
		expectedErr string
	}{
		{
			name: "kubeadm deployment named coredns",
			objects: []runtime.Object{
				newTestDNSDeployment(ns, "coredns", "kube-dns", "coredns", "registry.k8s.io/coredns/coredns:v1.12.0"),
				newTestDNSDeployment(ns, "another-dns", "kube-dns", "coredns", "example.com/coredns:other"),
			},
			expected: "registry.k8s.io/coredns/coredns:v1.12.0",
		},
		{
			name: "deployment named coredns without coredns container",
			objects: []runtime.Object{
				newTestDNSDeployment(ns, "coredns", "kube-dns", "dns", "example.com/dns:v1"),
				newTestDNSDeployment(ns, "another-dns", "kube-dns", "coredns", "example.com/coredns:other"),
			},
			expectedErr: "coredns container not found",
		},
		{
			name: "rke2 deployment found by label",
			objects: []runtime.Object{
				newTestDNSDeployment(ns, "rke2-coredns-rke2-coredns", "kube-dns", "coredns", "rancher/hardened-coredns:v1.14.7-build20261020"),
				newTestDNSDeployment(ns, "rke2-coredns-rke2-coredns-autoscaler", "kube-dns-autoscaler", "autoscaler", "rancher/hardened-cluster-autoscaler:v1"),
			},
			expected: "rancher/hardened-coredns:v1.14.7-build20261020",
		},
		{
			name: "first labeled deployment by name with a coredns container",
			objects: []runtime.Object{
				newTestDNSDeployment(ns, "0-dns", "other", "coredns", "example.com/coredns:unlabeled"),
				newTestDNSDeployment(ns, "c-dns", "kube-dns", "coredns", "example.com/coredns:c"),
				newTestDNSDeployment(ns, "a-dns", "kube-dns", "dns", "example.com/dns:a"),
				newTestDNSDeployment(ns, "b-dns", "kube-dns", "coredns", "example.com/coredns:b"),
			},
			expected: "example.com/coredns:b",
		},
		{
			name: "no coredns deployment in kube-system",
			objects: []runtime.Object{
				newTestDNSDeployment(metav1.NamespaceDefault, "coredns", "kube-dns", "coredns", "example.com/coredns:default"),
			},
			expectedErr: "no deployment named coredns or labeled k8s-app=kube-dns",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newVpcDNSTestController(t, tt.objects)
			// the fake tracker lists sorted by name, reverse the list so the sort in getDefaultCoreDNSImage is tested
			client := c.config.KubeClient.(*fake.Clientset)
			client.PrependReactor("list", "deployments", func(action ktesting.Action) (bool, runtime.Object, error) {
				obj, err := client.Tracker().List(appsv1.SchemeGroupVersion.WithResource("deployments"),
					appsv1.SchemeGroupVersion.WithKind("Deployment"), action.GetNamespace())
				if err != nil {
					return true, nil, err
				}
				list := obj.(*appsv1.DeploymentList)
				slices.Reverse(list.Items)
				return true, list, nil
			})

			image, err := c.getDefaultCoreDNSImage()
			if tt.expectedErr != "" {
				require.ErrorContains(t, err, tt.expectedErr)
				require.Empty(t, image)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.expected, image)
		})
	}
}

func TestResyncVpcDNSConfigImage(t *testing.T) {
	rke2DNS := newTestDNSDeployment(metav1.NamespaceSystem, "rke2-coredns-rke2-coredns", "kube-dns", "coredns", "rancher/hardened-coredns:v1.14.7-build20261020")
	tests := []struct {
		name          string
		data          map[string]string
		objects       []runtime.Object
		expectedImage string
		expectEnabled bool
		expectVersion string
	}{
		{
			name:          "coredns-image set",
			data:          map[string]string{"enable-vpc-dns": "true", "coredns-image": "example.com/coredns:custom"},
			objects:       []runtime.Object{rke2DNS},
			expectedImage: "example.com/coredns:custom",
			expectEnabled: true,
			expectVersion: "1",
		},
		{
			name:          "coredns-image not set, rke2 deployment",
			data:          map[string]string{"enable-vpc-dns": "true"},
			objects:       []runtime.Object{rke2DNS},
			expectedImage: "rancher/hardened-coredns:v1.14.7-build20261020",
			expectEnabled: true,
			expectVersion: "1",
		},
		{
			name:          "coredns-image not set, no coredns deployment",
			data:          map[string]string{"enable-vpc-dns": "true"},
			expectedImage: "",
			expectEnabled: false,
			// not applied, so the lookup is retried on the next resync
			expectVersion: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			saveVpcDNSGlobals(t)
			cmVersion, enableCoreDNS, corednsImage = "", false, "example.com/coredns:stale"
			appliedEnableCoreDNS, vpcDNSConfigSynced = false, false
			cm := &corev1.ConfigMap{
				Namespace:       metav1.NamespaceSystem,
				Name:            util.VpcDNSConfig,
				ResourceVersion: "1",
				Data:            tt.data,
			}
			c := newVpcDNSTestController(t, tt.objects, cm)

			c.resyncVpcDNSConfig()

			require.Equal(t, tt.expectedImage, corednsImage)
			require.Equal(t, tt.expectEnabled, enableCoreDNS)
			require.Equal(t, tt.expectVersion, cmVersion)
			if _, ok := tt.data["coredns-image"]; ok {
				require.Empty(t, c.config.KubeClient.(*fake.Clientset).Actions(), "no coredns deployment lookup expected")
			}
		})
	}
}

func newVpcDNSDeploymentTestController(t *testing.T, vpcSubnet *kubeovnv1.Subnet, nonPrimaryCNI bool) *Controller {
	t.Helper()
	saveVpcDNSGlobals(t)
	corednsImage, nadName, nadProvider, k8sServiceHost = "coredns:test", "ovn-nad", "ovn-nad.default.ovn", "10.53.0.1"
	defaultSubnet := &kubeovnv1.Subnet{
		Name: util.DefaultSubnet,
		Spec: kubeovnv1.SubnetSpec{CIDRBlock: "10.54.0.0/16", Gateway: "10.54.0.1", Protocol: kubeovnv1.ProtocolIPv4},
	}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Subnets: []*kubeovnv1.Subnet{defaultSubnet, vpcSubnet},
		NetworkAttachments: []*nadv1.NetworkAttachmentDefinition{
			{Name: "vpc-a1-nad", Namespace: "tenant"},
		},
	})
	require.NoError(t, err)
	fc.fakeController.config.EnableNonPrimaryCNI = nonPrimaryCNI
	return fc.fakeController
}

func TestGenVpcDNSDeploymentNonPrimaryCNI(t *testing.T) {
	vpcSubnet := &kubeovnv1.Subnet{
		Name: "vpc-a1",
		Spec: kubeovnv1.SubnetSpec{Vpc: "vpc-a", CIDRBlock: "10.211.1.0/24", Gateway: "10.211.1.1", Provider: "vpc-a1-nad.tenant.ovn"},
	}
	vpcDNS := &kubeovnv1.VpcDns{
		Name: "dns-a",
		Spec: kubeovnv1.VpcDNSSpec{Vpc: "vpc-a", Subnet: "vpc-a1"},
	}

	t.Run("primary CNI keeps the VPC subnet on the default interface", func(t *testing.T) {
		c := newVpcDNSDeploymentTestController(t, vpcSubnet, false)
		dep, err := c.genVpcDNSDeployment(vpcDNS)
		require.NoError(t, err)
		annotations := dep.Spec.Template.Annotations
		require.Equal(t, "vpc-a1", annotations[util.LogicalSwitchAnnotation])
		require.NotContains(t, annotations, util.DefaultNetworkAnnotation)
		require.Equal(t, "default/ovn-nad", annotations[nadv1.NetworkAttachmentAnnot])
	})

	t.Run("non-primary CNI attaches the VPC subnet NAD as the default network", func(t *testing.T) {
		c := newVpcDNSDeploymentTestController(t, vpcSubnet, true)
		dep, err := c.genVpcDNSDeployment(vpcDNS)
		require.NoError(t, err)
		annotations := dep.Spec.Template.Annotations
		require.Equal(t, "tenant/vpc-a1-nad", annotations[util.DefaultNetworkAnnotation])
		require.Equal(t, "vpc-a1", annotations[fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, "vpc-a1-nad.tenant.ovn")])
		// the default VPC interface keeps the route to the Kubernetes API
		require.Equal(t, "default/ovn-nad", annotations[nadv1.NetworkAttachmentAnnot])
		require.Equal(t, util.DefaultSubnet, annotations[fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, "ovn-nad.default.ovn")])
		require.JSONEq(t, `[{"dst":"10.53.0.1/32","gw":"10.54.0.1"}]`, annotations[fmt.Sprintf(util.RoutesAnnotationTemplate, "ovn-nad.default.ovn")])
	})

	t.Run("non-primary CNI rejects a VPC subnet without a NAD provider", func(t *testing.T) {
		noNad := vpcSubnet.DeepCopy()
		noNad.Spec.Provider = util.OvnProvider
		c := newVpcDNSDeploymentTestController(t, noNad, true)
		_, err := c.genVpcDNSDeployment(vpcDNS)
		require.ErrorContains(t, err, "expected <nad-name>.<nad-namespace>.ovn")
	})

	t.Run("non-primary CNI rejects a VPC subnet that shares the vpc-dns nad-provider", func(t *testing.T) {
		c := newVpcDNSDeploymentTestController(t, vpcSubnet, true)
		nadProvider = vpcSubnet.Spec.Provider
		_, err := c.genVpcDNSDeployment(vpcDNS)
		require.ErrorContains(t, err, "also the nad-provider")
	})

	t.Run("non-primary CNI fails when the VPC subnet NAD does not exist", func(t *testing.T) {
		missing := vpcSubnet.DeepCopy()
		missing.Spec.Provider = "missing.tenant.ovn"
		c := newVpcDNSDeploymentTestController(t, missing, true)
		_, err := c.genVpcDNSDeployment(vpcDNS)
		require.ErrorContains(t, err, "failed to get net-attach-def tenant/missing")
	})
}

// hookedVpcLister runs onGet before each Get. handleAddOrUpdateVPCDNS reads the Vpc after the VpcDns
// and before it creates the resources, so onGet runs in the middle of the handler.
type hookedVpcLister struct {
	kubeovnlister.VpcLister
	onGet func()
}

func (l *hookedVpcLister) Get(name string) (*kubeovnv1.Vpc, error) {
	l.onGet()
	return l.VpcLister.Get(name)
}

// staleSwitchLBRuleLister still has a SwitchLBRule that is gone from the API server
type staleSwitchLBRuleLister struct {
	kubeovnlister.SwitchLBRuleLister
	slr *kubeovnv1.SwitchLBRule
}

func (l *staleSwitchLBRuleLister) Get(string) (*kubeovnv1.SwitchLBRule, error) {
	return l.slr, nil
}

func newVpcDNSHandlerTestController(t *testing.T) (*Controller, *kubeovnv1.VpcDns) {
	t.Helper()
	saveVpcDNSGlobals(t)
	corednsImage, corednsVip, nadName, nadProvider, k8sServiceHost = "coredns:test", "10.96.0.3", "ovn-nad", "ovn-nad.default.ovn", "10.96.0.1"
	// the vpc-dns-config below is already applied
	enableCoreDNS, appliedEnableCoreDNS, vpcDNSConfigSynced, cmVersion = true, true, true, "1"

	vpcDNS := &kubeovnv1.VpcDns{
		Name: "dns-a",
		UID:  "original",
		Spec: kubeovnv1.VpcDNSSpec{Vpc: "vpc-a", Subnet: "vpc-a1"},
	}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Vpcs: []*kubeovnv1.Vpc{{Name: "vpc-a"}},
		Subnets: []*kubeovnv1.Subnet{
			{Name: util.DefaultSubnet, Spec: kubeovnv1.SubnetSpec{CIDRBlock: "10.54.0.0/16", Gateway: "10.54.0.1", Protocol: kubeovnv1.ProtocolIPv4}},
			{Name: "vpc-a1", Spec: kubeovnv1.SubnetSpec{Vpc: "vpc-a", CIDRBlock: "10.211.1.0/24", Gateway: "10.211.1.1"}},
		},
		NetworkAttachments: []*nadv1.NetworkAttachmentDefinition{{Name: "ovn-nad", Namespace: corev1.NamespaceDefault}},
		ConfigMaps:         []*corev1.ConfigMap{{Name: util.VpcDNSConfig, Namespace: metav1.NamespaceSystem, ResourceVersion: "1"}},
		VpcDNSs:            []*kubeovnv1.VpcDns{vpcDNS},
	})
	require.NoError(t, err)
	fc.fakeController.config.PodNamespace = metav1.NamespaceSystem
	return fc.fakeController, vpcDNS
}

func requireVpcDNSResources(t *testing.T, c *Controller, name string, exist bool) {
	t.Helper()
	_, depErr := c.config.KubeClient.AppsV1().Deployments(c.config.PodNamespace).Get(context.Background(), genVpcDNSDpName(name), metav1.GetOptions{})
	_, slrErr := c.config.KubeOvnClient.KubeovnV1().SwitchLBRules().Get(context.Background(), genVpcDNSDpName(name), metav1.GetOptions{})
	if exist {
		require.NoError(t, depErr, "deployment")
		require.NoError(t, slrErr, "switch lb rule")
		return
	}
	require.True(t, k8serrors.IsNotFound(depErr), "the deployment is left behind: %v", depErr)
	require.True(t, k8serrors.IsNotFound(slrErr), "the switch lb rule is left behind: %v", slrErr)
}

// A VpcDns deleted while its add is still being handled must not leave its resources behind.
func TestVpcDNSDeletedDuringAdd(t *testing.T) {
	c, vpcDNS := newVpcDNSHandlerTestController(t)

	deleted := make(chan error, 1)
	c.vpcsLister = &hookedVpcLister{
		VpcLister: c.vpcsLister,
		onGet: sync.OnceFunc(func() {
			err := c.config.KubeOvnClient.KubeovnV1().VpcDnses().Delete(context.Background(), vpcDNS.Name, metav1.DeleteOptions{})
			require.NoError(t, err)
			require.Eventually(t, func() bool {
				_, err := c.vpcDNSLister.Get(vpcDNS.Name)
				return k8serrors.IsNotFound(err)
			}, 5*time.Second, 10*time.Millisecond)

			done := make(chan struct{})
			go func() {
				defer close(done)
				deleted <- c.handleDelVpcDNS(vpcDNS.Name)
			}()
			// let the delete worker finish first when nothing makes it wait
			select {
			case <-done:
			case <-time.After(200 * time.Millisecond):
			}
		}),
	}

	require.NoError(t, c.handleAddOrUpdateVPCDNS(vpcDNS.Name))
	require.NoError(t, <-deleted)
	requireVpcDNSResources(t, c, vpcDNS.Name, false)
}

// A late delete must not remove the resources of a VpcDns created again with the same name.
func TestVpcDNSDeleteHandledAfterRecreation(t *testing.T) {
	c, vpcDNS := newVpcDNSHandlerTestController(t)

	require.NoError(t, c.handleAddOrUpdateVPCDNS(vpcDNS.Name))
	requireVpcDNSResources(t, c, vpcDNS.Name, true)

	// delete the VpcDns, and create another one with the same name before the delete is handled
	vpcDNSes := c.config.KubeOvnClient.KubeovnV1().VpcDnses()
	require.NoError(t, vpcDNSes.Delete(context.Background(), vpcDNS.Name, metav1.DeleteOptions{}))
	require.Eventually(t, func() bool {
		_, err := c.vpcDNSLister.Get(vpcDNS.Name)
		return k8serrors.IsNotFound(err)
	}, 5*time.Second, 10*time.Millisecond)

	replacement := &kubeovnv1.VpcDns{Name: vpcDNS.Name, UID: "replacement", Spec: vpcDNS.Spec}
	replacement.Spec.Replicas = 3
	_, err := vpcDNSes.Create(context.Background(), replacement, metav1.CreateOptions{})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		cached, err := c.vpcDNSLister.Get(vpcDNS.Name)
		return err == nil && cached.UID == replacement.UID
	}, 5*time.Second, 10*time.Millisecond)

	// the add of the replacement takes over the resources, then the old delete is handled
	require.NoError(t, c.handleAddOrUpdateVPCDNS(vpcDNS.Name))
	require.NoError(t, c.handleDelVpcDNS(vpcDNS.Name))

	requireVpcDNSResources(t, c, vpcDNS.Name, true)
	dep, err := c.config.KubeClient.AppsV1().Deployments(c.config.PodNamespace).Get(context.Background(), genVpcDNSDpName(vpcDNS.Name), metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, replacement.Spec.Replicas, *dep.Spec.Replicas, "the deployment must be the one of the replacement")
}

// The add that follows a delete must create the SwitchLBRule, even when the informer still has the old one.
func TestVpcDNSAddRightAfterDelete(t *testing.T) {
	c, vpcDNS := newVpcDNSHandlerTestController(t)
	require.NoError(t, c.handleAddOrUpdateVPCDNS(vpcDNS.Name))
	slrs := c.config.KubeOvnClient.KubeovnV1().SwitchLBRules()
	slr, err := slrs.Get(context.Background(), genVpcDNSDpName(vpcDNS.Name), metav1.GetOptions{})
	require.NoError(t, err)

	// what handleDelVpcDNS did just before
	require.NoError(t, slrs.Delete(context.Background(), slr.Name, metav1.DeleteOptions{}))
	c.switchLBRuleLister = &staleSwitchLBRuleLister{SwitchLBRuleLister: c.switchLBRuleLister, slr: slr}

	require.NoError(t, c.handleAddOrUpdateVPCDNS(vpcDNS.Name))
	requireVpcDNSResources(t, c, vpcDNS.Name, true)
}

func TestHandleDelVpcDNS(t *testing.T) {
	c, vpcDNS := newVpcDNSHandlerTestController(t)
	require.NoError(t, c.handleAddOrUpdateVPCDNS(vpcDNS.Name))
	require.NoError(t, c.config.KubeOvnClient.KubeovnV1().VpcDnses().Delete(context.Background(), vpcDNS.Name, metav1.DeleteOptions{}))
	require.Eventually(t, func() bool {
		_, err := c.vpcDNSLister.Get(vpcDNS.Name)
		return k8serrors.IsNotFound(err)
	}, 5*time.Second, 10*time.Millisecond)

	require.NoError(t, c.handleDelVpcDNS(vpcDNS.Name))
	requireVpcDNSResources(t, c, vpcDNS.Name, false)
}
