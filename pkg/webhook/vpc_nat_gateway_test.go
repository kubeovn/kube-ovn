package webhook

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	nadv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	ovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

type mockCache struct {
	objects     map[string]runtime.Object
	dnatRules   []ovnv1.IptablesDnatRule
	services    []corev1.Service
	natGateways []ovnv1.VpcNatGateway
}

func (m *mockCache) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	o, ok := m.objects[key.String()]
	if !ok {
		return k8serrors.NewNotFound(schema.GroupResource{}, key.Name)
	}

	switch t := obj.(type) {
	case *ovnv1.Vpc:
		*t = *o.(*ovnv1.Vpc)
	case *ovnv1.Subnet:
		*t = *o.(*ovnv1.Subnet)
	case *corev1.ConfigMap:
		*t = *o.(*corev1.ConfigMap)
	case *ovnv1.QoSPolicy:
		*t = *o.(*ovnv1.QoSPolicy)
	case *ovnv1.IptablesEIP:
		*t = *o.(*ovnv1.IptablesEIP)
	case *ovnv1.VpcNatGateway:
		*t = *o.(*ovnv1.VpcNatGateway)
	case *nadv1.NetworkAttachmentDefinition:
		*t = *o.(*nadv1.NetworkAttachmentDefinition)
	default:
		return fmt.Errorf("unsupported type in mock cache: %T", obj)
	}

	return nil
}

func (m *mockCache) List(_ context.Context, list client.ObjectList, opts ...client.ListOption) error {
	// Labelled DNAT lookups (which use ListOptions) keep returning an empty result so existing
	// tests that do not exercise them stay unchanged.
	if dnats, ok := list.(*ovnv1.IptablesDnatRuleList); ok && len(opts) == 0 {
		dnats.Items = m.dnatRules
	}
	if gws, ok := list.(*ovnv1.VpcNatGatewayList); ok && len(opts) == 0 {
		gws.Items = m.natGateways
	}
	// Service admission reads from the API reader and filters the cluster-wide list in memory.
	if svcs, ok := list.(*corev1.ServiceList); ok {
		svcs.Items = append(svcs.Items, m.services...)
	}
	return nil
}

func (m *mockCache) GetInformer(_ context.Context, _ client.Object, _ ...cache.InformerGetOption) (cache.Informer, error) {
	return nil, nil
}

func (m *mockCache) GetInformerForKind(_ context.Context, _ schema.GroupVersionKind, _ ...cache.InformerGetOption) (cache.Informer, error) {
	return nil, nil
}

func (m *mockCache) RemoveInformer(_ context.Context, _ client.Object) error {
	return nil
}

func (m *mockCache) Start(_ context.Context) error {
	return nil
}

func (m *mockCache) WaitForCacheSync(_ context.Context) bool {
	return true
}

func (m *mockCache) IndexField(_ context.Context, _ client.Object, _ string, _ client.IndexerFunc) error {
	return nil
}

func TestVpcNatGwCreateOrUpdateHook(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = ovnv1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)

	decoder := admission.NewDecoder(scheme)

	t.Run("Create - Allowed", func(t *testing.T) {
		gw := ovnv1.VpcNatGateway{
			Name: "test-gw",
			Spec: ovnv1.VpcNatGatewaySpec{
				Vpc:      "test-vpc",
				Subnet:   "test-subnet",
				LanIP:    "10.0.0.10",
				Replicas: 1,
			},
		}
		gwRaw, _ := json.Marshal(gw)

		req := admission.Request{
			Operation: admissionv1.Create,
			Object: runtime.RawExtension{
				Raw: gwRaw,
			},
		}

		cache := &mockCache{
			objects: map[string]runtime.Object{
				"kube-system/ovn-vpc-nat-config": &corev1.ConfigMap{
					Name: util.VpcNatConfig, Namespace: metav1.NamespaceSystem,
					Data: map[string]string{"image": "test-image"},
				},
				"kube-system/ovn-vpc-nat-gw-config": &corev1.ConfigMap{
					Name: util.VpcNatGatewayConfig, Namespace: metav1.NamespaceSystem,
					Data: map[string]string{"enable-vpc-nat-gw": "true"},
				},
				"/test-vpc": &ovnv1.Vpc{
					Name: "test-vpc",
					Spec: ovnv1.VpcSpec{EnableBfd: true},
				},
				"/test-subnet": &ovnv1.Subnet{
					Name: "test-subnet",
					Spec: ovnv1.SubnetSpec{CIDRBlock: "10.0.0.0/24"},
				},
			},
		}

		v := &ValidatingHook{
			decoder: decoder,
			cache:   cache,
		}

		resp := v.VpcNatGwCreateOrUpdateHook(context.Background(), req)
		require.True(t, resp.Allowed, "Expected allowed, got reason: %+v", resp.Result)
	})

	t.Run("Create - Invalid LanIP", func(t *testing.T) {
		gw := ovnv1.VpcNatGateway{
			Name: "test-gw",
			Spec: ovnv1.VpcNatGatewaySpec{
				Vpc:      "test-vpc",
				Subnet:   "test-subnet",
				LanIP:    "invalid-ip",
				Replicas: 1,
			},
		}
		gwRaw, _ := json.Marshal(gw)

		req := admission.Request{
			Operation: admissionv1.Create,
			Object:    runtime.RawExtension{Raw: gwRaw},
		}

		cache := &mockCache{
			objects: map[string]runtime.Object{
				"kube-system/ovn-vpc-nat-config": &corev1.ConfigMap{
					Name: util.VpcNatConfig, Namespace: metav1.NamespaceSystem,
					Data: map[string]string{"image": "test-image"},
				},
				"kube-system/ovn-vpc-nat-gw-config": &corev1.ConfigMap{
					Name: util.VpcNatGatewayConfig, Namespace: metav1.NamespaceSystem,
					Data: map[string]string{"enable-vpc-nat-gw": "true"},
				},
				"/test-vpc": &ovnv1.Vpc{Name: "test-vpc"},
				"/test-subnet": &ovnv1.Subnet{
					Name: "test-subnet",
					Spec: ovnv1.SubnetSpec{CIDRBlock: "10.0.0.0/24"},
				},
			},
		}

		v := &ValidatingHook{decoder: decoder, cache: cache}
		resp := v.VpcNatGwCreateOrUpdateHook(context.Background(), req)
		require.False(t, resp.Allowed)
		require.Contains(t, resp.Result.Message, "is not a valid IP")
	})

	t.Run("Update - Immutable Namespace", func(t *testing.T) {
		gwOld := ovnv1.VpcNatGateway{
			Name: "test-gw",
			Spec: ovnv1.VpcNatGatewaySpec{Namespace: "old-ns"},
		}
		gwNew := ovnv1.VpcNatGateway{
			Name: "test-gw",
			Spec: ovnv1.VpcNatGatewaySpec{Namespace: "new-ns"},
		}
		gwOldRaw, _ := json.Marshal(gwOld)
		gwNewRaw, _ := json.Marshal(gwNew)

		req := admission.Request{
			Operation: admissionv1.Update,
			Object:    runtime.RawExtension{Raw: gwNewRaw},
			OldObject: runtime.RawExtension{Raw: gwOldRaw},
		}

		v := &ValidatingHook{decoder: decoder}
		resp := v.VpcNatGwCreateOrUpdateHook(context.Background(), req)
		require.False(t, resp.Allowed)
		require.Contains(t, resp.Result.Message, "spec.namespace is immutable")
	})

	t.Run("Update - Immutable VPC", func(t *testing.T) {
		gwOld := ovnv1.VpcNatGateway{
			Name: "test-gw",
			Spec: ovnv1.VpcNatGatewaySpec{Vpc: "old-vpc"},
		}
		gwNew := ovnv1.VpcNatGateway{
			Name: "test-gw",
			Spec: ovnv1.VpcNatGatewaySpec{Vpc: "new-vpc"},
		}
		gwOldRaw, _ := json.Marshal(gwOld)
		gwNewRaw, _ := json.Marshal(gwNew)

		req := admission.Request{
			Operation: admissionv1.Update,
			Object:    runtime.RawExtension{Raw: gwNewRaw},
			OldObject: runtime.RawExtension{Raw: gwOldRaw},
		}

		v := &ValidatingHook{decoder: decoder}
		resp := v.VpcNatGwCreateOrUpdateHook(context.Background(), req)
		require.False(t, resp.Allowed)
		require.Contains(t, resp.Result.Message, "spec.vpc is immutable")
	})

	t.Run("Update - HA to non-HA Reduction", func(t *testing.T) {
		gwOld := ovnv1.VpcNatGateway{
			Name: "test-gw",
			Spec: ovnv1.VpcNatGatewaySpec{Replicas: 2},
		}
		gwNew := ovnv1.VpcNatGateway{
			Name: "test-gw",
			Spec: ovnv1.VpcNatGatewaySpec{Replicas: 1},
		}
		gwOldRaw, _ := json.Marshal(gwOld)
		gwNewRaw, _ := json.Marshal(gwNew)

		req := admission.Request{
			Operation: admissionv1.Update,
			Object:    runtime.RawExtension{Raw: gwNewRaw},
			OldObject: runtime.RawExtension{Raw: gwOldRaw},
		}

		v := &ValidatingHook{decoder: decoder}
		resp := v.VpcNatGwCreateOrUpdateHook(context.Background(), req)
		require.False(t, resp.Allowed)
		require.Contains(t, resp.Result.Message, "replica count reduction from HA (>1) to non-HA (1) is not supported")
	})

	t.Run("Update - non-HA to HA Increase", func(t *testing.T) {
		gwOld := ovnv1.VpcNatGateway{
			Name: "test-gw",
			Spec: ovnv1.VpcNatGatewaySpec{Replicas: 1},
		}
		gwNew := ovnv1.VpcNatGateway{
			Name: "test-gw",
			Spec: ovnv1.VpcNatGatewaySpec{Replicas: 2},
		}
		gwOldRaw, _ := json.Marshal(gwOld)
		gwNewRaw, _ := json.Marshal(gwNew)

		req := admission.Request{
			Operation: admissionv1.Update,
			Object:    runtime.RawExtension{Raw: gwNewRaw},
			OldObject: runtime.RawExtension{Raw: gwOldRaw},
		}

		v := &ValidatingHook{decoder: decoder}
		resp := v.VpcNatGwCreateOrUpdateHook(context.Background(), req)
		require.False(t, resp.Allowed)
		require.Contains(t, resp.Result.Message, "replica count increase from non-HA (1) to HA (>1) is not supported")
	})

	t.Run("ConfigMap not found", func(t *testing.T) {
		gw := ovnv1.VpcNatGateway{
			Name: "test-gw",
			Spec: ovnv1.VpcNatGatewaySpec{
				Vpc:      "test-vpc",
				Subnet:   "test-subnet",
				LanIP:    "10.0.0.10",
				Replicas: 1,
			},
		}
		gwRaw, _ := json.Marshal(gw)

		req := admission.Request{
			Operation: admissionv1.Create,
			Object:    runtime.RawExtension{Raw: gwRaw},
		}

		cache := &mockCache{objects: map[string]runtime.Object{}}

		v := &ValidatingHook{decoder: decoder, cache: cache}
		resp := v.VpcNatGwCreateOrUpdateHook(context.Background(), req)
		require.False(t, resp.Allowed)
		require.Contains(t, resp.Result.Message, "configMap \"ovn-vpc-nat-config\" not configured")
	})

	t.Run("VpcNatGatewayConfig disabled", func(t *testing.T) {
		gw := ovnv1.VpcNatGateway{
			Name: "test-gw",
			Spec: ovnv1.VpcNatGatewaySpec{
				Vpc:      "test-vpc",
				Subnet:   "test-subnet",
				LanIP:    "10.0.0.10",
				Replicas: 1,
			},
		}
		gwRaw, _ := json.Marshal(gw)

		req := admission.Request{
			Operation: admissionv1.Create,
			Object:    runtime.RawExtension{Raw: gwRaw},
		}

		cache := &mockCache{
			objects: map[string]runtime.Object{
				"kube-system/ovn-vpc-nat-config": &corev1.ConfigMap{
					Name: util.VpcNatConfig, Namespace: metav1.NamespaceSystem,
					Data: map[string]string{"image": "test-image"},
				},
				"kube-system/ovn-vpc-nat-gw-config": &corev1.ConfigMap{
					Name: util.VpcNatGatewayConfig, Namespace: metav1.NamespaceSystem,
					Data: map[string]string{"enable-vpc-nat-gw": "false"},
				},
			},
		}

		v := &ValidatingHook{decoder: decoder, cache: cache}
		resp := v.VpcNatGwCreateOrUpdateHook(context.Background(), req)
		require.False(t, resp.Allowed)
		require.Contains(t, resp.Result.Message, "parameter \"enable-vpc-nat-gw\" in ConfigMap \"ovn-vpc-nat-gw-config\" not true")
	})

	t.Run("ValidateVpcNatGW - missing VPC", func(t *testing.T) {
		gw := ovnv1.VpcNatGateway{
			Name: "test-gw",
			Spec: ovnv1.VpcNatGatewaySpec{
				Vpc:      "missing-vpc",
				Subnet:   "test-subnet",
				LanIP:    "10.0.0.10",
				Replicas: 1,
			},
		}
		gwRaw, _ := json.Marshal(gw)

		req := admission.Request{
			Operation: admissionv1.Create,
			Object:    runtime.RawExtension{Raw: gwRaw},
		}

		cache := &mockCache{
			objects: map[string]runtime.Object{
				"kube-system/ovn-vpc-nat-config": &corev1.ConfigMap{
					Name: util.VpcNatConfig, Namespace: metav1.NamespaceSystem,
					Data: map[string]string{"image": "test-image"},
				},
				"kube-system/ovn-vpc-nat-gw-config": &corev1.ConfigMap{
					Name: util.VpcNatGatewayConfig, Namespace: metav1.NamespaceSystem,
					Data: map[string]string{"enable-vpc-nat-gw": "true"},
				},
			},
		}

		v := &ValidatingHook{decoder: decoder, cache: cache}
		resp := v.VpcNatGwCreateOrUpdateHook(context.Background(), req)
		require.False(t, resp.Allowed)
		require.Contains(t, resp.Result.Message, "missing-vpc")
	})

	t.Run("ValidateVpcNatGW - BFD mismatch", func(t *testing.T) {
		gw := ovnv1.VpcNatGateway{
			Name: "test-gw",
			Spec: ovnv1.VpcNatGatewaySpec{
				Vpc:      "test-vpc",
				Subnet:   "test-subnet",
				LanIP:    "10.0.0.10",
				Replicas: 1,
				BFD:      ovnv1.VpcNatGatewayBFDConfig{Enabled: true},
			},
		}
		gwRaw, _ := json.Marshal(gw)

		req := admission.Request{
			Operation: admissionv1.Create,
			Object:    runtime.RawExtension{Raw: gwRaw},
		}

		cache := &mockCache{
			objects: map[string]runtime.Object{
				"kube-system/ovn-vpc-nat-config": &corev1.ConfigMap{
					Name: util.VpcNatConfig, Namespace: metav1.NamespaceSystem,
					Data: map[string]string{"image": "test-image"},
				},
				"kube-system/ovn-vpc-nat-gw-config": &corev1.ConfigMap{
					Name: util.VpcNatGatewayConfig, Namespace: metav1.NamespaceSystem,
					Data: map[string]string{"enable-vpc-nat-gw": "true"},
				},
				"/test-vpc": &ovnv1.Vpc{
					Name: "test-vpc",
					Spec: ovnv1.VpcSpec{EnableBfd: false},
				},
				"/test-subnet": &ovnv1.Subnet{
					Name: "test-subnet",
					Spec: ovnv1.SubnetSpec{CIDRBlock: "10.0.0.0/24"},
				},
			},
		}

		v := &ValidatingHook{decoder: decoder, cache: cache}
		resp := v.VpcNatGwCreateOrUpdateHook(context.Background(), req)
		require.False(t, resp.Allowed)
		require.Contains(t, resp.Result.Message, "BFD is enabled on NAT gateway but VPC test-vpc does not have BFD enabled")
	})

	t.Run("ValidateVpcNatGW - LanIP not in CIDR", func(t *testing.T) {
		gw := ovnv1.VpcNatGateway{
			Name: "test-gw",
			Spec: ovnv1.VpcNatGatewaySpec{
				Vpc:      "test-vpc",
				Subnet:   "test-subnet",
				LanIP:    "192.168.1.1",
				Replicas: 1,
			},
		}
		gwRaw, _ := json.Marshal(gw)

		req := admission.Request{
			Operation: admissionv1.Create,
			Object:    runtime.RawExtension{Raw: gwRaw},
		}

		cache := &mockCache{
			objects: map[string]runtime.Object{
				"kube-system/ovn-vpc-nat-config": &corev1.ConfigMap{
					Name: util.VpcNatConfig, Namespace: metav1.NamespaceSystem,
					Data: map[string]string{"image": "test-image"},
				},
				"kube-system/ovn-vpc-nat-gw-config": &corev1.ConfigMap{
					Name: util.VpcNatGatewayConfig, Namespace: metav1.NamespaceSystem,
					Data: map[string]string{"enable-vpc-nat-gw": "true"},
				},
				"/test-vpc": &ovnv1.Vpc{Name: "test-vpc"},
				"/test-subnet": &ovnv1.Subnet{
					Name: "test-subnet",
					Spec: ovnv1.SubnetSpec{CIDRBlock: "10.0.0.0/24"},
				},
			},
		}

		v := &ValidatingHook{decoder: decoder, cache: cache}
		resp := v.VpcNatGwCreateOrUpdateHook(context.Background(), req)
		require.False(t, resp.Allowed)
		require.Contains(t, resp.Result.Message, "is not in the range of subnet test-subnet")
	})

	t.Run("Decoding failure", func(t *testing.T) {
		req := admission.Request{
			Operation: admissionv1.Create,
			Object:    runtime.RawExtension{Raw: []byte("invalid-json")},
		}
		v := &ValidatingHook{decoder: decoder}
		resp := v.VpcNatGwCreateOrUpdateHook(context.Background(), req)
		require.False(t, resp.Allowed)
		require.Equal(t, int32(http.StatusBadRequest), resp.Result.Code)
	})
}

func TestValidateIptablesDnat(t *testing.T) {
	newDnat := func(externalPort, internalPort string) *ovnv1.IptablesDnatRule {
		return &ovnv1.IptablesDnatRule{
			Name: "test-dnat",
			Spec: ovnv1.IptablesDnatRuleSpec{
				EIP:          "test-eip",
				ExternalPort: externalPort,
				InternalPort: internalPort,
				InternalIP:   "10.0.0.10",
				Protocol:     "tcp",
			},
		}
	}

	cache := &mockCache{
		objects: map[string]runtime.Object{
			"/test-eip": &ovnv1.IptablesEIP{
				Name: "test-eip",
				Spec: ovnv1.IptablesEIPSpec{V4ip: "192.168.0.1"},
			},
		},
	}
	v := &ValidatingHook{cache: cache}

	tests := []struct {
		name         string
		externalPort string
		internalPort string
		wantErr      bool
	}{
		{name: "valid ports", externalPort: "8080", internalPort: "80", wantErr: false},
		{name: "min valid port", externalPort: "1", internalPort: "1", wantErr: false},
		{name: "max valid port", externalPort: "65535", internalPort: "65535", wantErr: false},
		{name: "external port zero rejected", externalPort: "0", internalPort: "80", wantErr: true},
		{name: "internal port zero rejected", externalPort: "8080", internalPort: "0", wantErr: true},
		{name: "external port over range rejected", externalPort: "65536", internalPort: "80", wantErr: true},
		{name: "external port non-numeric rejected", externalPort: "abc", internalPort: "80", wantErr: true},
		{name: "external port leading zero rejected", externalPort: "080", internalPort: "80", wantErr: true},
		{name: "internal port leading zero rejected", externalPort: "8080", internalPort: "080", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := v.ValidateIptablesDnat(context.Background(), newDnat(tt.externalPort, tt.internalPort))
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestValidateIptablesDnatProtocolCanonical(t *testing.T) {
	v := &ValidatingHook{cache: &mockCache{objects: map[string]runtime.Object{
		"/test-eip": &ovnv1.IptablesEIP{Name: "test-eip", Spec: ovnv1.IptablesEIPSpec{V4ip: "192.168.0.1"}},
	}}}

	for _, protocol := range []string{"TCP", "Udp"} {
		dnat := &ovnv1.IptablesDnatRule{Spec: ovnv1.IptablesDnatRuleSpec{
			EIP: "test-eip", ExternalPort: "80", InternalPort: "80", InternalIP: "10.0.0.10", Protocol: protocol,
		}}
		require.Error(t, v.ValidateIptablesDnat(context.Background(), dnat), protocol)
	}
}

func TestValidateIptablesDnatSessionAffinity(t *testing.T) {
	cache := &mockCache{
		objects: map[string]runtime.Object{
			"/test-eip": &ovnv1.IptablesEIP{
				Name: "test-eip",
				Spec: ovnv1.IptablesEIPSpec{V4ip: "192.168.0.1"},
			},
		},
	}
	v := &ValidatingHook{cache: cache}

	base := &ovnv1.IptablesDnatRule{
		Name: "test-dnat",
		Spec: ovnv1.IptablesDnatRuleSpec{
			Type:         ovnv1.DnatRuleTypeShare,
			EIP:          "test-eip",
			ExternalPort: "80",
			InternalPort: "8080",
			InternalIP:   "10.0.0.10",
			Protocol:     "tcp",
		},
	}

	tests := []struct {
		name    string
		mutate  func(spec *ovnv1.IptablesDnatRuleSpec)
		wantErr bool
	}{
		{
			name: "none with zero timeout is valid",
		},
		{
			name: "clientip with zero timeout is valid",
			mutate: func(spec *ovnv1.IptablesDnatRuleSpec) {
				spec.SessionAffinity = ovnv1.DnatSessionAffinityClientIP
			},
		},
		{
			name: "clientip with timeout is valid",
			mutate: func(spec *ovnv1.IptablesDnatRuleSpec) {
				spec.SessionAffinity = ovnv1.DnatSessionAffinityClientIP
				spec.SessionAffinityTimeoutSeconds = 600
			},
		},
		{
			name: "none with timeout is rejected",
			mutate: func(spec *ovnv1.IptablesDnatRuleSpec) {
				spec.SessionAffinityTimeoutSeconds = 600
			},
			wantErr: true,
		},
		{
			name: "clientip on exclusive is rejected",
			mutate: func(spec *ovnv1.IptablesDnatRuleSpec) {
				spec.Type = ovnv1.DnatRuleTypeExclusive
				spec.SessionAffinity = ovnv1.DnatSessionAffinityClientIP
			},
			wantErr: true,
		},
		{
			name: "clientip timeout out of range is rejected",
			mutate: func(spec *ovnv1.IptablesDnatRuleSpec) {
				spec.SessionAffinity = ovnv1.DnatSessionAffinityClientIP
				spec.SessionAffinityTimeoutSeconds = 86401
			},
			wantErr: true,
		},
		{
			name: "unknown affinity is rejected",
			mutate: func(spec *ovnv1.IptablesDnatRuleSpec) {
				spec.SessionAffinity = "PerConnection"
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dnat := base.DeepCopy()
			if tt.mutate != nil {
				tt.mutate(&dnat.Spec)
			}
			err := v.ValidateIptablesDnat(context.Background(), dnat)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestIptablesDnatAffinityImmutableOnUpdate(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, ovnv1.AddToScheme(scheme))

	encode := func(dnat *ovnv1.IptablesDnatRule) runtime.RawExtension {
		raw, err := json.Marshal(dnat)
		require.NoError(t, err)
		return runtime.RawExtension{Raw: raw}
	}

	oldDnat := &ovnv1.IptablesDnatRule{
		Name: "test-dnat",
		Spec: ovnv1.IptablesDnatRuleSpec{
			Type:         ovnv1.DnatRuleTypeShare,
			EIP:          "test-eip",
			ExternalPort: "80",
			InternalPort: "8080",
			InternalIP:   "10.0.0.1",
			Protocol:     "tcp",
		},
	}
	newDnat := oldDnat.DeepCopy()
	newDnat.Spec.SessionAffinity = ovnv1.DnatSessionAffinityClientIP
	newDnat.Spec.SessionAffinityTimeoutSeconds = 600

	req := admission.Request{
		Operation: admissionv1.Update,
		OldObject: encode(oldDnat),
		Object:    encode(newDnat),
	}
	v := &ValidatingHook{decoder: admission.NewDecoder(scheme)}
	resp := v.iptablesDnatUpdateHook(context.Background(), req)
	require.False(t, resp.Allowed)
	require.Contains(t, resp.Result.Message, "sessionAffinity is immutable")
}

// TestValidateIptablesDnatClusterIPFlow pins the webhook contract of the two VIP flows: a rule
// addresses one or both VIPs, and a ClusterIP-only record uses its gateway label because there is
// no EIP to derive it from.
func TestValidateIptablesDnatClusterIPFlow(t *testing.T) {
	t.Parallel()

	cache := &mockCache{objects: map[string]runtime.Object{
		"/test-eip": &ovnv1.IptablesEIP{Name: "test-eip", Spec: ovnv1.IptablesEIPSpec{V4ip: "192.168.0.1", NatGwDp: "gw1"}},
		"/gw0":      &ovnv1.VpcNatGateway{Name: "gw0"},
		"/gw1":      &ovnv1.VpcNatGateway{Name: "gw1"},
		"/gw-gone":  &ovnv1.VpcNatGateway{Name: "gw-gone"},
	}}
	v := &ValidatingHook{cache: cache}

	base := func() *ovnv1.IptablesDnatRule {
		return &ovnv1.IptablesDnatRule{
			Name: "test-dnat",
			Spec: ovnv1.IptablesDnatRuleSpec{
				ExternalPort: "80", InternalPort: "8080",
				InternalIP: "10.0.0.10", Protocol: "tcp",
				Type: ovnv1.DnatRuleTypeShare,
			},
		}
	}

	for _, tt := range clusterIPFlowCases() {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dnat := base()
			tt.mutate(dnat)
			err := v.ValidateIptablesDnat(context.Background(), dnat)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			require.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

// dnatValidationCase mutates a valid share rule into the shape under test.
type dnatValidationCase struct {
	name    string
	mutate  func(d *ovnv1.IptablesDnatRule)
	wantErr string
}

func clusterIPFlowCases() []dnatValidationCase {
	return []dnatValidationCase{
		{
			name: "clusterIP with an explicit gateway label is accepted",
			mutate: func(d *ovnv1.IptablesDnatRule) {
				d.Spec.ClusterIP = "10.96.1.5"
				d.Labels = map[string]string{util.VpcNatGatewayNameLabel: "gw0"}
			},
		},
		{
			name:    "clusterIP without a gateway label is rejected",
			mutate:  func(d *ovnv1.IptablesDnatRule) { d.Spec.ClusterIP = "10.96.1.5" },
			wantErr: "gateway label is required with clusterIP when there is no eip",
		},
		{
			// A Service handled by the nftable LB service feature carries its ingress IP and its
			// ClusterIP aligned on one rule, so both fields together is the normal case there.
			name: "eip and clusterIP together are accepted",
			mutate: func(d *ovnv1.IptablesDnatRule) {
				d.Spec.EIP = "test-eip"
				d.Spec.ClusterIP = "10.96.1.5"
			},
		},
		{
			name: "clusterIP with a gateway label that does not serve the eip is rejected",
			mutate: func(d *ovnv1.IptablesDnatRule) {
				d.Spec.EIP = "test-eip"
				d.Spec.ClusterIP = "10.96.1.5"
				d.Labels = map[string]string{util.VpcNatGatewayNameLabel: "gw0"}
			},
			wantErr: "does not serve eip",
		},
		{
			name: "clusterIP with a missing gateway label target is rejected",
			mutate: func(d *ovnv1.IptablesDnatRule) {
				d.Spec.ClusterIP = "10.96.1.5"
				d.Labels = map[string]string{util.VpcNatGatewayNameLabel: "absent"}
			},
			wantErr: "not found",
		},
		{
			name: "clusterIP must be an IPv4 address",
			mutate: func(d *ovnv1.IptablesDnatRule) {
				d.Spec.ClusterIP = "fd00::1"
				d.Labels = map[string]string{util.VpcNatGatewayNameLabel: "gw0"}
			},
			wantErr: "must be an IPv4 address",
		},
		{
			name: "clusterIP is not accepted on an exclusive rule",
			mutate: func(d *ovnv1.IptablesDnatRule) {
				d.Spec.ClusterIP = "10.96.1.5"
				d.Labels = map[string]string{util.VpcNatGatewayNameLabel: "gw0"}
				d.Spec.Type = ""
			},
			wantErr: "clusterIP requires type=share",
		},
		{
			name:    "neither eip nor clusterIP is rejected",
			mutate:  func(*ovnv1.IptablesDnatRule) {},
			wantErr: `"eip" or "clusterIP" cannot be empty`,
		},
		{
			// An EIP plus ClusterIP record identifies its gateway with the controller-owned label.
			name: "gateway label matching the eip gateway is accepted",
			mutate: func(d *ovnv1.IptablesDnatRule) {
				d.Spec.EIP = "test-eip"
				d.Spec.ClusterIP = "10.96.1.5"
				d.Labels = map[string]string{util.VpcNatGatewayNameLabel: "gw1"}
			},
		},
	}
}

// TestNftableLbOwnerLabelsAreControllerOnly pins who may write the accounting metadata: the owner
// labels decide which Service a record belongs to, so only the controller may set or change them,
// and a hand-created share object is rejected outright.
// ownedNftableLbRecord is an EIP-only accounting record as the controller generates it.
func ownedNftableLbRecord() *ovnv1.IptablesDnatRule {
	return &ovnv1.IptablesDnatRule{
		Name: "test-dnat",
		Labels: map[string]string{
			util.NftableLbSvcNsLabel:     "ns1",
			util.NftableLbSvcNameLabel:   "svc",
			util.NftableLbSvcUIDLabel:    "uid-1",
			util.NftableLbSvcRecordLabel: "true",
		},
		Spec: ovnv1.IptablesDnatRuleSpec{
			Type: ovnv1.DnatRuleTypeShare, EIP: "test-eip",
			ExternalPort: "80", InternalPort: "8080", InternalIP: "10.0.0.1", Protocol: "tcp",
		},
	}
}

// encodeDnat renders a rule the way the API server submits it to the hook.
func encodeDnat(t *testing.T, dnat *ovnv1.IptablesDnatRule) runtime.RawExtension {
	t.Helper()
	raw, err := json.Marshal(dnat)
	require.NoError(t, err)
	return runtime.RawExtension{Raw: raw}
}

func TestNftableLbOwnerLabelsAreControllerOnly(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	require.NoError(t, ovnv1.AddToScheme(scheme))
	encode := func(dnat *ovnv1.IptablesDnatRule) runtime.RawExtension { return encodeDnat(t, dnat) }
	const controller = "system:serviceaccount:kube-system:ovn"

	owned := ownedNftableLbRecord()
	unowned := owned.DeepCopy()
	unowned.Labels = nil

	v := &ValidatingHook{
		decoder: admission.NewDecoder(scheme),
		cache: &mockCache{objects: map[string]runtime.Object{
			"/test-eip": &ovnv1.IptablesEIP{Name: "test-eip", Spec: ovnv1.IptablesEIPSpec{V4ip: "192.168.0.1"}},
		}},
		controllerUserName: controller,
	}

	t.Run("manual share create is rejected", func(t *testing.T) {
		manual := owned.DeepCopy()
		manual.Labels = nil
		resp := v.iptablesDnatCreateHook(context.Background(), admission.Request{
			Operation: admissionv1.Create,
			Object:    encode(manual),
			UserInfo:  authenticationv1.UserInfo{Username: controller},
		})
		require.False(t, resp.Allowed)
		require.Contains(t, resp.Result.Message, "reserved for nftable LB Service accounting records")
	})

	t.Run("create with forged owner labels is rejected", func(t *testing.T) {
		resp := v.iptablesDnatCreateHook(context.Background(), admission.Request{
			Operation: admissionv1.Create,
			Object:    encode(owned),
			UserInfo:  authenticationv1.UserInfo{Username: "system:serviceaccount:default:attacker"},
		})
		require.False(t, resp.Allowed)
		require.Contains(t, resp.Result.Message, "owned by the kube-ovn controller")
	})

	t.Run("owner labels added by an update are rejected", func(t *testing.T) {
		resp := v.iptablesDnatUpdateHook(context.Background(), admission.Request{
			Operation: admissionv1.Update,
			OldObject: encode(unowned),
			Object:    encode(owned),
			UserInfo:  authenticationv1.UserInfo{Username: "system:serviceaccount:default:attacker"},
		})
		require.False(t, resp.Allowed)
		require.Contains(t, resp.Result.Message, "owned by the kube-ovn controller")
	})

	t.Run("an unrelated metadata update by any user is allowed", func(t *testing.T) {
		annotated := owned.DeepCopy()
		annotated.Annotations = map[string]string{"example.com/note": "hi"}
		resp := v.iptablesDnatUpdateHook(context.Background(), admission.Request{
			Operation: admissionv1.Update,
			OldObject: encode(owned),
			Object:    encode(annotated),
			UserInfo:  authenticationv1.UserInfo{Username: "system:serviceaccount:default:attacker"},
		})
		require.True(t, resp.Allowed)
	})

	t.Run("a spec update of an eip-only record by a non-controller is rejected", func(t *testing.T) {
		// ClusterIP is empty here, so the ClusterIP immutability rule below cannot catch this.
		forged := owned.DeepCopy()
		forged.Spec.InternalIP = "10.0.0.99"
		resp := v.iptablesDnatUpdateHook(context.Background(), admission.Request{
			Operation: admissionv1.Update,
			OldObject: encode(owned),
			Object:    encode(forged),
			UserInfo:  authenticationv1.UserInfo{Username: "system:serviceaccount:default:attacker"},
		})
		require.False(t, resp.Allowed)
		require.Contains(t, resp.Result.Message, "owned by the kube-ovn controller")
	})

	t.Run("the controller may write them", func(t *testing.T) {
		resp := v.iptablesDnatUpdateHook(context.Background(), admission.Request{
			Operation: admissionv1.Update,
			OldObject: encode(unowned),
			Object:    encode(owned),
			UserInfo:  authenticationv1.UserInfo{Username: controller},
		})
		require.True(t, resp.Allowed)
	})
}

// TestNftableLbRecordMayDropItsEip pins the opt-out path of a Service that stops serving its EIP:
// the controller rewrites the record to serve the ClusterIP alone, and an empty EIP is not a
// reference to validate. Rejecting it strands the Service, which keeps retrying an update it can
// never land while its ingress IP stays published.
func TestNftableLbRecordMayDropItsEip(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	require.NoError(t, ovnv1.AddToScheme(scheme))
	const controller = "system:serviceaccount:kube-system:ovn"

	served := &ovnv1.IptablesDnatRule{
		Name: "lb-web-abc",
		Labels: map[string]string{
			util.NftableLbSvcNsLabel:     "ns1",
			util.NftableLbSvcNameLabel:   "web",
			util.NftableLbSvcUIDLabel:    "uid-1",
			util.NftableLbSvcRecordLabel: "true",
			util.VpcNatGatewayNameLabel:  "gw0",
		},
		Spec: ovnv1.IptablesDnatRuleSpec{
			Type: ovnv1.DnatRuleTypeShare, EIP: "test-eip", ClusterIP: "10.96.1.5",
			ExternalPort: "80", InternalPort: "8080", InternalIP: "10.0.7.2", Protocol: "tcp",
		},
	}
	clusterIPOnly := served.DeepCopy()
	clusterIPOnly.Spec.EIP = ""

	encode := func(dnat *ovnv1.IptablesDnatRule) runtime.RawExtension { return encodeDnat(t, dnat) }
	v := &ValidatingHook{
		decoder: admission.NewDecoder(scheme),
		cache: &mockCache{objects: map[string]runtime.Object{
			"/test-eip": &ovnv1.IptablesEIP{Name: "test-eip", Spec: ovnv1.IptablesEIPSpec{V4ip: "192.168.0.1", NatGwDp: "gw0"}},
			"/gw0":      &ovnv1.VpcNatGateway{Name: "gw0"},
		}},
		controllerUserName: controller,
	}

	resp := v.iptablesDnatUpdateHook(context.Background(), admission.Request{
		Operation: admissionv1.Update,
		OldObject: encode(served),
		Object:    encode(clusterIPOnly),
		UserInfo:  authenticationv1.UserInfo{Username: controller},
	})
	require.True(t, resp.Allowed, "expected allowed, got: %+v", resp.Result)
}

// TestVpcNatGwDeleteHookBlocksClusterIPRules pins that a gateway cannot be deleted while a record
// serves a ClusterIP on it: such a record has no EIP, so the EIP-based check cannot see it, and the
// gateway would be removed with its data plane still programmed.
func TestVpcNatGwDeleteHookBlocksClusterIPRules(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	require.NoError(t, ovnv1.AddToScheme(scheme))

	clusterIPRule := &ovnv1.IptablesDnatRule{
		Name: "lb-web-abc", Labels: map[string]string{util.VpcNatGatewayNameLabel: "gw0"},
		Spec: ovnv1.IptablesDnatRuleSpec{
			Type: ovnv1.DnatRuleTypeShare, ClusterIP: "10.96.1.5",
			ExternalPort: "80", InternalPort: "8080", InternalIP: "10.0.7.2", Protocol: "tcp",
		},
	}
	req := admission.Request{Operation: admissionv1.Delete, Name: "gw0"}

	hook := func(objects ...client.Object) *ValidatingHook {
		return &ValidatingHook{client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()}
	}

	resp := hook(clusterIPRule).VpcNatGwDeleteHook(context.Background(), req)
	require.False(t, resp.Allowed)
	require.Contains(t, resp.Result.Message, "serves clusterIP 10.96.1.5")

	// Another gateway's rule, and a rule reached through an EIP (covered by the EIP check), do not block.
	otherGw := clusterIPRule.DeepCopy()
	otherGw.Name, otherGw.Labels[util.VpcNatGatewayNameLabel] = "lb-web-other", "gw1"
	eipRule := clusterIPRule.DeepCopy()
	eipRule.Name, eipRule.Spec.EIP = "lb-web-eip", "eip0"
	require.True(t, hook(otherGw, eipRule).VpcNatGwDeleteHook(context.Background(), req).Allowed)

	// A rule that is already terminating must not block the gateway forever.
	terminating := clusterIPRule.DeepCopy()
	now := metav1.Now()
	terminating.DeletionTimestamp = &now
	terminating.Finalizers = []string{"kubeovn.io/keep"}
	require.True(t, hook(terminating).VpcNatGwDeleteHook(context.Background(), req).Allowed)
}

// TestNftableLbOwnerLabelsCheckDisabled pins the escape hatch: a deployment whose controller
// authenticates as a user this webhook cannot be told about disables the check with an empty
// identity, instead of locking the controller out of its own labels.
func TestNftableLbOwnerLabelsCheckDisabled(t *testing.T) {
	t.Parallel()

	v := &ValidatingHook{}
	require.NoError(t, v.validateNftableLbOwnerLabels(
		admission.Request{
			UserInfo: authenticationv1.UserInfo{Username: "system:serviceaccount:default:anyone"},
		},
		nil, map[string]string{util.NftableLbSvcNsLabel: "ns1", util.NftableLbSvcNameLabel: "svc"},
	))
}

// TestIptablesEIPUpdateHookAllowsQoSChange pins what a ready EIP may still change: its QoS policy,
// which the controller reconciles in place, and nothing else. Rejecting the QoS field would make
// the eip QoS feature unusable, because an EIP is only ever used once it is ready.
func TestIptablesEIPUpdateHookAllowsQoSChange(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	require.NoError(t, ovnv1.AddToScheme(scheme))
	encode := func(eip *ovnv1.IptablesEIP) runtime.RawExtension {
		raw, err := json.Marshal(eip)
		require.NoError(t, err)
		return runtime.RawExtension{Raw: raw}
	}

	ready := &ovnv1.IptablesEIP{
		Name:   "eip0",
		Spec:   ovnv1.IptablesEIPSpec{V4ip: "192.168.0.1", NatGwDp: "gw0", ExternalSubnet: "ext"},
		Status: ovnv1.IptablesEIPStatus{IP: "192.168.0.1", Ready: true},
	}
	v := &ValidatingHook{
		decoder: admission.NewDecoder(scheme),
		cache: &mockCache{objects: map[string]runtime.Object{
			"kube-system/ovn-vpc-nat-config": &corev1.ConfigMap{
				Name: util.VpcNatConfig, Namespace: metav1.NamespaceSystem,
				Data: map[string]string{"image": "test-image"},
			},
			"kube-system/ovn-vpc-nat-gw-config": &corev1.ConfigMap{
				Name: util.VpcNatGatewayConfig, Namespace: metav1.NamespaceSystem,
				Data: map[string]string{"enable-vpc-nat-gw": "true"},
			},
			"/ext":  &ovnv1.Subnet{Name: "ext", Spec: ovnv1.SubnetSpec{CIDRBlock: "192.168.0.0/24"}},
			"/gw0":  &ovnv1.VpcNatGateway{Name: "gw0"},
			"/qos0": &ovnv1.QoSPolicy{Name: "qos0"},
		}},
	}
	update := func(newEip *ovnv1.IptablesEIP) admission.Response {
		return v.iptablesEIPUpdateHook(context.Background(), admission.Request{
			Operation: admissionv1.Update,
			OldObject: encode(ready),
			Object:    encode(newEip),
		})
	}

	withQoS := ready.DeepCopy()
	withQoS.Spec.QoSPolicy = "qos0"
	resp := update(withQoS)
	require.True(t, resp.Allowed, "attaching a qos policy to a ready eip must be allowed, got: %+v", resp.Result)

	detached := withQoS.DeepCopy()
	detached.Spec.QoSPolicy = ""
	resp = v.iptablesEIPUpdateHook(context.Background(), admission.Request{
		Operation: admissionv1.Update,
		OldObject: encode(withQoS),
		Object:    encode(detached),
	})
	require.True(t, resp.Allowed, "detaching the qos policy must be allowed, got: %+v", resp.Result)

	readdressed := ready.DeepCopy()
	readdressed.Spec.V4ip = "192.168.0.2"
	resp = update(readdressed)
	require.False(t, resp.Allowed, "the address of a ready eip stays immutable")
	require.Contains(t, resp.Result.Message, "is ready, does not support change")

	moved := ready.DeepCopy()
	moved.Spec.NatGwDp = "gw1"
	resp = update(moved)
	require.False(t, resp.Allowed, "the gateway of an eip stays immutable")
	require.Contains(t, resp.Result.Message, "NatGwDp is immutable")
}

// TestValidateIptablesSnatAcceptsBareHostAddress pins that admission accepts exactly what the
// controller can program: a bare IPv4 address is a per-host SNAT, which the controller normalizes
// to a /32 prefix. Anything that is not an address or a CIDR is still rejected.
func TestValidateIptablesSnatAcceptsBareHostAddress(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	require.NoError(t, ovnv1.AddToScheme(scheme))
	v := &ValidatingHook{
		decoder: admission.NewDecoder(scheme),
		cache: &mockCache{objects: map[string]runtime.Object{
			"/eip0": &ovnv1.IptablesEIP{Name: "eip0", Spec: ovnv1.IptablesEIPSpec{V4ip: "192.168.0.1", NatGwDp: "gw0"}},
		}},
	}
	snat := func(cidr string) *ovnv1.IptablesSnatRule {
		return &ovnv1.IptablesSnatRule{
			Name: "snat0", Spec: ovnv1.IptablesSnatRuleSpec{EIP: "eip0", InternalCIDR: cidr},
		}
	}

	require.NoError(t, v.ValidateIptablesSnat(context.Background(), snat("10.0.0.0/24")))
	require.NoError(t, v.ValidateIptablesSnat(context.Background(), snat("10.0.0.5")), "a bare host address is normalized to /32 by the controller")
	require.Error(t, v.ValidateIptablesSnat(context.Background(), snat("10.0.0.300")))
	require.Error(t, v.ValidateIptablesSnat(context.Background(), snat("not-a-cidr")))
}

func TestVpcNatGwNoDefaultEIPValidation(t *testing.T) {
	t.Setenv(util.EnvPodNamespace, "")

	scheme := runtime.NewScheme()
	require.NoError(t, ovnv1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, nadv1.AddToScheme(scheme))
	decoder := admission.NewDecoder(scheme)

	baseCacheObjects := func(externalSubnet *ovnv1.Subnet) map[string]runtime.Object {
		objs := map[string]runtime.Object{
			"kube-system/ovn-vpc-nat-config": &corev1.ConfigMap{
				Name: util.VpcNatConfig, Namespace: metav1.NamespaceSystem,
				Data: map[string]string{"image": "test-image"},
			},
			"kube-system/ovn-vpc-nat-gw-config": &corev1.ConfigMap{
				Name: util.VpcNatGatewayConfig, Namespace: metav1.NamespaceSystem,
				Data: map[string]string{"enable-vpc-nat-gw": "true"},
			},
			"/test-vpc": &ovnv1.Vpc{Name: "test-vpc"},
			"/test-subnet": &ovnv1.Subnet{
				Name: "test-subnet",
				Spec: ovnv1.SubnetSpec{CIDRBlock: "10.0.0.0/24"},
			},
		}
		if externalSubnet != nil {
			objs["/"+externalSubnet.Name] = externalSubnet
		}
		return objs
	}

	makeReq := func(gw ovnv1.VpcNatGateway, oldGw *ovnv1.VpcNatGateway) admission.Request {
		raw, err := json.Marshal(gw)
		require.NoError(t, err)
		req := admission.Request{
			Operation: admissionv1.Create,
			Object:    runtime.RawExtension{Raw: raw},
		}
		if oldGw != nil {
			oldRaw, err := json.Marshal(oldGw)
			require.NoError(t, err)
			req.Operation = admissionv1.Update
			req.OldObject = runtime.RawExtension{Raw: oldRaw}
		}
		return req
	}

	now := metav1.Now()

	tests := []struct {
		name           string
		gw             ovnv1.VpcNatGateway
		oldGw          *ovnv1.VpcNatGateway
		externalSubnet *ovnv1.Subnet
		nad            *nadv1.NetworkAttachmentDefinition
		useAPIReader   bool
		wantAllowed    bool
		wantErrPart    string
	}{
		{
			name: "noDefaultEIP true with kube-ovn IPAM NAD is rejected",
			gw: ovnv1.VpcNatGateway{
				Name: "test-gw",
				Spec: ovnv1.VpcNatGatewaySpec{
					Vpc:             "test-vpc",
					Subnet:          "test-subnet",
					ExternalSubnets: []string{"ext-subnet"},
					NoDefaultEIP:    true,
					Replicas:        1,
				},
			},
			externalSubnet: &ovnv1.Subnet{
				Name: "ext-subnet",
				Spec: ovnv1.SubnetSpec{Provider: "ext-nad.kube-system"},
			},
			nad: &nadv1.NetworkAttachmentDefinition{
				Name:      "ext-nad",
				Namespace: "kube-system",
				Spec: nadv1.NetworkAttachmentDefinitionSpec{
					Config: `{"cniVersion":"0.3.0","type":"macvlan","master":"eth0","mode":"bridge","ipam":{"type":"kube-ovn","provider":"ext-nad.kube-system"}}`,
				},
			},
			useAPIReader: true,
			wantAllowed:  false,
			wantErrPart:  `found ipam.type "kube-ovn"`,
		},
		{
			name: "noDefaultEIP true with third-party IPAM NAD is rejected",
			gw: ovnv1.VpcNatGateway{
				Name: "test-gw",
				Spec: ovnv1.VpcNatGatewaySpec{
					Vpc:             "test-vpc",
					Subnet:          "test-subnet",
					ExternalSubnets: []string{"ext-subnet"},
					NoDefaultEIP:    true,
					Replicas:        1,
				},
			},
			externalSubnet: &ovnv1.Subnet{
				Name: "ext-subnet",
				Spec: ovnv1.SubnetSpec{Provider: "ext-nad.kube-system"},
			},
			nad: &nadv1.NetworkAttachmentDefinition{
				Name:      "ext-nad",
				Namespace: "kube-system",
				Spec: nadv1.NetworkAttachmentDefinitionSpec{
					Config: `{"cniVersion":"0.3.0","type":"macvlan","master":"eth0","mode":"bridge","ipam":{"type":"host-local","subnet":"192.168.0.0/24"}}`,
				},
			},
			useAPIReader: true,
			wantAllowed:  false,
			wantErrPart:  `found ipam.type "host-local"`,
		},
		{
			name: "noDefaultEIP true with kube-ovn CNI NAD is rejected",
			gw: ovnv1.VpcNatGateway{
				Name: "test-gw",
				Spec: ovnv1.VpcNatGatewaySpec{
					Vpc:             "test-vpc",
					Subnet:          "test-subnet",
					ExternalSubnets: []string{"ext-subnet"},
					NoDefaultEIP:    true,
					Replicas:        1,
				},
			},
			externalSubnet: &ovnv1.Subnet{
				Name: "ext-subnet",
				Spec: ovnv1.SubnetSpec{Provider: "ext-nad.kube-system.ovn"},
			},
			nad: &nadv1.NetworkAttachmentDefinition{
				Name:      "ext-nad",
				Namespace: "kube-system",
				Spec: nadv1.NetworkAttachmentDefinitionSpec{
					Config: `{"cniVersion":"0.3.0","type":"kube-ovn","provider":"ext-nad.kube-system.ovn"}`,
				},
			},
			useAPIReader: true,
			wantAllowed:  false,
			wantErrPart:  `uses "kube-ovn" CNI`,
		},
		{
			name: "noDefaultEIP true with no-IPAM macvlan NAD via apiReader is allowed",
			gw: ovnv1.VpcNatGateway{
				Name: "test-gw",
				Spec: ovnv1.VpcNatGatewaySpec{
					Vpc:             "test-vpc",
					Subnet:          "test-subnet",
					ExternalSubnets: []string{"ext-subnet"},
					NoDefaultEIP:    true,
					Replicas:        1,
				},
			},
			externalSubnet: &ovnv1.Subnet{
				Name: "ext-subnet",
				Spec: ovnv1.SubnetSpec{Provider: "ext-nad.kube-system"},
			},
			nad: &nadv1.NetworkAttachmentDefinition{
				Name:      "ext-nad",
				Namespace: "kube-system",
				Spec: nadv1.NetworkAttachmentDefinitionSpec{
					Config: `{"cniVersion":"0.3.0","type":"macvlan","master":"eth0","mode":"bridge"}`,
				},
			},
			useAPIReader: true,
			wantAllowed:  true,
		},
		{
			name: "noDefaultEIP true with fallback default external subnet name and nil apiReader is allowed",
			gw: ovnv1.VpcNatGateway{
				Name: "test-gw",
				Spec: ovnv1.VpcNatGatewaySpec{
					Vpc:          "test-vpc",
					Subnet:       "test-subnet",
					NoDefaultEIP: true,
					Replicas:     1,
				},
			},
			externalSubnet: &ovnv1.Subnet{
				Name: "ovn-vpc-external-network",
				Spec: ovnv1.SubnetSpec{Provider: util.OvnProvider},
			},
			nad: &nadv1.NetworkAttachmentDefinition{
				Name:      "ovn-vpc-external-network",
				Namespace: metav1.NamespaceSystem,
				Spec: nadv1.NetworkAttachmentDefinitionSpec{
					Config: `{"cniVersion":"0.3.0","type":"macvlan","master":"eth0","mode":"bridge"}`,
				},
			},
			useAPIReader: false,
			wantAllowed:  true,
		},
		{
			name: "noDefaultEIP false with kube-ovn IPAM NAD is allowed",
			gw: ovnv1.VpcNatGateway{
				Name: "test-gw",
				Spec: ovnv1.VpcNatGatewaySpec{
					Vpc:             "test-vpc",
					Subnet:          "test-subnet",
					ExternalSubnets: []string{"ext-subnet"},
					NoDefaultEIP:    false,
					Replicas:        1,
				},
			},
			externalSubnet: &ovnv1.Subnet{
				Name: "ext-subnet",
				Spec: ovnv1.SubnetSpec{Provider: "ext-nad.kube-system"},
			},
			nad: &nadv1.NetworkAttachmentDefinition{
				Name:      "ext-nad",
				Namespace: "kube-system",
				Spec: nadv1.NetworkAttachmentDefinitionSpec{
					Config: `{"cniVersion":"0.3.0","type":"macvlan","master":"eth0","mode":"bridge","ipam":{"type":"kube-ovn","provider":"ext-nad.kube-system"}}`,
				},
			},
			useAPIReader: true,
			wantAllowed:  true,
		},
		{
			name: "noDefaultEIP true with missing external NAD is rejected",
			gw: ovnv1.VpcNatGateway{
				Name: "test-gw",
				Spec: ovnv1.VpcNatGatewaySpec{
					Vpc:             "test-vpc",
					Subnet:          "test-subnet",
					ExternalSubnets: []string{"ext-subnet"},
					NoDefaultEIP:    true,
					Replicas:        1,
				},
			},
			externalSubnet: &ovnv1.Subnet{
				Name: "ext-subnet",
				Spec: ovnv1.SubnetSpec{Provider: "ext-nad.kube-system"},
			},
			useAPIReader: true,
			wantAllowed:  false,
			wantErrPart:  "failed to get external NetworkAttachmentDefinition kube-system/ext-nad",
		},
		{
			name: "terminating update with DeletionTimestamp set skips external NAD validation",
			gw: ovnv1.VpcNatGateway{
				Name:              "test-gw",
				DeletionTimestamp: &now,
				Spec: ovnv1.VpcNatGatewaySpec{
					Vpc:             "test-vpc",
					Subnet:          "test-subnet",
					ExternalSubnets: []string{"deleted-ext-subnet"},
					NoDefaultEIP:    true,
					Replicas:        1,
				},
			},
			oldGw: &ovnv1.VpcNatGateway{
				Name:              "test-gw",
				DeletionTimestamp: &now,
				Finalizers:        []string{util.KubeOVNControllerFinalizer},
				Spec: ovnv1.VpcNatGatewaySpec{
					Vpc:             "test-vpc",
					Subnet:          "test-subnet",
					ExternalSubnets: []string{"deleted-ext-subnet"},
					NoDefaultEIP:    true,
					Replicas:        1,
				},
			},
			useAPIReader: true,
			wantAllowed:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cacheObjs := baseCacheObjects(tt.externalSubnet)
			apiObjs := map[string]runtime.Object{}
			if tt.nad != nil {
				key := tt.nad.Namespace + "/" + tt.nad.Name
				if tt.useAPIReader {
					// Put NAD only in apiReader to prove ValidateVpcNatGW does not query v.cache for NADs.
					apiObjs[key] = tt.nad
				} else {
					cacheObjs[key] = tt.nad
				}
			}
			v := &ValidatingHook{
				decoder: decoder,
				cache:   &mockCache{objects: cacheObjs},
			}
			if tt.useAPIReader {
				v.apiReader = &mockCache{objects: apiObjs}
			}

			resp := v.VpcNatGwCreateOrUpdateHook(context.Background(), makeReq(tt.gw, tt.oldGw))
			require.Equal(t, tt.wantAllowed, resp.Allowed, "unexpected admission result: %+v", resp.Result)
			if !tt.wantAllowed {
				require.Contains(t, resp.Result.Message, tt.wantErrPart)
			}
		})
	}
}
