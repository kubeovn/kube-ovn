package framework

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	apiv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
)

func TestLBRuleHealthCheckOptions(t *testing.T) {
	hc := apiv1.LBRuleHealthCheck{Interval: 7, Timeout: 11, SuccessCount: 2, FailureCount: 4}
	require.Equal(t, map[string]string{
		"interval": "7", "timeout": "11", "success_count": "2", "failure_count": "4",
	}, LBRuleHealthCheckOptions(hc))
	require.Equal(t, map[string]string{
		"interval": "5", "timeout": "20", "success_count": "3", "failure_count": "3",
	}, LBRuleHealthCheckOptions(DefaultLBRuleHealthCheck()))
}

type nbExecCall struct {
	stdout string
	err    error
}

func fakeNBExec(calls ...nbExecCall) (func(cmd ...string) ([]byte, []byte, error), *[][]string) {
	var seen [][]string
	return func(cmd ...string) ([]byte, []byte, error) {
		seen = append(seen, cmd)
		call := calls[len(seen)-1]
		return []byte(call.stdout), nil, call.err
	}, &seen
}

func TestGetLoadBalancerHealthCheck(t *testing.T) {
	t.Run("returns the options of the single matching row", func(t *testing.T) {
		nbExec, seen := fakeNBExec(
			nbExecCall{stdout: "uuid-1\n"},
			nbExecCall{stdout: "\"interval=7 timeout=11\"\n"},
		)
		hc, err := getLoadBalancerHealthCheck(nbExec, "10.0.0.1:80")
		require.NoError(t, err)
		require.Equal(t, &LoadBalancerHealthCheck{UUID: "uuid-1", Options: map[string]string{"interval": "7", "timeout": "11"}}, hc)
		require.Len(t, *seen, 2)
		require.Contains(t, (*seen)[0], `'vip="10.0.0.1:80"'`)
		require.Equal(t, "uuid-1", (*seen)[1][len((*seen)[1])-1])
	})

	t.Run("returns nil when no row exists", func(t *testing.T) {
		nbExec, seen := fakeNBExec(nbExecCall{})
		hc, err := getLoadBalancerHealthCheck(nbExec, "10.0.0.1:80")
		require.NoError(t, err)
		require.Nil(t, hc)
		require.Len(t, *seen, 1)
	})

	t.Run("fails when several rows match", func(t *testing.T) {
		nbExec, _ := fakeNBExec(nbExecCall{stdout: "uuid-1\nuuid-2\n"})
		hc, err := getLoadBalancerHealthCheck(nbExec, "10.0.0.1:80")
		require.ErrorContains(t, err, "found 2 health checks with vip 10.0.0.1:80")
		require.Nil(t, hc)
	})

	t.Run("propagates the find error", func(t *testing.T) {
		nbExec, _ := fakeNBExec(nbExecCall{err: errors.New("find failed")})
		hc, err := getLoadBalancerHealthCheck(nbExec, "10.0.0.1:80")
		require.ErrorContains(t, err, "find failed")
		require.Nil(t, hc)
	})

	t.Run("propagates the list error", func(t *testing.T) {
		nbExec, _ := fakeNBExec(nbExecCall{stdout: "uuid-1"}, nbExecCall{err: errors.New("list failed")})
		hc, err := getLoadBalancerHealthCheck(nbExec, "10.0.0.1:80")
		require.ErrorContains(t, err, "list failed")
		require.Nil(t, hc)
	})
}

func TestParseOVSDBOptions(t *testing.T) {
	require.Equal(t, map[string]string{"a": "1", "b": "2"}, parseOVSDBOptions(" \"a=1 b=2\" \n"))
	require.Empty(t, parseOVSDBOptions("\n"))
	require.Equal(t, map[string]string{"a": "1"}, parseOVSDBOptions("a=1 garbage"))
}

func TestLoadBalancerHealthCheckHasOptions(t *testing.T) {
	options := map[string]string{"interval": "5"}
	row := &LoadBalancerHealthCheck{UUID: "uuid-1", Options: map[string]string{"interval": "5"}}

	hc, matched := loadBalancerHealthCheckHasOptions(func(string) (*LoadBalancerHealthCheck, error) { return row, nil }, "vip", options)
	require.True(t, matched)
	require.Same(t, row, hc)

	hc, matched = loadBalancerHealthCheckHasOptions(func(string) (*LoadBalancerHealthCheck, error) { return row, nil }, "vip", map[string]string{"interval": "6"})
	require.False(t, matched)
	require.Same(t, row, hc)

	hc, matched = loadBalancerHealthCheckHasOptions(func(string) (*LoadBalancerHealthCheck, error) { return nil, nil }, "vip", options)
	require.False(t, matched)
	require.Nil(t, hc)

	hc, matched = loadBalancerHealthCheckHasOptions(func(string) (*LoadBalancerHealthCheck, error) { return nil, errors.New("boom") }, "vip", options)
	require.False(t, matched)
	require.Nil(t, hc)
}
