package controller

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/cnf/structhash"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"golang.org/x/exp/collection/set"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/ovs"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnnb"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/table"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func (c *Controller) enqueueAddSg(obj any) {
	sg := obj.(*kubeovnv1.SecurityGroup)
	key := cache.MetaObjectToName(sg).String()
	klog.V(3).Infof("enqueue add securityGroup %s", key)
	c.addOrUpdateSgQueue.Add(key)
	if sg.Spec.LogDenied {
		// move the ports of the group to its deny port group
		c.addOrUpdateSgQueue.Add(util.DenyAllSecurityGroup)
	}
}

func (c *Controller) enqueueUpdateSg(oldObj, newObj any) {
	oldSg := oldObj.(*kubeovnv1.SecurityGroup)
	newSg := newObj.(*kubeovnv1.SecurityGroup)
	if !reflect.DeepEqual(oldSg.Spec, newSg.Spec) {
		key := cache.MetaObjectToName(newSg).String()
		klog.V(3).Infof("enqueue update securityGroup %s", key)
		c.addOrUpdateSgQueue.Add(key)
		if oldSg.Spec.LogDenied != newSg.Spec.LogDenied || oldSg.Spec.LogDeniedRate != newSg.Spec.LogDeniedRate {
			// update the deny port group of the group and move its ports
			c.addOrUpdateSgQueue.Add(util.DenyAllSecurityGroup)
		}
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
	if sg.Spec.LogDenied {
		// move the ports of the group back to kubeovn_deny_all and remove its deny port group
		c.addOrUpdateSgQueue.Add(util.DenyAllSecurityGroup)
	}
}

func (c *Controller) initDefaultDenyAllSecurityGroup() error {
	pgName := ovs.GetSgPortGroupName(util.DenyAllSecurityGroup)
	if err := c.createPortGroup(pgName, map[string]string{
		"type": "security_group",
		sgKey:  util.DenyAllSecurityGroup,
	}); err != nil {
		klog.Errorf("create port group for sg %s: %v", util.DenyAllSecurityGroup, err)
		return err
	}

	if err := c.createSgDenyAllACL(util.DenyAllSecurityGroup); err != nil {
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
		validationErr := c.validateSgRule(sg.DeepCopy())
		// Upgrade existing base ACLs even when legacy rules fail validation.
		repairMissing := validationErr == nil || strings.Contains(validationErr.Error(), "failed to get remote sg")
		if err := c.syncSgBaseACLs(sg.Name, repairMissing); err != nil {
			return fmt.Errorf("sync base ACLs for security group %s: %w", sg.Name, err)
		}
		// Invalid legacy objects must not prevent the controller from starting.
		if validationErr != nil {
			klog.Errorf("skip syncing invalid security group %s: %v", sg.Name, validationErr)
			continue
		}
		lost, err := c.securityGroupLostACL(sg)
		if err != nil {
			err = fmt.Errorf("failed to check if security group %s lost acl: %w", sg.Name, err)
			klog.Error(err)
			return err
		}
		if lost {
			if err := c.handleAddOrUpdateSg(sg.Name, true); err != nil {
				klog.Errorf("failed to sync security group %s: %v", sg.Name, err)
			}
		}
	}
	return nil
}

// updateDenyAllSgPorts puts every port whose security_groups is not empty in a
// deny port group, whose ACLs drop the traffic that no security group rule
// allows: the deny port group of the first of its security groups that logs
// denied traffic, or kubeovn_deny_all.
func (c *Controller) updateDenyAllSgPorts() error {
	// list all lsp which security_groups is not empty.
	// With external VPC support enabled, ports that kube-ovn did not create (no vendor=kube-ovn,
	// e.g. VM NICs another system attaches to a kube-ovn subnet) are kept by GC; when such a port
	// joins a security group (security_groups set), syncSgLogicalPort already adds it to the
	// group's port group, so it must also get the deny-all fallback, or only the group's allow
	// ACLs would apply and all other traffic would pass.
	lsps, err := c.listNormalLogicalSwitchPorts(!c.config.EnableExternalVpc, map[string]string{sgsKey: ""})
	if err != nil {
		klog.Errorf("list logical switch ports with security_groups is not empty: %v", err)
		return err
	}

	if c.OVNNbTables == nil {
		// logging denied traffic requires the table provider
		addPorts := make([]string, 0, len(lsps))
		for _, lsp := range lsps {
			addPorts = append(addPorts, lsp.Name)
		}
		pgName := ovs.GetSgPortGroupName(util.DenyAllSecurityGroup)
		klog.V(6).Infof("setting ports of port group %s to %v", pgName, addPorts)
		if err = c.setPortGroupPorts(pgName, addPorts); err != nil {
			klog.Error(err)
			return err
		}
		return nil
	}

	sgs, err := c.sgsLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list security groups: %v", err)
		return err
	}
	logGroups := make(set.Set[string], len(sgs))
	// The ports of a security group whose deny port group fails to sync are
	// denied as if the group did not log, until a retry succeeds.
	synced := make(set.Set[string], len(sgs))
	var syncErrs []error
	for _, sg := range sgs {
		if !sg.Spec.LogDenied {
			continue
		}
		logGroups.Insert(sg.Name)
		if err := c.syncSgDenyPortGroup(sg); err != nil {
			klog.Errorf("failed to sync deny port group of security group %s: %v", sg.Name, err)
			syncErrs = append(syncErrs, err)
			continue
		}
		synced.Insert(sg.Name)
	}

	members := sgDenyPortGroupMembers(lsps, synced)
	// Empty the deny port groups that failed to sync or are stale, as their
	// ACLs would keep logging the traffic of the ports they still have.
	denyPgs, err := c.listPortGroups(map[string]string{sgDenyKey: ""})
	if err != nil {
		klog.Errorf("failed to list security group deny port groups: %v", err)
		return err
	}
	for _, pg := range denyPgs {
		if _, ok := members[pg.Name]; !ok {
			members[pg.Name] = nil
		}
	}
	if err = c.setSgDenyPortGroupsPorts(members); err != nil {
		klog.Errorf("failed to set ports of security group deny port groups: %v", err)
		return err
	}
	if err = c.deleteStaleSgDenyPortGroups(logGroups); err != nil {
		klog.Errorf("failed to delete stale security group deny port groups: %v", err)
		return err
	}
	return errors.Join(syncErrs...)
}

// sgDenyPortGroupMembers maps each deny port group to the UUIDs of its ports:
// a port goes to the deny port group of the first of its security groups in
// logGroups, or to kubeovn_deny_all.
func sgDenyPortGroupMembers(lsps []ovnnb.LogicalSwitchPort, logGroups set.Set[string]) map[string]set.Set[string] {
	denyAllPgName := ovs.GetSgPortGroupName(util.DenyAllSecurityGroup)
	members := make(map[string]set.Set[string], len(logGroups)+1)
	members[denyAllPgName] = make(set.Set[string], len(lsps))
	for sgName := range logGroups {
		members[ovs.GetSgDenyPortGroupName(sgName)] = make(set.Set[string])
	}
	for _, lsp := range lsps {
		pgName := denyAllPgName
		for sgName := range strings.SplitSeq(lsp.ExternalIDs[sgsKey], "/") {
			if logGroups.Contains(sgName) {
				pgName = ovs.GetSgDenyPortGroupName(sgName)
				break
			}
		}
		members[pgName].Insert(lsp.UUID)
	}
	return members
}

// setSgDenyPortGroupsPorts sets the ports of the deny port groups in a single
// transaction, so that a port moving from one deny port group to another is
// never left without the drop ACLs.
func (c *Controller) setSgDenyPortGroupsPorts(members map[string]set.Set[string]) error {
	var operations []ovsdb.Operation
	for _, pgName := range slices.Sorted(maps.Keys(members)) {
		pg, err := c.getPortGroup(pgName, false)
		if err != nil {
			return err
		}
		mutations := portGroupPortsMutations(pg, members[pgName])
		if len(mutations) == 0 {
			continue
		}
		klog.V(6).Infof("setting %d ports of port group %s", len(members[pgName]), pgName)
		ops, err := c.OVNNbTables.Table(&ovnnb.PortGroup{}).MutateOps(pg, mutations...)
		if err != nil {
			return err
		}
		operations = append(operations, ops...)
	}
	return c.transactOps(&ovnnb.PortGroup{}, "sg-deny-pgs-ports-update", operations...)
}

// syncSgDenyPortGroup creates or updates the deny port group of a security
// group that logs denied traffic. Its ACLs are those of kubeovn_deny_all, and
// log the packets they drop with the name of the security group, rate limited
// by a meter if the security group sets a rate.
func (c *Controller) syncSgDenyPortGroup(sg *kubeovnv1.SecurityGroup) error {
	// Create the port group first: deleteStaleSgDenyPortGroups finds the
	// meters to remove through their port groups.
	pgName := ovs.GetSgDenyPortGroupName(sg.Name)
	if err := c.createPortGroup(pgName, map[string]string{
		"type":    "security_group_deny",
		sgDenyKey: sg.Name,
	}); err != nil {
		return fmt.Errorf("create port group %s: %w", pgName, err)
	}

	meterName := sgDenyMeterName(pgName)
	aclMeter := ""
	if sg.Spec.LogDeniedRate > 0 {
		if err := c.ensureSgDenyMeter(meterName, sg.Spec.LogDeniedRate); err != nil {
			return fmt.Errorf("sync meter %s: %w", meterName, err)
		}
		aclMeter = meterName
	}
	if err := c.syncSgDenyACLs(pgName, securityGroupDenyACLs(pgName, sgDenyLogOptions(sg.Name, aclMeter))); err != nil {
		return fmt.Errorf("sync ACLs of port group %s: %w", pgName, err)
	}

	if aclMeter == "" {
		// the ACLs do not use the meter anymore
		if err := c.deleteMeter(meterName); err != nil {
			return fmt.Errorf("delete meter %s: %w", meterName, err)
		}
	}
	return nil
}

// sgDenyMeterBurst is the burst size in packets of the meters of the deny port
// groups, the same as that of the NetworkPolicy log meters.
const sgDenyMeterBurst = 1

func sgDenyMeterName(pgName string) string {
	return pgName + "_meter"
}

// sgDenyLogOptions makes an ACL log the packets it drops with the name of a
// security group, rate limited by a meter unless meterName is empty.
func sgDenyLogOptions(sgName, meterName string) func(*ovnnb.ACL) {
	return func(acl *ovnnb.ACL) {
		acl.Log = true
		acl.Name = new(ovs.LimitedACLName(sgName))
		acl.Severity = new(ovnnb.ACLSeverityWarning)
		if meterName != "" {
			acl.Meter = new(meterName)
		}
	}
}

// ensureSgDenyMeter makes a meter pass rate packets per second. It writes
// nothing if the meter is up to date, as the deny port groups sync often.
func (c *Controller) ensureSgDenyMeter(name string, rate int) error {
	meter := &ovnnb.Meter{Name: name}
	err := table.Get(context.Background(), c.OVNNbTables, meter, meter)
	if err != nil && !errors.Is(err, table.ErrNotFound) {
		return err
	}
	if err == nil && meter.Unit == ovnnb.MeterUnitPktps && len(meter.Bands) == 1 {
		band := &ovnnb.MeterBand{UUID: meter.Bands[0]}
		err = table.Get(context.Background(), c.OVNNbTables, band, band)
		if err != nil && !errors.Is(err, table.ErrNotFound) {
			return err
		}
		if err == nil && band.Rate == rate && band.BurstSize == sgDenyMeterBurst {
			return nil
		}
	}
	return c.OVNNbClient.CreateOrUpdateMeter(name, ovnnb.MeterUnitPktps, rate, sgDenyMeterBurst)
}

// syncSgDenyACLs makes the ACLs of a deny port group the desired ones in a
// single transaction, so that the ports of the group always have drop ACLs.
func (c *Controller) syncSgDenyACLs(pgName string, desired []*ovnnb.ACL) error {
	pg, err := c.getPortGroup(pgName, false)
	if err != nil {
		return err
	}
	rows, err := c.listParentACLs(pg.ACLs, pgName, "", nil)
	if err != nil {
		return err
	}
	existing := make(map[string]*ovnnb.ACL, len(rows))
	var stale []*ovnnb.ACL
	for i := range rows {
		key := aclIdentity(&rows[i])
		if existing[key] != nil {
			stale = append(stale, &rows[i])
			continue
		}
		existing[key] = &rows[i]
	}

	aclTable := c.OVNNbTables.Table(&ovnnb.ACL{})
	var operations []ovsdb.Operation
	var missing []*ovnnb.ACL
	for _, acl := range desired {
		key := aclIdentity(acl)
		old := existing[key]
		delete(existing, key)
		if old == nil {
			missing = append(missing, acl)
			continue
		}
		if old.Action == acl.Action && old.Log == acl.Log && equalOptionalString(old.Name, acl.Name) &&
			equalOptionalString(old.Severity, acl.Severity) && equalOptionalString(old.Meter, acl.Meter) {
			continue
		}
		updated := &ovnnb.ACL{UUID: old.UUID, Action: acl.Action, Log: acl.Log, Name: acl.Name, Severity: acl.Severity, Meter: acl.Meter}
		ops, err := aclTable.UpdateOps(old, updated, &updated.Action, &updated.Log, &updated.Name, &updated.Severity, &updated.Meter)
		if err != nil {
			return err
		}
		operations = append(operations, ops...)
	}
	createOps, err := c.createPortGroupACLTable(pg, missing...)
	if err != nil {
		return err
	}
	operations = append(operations, createOps...)
	// remove the ACLs that are not desired, such as ones added by hand
	stale = append(stale, slices.Collect(maps.Values(existing))...)
	deleteOps, err := c.mutateUUIDField(&ovnnb.PortGroup{}, pg, &pg.ACLs, aclUUIDs(stale), ovsdb.MutateOperationDelete)
	if err != nil {
		return err
	}
	operations = append(operations, deleteOps...)
	return c.transactOps(&ovnnb.ACL{}, "sg-deny-acls-sync", operations...)
}

// deleteStaleSgDenyPortGroups removes the deny port groups, and their meters,
// of the security groups that do not log denied traffic anymore. Their ports
// have been moved to other deny port groups before.
func (c *Controller) deleteStaleSgDenyPortGroups(logGroups set.Set[string]) error {
	pgs, err := c.listPortGroups(map[string]string{sgDenyKey: ""})
	if err != nil {
		return err
	}
	for _, pg := range pgs {
		sgName := pg.ExternalIDs[sgDenyKey]
		if logGroups.Contains(sgName) {
			continue
		}
		klog.Infof("delete port group %s of security group %s, which does not log denied traffic", pg.Name, sgName)
		if err = c.deletePortGroups(pg.Name); err != nil {
			return fmt.Errorf("delete port group %s: %w", pg.Name, err)
		}
		meterName := sgDenyMeterName(pg.Name)
		if err = c.deleteMeter(meterName); err != nil {
			return fmt.Errorf("delete meter %s: %w", meterName, err)
		}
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
	if err := c.createPortGroup(pgName, map[string]string{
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

	if err = c.createAddressSet(v4AsName, externalIDs); err != nil {
		klog.Errorf("create address set %s for sg %s: %v", v4AsName, key, err)
		return err
	}

	if err = c.createAddressSet(v6AsName, externalIDs); err != nil {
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
		if err = c.updateSgACL(sg, ovnnb.ACLDirectionToLport); err != nil {
			sg.Status.IngressLastSyncSuccess = false
			c.patchSgStatus(sg)
			klog.Error(err)
			return err
		}

		if err := c.createSgBaseACL(sg.Name, ovnnb.ACLDirectionToLport); err != nil {
			klog.Error(err)
			return err
		}
		sg.Status.IngressMd5 = newIngressMd5
		sg.Status.IngressLastSyncSuccess = true
		c.patchSgStatus(sg)
	}
	if egressNeedUpdate {
		if err = c.updateSgACL(sg, ovnnb.ACLDirectionFromLport); err != nil {
			sg.Status.EgressLastSyncSuccess = false
			c.patchSgStatus(sg)
			klog.Error(err)
			return err
		}

		if err := c.createSgBaseACL(sg.Name, ovnnb.ACLDirectionFromLport); err != nil {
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

	if err := c.deleteSecurityGroup(key); err != nil {
		klog.Errorf("delete sg %s: %v", key, err)
		return err
	}

	return nil
}

func securityGroupACL(parent string, direction ovnnb.ACLDirection, priority any, match string, action ovnnb.ACLAction, tier int) *ovnnb.ACL {
	return genericACL(parent, direction, priority, match, action, tier, nil)
}

func (c *Controller) createSgDenyAllACL(sgName string) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.CreateSgDenyAllACL(sgName)
	}
	pgName := ovs.GetSgPortGroupName(sgName)
	return c.createMissingSecurityGroupACLs(pgName, securityGroupDenyACLs(pgName)...)
}

// securityGroupDenyACLs returns the ACLs that drop the IP traffic of the ports
// of a port group in every security group tier, so that a packet is dropped
// unless a rule of its tier allows it or passes it to the next tier.
func securityGroupDenyACLs(pgName string, configure ...func(*ovnnb.ACL)) []*ovnnb.ACL {
	acls := make([]*ovnnb.ACL, 0, 2*(util.SecurityGroupAPITierMaximum-util.SecurityGroupAPITierMinimum+1))
	for tier := util.SecurityGroupAPITierMinimum; tier <= util.SecurityGroupAPITierMaximum; tier++ {
		ovnTier := util.ConvertSGTierToOvnTier(tier)
		acls = append(acls,
			genericACL(pgName, ovnnb.ACLDirectionToLport, util.SecurityGroupDropPriority, "outport == @"+pgName+" && ip", ovnnb.ACLActionDrop, ovnTier, nil, configure...),
			genericACL(pgName, ovnnb.ACLDirectionFromLport, util.SecurityGroupDropPriority, "inport == @"+pgName+" && ip", ovnnb.ACLActionDrop, ovnTier, nil, configure...),
		)
	}
	return acls
}

func (c *Controller) syncSgBaseACLs(sgName string, repairMissing bool) error {
	if c.OVNNbTables == nil {
		return nil
	}
	c.sgKeyMutex.LockKey(sgName)
	defer func() { _ = c.sgKeyMutex.UnlockKey(sgName) }()

	pgName := ovs.GetSgPortGroupName(sgName)
	pg, err := c.getPortGroup(pgName, true)
	if err != nil || pg == nil {
		return err
	}
	rows, err := c.listParentACLs(pg.ACLs, pgName, "", map[string]string{"vendor": util.CniTypeName})
	if err != nil {
		return err
	}
	const legacyPriority = 2005
	existing := make(map[string]*ovnnb.ACL, len(rows))
	for i := range rows {
		acl := &rows[i]
		if acl.Action == ovnnb.ACLActionAllowRelated {
			existing[aclIdentity(acl)] = acl
		}
	}

	aclTable := c.OVNNbTables.Table(&ovnnb.ACL{})
	var operations []ovsdb.Operation
	var missing []*ovnnb.ACL
	for _, direction := range []ovnnb.ACLDirection{ovnnb.ACLDirectionToLport, ovnnb.ACLDirectionFromLport} {
		for _, desired := range securityGroupBaseACLs(pgName, direction) {
			if existing[aclIdentity(desired)] != nil {
				continue
			}
			legacy := *desired
			legacy.Priority = legacyPriority
			old := existing[aclIdentity(&legacy)]
			if old == nil {
				if repairMissing {
					missing = append(missing, desired)
				}
				continue
			}
			updated := &ovnnb.ACL{UUID: old.UUID, Priority: desired.Priority}
			ops, err := aclTable.UpdateOps(old, updated, &updated.Priority)
			if err != nil {
				return err
			}
			operations = append(operations, ops...)
		}
	}
	createOps, err := c.createPortGroupACLTable(pg, missing...)
	if err != nil {
		return err
	}
	return c.transactOps(&ovnnb.ACL{}, "sg-base-acls-sync", append(operations, createOps...)...)
}

func (c *Controller) createSgBaseACL(sgName string, direction ovnnb.ACLDirection) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.CreateSgBaseACL(sgName, direction)
	}
	pgName := ovs.GetSgPortGroupName(sgName)
	return c.createMissingSecurityGroupACLs(pgName, securityGroupBaseACLs(pgName, direction)...)
}

func securityGroupBaseACLs(pgName string, direction ovnnb.ACLDirection) []*ovnnb.ACL {
	portDirection := "outport"
	dhcpv4Src, dhcpv4Dst := "67", "68"
	dhcpv6Src, dhcpv6Dst := "547", "546"
	icmpv6Type := "{130, 134, 135, 136}"
	if direction == ovnnb.ACLDirectionFromLport {
		portDirection = "inport"
		dhcpv4Src, dhcpv4Dst = dhcpv4Dst, dhcpv4Src
		dhcpv6Src, dhcpv6Dst = dhcpv6Dst, dhcpv6Src
		icmpv6Type = "{130, 133, 135, 136}"
	}
	matches := []string{
		ovs.NewAndACLMatch(ovs.NewACLMatch(portDirection, "==", "@"+pgName, ""), ovs.NewACLMatch("arp", "", "", "")).String(),
		ovs.NewAndACLMatch(ovs.NewACLMatch(portDirection, "==", "@"+pgName, ""), ovs.NewACLMatch("icmp6.type", "==", icmpv6Type, ""), ovs.NewACLMatch("icmp6.code", "==", "0", ""), ovs.NewACLMatch("ip.ttl", "==", "255", "")).String(),
		ovs.NewAndACLMatch(ovs.NewACLMatch(portDirection, "==", "@"+pgName, ""), ovs.NewACLMatch("udp.src", "==", dhcpv4Src, ""), ovs.NewACLMatch("udp.dst", "==", dhcpv4Dst, ""), ovs.NewACLMatch("ip4", "", "", "")).String(),
		ovs.NewAndACLMatch(ovs.NewACLMatch(portDirection, "==", "@"+pgName, ""), ovs.NewACLMatch("udp.src", "==", dhcpv6Src, ""), ovs.NewACLMatch("udp.dst", "==", dhcpv6Dst, ""), ovs.NewACLMatch("ip6", "", "", "")).String(),
		ovs.NewAndACLMatch(ovs.NewACLMatch(portDirection, "==", "@"+pgName, ""), ovs.NewACLMatch("ip.proto", "==", "112", "")).String(),
	}
	acls := make([]*ovnnb.ACL, 0, len(matches)*(util.SecurityGroupAPITierMaximum-util.SecurityGroupAPITierMinimum+1))
	for _, match := range matches {
		for tier := util.SecurityGroupAPITierMinimum; tier <= util.SecurityGroupAPITierMaximum; tier++ {
			acls = append(acls, securityGroupACL(pgName, direction, util.SecurityGroupBasePriority, match, ovnnb.ACLActionAllowRelated, util.ConvertSGTierToOvnTier(tier)))
		}
	}
	return acls
}

func (c *Controller) updateSgACL(sg *kubeovnv1.SecurityGroup, direction ovnnb.ACLDirection) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.UpdateSgACL(sg, direction)
	}
	pgName := ovs.GetSgPortGroupName(sg.Name)
	if err := c.deletePortGroupACLs(pgName, direction, nil); err != nil {
		return fmt.Errorf("delete direction %s ACLs from port group %s: %w", direction, pgName, err)
	}
	srcOrDst, portDirection, rules := "src", "outport", sg.Spec.IngressRules
	if direction == ovnnb.ACLDirectionFromLport {
		srcOrDst, portDirection, rules = "dst", "inport", sg.Spec.EgressRules
	}
	acls := make([]*ovnnb.ACL, 0, len(rules)+2)
	if sg.Spec.AllowSameGroupTraffic {
		for _, ipSuffix := range []string{"ip4", "ip6"} {
			asName := ovs.GetSgV4AssociatedName(sg.Name)
			if ipSuffix == "ip6" {
				asName = ovs.GetSgV6AssociatedName(sg.Name)
			}
			match := ovs.NewAndACLMatch(
				ovs.NewACLMatch(portDirection, "==", "@"+pgName, ""),
				ovs.NewACLMatch(ipSuffix, "", "", ""),
				ovs.NewACLMatch(ipSuffix+"."+srcOrDst, "==", "$"+asName, ""),
			).String()
			acls = append(acls, securityGroupACL(pgName, direction, util.SecurityGroupAllowPriority, match, ovnnb.ACLActionAllowRelated, util.ConvertSGTierToOvnTier(sg.Spec.Tier)))
		}
	}
	for _, rule := range rules {
		acl, err := buildSecurityGroupRuleACL(sg.Name, direction, rule, util.ConvertSGTierToOvnTier(sg.Spec.Tier))
		if err != nil {
			return err
		}
		acls = append(acls, acl)
	}
	return c.createPortGroupACLs(pgName, acls...)
}

func buildSecurityGroupRuleACL(sgName string, direction ovnnb.ACLDirection, rule kubeovnv1.SecurityGroupRule, tier int) (*ovnnb.ACL, error) {
	acl, err := ovs.SecurityGroupRuleACL(sgName, direction, rule, tier)
	if err != nil {
		return nil, err
	}
	return securityGroupACL(ovs.GetSgPortGroupName(sgName), acl.Direction, acl.Priority, acl.Match, acl.Action, acl.Tier), nil
}

func (c *Controller) createMissingSecurityGroupACLs(pgName string, desired ...*ovnnb.ACL) error {
	return c.createMissingACLsForPortGroup(pgName, desired...)
}

func (c *Controller) securityGroupLostACL(sg *kubeovnv1.SecurityGroup) (bool, error) {
	pgName := ovs.GetSgPortGroupName(sg.Name)
	pg, err := c.getPortGroup(pgName, true)
	if err != nil {
		return false, err
	}
	if pg == nil {
		return true, nil
	}
	allowed := make(set.Set[string], len(pg.ACLs))
	for _, uuid := range pg.ACLs {
		allowed[uuid] = struct{}{}
	}
	var existing []ovnnb.ACL
	if err := c.OVNNbTables.Table(&ovnnb.ACL{}).Filter(context.Background(), func(row *ovnnb.ACL) bool {
		_, attached := allowed[row.UUID]
		return attached && row.ExternalIDs["parent"] == pgName
	}, &existing); err != nil {
		return false, err
	}
	for _, directionRules := range []struct {
		direction ovnnb.ACLDirection
		rules     []kubeovnv1.SecurityGroupRule
	}{
		{ovnnb.ACLDirectionToLport, sg.Spec.IngressRules},
		{ovnnb.ACLDirectionFromLport, sg.Spec.EgressRules},
	} {
		for _, rule := range directionRules.rules {
			desired, buildErr := buildSecurityGroupRuleACL(sg.Name, directionRules.direction, rule, util.ConvertSGTierToOvnTier(sg.Spec.Tier))
			if buildErr != nil {
				return false, buildErr
			}
			found := false
			for _, row := range existing {
				if row.Direction == desired.Direction && row.Priority == desired.Priority && row.Match == desired.Match && row.Tier == desired.Tier {
					found = true
					break
				}
			}
			if !found {
				return true, nil
			}
		}
	}
	return false, nil
}

func (c *Controller) deleteSecurityGroup(sgName string) error {
	pgName := ovs.GetSgPortGroupName(sgName)
	if err := c.deletePortGroupACLs(pgName, "", nil); err != nil {
		return fmt.Errorf("delete acls from port group %s: %w", pgName, err)
	}
	if err := c.deleteAddressSetsByExternalIDs(map[string]string{sgKey: sgName}); err != nil {
		return err
	}
	if sgName == util.DefaultSecurityGroupName {
		lsps, err := c.listNormalLogicalSwitchPorts(true, map[string]string{"associated_sg_" + sgName: "true"})
		if err != nil {
			return err
		}
		for i := range lsps {
			ids := maps.Clone(lsps[i].ExternalIDs)
			associatedKey := "associated_sg_" + sgName
			ids[associatedKey] = "false"
			remaining := make([]string, 0)
			for group := range strings.SplitSeq(ids[sgsKey], "/") {
				if group != "" && group != sgName {
					remaining = append(remaining, group)
				}
			}
			if len(remaining) == 0 {
				delete(ids, sgsKey)
			} else {
				ids[sgsKey] = strings.Join(remaining, "/")
			}
			update := &ovnnb.LogicalSwitchPort{UUID: lsps[i].UUID, ExternalIDs: ids}
			if err := c.OVNNbTables.Table(&ovnnb.LogicalSwitchPort{}).Update(context.Background(), "lsp-sg-remove", &lsps[i], update, &update.ExternalIDs); err != nil {
				return err
			}
		}
	}
	return c.deletePortGroups(pgName)
}

func (c *Controller) syncSgLogicalPort(key string) error {
	c.sgKeyMutex.LockKey(key)
	defer func() { _ = c.sgKeyMutex.UnlockKey(key) }()
	klog.Infof("sync lsp for security group %s", key)

	// Keep deny-all membership independent of whether the group's OVN resources are ready.
	c.addOrUpdateSgQueue.Add(util.DenyAllSecurityGroup)

	sgPorts, err := c.listLogicalSwitchPorts(false, map[string]string{"associated_sg_" + key: "true"}, nil)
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
			return nil
		}
		klog.Errorf("failed to get security group %s: %v", key, err)
		return err
	}

	if err = c.setPortGroupPorts(sg.Status.PortGroup, ports); err != nil {
		klog.Errorf("add ports to port group %s: %v", sg.Status.PortGroup, err)
		return err
	}

	v4AsName := ovs.GetSgV4AssociatedName(key)
	if err := c.updateAddressSetAddresses(v4AsName, v4s...); err != nil {
		klog.Errorf("set ips to address set %s: %v", v4AsName, err)
		return err
	}

	v6AsName := ovs.GetSgV6AssociatedName(key)
	if err := c.updateAddressSetAddresses(v6AsName, v6s...); err != nil {
		klog.Errorf("set ips to address set %s: %v", v6AsName, err)
		return err
	}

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
	port, err := c.getLogicalSwitchPort(portName, false)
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

		if err = c.setLogicalSwitchPortExternalIDs(portName, map[string]string{"associated_sg_" + sgName: needAssociated}); err != nil {
			klog.Errorf("set logical switch port %s external_ids: %v", portName, err)
			return err
		}
		c.syncSgPortsQueue.Add(sgName)
	}

	if err = c.setLogicalSwitchPortExternalIDs(portName, map[string]string{"security_groups": strings.ReplaceAll(securityGroups, ",", "/")}); err != nil {
		klog.Errorf("set logical switch port %s external_ids: %v", portName, err)
		return err
	}

	// Earlier SG events may have been processed before security_groups was persisted.
	c.addOrUpdateSgQueue.Add(util.DenyAllSecurityGroup)

	return nil
}
