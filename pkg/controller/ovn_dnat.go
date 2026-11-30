package controller

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"slices"
	"strings"

	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnnb"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func (c *Controller) enqueueAddOvnDnatRule(obj any) {
	dnat := obj.(*kubeovnv1.OvnDnatRule)
	key := cache.MetaObjectToName(dnat).String()
	// A terminating object reconciles via the update queue for cleanup (handleAdd skips it; resync=0).
	if enqueueUpdateIfTerminatingWithFinalizer(c.updateOvnDnatRuleQueue, key, "ovn dnat", dnat.DeletionTimestamp, dnat.GetFinalizers()) {
		return
	}
	klog.Infof("enqueue add ovn dnat %s", key)
	c.addOvnDnatRuleQueue.Add(key)
}

func (c *Controller) enqueueUpdateOvnDnatRule(oldObj, newObj any) {
	newDnat := newObj.(*kubeovnv1.OvnDnatRule)
	key := cache.MetaObjectToName(newDnat).String()
	if enqueueUpdateIfTerminatingWithFinalizer(c.updateOvnDnatRuleQueue, key, "ovn dnat", newDnat.DeletionTimestamp, newDnat.GetFinalizers()) {
		return
	}
	oldDnat := oldObj.(*kubeovnv1.OvnDnatRule)
	if oldDnat.Spec.OvnEip != newDnat.Spec.OvnEip {
		c.resetOvnEipQueue.Add(oldDnat.Spec.OvnEip)
	}

	if oldDnat.Spec.OvnEip != newDnat.Spec.OvnEip ||
		oldDnat.Spec.Protocol != newDnat.Spec.Protocol ||
		oldDnat.Spec.IPName != newDnat.Spec.IPName ||
		oldDnat.Spec.InternalPort != newDnat.Spec.InternalPort ||
		oldDnat.Spec.ExternalPort != newDnat.Spec.ExternalPort {
		klog.Infof("enqueue update dnat %s", key)
		c.updateOvnDnatRuleQueue.Add(key)
	}
}

func (c *Controller) enqueueDelOvnDnatRule(obj any) {
	var dnat *kubeovnv1.OvnDnatRule
	switch t := obj.(type) {
	case *kubeovnv1.OvnDnatRule:
		dnat = t
	case cache.DeletedFinalStateUnknown:
		d, ok := t.Obj.(*kubeovnv1.OvnDnatRule)
		if !ok {
			klog.Warningf("unexpected object type: %T", t.Obj)
			return
		}
		dnat = d
	default:
		klog.Warningf("unexpected type: %T", obj)
		return
	}

	key := cache.MetaObjectToName(dnat).String()
	klog.Infof("enqueue delete ovn dnat %s", key)
	c.delOvnDnatRuleQueue.Add(key)
}

func (c *Controller) handleAddOvnDnatRule(key string) error {
	cachedDnat, err := c.ovnDnatRulesLister.Get(key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		return err
	}

	if cachedDnat.Status.Ready && (cachedDnat.Status.V4Ip != "" || cachedDnat.Status.V6Ip != "") {
		// backfill ct_flush for existing UDP DNAT load balancers
		if strings.EqualFold(cachedDnat.Spec.Protocol, "udp") {
			if err = c.setLoadBalancerCtFlush(cachedDnat.Name, true); err != nil {
				klog.Errorf("failed to set ct_flush for load balancer %s: %v", cachedDnat.Name, err)
				return err
			}
		}
		return nil
	}
	klog.Infof("handle add dnat %s", key)
	// check eip
	eipName := cachedDnat.Spec.OvnEip
	if eipName == "" {
		err := fmt.Errorf("failed to create dnat %s, should set eip", cachedDnat.Name)
		klog.Error(err)
		return err
	}
	cachedEip, err := c.GetOvnEip(eipName)
	if err != nil {
		klog.Errorf("failed to get eip, %v", err)
		return err
	}
	if cachedEip.Spec.Type == util.OvnEipTypeLSP {
		// LSP-backed EIPs cannot be used by NAT.
		err = fmt.Errorf("ovn nat %s can not use type %s eip %s", key, util.OvnEipTypeLSP, eipName)
		klog.Error(err)
		return err
	}

	var v4Eip, v6Eip, internalV4Ip, internalV6Ip, subnetName, vpcName, ipName string
	v4Eip = cachedEip.Status.V4Ip
	v6Eip = cachedEip.Status.V6Ip
	if v4Eip == "" && v6Eip == "" {
		err := fmt.Errorf("failed to dnat %s, eip %s has no ip", cachedDnat.Name, eipName)
		klog.Error(err)
		return err
	}
	vpcName = cachedDnat.Spec.Vpc
	internalV4Ip = cachedDnat.Spec.V4Ip
	internalV6Ip = cachedDnat.Spec.V6Ip
	ipName = cachedDnat.Spec.IPName
	if ipName != "" {
		if cachedDnat.Spec.IPType == util.Vip {
			internalVip, err := c.virtualIpsLister.Get(cachedDnat.Spec.IPName)
			if err != nil {
				klog.Errorf("failed to get vip %s, %v", cachedDnat.Spec.IPName, err)
				return err
			}
			internalV4Ip = internalVip.Status.V4ip
			internalV6Ip = internalVip.Status.V6ip
			subnetName = internalVip.Spec.Subnet
		} else {
			internalIP, err := c.ipsLister.Get(cachedDnat.Spec.IPName)
			if err != nil {
				klog.Errorf("failed to get ip %s, %v", cachedDnat.Spec.IPName, err)
				return err
			}
			internalV4Ip = internalIP.Spec.V4IPAddress
			internalV6Ip = internalIP.Spec.V6IPAddress
			subnetName = internalIP.Spec.Subnet
		}
		subnet, err := c.subnetsLister.Get(subnetName)
		if err != nil {
			klog.Errorf("failed to get vpc subnet %s, %v", subnetName, err)
			return err
		}
		vpcName = subnet.Spec.Vpc
	}
	if internalV4Ip == "" && internalV6Ip == "" {
		err := fmt.Errorf("failed to create dnat %s, no internal ip", cachedDnat.Name)
		klog.Error(err)
		return err
	}
	if v4Eip == "" && v6Eip == "" {
		err := fmt.Errorf("failed to create dnat %s, no eip", cachedDnat.Name)
		klog.Error(err)
		return err
	}
	if vpcName == "" {
		err := fmt.Errorf("failed to create dnat %s, no vpc", cachedDnat.Name)
		klog.Error(err)
		return err
	}

	var externalPort, internalPort, protocol string
	externalPort = cachedDnat.Spec.ExternalPort
	internalPort = cachedDnat.Spec.InternalPort
	protocol = cachedDnat.Spec.Protocol
	if externalPort == "" {
		err := fmt.Errorf("failed to create dnat %s, no external port", cachedDnat.Name)
		klog.Error(err)
		return err
	}
	if err := c.checkEipPortConflict(eipName, cachedDnat.Spec.ExternalPort, cachedDnat.Spec.Protocol, "", cachedDnat); err != nil {
		klog.Errorf("failed to create dnat %s, %v", cachedDnat.Name, err)
		return err
	}
	if internalPort == "" {
		err := fmt.Errorf("failed to create dnat %s, no internal port", cachedDnat.Name)
		klog.Error(err)
		return err
	}
	if protocol == "" {
		err := fmt.Errorf("failed to create dnat %s, no protocol", cachedDnat.Name)
		klog.Error(err)
		return err
	}

	if internalV4Ip != "" && v4Eip != "" {
		if err = c.AddDnatRule(vpcName, cachedDnat.Name, v4Eip, internalV4Ip, externalPort, internalPort, protocol); err != nil {
			klog.Errorf("failed to create v4 dnat, %v", err)
			return err
		}
	}
	if internalV6Ip != "" && v6Eip != "" {
		if err = c.AddDnatRule(vpcName, cachedDnat.Name, v6Eip, internalV6Ip, externalPort, internalPort, protocol); err != nil {
			klog.Errorf("failed to create v6 dnat, %v", err)
			return err
		}
	}
	if err = c.patchOvnDnatStatus(key, vpcName, v4Eip, v6Eip, internalV4Ip, internalV6Ip, false); err != nil {
		klog.Errorf("failed to record nat status for dnat %s, %v", key, err)
		return err
	}
	if err := c.handleAddOvnDnatFinalizer(cachedDnat); err != nil {
		klog.Errorf("failed to add finalizer for ovn dnat %s, %v", cachedDnat.Name, err)
		return err
	}
	// patch dnat eip relationship
	if err = c.natLabelAndAnnoOvnEip(eipName, cachedDnat.Name, vpcName); err != nil {
		klog.Errorf("failed to label dnat '%s' in eip %s, %v", cachedDnat.Name, eipName, err)
		return err
	}
	if err = c.patchOvnDnatAnnotations(key, eipName); err != nil {
		klog.Errorf("failed to update annotations for dnat %s, %v", key, err)
		return err
	}
	if err = c.patchOvnDnatStatus(key, vpcName, v4Eip, v6Eip, internalV4Ip, internalV6Ip, true); err != nil {
		klog.Errorf("failed to patch status for dnat %s, %v", key, err)
		return err
	}
	if err = c.patchOvnEipStatus(eipName, true); err != nil {
		klog.Errorf("failed to patch status for eip %s, %v", key, err)
		return err
	}

	return nil
}

func (c *Controller) handleDelOvnDnatRule(key string) error {
	klog.Infof("handle delete ovn dnat %s", key)
	cachedDnat, err := c.ovnDnatRulesLister.Get(key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		return err
	}
	if err := c.deleteDnatLoadBalancer(cachedDnat); err != nil {
		return err
	}
	if err = c.handleDelOvnDnatFinalizer(cachedDnat); err != nil {
		klog.Errorf("failed to remove finalizer for ovn dnat %s, %v", cachedDnat.Name, err)
		return err
	}
	if cachedDnat.Spec.OvnEip != "" {
		c.resetOvnEipQueue.Add(cachedDnat.Spec.OvnEip)
	}
	return nil
}

func (c *Controller) handleUpdateOvnDnatRule(key string) error {
	cachedDnat, err := c.ovnDnatRulesLister.Get(key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		return err
	}

	// Handle deletion first (for DNATs with finalizers)
	if !cachedDnat.DeletionTimestamp.IsZero() {
		klog.Infof("handle deleting ovn dnat %s", key)
		if err := c.deleteDnatLoadBalancer(cachedDnat); err != nil {
			return err
		}

		// Remove finalizer
		if err = c.handleDelOvnDnatFinalizer(cachedDnat); err != nil {
			klog.Errorf("failed to remove finalizer for ovn dnat %s, %v", cachedDnat.Name, err)
			return err
		}

		// Reset eip
		if cachedDnat.Spec.OvnEip != "" {
			c.resetOvnEipQueue.Add(cachedDnat.Spec.OvnEip)
		}
		return nil
	}

	if !cachedDnat.Status.Ready {
		// create dnat only in add process, just check to error out here
		klog.Infof("wait ovn dnat %s to be ready only in the handle add process", cachedDnat.Name)
		return nil
	}
	klog.Infof("handle update dnat %s", key)
	// check eip
	eipName := cachedDnat.Spec.OvnEip
	if eipName == "" {
		err := fmt.Errorf("failed to create dnat %s, should set eip", cachedDnat.Name)
		klog.Error(err)
		return err
	}
	cachedEip, err := c.GetOvnEip(eipName)
	if err != nil {
		klog.Errorf("failed to get eip, %v", err)
		return err
	}
	if cachedEip.Spec.Type == util.OvnEipTypeLSP {
		// LSP-backed EIPs cannot be used by NAT.
		err = fmt.Errorf("ovn nat %s can not use type %s eip %s", key, util.OvnEipTypeLSP, eipName)
		klog.Error(err)
		return err
	}
	var v4Eip, v6Eip, internalV4Ip, internalV6Ip, subnetName, vpcName, ipName string
	v4Eip = cachedEip.Status.V4Ip
	v6Eip = cachedEip.Status.V6Ip
	if v4Eip == "" && v6Eip == "" {
		err := fmt.Errorf("failed to update dnat %s, eip %s has no ip", cachedDnat.Name, eipName)
		klog.Error(err)
		return err
	}
	vpcName = cachedDnat.Spec.Vpc
	internalV4Ip = cachedDnat.Spec.V4Ip
	internalV6Ip = cachedDnat.Spec.V6Ip
	ipName = cachedDnat.Spec.IPName
	if ipName != "" {
		if cachedDnat.Spec.IPType == util.Vip {
			internalVip, err := c.virtualIpsLister.Get(cachedDnat.Spec.IPName)
			if err != nil {
				klog.Errorf("failed to get vip %s, %v", cachedDnat.Spec.IPName, err)
				return err
			}
			internalV4Ip = internalVip.Status.V4ip
			internalV6Ip = internalVip.Status.V6ip
			subnetName = internalVip.Spec.Subnet
		} else {
			internalIP, err := c.ipsLister.Get(cachedDnat.Spec.IPName)
			if err != nil {
				klog.Errorf("failed to get ip %s, %v", cachedDnat.Spec.IPName, err)
				return err
			}
			internalV4Ip = internalIP.Spec.V4IPAddress
			internalV6Ip = internalIP.Spec.V6IPAddress
			subnetName = internalIP.Spec.Subnet
		}
		subnet, err := c.subnetsLister.Get(subnetName)
		if err != nil {
			klog.Errorf("failed to get vpc subnet %s, %v", subnetName, err)
			return err
		}
		vpcName = subnet.Spec.Vpc
	}
	// not support chang
	if cachedDnat.Spec.ExternalPort != cachedDnat.Status.ExternalPort {
		err := fmt.Errorf("not support change external port for dnat %s", cachedDnat.Name)
		klog.Error(err)
		return err
	}
	if cachedDnat.Spec.InternalPort != cachedDnat.Status.InternalPort {
		err := fmt.Errorf("not support change internal port for dnat %s", cachedDnat.Name)
		klog.Error(err)
		return err
	}
	if cachedDnat.Spec.Protocol != cachedDnat.Status.Protocol {
		err := fmt.Errorf("not support change protocol for dnat %s", cachedDnat.Name)
		klog.Error(err)
		return err
	}
	if v4Eip != cachedDnat.Status.V4Eip || v6Eip != cachedDnat.Status.V6Eip {
		err := fmt.Errorf("not support change eip for dnat %s", cachedDnat.Name)
		klog.Error(err)
		return err
	}
	if internalV4Ip != cachedDnat.Status.V4Ip || internalV6Ip != cachedDnat.Status.V6Ip {
		err := fmt.Errorf("not support change internal ip for dnat %s", cachedDnat.Name)
		klog.Error(err)
		return err
	}
	if vpcName != cachedDnat.Status.Vpc {
		err := fmt.Errorf("not support change vpc for dnat %s", cachedDnat.Name)
		klog.Error(err)
		return err
	}
	if cachedDnat.Spec.InternalPort != cachedDnat.Status.InternalPort {
		err := fmt.Errorf("not support change internal port for dnat %s", cachedDnat.Name)
		klog.Error(err)
		return err
	}
	if cachedDnat.Spec.ExternalPort != cachedDnat.Status.ExternalPort {
		err := fmt.Errorf("not support change external port for dnat %s", cachedDnat.Name)
		klog.Error(err)
		return err
	}
	if err := c.checkEipPortConflict(eipName, cachedDnat.Spec.ExternalPort, cachedDnat.Spec.Protocol, "", cachedDnat); err != nil {
		klog.Errorf("failed to update dnat %s, %v", cachedDnat.Name, err)
		return err
	}
	return nil
}

func (c *Controller) patchOvnDnatAnnotations(key, eipName string) error {
	var (
		oriDnat, dnat *kubeovnv1.OvnDnatRule
		err           error
	)

	if oriDnat, err = c.ovnDnatRulesLister.Get(key); err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		return err
	}
	dnat = oriDnat.DeepCopy()

	var (
		needUpdateAnno bool
		op             string
	)

	if len(dnat.Annotations) == 0 {
		op = "add"
		dnat.Annotations = map[string]string{
			util.VpcEipAnnotation: eipName,
		}
		needUpdateAnno = true
	}
	if dnat.Annotations[util.VpcEipAnnotation] != eipName {
		op = "replace"
		dnat.Annotations[util.VpcEipAnnotation] = eipName
		needUpdateAnno = true
	}
	if needUpdateAnno {
		patchPayloadTemplate := `[{ "op": "%s", "path": "/metadata/annotations", "value": %s }]`
		raw, _ := json.Marshal(dnat.Annotations)
		patchPayload := fmt.Sprintf(patchPayloadTemplate, op, raw)
		_, err := c.config.KubeOvnClient.KubeovnV1().OvnDnatRules().Patch(context.Background(), dnat.Name, types.JSONPatchType, []byte(patchPayload), metav1.PatchOptions{})
		if err != nil {
			klog.Errorf("failed to patch annotation for ovn dnat %s, %v", dnat.Name, err)
			return err
		}
	}
	return nil
}

func (c *Controller) patchOvnDnatStatus(key, vpcName, v4Eip, v6Eip, internalV4Ip, internalV6Ip string, ready bool) error {
	var (
		oriDnat, dnat *kubeovnv1.OvnDnatRule
		err           error
	)
	if oriDnat, err = c.ovnDnatRulesLister.Get(key); err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		return err
	}
	dnat = oriDnat.DeepCopy()
	var (
		needUpdateLabel = false
		changed         bool
		op              string
	)

	if len(dnat.Labels) == 0 {
		op = "add"
		needUpdateLabel = true
		dnat.Labels = map[string]string{
			util.EipV4IpLabel: v4Eip,
			util.EipV6IpLabel: util.IPv6ToLabelValue(v6Eip),
		}
	} else if dnat.Labels[util.EipV4IpLabel] != v4Eip || dnat.Labels[util.EipV6IpLabel] != util.IPv6ToLabelValue(v6Eip) {
		op = "replace"
		needUpdateLabel = true
		dnat.Labels[util.EipV4IpLabel] = v4Eip
		dnat.Labels[util.EipV6IpLabel] = util.IPv6ToLabelValue(v6Eip)
	}
	if needUpdateLabel {
		patchPayloadTemplate := `[{ "op": "%s", "path": "/metadata/labels", "value": %s }]`
		raw, _ := json.Marshal(dnat.Labels)
		patchPayload := fmt.Sprintf(patchPayloadTemplate, op, raw)
		if _, err := c.config.KubeOvnClient.KubeovnV1().OvnDnatRules().Patch(context.Background(), dnat.Name,
			types.JSONPatchType, []byte(patchPayload), metav1.PatchOptions{}); err != nil {
			klog.Errorf("failed to patch label for ovn dnat %s, %v", dnat.Name, err)
			return err
		}
	}

	if dnat.Status.Ready != ready {
		dnat.Status.Ready = ready
		changed = true
	}
	if vpcName != "" && dnat.Status.Vpc != vpcName {
		dnat.Status.Vpc = vpcName
		changed = true
	}
	if v4Eip != "" && dnat.Status.V4Eip != v4Eip {
		dnat.Status.V4Eip = v4Eip
		changed = true
	}
	if v6Eip != "" && dnat.Status.V6Eip != v6Eip {
		dnat.Status.V6Eip = v6Eip
		changed = true
	}
	if internalV4Ip != "" && dnat.Status.V4Ip != internalV4Ip {
		dnat.Status.V4Ip = internalV4Ip
		changed = true
	}
	if internalV6Ip != "" && dnat.Status.V6Ip != internalV6Ip {
		dnat.Status.V6Ip = internalV6Ip
		changed = true
	}
	if ready && dnat.Spec.Protocol != "" && dnat.Status.Protocol != dnat.Spec.Protocol {
		dnat.Status.Protocol = dnat.Spec.Protocol
		changed = true
	}
	if ready && dnat.Spec.IPName != "" && dnat.Spec.IPName != dnat.Status.IPName {
		dnat.Status.IPName = dnat.Spec.IPName
		changed = true
	}
	if ready && dnat.Spec.InternalPort != "" && dnat.Status.InternalPort != dnat.Spec.InternalPort {
		dnat.Status.InternalPort = dnat.Spec.InternalPort
		changed = true
	}
	if dnat.Spec.ExternalPort != "" && dnat.Status.ExternalPort != dnat.Spec.ExternalPort {
		dnat.Status.ExternalPort = dnat.Spec.ExternalPort
		changed = true
	}

	if changed {
		bytes, err := dnat.Status.Bytes()
		if err != nil {
			klog.Error(err)
			return err
		}
		if _, err = c.config.KubeOvnClient.KubeovnV1().OvnDnatRules().Patch(context.Background(), dnat.Name,
			types.MergePatchType, bytes, metav1.PatchOptions{}, "status"); err != nil {
			klog.Errorf("failed to patch dnat %s, %v", dnat.Name, err)
			return err
		}
	}
	return nil
}

func (c *Controller) AddDnatRule(vpcName, dnatName, externalIP, internalIP, externalPort, internalPort, protocol string) error {
	var (
		externalEndpoint = net.JoinHostPort(externalIP, externalPort)
		internalEndpoint = net.JoinHostPort(internalIP, internalPort)
		err              error
	)

	if err = c.createLoadBalancer(dnatName, protocol); err != nil {
		klog.Errorf("create loadBalancer %s: %v", dnatName, err)
		return err
	}

	if strings.EqualFold(protocol, "udp") {
		if err = c.setLoadBalancerCtFlush(dnatName, true); err != nil {
			klog.Errorf("failed to set ct_flush for load balancer %s: %v", dnatName, err)
			return err
		}
	}

	if err = c.addLoadBalancerVIP(dnatName, externalEndpoint, internalEndpoint); err != nil {
		klog.Errorf("add vip %s with backends %s to LB %s: %v", externalEndpoint, internalEndpoint, dnatName, err)
		return err
	}

	if err = c.updateLogicalRouterLoadBalancers(vpcName, ovsdb.MutateOperationInsert, dnatName); err != nil {
		klog.Errorf("add lb %s to vpc %s: %v", dnatName, vpcName, err)
		return err
	}
	return nil
}

func (c *Controller) deleteDnatLoadBalancer(dnat *kubeovnv1.OvnDnatRule) error {
	lb, err := c.getLoadBalancer(dnat.Name, true)
	if err != nil {
		return fmt.Errorf("get load balancer for ovn dnat %s: %w", dnat.Name, err)
	}
	byName := ovsdb.NewCondition("name", ovsdb.ConditionEqual, dnat.Name)
	if lb == nil {
		// A cache miss can also precede the monitor update for a newly created row.
		return c.transactDnatCleanup(dnat.Name, ovsdb.Operation{
			Op: ovsdb.OperationWait, Table: ovnnb.LoadBalancerTable, Timeout: new(0),
			Where: []ovsdb.Condition{byName}, Columns: []string{"_uuid"},
			Until: string(ovsdb.WaitConditionEqual), Rows: []ovsdb.Row{},
		})
	}

	vendor := lb.ExternalIDs["vendor"]
	managed := vendor == util.CniTypeName
	if vendor != "" && !managed {
		return nil
	}

	needsOwnershipProof := !managed || dnat.Status.Vpc == ""
	emptyRowOwned := !needsOwnershipProof
	var ops []ovsdb.Operation
	vipsToRemove := make(map[string]string)
	if len(lb.Vips) != 0 {
		ruleVIPs, err := c.dnatCleanupVIPs(dnat)
		if err != nil {
			return err
		}
		for vip, target := range ruleVIPs {
			if current, ok := lb.Vips[vip]; ok && ((!needsOwnershipProof && target.applied) || (target.backend != "" && current == target.backend)) {
				vipsToRemove[vip] = current
			}
		}
	} else if needsOwnershipProof {
		// An empty row without the vendor or applied VPC needs evidence from the rule's router.
		ops, emptyRowOwned, err = c.dnatRouterAttachmentGuard(dnat, lb)
		if err != nil {
			return err
		}
	}

	deleteRow := len(vipsToRemove) == len(lb.Vips) && (len(lb.Vips) != 0 || emptyRowOwned)
	cleanup, err := dnatLoadBalancerCleanupOps(lb, vipsToRemove, byName, deleteRow)
	if err != nil {
		return err
	}
	if err := c.transactDnatCleanup(dnat.Name, append(ops, cleanup...)...); err != nil {
		return err
	}
	if len(lb.Vips) == 0 && !emptyRowOwned {
		klog.Warningf("preserving empty load balancer %s: could not verify ownership by ovn dnat %s", lb.UUID, dnat.Name)
	}
	return nil
}

func (c *Controller) dnatRouterAttachmentGuard(dnat *kubeovnv1.OvnDnatRule, lb *ovnnb.LoadBalancer) ([]ovsdb.Operation, bool, error) {
	vpc := cmp.Or(dnat.Status.Vpc, dnat.Spec.Vpc)
	protocol := cmp.Or(dnat.Status.Protocol, dnat.Spec.Protocol)
	if vpc == "" || protocol == "" || lb.Protocol == nil || !strings.EqualFold(protocol, *lb.Protocol) {
		return nil, false, nil
	}
	router, err := c.getLogicalRouter(vpc, true)
	if err != nil {
		return nil, false, err
	}
	where := []ovsdb.Condition{
		ovsdb.NewCondition("name", ovsdb.ConditionEqual, vpc),
		ovsdb.NewCondition("load_balancer", ovsdb.ConditionIncludes, ovsdb.OvsSet{GoSet: []any{ovsdb.UUID{GoUUID: lb.UUID}}}),
	}
	rows := []ovsdb.Row{}
	attached := router != nil && slices.Contains(router.LoadBalancer, lb.UUID)
	if attached {
		uuid := ovsdb.UUID{GoUUID: router.UUID}
		where = append(where, ovsdb.NewCondition("_uuid", ovsdb.ConditionEqual, uuid))
		rows = append(rows, ovsdb.Row{"_uuid": uuid})
	}
	// Validate both cache hits and misses on the server. A stale miss must
	// fail the transaction so reconciliation retries before removing the finalizer.
	return []ovsdb.Operation{{
		Op: ovsdb.OperationWait, Table: ovnnb.LogicalRouterTable, Timeout: new(0),
		Where:   where,
		Columns: []string{"_uuid"}, Until: string(ovsdb.WaitConditionEqual), Rows: rows,
	}}, attached, nil
}

func dnatLoadBalancerCleanupOps(lb *ovnnb.LoadBalancer, vipsToRemove map[string]string, byName ovsdb.Condition, deleteRow bool) ([]ovsdb.Operation, error) {
	// Compare the monitored snapshot on the server before changing anything.
	// If it changed, the worker retries with the finalizer still present.
	uuid := ovsdb.UUID{GoUUID: lb.UUID}
	byUUID := ovsdb.NewCondition("_uuid", ovsdb.ConditionEqual, uuid)
	observedVIPs, err := ovsdb.NewOvsMap(lb.Vips)
	if err != nil {
		return nil, err
	}
	observedIDs, err := ovsdb.NewOvsMap(lb.ExternalIDs)
	if err != nil {
		return nil, err
	}
	where := []ovsdb.Condition{
		byName,
		byUUID,
		ovsdb.NewCondition("vips", ovsdb.ConditionEqual, observedVIPs),
		ovsdb.NewCondition("external_ids", ovsdb.ConditionEqual, observedIDs),
	}
	if len(lb.Vips) == 0 {
		protocol, err := ovsdb.NewOvsSet(lb.Protocol)
		if err != nil {
			return nil, err
		}
		where = append(where, ovsdb.NewCondition("protocol", ovsdb.ConditionEqual, protocol))
	}
	ops := []ovsdb.Operation{{
		Op: ovsdb.OperationWait, Table: ovnnb.LoadBalancerTable, Timeout: new(0),
		Where:   where,
		Columns: []string{"_uuid"}, Until: string(ovsdb.WaitConditionEqual), Rows: []ovsdb.Row{{"_uuid": uuid}},
	}}
	if deleteRow {
		// Deleting the row also removes its weak router references.
		ops = append(ops, ovsdb.Operation{
			Op: ovsdb.OperationDelete, Table: ovnnb.LoadBalancerTable, Where: []ovsdb.Condition{byUUID},
		})
	} else if len(vipsToRemove) != 0 {
		vips, err := ovsdb.NewOvsMap(vipsToRemove)
		if err != nil {
			return nil, err
		}
		ops = append(ops, ovsdb.Operation{
			Op: ovsdb.OperationMutate, Table: ovnnb.LoadBalancerTable, Where: []ovsdb.Condition{byUUID},
			Mutations: []ovsdb.Mutation{*ovsdb.NewMutation("vips", ovsdb.MutateOperationDelete, vips)},
		})
	}
	return ops, nil
}

func (c *Controller) transactDnatCleanup(name string, ops ...ovsdb.Operation) error {
	const method = "dnat-lb-del"
	var err error
	if c.OVNNbTables == nil {
		err = c.OVNNbClient.Transact(method, ops)
	} else {
		err = c.transactOps(&ovnnb.LoadBalancer{}, method, ops...)
	}
	if err != nil {
		return fmt.Errorf("clean up load balancer for ovn dnat %s: %w", name, err)
	}
	return nil
}

type dnatCleanupVIP struct {
	backend string
	applied bool
}

func (c *Controller) dnatCleanupVIPs(dnat *kubeovnv1.OvnDnatRule) (map[string]dnatCleanupVIP, error) {
	externalPort := cmp.Or(dnat.Status.ExternalPort, dnat.Spec.ExternalPort)
	if externalPort == "" {
		return nil, nil
	}
	v4EIP, v6EIP := dnat.Status.V4Eip, dnat.Status.V6Eip
	v4IP := cmp.Or(dnat.Status.V4Ip, dnat.Spec.V4Ip)
	v6IP := cmp.Or(dnat.Status.V6Ip, dnat.Spec.V6Ip)
	if dnat.Spec.OvnEip != "" && ((v4EIP == "" && v4IP != "") || (v6EIP == "" && v6IP != "") || (v4EIP == "" && v6EIP == "")) {
		eip, err := c.ovnEipsLister.Get(dnat.Spec.OvnEip)
		if err == nil {
			v4EIP = cmp.Or(v4EIP, eip.Status.V4Ip)
			v6EIP = cmp.Or(v6EIP, eip.Status.V6Ip)
		} else if !k8serrors.IsNotFound(err) {
			return nil, err
		}
	}
	internalPort := cmp.Or(dnat.Status.InternalPort, dnat.Spec.InternalPort)
	vips := make(map[string]dnatCleanupVIP, 2)
	for _, addresses := range []struct {
		externalIP string
		internalIP string
		appliedEIP string
	}{
		{externalIP: v4EIP, internalIP: v4IP, appliedEIP: dnat.Status.V4Eip},
		{externalIP: v6EIP, internalIP: v6IP, appliedEIP: dnat.Status.V6Eip},
	} {
		if addresses.externalIP == "" {
			continue
		}
		target := dnatCleanupVIP{applied: addresses.appliedEIP != "" && dnat.Status.ExternalPort != ""}
		if addresses.internalIP != "" && internalPort != "" {
			target.backend = net.JoinHostPort(addresses.internalIP, internalPort)
		}
		vips[net.JoinHostPort(addresses.externalIP, externalPort)] = target
	}
	return vips, nil
}

func (c *Controller) syncOvnDnatFinalizer(cl client.Client) error {
	// migrate deprecated finalizer to new finalizer
	rules := &kubeovnv1.OvnDnatRuleList{}
	return migrateFinalizers(cl, rules, func(i int) (client.Object, client.Object) {
		if i < 0 || i >= len(rules.Items) {
			return nil, nil
		}
		return rules.Items[i].DeepCopy(), rules.Items[i].DeepCopy()
	})
}

func (c *Controller) handleAddOvnDnatFinalizer(cachedDnat *kubeovnv1.OvnDnatRule) error {
	if !cachedDnat.DeletionTimestamp.IsZero() || len(cachedDnat.GetFinalizers()) != 0 {
		return nil
	}

	var (
		newDnat = cachedDnat.DeepCopy()
		patch   []byte
		err     error
	)

	controllerutil.RemoveFinalizer(newDnat, util.DeprecatedFinalizerName)
	controllerutil.AddFinalizer(newDnat, util.KubeOVNControllerFinalizer)
	if patch, err = util.GenerateMergePatchPayload(cachedDnat, newDnat); err != nil {
		klog.Errorf("failed to generate patch payload for ovn dnat '%s', %v", cachedDnat.Name, err)
		return err
	}

	if _, err = c.config.KubeOvnClient.KubeovnV1().OvnDnatRules().Patch(context.Background(), cachedDnat.Name,
		types.MergePatchType, patch, metav1.PatchOptions{}, ""); err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Errorf("failed to add finalizer for ovn dnat '%s', %v", cachedDnat.Name, err)
		return err
	}
	return nil
}

func (c *Controller) handleDelOvnDnatFinalizer(cachedDnat *kubeovnv1.OvnDnatRule) error {
	if len(cachedDnat.GetFinalizers()) == 0 {
		return nil
	}
	newDnat := cachedDnat.DeepCopy()
	controllerutil.RemoveFinalizer(newDnat, util.DeprecatedFinalizerName)
	controllerutil.RemoveFinalizer(newDnat, util.KubeOVNControllerFinalizer)
	patch, err := util.GenerateMergePatchPayload(cachedDnat, newDnat)
	if err != nil {
		klog.Errorf("failed to generate patch payload for ovn dnat '%s', %v", cachedDnat.Name, err)
		return err
	}

	if _, err = c.config.KubeOvnClient.KubeovnV1().OvnDnatRules().Patch(context.Background(), cachedDnat.Name,
		types.MergePatchType, patch, metav1.PatchOptions{}, ""); err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Errorf("failed to remove finalizer from ovn dnat '%s', %v", cachedDnat.Name, err)
		return err
	}

	// Trigger associated EIP to recheck if it can be deleted now
	if cachedDnat.Spec.OvnEip != "" {
		klog.Infof("triggering eip %s update after dnat %s deletion", cachedDnat.Spec.OvnEip, cachedDnat.Name)
		c.updateOvnEipQueue.Add(cachedDnat.Spec.OvnEip)
	}

	return nil
}
