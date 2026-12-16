package daemon

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func TestGatewayIptablesRulesForNonPrimaryCNI(t *testing.T) {
	rules := getGatewayIptablesRules(kubeovnv1.ProtocolIPv4, gatewayNetfilterCapabilities{})

	require.Contains(t, joinedIptablesRules(rules), "-m set --match-set ovn40subnets-nat src -m set ! --match-set ovn40subnets dst -j OVN-MASQUERADE")
	require.Contains(t, joinedIptablesRules(rules), "-m set --match-set ovn40subnets-nat-policy src")
	require.Contains(t, joinedIptablesRules(rules), "0x90001/0x90001")
	for _, rule := range rules {
		value := strings.Join(rule.Rule, " ")
		require.NotContains(t, value, "ovn40services")
		require.NotContains(t, value, "0x4000/0x4000")
		require.NotContains(t, value, "0x80000/0x80000")
		require.False(t, isKubeOVNHostPolicyIptablesRule(rule), "unexpected host policy rule: %s", value)
	}
}

func TestGatewayIptablesRulesForPrimaryCNIRetainExistingBehavior(t *testing.T) {
	capabilities := gatewayNetfilterCapabilities{services: true, hostPolicy: true}
	rules := getGatewayIptablesRules(kubeovnv1.ProtocolIPv4, capabilities)

	require.Equal(t, getBaseIptablesRules(kubeovnv1.ProtocolIPv4), rules)
	require.Contains(t, joinedIptablesRules(rules), "ovn40services")
	require.Contains(t, joinedIptablesRules(rules), "-j ACCEPT")
}

func TestShouldCleanupUnmanagedIptablesRule(t *testing.T) {
	rules := append(getKubeOVNBaseIptablesRulesForCleanup(kubeovnv1.ProtocolIPv4), getObsoleteIptablesRules(kubeovnv1.ProtocolIPv4)...)
	manageAll := gatewayNetfilterCapabilities{services: true, hostPolicy: true}
	manageNeither := gatewayNetfilterCapabilities{}
	managePolicy := gatewayNetfilterCapabilities{hostPolicy: true}

	for _, rule := range rules {
		require.False(t, shouldCleanupUnmanagedIptablesRule(rule, manageAll))
	}
	require.True(t, shouldCleanupUnmanagedIptablesRule(util.IPTableRule{
		Table: "filter",
		Chain: "INPUT",
		Rule:  strings.Fields("-m set --match-set ovn40subnets src -j ACCEPT"),
	}, manageNeither))
	require.True(t, shouldCleanupUnmanagedIptablesRule(util.IPTableRule{
		Table: "filter",
		Chain: "FORWARD",
		Rule:  strings.Fields("-m set --match-set ovn40services src -j ACCEPT"),
	}, manageNeither))
	require.False(t, shouldCleanupUnmanagedIptablesRule(util.IPTableRule{
		Table: "filter",
		Chain: "INPUT",
		Rule:  strings.Fields("-m set --match-set ovn40subnets src -j ACCEPT"),
	}, managePolicy))
	require.True(t, shouldCleanupUnmanagedIptablesRule(util.IPTableRule{
		Table: "filter",
		Chain: "FORWARD",
		Rule:  strings.Fields("-m set --match-set ovn40services src -j ACCEPT"),
	}, managePolicy))
	require.False(t, shouldCleanupUnmanagedIptablesRule(util.IPTableRule{
		Table: "filter",
		Chain: "FORWARD",
		Rule:  strings.Fields("-m set --match-set ovn40subnets src -j ACCEPT"),
	}, managePolicy))
	require.True(t, shouldCleanupUnmanagedIptablesRule(util.IPTableRule{
		Table: NAT,
		Chain: Postrouting,
		Rule:  strings.Fields("-m mark --mark 0x40000/0x40000 -j MASQUERADE"),
	}, manageNeither))
}

func joinedIptablesRules(rules []util.IPTableRule) string {
	values := make([]string, 0, len(rules))
	for _, rule := range rules {
		values = append(values, rule.Table+"/"+rule.Chain+": "+strings.Join(rule.Rule, " "))
	}
	return strings.Join(values, "\n")
}
