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
		{
			name: "ActiveBackup with BGP graceful restart in extra args",
			spec: ovnv1.VpcNatGatewaySpec{
				Replicas: 2, HAMode: ovnv1.VpcNatGatewayHAModeActiveBackup,
				BgpSpeaker: ovnv1.VpcBgpSpeaker{Enabled: true, ExtraArgs: []string{"-v5", "--graceful-restart"}},
			},
			wantErr: "--graceful-restart",
		},
		{
			name: "ActiveBackup with BGP graceful restart enabled by value in extra args",
			spec: ovnv1.VpcNatGatewaySpec{
				Replicas: 2, HAMode: ovnv1.VpcNatGatewayHAModeActiveBackup,
				BgpSpeaker: ovnv1.VpcBgpSpeaker{Enabled: true, ExtraArgs: []string{"--graceful-restart=false", "--graceful-restart=true"}},
			},
			wantErr: "--graceful-restart",
		},
		{
			name: "ActiveBackup with BGP graceful restart disabled in extra args",
			spec: ovnv1.VpcNatGatewaySpec{
				Replicas: 2, HAMode: ovnv1.VpcNatGatewayHAModeActiveBackup,
				BgpSpeaker: ovnv1.VpcBgpSpeaker{Enabled: true, ExtraArgs: []string{"--graceful-restart", "--graceful-restart=false"}},
			},
		},
		{
			name: "ActiveActive with BGP graceful restart in extra args",
			spec: ovnv1.VpcNatGatewaySpec{
				Replicas:   2,
				BgpSpeaker: ovnv1.VpcBgpSpeaker{Enabled: true, ExtraArgs: []string{"--graceful-restart"}},
			},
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
