package ovs

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"golang.org/x/exp/collection/set"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"

	ovsclient "github.com/kubeovn/kube-ovn/pkg/ovsdb/client"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnnb"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func buildLogicalSwitchPort(lspName, lsName, ip, mac, podName, namespace string, portSecurity bool, securityGroups, vips string, enableDHCP bool, dhcpOptions *DHCPOptionsUUIDs, vpc string) *ovnnb.LogicalSwitchPort {
	/* normal lsp creation */
	lsp := &ovnnb.LogicalSwitchPort{
		UUID:        ovsclient.NamedUUID(),
		Name:        lspName,
		ExternalIDs: make(map[string]string),
	}

	ipList := strings.Split(ip, ",")
	vipList := strings.Split(vips, ",")
	addresses := make([]string, 0, len(ipList)+len(vipList)+1) // +1 is the mac length
	addresses = append(addresses, mac)
	addresses = append(addresses, ipList...)

	// MAC-only case (underlay subnet without CIDR / external DHCP): only set the MAC,
	// no IP address and no port security
	if ip == "" {
		lsp.Addresses = []string{mac}
	} else {
		// addresses is the first element of addresses
		lsp.Addresses = []string{strings.TrimSpace(strings.Join(addresses, " "))}

		lsp.PortSecurity = nil
		if portSecurity {
			if len(vips) != 0 {
				addresses = append(addresses, vipList...)
			}
			// addresses is the first element of port_security
			lsp.PortSecurity = []string{strings.TrimSpace(strings.Join(addresses, " "))}
		}
	}
	lsp.ExternalIDs["vendor"] = util.CniTypeName

	// set security groups
	if len(securityGroups) != 0 {
		lsp.ExternalIDs[sgsKey] = strings.ReplaceAll(securityGroups, ",", "/")

		sgList := strings.SplitSeq(securityGroups, ",")
		for sg := range sgList {
			lsp.ExternalIDs[associatedSgKeyPrefix+sg] = "true"
		}
	}

	// add lsp which does not belong to default vpc to default-securitygroup when default-securitygroup configMap exist
	if vpc != "" && vpc != util.DefaultVpc && !strings.Contains(securityGroups, util.DefaultSecurityGroupName) {
		lsp.ExternalIDs[associatedSgKeyPrefix+util.DefaultSecurityGroupName] = "false"
	}

	// set vips info to external-ids
	if len(vips) != 0 {
		lsp.ExternalIDs["vips"] = vips
		lsp.ExternalIDs["attach-vips"] = "true"
	}

	// set pod info to external-ids
	if len(podName) != 0 && len(namespace) != 0 {
		lsp.ExternalIDs["pod"] = namespace + "/" + podName
	}

	// attach necessary info
	lsp.ExternalIDs[LogicalSwitchKey] = lsName
	lsp.ExternalIDs["vendor"] = util.CniTypeName

	// set dhcp options
	if enableDHCP && dhcpOptions != nil {
		if len(dhcpOptions.DHCPv4OptionsUUID) != 0 {
			lsp.Dhcpv4Options = &dhcpOptions.DHCPv4OptionsUUID
		}
		if len(dhcpOptions.DHCPv6OptionsUUID) != 0 {
			lsp.Dhcpv6Options = &dhcpOptions.DHCPv6OptionsUUID
		}
	}

	return lsp
}

func (c *OVNNbClient) createLSPOpsIfAbsent(lsName string, lsps ...*ovnnb.LogicalSwitchPort) ([]ovsdb.Operation, error) {
	ops := make([]ovsdb.Operation, 0, len(lsps))
	for _, lsp := range lsps {
		exist, err := c.LogicalSwitchPortExists(lsp.Name)
		if err != nil {
			return nil, logErr(err)
		}
		if exist {
			continue
		}
		op, err := c.CreateLogicalSwitchPortOp(lsp, lsName)
		if err != nil {
			return nil, logErr(err)
		}
		ops = append(ops, op...)
	}
	return ops, nil
}

func (c *OVNNbClient) createLSPIfAbsent(lsName string, lsp *ovnnb.LogicalSwitchPort) error {
	ops, err := c.createLSPOpsIfAbsent(lsName, lsp)
	if err != nil {
		return err
	}
	if len(ops) == 0 {
		return c.EnsureLogicalSwitchPortParent(lsp.Name, lsName)
	}
	return transactOps(c, "lsp-add", ops)
}

func (c *OVNNbClient) getLogicalSwitchPortOrErr(lspName string, ignoreNotFound bool) (*ovnnb.LogicalSwitchPort, error) {
	lsp, err := c.GetLogicalSwitchPort(lspName, ignoreNotFound)
	if err != nil {
		return nil, logWrap(err, wrapErr("get logical switch port %s: %w", lspName))
	}
	if lsp == nil {
		return nil, logFmt("logical switch port %s not found", lspName)
	}
	return lsp, nil
}

func (c *OVNNbClient) lspOptionsUpdateOp(lspName string, ignoreNotFound bool, mutate func(*ovnnb.LogicalSwitchPort)) ([]ovsdb.Operation, error) {
	lsp, err := c.getLogicalSwitchPortOrErr(lspName, ignoreNotFound)
	if err != nil {
		return nil, err
	}
	if lsp.Options == nil {
		lsp.Options = make(map[string]string)
	}
	mutate(lsp)
	op, err := c.UpdateLogicalSwitchPortOp(lsp, &lsp.Options)
	if err != nil {
		return nil, logErr(err)
	}
	return op, nil
}

func applyLSPOption(lsp *ovnnb.LogicalSwitchPort, key, value string) {
	if lsp.Options == nil {
		if value == "" {
			return
		}
		lsp.Options = make(map[string]string)
	}
	if value == "" {
		delete(lsp.Options, key)
		return
	}
	lsp.Options[key] = value
}

func applyVirtualParents(lsp *ovnnb.LogicalSwitchPort, parents string) {
	applyLSPOption(lsp, "virtual-parents", parents)
}

func applyRequestedChassis(lsp *ovnnb.LogicalSwitchPort, chassis, strategy string) {
	applyLSPOption(lsp, "requested-chassis", chassis)
	applyLSPOption(lsp, "activation-strategy", strategy)
}

func parseRequestedChassisPair(options map[string]string) (string, string) {
	splits := strings.Split(options["requested-chassis"], ",")
	if len(splits) != 2 {
		return "", ""
	}
	return splits[0], splits[1]
}

func (c *OVNNbClient) transactLSPOptionUpdate(lspName string, ignoreNotFound bool, mutate func(*ovnnb.LogicalSwitchPort), wrapTx func(error) error) error {
	op, err := c.lspOptionsUpdateOp(lspName, ignoreNotFound, mutate)
	if err != nil {
		return err
	}
	return c.transactGenerated("lsp-update", op, nil, nil, wrapTx)
}

func (c *OVNNbClient) CreateLogicalSwitchPort(lsName, lspName, ip, mac, podName, namespace string, portSecurity bool, securityGroups, vips string, enableDHCP bool, dhcpOptions *DHCPOptionsUUIDs, vpc string) error {
	existingLsp, err := c.GetLogicalSwitchPort(lspName, true)
	if err != nil {
		return logErr(err)
	}

	var ops []ovsdb.Operation
	lsp := buildLogicalSwitchPort(lspName, lsName, ip, mac, podName, namespace, portSecurity, securityGroups, vips, enableDHCP, dhcpOptions, vpc)
	if existingLsp != nil {
		if existingLsp.ExternalIDs[LogicalSwitchKey] == lsName {
			if err := c.UpdateLogicalSwitchPort(lsp, &lsp.Addresses, &lsp.Dhcpv4Options, &lsp.Dhcpv6Options, &lsp.PortSecurity, &lsp.ExternalIDs); err != nil {
				return logWrap(err, wrapErr("failed to update logical switch port %s: %w", lspName))
			}
			return nil
		}
		if ops, err = c.LogicalSwitchUpdatePortOp(existingLsp.ExternalIDs[LogicalSwitchKey], existingLsp.UUID, ovsdb.MutateOperationDelete); err != nil {
			return logErr(err)
		}
	}
	if len(ops) == 0 {
		created, err := c.createLogicalSwitchPortIfNotExists(lsName, lsp)
		if err != nil {
			return err
		}
		if !created {
			return fmt.Errorf("logical switch port %s was created concurrently, retry to reconcile it", lspName)
		}
		return nil
	}

	createLspOps, err := c.CreateLogicalSwitchPortOp(lsp, lsName)
	return c.transactGenerated("lsp-add", append(ops, createLspOps...), err,
		wrapErr("generate operations for creating logical switch port %s: %w", lspName),
		wrapErr("create logical switch port %s: %w", lspName),
	)
}

// createLogicalSwitchPortIfNotExists inserts lsp with an atomic Wait+Insert
// transaction. The Wait is evaluated by the OVSDB server, so a stale client
// cache or a lost transaction reply cannot cause a duplicate named port.
func (c *OVNNbClient) createLogicalSwitchPortIfNotExists(lsName string, lsp *ovnnb.LogicalSwitchPort) (bool, error) {
	createOps, err := c.CreateLogicalSwitchPortOp(lsp, lsName)
	if err != nil {
		klog.Error(err)
		return false, fmt.Errorf("generate operations for creating logical switch port %s: %w", lsp.Name, err)
	}

	waitOp := ConstructWaitForNameNotExistsOperation(lsp.Name, ovnnb.LogicalSwitchPortTable)
	ops := append([]ovsdb.Operation{waitOp}, createOps...)

	created, err := c.TransactConditional("lsp-add", ops)
	if err != nil {
		klog.Error(err)
		return false, fmt.Errorf("create logical switch port %s: %w", lsp.Name, err)
	}
	return created, nil
}

// CreateLogicalSwitchPeerPort creates one side of an OVN interconnect switch
// link. The peer side is rendered independently in the other logical switch.
func (c *OVNNbClient) CreateLogicalSwitchPeerPort(lsName, lspName, peerName, requestedChassis string) error {
	existingLsp, err := c.GetLogicalSwitchPort(lspName, true)
	if err != nil {
		return err
	}
	lsp := &ovnnb.LogicalSwitchPort{
		UUID:        ovsclient.NamedUUID(),
		Name:        lspName,
		Type:        "switch",
		Peer:        new(peerName),
		Addresses:   []string{"unknown"},
		ExternalIDs: map[string]string{LogicalSwitchKey: lsName},
	}
	applyLSPOption(lsp, "requested-chassis", requestedChassis)
	if existingLsp != nil {
		if existingLsp.ExternalIDs[LogicalSwitchKey] == lsName && existingLsp.Type == lsp.Type &&
			existingLsp.Peer != nil && *existingLsp.Peer == peerName {
			if existingLsp.Options["requested-chassis"] == requestedChassis {
				return nil
			}
			applyLSPOption(existingLsp, "requested-chassis", requestedChassis)
			return c.UpdateLogicalSwitchPort(existingLsp, &existingLsp.Options)
		}
		ops, deleteErr := c.DeleteLogicalSwitchPortOp(existingLsp.ExternalIDs[LogicalSwitchKey], existingLsp.UUID)
		if deleteErr != nil {
			return fmt.Errorf("delete stale switch port %s: %w", lspName, deleteErr)
		}
		createOps, createErr := c.CreateLogicalSwitchPortOp(lsp, lsName)
		if createErr != nil {
			return fmt.Errorf("generate switch port %s: %w", lspName, createErr)
		}
		if err = c.Transact("switch-port-replace", append(ops, createOps...)); err != nil {
			return fmt.Errorf("replace switch port %s: %w", lspName, err)
		}
		return nil
	}
	ops, err := c.CreateLogicalSwitchPortOp(lsp, lsName)
	if err != nil {
		return fmt.Errorf("generate switch port %s: %w", lspName, err)
	}
	if err = c.Transact("switch-port-add", ops); err != nil {
		return fmt.Errorf("create switch port %s: %w", lspName, err)
	}
	return nil
}

// CreateLocalnetLogicalSwitchPort create localnet type logical switch port
func (c *OVNNbClient) CreateLocalnetLogicalSwitchPort(lsName, lspName, provider, cidrBlock string, vlanID int) error {
	lsp, err := c.GetLogicalSwitchPort(lspName, true)
	if err != nil {
		return logErr(err)
	}

	externalIDs := make(map[string]string)
	if cidrBlock != "" {
		ipv4CIDR, ipv6CIDR := util.SplitStringIP(cidrBlock)
		if ipv4CIDR != "" {
			externalIDs["ipv4_network"] = ipv4CIDR
		}
		if ipv6CIDR != "" {
			externalIDs["ipv6_network"] = ipv6CIDR
		}
	}
	var vlanTag *int
	if vlanID > 0 && vlanID < 4096 {
		vlanTag = new(vlanID)
	}

	if lsp != nil {
		externalIDs[LogicalSwitchKey] = lsName
		externalIDs["vendor"] = util.CniTypeName
		options := map[string]string{
			"network_name": provider,
		}
		if maps.Equal(lsp.ExternalIDs, externalIDs) && maps.Equal(lsp.Options, options) &&
			ptr.Equal(lsp.Tag, vlanTag) && ptr.Equal(lsp.TagRequest, vlanTag) {
			return nil
		}

		lsp.ExternalIDs = externalIDs
		lsp.Options = options
		lsp.Tag, lsp.TagRequest = vlanTag, vlanTag
		if err = c.UpdateLogicalSwitchPort(lsp, &lsp.ExternalIDs, &lsp.Options, &lsp.Tag, &lsp.TagRequest); err != nil {
			return logWrap(err, wrapErr("failed to update localnet logical switch port %s: %w", lspName))
		}

		return nil
	}

	/* create logical switch port */
	lsp = &ovnnb.LogicalSwitchPort{
		UUID:      ovsclient.NamedUUID(),
		Name:      lspName,
		Type:      "localnet",
		Addresses: []string{"unknown"},
		Options: map[string]string{
			"network_name": provider,
		},
		ExternalIDs: externalIDs,
		// northd derives tag from tag_request; retain tag for older OVN versions.
		Tag:        vlanTag,
		TagRequest: vlanTag,
	}

	ops, err := c.CreateLogicalSwitchPortOp(lsp, lsName)
	return c.transactGenerated("lsp-add", ops, err, nil,
		wrapErr("create localnet logical switch port %s: %w", lspName),
	)
}

// CreateVirtualLogicalSwitchPorts create several virtual type logical switch port once
func (c *OVNNbClient) CreateVirtualLogicalSwitchPorts(lsName string, ips ...string) error {
	lsps := make([]*ovnnb.LogicalSwitchPort, 0, len(ips))
	for _, ip := range ips {
		lsps = append(lsps, &ovnnb.LogicalSwitchPort{
			UUID: ovsclient.NamedUUID(),
			Name: fmt.Sprintf("%s-vip-%s", lsName, ip),
			Type: "virtual",
			Options: map[string]string{
				"virtual-ip": ip,
			},
		})
	}
	ops, err := c.createLSPOpsIfAbsent(lsName, lsps...)
	if err := c.transactGenerated("lsp-add", ops, err, nil,
		wrapErr("create virtual logical switch ports for logical switch %s: %w", lsName),
	); err != nil {
		return err
	}
	for _, ip := range ips {
		if err := c.EnsureLogicalSwitchPortParent(fmt.Sprintf("%s-vip-%s", lsName, ip), lsName); err != nil {
			return err
		}
	}
	return nil
}

// CreateVirtualLogicalSwitchPort create one virtual type logical switch port for allowed-address-pair
func (c *OVNNbClient) CreateVirtualLogicalSwitchPort(lspName, lsName, ip string) error {
	if err := c.migrateLegacyVirtualLogicalSwitchPort(lspName, lsName, ip); err != nil {
		return err
	}

	exist, err := c.LogicalSwitchPortExists(lspName)
	if err != nil {
		klog.Error(err)
		return err
	}

	if exist {
		lsp, err := c.GetLogicalSwitchPort(lspName, true)
		if err != nil {
			klog.Error(err)
			return err
		}
		if lsp == nil {
			err := fmt.Errorf("logical switch port %s not found", lspName)
			klog.Error(err)
			return err
		}
		return c.updateVirtualLogicalSwitchPort(lsp, ip)
	}

	lsp := &ovnnb.LogicalSwitchPort{
		UUID: ovsclient.NamedUUID(),
		Name: lspName,
		Type: "virtual",
		Options: map[string]string{
			"virtual-ip": ip,
		},
	}

	op, err := c.CreateLogicalSwitchPortOp(lsp, lsName)
	if err != nil {
		klog.Error(err)
		return err
	}

	if err := c.Transact("lsp-add", op); err != nil {
		klog.Error(err)
		// Another worker may have inserted the same named port after the
		// existence check above. Re-read it and reconcile the desired option so
		// concurrent create calls are idempotent.
		lsp, getErr := c.GetLogicalSwitchPort(lspName, true)
		if getErr == nil && lsp != nil {
			return c.updateVirtualLogicalSwitchPort(lsp, ip)
		}
		return fmt.Errorf("create virtual logical switch port %s for logical switch %s: %w", lspName, lsName, err)
	}
	return nil
}

func (c *OVNNbClient) updateVirtualLogicalSwitchPort(lsp *ovnnb.LogicalSwitchPort, ip string) error {
	if lsp.Options == nil {
		lsp.Options = make(map[string]string)
	}
	if lsp.Options["virtual-ip"] == ip {
		return nil
	}

	lsp.Options["virtual-ip"] = ip
	if err := c.UpdateLogicalSwitchPort(lsp, &lsp.Options); err != nil {
		klog.Error(err)
		return fmt.Errorf("update virtual logical switch port %s: %w", lsp.Name, err)
	}
	return nil
}

// migrateLegacyVirtualLogicalSwitchPort atomically renames the pre-dual-stack
// VIP port when the desired port uses the address-family suffix. Older
// releases used the VIP name itself for both IPv4-only and IPv6-only ports.
func (c *OVNNbClient) migrateLegacyVirtualLogicalSwitchPort(lspName, lsName, ip string) error {
	var oldName string
	for _, suffix := range []string{":ipv4", ":ipv6"} {
		baseName, ok := strings.CutSuffix(lspName, suffix)
		if !ok {
			continue
		}
		baseName, ok = strings.CutPrefix(baseName, "vip:")
		if ok && baseName != "" {
			oldName = baseName
			break
		}
	}
	if oldName == "" {
		return nil
	}

	legacyLsp, err := c.GetLogicalSwitchPort(oldName, true)
	if err != nil {
		return fmt.Errorf("get legacy virtual logical switch port %s: %w", oldName, err)
	}
	if legacyLsp == nil || legacyLsp.Type != "virtual" || !slices.ContainsFunc(strings.Split(legacyLsp.Options["virtual-ip"], ","), func(address string) bool {
		return strings.TrimSpace(address) == ip
	}) {
		return nil
	}
	if legacySubnet := legacyLsp.ExternalIDs[LogicalSwitchKey]; legacySubnet != "" && legacySubnet != lsName {
		return nil
	}

	targetLsp, err := c.GetLogicalSwitchPort(lspName, true)
	if err != nil {
		return fmt.Errorf("get virtual logical switch port %s: %w", lspName, err)
	}

	var ops []ovsdb.Operation
	if targetLsp != nil {
		targetSubnet := targetLsp.ExternalIDs[LogicalSwitchKey]
		if targetSubnet == "" {
			targetSubnet = lsName
		}
		deleteOps, err := c.DeleteLogicalSwitchPortOp(targetSubnet, targetLsp.UUID)
		if err != nil {
			return fmt.Errorf("generate operations for deleting conflicting virtual logical switch port %s: %w", lspName, err)
		}
		ops = append(ops, deleteOps...)
	}

	legacyLsp.Name = lspName
	updateOps, err := c.Database.Table(&ovnnb.LogicalSwitchPort{}).Where(&ovnnb.LogicalSwitchPort{UUID: legacyLsp.UUID}).Update(legacyLsp, &legacyLsp.Name)
	if err != nil {
		return fmt.Errorf("generate operations for renaming legacy virtual logical switch port %s: %w", oldName, err)
	}
	ops = append(ops, updateOps...)

	if err := c.Transact("lsp-vip-migrate", ops); err != nil {
		return fmt.Errorf("migrate legacy virtual logical switch port %s to %s: %w", oldName, lspName, err)
	}
	return nil
}

// SetVirtualLogicalSwitchPortAddresses updates the addresses advertised by a
// virtual logical switch port. Virtual ports do not install an ARP responder,
// so the address can safely participate in the distributed subnet address set.
func (c *OVNNbClient) SetVirtualLogicalSwitchPortAddresses(lspName, addresses string) error {
	lsp, err := c.GetLogicalSwitchPort(lspName, true)
	if err != nil {
		klog.Error(err)
		return fmt.Errorf("get logical switch port %s: %w", lspName, err)
	}
	if lsp == nil {
		err := fmt.Errorf("logical switch port %s not found", lspName)
		klog.Error(err)
		return err
	}
	if len(lsp.Addresses) == 1 && lsp.Addresses[0] == addresses {
		return nil
	}

	lsp.Addresses = []string{addresses}
	if err := c.UpdateLogicalSwitchPort(lsp, &lsp.Addresses); err != nil {
		klog.Error(err)
		return fmt.Errorf("set logical switch port %s addresses: %w", lspName, err)
	}
	return nil
}

// CreateBareLogicalSwitchPort create logical switch port with basic configuration
func (c *OVNNbClient) CreateBareLogicalSwitchPort(lsName, lspName, ip, mac string) error {
	ipList := strings.Split(ip, ",")
	addresses := make([]string, 0, len(ipList)+1)
	addresses = append(addresses, mac)
	addresses = append(addresses, ipList...)
	lsp := &ovnnb.LogicalSwitchPort{
		UUID:      ovsclient.NamedUUID(),
		Name:      lspName,
		Addresses: []string{strings.TrimSpace(strings.Join(addresses, " "))},
	}
	if err := c.createLSPIfAbsent(lsName, lsp); err != nil {
		return logWrap(err, wrapErr("create logical switch port %s: %w", lspName))
	}
	return nil
}

// SetLogicalSwitchPortVirtualParents updates several virtual type logical switch port virtual-parents at once
func (c *OVNNbClient) SetLogicalSwitchPortVirtualParents(lsName, parents string, ips ...string) error {
	ops := make([]ovsdb.Operation, 0, len(ips))
	for _, ip := range ips {
		lspName := fmt.Sprintf("%s-vip-%s", lsName, ip)
		op, err := c.lspOptionsUpdateOp(lspName, true, func(lsp *ovnnb.LogicalSwitchPort) {
			applyVirtualParents(lsp, parents)
		})
		if err != nil {
			return err
		}
		ops = append(ops, op...)
	}
	return c.transactGenerated("lsp-update", ops, nil, nil,
		wrapErr("set logical switch port virtual-parents %w"),
	)
}

// SetVirtualLogicalSwitchPortVirtualParents updates one virtual type logical switch port virtual-parents for allowed-address-pair
func (c *OVNNbClient) SetVirtualLogicalSwitchPortVirtualParents(lspName, parents string) error {
	return c.transactLSPOptionUpdate(lspName, true, func(lsp *ovnnb.LogicalSwitchPort) {
		applyVirtualParents(lsp, parents)
	}, wrapErr("set logical switch port virtual-parents %w"))
}

// SetLogicalSwitchPortArpProxy sets the arp_proxy option of a router type logical switch port.
// OVN answers ARP/ND requests for the given addresses with the MAC of the peer logical router port.
// An empty address list removes the option.
func (c *OVNNbClient) SetLogicalSwitchPortArpProxy(lspName string, proxyIPs []string) error {
	lsp, err := c.GetLogicalSwitchPort(lspName, false)
	if err != nil {
		klog.Error(err)
		return fmt.Errorf("get logical switch port %s: %w", lspName, err)
	}
	if lsp == nil {
		err = fmt.Errorf("logical switch port %s not found", lspName)
		klog.Error(err)
		return err
	}

	arpProxy := strings.Join(proxyIPs, " ")
	if lsp.Options["arp_proxy"] == arpProxy {
		return nil
	}

	options := maps.Clone(lsp.Options)
	if options == nil {
		options = make(map[string]string)
	}
	if arpProxy == "" {
		delete(options, "arp_proxy")
	} else {
		options["arp_proxy"] = arpProxy
	}
	lsp.Options = options

	op, err := c.UpdateLogicalSwitchPortOp(lsp, &lsp.Options)
	if err != nil {
		klog.Error(err)
		return err
	}
	if err := c.Transact("lsp-update", op); err != nil {
		klog.Error(err)
		return fmt.Errorf("failed to set logical switch port option arp_proxy %w", err)
	}
	return nil
}

// SetLogicalSwitchPortSecurity set logical switch port port_security
func (c *OVNNbClient) SetLogicalSwitchPortSecurity(portSecurity bool, lspName, mac, ips, vips string) error {
	lsp, err := c.getLogicalSwitchPortOrErr(lspName, false)
	if err != nil {
		return err
	}

	lsp.PortSecurity = nil
	if portSecurity {
		ipList := strings.Split(ips, ",")
		vipList := strings.Split(vips, ",")
		addresses := make([]string, 0, len(ipList)+len(vipList)+1) // +1 is the mac length

		addresses = append(addresses, mac)
		addresses = append(addresses, ipList...)

		// it's necessary to add vip to port_security
		if vips != "" {
			addresses = append(addresses, vipList...)
		}

		// addresses is the first element of port_security
		lsp.PortSecurity = []string{strings.TrimSpace(strings.Join(addresses, " "))}
	}

	if vips != "" {
		// be careful that don't overwrite origin ExternalIDs
		if lsp.ExternalIDs == nil {
			lsp.ExternalIDs = make(map[string]string)
		}
		lsp.ExternalIDs["vips"] = vips
		lsp.ExternalIDs["attach-vips"] = "true"
	} else {
		delete(lsp.ExternalIDs, "vips")
		delete(lsp.ExternalIDs, "attach-vips")
	}

	if err := c.UpdateLogicalSwitchPort(lsp, &lsp.PortSecurity, &lsp.ExternalIDs); err != nil {
		return logWrap(err, wrapErr("set logical switch port %s port_security %v: %w", lspName, lsp.PortSecurity))
	}

	return nil
}

// SetLogicalSwitchPortExternalIDs sets logical switch port external ids
func (c *OVNNbClient) SetLogicalSwitchPortExternalIDs(lspName string, externalIDs map[string]string) error {
	lsp, err := c.getLogicalSwitchPortOrErr(lspName, false)
	if err != nil {
		return err
	}
	if lsp.ExternalIDs == nil {
		lsp.ExternalIDs = make(map[string]string)
	}

	maps.Copy(lsp.ExternalIDs, externalIDs)

	if err := c.UpdateLogicalSwitchPort(lsp, &lsp.ExternalIDs); err != nil {
		return logWrap(err, wrapErr("set logical switch port %s external ids %v: %w", lspName, externalIDs))
	}

	return nil
}

// SetLogicalSwitchPortSecurityGroup set logical switch port security group,
// op is 'add' or 'remove'
func (c *OVNNbClient) SetLogicalSwitchPortSecurityGroup(lsp *ovnnb.LogicalSwitchPort, op string, sgs ...string) ([]string, error) {
	if len(sgs) == 0 {
		return nil, nil
	}

	if op != "add" && op != "remove" {
		return nil, errors.New("op must be 'add' or 'remove'")
	}

	diffSgs := make([]string, 0, len(sgs))
	oldSgs := getLogicalSwitchPortSgs(lsp)
	for _, sgName := range sgs {
		associatedSgKey := associatedSgKeyPrefix + sgName
		if op == "add" {
			if oldSgs.Contains(sgName) {
				continue // ignore existent
			}

			lsp.ExternalIDs[associatedSgKey] = "true"
			oldSgs.Insert(sgName)
			diffSgs = append(diffSgs, sgName)
		} else {
			if !oldSgs.Contains(sgName) {
				continue // ignore non-existent
			}

			lsp.ExternalIDs[associatedSgKey] = "false"
			oldSgs.Delete(sgName)
			diffSgs = append(diffSgs, sgName)
		}
	}

	newSgs := strings.Join(slices.Sorted(oldSgs.All()), "/")
	lsp.ExternalIDs[sgsKey] = newSgs
	if len(newSgs) == 0 { // when all sgs had been removed, delete sgsKey
		delete(lsp.ExternalIDs, sgsKey)
	}

	if err := c.UpdateLogicalSwitchPort(lsp, &lsp.ExternalIDs); err != nil {
		return nil, logWrap(err, wrapErr("set logical switch port %s security group %v: %w", lsp.Name, newSgs))
	}
	return diffSgs, nil
}

// SetLogicalSwitchPortsSecurityGroup set logical switch port security group,
// op is 'add' or 'remove'
func (c *OVNNbClient) SetLogicalSwitchPortsSecurityGroup(sgName, op string) error {
	if op != "add" && op != "remove" {
		return errors.New("op must be 'add' or 'remove'")
	}

	/* list sg port */
	associatedSgKey := associatedSgKeyPrefix + sgName
	associated := "false" // list false associated sg port when add sg to port external_ids
	if op == "remove" {   // list true associated sg port when remove sg from port external_ids
		associated = "true"
	}

	externalIDs := map[string]string{associatedSgKey: associated}
	lsps, err := c.ListNormalLogicalSwitchPorts(true, externalIDs)
	if err != nil {
		return logWrap(err, wrapErr("list logical switch ports with external_ids %v: %w", externalIDs))
	}

	/* add to or remove from sgs form port external_ids */
	for _, lsp := range lsps {
		if _, err := c.SetLogicalSwitchPortSecurityGroup(&lsp, op, sgName); err != nil {
			return logWrap(err, wrapErr("set logical switch port %s security group %s: %w", lsp.Name, sgName))
		}
	}

	return nil
}

// EnablePortLayer2forward adds "unknown" to logical switch port's addresses
func (c *OVNNbClient) EnablePortLayer2forward(lspName string) error {
	lsp, err := c.getLogicalSwitchPortOrErr(lspName, false)
	if err != nil {
		return err
	}
	if slices.Contains(lsp.Addresses, "unknown") {
		return nil
	}

	lsp.Addresses = append(lsp.Addresses, "unknown")
	if err := c.UpdateLogicalSwitchPort(lsp, &lsp.Addresses); err != nil {
		return logWrap(err, wrapErr("set logical switch port %s addressed=unknown: %w", lspName))
	}

	return nil
}

func (c *OVNNbClient) SetLogicalSwitchPortVlanTag(lspName string, vlanID int) error {
	// valid vlan id is 0~4095
	if vlanID < 0 || vlanID > 4095 {
		return fmt.Errorf("invalid vlan id %d", vlanID)
	}

	lsp, err := c.getLogicalSwitchPortOrErr(lspName, false)
	if err != nil {
		return err
	}

	var vlanTag *int
	if vlanID != 0 {
		vlanTag = new(vlanID)
	}
	if ptr.Equal(lsp.Tag, vlanTag) && ptr.Equal(lsp.TagRequest, vlanTag) {
		return nil
	}

	lsp.Tag, lsp.TagRequest = vlanTag, vlanTag
	if err := c.UpdateLogicalSwitchPort(lsp, &lsp.Tag, &lsp.TagRequest); err != nil {
		return logWrap(err, wrapErr("set logical switch port %s tag %d: %w", lspName, vlanID))
	}

	return nil
}

// UpdateLogicalSwitchPort update logical switch port
func (c *OVNNbClient) UpdateLogicalSwitchPort(lsp *ovnnb.LogicalSwitchPort, fields ...any) error {
	if lsp == nil {
		err := errors.New("logical switch port is nil")
		return logErr(err)
	}

	return c.updateModelLogged("lsp-update", lsp, func(err error) error {
		return fmt.Errorf("update logical switch port %s: %w", lsp.Name, err)
	}, fields...)
}

// SetLogicalSwitchPortDHCPOptions updates only the dhcpv4_options and dhcpv6_options fields
// of a logical switch port. Used to apply per-port DHCP option changes on running pods
// without rebuilding the entire port.
func (c *OVNNbClient) SetLogicalSwitchPortDHCPOptions(portName string, dhcpOptions *DHCPOptionsUUIDs) error {
	lsp, err := c.GetLogicalSwitchPort(portName, false)
	if err != nil {
		return logErr(err)
	}

	var desiredV4, desiredV6 *string
	if dhcpOptions != nil && dhcpOptions.DHCPv4OptionsUUID != "" {
		desiredV4 = &dhcpOptions.DHCPv4OptionsUUID
	}
	if dhcpOptions != nil && dhcpOptions.DHCPv6OptionsUUID != "" {
		desiredV6 = &dhcpOptions.DHCPv6OptionsUUID
	}

	// Fast path: skip the OVN transaction when nothing changed.
	v4Same := (lsp.Dhcpv4Options == nil && desiredV4 == nil) ||
		(lsp.Dhcpv4Options != nil && desiredV4 != nil && *lsp.Dhcpv4Options == *desiredV4)
	v6Same := (lsp.Dhcpv6Options == nil && desiredV6 == nil) ||
		(lsp.Dhcpv6Options != nil && desiredV6 != nil && *lsp.Dhcpv6Options == *desiredV6)
	if v4Same && v6Same {
		return nil
	}

	lsp.Dhcpv4Options = desiredV4
	lsp.Dhcpv6Options = desiredV6
	return c.UpdateLogicalSwitchPort(lsp, &lsp.Dhcpv4Options, &lsp.Dhcpv6Options)
}

// ReconcilePortDHCPOptions reconciles per-port DHCP_Options for a logical switch port.
// When v4Options or v6Options are non-empty (pod has DHCP annotations), it creates/updates
// per-port DHCP_Options rows and updates the LSP if it already exists.
// When both are empty, it uses the LSP's current DHCP pointers (compared against subnetDHCP)
// to detect stale per-port entries, cleaning them up only when needed.
// Returns the effective DHCP UUIDs and whether per-port override is active.
func (c *OVNNbClient) ReconcilePortDHCPOptions(
	lsName, portName string,
	subnetDHCP *DHCPOptionsUUIDs,
	cidrBlock, gateway, v4Options, v6Options string,
	mtu int,
) (*DHCPOptionsUUIDs, bool, error) {
	if v4Options != "" || v6Options != "" {
		// Per-port annotations present: create/update per-port DHCP_Options entries.
		perPortDHCP, err := c.UpdateDHCPOptionsForPort(lsName, portName, cidrBlock, gateway, v4Options, v6Options, mtu)
		if err != nil {
			return nil, false, err
		}
		// Fall back to subnet-level for families without per-port annotation.
		result := &DHCPOptionsUUIDs{
			DHCPv4OptionsUUID: perPortDHCP.DHCPv4OptionsUUID,
			DHCPv6OptionsUUID: perPortDHCP.DHCPv6OptionsUUID,
		}
		if result.DHCPv4OptionsUUID == "" && subnetDHCP != nil {
			result.DHCPv4OptionsUUID = subnetDHCP.DHCPv4OptionsUUID
		}
		if result.DHCPv6OptionsUUID == "" && subnetDHCP != nil {
			result.DHCPv6OptionsUUID = subnetDHCP.DHCPv6OptionsUUID
		}

		// Update LSP if it already exists (reconcile path for running pods).
		// For creation path, LSP doesn't exist yet; the caller passes UUIDs to CreateLogicalSwitchPort.
		lsp, err := c.GetLogicalSwitchPort(portName, true)
		if err != nil {
			return nil, false, err
		}
		if lsp != nil {
			if err := c.updateLSPDHCPPointers(lsp, result); err != nil {
				return nil, false, err
			}
		}
		return result, true, nil
	}

	// No per-port annotations: check if stale per-port entries need cleanup
	// by comparing the LSP's current DHCP pointers with subnet-level UUIDs.
	lsp, err := c.GetLogicalSwitchPort(portName, true)
	if err != nil {
		return subnetDHCP, false, err
	}
	if lsp == nil {
		// Creation path: LSP doesn't exist yet. No stale entries possible.
		return subnetDHCP, false, nil
	}

	subnetV4, subnetV6 := "", ""
	if subnetDHCP != nil {
		subnetV4, subnetV6 = subnetDHCP.DHCPv4OptionsUUID, subnetDHCP.DHCPv6OptionsUUID
	}

	currentV4 := ptrToString(lsp.Dhcpv4Options)
	currentV6 := ptrToString(lsp.Dhcpv6Options)

	if currentV4 == subnetV4 && currentV6 == subnetV6 {
		// Fast path: LSP's DHCP pointers match subnet-level. No per-port DHCP, nothing to do.
		return subnetDHCP, false, nil
	}

	// Stale per-port entries exist (or LSP pointers are outdated): clean up and revert.
	if err := c.DeleteDHCPOptionsForPort(portName); err != nil {
		return nil, false, err
	}
	if err := c.updateLSPDHCPPointers(lsp, subnetDHCP); err != nil {
		return nil, false, err
	}
	return subnetDHCP, false, nil
}

// updateLSPDHCPPointers updates the dhcpv4_options and dhcpv6_options fields on an
// already-fetched LSP object. Skips the OVN transaction when nothing changed.
func (c *OVNNbClient) updateLSPDHCPPointers(lsp *ovnnb.LogicalSwitchPort, dhcpOptions *DHCPOptionsUUIDs) error {
	var desiredV4, desiredV6 *string
	if dhcpOptions != nil && dhcpOptions.DHCPv4OptionsUUID != "" {
		desiredV4 = &dhcpOptions.DHCPv4OptionsUUID
	}
	if dhcpOptions != nil && dhcpOptions.DHCPv6OptionsUUID != "" {
		desiredV6 = &dhcpOptions.DHCPv6OptionsUUID
	}

	v4Same := (lsp.Dhcpv4Options == nil && desiredV4 == nil) ||
		(lsp.Dhcpv4Options != nil && desiredV4 != nil && *lsp.Dhcpv4Options == *desiredV4)
	v6Same := (lsp.Dhcpv6Options == nil && desiredV6 == nil) ||
		(lsp.Dhcpv6Options != nil && desiredV6 != nil && *lsp.Dhcpv6Options == *desiredV6)
	if v4Same && v6Same {
		return nil
	}

	lsp.Dhcpv4Options = desiredV4
	lsp.Dhcpv6Options = desiredV6
	return c.UpdateLogicalSwitchPort(lsp, &lsp.Dhcpv4Options, &lsp.Dhcpv6Options)
}

func ptrToString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// DeleteLogicalSwitchPort deletes a logical switch port and its associated per-port DHCP options.
func (c *OVNNbClient) DeleteLogicalSwitchPort(lspName string) error {
	lsp, err := c.GetLogicalSwitchPort(lspName, true)
	if err != nil {
		return logErr(err)
	}
	if lsp == nil {
		return nil
	}

	// Clean up per-port DHCP entries before deleting the LSP (best-effort).
	if err := c.DeleteDHCPOptionsForPort(lspName); err != nil {
		klog.Warningf("failed to delete per-port dhcp options for %s during LSP deletion: %v", lspName, err)
	}

	return c.DeleteLogicalSwitchPortByUUID(lsp.ExternalIDs[LogicalSwitchKey], lsp.UUID)
}

func (c *OVNNbClient) DeleteLogicalSwitchPortByUUID(lsName, lspUUID string) error {
	ops, err := c.DeleteLogicalSwitchPortOp(lsName, lspUUID)
	return c.transactGenerated("lsp-del", ops, err, nil,
		func(error) error { return fmt.Errorf("failed to delete logical switch port with UUID %s", lspUUID) },
	)
}

// DeleteLogicalSwitchPorts delete logical switch port from logical switch
func (c *OVNNbClient) DeleteLogicalSwitchPorts(externalIDs map[string]string, filter func(lrp *ovnnb.LogicalSwitchPort) bool) error {
	lspList, err := c.ListLogicalSwitchPorts(false, externalIDs, filter)
	if err != nil {
		return logWrap(err, wrapErr("list switch ports: %w"))
	}

	ops := make([]ovsdb.Operation, 0, len(lspList))
	for _, lsp := range lspList {
		op, err := c.DeleteLogicalSwitchPortOp(lsp.ExternalIDs[LogicalSwitchKey], lsp.UUID)
		if err != nil {
			return logWrap(err, wrapErr("generate operations for deleting logical switch port %s: %w", lsp.Name))
		}
		ops = append(ops, op...)
	}

	return c.transactGenerated("lsps-del", ops, nil, nil, wrapErr("del logical switch ports: %w"))
}

// GetLogicalSwitchPort get logical switch port by name
func (c *OVNNbClient) GetLogicalSwitchPort(lspName string, ignoreNotFound bool) (*ovnnb.LogicalSwitchPort, error) {
	if err := requireName(lspName, "logical switch port name is empty"); err != nil {
		return nil, err
	}
	return getIndexedWrap(c.Database, &ovnnb.LogicalSwitchPort{Name: lspName}, ignoreNotFound, func(err error) error {
		return fmt.Errorf("get logical switch port %s: %w", lspName, err)
	})
}

// ListNormalLogicalSwitchPorts list logical switch ports which type is ""
func (c *OVNNbClient) ListNormalLogicalSwitchPorts(needVendorFilter bool, externalIDs map[string]string) ([]ovnnb.LogicalSwitchPort, error) {
	lsps, err := c.ListLogicalSwitchPorts(needVendorFilter, externalIDs, func(lsp *ovnnb.LogicalSwitchPort) bool {
		return lsp.Type == ""
	})
	if err != nil {
		return nil, logWrap(err, wrapErr("list logical switch ports: %w"))
	}

	return lsps, nil
}

// ListLogicalSwitchPortsWithLegacyExternalIDs list logical switch ports with legacy external-ids
func (c *OVNNbClient) ListLogicalSwitchPortsWithLegacyExternalIDs() ([]ovnnb.LogicalSwitchPort, error) {
	return filterLogged(c.Database, &ovnnb.LogicalSwitchPort{}, func(lsp *ovnnb.LogicalSwitchPort) bool {
		return len(lsp.ExternalIDs) == 0 || lsp.ExternalIDs[LogicalSwitchKey] == "" || lsp.ExternalIDs["vendor"] == ""
	}, func(err error) error {
		return fmt.Errorf("failed to list logical switch ports with legacy external-ids: %w", err)
	})
}

func (c *OVNNbClient) ListLogicalSwitchPorts(needVendorFilter bool, externalIDs map[string]string, filter func(lsp *ovnnb.LogicalSwitchPort) bool) ([]ovnnb.LogicalSwitchPort, error) {
	return filterLogged(c.Database, &ovnnb.LogicalSwitchPort{}, logicalSwitchPortFilter(needVendorFilter, externalIDs, filter), func(err error) error {
		return fmt.Errorf("list logical switch ports: %w", err)
	})
}

func (c *OVNNbClient) LogicalSwitchPortExists(name string) (bool, error) {
	return existsByGet(c.GetLogicalSwitchPort, name)
}

// CreateLogicalSwitchPortOp create operations which create logical switch port
func (c *OVNNbClient) CreateLogicalSwitchPortOp(lsp *ovnnb.LogicalSwitchPort, lsName string) ([]ovsdb.Operation, error) {
	if lsp == nil {
		return nil, errors.New("logical_switch_port is nil")
	}

	if lsp.ExternalIDs == nil {
		lsp.ExternalIDs = make(map[string]string)
	}

	// attach necessary info
	lsp.ExternalIDs[LogicalSwitchKey] = lsName
	lsp.ExternalIDs["vendor"] = util.CniTypeName

	/* create logical switch port */
	klog.V(3).Infof("create logical switch port %s in logical switch %s", lsp.Name, lsName)
	models, uuids := modelsAndUUIDs([]*ovnnb.LogicalSwitchPort{lsp}, func(port *ovnnb.LogicalSwitchPort) string { return port.UUID })
	ops, err := createAndAttachOps(c, &ovnnb.LogicalSwitchPort{}, models, func(ids []string) ([]ovsdb.Operation, error) {
		return c.LogicalSwitchUpdatePortOp(lsName, ids[0], ovsdb.MutateOperationInsert)
	}, uuids)
	if err != nil {
		return nil, logWrap(err, wrapErr("generate operations for creating logical switch port %s: %w", lsp.Name))
	}
	return ops, nil
}

// DeleteLogicalSwitchPortOp create operations which delete logical switch port
func (c *OVNNbClient) DeleteLogicalSwitchPortOp(lsName, lspUUID string) ([]ovsdb.Operation, error) {
	if lsName != "" {
		exist, err := c.LogicalSwitchExists(lsName)
		if err != nil {
			return nil, logErr(err)
		}
		if !exist {
			lsName = ""
		}
	}
	klog.Infof("delete logical switch port with UUID %s from logical switch %q", lspUUID, lsName)
	ops, err := c.LogicalSwitchUpdatePortOp(lsName, lspUUID, ovsdb.MutateOperationDelete)
	if err != nil {
		return nil, logWrap(err, wrapErr("generate operations for deleting logical switch port with UUID %s from logical switch %q: %w", lspUUID, lsName))
	}
	return ops, nil
}

// UpdateLogicalSwitchPortOp create operations which update logical switch port
func (c *OVNNbClient) UpdateLogicalSwitchPortOp(lsp *ovnnb.LogicalSwitchPort, fields ...any) ([]ovsdb.Operation, error) {
	// not found, skip
	if lsp == nil {
		return nil, nil
	}

	op, err := c.Database.Table(&ovnnb.LogicalSwitchPort{}).UpdateOps(lsp, lsp, fields...)
	if err != nil {
		return nil, logWrap(err, wrapErr("generate operations for updating logical switch port %s: %w", lsp.Name))
	}

	return op, nil
}

// logicalSwitchPortFilter filter logical_switch_port which match the given externalIDs and the custom filter
func logicalSwitchPortFilter(needVendorFilter bool, externalIDs map[string]string, filter func(lsp *ovnnb.LogicalSwitchPort) bool) func(lsp *ovnnb.LogicalSwitchPort) bool {
	return func(lsp *ovnnb.LogicalSwitchPort) bool {
		if needVendorFilter && !hasVendor(lsp.ExternalIDs) {
			return false
		}
		if !matchExternalIDs(lsp.ExternalIDs, externalIDs) {
			return false
		}
		return filter == nil || filter(lsp)
	}
}

// getLogicalSwitchPortSgs get logical switch port security group
func getLogicalSwitchPortSgs(lsp *ovnnb.LogicalSwitchPort) set.Set[string] {
	sgs := set.Of[string]()
	if lsp != nil {
		for key, value := range lsp.ExternalIDs {
			if strings.HasPrefix(key, associatedSgKeyPrefix) && value == "true" {
				sgs.Insert(strings.ReplaceAll(key, associatedSgKeyPrefix, ""))
			}
		}
	}

	return sgs
}

// SetLogicalSwitchPortActivationStrategy sets activation-strategy to rarp for the logical switch port
func (c *OVNNbClient) SetLogicalSwitchPortActivationStrategy(lspName, chassis string) error {
	lsp, err := c.GetLogicalSwitchPort(lspName, false)
	if err != nil {
		klog.Errorf("failed to get logical switch port %s: %v", lspName, err)
		return err
	}

	if lsp == nil {
		return logFmt("logical switch port %s not found", lspName)
	}

	if lsp.Options != nil && lsp.Options["requested-chassis"] != "" {
		applyRequestedChassis(lsp, "", "")
		if err = c.UpdateLogicalSwitchPort(lsp, &lsp.Options); err != nil {
			klog.Errorf("failed to clear activation strategy for the logical switch port %s: %v", lspName, err)
			return err
		}
	}

	applyRequestedChassis(lsp, fmt.Sprintf("%s,%s", chassis, chassis), "rarp")
	if err = c.UpdateLogicalSwitchPort(lsp, &lsp.Options); err != nil {
		klog.Errorf("failed to set activation strategy to rarp for the logical switch port %s: %v", lspName, err)
		return err
	}

	return nil
}

// SetLogicalSwitchPortMigrateOptions set logical switch port options of migrate
func (c *OVNNbClient) SetLogicalSwitchPortMigrateOptions(lspName, srcNodeName, targetNodeName string) error {
	// to facilitate the migration of the VM: ovn-nbctl lsp-set-options migrator requested-chassis=src,target activation-strategy=rarp
	// the options will be removed after the migration is completed
	if srcNodeName == "" || targetNodeName == "" {
		return logFmt("src and target node can not be empty on migrator port %s", lspName)
	}
	if srcNodeName == targetNodeName {
		return logFmt("src and target node can not be the same on migrator port %s", lspName)
	}

	lsp, src, target, err := c.GetLogicalSwitchPortMigrateOptions(lspName)
	if err != nil {
		return logErr(err)
	}
	if lsp == nil {
		return logFmt("no migrator logical switch port %s", lspName)
	}

	if src == srcNodeName && target == targetNodeName {
		// already set
		return nil
	}

	requestedChassis := fmt.Sprintf("%s,%s", srcNodeName, targetNodeName)
	applyRequestedChassis(lsp, requestedChassis, "rarp")
	klog.Infof("set migrator logical switch port %s options: %v", lspName, lsp.Options)
	if err := c.UpdateLogicalSwitchPort(lsp, &lsp.Options); err != nil {
		return logFmt("failed to set migrator logical switch port %s options requested chassis %s: %w", lspName, requestedChassis, err)
	}
	return nil
}

// GetLogicalSwitchPortMigrateOptions get logical switch port src and target node name options of migrate
func (c *OVNNbClient) GetLogicalSwitchPortMigrateOptions(lspName string) (*ovnnb.LogicalSwitchPort, string, string, error) {
	lsp, err := c.GetLogicalSwitchPort(lspName, false)
	if err != nil {
		return nil, "", "", logFmt("failed to get migrator logical switch port %s: %w", lspName, err)
	}
	if lsp == nil {
		return nil, "", "", logFmt("logical switch port %s not found", lspName)
	}
	if lsp.Options == nil {
		return lsp, "", "", nil
	}
	src, target := parseRequestedChassisPair(lsp.Options)
	return lsp, src, target, nil
}

func (c *OVNNbClient) ResetLogicalSwitchPortMigrateOptions(lspName, srcNodeName, targetNodeName string, migratedFail bool) error {
	lsp, err := c.GetLogicalSwitchPort(lspName, false)
	if err != nil {
		return logFmt("failed to get migrator logical switch port %s: %w", lspName, err)
	}
	if lsp == nil {
		return logFmt("logical switch port %s not found", lspName)
	}

	if lsp.Options == nil {
		klog.Infof("logical switch port %s has no options", lspName)
		return nil
	}
	requestedChassis, ok := lsp.Options["requested-chassis"]
	if !ok {
		klog.Infof("logical switch port %s has no migrator options", lspName)
		return nil
	}
	// Only reset the options set for this very migration: a newer migration of the same VM may
	// have taken the port over, and resetting it here would strand its target port
	if expected := fmt.Sprintf("%s,%s", srcNodeName, targetNodeName); requestedChassis != expected {
		klog.Infof("skip resetting migrator port %s: requested-chassis %q does not belong to the migration from %s to %s",
			lspName, requestedChassis, srcNodeName, targetNodeName)
		return nil
	}
	chassis := targetNodeName
	if migratedFail {
		chassis = srcNodeName
		klog.Infof("reset migrator port %s to source node %s", lspName, srcNodeName)
	} else {
		klog.Infof("reset migrator port %s to target node %s", lspName, targetNodeName)
	}
	applyRequestedChassis(lsp, chassis, "")
	if err := c.UpdateLogicalSwitchPort(lsp, &lsp.Options); err != nil {
		return logFmt("failed to reset options for migrator logical switch port %s: %w", lspName, err)
	}
	return nil
}

// CleanLogicalSwitchPortMigrateOptions clean logical switch port options of migration
func (c *OVNNbClient) CleanLogicalSwitchPortMigrateOptions(lspName string) error {
	lsp, err := c.GetLogicalSwitchPort(lspName, true)
	if err != nil {
		return logFmt("failed to get migrator logical switch port %s: %w", lspName, err)
	}
	if lsp == nil {
		return nil
	}
	if lsp.Options == nil {
		return nil
	}
	if _, ok := lsp.Options["requested-chassis"]; !ok {
		return nil
	}
	// migrated pod port has requested-chassis, if pod force deleted, the vm pod may schedule to another node
	// if not clean the requested-chassis, the pod has no network connectivity
	applyRequestedChassis(lsp, "", "")
	klog.Infof("cleaned migrator logical switch port %s options: %v", lspName, lsp.Options)
	if err := c.UpdateLogicalSwitchPort(lsp, &lsp.Options); err != nil {
		return logFmt("failed to clean options for migrator logical switch port %s: %w", lspName, err)
	}
	return nil
}
