package webhook

import (
	"testing"

	"github.com/stretchr/testify/assert"

	ovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
)

func TestValidateNatGwHAMode(t *testing.T) {
	tests := []struct {
		name    string
		spec    ovnv1.VpcNatGatewaySpec
		wantErr string
	}{
		{name: "ActiveActive single replica", spec: ovnv1.VpcNatGatewaySpec{Replicas: 1}},
		{name: "ActiveBackup with replicas", spec: ovnv1.VpcNatGatewaySpec{Replicas: 2, HAMode: ovnv1.VpcNatGatewayHAModeActiveBackup}},
		{
			name:    "ActiveBackup single replica",
			spec:    ovnv1.VpcNatGatewaySpec{Replicas: 1, HAMode: ovnv1.VpcNatGatewayHAModeActiveBackup},
			wantErr: "requires HA mode",
		},
		{
			name: "ActiveBackup with BGP graceful restart",
			spec: ovnv1.VpcNatGatewaySpec{
				Replicas:   2,
				HAMode:     ovnv1.VpcNatGatewayHAModeActiveBackup,
				BgpSpeaker: ovnv1.VpcBgpSpeaker{Enabled: true, EnableGracefulRestart: true},
			},
			wantErr: "enableGracefulRestart",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateNatGwHAMode(&ovnv1.VpcNatGateway{Spec: tt.spec})
			if tt.wantErr == "" {
				assert.NoError(t, err)
			} else {
				assert.ErrorContains(t, err, tt.wantErr)
			}
		})
	}
}
