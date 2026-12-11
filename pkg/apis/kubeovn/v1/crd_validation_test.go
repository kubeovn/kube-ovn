package v1

import (
	"bufio"
	"errors"
	"io"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	crdvalidation "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/validation"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel/model"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/listtype"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	"k8s.io/apimachinery/pkg/util/json"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"k8s.io/apiserver/pkg/cel/common"
	"sigs.k8s.io/yaml"
)

func TestGeneratedCRDRegistration(t *testing.T) {
	for name, crd := range loadGeneratedCRDs(t) {
		t.Run(name, func(t *testing.T) {
			require.Empty(t, crdvalidation.ValidateCustomResourceDefinition(t.Context(), crd))
		})
	}
}

func TestGeneratedCRDValidationRules(t *testing.T) {
	crds := loadGeneratedCRDs(t)
	tests := []struct {
		name, resource, object, oldObject, wantError string
	}{
		{name: "IPPool omitted spec", resource: "ippools", object: `{}`, wantError: "spec in body is required"},
		{name: "IPPool removed spec", resource: "ippools", object: `{}`, oldObject: `{"spec":{"subnet":"subnet-a","ipCount":1}}`, wantError: "spec in body is required"},
		{name: "IPPool empty subnet", resource: "ippools", object: `{"spec":{"subnet":"","ipCount":1}}`, wantError: "spec.subnet"},
		{name: "IPPool repair empty legacy subnet", resource: "ippools", object: `{"spec":{"subnet":"subnet-a","ipCount":1}}`, oldObject: `{"spec":{"subnet":"","ipCount":1}}`},
		{name: "IPPool repair missing legacy spec", resource: "ippools", object: `{"spec":{"subnet":"subnet-a","ipCount":1}}`, oldObject: `{}`},
		{name: "IPPool explicit IPs", resource: "ippools", object: `{"spec":{"subnet":"subnet-a","ips":["192.0.2.10"]}}`},
		{name: "IPPool dynamic allocation", resource: "ippools", object: `{"spec":{"subnet":"subnet-a","ipCount":1}}`},
		{name: "IPPool empty IPs", resource: "ippools", object: `{"spec":{"subnet":"subnet-a","ips":[]}}`, wantError: "spec.ips"},
		{name: "IPPool invalid IP", resource: "ippools", object: `{"spec":{"subnet":"subnet-a","ips":["invalid"]}}`, wantError: "spec.ips"},
		{name: "IPPool CIDR and ranges", resource: "ippools", object: `{"spec":{"subnet":"subnet-a","ips":["192.0.2.0/24","192.0.2.10..192.0.2.12","2001:db8::1..2001:db8::4"]}}`},
		{name: "IPPool duplicate IP", resource: "ippools", object: `{"spec":{"subnet":"subnet-a","ips":["192.0.2.10","192.0.2.10"]}}`, wantError: "Duplicate value"},
		{name: "IPPool subnet unchanged", resource: "ippools", object: `{"spec":{"subnet":"subnet-a","ipCount":2}}`, oldObject: `{"spec":{"subnet":"subnet-a","ipCount":1}}`},
		{name: "IPPool subnet changed", resource: "ippools", object: `{"spec":{"subnet":"subnet-b","ipCount":1}}`, oldObject: `{"spec":{"subnet":"subnet-a","ipCount":1}}`, wantError: "This field is immutable"},
		{name: "ProviderNetwork update with unchanged legacy name", resource: "provider-networks", object: `{"metadata":{"name":"int","labels":{"team":"network"}},"spec":{"defaultInterface":"eth1"}}`, oldObject: `{"metadata":{"name":"int"},"spec":{"defaultInterface":"eth1"}}`},
		{name: "ProviderNetwork reserved name", resource: "provider-networks", object: `{"metadata":{"name":"int"},"spec":{"defaultInterface":"eth1"}}`, wantError: "metadata.name"},
		{name: "QoSPolicy invalid burst", resource: "qos-policies", object: `{"spec":{"bandwidthLimitRules":[{"name":"rule","burstMax":"10Mb"}]}}`, wantError: "burstMax"},
		{name: "QoSPolicy duplicate name", resource: "qos-policies", object: `{"spec":{"bandwidthLimitRules":[{"name":"rule","rateMax":"1"},{"name":"rule","rateMax":"2"}]}}`, wantError: "Duplicate value"},
		{name: "SecurityGroup port bounds", resource: "security-groups", object: `{"spec":{"ingressRules":[{"priority":1,"portRangeMin":1,"portRangeMax":65535}]}}`},
		{name: "SecurityGroup priority out of range", resource: "security-groups", object: `{"spec":{"egressRules":[{"priority":16385}]}}`, wantError: "priority"},
		{name: "Subnet MAC-only protocol", resource: "subnets", object: `{"metadata":{"name":"subnet-a"},"spec":{"protocol":"Mac","mtu":1500}}`},
		{name: "Subnet default MTU", resource: "subnets", object: `{"metadata":{"name":"subnet-a"},"spec":{"mtu":0}}`},
		{name: "Subnet update with unchanged legacy name", resource: "subnets", object: `{"metadata":{"name":"1subnet","finalizers":[]},"spec":{}}`, oldObject: `{"metadata":{"name":"1subnet","finalizers":["kubeovn.io/subnet"]},"spec":{}}`},
		{name: "Subnet MTU out of range", resource: "subnets", object: `{"metadata":{"name":"subnet-a"},"spec":{"mtu":67}}`, wantError: "mtu"},
		{name: "Subnet numeric prefix", resource: "subnets", object: `{"metadata":{"name":"1subnet"},"spec":{}}`, wantError: "metadata.name"},
		{name: "Subnet reserved table ID", resource: "subnets", object: `{"metadata":{"name":"subnet-a"},"spec":{"policyRoutingTableID":254}}`, wantError: "are reserved"},
		{name: "RouterLBRule omitted port", resource: "router-lb-rules", object: `{"spec":{"ports":[{}]}}`, wantError: "port in body is required"},
		{name: "RouterLBRule port out of range", resource: "router-lb-rules", object: `{"spec":{"ports":[{"port":65536}]}}`, wantError: "port"},
		{name: "BGP four-byte ASN", resource: "bgp-confs", object: `{"spec":{"localASN":4294967295,"peerASN":4200000000}}`},
		{name: "BGP ASN out of range", resource: "bgp-confs", object: `{"spec":{"localASN":4294967296,"peerASN":4200000000}}`, wantError: "localASN"},
		{name: "SwitchLBRule omitted port", resource: "switch-lb-rules", object: `{"spec":{"ports":[{"targetPort":1}]}}`, wantError: "port in body is required"},
		{name: "SwitchLBRule port bounds", resource: "switch-lb-rules", object: `{"spec":{"ports":[{"port":65535,"targetPort":1}]}}`},
		{name: "SwitchLBRule port out of range", resource: "switch-lb-rules", object: `{"spec":{"ports":[{"port":65536}]}}`, wantError: "port"},
		{name: "SwitchLBRule target port out of range", resource: "switch-lb-rules", object: `{"spec":{"ports":[{"port":1,"targetPort":0}]}}`, wantError: "targetPort"},
		{name: "VPC DNS replicas out of range", resource: "vpc-dnses", object: `{"spec":{"replicas":4}}`, wantError: "replicas"},
		{name: "VpcNatGateway invalid route CIDR", resource: "vpc-nat-gateways", object: `{"spec":{"routes":[{"cidr":"invalid","nextHopIP":"192.0.2.1"}]}}`, wantError: "cidr"},
		{name: "VpcNatGateway affinity weight out of range", resource: "vpc-nat-gateways", object: `{"spec":{"affinity":{"nodeAffinity":{"preferredDuringSchedulingIgnoredDuringExecution":[{"weight":101,"preference":{}}]}}}}`, wantError: "weight"},
		{name: "VpcNatGateway default toleration semantics", resource: "vpc-nat-gateways", object: `{"spec":{"tolerations":[{"key":"example","operator":"","effect":""}]}}`},
		{name: "VpcEgressGateway matchFields unsupported operator", resource: "vpc-egress-gateways", object: `{"spec":{"replicas":1,"externalSubnet":"external","policies":[{"subnets":["source"]}],"nodeSelector":[{"matchFields":[{"key":"metadata.name","operator":"Exists","values":["node-1"]}]}]}}`, wantError: "operator"},
		{name: "VpcEgressGateway matchFields unsupported field", resource: "vpc-egress-gateways", object: `{"spec":{"replicas":1,"externalSubnet":"external","policies":[{"subnets":["source"]}],"nodeSelector":[{"matchFields":[{"key":"metadata.namespace","operator":"In","values":["node-1"]}]}]}}`, wantError: "metadata.name"},
		{name: "VpcEgressGateway matchFields requires one value", resource: "vpc-egress-gateways", object: `{"spec":{"replicas":1,"externalSubnet":"external","policies":[{"subnets":["source"]}],"nodeSelector":[{"matchFields":[{"key":"metadata.name","operator":"In","values":["node-1","node-2"]}]}]}}`, wantError: "values"},
		{name: "VpcEgressGateway matchFields invalid node name", resource: "vpc-egress-gateways", object: `{"spec":{"replicas":1,"externalSubnet":"external","policies":[{"subnets":["source"]}],"nodeSelector":[{"matchFields":[{"key":"metadata.name","operator":"In","values":["Not a hostname"]}]}]}}`, wantError: "values"},
		{name: "VpcEgressGateway valid matchFields", resource: "vpc-egress-gateways", object: `{"spec":{"replicas":1,"externalSubnet":"external","policies":[{"subnets":["source"]}],"nodeSelector":[{"matchFields":[{"key":"metadata.name","operator":"In","values":["node-1"]}]}]}}`},
		{name: "VpcEgressGateway invalid node selector operator", resource: "vpc-egress-gateways", object: `{"spec":{"replicas":1,"externalSubnet":"external","policies":[{"subnets":["source"]}],"nodeSelector":[{"matchExpressions":[{"key":"node","operator":"Invalid"}]}]}}`, wantError: "operator"},
		{name: "VpcEgressGateway invalid IP block", resource: "vpc-egress-gateways", object: `{"spec":{"replicas":1,"externalSubnet":"external","policies":[{"ipBlocks":["invalid"]}]}}`, wantError: "ipBlocks"},
		{name: "VpcEgressGateway omitted spec", resource: "vpc-egress-gateways", object: `{}`, wantError: "spec in body is required"},
		{name: "VpcEgressGateway valid policy", resource: "vpc-egress-gateways", object: `{"spec":{"replicas":1,"externalSubnet":"external","policies":[{"ipBlocks":[],"subnets":["source"]}]}}`},
		{name: "VpcEgressGateway empty policy", resource: "vpc-egress-gateways", object: `{"spec":{"replicas":1,"externalSubnet":"external","policies":[{"ipBlocks":[],"subnets":[]}]}}`, wantError: "Each policy MUST have at least one"},
		{name: "VpcEgressGateway empty namespace selector", resource: "vpc-egress-gateways", object: `{"spec":{"replicas":1,"externalSubnet":"external","selectors":[{"namespaceSelector":{"matchLabels":{}}}]}}`, wantError: "Each namespace selector MUST have at least one"},
		{name: "VpcEgressGateway empty pod selector", resource: "vpc-egress-gateways", object: `{"spec":{"replicas":1,"externalSubnet":"external","selectors":[{"podSelector":{"matchExpressions":[]}}]}}`, wantError: "Each pod selector MUST have at least one"},
		{name: "VpcEgressGateway valid selector", resource: "vpc-egress-gateways", object: `{"spec":{"replicas":1,"externalSubnet":"external","selectors":[{"podSelector":{"matchLabels":{"app":"example"},"matchExpressions":[]}}]}}`},
		{name: "VpcEgressGateway dual-stack address orderings", resource: "vpc-egress-gateways", object: `{"spec":{"replicas":2,"externalSubnet":"external","policies":[{"subnets":["source"]}],"internalIPs":["192.0.2.10,2001:db8::10","2001:db8::11,192.0.2.11"],"externalIPs":["198.51.100.10,2001:db8:1::10","2001:db8:1::11,198.51.100.11"]}}`},
		{name: "VPC BFD IPv4 first", resource: "vpcs", object: `{"spec":{"bfdPort":{"enabled":true,"ip":"192.0.2.10,2001:db8::10"}}}`},
		{name: "VPC BFD IPv6 first", resource: "vpcs", object: `{"spec":{"bfdPort":{"enabled":true,"ip":"2001:db8::10,192.0.2.10"}}}`},
		{name: "VPC BFD disabled", resource: "vpcs", object: `{"spec":{"bfdPort":{"enabled":false}}}`},
		{name: "VPC BFD IP omitted", resource: "vpcs", object: `{"spec":{"bfdPort":{"enabled":true}}}`, wantError: "Port IP must be set"},
		{name: "VPC BFD IP set", resource: "vpcs", object: `{"spec":{"bfdPort":{"enabled":true,"ip":"192.0.2.10"}}}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			crd := crds[tt.resource+".kubeovn.io"]
			require.NotNil(t, crd)
			err := validateGeneratedCR(t, crd.Spec.Validation.OpenAPIV3Schema, tt.object, tt.oldObject)
			if tt.wantError == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.wantError)
			}
		})
	}
}

func validateGeneratedCR(t *testing.T, openAPI *apiextensions.JSONSchemaProps, object, oldObject string) error {
	t.Helper()
	validator, _, err := validation.NewSchemaValidator(openAPI)
	require.NoError(t, err)
	structural, err := schema.NewStructural(openAPI)
	require.NoError(t, err)

	var obj, oldObj map[string]any
	require.NoError(t, json.Unmarshal([]byte(object), &obj))
	if oldObject != "" {
		require.NoError(t, json.Unmarshal([]byte(oldObject), &oldObj))
	}

	result := validator.Validate(obj)
	var celOptions []cel.Option
	if oldObj != nil {
		correlation := common.NewCorrelatedObject(obj, oldObj, &model.Structural{Structural: structural})
		result = validator.ValidateUpdate(obj, oldObj, validation.WithRatcheting(correlation))
		celOptions = append(celOptions, cel.WithRatcheting(correlation))
	}
	validationErrors := result.Errors
	if oldObj == nil || len(listtype.ValidateListSetsAndMaps(nil, structural, oldObj)) == 0 {
		for _, err := range listtype.ValidateListSetsAndMaps(nil, structural, obj) {
			validationErrors = append(validationErrors, err)
		}
	}
	if rules := cel.NewValidator(structural, true, celconfig.PerCallLimit); rules != nil {
		var old any
		if oldObj != nil {
			old = oldObj
		}
		celErrors, _ := rules.Validate(t.Context(), nil, structural, obj, old, celconfig.RuntimeCELCostBudget, celOptions...)
		for _, err := range celErrors {
			validationErrors = append(validationErrors, err)
		}
	}
	return errors.Join(validationErrors...)
}

func loadGeneratedCRDs(t *testing.T) map[string]*apiextensions.CustomResourceDefinition {
	t.Helper()
	file, err := os.Open("../../../../charts/kube-ovn-v2/crds/kube-ovn-crd.yaml")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, file.Close()) })

	reader := utilyaml.NewYAMLReader(bufio.NewReader(file))
	crds := make(map[string]*apiextensions.CustomResourceDefinition)
	for {
		document, err := reader.Read()
		if errors.Is(err, io.EOF) {
			require.NotEmpty(t, crds)
			return crds
		}
		require.NoError(t, err)
		var crd apiextensionsv1.CustomResourceDefinition
		require.NoError(t, yaml.UnmarshalStrict(document, &crd))
		require.NotEmpty(t, crd.Name)
		require.NotContains(t, crds, crd.Name, "duplicate CRD")
		apiextensionsv1.SetDefaults_CustomResourceDefinition(&crd)
		var internal apiextensions.CustomResourceDefinition
		require.NoError(t, apiextensionsv1.Convert_v1_CustomResourceDefinition_To_apiextensions_CustomResourceDefinition(&crd, &internal, nil))
		crds[crd.Name] = &internal
	}
}
