package v1

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSecurityGroupProtocolSchema(t *testing.T) {
	crd := loadGeneratedCRDs(t)["security-groups.kubeovn.io"]
	require.NotNil(t, crd)
	for _, direction := range []string{"ingressRules", "egressRules"} {
		for _, tc := range []struct {
			name, protocol string
			omit, invalid  bool
		}{
			{name: "omitted", omit: true},
			{name: "empty"},
			{name: "all", protocol: "all"},
			{name: "icmp", protocol: "icmp"},
			{name: "tcp", protocol: "tcp"},
			{name: "udp", protocol: "udp"},
			{name: "gre", protocol: "gre", invalid: true},
			{name: "uppercase", protocol: "TCP", invalid: true},
			{name: "sctp", protocol: "sctp", invalid: true},
		} {
			t.Run(direction+"/"+tc.name, func(t *testing.T) {
				rule := `"ipVersion":"ipv4","remoteType":"address","remoteAddress":"192.0.2.1","policy":"allow","priority":1,"portRangeMin":80,"portRangeMax":80`
				if !tc.omit {
					rule = fmt.Sprintf(`%s,"protocol":%q`, rule, tc.protocol)
				}
				object := fmt.Sprintf(`{"spec":{%q:[{%s}]}}`, direction, rule)
				err := validateGeneratedCR(t, crd, object, "")
				if tc.invalid {
					require.ErrorContains(t, err, "protocol")
				} else {
					require.NoError(t, err)
				}
			})
		}
	}
}
