package controller

import (
	"errors"
	"fmt"
	"net"
	"reflect"
	"slices"
	"strings"
	"unicode"

	"golang.org/x/exp/collection/set"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
	v1alpha1 "sigs.k8s.io/network-policy-api/apis/v1alpha1"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/ovs"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnnb"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

type ChangedField string

const (
	ChangedSubject     ChangedField = "Subject"
	ChangedIngressRule ChangedField = "IngressRule"
	ChangedEgressRule  ChangedField = "EgressRule"
)

type ChangedName struct {
	// the rule name can be omitted default, add isMatch to append check for rule update
	isMatch     bool
	curRuleName string
}

type AdminNetworkPolicyChangedDelta struct {
	key                string
	ruleNames          [util.AnpMaxRules]ChangedName
	ingressRuleNames   [util.AnpMaxRules]ChangedName
	egressRuleNames    [util.AnpMaxRules]ChangedName
	fields             changedFieldMask
	field              ChangedField
	DNSReconcileDone   bool
	DNSReconcileNeeded bool
}

type labelChange struct {
	oldNsLabels  map[string]string
	newNsLabels  map[string]string
	oldPodLabels map[string]string
	newPodLabels map[string]string
}

func (change labelChange) anyMatch(matcher func(map[string]string, map[string]string) bool) bool {
	return matcher(change.oldNsLabels, change.oldPodLabels) || matcher(change.newNsLabels, change.newPodLabels)
}

func (c *Controller) enqueueAddAnp(obj any) {
	anp := obj.(*v1alpha1.AdminNetworkPolicy)
	c.indexAdminNetworkPolicy(anp)
	key := cache.MetaObjectToName(anp).String()
	klog.V(3).Infof("enqueue add anp %s", key)
	c.addAnpQueue.Add(key)
}

func (c *Controller) enqueueDeleteAnp(obj any) {
	var anp *v1alpha1.AdminNetworkPolicy
	switch t := obj.(type) {
	case *v1alpha1.AdminNetworkPolicy:
		anp = t
	case cache.DeletedFinalStateUnknown:
		a, ok := t.Obj.(*v1alpha1.AdminNetworkPolicy)
		if !ok {
			klog.Warningf("unexpected object type: %T", t.Obj)
			return
		}
		anp = a
	default:
		klog.Warningf("unexpected type: %T", obj)
		return
	}
	c.policyEventIndex.remove(policyEventRef{kind: policyEventAdminNetworkPolicy, key: anp.Name})

	klog.V(3).Infof("enqueue delete anp %s", cache.MetaObjectToName(anp).String())
	c.deleteAnpQueue.Add(anp)
}

func (c *Controller) enqueueUpdateAnp(oldObj, newObj any) {
	oldAnpObj := oldObj.(*v1alpha1.AdminNetworkPolicy)
	newAnpObj := newObj.(*v1alpha1.AdminNetworkPolicy)
	c.indexAdminNetworkPolicy(newAnpObj)

	// All the acls should be recreated with the following situations
	if oldAnpObj.Spec.Priority != newAnpObj.Spec.Priority || len(oldAnpObj.Spec.Ingress) != len(newAnpObj.Spec.Ingress) || len(oldAnpObj.Spec.Egress) != len(newAnpObj.Spec.Egress) {
		c.addAnpQueue.Add(newAnpObj.Name)
		return
	}

	// ACLs should be updated when the name, action, or ports of an ingress/egress rule have changed.
	// The rule name is part of both the ACL name and the address set name referenced by the ACL match,
	// so a renamed rule requires the ACLs to be recreated together with the address sets.
	for index, rule := range newAnpObj.Spec.Ingress {
		oldRule := oldAnpObj.Spec.Ingress[index]
		if oldRule.Name != rule.Name || oldRule.Action != rule.Action || !reflect.DeepEqual(oldRule.Ports, rule.Ports) {
			// It's difficult to distinguish which rule has changed and update acls for that rule, so go through the anp add process to recreate acls.
			// If we want to get fine-grained changes over rule, maybe it's a better way to add a new queue to process the change
			c.addAnpQueue.Add(newAnpObj.Name)
			return
		}
	}

	for index, rule := range newAnpObj.Spec.Egress {
		oldRule := oldAnpObj.Spec.Egress[index]
		if oldRule.Name != rule.Name || oldRule.Action != rule.Action || !reflect.DeepEqual(oldRule.Ports, rule.Ports) {
			c.addAnpQueue.Add(newAnpObj.Name)
			return
		}
	}

	if oldAnpObj.Annotations[util.ACLActionsLogAnnotation] != newAnpObj.Annotations[util.ACLActionsLogAnnotation] {
		c.addAnpQueue.Add(newAnpObj.Name)
		return
	}
	if hasAnpNamedPort(newAnpObj.Spec.Ingress, newAnpObj.Spec.Egress) && !reflect.DeepEqual(oldAnpObj.Spec, newAnpObj.Spec) {
		c.addAnpQueue.Add(newAnpObj.Name)
		return
	}
	klog.V(3).Infof("enqueue update anp %s", newAnpObj.Name)

	// The remaining changes do not affect the acls. The port-group or address-set should be updated.
	// The port-group for anp should be updated
	if !reflect.DeepEqual(oldAnpObj.Spec.Subject, newAnpObj.Spec.Subject) {
		c.updateAnpQueue.Add(&AdminNetworkPolicyChangedDelta{key: newAnpObj.Name, field: ChangedSubject})
	}

	// Peer selector in ingress/egress rule has changed, the corresponding address-set need be updated
	ruleChanged := false
	var changedIngressRuleNames, changedEgressRuleNames [util.AnpMaxRules]ChangedName
	for index, rule := range newAnpObj.Spec.Ingress {
		oldRule := oldAnpObj.Spec.Ingress[index]
		if !reflect.DeepEqual(oldRule.From, rule.From) {
			changedIngressRuleNames[index] = ChangedName{curRuleName: rule.Name, isMatch: rule.Name == ""}
			ruleChanged = true
		}
	}
	if ruleChanged {
		c.updateAnpQueue.Add(&AdminNetworkPolicyChangedDelta{key: newAnpObj.Name, ruleNames: changedIngressRuleNames, field: ChangedIngressRule})
	}

	ruleChanged = false
	for index, rule := range newAnpObj.Spec.Egress {
		oldRule := oldAnpObj.Spec.Egress[index]
		if !reflect.DeepEqual(oldRule.To, rule.To) {
			changedEgressRuleNames[index] = ChangedName{curRuleName: rule.Name, isMatch: rule.Name == ""}
			ruleChanged = true
		}
	}
	if ruleChanged {
		c.updateAnpQueue.Add(&AdminNetworkPolicyChangedDelta{key: newAnpObj.Name, ruleNames: changedEgressRuleNames, field: ChangedEgressRule})
	}
}

func (c *Controller) handleAddAnp(key string) (err error) {
	if c.isDistributedSharedSubnetEnabled() {
		return nil
	}
	c.anpKeyMutex.LockKey(key)
	defer func() { _ = c.anpKeyMutex.UnlockKey(key) }()

	cachedAnp, err := c.anpsLister.Get(key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		return err
	}
	klog.Infof("handle add anp %s", cachedAnp.Name)
	anp := cachedAnp.DeepCopy()

	c.priorityMapMutex.Lock()
	if err := c.validateAnpConfig(anp); err != nil {
		c.priorityMapMutex.Unlock()
		klog.Errorf("failed to validate anp %s: %v", anp.Name, err)
		return err
	}
	if priority, exist := c.anpNamePrioMap[anp.Name]; exist && priority != anp.Spec.Priority {
		// anp spec's priority has been changed
		delete(c.anpPrioNameMap, priority)
	}
	// record new created anp after validation
	c.anpPrioNameMap[anp.Spec.Priority] = anp.Name
	c.anpNamePrioMap[anp.Name] = anp.Spec.Priority
	c.priorityMapMutex.Unlock()

	anpName := getAnpName(anp.Name)
	var logActions []string
	if anp.Annotations[util.ACLActionsLogAnnotation] != "" {
		logActions = strings.Split(anp.Annotations[util.ACLActionsLogAnnotation], ",")
	}

	// ovn portGroup/addressSet doesn't support name with '-', so we replace '-' by '.'.
	// This may cause conflict if two anp with name test-anp and test.anp, maybe hash is a better solution, but we do not want to lost the readability now.
	// Make sure all create operations are reentrant.
	pgName := strings.ReplaceAll(anpName, "-", ".")
	if err = c.createPortGroup(pgName, map[string]string{adminNetworkPolicyKey: anpName}); err != nil {
		klog.Errorf("failed to create port group for anp %s: %v", key, err)
		return err
	}
	requestedNamedPorts := requestedNamedPortNamesAnpIngress(anp.Spec.Ingress)
	for name := range requestedNamedPortNamesAnpEgress(anp.Spec.Egress) {
		requestedNamedPorts[name] = struct{}{}
	}
	var namedPortVariants []networkPolicyNamedPortVariant
	if len(requestedNamedPorts) != 0 {
		nsSelector, podSelector := namedPortSelectorsForAnpSubject(&anp.Spec.Subject)
		selectors, err := c.namedPortSelectors(nsSelector, podSelector)
		if err != nil {
			return err
		}
		namedPortVariants, err = c.namedPortVariantsForSelectors(selectors, requestedNamedPorts, pgName)
		if err != nil {
			return err
		}
	}
	if err := c.ensurePolicyNamedPortGroups(adminNetworkPolicyKey, anpName, namedPortVariants); err != nil {
		return err
	}

	ports, err := c.fetchSelectedPods(&anp.Spec.Subject)
	if err != nil {
		klog.Errorf("failed to fetch ports belongs to anp %s: %v", key, err)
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
		klog.Errorf("failed to generate clear operations for anp %s ingress acls: %v", key, err)
		return err
	}

	curIngressAddrSet, curEgressAddrSet, err := c.getCurrentAddrSetByName(anpName, false)
	if err != nil {
		klog.Errorf("failed to list address sets for anp %s: %v", key, err)
		return err
	}
	desiredIngressAddrSet := make(set.Set[string], len(anp.Spec.Ingress)*2)
	desiredEgressAddrSet := make(set.Set[string], len(anp.Spec.Egress)*2)

	// create ingress acl
	for index, anpr := range anp.Spec.Ingress {
		// A single address set must contain addresses of the same type and the name must be unique within table, so IPv4 and IPv6 address set should be different
		ingressAsV4Name, ingressAsV6Name := getAnpAddressSetName(pgName, anpr.Name, index, true)
		desiredIngressAddrSet.Insert(ingressAsV4Name)
		desiredIngressAddrSet.Insert(ingressAsV6Name)

		var v4Addrs, v4Addr, v6Addrs, v6Addr []string
		// This field must be defined and contain at least one item.
		for _, anprpeer := range anpr.From {
			if v4Addr, v6Addr, err = c.fetchIngressSelectedAddresses(&anprpeer); err != nil {
				klog.Errorf("failed to fetch admin network policy selected addresses, %v", err)
				return err
			}
			v4Addrs = append(v4Addrs, v4Addr...)
			v6Addrs = append(v6Addrs, v6Addr...)
		}
		klog.Infof("anp %s, ingress rule %s, selected v4 address %v, v6 address %v", anpName, anpr.Name, v4Addrs, v6Addrs)

		if err = c.createAsForAnpRule(anpName, anpr.Name, "ingress", ingressAsV4Name, v4Addrs, false); err != nil {
			klog.Error(err)
			return err
		}
		if err = c.createAsForAnpRule(anpName, anpr.Name, "ingress", ingressAsV6Name, v6Addrs, false); err != nil {
			klog.Error(err)
			return err
		}

		aclPriority := util.AnpACLMaxPriority - int(anp.Spec.Priority*100) - index
		aclAction := anpACLAction(anpr.Action)
		rulePorts := []v1alpha1.AdminNetworkPolicyPort{}
		if anpr.Ports != nil {
			rulePorts = *anpr.Ports
		}
		numericPorts := make([]v1alpha1.AdminNetworkPolicyPort, 0, len(rulePorts))
		for _, port := range rulePorts {
			if port.NamedPort == nil {
				numericPorts = append(numericPorts, port)
			}
		}

		if len(v4Addrs) != 0 && (len(rulePorts) == 0 || len(numericPorts) != 0) {
			aclName := fmt.Sprintf("anp/%s/ingress/%s/%d", anpName, kubeovnv1.ProtocolIPv4, index)
			ops, err := aclBuilder.UpdateAnpRuleACLOps(pgName, ingressAsV4Name, kubeovnv1.ProtocolIPv4, aclName, aclPriority, aclAction, logActions, numericPorts, true, false)
			if err != nil {
				klog.Errorf("failed to add v4 ingress acls for anp %s: %v", key, err)
				return err
			}
			ingressACLOps = append(ingressACLOps, ops...)
		}

		if len(v6Addrs) != 0 && (len(rulePorts) == 0 || len(numericPorts) != 0) {
			aclName := fmt.Sprintf("anp/%s/ingress/%s/%d", anpName, kubeovnv1.ProtocolIPv6, index)
			ops, err := aclBuilder.UpdateAnpRuleACLOps(pgName, ingressAsV6Name, kubeovnv1.ProtocolIPv6, aclName, aclPriority, aclAction, logActions, numericPorts, true, false)
			if err != nil {
				klog.Errorf("failed to add v6 ingress acls for anp %s: %v", key, err)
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
					variantACL := fmt.Sprintf("anp/%s/ingress/%s/%d/named/%s/%s/%d", anpName, kubeovnv1.ProtocolIPv4, index, variant.name, variant.protocol, variant.port)
					ops, err := aclBuilder.UpdateAnpRuleACLOps(variant.pgName, ingressAsV4Name, kubeovnv1.ProtocolIPv4, variantACL, aclPriority, aclAction, logActions, []v1alpha1.AdminNetworkPolicyPort{variantPort}, true, false)
					if err != nil {
						return err
					}
					ingressACLOps = append(ingressACLOps, ops...)
				}
				if len(v6Addrs) != 0 {
					variantACL := fmt.Sprintf("anp/%s/ingress/%s/%d/named/%s/%s/%d", anpName, kubeovnv1.ProtocolIPv6, index, variant.name, variant.protocol, variant.port)
					ops, err := aclBuilder.UpdateAnpRuleACLOps(variant.pgName, ingressAsV6Name, kubeovnv1.ProtocolIPv6, variantACL, aclPriority, aclAction, logActions, []v1alpha1.AdminNetworkPolicyPort{variantPort}, true, false)
					if err != nil {
						return err
					}
					ingressACLOps = append(ingressACLOps, ops...)
				}
			}
		}
	}

	if err := c.transactNB("add-ingress-acls", ingressACLOps...); err != nil {
		return fmt.Errorf("failed to add ingress acls for anp %s: %w", key, err)
	}
	if err := c.deleteUnusedAddrSetForAnp(curIngressAddrSet, desiredIngressAddrSet); err != nil {
		return fmt.Errorf("failed to delete unused ingress address set for anp %s: %w", key, err)
	}

	egressACLOps, err := c.deletePortGroupACLOps(pgName, "from-lport", nil)
	if err != nil {
		klog.Errorf("failed to generate clear operations for anp %s egress acls: %v", key, err)
		return err
	}

	// Reconcile DNSNameResolvers for all collected domain names
	if c.config.EnableDNSNameResolver {
		if err := c.reconcileAnpDNSNameResolvers(anpName, anp); err != nil {
			klog.Errorf("failed to reconcile DNSNameResolvers for ANP %s: %v", anpName, err)
			return err
		}
	}

	// create egress acl
	for index, anpr := range anp.Spec.Egress {
		// A single address set must contain addresses of the same type and the name must be unique within table, so IPv4 and IPv6 address set should be different
		egressAsV4Name, egressAsV6Name := getAnpAddressSetName(pgName, anpr.Name, index, false)
		desiredEgressAddrSet.Insert(egressAsV4Name)
		desiredEgressAddrSet.Insert(egressAsV6Name)

		var v4Addrs, v4Addr, v6Addrs, v6Addr []string
		hasDomainNames := false
		// This field must be defined and contain at least one item.
		for _, anprpeer := range anpr.To {
			if v4Addr, v6Addr, err = c.fetchEgressSelectedAddresses(&anprpeer); err != nil {
				klog.Errorf("failed to fetch admin network policy selected addresses, %v", err)
				return err
			}
			v4Addrs = append(v4Addrs, v4Addr...)
			v6Addrs = append(v6Addrs, v6Addr...)

			// Check if this peer has domain names
			hasDomainNames = hasDomainNames || len(anprpeer.DomainNames) > 0
		}
		klog.Infof("anp %s, egress rule %s, selected v4 address %v, v6 address %v", anpName, anpr.Name, v4Addrs, v6Addrs)

		if err = c.createAsForAnpRule(anpName, anpr.Name, "egress", egressAsV4Name, v4Addrs, false); err != nil {
			klog.Error(err)
			return err
		}
		if err = c.createAsForAnpRule(anpName, anpr.Name, "egress", egressAsV6Name, v6Addrs, false); err != nil {
			klog.Error(err)
			return err
		}

		aclPriority := util.AnpACLMaxPriority - int(anp.Spec.Priority*100) - index
		aclAction := anpACLAction(anpr.Action)
		rulePorts := []v1alpha1.AdminNetworkPolicyPort{}
		if anpr.Ports != nil {
			rulePorts = *anpr.Ports
		}
		numericPorts := make([]v1alpha1.AdminNetworkPolicyPort, 0, len(rulePorts))
		for _, port := range rulePorts {
			if port.NamedPort == nil {
				numericPorts = append(numericPorts, port)
			}
		}

		// Create ACL rules if we have IP addresses OR domain names
		// Domain names may not be resolved initially but will be updated later
		if (len(v4Addrs) != 0 || hasDomainNames) && (len(rulePorts) == 0 || len(numericPorts) != 0) {
			aclName := fmt.Sprintf("anp/%s/egress/%s/%d", anpName, kubeovnv1.ProtocolIPv4, index)
			ops, err := aclBuilder.UpdateAnpRuleACLOps(pgName, egressAsV4Name, kubeovnv1.ProtocolIPv4, aclName, aclPriority, aclAction, logActions, numericPorts, false, false)
			if err != nil {
				klog.Errorf("failed to add v4 egress acls for anp %s: %v", key, err)
				return err
			}
			egressACLOps = append(egressACLOps, ops...)
		}

		if (len(v6Addrs) != 0 || hasDomainNames) && (len(rulePorts) == 0 || len(numericPorts) != 0) {
			aclName := fmt.Sprintf("anp/%s/egress/%s/%d", anpName, kubeovnv1.ProtocolIPv6, index)
			ops, err := aclBuilder.UpdateAnpRuleACLOps(pgName, egressAsV6Name, kubeovnv1.ProtocolIPv6, aclName, aclPriority, aclAction, logActions, numericPorts, false, false)
			if err != nil {
				klog.Errorf("failed to add v6 egress acls for anp %s: %v", key, err)
				return err
			}
			egressACLOps = append(egressACLOps, ops...)
		}
		for _, port := range rulePorts {
			if port.NamedPort == nil {
				continue
			}
			addresses, err := c.namedPortAddressesForAnpEgressPeers(anpr.To, *port.NamedPort)
			if err != nil {
				return err
			}
			for variant, selected := range addresses {
				variantPort := namedPortNumber(variant.protocol, variant.port)
				v4Name := networkPolicyNamedPortAddressSetName(fmt.Sprintf("%s.egress", anpName), kubeovnv1.ProtocolIPv4, index, *port.NamedPort, variant)
				v6Name := networkPolicyNamedPortAddressSetName(fmt.Sprintf("%s.egress", anpName), kubeovnv1.ProtocolIPv6, index, *port.NamedPort, variant)
				if len(selected.v4) != 0 {
					if err := c.createAsForAnpRule(anpName, anpr.Name, "egress", v4Name, selected.v4, false); err != nil {
						return err
					}
					desiredEgressAddrSet.Insert(v4Name)
					aclName := fmt.Sprintf("anp/%s/egress/%s/%d/named/%s/%s/%d", anpName, kubeovnv1.ProtocolIPv4, index, *port.NamedPort, variant.protocol, variant.port)
					ops, err := aclBuilder.UpdateAnpRuleACLOps(pgName, v4Name, kubeovnv1.ProtocolIPv4, aclName, aclPriority, aclAction, logActions, []v1alpha1.AdminNetworkPolicyPort{variantPort}, false, false)
					if err != nil {
						return err
					}
					egressACLOps = append(egressACLOps, ops...)
				}
				if len(selected.v6) != 0 {
					if err := c.createAsForAnpRule(anpName, anpr.Name, "egress", v6Name, selected.v6, false); err != nil {
						return err
					}
					desiredEgressAddrSet.Insert(v6Name)
					aclName := fmt.Sprintf("anp/%s/egress/%s/%d/named/%s/%s/%d", anpName, kubeovnv1.ProtocolIPv6, index, *port.NamedPort, variant.protocol, variant.port)
					ops, err := aclBuilder.UpdateAnpRuleACLOps(pgName, v6Name, kubeovnv1.ProtocolIPv6, aclName, aclPriority, aclAction, logActions, []v1alpha1.AdminNetworkPolicyPort{variantPort}, false, false)
					if err != nil {
						return err
					}
					egressACLOps = append(egressACLOps, ops...)
				}
			}
		}
	}

	if err := c.transactNB("add-egress-acls", egressACLOps...); err != nil {
		return fmt.Errorf("failed to add egress acls for anp %s: %w", key, err)
	}
	if err := c.deleteUnusedAddrSetForAnp(curEgressAddrSet, desiredEgressAddrSet); err != nil {
		return fmt.Errorf("failed to delete unused egress address set for anp %s: %w", key, err)
	}

	return nil
}

func (c *Controller) handleDeleteAnp(anp *v1alpha1.AdminNetworkPolicy) error {
	if c.isDistributedSharedSubnetEnabled() {
		return nil
	}
	c.anpKeyMutex.LockKey(anp.Name)
	defer func() { _ = c.anpKeyMutex.UnlockKey(anp.Name) }()

	klog.Infof("handle delete admin network policy %s", anp.Name)
	c.priorityMapMutex.Lock()
	delete(c.anpPrioNameMap, anp.Spec.Priority)
	delete(c.anpNamePrioMap, anp.Name)
	c.priorityMapMutex.Unlock()

	anpName := getAnpName(anp.Name)

	// ACLs related to port_group will be deleted automatically when port_group is deleted
	pgName := strings.ReplaceAll(anpName, "-", ".")
	if err := c.deletePortGroups(pgName); err != nil {
		klog.Errorf("failed to delete port group for anp %s: %v", anpName, err)
	}
	namedPortErr := c.deletePolicyNamedPortGroups(adminNetworkPolicyKey, anpName)
	if namedPortErr != nil {
		klog.Errorf("failed to delete named-port port groups for anp %s: %v", anpName, namedPortErr)
	}

	if err := c.deleteAddressSetsByExternalIDs(map[string]string{
		adminNetworkPolicyKey: fmt.Sprintf("%s/%s", anpName, "ingress"),
	}); err != nil {
		klog.Errorf("failed to delete ingress address set for anp %s: %v", anpName, err)
		return errors.Join(namedPortErr, err)
	}

	if err := c.deleteAddressSetsByExternalIDs(map[string]string{
		adminNetworkPolicyKey: fmt.Sprintf("%s/%s", anpName, "egress"),
	}); err != nil {
		klog.Errorf("failed to delete egress address set for anp %s: %v", anpName, err)
		return errors.Join(namedPortErr, err)
	}

	// Delete all DNSNameResolver CRs associated with this ANP
	if c.config.EnableDNSNameResolver {
		if err := c.reconcileDNSNameResolversForANP(anpName, []string{}); err != nil {
			klog.Errorf("failed to delete DNSNameResolver CRs for anp %s: %v", anpName, err)
			return errors.Join(namedPortErr, err)
		}
	}

	return namedPortErr
}

func (c *Controller) handleUpdateAnp(changed *AdminNetworkPolicyChangedDelta) error {
	if c.isDistributedSharedSubnetEnabled() {
		return nil
	}
	// Only handle updates that do not affect acls.
	c.anpKeyMutex.LockKey(changed.key)
	defer func() { _ = c.anpKeyMutex.UnlockKey(changed.key) }()
	changed.normalizeRuleNames()
	fields := changed.fieldsMask()

	klog.Infof("handleUpdateAnp: processing ANP %s, field=%s, DNSReconcileDone=%v",
		changed.key, changed.field, changed.DNSReconcileDone)

	cachedAnp, err := c.anpsLister.Get(changed.key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		return err
	}
	desiredAnp := cachedAnp.DeepCopy()
	klog.Infof("handle update admin network policy %s", desiredAnp.Name)

	// Verify the ANP is correctly written before changing any OVN resources.
	c.priorityMapMutex.RLock()
	err = c.validateAnpConfig(desiredAnp)
	c.priorityMapMutex.RUnlock()
	if err != nil {
		klog.Errorf("failed to validate anp %s: %v", desiredAnp.Name, err)
		return err
	}

	anpName := getAnpName(desiredAnp.Name)
	pgName := strings.ReplaceAll(anpName, "-", ".")

	// The port-group for anp should be updated
	if fields&changedFieldSubject != 0 {
		// The port-group must exist when update anp, this check should never be matched.
		if ok, err := c.portGroupExists(pgName); !ok || err != nil {
			klog.Errorf("port-group for anp %s does not exist when update anp", desiredAnp.Name)
			return err
		}

		ports, err := c.fetchSelectedPods(&desiredAnp.Spec.Subject)
		if err != nil {
			klog.Errorf("failed to fetch ports belongs to anp %s: %v", desiredAnp.Name, err)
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
		for index, rule := range desiredAnp.Spec.Ingress {
			// Make sure the rule is changed and go on update
			if changedNameMatches(ruleNames[index], rule.Name) {
				if err := c.setAddrSetForAnpRule(anpName, pgName, rule.Name, index, rule.From, []v1alpha1.AdminNetworkPolicyEgressPeer{}, true, false); err != nil {
					klog.Errorf("failed to set ingress address-set for anp rule %s/%s, %v", anpName, rule.Name, err)
					return err
				}
			}
		}
	}

	if fields&changedFieldEgressRule != 0 {
		ruleNames := changed.ruleNamesFor(ChangedEgressRule)
		needDNSReconcile := c.config.EnableDNSNameResolver && (changed.DNSReconcileNeeded || !changed.DNSReconcileDone)
		for index, rule := range desiredAnp.Spec.Egress {
			// Check if we need to update address sets (rule changed or DNS reconciliation needed)
			needAddrSetUpdate := changedNameMatches(ruleNames[index], rule.Name) || changed.DNSReconcileDone

			if needAddrSetUpdate {
				if err := c.setAddrSetForAnpRule(anpName, pgName, rule.Name, index, []v1alpha1.AdminNetworkPolicyIngressPeer{}, rule.To, false, false); err != nil {
					klog.Errorf("failed to set egress address-set for anp rule %s/%s, %v", anpName, rule.Name, err)
					return err
				}
			}
		}
		if needDNSReconcile {
			if err := c.reconcileAnpDNSNameResolvers(anpName, desiredAnp); err != nil {
				klog.Errorf("failed to reconcile DNSNameResolvers for ANP %s: %v", anpName, err)
				return err
			}
		}
	}

	return nil
}

func (c *Controller) validateAnpConfig(anp *v1alpha1.AdminNetworkPolicy) error {
	if hasAnpDomainNames(anp) && !c.config.EnableDNSNameResolver {
		return errors.New("DNSNameResolver is disabled but domain names are specified")
	}

	// The behavior is undefined if two ANP objects have same priority.
	if anpName, exist := c.anpPrioNameMap[anp.Spec.Priority]; exist && anpName != anp.Name {
		err := fmt.Errorf("can not create anp with same priority %d, exist one is %s, new created is %s", anp.Spec.Priority, anpName, anp.Name)
		klog.Error(err)
		return err
	}

	// We have noticed redhat's discussion about ACL priority in https://bugzilla.redhat.com/show_bug.cgi?id=2175752
	// After discussion, we decided to use the same range of priorities(20000-30000). Pay tribute to the developers of redhat.
	if anp.Spec.Priority > util.AnpMaxPriority {
		err := fmt.Errorf("the priority of anp %s is greater than max value %d", anp.Name, util.AnpMaxPriority)
		klog.Error(err)
		return err
	}

	if len(anp.Spec.Ingress) > util.AnpMaxRules || len(anp.Spec.Egress) > util.AnpMaxRules {
		err := fmt.Errorf("at most %d rules can be create in anp ingress/egress, ingress rules num %d and egress rules num %d in anp %s", util.AnpMaxRules, len(anp.Spec.Ingress), len(anp.Spec.Egress), anp.Name)
		klog.Error(err)
		return err
	}

	return nil
}

func hasAnpDomainNames(anp *v1alpha1.AdminNetworkPolicy) bool {
	for _, rule := range anp.Spec.Egress {
		for _, peer := range rule.To {
			if len(peer.DomainNames) != 0 {
				return true
			}
		}
	}
	return false
}

func getAnpDomainNames(anp *v1alpha1.AdminNetworkPolicy) (domainNames []string) {
	for _, rule := range anp.Spec.Egress {
		for _, peer := range rule.To {
			for _, domainName := range peer.DomainNames {
				domainNames = append(domainNames, string(domainName))
			}
		}
	}
	return domainNames
}

func (c *Controller) reconcileAnpDNSNameResolvers(anpName string, anp *v1alpha1.AdminNetworkPolicy) error {
	return c.reconcileDNSNameResolversForANP(anpName, getAnpDomainNames(anp))
}

func (c *Controller) fetchSelectedPods(anpSubject *v1alpha1.AdminNetworkPolicySubject) ([]string, error) {
	var ports []string

	// Exactly one field must be set.
	if anpSubject.Namespaces != nil {
		nsSelector, err := metav1.LabelSelectorAsSelector(anpSubject.Namespaces)
		if err != nil {
			return nil, fmt.Errorf("error creating ns label selector, %w", err)
		}

		ports, _, _, err = c.fetchPods(nsSelector, labels.Everything())
		if err != nil {
			return nil, fmt.Errorf("failed to fetch pods, %w", err)
		}
	} else if anpSubject.Pods != nil {
		nsSelector, err := metav1.LabelSelectorAsSelector(&anpSubject.Pods.NamespaceSelector)
		if err != nil {
			return nil, fmt.Errorf("error creating ns label selector, %w", err)
		}
		podSelector, err := metav1.LabelSelectorAsSelector(&anpSubject.Pods.PodSelector)
		if err != nil {
			return nil, fmt.Errorf("error creating pod label selector, %w", err)
		}

		ports, _, _, err = c.fetchPods(nsSelector, podSelector)
		if err != nil {
			return nil, fmt.Errorf("failed to fetch pods, %w", err)
		}
	}
	klog.Infof("get selected ports for subject, %v", ports)
	return ports, nil
}

func (c *Controller) fetchPods(nsSelector, podSelector labels.Selector) ([]string, []string, []string, error) {
	for range policySelectorCacheScanAttempts {
		generation := c.policySelectorCacheGeneration()
		ports, v4Addresses, v6Addresses, err := c.fetchPodsOnce(nsSelector, podSelector, generation)
		if err != nil {
			return nil, nil, nil, err
		}
		if generation == c.policySelectorCacheGeneration() {
			return ports, v4Addresses, v6Addresses, nil
		}
	}
	return nil, nil, nil, errors.New("policy selector cache invalidated during pod scan")
}

func (c *Controller) fetchPodsOnce(nsSelector, podSelector labels.Selector, generation uint64) ([]string, []string, []string, error) {
	cacheKey := nsSelector.String() + "\x00" + podSelector.String()
	if ports, v4Addresses, v6Addresses, ok := c.getPolicyPodScanCache(cacheKey, generation); ok {
		return ports, v4Addresses, v6Addresses, nil
	}

	ports := make([]string, 0, util.AnpMaxRules)
	v4Addresses := make([]string, 0, util.AnpMaxRules)
	v6Addresses := make([]string, 0, util.AnpMaxRules)

	namespaces, err := c.namespacesLister.List(nsSelector)
	if err != nil {
		klog.Errorf("failed to list namespaces: %v", err)
		return nil, nil, nil, err
	}

	klog.V(3).Infof("fetch pod ports/addresses, namespace selector is %s, pod selector is %s", nsSelector.String(), podSelector.String())
	for _, namespace := range namespaces {
		pods, err := c.podsLister.Pods(namespace.Name).List(podSelector)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("failed to list pods, %w", err)
		}

		for _, pod := range pods {
			if pod.Spec.HostNetwork {
				continue
			}
			podName := c.getNameByPod(pod)

			podNets, err := c.getPodKubeovnNets(pod)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("failed to get pod networks, %w", err)
			}

			for _, podNet := range podNets {
				if !isOvnSubnet(podNet.Subnet) {
					continue
				}

				if pod.Annotations[fmt.Sprintf(util.AllocatedAnnotationTemplate, podNet.ProviderName)] == "true" {
					ports = append(ports, ovs.PodNameToPortName(podName, pod.Namespace, podNet.ProviderName))

					podIPAnnotation := pod.Annotations[fmt.Sprintf(util.IPAddressAnnotationTemplate, podNet.ProviderName)]
					podIPs := strings.SplitSeq(podIPAnnotation, ",")
					for podIP := range podIPs {
						switch util.CheckProtocol(podIP) {
						case kubeovnv1.ProtocolIPv4:
							v4Addresses = append(v4Addresses, podIP)
						case kubeovnv1.ProtocolIPv6:
							v6Addresses = append(v6Addresses, podIP)
						}
					}
				}
			}
		}
	}

	c.setPolicyPodScanCache(cacheKey, ports, v4Addresses, v6Addresses, generation)
	return ports, v4Addresses, v6Addresses, nil
}

func (c *Controller) fetchIngressSelectedAddresses(ingressPeer *v1alpha1.AdminNetworkPolicyIngressPeer) ([]string, []string, error) {
	var v4Addresses, v6Addresses []string

	// Exactly one of the selector pointers must be set for a given peer.
	if ingressPeer.Namespaces != nil {
		nsSelector, err := metav1.LabelSelectorAsSelector(ingressPeer.Namespaces)
		if err != nil {
			return nil, nil, fmt.Errorf("error creating ns label selector, %w", err)
		}

		_, v4Addresses, v6Addresses, err = c.fetchPods(nsSelector, labels.Everything())
		if err != nil {
			return nil, nil, fmt.Errorf("failed to fetch ingress peer addresses, %w", err)
		}
	} else if ingressPeer.Pods != nil {
		nsSelector, err := metav1.LabelSelectorAsSelector(&ingressPeer.Pods.NamespaceSelector)
		if err != nil {
			return nil, nil, fmt.Errorf("error creating ns label selector, %w", err)
		}
		podSelector, err := metav1.LabelSelectorAsSelector(&ingressPeer.Pods.PodSelector)
		if err != nil {
			return nil, nil, fmt.Errorf("error creating pod label selector, %w", err)
		}

		_, v4Addresses, v6Addresses, err = c.fetchPods(nsSelector, podSelector)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to fetch ingress peer addresses, %w", err)
		}
	}

	return v4Addresses, v6Addresses, nil
}

func (c *Controller) fetchEgressSelectedAddresses(egressPeer *v1alpha1.AdminNetworkPolicyEgressPeer) ([]string, []string, error) {
	return c.fetchEgressSelectedAddressesCommon(egressPeer.Namespaces, egressPeer.Pods, egressPeer.Nodes, egressPeer.Networks, egressPeer.DomainNames)
}

func (c *Controller) fetchBaselineEgressSelectedAddresses(egressPeer *v1alpha1.BaselineAdminNetworkPolicyEgressPeer) ([]string, []string, error) {
	return c.fetchEgressSelectedAddressesCommon(egressPeer.Namespaces, egressPeer.Pods, egressPeer.Nodes, egressPeer.Networks, nil)
}

func (c *Controller) fetchEgressSelectedAddressesCommon(namespaces *metav1.LabelSelector, pods *v1alpha1.NamespacedPod, nodes *metav1.LabelSelector, networks []v1alpha1.CIDR, domainNames []v1alpha1.DomainName) ([]string, []string, error) {
	var v4Addresses, v6Addresses []string

	// Exactly one of the selector pointers must be set for a given peer.
	switch {
	case namespaces != nil:
		nsSelector, err := metav1.LabelSelectorAsSelector(namespaces)
		if err != nil {
			return nil, nil, fmt.Errorf("error creating ns label selector, %w", err)
		}

		_, v4Addresses, v6Addresses, err = c.fetchPods(nsSelector, labels.Everything())
		if err != nil {
			return nil, nil, fmt.Errorf("failed to fetch egress peer addresses, %w", err)
		}
	case pods != nil:
		nsSelector, err := metav1.LabelSelectorAsSelector(&pods.NamespaceSelector)
		if err != nil {
			return nil, nil, fmt.Errorf("error creating ns label selector, %w", err)
		}
		podSelector, err := metav1.LabelSelectorAsSelector(&pods.PodSelector)
		if err != nil {
			return nil, nil, fmt.Errorf("error creating pod label selector, %w", err)
		}

		_, v4Addresses, v6Addresses, err = c.fetchPods(nsSelector, podSelector)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to fetch egress peer addresses, %w", err)
		}
	case nodes != nil:
		nodesSelector, err := metav1.LabelSelectorAsSelector(nodes)
		if err != nil {
			return nil, nil, fmt.Errorf("error creating nodes label selector, %w", err)
		}
		v4Addresses, v6Addresses, err = c.fetchNodesAddrs(nodesSelector)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to fetch egress peer addresses, %w", err)
		}
	case len(networks) != 0:
		v4Addresses, v6Addresses = fetchCIDRAddrs(networks)
	case len(domainNames) != 0:
		// DomainNames field is present - resolve addresses from DNSNameResolver
		if !c.config.EnableDNSNameResolver {
			return nil, nil, fmt.Errorf("DNSNameResolver is disabled but domain names are specified: %v", domainNames)
		}
		klog.Infof("DomainNames detected in egress peer: %v", domainNames)
		var err error
		v4Addresses, v6Addresses, err = c.resolveDomainNames(domainNames)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to resolve domain names: %w", err)
		}
	default:
		return nil, nil, errors.New("at least one egressPeer must be specified")
	}

	return v4Addresses, v6Addresses, nil
}

// resolveDomainNames resolves domain names to IP addresses using DNSNameResolver lister
func (c *Controller) resolveDomainNames(domainNames []v1alpha1.DomainName) ([]string, []string, error) {
	var allV4Addresses, allV6Addresses []string

	for _, domainName := range domainNames {
		// O(1) lookup via the Spec.Name informer index instead of listing all resolvers
		objs, err := c.dnsNameResolverIndexer.ByIndex(IndexDNSNameResolverByName, string(domainName))
		if err != nil {
			klog.Errorf("failed to query DNSNameResolver index for domain %s: %v", domainName, err)
			continue
		}
		if len(objs) == 0 {
			klog.V(3).Infof("No DNSNameResolver found for domain %s, skipping", domainName)
			continue
		}
		foundResolver, ok := objs[0].(*kubeovnv1.DNSNameResolver)
		if !ok {
			continue
		}

		// Get resolved addresses from DNSNameResolver
		v4Addresses, v6Addresses, err := getResolvedAddressesFromDNSNameResolver(foundResolver)
		if err != nil {
			klog.Errorf("Failed to get resolved addresses from DNSNameResolver %s: %v", foundResolver.Name, err)
			continue
		}

		allV4Addresses = append(allV4Addresses, v4Addresses...)
		allV6Addresses = append(allV6Addresses, v6Addresses...)
	}

	return allV4Addresses, allV6Addresses, nil
}

func (c *Controller) createAsForAnpRule(anpName, ruleName, direction, asName string, addresses []string, isBanp bool) error {
	var err error
	if isBanp {
		err = c.createAddressSet(asName, map[string]string{
			baselineAdminNetworkPolicyKey: fmt.Sprintf("%s/%s", anpName, direction),
		})
	} else {
		err = c.createAddressSet(asName, map[string]string{
			adminNetworkPolicyKey: fmt.Sprintf("%s/%s", anpName, direction),
		})
	}
	if err != nil {
		klog.Errorf("failed to create ovn address set %s for anp/banp rule %s/%s: %v", asName, anpName, ruleName, err)
		return err
	}

	if err := c.updateAddressSetAddresses(asName, addresses...); err != nil {
		klog.Errorf("failed to set addresses %q to address set %s: %v", strings.Join(addresses, ","), asName, err)
		return err
	}

	return nil
}

func (c *Controller) getCurrentAddrSetByName(anpName string, isBanp bool) (set.Set[string], set.Set[string], error) {
	curIngressAddrSet := set.Of[string]()
	curEgressAddrSet := set.Of[string]()
	var ass []ovnnb.AddressSet
	var err error

	// anp and banp can use same name, so depends on the external_ids key field to distinguish
	if isBanp {
		ass, err = c.listAddressSets(map[string]string{
			baselineAdminNetworkPolicyKey: fmt.Sprintf("%s/%s", anpName, "ingress"),
		})
	} else {
		ass, err = c.listAddressSets(map[string]string{
			adminNetworkPolicyKey: fmt.Sprintf("%s/%s", anpName, "ingress"),
		})
	}
	if err != nil {
		klog.Errorf("failed to list ingress address sets for anp/banp %s: %v", anpName, err)
		return curIngressAddrSet, curEgressAddrSet, err
	}
	for _, as := range ass {
		curIngressAddrSet.Insert(as.Name)
	}

	if isBanp {
		ass, err = c.listAddressSets(map[string]string{
			baselineAdminNetworkPolicyKey: fmt.Sprintf("%s/%s", anpName, "egress"),
		})
	} else {
		ass, err = c.listAddressSets(map[string]string{
			adminNetworkPolicyKey: fmt.Sprintf("%s/%s", anpName, "egress"),
		})
	}
	if err != nil {
		klog.Errorf("failed to list egress address sets for anp/banp %s: %v", anpName, err)
		return curIngressAddrSet, curEgressAddrSet, err
	}
	for _, as := range ass {
		curEgressAddrSet.Insert(as.Name)
	}

	return curIngressAddrSet, curEgressAddrSet, nil
}

func (c *Controller) deleteUnusedAddrSetForAnp(curAddrSet, desiredAddrSet set.Set[string]) error {
	toDel := slices.Sorted(curAddrSet.Difference(desiredAddrSet).All())

	for _, asName := range toDel {
		if err := c.deleteAddressSets(asName); err != nil {
			klog.Errorf("failed to delete address set %s, %v", asName, err)
			return err
		}
	}

	return nil
}

func (c *Controller) setAddrSetForAnpRule(anpName, pgName, ruleName string, index int, from []v1alpha1.AdminNetworkPolicyIngressPeer, to []v1alpha1.AdminNetworkPolicyEgressPeer, isIngress, isBanp bool) error {
	return c.setAddrSetForAnpRuleCommon(anpName, pgName, ruleName, index, from, to, nil, isIngress, isBanp)
}

func (c *Controller) setAddrSetForBaselineAnpRule(anpName, pgName, ruleName string, index int, from []v1alpha1.AdminNetworkPolicyIngressPeer, to []v1alpha1.BaselineAdminNetworkPolicyEgressPeer, isIngress, isBanp bool) error {
	return c.setAddrSetForAnpRuleCommon(anpName, pgName, ruleName, index, from, nil, to, isIngress, isBanp)
}

func (c *Controller) setAddrSetForAnpRuleCommon(anpName, pgName, ruleName string, index int, from []v1alpha1.AdminNetworkPolicyIngressPeer, to []v1alpha1.AdminNetworkPolicyEgressPeer, baselineTo []v1alpha1.BaselineAdminNetworkPolicyEgressPeer, isIngress, isBanp bool) error {
	// A single address set must contain addresses of the same type and the name must be unique within table, so IPv4 and IPv6 address set should be different

	var v4Addrs, v4Addr, v6Addrs, v6Addr []string
	var err error
	if isIngress {
		for _, anprpeer := range from {
			if v4Addr, v6Addr, err = c.fetchIngressSelectedAddresses(&anprpeer); err != nil {
				klog.Errorf("failed to fetch anp/banp ingress selected addresses, %v", err)
				return err
			}
			v4Addrs = append(v4Addrs, v4Addr...)
			v6Addrs = append(v6Addrs, v6Addr...)
		}
		klog.Infof("update anp/banp ingress rule %s, selected v4 address %v, v6 address %v", ruleName, v4Addrs, v6Addrs)

		gressAsV4Name, gressAsV6Name := getAnpAddressSetName(pgName, ruleName, index, true)
		if err = c.createAsForAnpRule(anpName, ruleName, "ingress", gressAsV4Name, v4Addrs, isBanp); err != nil {
			klog.Error(err)
			return err
		}
		if err = c.createAsForAnpRule(anpName, ruleName, "ingress", gressAsV6Name, v6Addrs, isBanp); err != nil {
			klog.Error(err)
			return err
		}
	} else {
		if to != nil {
			for _, anprpeer := range to {
				if v4Addr, v6Addr, err = c.fetchEgressSelectedAddresses(&anprpeer); err != nil {
					klog.Errorf("failed to fetch anp/banp egress selected addresses, %v", err)
					return err
				}
				v4Addrs = append(v4Addrs, v4Addr...)
				v6Addrs = append(v6Addrs, v6Addr...)
			}
		} else {
			for _, anprpeer := range baselineTo {
				if v4Addr, v6Addr, err = c.fetchBaselineEgressSelectedAddresses(&anprpeer); err != nil {
					klog.Errorf("failed to fetch baseline anp/banp egress selected addresses, %v", err)
					return err
				}
				v4Addrs = append(v4Addrs, v4Addr...)
				v6Addrs = append(v6Addrs, v6Addr...)
			}
		}
		klog.Infof("update anp/banp egress rule %s, selected v4 address %v, v6 address %v", ruleName, v4Addrs, v6Addrs)

		gressAsV4Name, gressAsV6Name := getAnpAddressSetName(pgName, ruleName, index, false)
		if err = c.createAsForAnpRule(anpName, ruleName, "egress", gressAsV4Name, v4Addrs, isBanp); err != nil {
			klog.Error(err)
			return err
		}
		if err = c.createAsForAnpRule(anpName, ruleName, "egress", gressAsV6Name, v6Addrs, isBanp); err != nil {
			klog.Error(err)
			return err
		}
	}

	return nil
}

func (c *Controller) updateAnpsByLabelsMatch(nsLabels, podLabels map[string]string) {
	c.updateAnpsByLabelsChange(labelChange{nsLabels, nsLabels, podLabels, podLabels})
}

func (c *Controller) updateAnpsByLabelsChange(change labelChange) {
	keys := c.policyEventIndex.candidatesForChange(policyEventAdminNetworkPolicy, change)
	if !c.policyEventIndex.isReady() {
		anps, err := c.anpsLister.List(labels.Everything())
		if err != nil {
			klog.Errorf("failed to list admin network policies for label update: %v", err)
		}
		keys = make([]string, 0, len(anps))
		for _, anp := range anps {
			keys = append(keys, anp.Name)
		}
	}
	for _, key := range keys {
		anp, err := c.anpsLister.Get(key)
		if err != nil {
			if !k8serrors.IsNotFound(err) {
				klog.Errorf("failed to get admin network policy %s for label update: %v", key, err)
			}
			continue
		}
		if isLabelsMatchForChange(anp.Spec.Subject.Namespaces, anp.Spec.Subject.Pods, change) {
			klog.Infof("anp %s, labels matched for anp's subject", anp.Name)
			c.updateAnpQueue.Add(&AdminNetworkPolicyChangedDelta{key: anp.Name, field: ChangedSubject})
		}

		ingressRuleNames, egressRuleNames := isLabelsMatchAnpRulePeersForChange(anp.Spec.Ingress, anp.Spec.Egress, change)
		if !isRulesArrayEmpty(ingressRuleNames) {
			klog.Infof("anp %s, labels matched for anp's ingress peer", anp.Name)
			c.updateAnpQueue.Add(&AdminNetworkPolicyChangedDelta{key: anp.Name, ruleNames: ingressRuleNames, field: ChangedIngressRule})
		}

		if !isRulesArrayEmpty(egressRuleNames) {
			klog.Infof("anp %s, labels matched for anp's egress peer", anp.Name)
			c.updateAnpQueue.Add(&AdminNetworkPolicyChangedDelta{key: anp.Name, ruleNames: egressRuleNames, field: ChangedEgressRule})
		}
	}

	keys = c.policyEventIndex.candidatesForChange(policyEventBaselineAdminNetworkPolicy, change)
	if !c.policyEventIndex.isReady() {
		banps, err := c.banpsLister.List(labels.Everything())
		if err != nil {
			klog.Errorf("failed to list baseline admin network policies for label update: %v", err)
		}
		keys = make([]string, 0, len(banps))
		for _, banp := range banps {
			keys = append(keys, banp.Name)
		}
	}
	for _, key := range keys {
		banp, err := c.banpsLister.Get(key)
		if err != nil {
			if !k8serrors.IsNotFound(err) {
				klog.Errorf("failed to get baseline admin network policy %s for label update: %v", key, err)
			}
			continue
		}
		if isLabelsMatchForChange(banp.Spec.Subject.Namespaces, banp.Spec.Subject.Pods, change) {
			klog.Infof("banp %s, labels matched for banp's subject", banp.Name)
			c.updateBanpQueue.Add(&AdminNetworkPolicyChangedDelta{key: banp.Name, field: ChangedSubject})
		}

		ingressRuleNames, egressRuleNames := isLabelsMatchBanpRulePeersForChange(banp.Spec.Ingress, banp.Spec.Egress, change)
		if !isRulesArrayEmpty(ingressRuleNames) {
			klog.Infof("banp %s, labels matched for banp's ingress peer", banp.Name)
			c.updateBanpQueue.Add(&AdminNetworkPolicyChangedDelta{key: banp.Name, ruleNames: ingressRuleNames, field: ChangedIngressRule})
		}

		if !isRulesArrayEmpty(egressRuleNames) {
			klog.Infof("banp %s, labels matched for banp's egress peer", banp.Name)
			c.updateBanpQueue.Add(&AdminNetworkPolicyChangedDelta{key: banp.Name, ruleNames: egressRuleNames, field: ChangedEgressRule})
		}
	}
}

func isLabelsMatchForChange(namespaces *metav1.LabelSelector, pods *v1alpha1.NamespacedPod, change labelChange) bool {
	return change.anyMatch(func(nsLabels, podLabels map[string]string) bool {
		return isLabelsMatch(namespaces, pods, nsLabels, podLabels)
	})
}

func isLabelsMatch(namespaces *metav1.LabelSelector, pods *v1alpha1.NamespacedPod, nsLabels, podLabels map[string]string) bool {
	// A nil podLabels denotes a namespace event; pod events always pass a non-nil map.
	// Exactly one field of namespaces/pods must be set.
	if namespaces != nil {
		nsSelector, err := metav1.LabelSelectorAsSelector(namespaces)
		if err != nil {
			klog.Errorf("invalid namespace selector for policy label update: %v", err)
			return false
		}
		klog.V(3).Infof("namespaces is not nil, nsSelector %s", nsSelector.String())
		if nsSelector.Matches(labels.Set(nsLabels)) {
			return true
		}
	} else if pods != nil {
		nsSelector, err := metav1.LabelSelectorAsSelector(&pods.NamespaceSelector)
		if err != nil {
			klog.Errorf("invalid namespace selector for policy label update: %v", err)
			return false
		}
		podSelector, err := metav1.LabelSelectorAsSelector(&pods.PodSelector)
		if err != nil {
			klog.Errorf("invalid pod selector for policy label update: %v", err)
			return false
		}
		klog.V(3).Infof("pods is not nil, nsSelector %s, podSelector %s", nsSelector.String(), podSelector.String())
		if nsSelector.Matches(labels.Set(nsLabels)) && (podLabels == nil || podSelector.Matches(labels.Set(podLabels))) {
			return true
		}
	}

	return false
}

func isLabelsMatchRulePeers(from []v1alpha1.AdminNetworkPolicyIngressPeer, to []v1alpha1.AdminNetworkPolicyEgressPeer, nsLabels, podLabels map[string]string) bool {
	return isLabelsMatchRulePeersCommon(from, to, nil, nsLabels, podLabels)
}

func isLabelsMatchBaselineRulePeers(from []v1alpha1.AdminNetworkPolicyIngressPeer, to []v1alpha1.BaselineAdminNetworkPolicyEgressPeer, nsLabels, podLabels map[string]string) bool {
	return isLabelsMatchRulePeersCommon(from, nil, to, nsLabels, podLabels)
}

func isLabelsMatchRulePeersCommon(from []v1alpha1.AdminNetworkPolicyIngressPeer, to []v1alpha1.AdminNetworkPolicyEgressPeer, baselineTo []v1alpha1.BaselineAdminNetworkPolicyEgressPeer, nsLabels, podLabels map[string]string) bool {
	for _, ingressPeer := range from {
		if isLabelsMatch(ingressPeer.Namespaces, ingressPeer.Pods, nsLabels, podLabels) {
			return true
		}
	}

	if to != nil {
		for _, egressPeer := range to {
			if isLabelsMatch(egressPeer.Namespaces, egressPeer.Pods, nsLabels, podLabels) {
				return true
			}
		}
	} else {
		for _, egressPeer := range baselineTo {
			if isLabelsMatch(egressPeer.Namespaces, egressPeer.Pods, nsLabels, podLabels) {
				return true
			}
		}
	}

	return false
}

func isLabelsMatchAnpRulePeers(ingress []v1alpha1.AdminNetworkPolicyIngressRule, egress []v1alpha1.AdminNetworkPolicyEgressRule, nsLabels, podLabels map[string]string) ([util.AnpMaxRules]ChangedName, [util.AnpMaxRules]ChangedName) {
	return isLabelsMatchAnpRulePeersCommon(ingress, egress, nil, nsLabels, podLabels)
}

func isLabelsMatchAnpRulePeersForChange(ingress []v1alpha1.AdminNetworkPolicyIngressRule, egress []v1alpha1.AdminNetworkPolicyEgressRule, change labelChange) ([util.AnpMaxRules]ChangedName, [util.AnpMaxRules]ChangedName) {
	oldIngress, oldEgress := isLabelsMatchAnpRulePeers(ingress, egress, change.oldNsLabels, change.oldPodLabels)
	newIngress, newEgress := isLabelsMatchAnpRulePeers(ingress, egress, change.newNsLabels, change.newPodLabels)
	return mergeChangedNames(oldIngress, newIngress), mergeChangedNames(oldEgress, newEgress)
}

func isLabelsMatchBaselineAnpRulePeers(ingress []v1alpha1.BaselineAdminNetworkPolicyIngressRule, egress []v1alpha1.BaselineAdminNetworkPolicyEgressRule, nsLabels, podLabels map[string]string) ([util.AnpMaxRules]ChangedName, [util.AnpMaxRules]ChangedName) {
	changedIngress, changedEgress := isLabelsMatchAnpRulePeersCommon(nil, nil, egress, nsLabels, podLabels)
	for index, rule := range ingress {
		if isLabelsMatchRulePeers(rule.From, nil, nsLabels, podLabels) {
			changedIngress[index] = ChangedName{isMatch: true, curRuleName: rule.Name}
		}
	}
	return changedIngress, changedEgress
}

func isLabelsMatchBanpRulePeersForChange(ingress []v1alpha1.BaselineAdminNetworkPolicyIngressRule, egress []v1alpha1.BaselineAdminNetworkPolicyEgressRule, change labelChange) ([util.AnpMaxRules]ChangedName, [util.AnpMaxRules]ChangedName) {
	oldIngress, oldEgress := isLabelsMatchBaselineAnpRulePeers(ingress, egress, change.oldNsLabels, change.oldPodLabels)
	newIngress, newEgress := isLabelsMatchBaselineAnpRulePeers(ingress, egress, change.newNsLabels, change.newPodLabels)
	return mergeChangedNames(oldIngress, newIngress), mergeChangedNames(oldEgress, newEgress)
}

func mergeChangedNames(oldNames, newNames [util.AnpMaxRules]ChangedName) (merged [util.AnpMaxRules]ChangedName) {
	for index := range merged {
		if oldNames[index].isMatch || newNames[index].isMatch {
			merged[index].isMatch = true
		}
		if newNames[index].curRuleName != "" {
			merged[index].curRuleName = newNames[index].curRuleName
		} else {
			merged[index].curRuleName = oldNames[index].curRuleName
		}
	}
	return merged
}

func isLabelsMatchAnpRulePeersCommon(ingress []v1alpha1.AdminNetworkPolicyIngressRule, egress []v1alpha1.AdminNetworkPolicyEgressRule, baselineEgress []v1alpha1.BaselineAdminNetworkPolicyEgressRule, nsLabels, podLabels map[string]string) ([util.AnpMaxRules]ChangedName, [util.AnpMaxRules]ChangedName) {
	var changedIngressRuleNames, changedEgressRuleNames [util.AnpMaxRules]ChangedName

	for index, anpr := range ingress {
		if isLabelsMatchRulePeers(anpr.From, []v1alpha1.AdminNetworkPolicyEgressPeer{}, nsLabels, podLabels) {
			changedIngressRuleNames[index].isMatch = true
			changedIngressRuleNames[index].curRuleName = anpr.Name
		}
	}

	if egress != nil {
		for index, anpr := range egress {
			if isLabelsMatchRulePeers([]v1alpha1.AdminNetworkPolicyIngressPeer{}, anpr.To, nsLabels, podLabels) {
				changedEgressRuleNames[index].isMatch = true
				changedEgressRuleNames[index].curRuleName = anpr.Name
			}
		}
	} else {
		for index, banpr := range baselineEgress {
			if isLabelsMatchBaselineRulePeers([]v1alpha1.AdminNetworkPolicyIngressPeer{}, banpr.To, nsLabels, podLabels) {
				changedEgressRuleNames[index].isMatch = true
				changedEgressRuleNames[index].curRuleName = banpr.Name
			}
		}
	}

	return changedIngressRuleNames, changedEgressRuleNames
}

func getAnpName(name string) string {
	anpName := name
	nameArray := []rune(name)
	if !unicode.IsLetter(nameArray[0]) {
		anpName = "anp" + name
	}
	return anpName
}

func getAnpAddressSetName(pgName, ruleName string, index int, isIngress bool) (string, string) {
	var asV4Name, asV6Name string
	if isIngress {
		// In case ruleName is omitted, add direction and index to distinguish address-set
		asV4Name = strings.ReplaceAll(fmt.Sprintf("%s.ingress.%d.%s.%s", pgName, index, ruleName, kubeovnv1.ProtocolIPv4), "-", ".")
		asV6Name = strings.ReplaceAll(fmt.Sprintf("%s.ingress.%d.%s.%s", pgName, index, ruleName, kubeovnv1.ProtocolIPv6), "-", ".")
	} else {
		asV4Name = strings.ReplaceAll(fmt.Sprintf("%s.egress.%d.%s.%s", pgName, index, ruleName, kubeovnv1.ProtocolIPv4), "-", ".")
		asV6Name = strings.ReplaceAll(fmt.Sprintf("%s.egress.%d.%s.%s", pgName, index, ruleName, kubeovnv1.ProtocolIPv6), "-", ".")
	}

	return asV4Name, asV6Name
}

func anpACLAction(action v1alpha1.AdminNetworkPolicyRuleAction) ovnnb.ACLAction {
	switch action {
	case v1alpha1.AdminNetworkPolicyRuleActionAllow:
		return ovnnb.ACLActionAllowRelated
	case v1alpha1.AdminNetworkPolicyRuleActionDeny:
		return ovnnb.ACLActionDrop
	case v1alpha1.AdminNetworkPolicyRuleActionPass:
		return ovnnb.ACLActionPass
	}
	return ovnnb.ACLActionDrop
}

func isRulesArrayEmpty(ruleNames [util.AnpMaxRules]ChangedName) bool {
	for _, ruleName := range ruleNames {
		// The ruleName can be omitted default
		if ruleName.curRuleName != "" || ruleName.isMatch {
			return false
		}
	}
	return true
}

func (c *Controller) fetchNodesAddrs(nodeSelector labels.Selector) ([]string, []string, error) {
	nodes, err := c.nodesLister.List(nodeSelector)
	if err != nil {
		klog.Errorf("failed to list nodes: %v", err)
		return nil, nil, err
	}
	v4Addresses := make([]string, 0, len(nodes))
	v6Addresses := make([]string, 0, len(nodes))

	klog.V(3).Infof("fetch nodes addresses, selector is %s", nodeSelector.String())
	for _, node := range nodes {
		nodeIPv4, nodeIPv6 := util.GetNodeInternalIP(*node)
		if nodeIPv4 != "" {
			v4Addresses = append(v4Addresses, nodeIPv4)
		}
		if nodeIPv6 != "" {
			v6Addresses = append(v6Addresses, nodeIPv6)
		}
	}

	return v4Addresses, v6Addresses, nil
}

func fetchCIDRAddrs(networks []v1alpha1.CIDR) ([]string, []string) {
	var v4Addresses, v6Addresses []string

	for _, network := range networks {
		if _, _, err := net.ParseCIDR(string(network)); err != nil {
			klog.Errorf("invalid cidr %s", string(network))
			continue
		}
		switch util.CheckProtocol(string(network)) {
		case kubeovnv1.ProtocolIPv4:
			v4Addresses = append(v4Addresses, string(network))
		case kubeovnv1.ProtocolIPv6:
			v6Addresses = append(v6Addresses, string(network))
		}
	}

	return v4Addresses, v6Addresses
}
