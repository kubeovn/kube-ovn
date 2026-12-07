package webhook

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlwebhook "sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	ovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func (v *ValidatingHook) SubnetCreateHook(ctx context.Context, req admission.Request) admission.Response {
	o := ovnv1.Subnet{}
	if err := v.decoder.Decode(req, &o); err != nil {
		return ctrlwebhook.Errored(http.StatusBadRequest, err)
	}

	if err := util.ValidateSubnet(o); err != nil {
		return ctrlwebhook.Denied(err.Error())
	}
	if err := v.validateExternalLBVPC(ctx, &o); err != nil {
		return ctrlwebhook.Denied(err.Error())
	}

	subnetList := &ovnv1.SubnetList{}
	if err := v.cache.List(ctx, subnetList); err != nil {
		return ctrlwebhook.Errored(http.StatusBadRequest, err)
	}
	if err := util.ValidateCidrConflict(o, subnetList.Items); err != nil {
		return admission.Errored(http.StatusConflict, err)
	}

	vpcList := &ovnv1.VpcList{}
	if err := v.cache.List(ctx, vpcList); err != nil {
		return ctrlwebhook.Errored(http.StatusBadRequest, err)
	}
	for _, item := range vpcList.Items {
		if item.Name == o.Name {
			err := errors.New("vpc and subnet cannot have the same name")
			return ctrlwebhook.Errored(http.StatusBadRequest, err)
		}

		if o.Spec.Vpc == item.Name && item.Status.Standby && !item.Status.Default {
			for _, ns := range o.Spec.Namespaces {
				if !slices.Contains(item.Spec.Namespaces, ns) {
					err := fmt.Errorf("namespace '%s' is out of range to custom vpc '%s'", ns, item.Name)
					return ctrlwebhook.Errored(http.StatusBadRequest, err)
				}
			}
		}
	}

	return ctrlwebhook.Allowed("bypass")
}

func (v *ValidatingHook) SubnetUpdateHook(ctx context.Context, req admission.Request) admission.Response {
	o := ovnv1.Subnet{}
	if err := v.decoder.Decode(req, &o); err != nil {
		return ctrlwebhook.Errored(http.StatusBadRequest, err)
	}

	oldSubnet := ovnv1.Subnet{}
	if err := v.decoder.DecodeRaw(req.OldObject, &oldSubnet); err != nil {
		return ctrlwebhook.Errored(http.StatusBadRequest, err)
	}
	if (o.Spec.Gateway != oldSubnet.Spec.Gateway) && (!o.Status.V4UsingIPs.EqualInt64(0) || !o.Status.V6UsingIPs.EqualInt64(0)) {
		return ctrlwebhook.Denied("can't update gateway of cidr when any IPs in Using")
	}

	// Prevent converting a MAC-only underlay subnet (BYO-DHCP: vlan set without a cidrBlock)
	// into a CIDR-based subnet, or vice versa. The checks key off the actual cidrBlock
	// transition so unrelated mutations (e.g. clearing the vlan) are not rejected with a
	// misleading message.
	oldIsUnderlayWithoutCIDR := oldSubnet.Spec.Vlan != "" && oldSubnet.Spec.CIDRBlock == ""
	newIsUnderlayWithoutCIDR := o.Spec.Vlan != "" && o.Spec.CIDRBlock == ""
	if oldIsUnderlayWithoutCIDR && o.Spec.CIDRBlock != "" {
		return ctrlwebhook.Denied("cannot add cidrBlock to an underlay subnet that was created without one")
	}
	if oldSubnet.Spec.CIDRBlock != "" && newIsUnderlayWithoutCIDR {
		return ctrlwebhook.Denied("cannot remove cidrBlock from an underlay subnet that was created with one")
	}

	if err := util.ValidateSubnet(o); err != nil {
		return ctrlwebhook.Denied(err.Error())
	}
	if err := v.validateExternalLBVPC(ctx, &o); err != nil {
		return ctrlwebhook.Denied(err.Error())
	}

	if o.Spec.Vpc != oldSubnet.Spec.Vpc &&
		(oldSubnet.Spec.Vpc != "" || o.Spec.ExternalLBInterface == "" && o.Spec.Vpc != util.DefaultVpc) {
		return ctrlwebhook.Denied("vpc can only be changed from empty to the default VPC")
	}

	subnetList := &ovnv1.SubnetList{}
	if err := v.cache.List(ctx, subnetList); err != nil {
		return ctrlwebhook.Errored(http.StatusBadRequest, err)
	}
	if err := util.ValidateCidrConflict(o, subnetList.Items); err != nil {
		return admission.Errored(http.StatusConflict, err)
	}

	return ctrlwebhook.Allowed("bypass")
}

func (v *ValidatingHook) SubnetDeleteHook(_ context.Context, req admission.Request) admission.Response {
	subnet := ovnv1.Subnet{}
	if err := v.decoder.DecodeRaw(req.OldObject, &subnet); err != nil {
		return ctrlwebhook.Errored(http.StatusBadRequest, err)
	}
	if !subnet.Status.V4UsingIPs.EqualInt64(0) || !subnet.Status.V6UsingIPs.EqualInt64(0) {
		return ctrlwebhook.Denied("can't delete subnet when any IPs in Using")
	}
	return ctrlwebhook.Allowed("bypass")
}

func (v *ValidatingHook) validateExternalLBVPC(ctx context.Context, subnet *ovnv1.Subnet) error {
	if subnet.Spec.ExternalLBInterface == "" || subnet.Spec.Vpc == "" {
		return nil
	}
	var vpc ovnv1.Vpc
	if err := v.cache.Get(ctx, client.ObjectKey{Name: subnet.Spec.Vpc}, &vpc); err != nil {
		return fmt.Errorf("get VPC %s for externalLBInterface: %w", subnet.Spec.Vpc, err)
	}
	if !vpc.Status.Default {
		return errors.New("externalLBInterface requires the default VPC")
	}
	return nil
}
