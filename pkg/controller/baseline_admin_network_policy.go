package controller

import (
	"errors"
	"fmt"
	"reflect"
	"strings"

	"golang.org/x/exp/collection/set"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
	v1alpha1 "sigs.k8s.io/network-policy-api/apis/v1alpha1"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnnb"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func (c *Controller) enqueueAddBanp(obj any) {
	banp := obj.(*v1alpha1.BaselineAdminNetworkPolicy)
	c.indexBaselineAdminNetworkPolicy(banp)
	key := cache.MetaObjectToName(banp).String()
	klog.V(3).Infof("enqueue add banp %s", key)
	c.addBanpQueue.Add(key)
}

func (c *Controller) enqueueDeleteBanp(obj any) {
	var bnp *v1alpha1.BaselineAdminNetworkPolicy
	switch t := obj.(type) {
	case *v1alpha1.BaselineAdminNetworkPolicy:
		bnp = t
	case cache.DeletedFinalStateUnknown:
		b, ok := t.Obj.(*v1alpha1.BaselineAdminNetworkPolicy)
		if !ok {
			klog.Warningf("unexpected object type: %T", t.Obj)
			return
		}
		bnp = b
	default:
		klog.Warningf("unexpected type: %T", obj)
		return
	}
	c.policyEventIndex.remove(policyEventRef{kind: policyEventBaselineAdminNetworkPolicy, key: bnp.Name})

	klog.V(3).Infof("enqueue delete bnp %s", cache.MetaObjectToName(bnp).String())
	c.deleteBanpQueue.Add(bnp)
}

func (c *Controller) enqueueUpdateBanp(oldObj, newObj any) {
	oldBanp := oldObj.(*v1alpha1.BaselineAdminNetworkPolicy)
	newBanp := newObj.(*v1alpha1.BaselineAdminNetworkPolicy)
	c.indexBaselineAdminNetworkPolicy(newBanp)

	// All the acls should be recreated with the following situations
	if len(oldBanp.Spec.Ingress) != len(newBanp.Spec.Ingress) || len(oldBanp.Spec.Egress) != len(newBanp.Spec.Egress) {
		c.addBanpQueue.Add(newBanp.Name)
		return
	}

	// ACLs should be updated when the name, action, or ports of an ingress/egress rule have changed.
	// The rule name is part of both the ACL name and the address set name referenced by the ACL match,
	// so a renamed rule requires the ACLs to be recreated together with the address sets.
	for index, rule := range newBanp.Spec.Ingress {
		oldRule := oldBanp.Spec.Ingress[index]
		if oldRule.Name != rule.Name || oldRule.Action != rule.Action || !reflect.DeepEqual(oldRule.Ports, rule.Ports) {
			c.addBanpQueue.Add(newBanp.Name)
			return
		}
	}

	for index, rule := range newBanp.Spec.Egress {
		oldRule := oldBanp.Spec.Egress[index]
		if oldRule.Name != rule.Name || oldRule.Action != rule.Action || !reflect.DeepEqual(oldRule.Ports, rule.Ports) {
			c.addBanpQueue.Add(newBanp.Name)
			return
		}
	}

	if oldBanp.Annotations[util.ACLActionsLogAnnotation] != newBanp.Annotations[util.ACLActionsLogAnnotation] {
		c.addBanpQueue.Add(newBanp.Name)
		return
	}
	if hasBanpNamedPort(newBanp.Spec.Ingress, newBanp.Spec.Egress) && !reflect.DeepEqual(oldBanp.Spec, newBanp.Spec) {
		c.addBanpQueue.Add(newBanp.Name)
		return
	}
	klog.V(3).Infof("enqueue update banp %s", newBanp.Name)

	// The remaining changes do not affect the acls. The port-group or address-set should be updated.
	// The port-group for anp should be updated
	if !reflect.DeepEqual(oldBanp.Spec.Subject, newBanp.Spec.Subject) {
		c.updateBanpQueue.Add(&AdminNetworkPolicyChangedDelta{key: newBanp.Name, field: ChangedSubject})
	}

	// Peer selector in ingress/egress rule has changed, the corresponding address-set need be updated
	ruleChanged := false
	var changedIngressRuleNames, changedEgressRuleNames [util.AnpMaxRules]ChangedName

	for index, rule := range newBanp.Spec.Ingress {
		oldRule := oldBanp.Spec.Ingress[index]
		if !reflect.DeepEqual(oldRule.From, rule.From) {
			changedIngressRuleNames[index] = ChangedName{curRuleName: rule.Name, isMatch: rule.Name == ""}
			ruleChanged = true
		}
	}
	if ruleChanged {
		c.updateBanpQueue.Add(&AdminNetworkPolicyChangedDelta{key: newBanp.Name, ruleNames: changedIngressRuleNames, field: ChangedIngressRule})
	}

	ruleChanged = false
	for index, rule := range newBanp.Spec.Egress {
		oldRule := oldBanp.Spec.Egress[index]
		if !reflect.DeepEqual(oldRule.To, rule.To) {
			changedEgressRuleNames[index] = ChangedName{curRuleName: rule.Name, isMatch: rule.Name == ""}
			ruleChanged = true
		}
	}
	if ruleChanged {
		c.updateBanpQueue.Add(&AdminNetworkPolicyChangedDelta{key: newBanp.Name, ruleNames: changedEgressRuleNames, field: ChangedEgressRule})
	}
}

func banpACLAction(action v1alpha1.BaselineAdminNetworkPolicyRuleAction) ovnnb.ACLAction {
	switch action {
	case v1alpha1.BaselineAdminNetworkPolicyRuleActionAllow:
		return ovnnb.ACLActionAllowRelated
	case v1alpha1.BaselineAdminNetworkPolicyRuleActionDeny:
		return ovnnb.ACLActionDrop
	}
	return ovnnb.ACLActionDrop
}

func (c *Controller) handleAddBanp(key string) (err error) {
	if c.isDistributedSharedSubnetEnabled() {
		return nil
	}
	// Only one banp with default name can be created in cluster, no need to check
	c.banpKeyMutex.LockKey(key)
	defer func() { _ = c.banpKeyMutex.UnlockKey(key) }()

	cachedBanp, err := c.banpsLister.Get(key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		return err
	}
	klog.Infof("handle add banp %s", cachedBanp.Name)
	banp := cachedBanp.DeepCopy()

	banpName := getAnpName(banp.Name)
	var logActions []string
	if banp.Annotations[util.ACLActionsLogAnnotation] != "" {
		logActions = strings.Split(banp.Annotations[util.ACLActionsLogAnnotation], ",")
	}

	// ovn portGroup/addressSet doesn't support name with '-', so we replace '-' by '.'.
	pgName := strings.ReplaceAll(banpName, "-", ".")
	if err = c.createPortGroup(pgName, map[string]string{baselineAdminNetworkPolicyKey: banpName}); err != nil {
		klog.Errorf("failed to create port group for banp %s: %v", key, err)
		return err
	}
	requestedNamedPorts := requestedNamedPortNamesBanpIngress(banp.Spec.Ingress)
	for name := range requestedNamedPortNamesBanpEgress(banp.Spec.Egress) {
		requestedNamedPorts[name] = struct{}{}
	}
	var namedPortVariants []networkPolicyNamedPortVariant
	if len(requestedNamedPorts) != 0 {
		nsSelector, podSelector := namedPortSelectorsForAnpSubject(&banp.Spec.Subject)
		selectors, err := c.namedPortSelectors(nsSelector, podSelector)
		if err != nil {
			return err
		}
		namedPortVariants, err = c.namedPortVariantsForSelectors(selectors, requestedNamedPorts, pgName)
		if err != nil {
			return err
		}
	}
	if err := c.ensurePolicyNamedPortGroups(baselineAdminNetworkPolicyKey, banpName, namedPortVariants); err != nil {
		return err
	}

	ports, err := c.fetchSelectedPods(&banp.Spec.Subject)
	if err != nil {
		klog.Errorf("failed to fetch ports belongs to banp %s: %v", key, err)
		return err
	}

	if err = c.setPortGroupPorts(pgName, ports); err != nil {
		klog.Errorf("failed to set ports %v to port group %s: %v", ports, pgName, err)
		return err
	}
	aclBuilder, err := c.adminNetworkPolicyACLBuilder()
	if err != nil {
		return err
	}

	ingressACLOps, err := c.deletePortGroupACLOps(pgName, "to-lport", nil)
	if err != nil {
		klog.Errorf("failed to generate clear operations for banp %s ingress acls: %v", key, err)
		return err
	}

	curIngressAddrSet, curEgressAddrSet, err := c.getCurrentAddrSetByName(banpName, true)
	if err != nil {
		klog.Errorf("failed to list address sets for banp %s: %v", key, err)
		return err
	}
	desiredIngressAddrSet := make(set.Set[string], len(banp.Spec.Ingress)*2)
	desiredEgressAddrSet := make(set.Set[string], len(banp.Spec.Egress)*2)

	// create ingress acl
	for index, banpr := range banp.Spec.Ingress {
		// A single address set must contain addresses of the same type and the name must be unique within table, so IPv4 and IPv6 address set should be different
		ingressAsV4Name, ingressAsV6Name := getAnpAddressSetName(pgName, banpr.Name, index, true)
		desiredIngressAddrSet.Insert(ingressAsV4Name)
		desiredIngressAddrSet.Insert(ingressAsV6Name)

		var v4Addrs, v4Addr, v6Addrs, v6Addr []string
		// This field must be defined and contain at least one item.
		for _, anprpeer := range banpr.From {
			if v4Addr, v6Addr, err = c.fetchIngressSelectedAddresses(&anprpeer); err != nil {
				klog.Errorf("failed to fetch admin network policy selected addresses, %v", err)
				return err
			}
			v4Addrs = append(v4Addrs, v4Addr...)
			v6Addrs = append(v6Addrs, v6Addr...)
		}
		klog.Infof("Banp Ingress Rule %s, selected v4 address %v, v6 address %v", banpr.Name, v4Addrs, v6Addrs)

		if err = c.createAsForAnpRule(banpName, banpr.Name, "ingress", ingressAsV4Name, v4Addrs, true); err != nil {
			klog.Error(err)
			return err
		}
		if err = c.createAsForAnpRule(banpName, banpr.Name, "ingress", ingressAsV6Name, v6Addrs, true); err != nil {
			klog.Error(err)
			return err
		}

		// use 1700-1800 for banp acl priority
		aclPriority := util.BanpACLMaxPriority - index
		aclAction := banpACLAction(banpr.Action)
		rulePorts := []v1alpha1.AdminNetworkPolicyPort{}
		if banpr.Ports != nil {
			rulePorts = *banpr.Ports
		}
		numericPorts := make([]v1alpha1.AdminNetworkPolicyPort, 0, len(rulePorts))
		for _, port := range rulePorts {
			if port.NamedPort == nil {
				numericPorts = append(numericPorts, port)
			}
		}

		if len(v4Addrs) != 0 && (len(rulePorts) == 0 || len(numericPorts) != 0) {
			aclName := fmt.Sprintf("banp/%s/ingress/%s/%d", banpName, kubeovnv1.ProtocolIPv4, index)
			ops, err := aclBuilder.UpdateAnpRuleACLOps(pgName, ingressAsV4Name, kubeovnv1.ProtocolIPv4, aclName, aclPriority, aclAction, logActions, numericPorts, true, true)
			if err != nil {
				klog.Errorf("failed to add v4 ingress acls for banp %s: %v", key, err)
				return err
			}
			ingressACLOps = append(ingressACLOps, ops...)
		}

		if len(v6Addrs) != 0 && (len(rulePorts) == 0 || len(numericPorts) != 0) {
			aclName := fmt.Sprintf("banp/%s/ingress/%s/%d", banpName, kubeovnv1.ProtocolIPv6, index)
			ops, err := aclBuilder.UpdateAnpRuleACLOps(pgName, ingressAsV6Name, kubeovnv1.ProtocolIPv6, aclName, aclPriority, aclAction, logActions, numericPorts, true, true)
			if err != nil {
				klog.Errorf("failed to add v6 ingress acls for banp %s: %v", key, err)
				return err
			}
			ingressACLOps = append(ingressACLOps, ops...)
		}
		for _, port := range rulePorts {
			if port.NamedPort == nil {
				continue
			}
			for _, variant := range namedPortVariants {
				if variant.name != *port.NamedPort {
					continue
				}
				variantPort := namedPortNumber(variant.protocol, variant.port)
				if len(v4Addrs) != 0 {
					variantACL := fmt.Sprintf("banp/%s/ingress/%s/%d/named/%s/%s/%d", banpName, kubeovnv1.ProtocolIPv4, index, variant.name, variant.protocol, variant.port)
					ops, err := aclBuilder.UpdateAnpRuleACLOps(variant.pgName, ingressAsV4Name, kubeovnv1.ProtocolIPv4, variantACL, aclPriority, aclAction, logActions, []v1alpha1.AdminNetworkPolicyPort{variantPort}, true, true)
					if err != nil {
						return err
					}
					ingressACLOps = append(ingressACLOps, ops...)
				}
				if len(v6Addrs) != 0 {
					variantACL := fmt.Sprintf("banp/%s/ingress/%s/%d/named/%s/%s/%d", banpName, kubeovnv1.ProtocolIPv6, index, variant.name, variant.protocol, variant.port)
					ops, err := aclBuilder.UpdateAnpRuleACLOps(variant.pgName, ingressAsV6Name, kubeovnv1.ProtocolIPv6, variantACL, aclPriority, aclAction, logActions, []v1alpha1.AdminNetworkPolicyPort{variantPort}, true, true)
					if err != nil {
						return err
					}
					ingressACLOps = append(ingressACLOps, ops...)
				}
			}
		}
	}

	if err := c.transactNB("add-ingress-acls", ingressACLOps...); err != nil {
		return fmt.Errorf("failed to add ingress acls for banp %s: %w", key, err)
	}
	if err := c.deleteUnusedAddrSetForAnp(curIngressAddrSet, desiredIngressAddrSet); err != nil {
		return fmt.Errorf("failed to delete unused ingress address set for banp %s: %w", key, err)
	}

	egressACLOps, err := c.deletePortGroupACLOps(pgName, "from-lport", nil)
	if err != nil {
		klog.Errorf("failed to generate clear operations for banp %s egress acls: %v", key, err)
		return err
	}
	// create egress acl
	for index, banpr := range banp.Spec.Egress {
		// A single address set must contain addresses of the same type and the name must be unique within table, so IPv4 and IPv6 address set should be different
		egressAsV4Name, egressAsV6Name := getAnpAddressSetName(pgName, banpr.Name, index, false)
		desiredEgressAddrSet.Insert(egressAsV4Name)
		desiredEgressAddrSet.Insert(egressAsV6Name)

		var v4Addrs, v4Addr, v6Addrs, v6Addr []string
		// This field must be defined and contain at least one item.
		for _, anprpeer := range banpr.To {
			if v4Addr, v6Addr, err = c.fetchBaselineEgressSelectedAddresses(&anprpeer); err != nil {
				klog.Errorf("failed to fetch admin network policy selected addresses, %v", err)
				return err
			}
			v4Addrs = append(v4Addrs, v4Addr...)
			v6Addrs = append(v6Addrs, v6Addr...)
		}
		klog.Infof("Banp Egress Rule %s, selected v4 address %v, v6 address %v", banpr.Name, v4Addrs, v6Addrs)

		if err = c.createAsForAnpRule(banpName, banpr.Name, "egress", egressAsV4Name, v4Addrs, true); err != nil {
			klog.Error(err)
			return err
		}
		if err = c.createAsForAnpRule(banpName, banpr.Name, "egress", egressAsV6Name, v6Addrs, true); err != nil {
			klog.Error(err)
			return err
		}

		aclPriority := util.BanpACLMaxPriority - index
		aclAction := banpACLAction(banpr.Action)
		rulePorts := []v1alpha1.AdminNetworkPolicyPort{}
		if banpr.Ports != nil {
			rulePorts = *banpr.Ports
		}
		numericPorts := make([]v1alpha1.AdminNetworkPolicyPort, 0, len(rulePorts))
		for _, port := range rulePorts {
			if port.NamedPort == nil {
				numericPorts = append(numericPorts, port)
			}
		}

		if len(v4Addrs) != 0 && (len(rulePorts) == 0 || len(numericPorts) != 0) {
			aclName := fmt.Sprintf("banp/%s/egress/%s/%d", banpName, kubeovnv1.ProtocolIPv4, index)
			ops, err := aclBuilder.UpdateAnpRuleACLOps(pgName, egressAsV4Name, kubeovnv1.ProtocolIPv4, aclName, aclPriority, aclAction, logActions, numericPorts, false, true)
			if err != nil {
				klog.Errorf("failed to add v4 egress acls for banp %s: %v", key, err)
				return err
			}
			egressACLOps = append(egressACLOps, ops...)
		}

		if len(v6Addrs) != 0 && (len(rulePorts) == 0 || len(numericPorts) != 0) {
			aclName := fmt.Sprintf("banp/%s/egress/%s/%d", banpName, kubeovnv1.ProtocolIPv6, index)
			ops, err := aclBuilder.UpdateAnpRuleACLOps(pgName, egressAsV6Name, kubeovnv1.ProtocolIPv6, aclName, aclPriority, aclAction, logActions, numericPorts, false, true)
			if err != nil {
				klog.Errorf("failed to add v6 egress acls for banp %s: %v", key, err)
				return err
			}
			egressACLOps = append(egressACLOps, ops...)
		}
		for _, port := range rulePorts {
			if port.NamedPort == nil {
				continue
			}
			addresses, err := c.namedPortAddressesForBanpEgressPeers(banpr.To, *port.NamedPort)
			if err != nil {
				return err
			}
			for variant, selected := range addresses {
				variantPort := namedPortNumber(variant.protocol, variant.port)
				v4Name := networkPolicyNamedPortAddressSetName(fmt.Sprintf("%s.egress", banpName), kubeovnv1.ProtocolIPv4, index, *port.NamedPort, variant)
				v6Name := networkPolicyNamedPortAddressSetName(fmt.Sprintf("%s.egress", banpName), kubeovnv1.ProtocolIPv6, index, *port.NamedPort, variant)
				if len(selected.v4) != 0 {
					if err := c.createAsForAnpRule(banpName, banpr.Name, "egress", v4Name, selected.v4, true); err != nil {
						return err
					}
					desiredEgressAddrSet.Insert(v4Name)
					aclName := fmt.Sprintf("banp/%s/egress/%s/%d/named/%s/%s/%d", banpName, kubeovnv1.ProtocolIPv4, index, *port.NamedPort, variant.protocol, variant.port)
					ops, err := aclBuilder.UpdateAnpRuleACLOps(pgName, v4Name, kubeovnv1.ProtocolIPv4, aclName, aclPriority, aclAction, logActions, []v1alpha1.AdminNetworkPolicyPort{variantPort}, false, true)
					if err != nil {
						return err
					}
					egressACLOps = append(egressACLOps, ops...)
				}
				if len(selected.v6) != 0 {
					if err := c.createAsForAnpRule(banpName, banpr.Name, "egress", v6Name, selected.v6, true); err != nil {
						return err
					}
					desiredEgressAddrSet.Insert(v6Name)
					aclName := fmt.Sprintf("banp/%s/egress/%s/%d/named/%s/%s/%d", banpName, kubeovnv1.ProtocolIPv6, index, *port.NamedPort, variant.protocol, variant.port)
					ops, err := aclBuilder.UpdateAnpRuleACLOps(pgName, v6Name, kubeovnv1.ProtocolIPv6, aclName, aclPriority, aclAction, logActions, []v1alpha1.AdminNetworkPolicyPort{variantPort}, false, true)
					if err != nil {
						return err
					}
					egressACLOps = append(egressACLOps, ops...)
				}
			}
		}
	}

	if err := c.transactNB("add-egress-acls", egressACLOps...); err != nil {
		return fmt.Errorf("failed to add egress acls for banp %s: %w", key, err)
	}
	if err := c.deleteUnusedAddrSetForAnp(curEgressAddrSet, desiredEgressAddrSet); err != nil {
		return fmt.Errorf("failed to delete unused egress address set for banp %s: %w", key, err)
	}

	return nil
}

func (c *Controller) handleDeleteBanp(banp *v1alpha1.BaselineAdminNetworkPolicy) error {
	if c.isDistributedSharedSubnetEnabled() {
		return nil
	}
	c.banpKeyMutex.LockKey(banp.Name)
	defer func() { _ = c.banpKeyMutex.UnlockKey(banp.Name) }()

	klog.Infof("handle delete banp %s", banp.Name)
	banpName := getAnpName(banp.Name)

	// ACLs related to port_group will be deleted automatically when port_group is deleted
	pgName := strings.ReplaceAll(banpName, "-", ".")
	if err := c.deletePortGroups(pgName); err != nil {
		klog.Errorf("failed to delete port group for banp %s: %v", banpName, err)
	}
	namedPortErr := c.deletePolicyNamedPortGroups(baselineAdminNetworkPolicyKey, banpName)
	if namedPortErr != nil {
		klog.Errorf("failed to delete named-port port groups for banp %s: %v", banpName, namedPortErr)
	}

	if err := c.deleteAddressSetsByExternalIDs(map[string]string{
		baselineAdminNetworkPolicyKey: fmt.Sprintf("%s/%s", banpName, "ingress"),
	}); err != nil {
		klog.Errorf("failed to delete ingress address set for banp %s: %v", banpName, err)
		return errors.Join(namedPortErr, err)
	}

	if err := c.deleteAddressSetsByExternalIDs(map[string]string{
		baselineAdminNetworkPolicyKey: fmt.Sprintf("%s/%s", banpName, "egress"),
	}); err != nil {
		klog.Errorf("failed to delete egress address set for banp %s: %v", banpName, err)
		return errors.Join(namedPortErr, err)
	}

	return namedPortErr
}

func (c *Controller) handleUpdateBanp(changed *AdminNetworkPolicyChangedDelta) error {
	if c.isDistributedSharedSubnetEnabled() {
		return nil
	}
	// Only handle updates that do not affect acls.
	c.banpKeyMutex.LockKey(changed.key)
	defer func() { _ = c.banpKeyMutex.UnlockKey(changed.key) }()
	changed.normalizeRuleNames()
	fields := changed.fieldsMask()

	cachedBanp, err := c.banpsLister.Get(changed.key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		return err
	}
	desiredBanp := cachedBanp.DeepCopy()
	klog.Infof("handle update banp %s", desiredBanp.Name)

	banpName := getAnpName(desiredBanp.Name)
	pgName := strings.ReplaceAll(banpName, "-", ".")

	// The port-group for anp should be updated
	if fields&changedFieldSubject != 0 {
		// The port-group must exist when update anp, this check should never be matched.
		if ok, err := c.portGroupExists(pgName); !ok || err != nil {
			klog.Errorf("port-group for banp %s does not exist when update banp", desiredBanp.Name)
			return err
		}

		ports, err := c.fetchSelectedPods(&desiredBanp.Spec.Subject)
		if err != nil {
			klog.Errorf("failed to fetch ports belongs to banp %s: %v", desiredBanp.Name, err)
			return err
		}

		if err = c.setPortGroupPorts(pgName, ports); err != nil {
			klog.Errorf("failed to set ports %v to port group %s: %v", ports, pgName, err)
			return err
		}
	}

	// Peer selector in ingress/egress rule has changed, so the corresponding address-set need be updated
	if fields&changedFieldIngressRule != 0 {
		ruleNames := changed.ruleNamesFor(ChangedIngressRule)
		for index, rule := range desiredBanp.Spec.Ingress {
			// Make sure the rule is changed and go on update
			if changedNameMatches(ruleNames[index], rule.Name) {
				if err := c.setAddrSetForAnpRule(banpName, pgName, rule.Name, index, rule.From, []v1alpha1.AdminNetworkPolicyEgressPeer{}, true, true); err != nil {
					klog.Errorf("failed to set ingress address-set for anp rule %s/%s, %v", banpName, rule.Name, err)
					return err
				}
			}
		}
	}

	if fields&changedFieldEgressRule != 0 {
		ruleNames := changed.ruleNamesFor(ChangedEgressRule)
		for index, rule := range desiredBanp.Spec.Egress {
			// Make sure the rule is changed and go on update
			if changedNameMatches(ruleNames[index], rule.Name) {
				if err := c.setAddrSetForBaselineAnpRule(banpName, pgName, rule.Name, index, []v1alpha1.AdminNetworkPolicyIngressPeer{}, rule.To, false, true); err != nil {
					klog.Errorf("failed to set egress address-set for banp rule %s/%s, %v", banpName, rule.Name, err)
					return err
				}
			}
		}
	}
	return nil
}
