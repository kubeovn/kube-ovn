package db

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"

	"github.com/kubeovn/kube-ovn/v2/internal/db/ovs"
)

const (
	systemIDKey    = "system-id"
	remoteKey      = "ovn-remote"
	encapTypeKey   = "ovn-encap-type"
	encapIPKey     = "ovn-encap-ip"
	evpnPortsKey   = "ovn-evpn-vxlan-ports"
	evpnLocalIPKey = "ovn-evpn-local-ip"
	localEncapType = "geneve"
	localEncapIP   = "127.0.0.1"

	IntegrationBridge = "br-int"
	ifaceIDKey        = "iface-id"
	bridgeMappingsKey = "ovn-bridge-mappings"
	internalType      = "internal"
	systemType        = "system"
	portUUID          = "port"

	HostPortPrefix       = "host-"
	FabricBridgePrefix   = "kb"
	FabricBridgeIDLength = 10
)

// ErrForeign distinguishes an ownership mismatch from a failed database
// read. An attempted topology change may never have created this object.
var ErrForeign = errors.New("foreign OVS object")

type Port struct {
	Bridge, Name, IfaceID string
	MAC                   string
	MTU                   int
	VLAN                  int64
}

type ovsState struct {
	tx     *transaction
	root   *ovs.OpenvSwitch
	bridge *ovs.Bridge
	port   *ovs.Port
	iface  *ovs.Interface
}

// Read only the requested bridge and interface, including their references.
// All three names are unique indexes in the Open_vSwitch schema.
func (d *Databases) readOVS(ctx context.Context, bridge, name string) (*ovsState, error) {
	tx, err := d.transaction(ctx, OVS)
	if err != nil {
		return nil, err
	}
	var roots []*ovs.OpenvSwitch
	var bridges []*ovs.Bridge
	var ports []*ovs.Port
	var ifaces []*ovs.Interface
	out := []any{&roots}
	root := &ovs.OpenvSwitch{}
	if bridge == "" {
		tx.add(tx.Select(root, &root.UUID, &root.ExternalIDs))
	} else {
		tx.add(tx.Select(root, &root.UUID))
		br := &ovs.Bridge{Name: bridge}
		tx.add(tx.Where(br).Select(br, &br.UUID, &br.Ports, &br.ExternalIDs))
		out = append(out, &bridges)
		if name != "" {
			port := &ovs.Port{Name: name}
			iface := &ovs.Interface{Name: name}
			tx.add(tx.Where(port).Select(port, &port.UUID, &port.Interfaces))
			tx.add(tx.Where(iface).Select(iface, &iface.UUID, &iface.ExternalIDs, &iface.Type, &iface.Ofport, &iface.Error))
			out = append(out, &ports, &ifaces)
		}
	}
	if err := tx.run(ctx, out...); err != nil {
		return nil, err
	}
	if len(roots) != 1 {
		return nil, fmt.Errorf("missing Open_vSwitch singleton")
	}
	return &ovsState{tx: tx, root: roots[0], bridge: first(bridges), port: first(ports), iface: first(ifaces)}, nil
}

func (s *ovsState) checkOwner(p Port) error {
	if s.bridge == nil || s.port == nil || p.Name == p.Bridge || !slices.Contains(s.bridge.Ports, s.port.UUID) {
		return fmt.Errorf("port %s does not belong to bridge %s", p.Name, p.Bridge)
	}
	if s.iface == nil || len(s.port.Interfaces) != 1 || s.port.Interfaces[0] != s.iface.UUID {
		return fmt.Errorf("unexpected interfaces on port %s", p.Name)
	}
	if s.iface.ExternalIDs[owner] != infrastructure || s.iface.ExternalIDs[ifaceIDKey] != p.IfaceID {
		return fmt.Errorf("wrong OVS binding for %s", p.Name)
	}
	return nil
}

func checkOFPort(name string, iface *ovs.Interface) error {
	if iface == nil {
		return fmt.Errorf("OVS interface %s disappeared", name)
	}
	if iface.Error != nil && *iface.Error != "" {
		return fmt.Errorf("OVS interface %s: %s", name, *iface.Error)
	}
	if iface.Ofport == nil || *iface.Ofport <= 0 {
		return fmt.Errorf("OVS interface %s has no valid ofport", name)
	}
	return nil
}

func (d *Databases) CheckPort(ctx context.Context, host, ifaceID string) error {
	s, err := d.readOVS(ctx, IntegrationBridge, host)
	if err != nil {
		return err
	}
	if err = s.checkOwner(Port{Bridge: IntegrationBridge, Name: host, IfaceID: ifaceID}); err != nil {
		return err
	}
	return checkOFPort(host, s.iface)
}

func (s *ovsState) verifyOwner() {
	// ovn-controller may add and remove tunnel ports on this bridge
	// concurrently. Only the membership of our port is relevant.
	br := s.bridge
	membership := model.Condition{Field: &br.Ports, Function: ovsdb.ConditionIncludes, Value: []string{s.port.UUID}}
	s.tx.add(s.tx.WhereAll(br, equal(&br.UUID, br.UUID), membership).Wait(ovsdb.WaitConditionEqual, new(int), br, &br.UUID))
	s.tx.verify(s.port, &s.port.Interfaces)
	s.tx.verify(s.iface, &s.iface.ExternalIDs, &s.iface.Type)
}

// Increment and read next_cfg in the same transaction as the changes. Waiting
// for cur_cfg also handles vswitchd combining concurrent updates in one pass.
func (s *ovsState) commit(ctx context.Context, name string) error {
	tx, root := s.tx, s.root
	// Abort the write if the database was reinitialized after readOVS.
	tx.verify(root, &root.UUID)
	tx.add(tx.Where(root).Mutate(root, model.Mutation{Field: &root.NextCfg, Mutator: ovsdb.MutateOperationAdd, Value: 1}))
	tx.add(tx.Select(root, &root.NextCfg))
	var roots []*ovs.OpenvSwitch
	if err := tx.run(ctx, &roots); err != nil {
		return err
	}
	if len(roots) != 1 {
		return fmt.Errorf("Open_vSwitch singleton changed")
	}
	tx.waitConfig(root, &root.UUID, &root.CurCfg, roots[0].NextCfg, ovsWaitMillis)
	if name == "" {
		return tx.run(ctx)
	}
	iface := &ovs.Interface{Name: name}
	tx.add(tx.Where(iface).Select(iface, &iface.Error, &iface.Ofport))
	var ifaces []*ovs.Interface
	if err := tx.run(ctx, &ifaces); err != nil {
		return err
	}
	return checkOFPort(name, first(ifaces))
}

// Apply only managed keys. The site and ovn-controller also write external_ids.
func (s *ovsState) replaceExternalIDs(values map[string]string) {
	root := s.root
	s.tx.add(s.tx.Where(root).Mutate(root,
		model.Mutation{Field: &root.ExternalIDs, Mutator: ovsdb.MutateOperationDelete, Value: slices.Sorted(maps.Keys(values))},
		model.Mutation{Field: &root.ExternalIDs, Mutator: ovsdb.MutateOperationInsert, Value: values}))
}

func (s *ovsState) portOps(p Port) error {
	tx := s.tx
	iface := &ovs.Interface{UUID: "iface", Name: p.Name}
	port := &ovs.Port{UUID: portUUID, Name: p.Name, Interfaces: []string{iface.UUID}}
	if p.MAC != "" {
		iface.Type, iface.MAC, iface.MTURequest = internalType, &p.MAC, &p.MTU
	}
	if p.VLAN > 0 {
		port.VLANMode = new(ovs.PortVLANModeTrunk)
		port.Trunks = []int{int(p.VLAN)}
	}
	if s.port == nil && s.iface == nil {
		iface.ExternalIDs = map[string]string{owner: infrastructure}
		if p.IfaceID != "" {
			iface.ExternalIDs[ifaceIDKey] = p.IfaceID
		}
		tx.add(tx.Create(iface))
		tx.add(tx.Create(port))
		if br := s.bridge; br != nil {
			tx.add(tx.Where(br).Mutate(br, model.Mutation{Field: &br.Ports, Mutator: ovsdb.MutateOperationInsert, Value: []string{port.UUID}}))
		}
		return nil
	}

	if err := s.checkOwner(p); err != nil {
		return err
	}
	kind := s.iface.Type
	if p.MAC != "" && kind != internalType || p.MAC == "" && kind != "" && kind != systemType {
		return fmt.Errorf("unexpected OVS interface type %v for %s", kind, p.Name)
	}
	// Ownership was verified above. Keep all other interface metadata.
	s.verifyOwner()
	if p.MAC != "" {
		tx.add(tx.Where(s.iface).Update(iface, &iface.Type, &iface.MAC, &iface.MTURequest))
	}
	if p.VLAN > 0 || p.IfaceID == "" {
		tx.add(tx.Where(s.port).Update(port, &port.VLANMode, &port.Trunks))
	}
	return nil
}

func (d *Databases) EnsurePort(ctx context.Context, p Port) error {
	s, err := d.readOVS(ctx, p.Bridge, p.Name)
	if err != nil {
		return err
	}
	if s.bridge == nil || p.Name == "" {
		return fmt.Errorf("missing bridge or port name for %s/%s", p.Bridge, p.Name)
	}
	if err := s.portOps(p); err != nil {
		return err
	}
	return s.commit(ctx, p.Name)
}

func (d *Databases) InitSwitch(ctx context.Context, uid, remote string) error {
	return d.ensureBridge(ctx, Port{Bridge: IntegrationBridge}, map[string]string{
		systemIDKey:  uid,
		remoteKey:    remote,
		encapTypeKey: localEncapType,
		encapIPKey:   localEncapIP,
	})
}

func (d *Databases) EnsureBridge(ctx context.Context, name, uplink string, vlan int64) error {
	return d.ensureBridge(ctx, Port{Bridge: name, Name: uplink, VLAN: vlan}, nil)
}

func (d *Databases) ensureBridge(ctx context.Context, p Port, ids map[string]string) error {
	s, err := d.readOVS(ctx, p.Bridge, p.Name)
	if err != nil {
		return err
	}

	if ids == nil && s.bridge != nil && s.bridge.ExternalIDs[owner] != infrastructure {
		return fmt.Errorf("foreign OVS bridge %s", p.Bridge)
	}
	tx, root := s.tx, s.root
	if p.Name != "" {
		if err := s.portOps(p); err != nil {
			return err
		}
	}
	bridge := &ovs.Bridge{Name: p.Bridge, UUID: "bridge"}
	if ids != nil {
		s.replaceExternalIDs(ids)
		bridge.FailMode = new(ovs.BridgeFailModeSecure)
	} else {
		bridge.ExternalIDs = map[string]string{owner: infrastructure}
	}
	if s.bridge == nil {
		// As with add-br, the local port is an internal interface named after
		// its bridge. All references, including any uplink, commit atomically.
		iface := &ovs.Interface{UUID: "localIface", Name: p.Bridge, Type: internalType}
		port := &ovs.Port{UUID: "localPort", Name: p.Bridge, Interfaces: []string{iface.UUID}}
		bridge.Ports = []string{port.UUID}
		if p.Name != "" {
			bridge.Ports = append(bridge.Ports, portUUID)
		}
		tx.add(tx.Create(iface))
		tx.add(tx.Create(port))
		tx.add(tx.Create(bridge))
		tx.add(tx.Where(root).Mutate(root, model.Mutation{Field: &root.Bridges, Mutator: ovsdb.MutateOperationInsert, Value: []string{bridge.UUID}}))
	} else if bridge.FailMode != nil {
		tx.add(tx.Where(s.bridge).Update(bridge, &bridge.FailMode))
	}
	iface := p.Name
	if iface == "" {
		iface = p.Bridge
	}
	return s.commit(ctx, iface)
}

// Removing the parent's strong reference lets OVSDB collect the subtree.
func (d *Databases) DeletePort(ctx context.Context, bridge, name, ifaceID string) error {
	s, err := d.readOVS(ctx, bridge, name)
	if err != nil || s.port == nil {
		return err
	}
	if err = s.checkOwner(Port{Bridge: bridge, Name: name, IfaceID: ifaceID}); err != nil {
		return fmt.Errorf("%w: %w", ErrForeign, err)
	}
	s.verifyOwner()
	br := s.bridge
	s.tx.add(s.tx.Where(br).Mutate(br, model.Mutation{Field: &br.Ports, Mutator: ovsdb.MutateOperationDelete, Value: []string{s.port.UUID}}))
	return s.commit(ctx, "")
}

var fabricBridge = regexp.MustCompile(fmt.Sprintf(`^%s[0-9a-f]{%d}$`, FabricBridgePrefix, FabricBridgeIDLength))

func (d *Databases) DeleteBridge(ctx context.Context, bridge string) error {
	if !fabricBridge.MatchString(bridge) {
		return fmt.Errorf("refusing to remove unmanaged OVS bridge %s", bridge)
	}
	s, err := d.readOVS(ctx, bridge, bridge)
	if err != nil || s.bridge == nil {
		return err
	}

	if s.bridge.ExternalIDs[owner] != infrastructure {
		return fmt.Errorf("%w: bridge %s", ErrForeign, bridge)
	}
	// Deleting the bridge also drops every port's strong reference.
	// Wait for ovn-controller to detach its patch and protect site ports.
	if s.port == nil || len(s.bridge.Ports) != 1 || s.bridge.Ports[0] != s.port.UUID {
		return fmt.Errorf("bridge %s still has external ports or lacks its local port", bridge)
	}
	s.tx.verify(s.bridge, &s.bridge.ExternalIDs, &s.bridge.Ports)
	root := s.root
	s.tx.add(s.tx.Where(root).Mutate(root, model.Mutation{Field: &root.Bridges, Mutator: ovsdb.MutateOperationDelete, Value: []string{s.bridge.UUID}}))
	return s.commit(ctx, "")
}

func (d *Databases) ConfigureEVPN(ctx context.Context, ports, locals, mappings []string) error {
	s, err := d.readOVS(ctx, "", "")
	if err != nil {
		return err
	}
	// Preserve the site's external gateway provider bridges.
	old := s.root.ExternalIDs[bridgeMappingsKey]
	for entry := range strings.SplitSeq(old, ",") {
		if _, br, ok := strings.Cut(entry, ":"); ok && !fabricBridge.MatchString(br) {
			mappings = append(mappings, entry)
		}
	}
	slices.Sort(ports)
	slices.Sort(locals)
	slices.Sort(mappings)
	s.tx.verify(s.root, &s.root.ExternalIDs)
	s.replaceExternalIDs(map[string]string{
		evpnPortsKey:      strings.Join(ports, ","),
		evpnLocalIPKey:    strings.Join(locals, ","),
		bridgeMappingsKey: strings.Join(mappings, ","),
	})
	return s.commit(ctx, "")
}
