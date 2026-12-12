package webhook

import (
	"context"
	"errors"
	"fmt"
	"net/http"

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
	if err := util.ValidateVpcEgressGatewayConntrackSubnet(subnet); err != nil {
		return ctrlwebhook.Denied(err.Error())
	}
	if err := v.validateEgressGatewayConntrackChannel(ctx, gw, old, subnetName); err != nil {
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

func (v *ValidatingHook) validateEgressGatewayConntrackChannel(ctx context.Context, gw, old *ovnv1.VpcEgressGateway, subnet string) error {
	// A new object can receive its UID after admission. The controller also
	// checks the derived channel before deploying any replica.
	if gw.UID == "" && gw.Spec.ConntrackSync.MulticastGroup == "" {
		return nil
	}
	group, port := util.VpcEgressGatewayConntrackChannel(gw)
	if old != nil && util.VpcEgressGatewayConntrackEnabled(old) &&
		old.Spec.InternalSubnet == gw.Spec.InternalSubnet && old.Spec.VPC == gw.Spec.VPC {
		if oldGroup, oldPort := util.VpcEgressGatewayConntrackChannel(old); oldGroup == group && oldPort == port {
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
		if otherGroup, otherPort := util.VpcEgressGatewayConntrackChannel(&other); otherGroup != group || otherPort != port {
			continue
		}
		if otherSubnet, err := v.egressGatewayInternalSubnet(ctx, &other); err == nil && otherSubnet == subnet {
			return fmt.Errorf("VpcEgressGateway %s/%s uses conntrack sync channel %s:%d on subnet %q",
				other.Namespace, other.Name, group, port, subnet)
		}
	}
	natGateways := &ovnv1.VpcNatGatewayList{}
	if err := v.apiReader.List(ctx, natGateways); err != nil {
		return err
	}
	for _, other := range natGateways.Items {
		if other.Spec.Subnet == subnet && util.IsNatGwConntrackSyncEnabled(&other) &&
			util.NatGwConntrackSyncGroup(&other) == group && util.NatGwConntrackSyncPort(&other) == port {
			return fmt.Errorf("VpcNatGateway %s uses conntrack sync channel %s:%d on subnet %q", other.Name, group, port, subnet)
		}
	}
	return nil
}
