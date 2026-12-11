package webhook

import (
	"context"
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
	if len(req.OldObject.Raw) != 0 {
		old := &ovnv1.VpcEgressGateway{}
		if err := v.decoder.DecodeRaw(req.OldObject, old); err != nil {
			return ctrlwebhook.Errored(http.StatusBadRequest, err)
		}
		if equality.Semantic.DeepEqual(old.Spec, gw.Spec) {
			return ctrlwebhook.Allowed("")
		}
	}

	subnetName := gw.Spec.InternalSubnet
	if subnetName == "" && gw.Spec.VPC != "" {
		vpc := &ovnv1.Vpc{}
		if err := v.cache.Get(ctx, client.ObjectKey{Name: gw.Spec.VPC}, vpc); err != nil {
			return ctrlwebhook.Denied(err.Error())
		}
		subnetName = vpc.Status.DefaultLogicalSwitch
	}
	var subnet *ovnv1.Subnet
	if subnetName != "" {
		subnet = &ovnv1.Subnet{}
		if err := v.cache.Get(ctx, client.ObjectKey{Name: subnetName}, subnet); err != nil {
			return ctrlwebhook.Denied(err.Error())
		}
	}
	if err := util.ValidateVpcEgressGatewayConntrack(gw, subnet); err != nil {
		return ctrlwebhook.Denied(err.Error())
	}
	return ctrlwebhook.Allowed("")
}
