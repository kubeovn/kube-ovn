package controller

import (
	"fmt"
	"slices"
	"testing"

	nadv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	corelisters "k8s.io/client-go/listers/core/v1"
	ktesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"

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

func TestVpcDNSSlrNetworkAnnotations(t *testing.T) {
	saveVpcDNSGlobals(t)
	corednsVip = "10.96.0.3"
	vpcDNS := &kubeovnv1.VpcDns{
		ObjectMeta: metav1.ObjectMeta{Name: "dns-a"},
		Spec:       kubeovnv1.VpcDNSSpec{Vpc: "vpc-a", Subnet: "vpc-a1"},
	}

	slr, err := (&Controller{}).genVpcDNSSlr(vpcDNS, metav1.NamespaceSystem)
	require.NoError(t, err)
	require.Equal(t, "vpc-dns-dns-a", slr.Name)
	require.Equal(t, "true", slr.Labels[util.VpcDNSNameLabel])
	require.Equal(t, "vpc-a", slr.Annotations[util.LogicalRouterAnnotation])
	require.Equal(t, "vpc-a1", slr.Annotations[util.LogicalSwitchAnnotation])
	require.Equal(t, corednsVip, slr.Spec.Vip)

	t.Run("updates existing SLR annotations while preserving unrelated annotations", func(t *testing.T) {
		oldSlr := slr.DeepCopy()
		oldSlr.Annotations = map[string]string{"custom": "keep"}
		fake, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			SwitchLBRules: []*kubeovnv1.SwitchLBRule{oldSlr},
		})
		require.NoError(t, err)

		require.NoError(t, fake.fakeController.createOrUpdateVpcDNSSlr(vpcDNS))

		updated, err := fake.fakeController.config.KubeOvnClient.KubeovnV1().SwitchLBRules().Get(
			t.Context(), oldSlr.Name, metav1.GetOptions{},
		)
		require.NoError(t, err)
		require.Equal(t, map[string]string{
			"custom":                     "keep",
			util.LogicalRouterAnnotation: "vpc-a",
			util.LogicalSwitchAnnotation: "vpc-a1",
		}, updated.Annotations)
	})
}
