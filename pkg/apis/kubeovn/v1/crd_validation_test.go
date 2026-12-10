package v1

import (
	"errors"
	"io"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	apiextensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	"k8s.io/apimachinery/pkg/util/yaml"
)

func TestGeneratedCRDValidationRules(t *testing.T) {
	crds := loadGeneratedCRDs(t)

	tests := []struct {
		name  string
		path  []string
		value any
		valid bool
	}{
		{name: "ippool non-empty ips", path: []string{"spec", "ips"}, value: []any{"192.0.2.10"}, valid: true},
		{name: "ippool empty ips", path: []string{"spec", "ips"}, value: []any{}, valid: false},
		{name: "security group valid port", path: []string{"spec", "ingressRules"}, value: []any{map[string]any{"priority": 1, "portRangeMin": 1, "portRangeMax": 65535, "sourcePortRangeMin": 1, "sourcePortRangeMax": 65535}}, valid: true},
		{name: "security group invalid port", path: []string{"spec", "ingressRules"}, value: []any{map[string]any{"priority": 0}}, valid: false},
		{name: "subnet valid mtu", path: []string{"spec", "mtu"}, value: int64(1500), valid: true},
		{name: "subnet invalid mtu", path: []string{"spec", "mtu"}, value: int64(67), valid: false},
		{name: "switch lb valid port", path: []string{"spec", "ports"}, value: []any{map[string]any{"port": 65535, "targetPort": 1}}, valid: true},
		{name: "switch lb invalid port", path: []string{"spec", "ports"}, value: []any{map[string]any{"port": 65536}}, valid: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			crd := crds[map[string]string{
				"ippool non-empty ips":        "ippools.kubeovn.io",
				"ippool empty ips":            "ippools.kubeovn.io",
				"security group valid port":   "security-groups.kubeovn.io",
				"security group invalid port": "security-groups.kubeovn.io",
				"subnet valid mtu":            "subnets.kubeovn.io",
				"subnet invalid mtu":          "subnets.kubeovn.io",
				"switch lb valid port":        "switch-lb-rules.kubeovn.io",
				"switch lb invalid port":      "switch-lb-rules.kubeovn.io",
			}[tt.name]]
			var schema apiextensions.JSONSchemaProps
			require.NoError(t, apiextensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(crd.Spec.Versions[0].Schema.OpenAPIV3Schema, &schema, nil))
			validator, _, err := validation.NewSchemaValidator(&schema)
			require.NoError(t, err)
			object := map[string]any{"spec": map[string]any{"subnet": "subnet-a"}}
			setNested(object, tt.path, tt.value)
			result := validator.Validate(object)
			require.Equal(t, tt.valid, result.IsValid(), "%v", result.Errors)
		})
	}

	ippool := crds["ippools.kubeovn.io"].Spec.Versions[0].Schema.OpenAPIV3Schema
	require.Contains(t, ippool.Properties["spec"].Properties["subnet"].XValidations[0].Rule, "self == oldSelf")

	veg := crds["vpc-egress-gateways.kubeovn.io"].Spec.Versions[0].Schema.OpenAPIV3Schema
	policy := veg.Properties["spec"].Properties["policies"].Items.Schema.XValidations[0].Rule
	require.Contains(t, policy, "size(self.ipBlocks) != 0")
	require.Contains(t, policy, "size(self.subnets) != 0")

}

func loadGeneratedCRDs(t *testing.T) map[string]*apiextensionsv1.CustomResourceDefinition {
	t.Helper()
	file, err := os.Open("../../../../charts/kube-ovn-v2/crds/kube-ovn-crd.yaml")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, file.Close()) })
	decoder := yaml.NewYAMLOrJSONDecoder(file, 4096)
	crds := make(map[string]*apiextensionsv1.CustomResourceDefinition)
	for {
		var crd apiextensionsv1.CustomResourceDefinition
		err := decoder.Decode(&crd)
		if errors.Is(err, io.EOF) {
			return crds
		}
		require.NoError(t, err)
		crds[crd.Name] = &crd
	}
}

func setNested(object map[string]any, path []string, value any) {
	current := object
	for _, key := range path[:len(path)-1] {
		next, ok := current[key].(map[string]any)
		if !ok {
			next = make(map[string]any)
			current[key] = next
		}
		current = next
	}
	current[path[len(path)-1]] = value
}
