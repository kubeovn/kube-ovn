package webhook

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"

	nadv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	cli "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlwebhook "sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	ovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

var (
	vpcNatGatewayGVK = ovnv1.SchemeGroupVersion.WithKind(util.KindVpcNatGateway)
	iptablesEIPGVK   = ovnv1.SchemeGroupVersion.WithKind(util.KindIptablesEIP)
	iptablesDnatRule = ovnv1.SchemeGroupVersion.WithKind(util.KindIptablesDnatRule)
	iptablesSnatRule = ovnv1.SchemeGroupVersion.WithKind(util.KindIptablesSnatRule)
	iptablesFIPRule  = ovnv1.SchemeGroupVersion.WithKind(util.KindIptablesFIPRule)
)

func canonicalPort(port string) string {
	value, err := strconv.Atoi(port)
	if err != nil {
		return port
	}
	return strconv.Itoa(value)
}

func (v *ValidatingHook) VpcNatGwCreateOrUpdateHook(ctx context.Context, req admission.Request) admission.Response {
	gw := ovnv1.VpcNatGateway{}
	if err := v.decoder.DecodeRaw(req.Object, &gw); err != nil {
		return ctrlwebhook.Errored(http.StatusBadRequest, err)
	}

	// On update: enforce placement and HA mode immutability.
	// 1. Changing the namespace would create a new StatefulSet in the new namespace while
	// leaving the old one orphaned; there is no migration path for the running workload.
	// 2. Changing the VPC would leave routes, NAT state and interfaces in the old VPC; moving a
	// running gateway is not a supported migration. Delete and recreate it instead.
	// 3. HA to non-HA (or vice-versa) is not supported without a deletion.
	var gwOld *ovnv1.VpcNatGateway
	if len(req.OldObject.Raw) > 0 {
		gwOld = &ovnv1.VpcNatGateway{}
		if err := v.decoder.DecodeRaw(req.OldObject, gwOld); err != nil {
			return ctrlwebhook.Errored(http.StatusBadRequest, err)
		}
		if gwOld.Spec.Namespace != gw.Spec.Namespace {
			err := fmt.Errorf("VpcNatGateway %q: spec.namespace is immutable (old: %q, new: %q)",
				gw.Name, gwOld.Spec.Namespace, gw.Spec.Namespace)
			return ctrlwebhook.Errored(http.StatusBadRequest, err)
		}
		if gwOld.Spec.Vpc != gw.Spec.Vpc {
			err := fmt.Errorf("VpcNatGateway %q: spec.vpc is immutable (old: %q, new: %q); delete and recreate the gateway to move it",
				gw.Name, gwOld.Spec.Vpc, gw.Spec.Vpc)
			return ctrlwebhook.Errored(http.StatusBadRequest, err)
		}

		oldReplicas := gwOld.Spec.Replicas
		if oldReplicas == 0 {
			oldReplicas = 1
		}
		newReplicas := gw.Spec.Replicas
		if newReplicas == 0 {
			newReplicas = 1
		}

		if oldReplicas > 1 && newReplicas == 1 {
			err := fmt.Errorf("VpcNatGateway %q: replica count reduction from HA (>1) to non-HA (1) is not supported; delete and recreate instead", gw.Name)
			return ctrlwebhook.Errored(http.StatusBadRequest, err)
		}
		if oldReplicas == 1 && newReplicas > 1 {
			err := fmt.Errorf("VpcNatGateway %q: replica count increase from non-HA (1) to HA (>1) is not supported; delete and recreate instead", gw.Name)
			return ctrlwebhook.Errored(http.StatusBadRequest, err)
		}

		if err := validateVpcNatGatewayLanIPUpdate(gwOld, &gw); err != nil {
			return ctrlwebhook.Errored(http.StatusBadRequest, err)
		}
	}

	if err := v.ValidateVpcNatConfig(ctx); err != nil {
		return ctrlwebhook.Errored(http.StatusBadRequest, err)
	}

	if err := v.ValidateVpcNatGatewayConfig(ctx); err != nil {
		return ctrlwebhook.Errored(http.StatusBadRequest, err)
	}

	if err := v.ValidateVpcNatGW(ctx, &gw); err != nil {
		return ctrlwebhook.Errored(http.StatusBadRequest, err)
	}

	// A policy that is terminating may only be referenced by objects that already reference it:
	// their controller still has to refresh labels and status, and to clean up the data plane,
	// while the policy terminates. Only a reference this request introduces is rejected.
	var oldQoSPolicy string
	if gwOld != nil {
		oldQoSPolicy = gwOld.Spec.QoSPolicy
	}
	if gwOld == nil || oldQoSPolicy != gw.Spec.QoSPolicy {
		if err := validateQoSPolicyRef(ctx, v.cache, gw.Spec.QoSPolicy); err != nil {
			return ctrlwebhook.Errored(http.StatusBadRequest, err)
		}
	}

	return ctrlwebhook.Allowed("bypass")
}

func validateVpcNatGatewayLanIPUpdate(oldGw, newGw *ovnv1.VpcNatGateway) error {
	if util.IsNatGwHAMode(newGw) {
		// lanIp is ignored in HA mode (see ValidateVpcNatGW).
		return nil
	}
	// A dynamically allocated LAN IP may be persisted exactly once, but only
	// after the controller has published the observed Pod IP to status.
	if oldGw.Spec.LanIP == "" && newGw.Spec.LanIP != "" &&
		(oldGw.Status.LanIP == "" || newGw.Spec.LanIP != oldGw.Status.LanIP) {
		return fmt.Errorf("VpcNatGateway %q: spec.lanIp may only be backfilled from status.lanIp %q",
			newGw.Name, oldGw.Status.LanIP)
	}
	if oldGw.Spec.LanIP != "" && newGw.Spec.LanIP != oldGw.Spec.LanIP {
		return fmt.Errorf("VpcNatGateway %q: spec.lanIp is immutable once set", newGw.Name)
	}
	return nil
}

func (v *ValidatingHook) VpcNatGwDeleteHook(ctx context.Context, req admission.Request) admission.Response {
	eipList := ovnv1.IptablesEIPList{}
	if err := v.client.List(ctx, &eipList, cli.MatchingLabels{util.VpcNatGatewayNameLabel: req.Name}); err != nil {
		return ctrlwebhook.Errored(http.StatusInternalServerError, err)
	}
	if len(eipList.Items) != 0 {
		err := fmt.Errorf("vpc-nat-gateway \"%s\" cannot be deleted if any eip is in use", req.Name)
		return ctrlwebhook.Errored(http.StatusBadRequest, err)
	}

	// A rule serving a ClusterIP has no EIP, so its gateway label supplements the EIP check
	// above cannot see it. Without this the gateway could be deleted while such rules still
	// program its data plane, leaving rules (and the VPC routes of their VIPs) behind with no
	// gateway left to clean them up. Service accounting records carry the gateway label when created.
	dnatList := ovnv1.IptablesDnatRuleList{}
	if err := v.client.List(ctx, &dnatList); err != nil {
		return ctrlwebhook.Errored(http.StatusInternalServerError, err)
	}
	for i := range dnatList.Items {
		dnat := &dnatList.Items[i]
		// A terminating rule is already on its way out and must not block the gateway forever.
		if dnat.Spec.EIP != "" || dnat.Labels[util.VpcNatGatewayNameLabel] != req.Name || !dnat.DeletionTimestamp.IsZero() {
			continue
		}
		err := fmt.Errorf("vpc-nat-gateway %q cannot be deleted while dnat rule %q serves clusterIP %s on it",
			req.Name, dnat.Name, dnat.Spec.ClusterIP)
		return ctrlwebhook.Errored(http.StatusBadRequest, err)
	}

	return ctrlwebhook.Allowed("bypass")
}

func (v *ValidatingHook) iptablesEIPCreateHook(ctx context.Context, req admission.Request) admission.Response {
	eip := ovnv1.IptablesEIP{}
	if err := v.decoder.DecodeRaw(req.Object, &eip); err != nil {
		return ctrlwebhook.Errored(http.StatusBadRequest, err)
	}

	if err := v.ValidateVpcNatConfig(ctx); err != nil {
		return ctrlwebhook.Errored(http.StatusBadRequest, err)
	}

	if err := v.ValidateVpcNatGatewayConfig(ctx); err != nil {
		return ctrlwebhook.Errored(http.StatusBadRequest, err)
	}

	if err := v.ValidateIptablesEIP(ctx, &eip); err != nil {
		return ctrlwebhook.Errored(http.StatusBadRequest, err)
	}

	// A new eip introduces both of its references, so both have to be live.
	if err := v.validateNewEipReferences(ctx, &eip, nil); err != nil {
		return ctrlwebhook.Errored(http.StatusBadRequest, err)
	}

	return ctrlwebhook.Allowed("bypass")
}

func (v *ValidatingHook) iptablesEIPUpdateHook(ctx context.Context, req admission.Request) admission.Response {
	eipNew := ovnv1.IptablesEIP{}
	if err := v.decoder.DecodeRaw(req.Object, &eipNew); err != nil {
		return ctrlwebhook.Errored(http.StatusBadRequest, err)
	}

	eipOld := ovnv1.IptablesEIP{}
	if err := v.decoder.DecodeRaw(req.OldObject, &eipOld); err != nil {
		return ctrlwebhook.Errored(http.StatusBadRequest, err)
	}

	// IptablesEIP is an internal resource of a NatGwDp. Once created and Ready,
	// its Spec (including V4ip address) is immutable — the Ready check below blocks
	// any Spec change. NatGwDp is additionally immutable once set (even before Ready),
	// because migrating an EIP across gateways is not supported.
	//
	// This immutability is a key invariant for NAT rule controllers: they rely on
	// EIP.Status.IP being stable for the lifetime of the EIP resource.

	// NatGwDp is immutable once set: changing the gateway would require migrating
	// all associated NAT rules (FIP/DNAT/SNAT) to a different gateway pod,
	// which is not supported by the update handlers.
	if eipOld.Spec.NatGwDp != "" && eipNew.Spec.NatGwDp != eipOld.Spec.NatGwDp {
		err := fmt.Errorf("IptablesEIP %q: NatGwDp is immutable once set (old: %s, new: %s)",
			eipNew.Name, eipOld.Spec.NatGwDp, eipNew.Spec.NatGwDp)
		return ctrlwebhook.Errored(http.StatusBadRequest, err)
	}

	if eipOld.Spec != eipNew.Spec {
		if eipOld.Status.Ready && eipNew.Status.Redo == eipOld.Status.Redo {
			// The QoS policy is the one spec field the controller reconciles on a live EIP: it
			// re-programs the gateway QoS in place (claimAndRestoreVpcNatGwQoS) and never touches
			// the address. Rejecting it here would make the whole eip QoS feature unusable once
			// the EIP is ready, which is the only state it is ever used in.
			oldSpec, newSpec := eipOld.Spec, eipNew.Spec
			oldSpec.QoSPolicy, newSpec.QoSPolicy = "", ""
			if oldSpec != newSpec {
				err := fmt.Errorf("IptablesEIP \"%s\" is ready, does not support change", eipNew.Name)
				return ctrlwebhook.Errored(http.StatusBadRequest, err)
			}
		}
		if err := v.ValidateVpcNatConfig(ctx); err != nil {
			return ctrlwebhook.Errored(http.StatusBadRequest, err)
		}

		if err := v.ValidateVpcNatGatewayConfig(ctx); err != nil {
			return ctrlwebhook.Errored(http.StatusBadRequest, err)
		}

		if err := v.ValidateIptablesEIP(ctx, &eipNew); err != nil {
			return ctrlwebhook.Errored(http.StatusBadRequest, err)
		}

		if err := v.validateNewEipReferences(ctx, &eipNew, &eipOld); err != nil {
			return ctrlwebhook.Errored(http.StatusBadRequest, err)
		}
	}
	return ctrlwebhook.Allowed("bypass")
}

func (v *ValidatingHook) iptablesEIPDeleteHook(ctx context.Context, req admission.Request) admission.Response {
	eip := ovnv1.IptablesEIP{}
	if err := v.decoder.DecodeRaw(req.OldObject, &eip); err != nil {
		return ctrlwebhook.Errored(http.StatusBadRequest, err)
	}

	if err := v.ValidateVpcNatConfig(ctx); err != nil {
		return ctrlwebhook.Errored(http.StatusBadRequest, err)
	}

	if err := v.ValidateVpcNatGatewayConfig(ctx); err != nil {
		return ctrlwebhook.Errored(http.StatusBadRequest, err)
	}

	if eip.Status.Ready {
		var err error
		fipList := ovnv1.IptablesFIPRuleList{}
		snatList := ovnv1.IptablesSnatRuleList{}
		dnatList := ovnv1.IptablesDnatRuleList{}

		selector := cli.MatchingLabels{util.EipUIDLabel: string(eip.UID)}
		if err = v.cache.List(ctx, &fipList, selector); err == nil {
			err = v.cache.List(ctx, &snatList, selector)
		}
		if err == nil {
			err = v.cache.List(ctx, &dnatList, selector)
		}

		if err != nil {
			if !k8serrors.IsNotFound(err) {
				return ctrlwebhook.Errored(http.StatusInternalServerError, err)
			}
		}

		if len(fipList.Items) != 0 || len(snatList.Items) != 0 || len(dnatList.Items) != 0 {
			var inUse []string
			if len(fipList.Items) != 0 {
				inUse = append(inUse, util.FipUsingEip)
			}
			if len(snatList.Items) != 0 {
				inUse = append(inUse, util.SnatUsingEip)
			}
			if len(dnatList.Items) != 0 {
				inUse = append(inUse, util.DnatUsingEip)
			}
			err = fmt.Errorf("eip \"%s\" is still in use, you need to delete the %s of eip first", eip.Name, strings.Join(inUse, ","))
			return ctrlwebhook.Errored(http.StatusBadRequest, err)
		}
	}

	return ctrlwebhook.Allowed("bypass")
}

func (v *ValidatingHook) iptablesDnatCreateHook(ctx context.Context, req admission.Request) admission.Response {
	dnat := ovnv1.IptablesDnatRule{}
	if err := v.decoder.DecodeRaw(req.Object, &dnat); err != nil {
		return ctrlwebhook.Errored(http.StatusBadRequest, err)
	}

	if err := v.validateNftableLbOwnerLabels(req, nil, dnat.Labels); err != nil {
		return ctrlwebhook.Errored(http.StatusForbidden, err)
	}
	if dnat.Spec.Type == ovnv1.DnatRuleTypeShare && !util.IsNftableLbSvcRecord(dnat.Labels) {
		return ctrlwebhook.Errored(http.StatusBadRequest, fmt.Errorf(
			"dnat %q: type=share is reserved for nftable LB Service accounting records", dnat.Name,
		))
	}

	if err := v.ValidateVpcNatConfig(ctx); err != nil {
		return ctrlwebhook.Errored(http.StatusBadRequest, err)
	}

	if err := v.ValidateVpcNatGatewayConfig(ctx); err != nil {
		return ctrlwebhook.Errored(http.StatusBadRequest, err)
	}

	if err := v.ValidateIptablesDnat(ctx, &dnat); err != nil {
		return ctrlwebhook.Errored(http.StatusBadRequest, err)
	}
	if err := v.validateNewRuleEipReferences(ctx, dnat.Spec.EIP, true); err != nil {
		return ctrlwebhook.Errored(http.StatusBadRequest, err)
	}

	return ctrlwebhook.Allowed("bypass")
}

func (v *ValidatingHook) iptablesDnatUpdateHook(ctx context.Context, req admission.Request) admission.Response {
	dnatNew := ovnv1.IptablesDnatRule{}
	if err := v.decoder.DecodeRaw(req.Object, &dnatNew); err != nil {
		return ctrlwebhook.Errored(http.StatusBadRequest, err)
	}

	dnatOld := ovnv1.IptablesDnatRule{}
	if err := v.decoder.DecodeRaw(req.OldObject, &dnatOld); err != nil {
		return ctrlwebhook.Errored(http.StatusBadRequest, err)
	}

	if err := v.validateNftableLbOwnerLabels(req, dnatOld.Labels, dnatNew.Labels); err != nil {
		return ctrlwebhook.Errored(http.StatusForbidden, err)
	}

	if dnatNew.Spec == dnatOld.Spec {
		// The owner labels decide which rules aggregate their backends into one nft map, so a
		// change to them has to pass the same identity validation as a spec change would.
		if util.NftableLbSvcOwnerID(dnatOld.Labels) != util.NftableLbSvcOwnerID(dnatNew.Labels) {
			if err := v.ValidateIptablesDnat(ctx, &dnatNew); err != nil {
				return ctrlwebhook.Errored(http.StatusBadRequest, err)
			}
		}
		return ctrlwebhook.Allowed("bypass")
	}

	// Service records are mutable accounting data, not forwarding intent. Only the authenticated
	// controller can change their spec; validate the new record, but do not apply ordinary DNAT
	// immutability rules that exist to protect a data-plane writer.
	if v.controllerUserName != "" && req.UserInfo.Username == v.controllerUserName &&
		util.IsNftableLbSvcRecord(dnatOld.Labels) && util.IsNftableLbSvcRecord(dnatNew.Labels) {
		if err := v.ValidateIptablesDnat(ctx, &dnatNew); err != nil {
			return ctrlwebhook.Errored(http.StatusBadRequest, err)
		}
		if err := v.validateNewRuleEipReferences(ctx, dnatNew.Spec.EIP, dnatOld.Spec.EIP != dnatNew.Spec.EIP); err != nil {
			return ctrlwebhook.Errored(http.StatusBadRequest, err)
		}
		return ctrlwebhook.Allowed("bypass")
	}

	// The controller branch above is the only writer of a Service record. Anyone else changing its
	// spec would forge the ledger that drives data-plane programming and EIP accounting, so reject
	// the update here: an EIP-only record has an empty ClusterIP and would otherwise fall through to
	// the ordinary DNAT rules, which allow the EIP and backend fields to change. An empty identity
	// is the same escape hatch validateNftableLbOwnerLabels uses: without it nobody could write.
	if v.controllerUserName != "" && util.IsNftableLbSvcRecord(dnatOld.Labels) {
		return ctrlwebhook.Errored(http.StatusForbidden, fmt.Errorf(
			"dnat %q is an nftable LB Service record owned by the kube-ovn controller and its spec cannot be changed by %q",
			dnatNew.Name, req.UserInfo.Username,
		))
	}

	// A rule serving a ClusterIP is created and deleted together with the Service it comes
	// from, and never updated: its identity is its address, so any spec change would silently
	// reprogram a different VIP. Delete and recreate the rule instead.
	if dnatOld.Spec.ClusterIP != "" {
		return ctrlwebhook.Errored(http.StatusBadRequest, fmt.Errorf(
			"dnat %q serves clusterIP %s and is immutable after creation; delete and recreate it to change it",
			dnatNew.Name, dnatOld.Spec.ClusterIP,
		))
	}
	// Type is immutable after creation
	oldType := dnatOld.Spec.Type
	if oldType == "" {
		oldType = ovnv1.DnatRuleTypeExclusive
	}
	newType := dnatNew.Spec.Type
	if newType == "" {
		newType = ovnv1.DnatRuleTypeExclusive
	}
	if oldType != newType {
		return ctrlwebhook.Errored(http.StatusBadRequest, fmt.Errorf("dnat type is immutable after creation: cannot change from %q to %q", oldType, newType))
	}

	if dnatOld.Spec.SessionAffinity != dnatNew.Spec.SessionAffinity ||
		dnatOld.Spec.SessionAffinityTimeoutSeconds != dnatNew.Spec.SessionAffinityTimeoutSeconds {
		return ctrlwebhook.Errored(http.StatusBadRequest, fmt.Errorf(
			"dnat %q: sessionAffinity is immutable after creation because it applies to the whole share DNAT identity; delete and recreate the rule to change it", dnatNew.Name,
		))
	}

	if err := v.ValidateVpcNatConfig(ctx); err != nil {
		return ctrlwebhook.Errored(http.StatusBadRequest, err)
	}
	if err := v.ValidateVpcNatGatewayConfig(ctx); err != nil {
		return ctrlwebhook.Errored(http.StatusBadRequest, err)
	}
	if err := v.ValidateIptablesDnat(ctx, &dnatNew); err != nil {
		return ctrlwebhook.Errored(http.StatusBadRequest, err)
	}
	if err := v.validateNewRuleEipReferences(ctx, dnatNew.Spec.EIP, dnatOld.Spec.EIP != dnatNew.Spec.EIP); err != nil {
		return ctrlwebhook.Errored(http.StatusBadRequest, err)
	}

	return ctrlwebhook.Allowed("bypass")
}

func (v *ValidatingHook) iptablesSnatCreateHook(ctx context.Context, req admission.Request) admission.Response {
	snat := ovnv1.IptablesSnatRule{}
	if err := v.decoder.DecodeRaw(req.Object, &snat); err != nil {
		return ctrlwebhook.Errored(http.StatusBadRequest, err)
	}

	if err := v.ValidateVpcNatConfig(ctx); err != nil {
		return ctrlwebhook.Errored(http.StatusBadRequest, err)
	}

	if err := v.ValidateVpcNatGatewayConfig(ctx); err != nil {
		return ctrlwebhook.Errored(http.StatusBadRequest, err)
	}

	if err := v.ValidateIptablesSnat(ctx, &snat); err != nil {
		return ctrlwebhook.Errored(http.StatusBadRequest, err)
	}
	if err := v.validateNewRuleEipReferences(ctx, snat.Spec.EIP, true); err != nil {
		return ctrlwebhook.Errored(http.StatusBadRequest, err)
	}

	return ctrlwebhook.Allowed("bypass")
}

func (v *ValidatingHook) iptablesSnatUpdateHook(ctx context.Context, req admission.Request) admission.Response {
	snatNew := ovnv1.IptablesSnatRule{}
	if err := v.decoder.DecodeRaw(req.Object, &snatNew); err != nil {
		return ctrlwebhook.Errored(http.StatusBadRequest, err)
	}

	snatOld := ovnv1.IptablesSnatRule{}
	if err := v.decoder.DecodeRaw(req.OldObject, &snatOld); err != nil {
		return ctrlwebhook.Errored(http.StatusBadRequest, err)
	}

	if snatNew.Spec != snatOld.Spec {
		if err := v.ValidateVpcNatConfig(ctx); err != nil {
			return ctrlwebhook.Errored(http.StatusBadRequest, err)
		}
		if err := v.ValidateVpcNatGatewayConfig(ctx); err != nil {
			return ctrlwebhook.Errored(http.StatusBadRequest, err)
		}
		if err := v.ValidateIptablesSnat(ctx, &snatNew); err != nil {
			return ctrlwebhook.Errored(http.StatusBadRequest, err)
		}
		if err := v.validateNewRuleEipReferences(ctx, snatNew.Spec.EIP, snatOld.Spec.EIP != snatNew.Spec.EIP); err != nil {
			return ctrlwebhook.Errored(http.StatusBadRequest, err)
		}
	}

	return ctrlwebhook.Allowed("bypass")
}

func (v *ValidatingHook) iptablesFipCreateHook(ctx context.Context, req admission.Request) admission.Response {
	fip := ovnv1.IptablesFIPRule{}
	if err := v.decoder.DecodeRaw(req.Object, &fip); err != nil {
		return ctrlwebhook.Errored(http.StatusBadRequest, err)
	}

	if err := v.ValidateVpcNatConfig(ctx); err != nil {
		return ctrlwebhook.Errored(http.StatusBadRequest, err)
	}

	if err := v.ValidateVpcNatGatewayConfig(ctx); err != nil {
		return ctrlwebhook.Errored(http.StatusBadRequest, err)
	}

	if err := v.ValidateIptablesFip(ctx, &fip); err != nil {
		return ctrlwebhook.Errored(http.StatusBadRequest, err)
	}
	if err := v.validateNewRuleEipReferences(ctx, fip.Spec.EIP, true); err != nil {
		return ctrlwebhook.Errored(http.StatusBadRequest, err)
	}

	return ctrlwebhook.Allowed("bypass")
}

func (v *ValidatingHook) iptablesFipUpdateHook(ctx context.Context, req admission.Request) admission.Response {
	fipNew := ovnv1.IptablesFIPRule{}
	if err := v.decoder.DecodeRaw(req.Object, &fipNew); err != nil {
		return ctrlwebhook.Errored(http.StatusBadRequest, err)
	}

	fipOld := ovnv1.IptablesFIPRule{}
	if err := v.decoder.DecodeRaw(req.OldObject, &fipOld); err != nil {
		return ctrlwebhook.Errored(http.StatusBadRequest, err)
	}

	if fipNew.Spec != fipOld.Spec {
		if err := v.ValidateVpcNatConfig(ctx); err != nil {
			return ctrlwebhook.Errored(http.StatusBadRequest, err)
		}
		if err := v.ValidateVpcNatGatewayConfig(ctx); err != nil {
			return ctrlwebhook.Errored(http.StatusBadRequest, err)
		}
		if err := v.ValidateIptablesFip(ctx, &fipNew); err != nil {
			return ctrlwebhook.Errored(http.StatusBadRequest, err)
		}
		if err := v.validateNewRuleEipReferences(ctx, fipNew.Spec.EIP, fipOld.Spec.EIP != fipNew.Spec.EIP); err != nil {
			return ctrlwebhook.Errored(http.StatusBadRequest, err)
		}
	}

	return ctrlwebhook.Allowed("bypass")
}

func (v *ValidatingHook) ValidateVpcNatGW(ctx context.Context, gw *ovnv1.VpcNatGateway) error {
	prefix, err := v.getNatGwNamePrefix(ctx)
	if err != nil {
		return err
	}
	if err := util.ValidateNatGwStatefulSetNameLength(prefix, gw.Name); err != nil {
		return err
	}

	if gw.Spec.Vpc == "" {
		return errors.New("parameter \"vpc\" cannot be empty")
	}
	vpc := &ovnv1.Vpc{}
	key := cli.ObjectKey{Name: gw.Spec.Vpc}
	if err := v.cache.Get(ctx, key, vpc); err != nil {
		return err
	}

	if gw.Spec.Subnet == "" {
		return errors.New("parameter \"subnet\" cannot be empty")
	}

	subnet := &ovnv1.Subnet{}
	key = cli.ObjectKey{Name: gw.Spec.Subnet}
	if err := v.cache.Get(ctx, key, subnet); err != nil {
		return err
	}

	// An empty LAN IP requests dynamic allocation. A static LAN IP is only
	// meaningful for the non-HA StatefulSet mode. In HA mode lanIp is ignored
	// (each replica allocates its address dynamically); we intentionally do not
	// reject a non-empty lanIp there to stay compatible with objects created
	// before dynamic allocation that may still carry a stale value.
	// TODO: reject a non-empty lanIp in HA mode once no pre-v1.18 object can
	// still carry one.
	if !util.IsNatGwHAMode(gw) && gw.Spec.LanIP != "" {
		if net.ParseIP(gw.Spec.LanIP) == nil {
			return fmt.Errorf("lanIP %s is not a valid IP", gw.Spec.LanIP)
		}
		if !util.CIDRContainIP(subnet.Spec.CIDRBlock, gw.Spec.LanIP) {
			return fmt.Errorf("lanIP %s is not in the range of subnet %s, cidr %v",
				gw.Spec.LanIP, subnet.Name, subnet.Spec.CIDRBlock)
		}
	}

	// Validate BFD configuration if enabled - only check VPC has BFD enabled
	// CRD validation handles the range checks for minRX, minTX, and multiplier
	if gw.Spec.BFD.Enabled && !vpc.Spec.EnableBfd {
		return fmt.Errorf("BFD is enabled on NAT gateway but VPC %s does not have BFD enabled (vpc.spec.enableBfd must be true)", gw.Spec.Vpc)
	}

	if err := v.validateNatGwConntrackSync(ctx, gw, subnet); err != nil {
		return err
	}

	if err := validateNatGwHAMode(gw); err != nil {
		return err
	}

	for _, t := range gw.Spec.Tolerations {
		if t.Operator != corev1.TolerationOpExists &&
			t.Operator != corev1.TolerationOpEqual {
			err := fmt.Errorf("invalid taint operator: %s, supported params: \"Equal\", \"Exists\"", t.Operator)
			return err
		}

		if t.Effect != corev1.TaintEffectNoSchedule &&
			t.Effect != corev1.TaintEffectNoExecute &&
			t.Effect != corev1.TaintEffectPreferNoSchedule {
			err := fmt.Errorf("invalid taint effect: %s, supported params: \"NoSchedule\", \"PreferNoSchedule\", \"NoExecute\"", t.Effect)
			return err
		}
	}

	if gw.Spec.NoDefaultEIP && gw.DeletionTimestamp.IsZero() {
		if err := v.validateNoDefaultEIPExternalNad(ctx, gw); err != nil {
			return err
		}
	}

	return nil
}

func (v *ValidatingHook) validateNoDefaultEIPExternalNad(ctx context.Context, gw *ovnv1.VpcNatGateway) error {
	externalSubnetName := util.GetNatGwExternalNetwork(gw.Spec.ExternalSubnets)
	externalSubnet := &ovnv1.Subnet{}
	if err := v.cache.Get(ctx, cli.ObjectKey{Name: externalSubnetName}, externalSubnet); err != nil {
		return fmt.Errorf("failed to get external subnet %s for NAT gateway %s: %w", externalSubnetName, gw.Name, err)
	}

	nadName, nadNamespace, ok := util.GetNadBySubnetProvider(externalSubnet.Spec.Provider)
	if !ok {
		nadName = externalSubnetName
		nadNamespace = os.Getenv(util.EnvPodNamespace)
		if nadNamespace == "" {
			nadNamespace = metav1.NamespaceSystem
		}
	}

	// Read via apiReader rather than cache so clusters without the optional Multus CRD
	// do not start a controller-runtime informer watch on NetworkAttachmentDefinition.
	reader := v.apiReader
	if reader == nil {
		reader = v.cache
	}
	nad := &nadv1.NetworkAttachmentDefinition{}
	if err := reader.Get(ctx, cli.ObjectKey{Namespace: nadNamespace, Name: nadName}, nad); err != nil {
		return fmt.Errorf("failed to get external NetworkAttachmentDefinition %s/%s for NAT gateway %s with noDefaultEIP: %w",
			nadNamespace, nadName, gw.Name, err)
	}

	return util.ValidateNoDefaultEIPExternalNad(nad)
}

// validateNatGwConntrackSync checks the conntrack synchronization settings of a NAT gateway:
// synchronization only makes sense between several replicas, the replicas synchronize over IPv4,
// the multicast group has to be an IPv4 multicast address that is routable inside the gateway
// subnet, and no other gateway of the same subnet may already synchronize over the same group and
// port, which would mix the NAT state of two gateways.
func (v *ValidatingHook) validateNatGwConntrackSync(ctx context.Context, gw *ovnv1.VpcNatGateway, subnet *ovnv1.Subnet) error {
	if !gw.Spec.ConntrackSync.Enabled {
		return nil
	}

	if !util.IsNatGwHAMode(gw) {
		return fmt.Errorf("conntrack synchronization requires HA mode: NAT gateway %q has %d replica, set spec.replicas > 1",
			gw.Name, max(gw.Spec.Replicas, 1))
	}

	// The replicas bind the synchronization channel to the IPv4 address of the gateway subnet
	// interface. Only IPv4 entries are synchronized anyway: the gateway NATs IPv4 only, so an
	// IPv6 flow crossing it is routed and needs no state on the replica handling the reply.
	if util.CheckProtocol(subnet.Spec.CIDRBlock) == ovnv1.ProtocolIPv6 {
		return fmt.Errorf("conntrack synchronization requires an IPv4 gateway subnet, %q is IPv6 only", subnet.Name)
	}

	group := gw.Spec.ConntrackSync.MulticastGroup
	if group != "" {
		ip := net.ParseIP(group)
		if ip == nil || ip.To4() == nil || !ip.IsMulticast() {
			return fmt.Errorf("conntrackSync.multicastGroup %q is not an IPv4 multicast address, use an address in 239.0.0.0/8", group)
		}
		// 224.0.0.0/24 carries the well-known control groups and is never forwarded.
		if ip.IsLinkLocalMulticast() {
			return fmt.Errorf("conntrackSync.multicastGroup %q is reserved for link-local control traffic, use an address in 239.0.0.0/8", group)
		}
	} else if gw.UID == "" {
		// The group is derived from the UID, which has not been assigned yet: there is nothing
		// to compare against the other gateways.
		return nil
	}

	gwList := &ovnv1.VpcNatGatewayList{}
	if err := v.cache.List(ctx, gwList); err != nil {
		return err
	}

	syncGroup, syncPort := util.NatGwConntrackSyncGroup(gw), util.NatGwConntrackSyncPort(gw)
	for _, other := range gwList.Items {
		if other.Name == gw.Name || !other.Spec.ConntrackSync.Enabled || other.Spec.Subnet != gw.Spec.Subnet {
			continue
		}
		if util.NatGwConntrackSyncGroup(&other) == syncGroup && util.NatGwConntrackSyncPort(&other) == syncPort {
			return fmt.Errorf("NAT gateway %q already synchronizes conntrack entries over %s:%d on subnet %s, set another conntrackSync.multicastGroup or conntrackSync.port",
				other.Name, syncGroup, syncPort, gw.Spec.Subnet)
		}
	}

	return nil
}

// validateNatGwHAMode checks that ActiveBackup is only requested where a backup can take over.
func validateNatGwHAMode(gw *ovnv1.VpcNatGateway) error {
	if gw.Spec.HAMode != ovnv1.VpcNatGatewayHAModeActiveBackup {
		return nil
	}
	if !util.IsNatGwHAMode(gw) {
		return fmt.Errorf("haMode %s requires HA mode: NAT gateway %q has %d replica, set spec.replicas > 1",
			gw.Spec.HAMode, gw.Name, max(gw.Spec.Replicas, 1))
	}
	// With graceful restart, the BGP peers keep the routes of a failed active replica for the
	// restart time, which blackholes the EIPs while a backup already announces them.
	if gw.Spec.BgpSpeaker.Enabled && gw.Spec.BgpSpeaker.EnableGracefulRestart {
		return fmt.Errorf("haMode %s cannot be used with bgpSpeaker.enableGracefulRestart", gw.Spec.HAMode)
	}
	if gw.Spec.BgpSpeaker.Enabled && bgpSpeakerArgsEnableGracefulRestart(gw.Spec.BgpSpeaker.ExtraArgs) {
		return fmt.Errorf("haMode %s cannot be used with --graceful-restart in bgpSpeaker.extraArgs", gw.Spec.HAMode)
	}
	return nil
}

// bgpSpeakerArgsEnableGracefulRestart reports whether the speaker arguments enable graceful
// restart: the last --graceful-restart flag wins, as when the speaker parses them.
func bgpSpeakerArgsEnableGracefulRestart(args []string) bool {
	enabled := false
	for _, arg := range args {
		name, value, hasValue := strings.Cut(arg, "=")
		if name != "--graceful-restart" {
			continue
		}
		if !hasValue {
			enabled = true
			continue
		}
		// The speaker refuses an invalid value: count it as enabled to be safe
		parsed, err := strconv.ParseBool(value)
		enabled = err != nil || parsed
	}
	return enabled
}

func (v *ValidatingHook) getNatGwNamePrefix(ctx context.Context) (string, error) {
	cm := &corev1.ConfigMap{}
	cmKey := cli.ObjectKey{Namespace: metav1.NamespaceSystem, Name: util.VpcNatConfig}
	if err := v.cache.Get(ctx, cmKey, cm); err != nil {
		return "", err
	}

	prefix := strings.TrimSpace(cm.Data["natGwNamePrefix"])
	if prefix == "" {
		return util.VpcNatGwNameDefaultPrefix, nil
	}
	return prefix, nil
}

func (v *ValidatingHook) ValidateVpcNatGatewayConfig(ctx context.Context) error {
	cm := &corev1.ConfigMap{}
	cmKey := cli.ObjectKey{Namespace: metav1.NamespaceSystem, Name: util.VpcNatGatewayConfig}
	if err := v.cache.Get(ctx, cmKey, cm); err != nil {
		if k8serrors.IsNotFound(err) {
			return fmt.Errorf("configMap \"%s\" not configured", util.VpcNatGatewayConfig)
		}
		return err
	}

	if cm.Data["enable-vpc-nat-gw"] != "true" {
		err := fmt.Errorf("parameter \"enable-vpc-nat-gw\" in ConfigMap \"%s\" not true", util.VpcNatGatewayConfig)
		return err
	}

	return nil
}

func validateEipRef(ctx context.Context, reader cli.Reader, name string) error {
	eip := &ovnv1.IptablesEIP{}
	if err := reader.Get(ctx, cli.ObjectKey{Name: name}, eip); err != nil {
		return err
	}
	if !eip.DeletionTimestamp.IsZero() {
		return fmt.Errorf("eip %s is terminating", name)
	}
	return nil
}

func validateNatGwRef(ctx context.Context, reader cli.Reader, name string) error {
	gw := &ovnv1.VpcNatGateway{}
	if err := reader.Get(ctx, cli.ObjectKey{Name: name}, gw); err != nil {
		return err
	}
	if !gw.DeletionTimestamp.IsZero() {
		return fmt.Errorf("vpc nat gateway %s is terminating", name)
	}
	return nil
}

func validateQoSPolicyRef(ctx context.Context, reader cli.Reader, name string) error {
	if name == "" {
		return nil
	}
	qos := &ovnv1.QoSPolicy{}
	if err := reader.Get(ctx, cli.ObjectKey{Name: name}, qos); err != nil {
		return err
	}
	if !qos.DeletionTimestamp.IsZero() {
		return fmt.Errorf("qos policy %s is terminating", name)
	}
	return nil
}

// validateNewEipReferences validates the references a create or update introduces. Both
// references belong to the spec of the eip, and a reference the object already carried is not
// re-validated: its controller still has to refresh labels and status, and to clean up the data
// plane, while the referenced object terminates. oldEip is nil when the eip is created.
func (v *ValidatingHook) validateNewEipReferences(ctx context.Context, eip, oldEip *ovnv1.IptablesEIP) error {
	if oldEip == nil || oldEip.Spec.NatGwDp != eip.Spec.NatGwDp {
		if err := validateNatGwRef(ctx, v.cache, eip.Spec.NatGwDp); err != nil {
			return err
		}
	}
	if oldEip == nil || oldEip.Spec.QoSPolicy != eip.Spec.QoSPolicy {
		if err := validateQoSPolicyRef(ctx, v.cache, eip.Spec.QoSPolicy); err != nil {
			return err
		}
	}
	return nil
}

// validateNewRuleEipReferences is the DNAT/SNAT/FIP counterpart of validateNewEipReferences: it
// checks that the eip a rule starts referencing exists and that its gateway does too, since such a
// rule points at an eip by name and inherits its gateway. eipChanged is false when the rule keeps
// pointing at its eip. An empty name is not a reference either: only a share DNAT accounting record
// can reach this with no eip, which is exactly what a Service that stops serving its eip writes, and
// rejecting it would strand the Service with an identity it no longer declares.
func (v *ValidatingHook) validateNewRuleEipReferences(ctx context.Context, eipName string, eipChanged bool) error {
	if !eipChanged || eipName == "" {
		return nil
	}
	if err := validateEipRef(ctx, v.cache, eipName); err != nil {
		return err
	}
	eip := &ovnv1.IptablesEIP{}
	if err := v.cache.Get(ctx, cli.ObjectKey{Name: eipName}, eip); err != nil {
		return err
	}
	if eip.Spec.NatGwDp == "" {
		return nil
	}
	return validateNatGwRef(ctx, v.cache, eip.Spec.NatGwDp)
}

func (v *ValidatingHook) ValidateIptablesEIP(ctx context.Context, eip *ovnv1.IptablesEIP) error {
	if eip.Spec.NatGwDp == "" {
		return errors.New("parameter \"natGwDp\" cannot be empty")
	}

	subnet := &ovnv1.Subnet{}
	externalNetwork := util.GetExternalNetwork(eip.Spec.ExternalSubnet)
	key := cli.ObjectKey{Name: externalNetwork}
	if err := v.cache.Get(ctx, key, subnet); err != nil {
		return err
	}

	if eip.Spec.V4ip != "" {
		if net.ParseIP(eip.Spec.V4ip) == nil {
			return fmt.Errorf("v4ip %s is not a valid", eip.Spec.V4ip)
		}

		if !util.CIDRContainIP(subnet.Spec.CIDRBlock, eip.Spec.V4ip) {
			err := fmt.Errorf("the vip %s is not in the range of subnet \"%s\", cidr %v",
				eip.Spec.V4ip, subnet.Name, subnet.Spec.CIDRBlock)
			return err
		}
	}

	if eip.Spec.V6ip != "" {
		// v6 ip address can not use upper case
		if util.ContainsUppercase(eip.Spec.V6ip) {
			err := fmt.Errorf("eip %s v6 ip address %s can not contain upper case", eip.Name, eip.Spec.V6ip)
			return err
		}
		if net.ParseIP(eip.Spec.V6ip) == nil {
			err := fmt.Errorf("v6ip %s is not a valid", eip.Spec.V6ip)
			return err
		}

		if !util.CIDRContainIP(subnet.Spec.CIDRBlock, eip.Spec.V6ip) {
			err := fmt.Errorf("the vip %s is not in the range of subnet \"%s\", cidr %v",
				eip.Spec.V6ip, subnet.Name, subnet.Spec.CIDRBlock)
			return err
		}
	}

	return nil
}

// sameDnatIdentitySpec mirrors the controller's identity rule: an EIP is the identity whenever
// either side has one, otherwise the ClusterIP is. It is duplicated here because the webhook must
// reject a conflicting rule before it is created.
func sameDnatIdentitySpec(a, b *ovnv1.IptablesDnatRuleSpec) bool {
	if a.EIP != "" || b.EIP != "" {
		return a.EIP == b.EIP
	}
	return a.ClusterIP == b.ClusterIP
}

func (v *ValidatingHook) ValidateIptablesDnat(ctx context.Context, dnat *ovnv1.IptablesDnatRule) error {
	// A rule addresses at least one VIP. An EIP is the public one (allocated by the EIP and bound
	// on the external interface), a ClusterIP is the internal one (held on lo). A Service handled
	// by the nftable LB service feature carries both on one rule, its ingress IP and its ClusterIP
	// aligned on the same identity; a ClusterIP Service only carries the ClusterIP.
	if dnat.Spec.EIP == "" && dnat.Spec.ClusterIP == "" {
		return errors.New(`parameter "eip" or "clusterIP" cannot be empty`)
	}

	var eip *ovnv1.IptablesEIP
	if dnat.Spec.EIP != "" {
		eip = &ovnv1.IptablesEIP{}
		key := cli.ObjectKey{Name: dnat.Spec.EIP}
		if err := v.cache.Get(ctx, key, eip); err != nil {
			return err
		}
		gateway := dnat.Labels[util.VpcNatGatewayNameLabel]
		if gateway != "" && eip.Spec.NatGwDp != "" && gateway != eip.Spec.NatGwDp {
			return fmt.Errorf("dnat %q: gateway label %q does not serve eip %q (natGwDp %q)",
				dnat.Name, gateway, dnat.Spec.EIP, eip.Spec.NatGwDp)
		}
	} else {
		// Without an eip the gateway comes from the controller-owned label, and the internal VIP
		// flow only exists for Service share records.
		gateway := dnat.Labels[util.VpcNatGatewayNameLabel]
		if gateway == "" {
			return fmt.Errorf("dnat %q: gateway label is required with clusterIP when there is no eip", dnat.Name)
		}
		if err := validateNatGwRef(ctx, v.cache, gateway); err != nil {
			return err
		}
	}
	if dnat.Spec.ClusterIP != "" {
		if net.ParseIP(dnat.Spec.ClusterIP) == nil || util.CheckProtocol(dnat.Spec.ClusterIP) != ovnv1.ProtocolIPv4 {
			return fmt.Errorf("dnat %q: clusterIP %q must be an IPv4 address", dnat.Name, dnat.Spec.ClusterIP)
		}
		if dnat.Spec.Type != ovnv1.DnatRuleTypeShare {
			return fmt.Errorf("dnat %q: clusterIP requires type=%s", dnat.Name, ovnv1.DnatRuleTypeShare)
		}
	}
	if dnat.Spec.ExternalPort == "" {
		return errors.New("parameter \"externalPort\" cannot be empty")
	}

	if dnat.Spec.InternalPort == "" {
		return errors.New("parameter \"internalPort\" cannot be empty")
	}

	if err := util.ValidateCanonicalPort(dnat.Spec.ExternalPort); err != nil {
		return fmt.Errorf("externalPort %s is not a valid port: %w", dnat.Spec.ExternalPort, err)
	}

	if err := util.ValidateCanonicalPort(dnat.Spec.InternalPort); err != nil {
		return fmt.Errorf("internalPort %s is not a valid port: %w", dnat.Spec.InternalPort, err)
	}

	if net.ParseIP(dnat.Spec.InternalIP) == nil {
		err := fmt.Errorf("internalIP %s is not a valid ip", dnat.Spec.InternalIP)
		return err
	}

	if dnat.Spec.Protocol != "tcp" && dnat.Spec.Protocol != "udp" {
		err := fmt.Errorf("invalid iptable protocol: %s,supported params: \"tcp\", \"udp\"", dnat.Spec.Protocol)
		return err
	}

	// Default type to Exclusive if empty
	dnatType := dnat.Spec.Type
	if dnatType == "" {
		dnatType = ovnv1.DnatRuleTypeExclusive
	}

	// Share type DNAT is implemented with IPv4-only nft rules (ip daddr / ip saddr).
	// Reject it for a v6-only EIP. EIPs that are still being allocated (both addresses
	// empty) are allowed here; the controller requeues until the IPv4 address is ready.
	if eip != nil && dnatType == ovnv1.DnatRuleTypeShare && eip.Spec.V4ip == "" && eip.Spec.V6ip != "" {
		return fmt.Errorf("dnat %q cannot use type=share: EIP %q is IPv6-only, share dnat only supports IPv4", dnat.Name, dnat.Spec.EIP)
	}

	// Validate client-IP session affinity fields.
	switch dnat.Spec.SessionAffinity {
	case ovnv1.DnatSessionAffinityNone:
		// none: timeout must not be set
		if dnat.Spec.SessionAffinityTimeoutSeconds != 0 {
			return fmt.Errorf("dnat %q sets sessionAffinityTimeoutSeconds but sessionAffinity is not ClientIP", dnat.Name)
		}
	case ovnv1.DnatSessionAffinityClientIP:
		if dnatType != ovnv1.DnatRuleTypeShare {
			return fmt.Errorf("dnat %q cannot use sessionAffinity=ClientIP: it is only supported for type=share", dnat.Name)
		}
		if dnat.Spec.SessionAffinityTimeoutSeconds < 0 || dnat.Spec.SessionAffinityTimeoutSeconds > 86400 {
			return fmt.Errorf("dnat %q sessionAffinityTimeoutSeconds %d is out of range [0, 86400]", dnat.Name, dnat.Spec.SessionAffinityTimeoutSeconds)
		}
	default:
		return fmt.Errorf("dnat %q has invalid sessionAffinity %q, supported values: \"\", \"ClientIP\"", dnat.Name, dnat.Spec.SessionAffinity)
	}

	// Check type conflict with existing DNAT rules sharing the same identity. The identity is the
	// VIP the rule addresses, whichever flow it belongs to.
	gwName := dnat.Labels[util.VpcNatGatewayNameLabel]
	if eip != nil {
		gwName = eip.Spec.NatGwDp
	}
	if gwName != "" {
		dnatList := &ovnv1.IptablesDnatRuleList{}
		if err := v.cache.List(ctx, dnatList, cli.MatchingLabels{
			util.VpcNatGatewayNameLabel: gwName,
		}); err != nil {
			return fmt.Errorf("failed to list iptables DNAT rules: %w", err)
		}

		for _, existing := range dnatList.Items {
			// Skip self (for update hooks)
			if existing.Name == dnat.Name {
				continue
			}
			// Only check same identity (VIP + Protocol)
			if !sameDnatIdentitySpec(&existing.Spec, &dnat.Spec) ||
				strings.ToLower(existing.Spec.Protocol) != dnat.Spec.Protocol || canonicalPort(existing.Spec.ExternalPort) != dnat.Spec.ExternalPort {
				continue
			}

			existingType := existing.Spec.Type
			if existingType == "" {
				existingType = ovnv1.DnatRuleTypeExclusive
			}

			// Both must be Share type to coexist
			if dnatType != ovnv1.DnatRuleTypeShare || existingType != ovnv1.DnatRuleTypeShare {
				return fmt.Errorf("dnat %q (type=%s) conflicts with existing dnat %q (type=%s) sharing the same identity (eip=%s, port=%s, protocol=%s): both must be type=share to coexist",
					dnat.Name, dnatType, existing.Name, existingType,
					dnat.Spec.EIP, dnat.Spec.ExternalPort, dnat.Spec.Protocol)
			}
		}
	}

	// Check FIP/DNAT exclusivity: FIP claims all traffic to the EIP (EXCLUSIVE_DNAT),
	// which shadows any port-specific DNAT rules (SHARED_DNAT) for the same EIP. A ClusterIP
	// rule has no EIP, so the FIP plane cannot shadow it.
	if eip != nil && eip.Status.IP != "" {
		fipList := &ovnv1.IptablesFIPRuleList{}
		if err := v.cache.List(ctx, fipList, cli.MatchingLabels{util.EipUIDLabel: string(eip.UID)}); err != nil {
			return fmt.Errorf("failed to list iptables FIP rules: %w", err)
		}
		if len(fipList.Items) != 0 {
			return fmt.Errorf("EIP %q is already used by FIP rule %q; floating IP requires exclusive use of the EIP (FIP matches all traffic, shadowing port-specific DNAT rules)", dnat.Spec.EIP, fipList.Items[0].Name)
		}
	}

	return nil
}

// nftableLbSvcOwnerLabels are controller-owned accounting metadata. They identify which Service
// produced a record; records themselves never aggregate or write data-plane state.
var nftableLbSvcOwnerLabels = []string{
	util.NftableLbSvcNsLabel,
	util.NftableLbSvcNameLabel,
	util.NftableLbSvcUIDLabel,
	util.NftableLbSvcRecordLabel,
}

func (v *ValidatingHook) validateNftableLbOwnerLabels(req admission.Request, oldLabels, newLabels map[string]string) error {
	// An empty identity disables the check: it is the escape hatch for a deployment whose
	// controller authenticates as a user this webhook cannot be told about.
	if v.controllerUserName == "" || req.UserInfo.Username == v.controllerUserName {
		return nil
	}
	for _, key := range nftableLbSvcOwnerLabels {
		if oldLabels[key] != newLabels[key] {
			return fmt.Errorf("label %q is owned by the kube-ovn controller and cannot be set by %q", key, req.UserInfo.Username)
		}
	}
	return nil
}

func (v *ValidatingHook) ValidateIptablesSnat(ctx context.Context, snat *ovnv1.IptablesSnatRule) error {
	if snat.Spec.EIP == "" {
		return errors.New("parameter \"eip\" cannot be empty")
	}
	eip := &ovnv1.IptablesEIP{}
	key := cli.ObjectKey{Name: snat.Spec.EIP}
	if err := v.cache.Get(ctx, key, eip); err != nil {
		return err
	}
	// The controller accepts a bare host address and normalizes it to a /32 prefix
	// (normalizeSnatInternalCIDR), which is what makes a per-host SNAT rule expressible. Admission
	// has to accept the same input, otherwise it forbids a shape the data plane implements.
	internalCIDR := snat.Spec.InternalCIDR
	if !strings.Contains(internalCIDR, "/") && util.CheckProtocol(internalCIDR) == ovnv1.ProtocolIPv4 {
		internalCIDR += "/32"
	}
	if err := util.CheckCidrs(internalCIDR); err != nil {
		return fmt.Errorf("invalid cidr %s", snat.Spec.InternalCIDR)
	}

	return nil
}

func (v *ValidatingHook) ValidateIptablesFip(ctx context.Context, fip *ovnv1.IptablesFIPRule) error {
	if fip.Spec.EIP == "" {
		err := errors.New("parameter \"eip\" cannot be empty")
		return err
	}
	eip := &ovnv1.IptablesEIP{}
	key := cli.ObjectKey{Name: fip.Spec.EIP}
	if err := v.cache.Get(ctx, key, eip); err != nil {
		return err
	}
	if net.ParseIP(fip.Spec.InternalIP) == nil {
		err := fmt.Errorf("internalIP %s is not a valid", fip.Spec.InternalIP)
		return err
	}

	// Check FIP/DNAT exclusivity: FIP claims all traffic to the EIP (EXCLUSIVE_DNAT),
	// which shadows any port-specific DNAT rules (SHARED_DNAT) for the same EIP. A ClusterIP
	// rule has no EIP, so the FIP plane cannot shadow it.
	if eip != nil && eip.Status.IP != "" {
		dnatList := &ovnv1.IptablesDnatRuleList{}
		if err := v.cache.List(ctx, dnatList, cli.MatchingLabels{util.EipUIDLabel: string(eip.UID)}); err != nil {
			return fmt.Errorf("failed to list iptables DNAT rules: %w", err)
		}
		if len(dnatList.Items) != 0 {
			return fmt.Errorf("EIP %q is already used by DNAT rule %q; floating IP requires exclusive use of the EIP (FIP matches all traffic, shadowing port-specific DNAT rules)", fip.Spec.EIP, dnatList.Items[0].Name)
		}
	}

	return nil
}
