package multus

import (
	"fmt"
	"net"
	"regexp"
	"strings"

	"golang.org/x/exp/collection/set"

	apiv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
)

var ipTokenRegexp = regexp.MustCompile(`[0-9A-Fa-f:.]+`)

func vpcEgressGatewayPolicyCount(_ *apiv1.VpcEgressGateway) int {
	return 2
}

func validateVpcEgressGatewayPolicyNexthops(output string, expected []string, expectedPolicyCount int) error {
	lines := strings.Split(strings.TrimSpace(output), "\n")
	if len(lines) != expectedPolicyCount || lines[0] == "" {
		return fmt.Errorf("got %d matching policies, expected %d", len(lines), expectedPolicyCount)
	}

	want := set.Of(expected...)
	for _, line := range lines {
		got := set.Of[string]()
		for _, token := range ipTokenRegexp.FindAllString(line, -1) {
			if net.ParseIP(token) != nil {
				got.Insert(token)
			}
		}
		if !want.Equal(got) {
			return fmt.Errorf("got policy nexthops %v, expected %v", func() []string {
				items := make([]string, 0, got.Len())
				for item := range got.All() {
					items = append(items, item)
				}
				return items
			}(), expected)
		}
	}
	return nil
}
