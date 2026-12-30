package framework

import (
	"context"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"time"

	apiv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

// DefaultLBRuleHealthCheck returns the health check options OVN uses when a rule sets no healthCheck
func DefaultLBRuleHealthCheck() apiv1.LBRuleHealthCheck {
	return apiv1.LBRuleHealthCheck{
		Interval:     util.DefaultLBHealthCheckInterval,
		Timeout:      util.DefaultLBHealthCheckTimeout,
		SuccessCount: util.DefaultLBHealthCheckSuccessCount,
		FailureCount: util.DefaultLBHealthCheckFailureCount,
	}
}

// LBRuleHealthCheckOptions returns the OVN Load_Balancer_Health_Check options expected for a rule health check
func LBRuleHealthCheckOptions(hc apiv1.LBRuleHealthCheck) map[string]string {
	return map[string]string{
		"interval":      strconv.Itoa(int(hc.Interval)),
		"timeout":       strconv.Itoa(int(hc.Timeout)),
		"success_count": strconv.Itoa(int(hc.SuccessCount)),
		"failure_count": strconv.Itoa(int(hc.FailureCount)),
	}
}

// LoadBalancerHealthCheck is an OVN NB Load_Balancer_Health_Check row
type LoadBalancerHealthCheck struct {
	UUID    string
	Options map[string]string
}

// GetLoadBalancerHealthCheck returns the OVN NB Load_Balancer_Health_Check row of a VIP endpoint, or nil if none exists
func GetLoadBalancerHealthCheck(vipEndpoint string) (*LoadBalancerHealthCheck, error) {
	return getLoadBalancerHealthCheck(NBExec, vipEndpoint)
}

func getLoadBalancerHealthCheck(nbExec func(cmd ...string) ([]byte, []byte, error), vipEndpoint string) (*LoadBalancerHealthCheck, error) {
	selector := fmt.Sprintf(`'vip="%s"'`, vipEndpoint)
	output, _, err := nbExec("ovn-nbctl", "--format=csv", "--data=bare", "--no-heading", "--columns=_uuid", "find", "Load_Balancer_Health_Check", selector)
	if err != nil {
		return nil, err
	}
	uuid, err := parseLoadBalancerHealthCheckUUID(vipEndpoint, string(output))
	if err != nil || uuid == "" {
		return nil, err
	}

	output, _, err = nbExec("ovn-nbctl", "--format=csv", "--data=bare", "--no-heading", "--columns=options", "list", "Load_Balancer_Health_Check", uuid)
	if err != nil {
		return nil, err
	}
	return &LoadBalancerHealthCheck{UUID: uuid, Options: parseOVSDBOptions(string(output))}, nil
}

// parseLoadBalancerHealthCheckUUID returns the only UUID in the ovn-nbctl output, or "" if there is none
func parseLoadBalancerHealthCheckUUID(vipEndpoint, output string) (string, error) {
	uuids := strings.Fields(output)
	switch len(uuids) {
	case 0:
		return "", nil
	case 1:
		return uuids[0], nil
	default:
		return "", fmt.Errorf("found %d health checks with vip %s", len(uuids), vipEndpoint)
	}
}

// parseOVSDBOptions parses the key=value pairs of an ovn-nbctl map column
func parseOVSDBOptions(output string) map[string]string {
	options := make(map[string]string)
	for pair := range strings.FieldsSeq(strings.Trim(strings.TrimSpace(output), `"`)) {
		if key, value, ok := strings.Cut(pair, "="); ok {
			options[key] = value
		}
	}
	return options
}

// WaitForLoadBalancerHealthCheckOptions waits until the health check of a VIP endpoint has the expected options
// and returns the health check row
func WaitForLoadBalancerHealthCheckOptions(vipEndpoint string, options map[string]string) *LoadBalancerHealthCheck {
	var hc *LoadBalancerHealthCheck
	WaitUntil(2*time.Second, 2*time.Minute, func(_ context.Context) (bool, error) {
		var matched bool
		hc, matched = loadBalancerHealthCheckHasOptions(GetLoadBalancerHealthCheck, vipEndpoint, options)
		return matched, nil
	}, fmt.Sprintf("health check of vip %s has options %v", vipEndpoint, options))
	return hc
}

// loadBalancerHealthCheckHasOptions reports whether the health check of a VIP endpoint has the expected options.
// A lookup failure is logged and reported as not matched so that the caller can retry.
func loadBalancerHealthCheckHasOptions(get func(vipEndpoint string) (*LoadBalancerHealthCheck, error), vipEndpoint string, options map[string]string) (*LoadBalancerHealthCheck, bool) {
	hc, err := get(vipEndpoint)
	if err != nil {
		Logf("failed to get health check of vip %s: %v", vipEndpoint, err)
		return nil, false
	}
	return hc, hc != nil && maps.Equal(hc.Options, options)
}
