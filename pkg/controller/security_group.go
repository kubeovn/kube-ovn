package controller

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/cnf/structhash"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/ovs"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnnb"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func (c *Controller) enqueueAddSg(obj any) {
	key := cache.MetaObjectToName(obj.(*kubeovnv1.SecurityGroup)).String()
	klog.V(3).Infof("enqueue add securityGroup %s", key)
	c.addOrUpdateSgQueue.Add(key)
}

func (c *Controller) enqueueUpdateSg(oldObj, newObj any) {
	oldSg := oldObj.(*kubeovnv1.SecurityGroup)
	newSg := newObj.(*kubeovnv1.SecurityGroup)
	key := cache.MetaObjectToName(newSg).String()
	if !reflect.DeepEqual(oldSg.Spec, newSg.Spec) {
		klog.V(3).Infof("enqueue update securityGroup %s", key)
		c.addOrUpdateSgQueue.Add(key)
	}
	// A system that tags logical switch ports with associated_sg_<name>=true itself (for example
	// VM NICs it attaches to a kube-ovn subnet) changes this annotation to have the group's port
	// group and address sets rebuilt from the tagged ports; kube-ovn does not watch port tags.
	if oldSg.Annotations[util.SgResyncAnnotation] != newSg.Annotations[util.SgResyncAnnotation] {
		klog.V(3).Infof("enqueue port resync for securityGroup %s", key)
		c.syncSgPortsQueue.Add(key)
	}
}

func (c *Controller) enqueueDeleteSg(obj any) {
	var sg *kubeovnv1.SecurityGroup
	switch t := obj.(type) {
	case *kubeovnv1.SecurityGroup:
		sg = t
	case cache.DeletedFinalStateUnknown:
		s, ok := t.Obj.(*kubeovnv1.SecurityGroup)
		if !ok {
			klog.Warningf("unexpected object type: %T", t.Obj)
			return
		}
		sg = s
	default:
		klog.Warningf("unexpected type: %T", obj)
		return
	}

	key := cache.MetaObjectToName(sg).String()
	klog.V(3).Infof("enqueue delete securityGroup %s", key)
	c.delSgQueue.Add(key)
}

func (c *Controller) initDefaultDenyAllSecurityGroup() error {
	pgName := ovs.GetSgPortGroupName(util.DenyAllSecurityGroup)
	if err := c.OVNNbClient.CreatePortGroup(pgName, map[string]string{
		"type": "security_group",
		sgKey:  util.DenyAllSecurityGroup,
	}); err != nil {
		klog.Errorf("create port group for sg %s: %v", util.DenyAllSecurityGroup, err)
		return err
	}

	if err := c.OVNNbClient.CreateSgDenyAllACL(util.DenyAllSecurityGroup); err != nil {
		klog.Errorf("create deny all acl for sg %s: %v", util.DenyAllSecurityGroup, err)
		return err
	}

	c.addOrUpdateSgQueue.Add(util.DenyAllSecurityGroup)
	return nil
}

func (c *Controller) syncSecurityGroup() error {
	sgs, err := c.sgsLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list security groups: %v", err)
		return err
	}
	for _, sg := range sgs {
		// Invalid legacy objects must not prevent the controller from starting.
		if err := c.validateSgRule(sg.DeepCopy()); err != nil {
			klog.Errorf("skip syncing invalid security group %s: %v", sg.Name, err)
			continue
		}
		lost, err := c.OVNNbClient.SGLostACL(sg)
		if err != nil {
			err = fmt.Errorf("failed to check if security group %s lost acl: %w", sg.Name, err)
			klog.Error(err)
			return err
		}
		exists, err := c.OVNNbClient.PortGroupExists(ovs.GetSgPortGroupName(sg.Name))
		if err != nil {
			return fmt.Errorf("failed to check if security group %s port group exists: %w", sg.Name, err)
		}
		if exists {
			for _, direction := range []string{ovnnb.ACLDirectionToLport, ovnnb.ACLDirectionFromLport} {
				if err := c.OVNNbClient.CreateSgBaseACL(sg.Name, direction); err != nil {
					return fmt.Errorf("sync base ACLs for security group %s, direction %s: %w", sg.Name, direction, err)
				}
			}
		}
		if lost {
			if err := c.handleAddOrUpdateSg(sg.Name, true); err != nil {
				klog.Errorf("failed to sync security group %s: %v", sg.Name, err)
			}
		}
	}
	return nil
}

// updateDenyAllSgPorts set lsp to deny which security_groups is not empty
func (c *Controller) updateDenyAllSgPorts() error {
	// list all lsp which security_groups is not empty
	lsps, err := c.OVNNbClient.ListNormalLogicalSwitchPorts(true, map[string]string{sgsKey: ""})
	if err != nil {
		klog.Errorf("list logical switch ports with security_groups is not empty: %v", err)
		return err
	}

	addPorts := make([]string, 0, len(lsps))
	for _, lsp := range lsps {
		/* skip lsp which security_group does not exist */
		// sgs format: sg1/sg2/sg3
		sgs := strings.Split(lsp.ExternalIDs[sgsKey], "/")
		allNotExist, err := c.securityGroupAllNotExist(sgs)
		if err != nil {
			klog.Error(err)
			return err
		}

		if allNotExist {
			continue
		}

		addPorts = append(addPorts, lsp.Name)
	}
	pgName := ovs.GetSgPortGroupName(util.DenyAllSecurityGroup)

	klog.V(6).Infof("setting ports of port group %s to %v", pgName, addPorts)
	if err = c.OVNNbClient.PortGroupSetPorts(pgName, addPorts); err != nil {
		klog.Error(err)
		return err
	}

	return nil
}

func (c *Controller) handleAddOrUpdateSg(key string, force bool) error {
	c.sgKeyMutex.LockKey(key)
	defer func() { _ = c.sgKeyMutex.UnlockKey(key) }()
	klog.Infof("handle add/update security group %s", key)

	// set 'deny all' for port associated with security group
	if key == util.DenyAllSecurityGroup {
		if err := c.updateDenyAllSgPorts(); err != nil {
			klog.Errorf("update sg deny all policy failed. %v", err)
			return err
		}
	}

	cachedSg, err := c.sgsLister.Get(key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		return err
	}
	sg := cachedSg.DeepCopy()

	newIngressMd5 := hex.EncodeToString(structhash.Md5(sg.Spec.IngressRules, 1))
	newEgressMd5 := hex.EncodeToString(structhash.Md5(sg.Spec.EgressRules, 1))
	if err = c.validateSgRule(sg); err != nil {
		tierErr := util.ValidateSecurityGroupTier(sg.Spec.Tier)
		ingressErr := c.validateSgRules(sg, sg.Spec.IngressRules)
		egressErr := c.validateSgRules(sg, sg.Spec.EgressRules)
		if tierErr != nil || ingressErr != nil || newIngressMd5 != sg.Status.IngressMd5 || sg.Status.AllowSameGroupTraffic != sg.Spec.AllowSameGroupTraffic {
			sg.Status.IngressLastSyncSuccess = false
		}
		if tierErr != nil || egressErr != nil || newEgressMd5 != sg.Status.EgressMd5 || sg.Status.AllowSameGroupTraffic != sg.Spec.AllowSameGroupTraffic {
			sg.Status.EgressLastSyncSuccess = false
		}
		c.patchSgStatus(sg)
		klog.Error(err)
		return err
	}

	pgName := ovs.GetSgPortGroupName(sg.Name)
	if err := c.OVNNbClient.CreatePortGroup(pgName, map[string]string{
		"type": "security_group",
		sgKey:  sg.Name,
	}); err != nil {
		klog.Errorf("create port group for sg %s: %v", sg.Name, err)
		return err
	}

	v4AsName := ovs.GetSgV4AssociatedName(sg.Name)
	v6AsName := ovs.GetSgV6AssociatedName(sg.Name)
	externalIDs := map[string]string{
		sgKey: sg.Name,
	}

	if err = c.OVNNbClient.CreateAddressSet(v4AsName, externalIDs); err != nil {
		klog.Errorf("create address set %s for sg %s: %v", v4AsName, key, err)
		return err
	}

	if err = c.OVNNbClient.CreateAddressSet(v6AsName, externalIDs); err != nil {
		klog.Errorf("create address set %s for sg %s: %v", v6AsName, key, err)
		return err
	}

	var ingressNeedUpdate, egressNeedUpdate bool
	if force {
		klog.Infof("force update sg %s", sg.Name)
		ingressNeedUpdate = true
		egressNeedUpdate = true
	} else {
		// check md5
		if !sg.Status.IngressLastSyncSuccess || newIngressMd5 != sg.Status.IngressMd5 {
			klog.Infof("ingress need update, sg:%s", sg.Name)
			ingressNeedUpdate = true
		}
		if !sg.Status.EgressLastSyncSuccess || newEgressMd5 != sg.Status.EgressMd5 {
			klog.Infof("egress need update, sg:%s", sg.Name)
			egressNeedUpdate = true
		}

		// check allowSameGroupTraffic switch
		if sg.Status.AllowSameGroupTraffic != sg.Spec.AllowSameGroupTraffic {
			klog.Infof("both ingress && egress need update, sg:%s", sg.Name)
			ingressNeedUpdate = true
			egressNeedUpdate = true
		}
	}

	// update sg rule
	if ingressNeedUpdate {
		if err = c.OVNNbClient.UpdateSgACL(sg, ovnnb.ACLDirectionToLport); err != nil {
			sg.Status.IngressLastSyncSuccess = false
			c.patchSgStatus(sg)
			klog.Error(err)
			return err
		}

		if err := c.OVNNbClient.CreateSgBaseACL(sg.Name, ovnnb.ACLDirectionToLport); err != nil {
			klog.Error(err)
			return err
		}
		sg.Status.IngressMd5 = newIngressMd5
		sg.Status.IngressLastSyncSuccess = true
		c.patchSgStatus(sg)
	}
	if egressNeedUpdate {
		if err = c.OVNNbClient.UpdateSgACL(sg, ovnnb.ACLDirectionFromLport); err != nil {
			sg.Status.EgressLastSyncSuccess = false
			c.patchSgStatus(sg)
			klog.Error(err)
			return err
		}

		if err := c.OVNNbClient.CreateSgBaseACL(sg.Name, ovnnb.ACLDirectionFromLport); err != nil {
			klog.Error(err)
			return err
		}

		sg.Status.EgressMd5 = newEgressMd5
		sg.Status.EgressLastSyncSuccess = true
		c.patchSgStatus(sg)
	}

	// update status
	sg.Status.PortGroup = ovs.GetSgPortGroupName(sg.Name)
	sg.Status.AllowSameGroupTraffic = sg.Spec.AllowSameGroupTraffic
	c.patchSgStatus(sg)
	c.syncSgPortsQueue.Add(key)
	return nil
}

func (c *Controller) validateSgRule(sg *kubeovnv1.SecurityGroup) error {
	if err := util.ValidateSecurityGroupTier(sg.Spec.Tier); err != nil {
		return err
	}
	if err := c.validateSgRules(sg, sg.Spec.IngressRules); err != nil {
		return err
	}
	return c.validateSgRules(sg, sg.Spec.EgressRules)
}

func (c *Controller) validateSgRules(sg *kubeovnv1.SecurityGroup, rules []kubeovnv1.SecurityGroupRule) error {
	for _, rule := range rules {
		if rule.IPVersion != "ipv4" && rule.IPVersion != "ipv6" {
			return errors.New("IPVersion should be 'ipv4' or 'ipv6'")
		}

		if rule.Priority < util.SecurityGroupPriorityMin || rule.Priority > util.SecurityGroupPriorityMax {
			return fmt.Errorf("priority '%d' is not in the range of %d to %d", rule.Priority, util.SecurityGroupPriorityMin, util.SecurityGroupPriorityMax)
		}

		if sg.Spec.Tier == util.SecurityGroupAPITierMaximum && rule.Policy == kubeovnv1.SgPolicyPass {
			return fmt.Errorf("policy pass not valid when the security group tier is maximum [%d]", util.SecurityGroupAPITierMaximum)
		}

		switch rule.RemoteType {
		case kubeovnv1.SgRemoteTypeAddress:
			if util.IPToString(rule.RemoteAddress) == "" {
				return fmt.Errorf("invalid IP or CIDR '%s'", rule.RemoteAddress)
			}
		case kubeovnv1.SgRemoteTypeSg:
			_, err := c.sgsLister.Get(rule.RemoteSecurityGroup)
			if err != nil {
				return fmt.Errorf("failed to get remote sg '%s', %w", rule.RemoteSecurityGroup, err)
			}
		default:
			return fmt.Errorf("not support sgRemoteType '%s'", rule.RemoteType)
		}

		if rule.LocalAddress != "" {
			if util.IPToString(rule.LocalAddress) == "" {
				return fmt.Errorf("invalid IP or CIDR '%s'", rule.LocalAddress)
			}
		}

		if err := kubeovnv1.ValidateSgProtocol(rule.Protocol); err != nil {
			return err
		}

		if rule.Protocol == kubeovnv1.SgProtocolTCP || rule.Protocol == kubeovnv1.SgProtocolUDP {
			if rule.PortRangeMin < 1 || rule.PortRangeMin > 65535 || rule.PortRangeMax < 1 || rule.PortRangeMax > 65535 {
				return errors.New("portRange is out of range")
			}
			if rule.PortRangeMin > rule.PortRangeMax {
				return errors.New("portRange err, range Minimum value greater than maximum value")
			}
			if rule.LocalAddress != "" {
				if rule.SourcePortRangeMin < 1 || rule.SourcePortRangeMin > 65535 || rule.SourcePortRangeMax < 1 || rule.SourcePortRangeMax > 65535 {
					return errors.New("sourcePortRange is out of range")
				}
				if rule.SourcePortRangeMin > rule.SourcePortRangeMax {
					return errors.New("sourcePortRange err, range Minimum value greater than maximum value")
				}
			}
		}
	}
	return nil
}

func (c *Controller) patchSgStatus(sg *kubeovnv1.SecurityGroup) {
	bytes, err := sg.Status.Bytes()
	if err != nil {
		klog.Error(err)
		return
	}
	if _, err = c.config.KubeOvnClient.KubeovnV1().SecurityGroups().Patch(context.Background(), sg.Name, types.MergePatchType, bytes, metav1.PatchOptions{}, "status"); err != nil {
		klog.Error("patch security group status failed", err)
	}
}

func (c *Controller) handleDeleteSg(key string) error {
	c.sgKeyMutex.LockKey(key)
	defer func() { _ = c.sgKeyMutex.UnlockKey(key) }()
	klog.Infof("handle delete security group %s", key)

	if err := c.OVNNbClient.DeleteSecurityGroup(key); err != nil {
		klog.Errorf("delete sg %s: %v", key, err)
		return err
	}

	return nil
}

func (c *Controller) syncSgLogicalPort(key string) error {
	c.sgKeyMutex.LockKey(key)
	defer func() { _ = c.sgKeyMutex.UnlockKey(key) }()
	klog.Infof("sync lsp for security group %s", key)

	sgPorts, err := c.OVNNbClient.ListLogicalSwitchPorts(false, map[string]string{"associated_sg_" + key: "true"}, nil)
	if err != nil {
		klog.Errorf("failed to find logical port, %v", err)
		return err
	}

	var ports, v4s, v6s, addresses []string
	for _, lsp := range sgPorts {
		ports = append(ports, lsp.Name)
		if len(lsp.PortSecurity) != 0 {
			addresses = lsp.PortSecurity
		} else {
			addresses = lsp.Addresses
		}
		for _, as := range addresses {
			fields := strings.Fields(as)
			if len(fields) < 2 {
				continue
			}
			for _, address := range fields[1:] {
				if strings.Contains(address, ":") {
					v6s = append(v6s, address)
				} else {
					v4s = append(v4s, address)
				}
			}
		}
		// Port security disabled leaves VIPs in external IDs only; they still belong in the SG address set.
		if len(lsp.PortSecurity) == 0 {
			for vip := range strings.SplitSeq(lsp.ExternalIDs["vips"], ",") {
				vip = strings.TrimSpace(vip)
				if vip == "" {
					continue
				}
				if strings.Contains(vip, ":") {
					v6s = append(v6s, vip)
				} else {
					v4s = append(v4s, vip)
				}
			}
		}
	}

	sg, err := c.sgsLister.Get(key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			klog.Warningf("no security group %s", key)
			// The security group is gone, trigger an update of the deny-all security group
			// to re-evaluate which ports should be included.
			c.addOrUpdateSgQueue.Add(util.DenyAllSecurityGroup)
			return nil
		}
		klog.Errorf("failed to get security group %s: %v", key, err)
		return err
	}

	if err = c.OVNNbClient.PortGroupSetPorts(sg.Status.PortGroup, ports); err != nil {
		klog.Errorf("add ports to port group %s: %v", sg.Status.PortGroup, err)
		return err
	}

	v4AsName := ovs.GetSgV4AssociatedName(key)
	if err := c.OVNNbClient.AddressSetUpdateAddress(v4AsName, v4s...); err != nil {
		klog.Errorf("set ips to address set %s: %v", v4AsName, err)
		return err
	}

	v6AsName := ovs.GetSgV6AssociatedName(key)
	if err := c.OVNNbClient.AddressSetUpdateAddress(v6AsName, v6s...); err != nil {
		klog.Errorf("set ips to address set %s: %v", v6AsName, err)
		return err
	}

	c.addOrUpdateSgQueue.Add(util.DenyAllSecurityGroup)
	return nil
}

func (c *Controller) getPortSg(port *ovnnb.LogicalSwitchPort) ([]string, error) {
	var sgList []string
	for key, value := range port.ExternalIDs {
		if strings.HasPrefix(key, "associated_sg_") && value == "true" {
			sgName := strings.ReplaceAll(key, "associated_sg_", "")
			sgList = append(sgList, sgName)
		}
	}
	return sgList, nil
}

func (c *Controller) reconcilePortSg(portName, securityGroups string) error {
	port, err := c.OVNNbClient.GetLogicalSwitchPort(portName, false)
	if err != nil {
		klog.Errorf("failed to get logical switch port %s: %v", portName, err)
		return err
	}
	oldSgList, err := c.getPortSg(port)
	if err != nil {
		klog.Errorf("get port sg failed, %v", err)
		return err
	}
	klog.Infof("reconcile port sg, port='%s', oldSgList='%s', newSgList='%s'", portName, oldSgList, securityGroups)

	newSgList := strings.Split(securityGroups, ",")
	diffSgList := util.DiffStringSlice(oldSgList, newSgList)
	for _, sgName := range diffSgList {
		if sgName == "" {
			continue
		}
		needAssociated := "false"
		if slices.Contains(newSgList, sgName) {
			needAssociated = "true"
		}

		if err = c.OVNNbClient.SetLogicalSwitchPortExternalIDs(portName, map[string]string{"associated_sg_" + sgName: needAssociated}); err != nil {
			klog.Errorf("set logical switch port %s external_ids: %v", portName, err)
			return err
		}
		c.syncSgPortsQueue.Add(sgName)
	}

	if err = c.OVNNbClient.SetLogicalSwitchPortExternalIDs(portName, map[string]string{"security_groups": strings.ReplaceAll(securityGroups, ",", "/")}); err != nil {
		klog.Errorf("set logical switch port %s external_ids: %v", portName, err)
		return err
	}

	return nil
}

// securityGroupAllNotExist return true if all sgs does not exist
func (c *Controller) securityGroupAllNotExist(sgs []string) (bool, error) {
	if len(sgs) == 0 {
		return true, nil
	}

	notExistsCount := 0
	// sgs format: sg1/sg2/sg3
	for _, sg := range sgs {
		ok, err := c.OVNNbClient.PortGroupExists(ovs.GetSgPortGroupName(sg))
		if err != nil {
			klog.Error(err)
			return true, err
		}

		if !ok {
			notExistsCount++
		}
	}

	return notExistsCount == len(sgs), nil
}
