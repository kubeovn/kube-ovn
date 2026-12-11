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
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/defaulting"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	"k8s.io/apiextensions-apiserver/pkg/registry/customresource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	runtimeschema "k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/json"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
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
		{name: "IPPool omitted spec", resource: "ippools", object: `{}`, wantError: "spec: Required value"},
		{name: "IPPool removed spec", resource: "ippools", object: `{}`, oldObject: `{"spec":{"subnet":"subnet-a","ipCount":1}}`, wantError: "spec: Required value"},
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
		{name: "SecurityGroup priority omitted", resource: "security-groups", object: `{"spec":{"egressRules":[{"protocol":"icmp"}]}}`, wantError: "priority"},
		{name: "SecurityGroup TCP port range omitted", resource: "security-groups", object: `{"spec":{"ingressRules":[{"priority":1,"protocol":"tcp"}]}}`, wantError: "portRange"},
		{name: "SecurityGroup UDP port range inverted", resource: "security-groups", object: `{"spec":{"egressRules":[{"priority":1,"protocol":"udp","portRangeMin":100,"portRangeMax":90}]}}`, wantError: "portRange"},
		{name: "SecurityGroup TCP source range omitted with local IP", resource: "security-groups", object: `{"spec":{"ingressRules":[{"priority":1,"protocol":"tcp","portRangeMin":80,"portRangeMax":80,"localAddress":"192.0.2.10"}]}}`, wantError: "sourcePortRange"},
		{name: "SecurityGroup TCP ports with no local IP", resource: "security-groups", object: `{"spec":{"ingressRules":[{"priority":1,"protocol":"tcp","portRangeMin":80,"portRangeMax":80}]}}`},
		{name: "SecurityGroup ICMP with unused zero ports", resource: "security-groups", object: `{"spec":{"ingressRules":[{"priority":1,"protocol":"icmp","portRangeMin":0,"portRangeMax":0,"sourcePortRangeMin":0,"sourcePortRangeMax":0}]}}`},
		{name: "SecurityGroup TCP rejects zero port", resource: "security-groups", object: `{"spec":{"ingressRules":[{"priority":1,"protocol":"tcp","portRangeMin":0,"portRangeMax":80}]}}`, wantError: "portRange"},
		{name: "SecurityGroup TCP rejects zero source port", resource: "security-groups", object: `{"spec":{"ingressRules":[{"priority":1,"protocol":"tcp","localAddress":"192.0.2.10","portRangeMin":80,"portRangeMax":80,"sourcePortRangeMin":0,"sourcePortRangeMax":80}]}}`, wantError: "sourcePortRange"},
		{name: "SecurityGroup priority out of range", resource: "security-groups", object: `{"spec":{"egressRules":[{"priority":16385}]}}`, wantError: "priority"},
		{name: "Subnet inferred protocol", resource: "subnets", object: `{"spec":{"cidrBlock":"192.0.2.0/24","protocol":""}}`},
		{name: "Subnet ACL pass", resource: "subnets", object: `{"spec":{"acls":[{"direction":"to-lport","priority":100,"match":"ip","action":"pass"}]}}`},
		{name: "Subnet MAC-only protocol", resource: "subnets", object: `{"metadata":{"name":"subnet-a"},"spec":{"protocol":"Mac","mtu":1500}}`},
		{name: "Subnet default MTU", resource: "subnets", object: `{"metadata":{"name":"subnet-a"},"spec":{"mtu":0}}`},
		{name: "Subnet update with unchanged legacy name", resource: "subnets", object: `{"metadata":{"name":"1subnet","finalizers":[]},"spec":{}}`, oldObject: `{"metadata":{"name":"1subnet","finalizers":["kubeovn.io/subnet"]},"spec":{}}`},
		{name: "Subnet MTU out of range", resource: "subnets", object: `{"metadata":{"name":"subnet-a"},"spec":{"mtu":67}}`, wantError: "mtu"},
		{name: "Subnet numeric prefix", resource: "subnets", object: `{"metadata":{"name":"1subnet"},"spec":{}}`, wantError: "metadata.name"},
		{name: "Subnet reserved table ID", resource: "subnets", object: `{"metadata":{"name":"subnet-a"},"spec":{"policyRoutingTableID":254}}`, wantError: "are reserved"},
		{name: "RouterLBRule default target port", resource: "router-lb-rules", object: `{"spec":{"selector":["app:nginx"],"ports":[{"port":80,"targetPort":0}]}}`},
		{name: "RouterLBRule static endpoints need target port", resource: "router-lb-rules", object: `{"spec":{"endpoints":["192.0.2.10"],"ports":[{"port":80}]}}`, wantError: "targetPort"},
		{name: "RouterLBRule omitted port", resource: "router-lb-rules", object: `{"spec":{"ports":[{}]}}`, wantError: "port: Required value"},
		{name: "RouterLBRule port out of range", resource: "router-lb-rules", object: `{"spec":{"ports":[{"port":65536}]}}`, wantError: "port"},
		{name: "BGP four-byte ASN", resource: "bgp-confs", object: `{"spec":{"localASN":4294967295,"peerASN":4200000000}}`},
		{name: "BGP ASN out of range", resource: "bgp-confs", object: `{"spec":{"localASN":4294967296,"peerASN":4200000000}}`, wantError: "localASN"},
		{name: "SwitchLBRule omitted port", resource: "switch-lb-rules", object: `{"spec":{"ports":[{"targetPort":1}]}}`, wantError: "port: Required value"},
		{name: "SwitchLBRule default target port", resource: "switch-lb-rules", object: `{"spec":{"selector":["app:nginx"],"ports":[{"port":80,"targetPort":0}]}}`},
		{name: "SwitchLBRule static endpoints need target port", resource: "switch-lb-rules", object: `{"spec":{"endpoints":["192.0.2.10"],"ports":[{"port":80,"targetPort":0}]}}`, wantError: "targetPort"},
		{name: "SwitchLBRule port bounds", resource: "switch-lb-rules", object: `{"spec":{"ports":[{"port":65535,"targetPort":1}]}}`},
		{name: "SwitchLBRule port out of range", resource: "switch-lb-rules", object: `{"spec":{"ports":[{"port":65536}]}}`, wantError: "port"},
		{name: "SwitchLBRule target port out of range", resource: "switch-lb-rules", object: `{"spec":{"ports":[{"port":1,"targetPort":65536}]}}`, wantError: "targetPort"},
		{name: "VPC DNS inherits template replicas", resource: "vpc-dnses", object: `{"spec":{"replicas":0}}`},
		{name: "VPC DNS replicas out of range", resource: "vpc-dnses", object: `{"spec":{"replicas":4}}`, wantError: "replicas"},
		{name: "VpcNatGateway IPv4 host route", resource: "vpc-nat-gateways", object: `{"spec":{"routes":[{"cidr":"192.0.2.10","nextHopIP":"192.0.2.1"}]}}`},
		{name: "VpcNatGateway IPv6 host route", resource: "vpc-nat-gateways", object: `{"spec":{"routes":[{"cidr":"2001:db8::10","nextHopIP":"2001:db8::1"}]}}`},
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
		{name: "VpcEgressGateway omitted spec", resource: "vpc-egress-gateways", object: `{}`, wantError: "spec: Required value"},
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
		{name: "VPC BFD IPv6 address with embedded IPv4", resource: "vpcs", object: `{"spec":{"bfdPort":{"enabled":true,"ip":"2001:db8::192.0.2.10/128"}}}`},
		{name: "VPC BFD host CIDR", resource: "vpcs", object: `{"spec":{"bfdPort":{"enabled":true,"ip":"169.254.0.1/32"}}}`},
		{name: "VPC BFD dual-stack CIDRs with whitespace", resource: "vpcs", object: `{"spec":{"bfdPort":{"enabled":true,"ip":"192.0.2.10/32, 2001:db8::10/128"}}}`},
		{name: "VPC BFD mixed invalid addresses", resource: "vpcs", object: `{"spec":{"bfdPort":{"enabled":true,"ip":"192.0.2.10/33, 2001:db8::10/128"}}}`, wantError: "bfdPort.ip"},
		{name: "VPC BFD IP set", resource: "vpcs", object: `{"spec":{"bfdPort":{"enabled":true,"ip":"192.0.2.10"}}}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			crd := crds[tt.resource+".kubeovn.io"]
			require.NotNil(t, crd)
			err := validateGeneratedCR(t, crd, tt.object, tt.oldObject)
			if tt.wantError == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.wantError)
			}
		})
	}
}

func validateGeneratedCR(t *testing.T, crd *apiextensions.CustomResourceDefinition, object, oldObject string) error {
	t.Helper()
	openAPI := crd.Spec.Validation.OpenAPIV3Schema
	validator, _, err := validation.NewSchemaValidator(openAPI)
	require.NoError(t, err)
	structural, err := schema.NewStructural(openAPI)
	require.NoError(t, err)

	kind := runtimeschema.GroupVersionKind{Group: crd.Spec.Group, Version: crd.Spec.Versions[0].Name, Kind: crd.Spec.Names.Kind}
	namespaced := crd.Spec.Scope == apiextensions.NamespaceScoped
	strategy := customresource.NewStrategy(runtime.NewScheme(), namespaced, kind, validator, nil, structural, nil, nil, nil)
	obj := decodeGeneratedCRFixture(t, object, kind, namespaced, structural)
	if oldObject == "" {
		return strategy.Validate(t.Context(), obj).ToAggregate()
	}

	old := decodeGeneratedCRFixture(t, oldObject, kind, namespaced, structural)
	obj.SetResourceVersion("1")
	old.SetResourceVersion("1")
	return strategy.ValidateUpdate(t.Context(), obj, old).ToAggregate()
}

func decodeGeneratedCRFixture(t *testing.T, fixture string, kind runtimeschema.GroupVersionKind, namespaced bool, structural *schema.Structural) *unstructured.Unstructured {
	t.Helper()
	var obj unstructured.Unstructured
	require.NoError(t, json.Unmarshal([]byte(fixture), &obj.Object))
	obj.SetGroupVersionKind(kind)
	if obj.GetName() == "" {
		obj.SetName("example")
	}
	if namespaced && obj.GetNamespace() == "" {
		obj.SetNamespace("default")
	}
	defaulting.Default(obj.Object, structural)
	return &obj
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
