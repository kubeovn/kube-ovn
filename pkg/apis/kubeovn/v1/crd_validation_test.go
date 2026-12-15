package v1

import (
	"bufio"
	"bytes"
	"io"
	"os"
	"path/filepath"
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

type crdValidationTest struct {
	name, resource, object, oldObject, wantError string
}

func TestGeneratedCRDValidationRules(t *testing.T) {
	runCRDValidationTests(t, []crdValidationTest{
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
		{name: "IPPool IPv6 range with embedded IPv4", resource: "ippools", object: `{"spec":{"subnet":"subnet-a","ips":["2001:db8::192.0.2.10..2001:db8::c000:20c"]}}`},
		{name: "IPPool mapped IPv4 range", resource: "ippools", object: `{"spec":{"subnet":"subnet-a","ips":["::ffff:192.0.2.10..::ffff:c000:20c"]}}`},
		{name: "IPPool mixed address family range", resource: "ippools", object: `{"spec":{"subnet":"subnet-a","ips":["::ffff:192.0.2.10..2001:db8::1"]}}`, wantError: "spec.ips"},
		{name: "IPPool duplicate IP", resource: "ippools", object: `{"spec":{"subnet":"subnet-a","ips":["192.0.2.10","192.0.2.10"]}}`, wantError: "Duplicate value"},
		{name: "IPPool subnet unchanged", resource: "ippools", object: `{"spec":{"subnet":"subnet-a","ipCount":2}}`, oldObject: `{"spec":{"subnet":"subnet-a","ipCount":1}}`},
		{name: "IPPool subnet changed", resource: "ippools", object: `{"spec":{"subnet":"subnet-b","ipCount":1}}`, oldObject: `{"spec":{"subnet":"subnet-a","ipCount":1}}`, wantError: "This field is immutable"},
		{name: "ProviderNetwork update with unchanged legacy name", resource: "provider-networks", object: `{"metadata":{"name":"int","labels":{"team":"network"}},"spec":{"defaultInterface":"eth1"}}`, oldObject: `{"metadata":{"name":"int"},"spec":{"defaultInterface":"eth1"}}`},
		{name: "ProviderNetwork reserved name", resource: "provider-networks", object: `{"metadata":{"name":"int"},"spec":{"defaultInterface":"eth1"}}`, wantError: "metadata.name"},
		{name: "Subnet inferred protocol", resource: "subnets", object: `{"spec":{"cidrBlock":"192.0.2.0/24","protocol":""}}`},
		{name: "Subnet ACL pass", resource: "subnets", object: `{"spec":{"acls":[{"direction":"to-lport","priority":100,"match":"ip","action":"pass"}]}}`},
		{name: "Subnet MAC-only protocol", resource: "subnets", object: `{"metadata":{"name":"subnet-a"},"spec":{"protocol":"Mac","mtu":1500}}`},
		{name: "Subnet default MTU", resource: "subnets", object: `{"metadata":{"name":"subnet-a"},"spec":{"mtu":0}}`},
		{name: "Subnet update with unchanged legacy name", resource: "subnets", object: `{"metadata":{"name":"1subnet","finalizers":[]},"spec":{}}`, oldObject: `{"metadata":{"name":"1subnet","finalizers":["kubeovn.io/subnet"]},"spec":{}}`},
		{name: "Subnet MTU out of range", resource: "subnets", object: `{"metadata":{"name":"subnet-a"},"spec":{"mtu":67}}`, wantError: "mtu"},
		{name: "Subnet numeric prefix", resource: "subnets", object: `{"metadata":{"name":"1subnet"},"spec":{}}`, wantError: "metadata.name"},
		{name: "Subnet reserved table ID", resource: "subnets", object: `{"metadata":{"name":"subnet-a"},"spec":{"policyRoutingTableID":254}}`, wantError: "are reserved"},
		{name: "Subnet external LB interface", resource: "subnets", object: `{"spec":{"enableExternalLBAddress":true,"vlan":"vlan1","cidrBlock":"192.0.2.0/24","provider":"ovn","externalLBInterface":"mlb0"}}`},
		{name: "Subnet empty external LB interface", resource: "subnets", object: `{"spec":{"externalLBInterface":""}}`},
		{name: "Subnet external LB interface with NAD provider", resource: "subnets", object: `{"spec":{"enableExternalLBAddress":true,"vlan":"vlan1","cidrBlock":"192.0.2.0/24","provider":"nad-net.network-system.ovn","externalLBInterface":"mlb0"}}`},
		{name: "Subnet external LB interface name too long", resource: "subnets", object: `{"spec":{"externalLBInterface":"abcdefghijklmnop"}}`, wantError: "externalLBInterface"},
		{name: "Subnet external LB interface reserved name", resource: "subnets", object: `{"spec":{"externalLBInterface":"br-int"}}`, wantError: "reserved interface"},
		{name: "Subnet external LB interface disabled", resource: "subnets", object: `{"spec":{"vlan":"vlan1","cidrBlock":"192.0.2.0/24","externalLBInterface":"mlb0"}}`, wantError: "requires enableExternalLBAddress"},
		{name: "Subnet external LB interface IPv6", resource: "subnets", object: `{"spec":{"enableExternalLBAddress":true,"vlan":"vlan1","cidrBlock":"2001:db8::/64","externalLBInterface":"mlb0"}}`},
		{name: "Subnet external LB interface dual stack", resource: "subnets", object: `{"spec":{"enableExternalLBAddress":true,"vlan":"vlan1","cidrBlock":"192.0.2.0/24,2001:db8::/64","externalLBInterface":"mlb0"}}`},
		{name: "Subnet external LB interface MAC protocol", resource: "subnets", object: `{"spec":{"enableExternalLBAddress":true,"vlan":"vlan1","cidrBlock":"192.0.2.0/24","protocol":"Mac","externalLBInterface":"mlb0"}}`, wantError: "IPv4, IPv6, or dual-stack underlay"},
		{name: "Subnet external LB interface non-OVN provider", resource: "subnets", object: `{"spec":{"enableExternalLBAddress":true,"vlan":"vlan1","cidrBlock":"192.0.2.0/24","provider":"macvlan","externalLBInterface":"mlb0"}}`, wantError: "requires an OVN provider"},
		{name: "Subnet external LB interface routed", resource: "subnets", object: `{"spec":{"enableExternalLBAddress":true,"vlan":"vlan1","cidrBlock":"192.0.2.0/24","routed":true,"externalLBInterface":"mlb0"}}`, wantError: "incompatible with routed mode"},
		{name: "Subnet external LB interface with load balancing disabled", resource: "subnets", object: `{"spec":{"enableExternalLBAddress":true,"vlan":"vlan1","cidrBlock":"192.0.2.0/24","enableLb":false,"externalLBInterface":"mlb0"}}`, wantError: "disabled enableLb"},
		{name: "RouterLBRule default target port", resource: "router-lb-rules", object: `{"spec":{"selector":["app:nginx"],"ports":[{"port":80,"targetPort":0}]}}`},
		{name: "RouterLBRule static endpoints need target port", resource: "router-lb-rules", object: `{"spec":{"endpoints":["192.0.2.10"],"ports":[{"port":80}]}}`, wantError: "targetPort"},
		{name: "RouterLBRule omitted port", resource: "router-lb-rules", object: `{"spec":{"ports":[{}]}}`, wantError: "port: Required value"},
		{name: "RouterLBRule port out of range", resource: "router-lb-rules", object: `{"spec":{"ports":[{"port":65536}]}}`, wantError: "port"},
		{name: "RouterLBRule rejects invalid protocol", resource: "router-lb-rules", object: `{"spec":{"ports":[{"port":80,"protocol":"invalid"}]}}`, wantError: "protocol"},
		{name: "BGP four-byte ASN", resource: "bgp-confs", object: `{"spec":{"localASN":4294967295,"peerASN":4200000000}}`},
		{name: "BGP ASN out of range", resource: "bgp-confs", object: `{"spec":{"localASN":4294967296,"peerASN":4200000000}}`, wantError: "localASN"},
		{name: "SwitchLBRule omitted port", resource: "switch-lb-rules", object: `{"spec":{"ports":[{"targetPort":1}]}}`, wantError: "port: Required value"},
		{name: "SwitchLBRule default target port", resource: "switch-lb-rules", object: `{"spec":{"selector":["app:nginx"],"ports":[{"port":80,"targetPort":0}]}}`},
		{name: "SwitchLBRule static endpoints need target port", resource: "switch-lb-rules", object: `{"spec":{"endpoints":["192.0.2.10"],"ports":[{"port":80,"targetPort":0}]}}`, wantError: "targetPort"},
		{name: "SwitchLBRule port bounds", resource: "switch-lb-rules", object: `{"spec":{"ports":[{"port":65535,"targetPort":1}]}}`},
		{name: "SwitchLBRule port out of range", resource: "switch-lb-rules", object: `{"spec":{"ports":[{"port":65536}]}}`, wantError: "port"},
		{name: "SwitchLBRule target port out of range", resource: "switch-lb-rules", object: `{"spec":{"ports":[{"port":1,"targetPort":65536}]}}`, wantError: "targetPort"},
		{name: "SwitchLBRule rejects invalid protocol", resource: "switch-lb-rules", object: `{"spec":{"ports":[{"port":80,"protocol":"invalid"}]}}`, wantError: "protocol"},
		{name: "SwitchLBRule allows explicit empty and SCTP protocols", resource: "switch-lb-rules", object: `{"spec":{"ports":[{"port":80,"protocol":""},{"port":5001,"protocol":"SCTP"}]}}`},
		{name: "VPC DNS inherits template replicas", resource: "vpc-dnses", object: `{"spec":{"replicas":0}}`},
		{name: "VPC DNS replicas out of range", resource: "vpc-dnses", object: `{"spec":{"replicas":4}}`, wantError: "replicas"},
		{name: "VpcNatGateway IPv4 host route", resource: "vpc-nat-gateways", object: `{"spec":{"routes":[{"cidr":"192.0.2.10","nextHopIP":"192.0.2.1"}]}}`},
		{name: "VpcNatGateway IPv6 host route", resource: "vpc-nat-gateways", object: `{"spec":{"routes":[{"cidr":"2001:db8::10","nextHopIP":"2001:db8::1"}]}}`},
		{name: "VpcNatGateway invalid route CIDR", resource: "vpc-nat-gateways", object: `{"spec":{"routes":[{"cidr":"invalid","nextHopIP":"192.0.2.1"}]}}`, wantError: "cidr"},
		{name: "VpcNatGateway affinity weight out of range", resource: "vpc-nat-gateways", object: `{"spec":{"affinity":{"nodeAffinity":{"preferredDuringSchedulingIgnoredDuringExecution":[{"weight":101,"preference":{}}]}}}}`, wantError: "weight"},
		{name: "VpcNatGateway default toleration semantics", resource: "vpc-nat-gateways", object: `{"spec":{"tolerations":[{"key":"example","operator":"","effect":""}]}}`},
		{name: "VpcNatGateway active backup requires HA replicas", resource: "vpc-nat-gateways", object: `{"spec":{"haMode":"ActiveBackup"}}`, wantError: "ActiveBackup requires replicas greater than 1"},
		{name: "VpcNatGateway conntrack sync requires HA replicas", resource: "vpc-nat-gateways", object: `{"spec":{"replicas":1,"conntrackSync":{"enabled":true}}}`, wantError: "Conntrack synchronization requires replicas greater than 1"},
		{name: "VpcNatGateway active backup rejects BGP graceful restart", resource: "vpc-nat-gateways", object: `{"spec":{"replicas":2,"haMode":"ActiveBackup","bgpSpeaker":{"enabled":true,"enableGracefulRestart":true}}}`, wantError: "ActiveBackup cannot be used with BGP graceful restart"},
		{name: "VpcNatGateway active backup rejects graceful restart flag", resource: "vpc-nat-gateways", object: `{"spec":{"replicas":2,"haMode":"ActiveBackup","bgpSpeaker":{"enabled":true,"extraArgs":["--graceful-restart=false","--graceful-restart"]}}}`, wantError: "ActiveBackup cannot be used with --graceful-restart"},
		{name: "VpcNatGateway active backup respects last graceful restart flag", resource: "vpc-nat-gateways", object: `{"spec":{"replicas":2,"haMode":"ActiveBackup","bgpSpeaker":{"enabled":true,"extraArgs":["--graceful-restart","--graceful-restart=False"]}}}`},
		{name: "VpcNatGateway active backup with conntrack sync", resource: "vpc-nat-gateways", object: `{"spec":{"replicas":2,"haMode":"ActiveBackup","conntrackSync":{"enabled":true},"bgpSpeaker":{"enabled":true}}}`},
		{name: "VpcNatGateway active backup ignores disabled BGP graceful restart", resource: "vpc-nat-gateways", object: `{"spec":{"replicas":2,"haMode":"ActiveBackup","bgpSpeaker":{"enabled":false,"enableGracefulRestart":true}}}`},
		{name: "VpcNatGateway default mode allows BGP graceful restart", resource: "vpc-nat-gateways", object: `{"spec":{"bgpSpeaker":{"enabled":true,"enableGracefulRestart":true}}}`},
		{name: "VpcEgressGateway matchFields unsupported operator", resource: "vpc-egress-gateways", object: `{"spec":{"replicas":1,"externalSubnet":"external","policies":[{"subnets":["source"]}],"nodeSelector":[{"matchFields":[{"key":"metadata.name","operator":"Exists","values":["node-1"]}]}]}}`, wantError: "operator"},
		{name: "VpcEgressGateway matchFields unsupported field", resource: "vpc-egress-gateways", object: `{"spec":{"replicas":1,"externalSubnet":"external","policies":[{"subnets":["source"]}],"nodeSelector":[{"matchFields":[{"key":"metadata.namespace","operator":"In","values":["node-1"]}]}]}}`, wantError: "metadata.name"},
		{name: "VpcEgressGateway matchFields requires one value", resource: "vpc-egress-gateways", object: `{"spec":{"replicas":1,"externalSubnet":"external","policies":[{"subnets":["source"]}],"nodeSelector":[{"matchFields":[{"key":"metadata.name","operator":"In","values":["node-1","node-2"]}]}]}}`, wantError: "values"},
		{name: "VpcEgressGateway matchFields invalid node name", resource: "vpc-egress-gateways", object: `{"spec":{"replicas":1,"externalSubnet":"external","policies":[{"subnets":["source"]}],"nodeSelector":[{"matchFields":[{"key":"metadata.name","operator":"In","values":["Not a hostname"]}]}]}}`, wantError: "values"},
		{name: "VpcEgressGateway valid matchFields", resource: "vpc-egress-gateways", object: `{"spec":{"replicas":1,"externalSubnet":"external","policies":[{"subnets":["source"]}],"nodeSelector":[{"matchFields":[{"key":"metadata.name","operator":"In","values":["node-1"]}]}]}}`},
		{name: "VpcEgressGateway invalid node selector operator", resource: "vpc-egress-gateways", object: `{"spec":{"replicas":1,"externalSubnet":"external","policies":[{"subnets":["source"]}],"nodeSelector":[{"matchExpressions":[{"key":"node","operator":"Invalid"}]}]}}`, wantError: "operator"},
		{name: "VpcEgressGateway In selector requires values", resource: "vpc-egress-gateways", object: `{"spec":{"replicas":1,"externalSubnet":"external","policies":[{"subnets":["source"]}],"nodeSelector":[{"matchExpressions":[{"key":"node","operator":"In","values":[]}]}]}}`, wantError: "values"},
		{name: "VpcEgressGateway Gt selector requires one value", resource: "vpc-egress-gateways", object: `{"spec":{"replicas":1,"externalSubnet":"external","policies":[{"subnets":["source"]}],"nodeSelector":[{"matchExpressions":[{"key":"capacity","operator":"Gt","values":["2","3"]}]}]}}`, wantError: "values"},
		{name: "VpcEgressGateway Gt selector requires a numeric value", resource: "vpc-egress-gateways", object: `{"spec":{"replicas":1,"externalSubnet":"external","policies":[{"subnets":["source"]}],"nodeSelector":[{"matchExpressions":[{"key":"capacity","operator":"Gt","values":["abc"]}]}]}}`, wantError: "values"},
		{name: "VpcEgressGateway Exists selector without values", resource: "vpc-egress-gateways", object: `{"spec":{"replicas":1,"externalSubnet":"external","policies":[{"subnets":["source"]}],"nodeSelector":[{"matchExpressions":[{"key":"node","operator":"Exists"}]}]}}`},
		{name: "VpcEgressGateway invalid IP block", resource: "vpc-egress-gateways", object: `{"spec":{"replicas":1,"externalSubnet":"external","policies":[{"ipBlocks":["invalid"]}]}}`, wantError: "ipBlocks"},
		{name: "VpcEgressGateway omitted spec", resource: "vpc-egress-gateways", object: `{}`, wantError: "spec: Required value"},
		{name: "VpcEgressGateway valid policy", resource: "vpc-egress-gateways", object: `{"spec":{"replicas":1,"externalSubnet":"external","policies":[{"ipBlocks":[],"subnets":["source"]}]}}`},
		{name: "VpcEgressGateway empty policy", resource: "vpc-egress-gateways", object: `{"spec":{"replicas":1,"externalSubnet":"external","policies":[{"ipBlocks":[],"subnets":[]}]}}`, wantError: "Each policy MUST have at least one"},
		{name: "VpcEgressGateway empty namespace selector", resource: "vpc-egress-gateways", object: `{"spec":{"replicas":1,"externalSubnet":"external","selectors":[{"namespaceSelector":{"matchLabels":{}}}]}}`, wantError: "Each namespace selector MUST have at least one"},
		{name: "VpcEgressGateway empty pod selector", resource: "vpc-egress-gateways", object: `{"spec":{"replicas":1,"externalSubnet":"external","selectors":[{"podSelector":{"matchExpressions":[]}}]}}`, wantError: "Each pod selector MUST have at least one"},
		{name: "VpcEgressGateway valid selector", resource: "vpc-egress-gateways", object: `{"spec":{"replicas":1,"externalSubnet":"external","selectors":[{"podSelector":{"matchLabels":{"app":"example"},"matchExpressions":[]}}]}}`},
		{name: "VpcEgressGateway dual-stack address orderings", resource: "vpc-egress-gateways", object: `{"spec":{"replicas":2,"externalSubnet":"external","policies":[{"subnets":["source"]}],"internalIPs":["192.0.2.10,2001:db8::10","2001:db8::11,192.0.2.11"],"externalIPs":["198.51.100.10,2001:db8:1::10","2001:db8:1::11,198.51.100.11"]}}`},
		{name: "VpcEgressGateway dual-stack IPs with embedded IPv4", resource: "vpc-egress-gateways", object: `{"spec":{"replicas":1,"externalSubnet":"external","policies":[{"subnets":["source"]}],"internalIPs":["192.0.2.10,2001:db8::192.0.2.10"],"externalIPs":["2001:db8:1::198.51.100.10,198.51.100.10"]}}`},
		{name: "VpcEgressGateway single IPv6 IP with embedded IPv4", resource: "vpc-egress-gateways", object: `{"spec":{"replicas":1,"externalSubnet":"external","policies":[{"subnets":["source"]}],"externalIPs":["2001:db8::192.0.2.10"]}}`},
		{name: "VpcEgressGateway IPv4-mapped address counts as IPv4", resource: "vpc-egress-gateways", object: `{"spec":{"replicas":1,"externalSubnet":"external","policies":[{"subnets":["source"]}],"externalIPs":["2001:db8::10,::ffff:192.0.2.10"]}}`},
		{name: "VpcEgressGateway rejects a pair of IPv4 addresses", resource: "vpc-egress-gateways", object: `{"spec":{"replicas":1,"externalSubnet":"external","policies":[{"subnets":["source"]}],"internalIPs":["192.0.2.10,::ffff:192.0.2.11"]}}`, wantError: "internalIPs"},
		{name: "VpcEgressGateway rejects a pair of mapped IPv4 addresses", resource: "vpc-egress-gateways", object: `{"spec":{"replicas":1,"externalSubnet":"external","policies":[{"subnets":["source"]}],"externalIPs":["0:0::0:ffff:c000:20a,0:0:0:0:0:FFFF:192.0.2.11"]}}`, wantError: "externalIPs"},
		{name: "VPC BFD IPv4 first", resource: "vpcs", object: `{"spec":{"bfdPort":{"enabled":true,"ip":"192.0.2.10,2001:db8::10"}}}`},
		{name: "VPC BFD IPv6 first", resource: "vpcs", object: `{"spec":{"bfdPort":{"enabled":true,"ip":"2001:db8::10,192.0.2.10"}}}`},
		{name: "VPC BFD disabled", resource: "vpcs", object: `{"spec":{"bfdPort":{"enabled":false}}}`},
		{name: "VPC BFD IP omitted", resource: "vpcs", object: `{"spec":{"bfdPort":{"enabled":true}}}`, wantError: "Port IP must be set"},
		{name: "VPC BFD IPv6 address with embedded IPv4", resource: "vpcs", object: `{"spec":{"bfdPort":{"enabled":true,"ip":"2001:db8::192.0.2.10/128"}}}`},
		{name: "VPC BFD host CIDR", resource: "vpcs", object: `{"spec":{"bfdPort":{"enabled":true,"ip":"169.254.0.1/32"}}}`},
		{name: "VPC BFD single CIDR with padded prefix", resource: "vpcs", object: `{"spec":{"bfdPort":{"enabled":true,"ip":"192.0.2.10/032"}}}`},
		{name: "VPC BFD dual-stack CIDRs with whitespace", resource: "vpcs", object: `{"spec":{"bfdPort":{"enabled":true,"ip":"192.0.2.10/32, 2001:db8::10/128"}}}`},
		{name: "VPC BFD dual-stack CIDRs with embedded IPv4", resource: "vpcs", object: `{"spec":{"bfdPort":{"enabled":true,"ip":"192.0.2.10/32, 2001:db8::192.0.2.10/128"}}}`},
		{name: "VPC BFD rejects invalid IPv6 compression with embedded IPv4", resource: "vpcs", object: `{"spec":{"bfdPort":{"enabled":true,"ip":"192.0.2.10/32,2001:db8::1::192.0.2.10/128"}}}`, wantError: "bfdPort.ip"},
		{name: "VPC BFD mixed invalid addresses", resource: "vpcs", object: `{"spec":{"bfdPort":{"enabled":true,"ip":"192.0.2.10/33, 2001:db8::10/128"}}}`, wantError: "bfdPort.ip"},
		{name: "VPC BFD IP set", resource: "vpcs", object: `{"spec":{"bfdPort":{"enabled":true,"ip":"192.0.2.10"}}}`},
	})
}

func TestGeneratedVpcEgressGatewayConntrackValidation(t *testing.T) {
	const resource = "vpc-egress-gateways"
	const gateway = `{"spec":{"externalSubnet":"external","replicas":2,"bgpConf":"router"`
	const sharedPolicy = `,"externalVIPs":["192.0.2.20"],"policies":[{"subnets":["source"],"snat":true}]`
	const enabled = `,"conntrackSync":{"enabled":true}`
	const end = `}}`

	runCRDValidationTests(t, []crdValidationTest{
		{name: "default group and port", resource: resource, object: gateway + sharedPolicy + enabled + end},
		{name: "explicit empty group uses default", resource: resource, object: gateway + sharedPolicy + `,"conntrackSync":{"enabled":true,"multicastGroup":""}` + end},
		{name: "usable multicast group and upper port bound", resource: resource, object: gateway + sharedPolicy + `,"conntrackSync":{"enabled":true,"multicastGroup":"224.0.1.255","port":65535}` + end},
		{name: "reject link-local multicast", resource: resource, object: gateway + sharedPolicy + `,"conntrackSync":{"enabled":true,"multicastGroup":"224.0.0.10"}` + end, wantError: "multicastGroup"},
		{name: "allow transient IPv6 multicast", resource: resource, object: gateway + sharedPolicy + `,"conntrackSync":{"enabled":true,"multicastGroup":"FF15:0000::1234"}` + end},
		{name: "reject link-local IPv6 multicast", resource: resource, object: gateway + sharedPolicy + `,"conntrackSync":{"enabled":true,"multicastGroup":"ff12::42"}` + end, wantError: "multicastGroup"},
		{name: "reject reserved IPv6 multicast", resource: resource, object: gateway + sharedPolicy + `,"conntrackSync":{"enabled":true,"multicastGroup":"ff02::1"}` + end, wantError: "multicastGroup"},
		{name: "reject malformed IPv6 multicast", resource: resource, object: gateway + sharedPolicy + `,"conntrackSync":{"enabled":true,"multicastGroup":"ff15::1::2"}` + end, wantError: "multicastGroup"},
		{name: "reject unicast group", resource: resource, object: gateway + sharedPolicy + `,"conntrackSync":{"enabled":true,"multicastGroup":"192.0.2.1"}` + end, wantError: "multicastGroup"},
		{name: "reject invalid multicast octet", resource: resource, object: gateway + sharedPolicy + `,"conntrackSync":{"enabled":true,"multicastGroup":"239.0.0.256"}` + end, wantError: "multicastGroup"},
		{name: "reject noncanonical multicast octet", resource: resource, object: gateway + sharedPolicy + `,"conntrackSync":{"enabled":true,"multicastGroup":"239.0.0.01"}` + end, wantError: "multicastGroup"},
		{name: "reject zero port", resource: resource, object: gateway + sharedPolicy + `,"conntrackSync":{"enabled":true,"port":0}` + end, wantError: "conntrackSync.port"},
		{name: "reject port above 65535", resource: resource, object: gateway + sharedPolicy + `,"conntrackSync":{"enabled":true,"port":65536}` + end, wantError: "conntrackSync.port"},
		{name: "reject non-SNAT with synchronization", resource: resource, object: gateway + `,"externalVIPs":["192.0.2.20"],"policies":[{"subnets":["source"]},{"subnets":["other"],"snat":true}]` + enabled + end, wantError: "conntrackSync requires SNAT policies"},
		{name: "reject missing VIP with synchronization", resource: resource, object: gateway + `,"policies":[{"subnets":["source"],"snat":true}]` + enabled + end, wantError: "conntrackSync requires one explicit external VIP"},
		{name: "reject external VIP without synchronization", resource: resource, object: gateway + `,"externalVIPs":["192.0.2.20"],"policies":[{"subnets":["source"],"snat":true}]` + end, wantError: "externalVIPs requires conntrackSync"},
		{name: "reject selectors with synchronization", resource: resource, object: gateway + `,"selectors":[{"podSelector":{"matchLabels":{"app":"example"}}}]` + enabled + end, wantError: "conntrackSync does not support selectors"},
		{name: "allow EVPN with synchronization", resource: resource, object: gateway + sharedPolicy + `,"evpnConf":"evpn"` + enabled + end},
		{name: "reject missing BGP", resource: resource, object: `{"spec":{"externalSubnet":"external","replicas":2` + sharedPolicy + enabled + end, wantError: "conntrackSync requires BGP"},
		{name: "reject one replica with synchronization", resource: resource, object: `{"spec":{"externalSubnet":"external","replicas":1,"bgpConf":"router"` + sharedPolicy + enabled + end, wantError: "conntrackSync requires at least two replicas"},
		{name: "reject default route with synchronization", resource: resource, object: gateway + `,"externalVIPs":["192.0.2.20"],"policies":[{"ipBlocks":["::/0"],"snat":true}]` + enabled + end, wantError: "spec.policies"},
		{name: "allow host addresses and CIDRs with synchronization", resource: resource, object: gateway + `,"externalVIPs":["192.0.2.20","2001:db8::20"],"policies":[{"ipBlocks":["192.0.2.10","2001:db8::/64"],"snat":true}]` + enabled + end},
		{name: "allow default route and SNAT with omitted switch", resource: resource, object: gateway + `,"policies":[{"ipBlocks":["0.0.0.0/0"],"snat":true}],"conntrackSync":{}` + end},
		{name: "allow legacy default route with no sync config", resource: resource, object: gateway + `,"policies":[{"ipBlocks":["0.0.0.0/0"]}]` + end},
	})
}

func TestGeneratedQoSPolicyValidation(t *testing.T) {
	runCRDValidationTests(t, []crdValidationTest{
		{name: "decimal rates", resource: "qos-policies", object: `{"spec":{"bindingType":"EIP","bandwidthLimitRules":[{"name":"rule","rateMax":"0.5","burstMax":"0.05","direction":"ingress"}]}}`},
		{name: "invalid binding type", resource: "qos-policies", object: `{"spec":{"bindingType":"invalid"}}`, wantError: "bindingType"},
		{name: "invalid burst", resource: "qos-policies", object: `{"spec":{"bindingType":"EIP","bandwidthLimitRules":[{"name":"rule","rateMax":"1","burstMax":"10Mb","direction":"ingress"}]}}`, wantError: "burstMax"},
		{name: "non-positive rate", resource: "qos-policies", object: `{"spec":{"bindingType":"EIP","bandwidthLimitRules":[{"name":"rule","rateMax":"000.00","burstMax":"1","direction":"ingress"}]}}`, wantError: "rateMax"},
		{name: "missing burst", resource: "qos-policies", object: `{"spec":{"bindingType":"EIP","bandwidthLimitRules":[{"name":"rule","rateMax":"1","direction":"ingress"}]}}`, wantError: "burstMax: Required value"},
		{name: "missing direction", resource: "qos-policies", object: `{"spec":{"bindingType":"EIP","bandwidthLimitRules":[{"name":"rule","rateMax":"1","burstMax":"1"}]}}`, wantError: "direction: Required value"},
		{name: "negative priority", resource: "qos-policies", object: `{"spec":{"bindingType":"NATGW","bandwidthLimitRules":[{"name":"rule","rateMax":"1","burstMax":"1","direction":"ingress","priority":-1}]}}`, wantError: "priority"},
		{name: "duplicate name", resource: "qos-policies", object: `{"spec":{"bindingType":"EIP","bandwidthLimitRules":[{"name":"rule","rateMax":"1","burstMax":"1","direction":"ingress"},{"name":"rule","rateMax":"2","burstMax":"1","direction":"egress"}]}}`, wantError: "Duplicate value"},
	})
}

func TestGeneratedSecurityGroupValidation(t *testing.T) {
	runCRDValidationTests(t, []crdValidationTest{
		{name: "port bounds", resource: "security-groups", object: `{"spec":{"ingressRules":[{"ipVersion":"ipv4","remoteType":"address","priority":1,"portRangeMin":1,"portRangeMax":65535}]}}`},
		{name: "invalid IP version", resource: "security-groups", object: `{"spec":{"egressRules":[{"ipVersion":"IPv6","remoteType":"address","priority":1}]}}`, wantError: "ipVersion"},
		{name: "omitted remote type", resource: "security-groups", object: `{"spec":{"ingressRules":[{"ipVersion":"ipv4","priority":1}]}}`, wantError: "remoteType: Required value"},
		{name: "next ACL tier available", resource: "security-groups", object: `{"spec":{"tier":0,"ingressRules":[{"ipVersion":"ipv4","remoteType":"address","priority":1,"policy":"pass"}]}}`},
		{name: "no next ACL tier", resource: "security-groups", object: `{"spec":{"tier":1,"egressRules":[{"ipVersion":"ipv4","remoteType":"address","priority":1,"policy":"pass"}]}}`, wantError: "Policy pass requires a subsequent tier"},
		{name: "priority omitted", resource: "security-groups", object: `{"spec":{"egressRules":[{"ipVersion":"ipv4","remoteType":"address","protocol":"icmp"}]}}`, wantError: "priority"},
		{name: "TCP port range omitted", resource: "security-groups", object: `{"spec":{"ingressRules":[{"ipVersion":"ipv4","remoteType":"address","priority":1,"protocol":"tcp"}]}}`, wantError: "portRange"},
		{name: "UDP port range inverted", resource: "security-groups", object: `{"spec":{"egressRules":[{"ipVersion":"ipv4","remoteType":"address","priority":1,"protocol":"udp","portRangeMin":100,"portRangeMax":90}]}}`, wantError: "portRange"},
		{name: "TCP source range omitted with local IP", resource: "security-groups", object: `{"spec":{"ingressRules":[{"ipVersion":"ipv4","remoteType":"address","priority":1,"protocol":"tcp","portRangeMin":80,"portRangeMax":80,"localAddress":"192.0.2.10"}]}}`, wantError: "sourcePortRange"},
		{name: "TCP ports with no local IP", resource: "security-groups", object: `{"spec":{"ingressRules":[{"ipVersion":"ipv4","remoteType":"address","priority":1,"protocol":"tcp","portRangeMin":80,"portRangeMax":80}]}}`},
		{name: "ICMP with unused zero ports", resource: "security-groups", object: `{"spec":{"ingressRules":[{"ipVersion":"ipv4","remoteType":"address","priority":1,"protocol":"icmp","portRangeMin":0,"portRangeMax":0,"sourcePortRangeMin":0,"sourcePortRangeMax":0}]}}`},
		{name: "TCP rejects zero port", resource: "security-groups", object: `{"spec":{"ingressRules":[{"ipVersion":"ipv4","remoteType":"address","priority":1,"protocol":"tcp","portRangeMin":0,"portRangeMax":80}]}}`, wantError: "portRange"},
		{name: "TCP rejects zero source port", resource: "security-groups", object: `{"spec":{"ingressRules":[{"ipVersion":"ipv4","remoteType":"address","priority":1,"protocol":"tcp","localAddress":"192.0.2.10","portRangeMin":80,"portRangeMax":80,"sourcePortRangeMin":0,"sourcePortRangeMax":80}]}}`, wantError: "sourcePortRange"},
		{name: "priority out of range", resource: "security-groups", object: `{"spec":{"egressRules":[{"ipVersion":"ipv4","remoteType":"address","priority":16385}]}}`, wantError: "priority"},
	})
}

func runCRDValidationTests(t *testing.T, tests []crdValidationTest) {
	t.Helper()
	crds := loadGeneratedCRDs(t)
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

	files, err := filepath.Glob("../../../../charts/kube-ovn-v2/crds/*.yaml")
	require.NoError(t, err)
	require.NotEmpty(t, files)

	crds := make(map[string]*apiextensions.CustomResourceDefinition, len(files))
	for _, file := range files {
		data, err := os.ReadFile(file)
		require.NoError(t, err)
		reader := utilyaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(data)))
		document, err := reader.Read()
		require.NoError(t, err, "%s", file)
		_, err = reader.Read()
		require.ErrorIs(t, err, io.EOF, "expected exactly one CRD in %s", file)

		var crd apiextensionsv1.CustomResourceDefinition
		require.NoError(t, yaml.UnmarshalStrict(document, &crd), "%s", file)
		require.NotEmpty(t, crd.Name)
		require.NotContains(t, crds, crd.Name, "duplicate CRD")
		apiextensionsv1.SetDefaults_CustomResourceDefinition(&crd)
		var internal apiextensions.CustomResourceDefinition
		require.NoError(t, apiextensionsv1.Convert_v1_CustomResourceDefinition_To_apiextensions_CustomResourceDefinition(&crd, &internal, nil))
		crds[crd.Name] = &internal
	}
	return crds
}
