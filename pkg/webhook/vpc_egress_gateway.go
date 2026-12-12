package webhook

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"

	"k8s.io/apimachinery/pkg/api/equality"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlwebhook "sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	ovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

var vpcEgressGatewayGVK = ovnv1.SchemeGroupVersion.WithKind(util.KindVpcEgressGateway)

func (v *ValidatingHook) VpcEgressGatewayCreateOrUpdateHook(ctx context.Context, req admission.Request) admission.Response {
	gw := &ovnv1.VpcEgressGateway{}
	if err := v.decoder.Decode(req, gw); err != nil {
		return ctrlwebhook.Errored(http.StatusBadRequest, err)
	}
	if !util.VpcEgressGatewayConntrackEnabled(gw) {
		return ctrlwebhook.Allowed("")
	}
	var old *ovnv1.VpcEgressGateway
	if len(req.OldObject.Raw) != 0 {
		old = &ovnv1.VpcEgressGateway{}
		if err := v.decoder.DecodeRaw(req.OldObject, old); err != nil {
			return ctrlwebhook.Errored(http.StatusBadRequest, err)
		}
		if equality.Semantic.DeepEqual(old.Spec, gw.Spec) {
			return ctrlwebhook.Allowed("")
		}
	}

	subnetName, err := v.egressGatewayInternalSubnet(ctx, gw)
	if err != nil {
		return ctrlwebhook.Denied(err.Error())
	}
	subnet := &ovnv1.Subnet{}
	if err := v.apiReader.Get(ctx, client.ObjectKey{Name: subnetName}, subnet); err != nil {
		return ctrlwebhook.Denied(err.Error())
	}
	channel, err := util.VpcEgressGatewayConntrackChannel(gw, subnet)
	if err != nil {
		return ctrlwebhook.Denied(err.Error())
	}
	if err := v.validateEgressGatewayConntrackChannel(ctx, gw, old, subnet, channel); err != nil {
		return ctrlwebhook.Denied(err.Error())
	}
	return ctrlwebhook.Allowed("")
}

func (v *ValidatingHook) egressGatewayInternalSubnet(ctx context.Context, gw *ovnv1.VpcEgressGateway) (string, error) {
	if gw.Spec.InternalSubnet != "" {
		return gw.Spec.InternalSubnet, nil
	}
	if gw.Spec.VPC != "" {
		vpc := &ovnv1.Vpc{}
		if err := v.apiReader.Get(ctx, client.ObjectKey{Name: gw.Spec.VPC}, vpc); err != nil {
			return "", err
		}
		if vpc.Status.DefaultLogicalSwitch != "" {
			return vpc.Status.DefaultLogicalSwitch, nil
		}
	} else {
		vpcs := &ovnv1.VpcList{}
		if err := v.apiReader.List(ctx, vpcs); err != nil {
			return "", err
		}
		for _, vpc := range vpcs.Items {
			if vpc.Status.Default && vpc.Status.DefaultLogicalSwitch != "" {
				return vpc.Status.DefaultLogicalSwitch, nil
			}
		}
	}
	return "", errors.New("conntrackSync requires an internal subnet or a VPC with a default subnet")
}

func (v *ValidatingHook) validateEgressGatewayConntrackChannel(ctx context.Context, gw, old *ovnv1.VpcEgressGateway, subnet *ovnv1.Subnet, channel netip.AddrPort) error {
	// A new object can receive its UID after admission. The controller also
	// checks the derived channel before deploying any replica.
	if gw.UID == "" && gw.Spec.ConntrackSync.MulticastGroup == "" {
		return nil
	}
	if old != nil && util.VpcEgressGatewayConntrackEnabled(old) &&
		old.Spec.InternalSubnet == gw.Spec.InternalSubnet && old.Spec.VPC == gw.Spec.VPC {
		if oldChannel, err := util.VpcEgressGatewayConntrackChannel(old, subnet); err == nil && oldChannel == channel {
			return nil
		}
	}
	gateways := &ovnv1.VpcEgressGatewayList{}
	if err := v.apiReader.List(ctx, gateways); err != nil {
		return err
	}
	for _, other := range gateways.Items {
		if (other.Name == gw.Name && other.Namespace == gw.Namespace) || !util.VpcEgressGatewayConntrackEnabled(&other) {
			continue
		}
		if otherSubnet, err := v.egressGatewayInternalSubnet(ctx, &other); err != nil || otherSubnet != subnet.Name {
			continue
		}
		if otherChannel, err := util.VpcEgressGatewayConntrackChannel(&other, subnet); err == nil && otherChannel == channel {
			return fmt.Errorf("VpcEgressGateway %s/%s uses conntrack sync channel %s on subnet %q",
				other.Namespace, other.Name, channel, subnet.Name)
		}
	}
	natGateways := &ovnv1.VpcNatGatewayList{}
	if err := v.apiReader.List(ctx, natGateways); err != nil {
		return err
	}
	for _, other := range natGateways.Items {
		if other.Spec.Subnet == subnet.Name && util.IsNatGwConntrackSyncEnabled(&other) &&
			util.NatGwConntrackSyncGroup(&other) == channel.Addr().String() && util.NatGwConntrackSyncPort(&other) == int32(channel.Port()) {
			return fmt.Errorf("VpcNatGateway %s uses conntrack sync channel %s on subnet %q", other.Name, channel, subnet.Name)
		}
	}
	return nil
}
