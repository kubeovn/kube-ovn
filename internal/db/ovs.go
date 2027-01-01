package db

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/ovn-kubernetes/libovsdb/ovsdb"
)

type Port struct {
	Bridge, Name, IfaceID string
	MAC                   string
	MTU                   int
	VLAN                  int64
}

type ovsState struct {
	root, bridge, port, iface ovsdb.Row
}

// Read only the requested bridge and interface, including their references.
// All three names are unique indexes in the Open_vSwitch schema.
func (d *Databases) readOVS(ctx context.Context, bridge, name string) (ovsState, error) {
	ops := []ovsdb.Operation{Select("Open_vSwitch", "_uuid")}
	if bridge == "" {
		ops[0].Columns = append(ops[0].Columns, "external_ids")
	}
	if bridge != "" {
		ops = append(ops, selectByName("Bridge", bridge, "_uuid", "ports"))
	}
	if name != "" && bridge != "" {
		ops = append(ops,
			selectByName("Port", name, "_uuid", "interfaces"),
			selectByName("Interface", name, "_uuid", "external_ids", "type", "ofport", "error"))
	}
	var s ovsState
	result, err := d.Transact(ctx, OVS, ops...)
	if err != nil {
		return s, err
	}
	rows := []*ovsdb.Row{&s.root, &s.bridge, &s.port, &s.iface}
	for i, r := range result {
		if len(r.Rows) == 1 {
			*rows[i] = r.Rows[0]
		}
	}
	if s.root == nil {
		return s, fmt.Errorf("missing Open_vSwitch singleton")
	}
	return s, nil
}

func (s ovsState) checkOwner(p Port) error {
	if s.port == nil || p.Name == p.Bridge || !slices.Contains(IDs(s.bridge["ports"]), ID(s.port)) {
		return fmt.Errorf("port %s does not belong to bridge %s", p.Name, p.Bridge)
	}
	if ids := IDs(s.port["interfaces"]); s.iface == nil || len(ids) != 1 || ids[0] != ID(s.iface) {
		return fmt.Errorf("unexpected interfaces on port %s", p.Name)
	}
	if StringMap(s.iface["external_ids"])["iface-id"] != p.IfaceID {
		return fmt.Errorf("wrong OVS binding for %s", p.Name)
	}
	return nil
}

func checkOFPort(name string, iface ovsdb.Row) error {
	if msg, ok := iface["error"].(string); ok && msg != "" {
		return fmt.Errorf("OVS interface %s: %s", name, msg)
	}
	if n, ok := iface["ofport"].(float64); !ok || n <= 0 {
		return fmt.Errorf("OVS interface %s has no valid ofport", name)
	}
	return nil
}

func (d *Databases) CheckPort(ctx context.Context, host, ifaceID string) error {
	s, err := d.readOVS(ctx, "br-int", host)
	if err != nil {
		return err
	}
	if err = s.checkOwner(Port{Bridge: "br-int", Name: host, IfaceID: ifaceID}); err != nil {
		return err
	}
	return checkOFPort(host, s.iface)
}

func ovsMutate(table string, row ovsdb.Row, mutations ...ovsdb.Mutation) ovsdb.Operation {
	return ovsdb.Operation{Op: ovsdb.OperationMutate, Table: table, Where: byID(row), Mutations: mutations}
}

func (s ovsState) verifyOwner() []ovsdb.Operation {
	// ovn-controller may add and remove tunnel ports on this bridge
	// concurrently. Only the membership of our port is relevant.
	membership := verifyColumn("Bridge", s.bridge, "_uuid")
	membership.Where = append(membership.Where,
		ovsdb.NewCondition("ports", ovsdb.ConditionIncludes, Set(s.port["_uuid"])))
	return []ovsdb.Operation{
		membership,
		verifyColumn("Port", s.port, "interfaces"),
		verifyColumn("Interface", s.iface, "external_ids"),
	}
}

// Increment and read next_cfg in the same transaction as the changes. Waiting
// for cur_cfg also handles vswitchd combining concurrent updates in one pass.
func (d *Databases) commitOVS(ctx context.Context, root ovsdb.Row, iface string, ops ...ovsdb.Operation) error {
	ops = append(ops, ovsMutate("Open_vSwitch", root, ovsdb.Mutation{Column: "next_cfg", Mutator: ovsdb.MutateOperationAdd, Value: 1}), Select("Open_vSwitch", "next_cfg"))
	result, err := d.Transact(ctx, OVS, ops...)
	if err != nil {
		return err
	}
	if result[len(ops)-2].Count != 1 {
		return fmt.Errorf("Open_vSwitch singleton changed")
	}
	goal := result[len(ops)-1].Rows[0]["next_cfg"]
	wait := waitConfig("Open_vSwitch", root, "cur_cfg", goal, 10000)
	ops = []ovsdb.Operation{wait}
	if iface != "" {
		ops = append(ops, selectByName("Interface", iface, "error", "ofport"))
	}
	result, err = d.Transact(ctx, OVS, ops...)
	if err != nil || iface == "" {
		return err
	}
	if len(result[1].Rows) == 0 {
		return fmt.Errorf("OVS interface %s disappeared", iface)
	}
	return checkOFPort(iface, result[1].Rows[0])
}

// Apply only managed keys. The site and ovn-controller also write external_ids.
func replaceExternalIDs(root ovsdb.Row, values map[string]string) ovsdb.Operation {
	keys := make([]any, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	return ovsMutate("Open_vSwitch", root,
		ovsdb.Mutation{Column: "external_ids", Mutator: ovsdb.MutateOperationDelete, Value: Set(keys...)},
		ovsdb.Mutation{Column: "external_ids", Mutator: ovsdb.MutateOperationInsert, Value: Map(values)})
}

func (p Port) rows() (ovsdb.Row, ovsdb.Row) {
	iface, port := ovsdb.Row{}, ovsdb.Row{}
	if p.IfaceID != "" {
		iface["external_ids"] = Map(map[string]string{"iface-id": p.IfaceID})
	}
	if p.MAC != "" {
		iface["type"], iface["mac"], iface["mtu_request"] = "internal", p.MAC, p.MTU
	}
	if p.VLAN > 0 {
		port["vlan_mode"], port["trunks"] = "trunk", Set(p.VLAN)
	} else if p.IfaceID == "" {
		port["vlan_mode"], port["trunks"] = Set(), Set()
	}
	return iface, port
}

func (s ovsState) portOps(p Port) ([]ovsdb.Operation, error) {
	iface, port := p.rows()
	if s.port == nil && s.iface == nil {
		iface["name"], port["name"] = p.Name, p.Name
		port["interfaces"] = Set(UUID("iface"))
		return []ovsdb.Operation{
			{Op: ovsdb.OperationInsert, Table: "Interface", Row: iface, UUIDName: "iface"},
			{Op: ovsdb.OperationInsert, Table: "Port", Row: port, UUIDName: "port"},
		}, nil
	}

	if err := s.checkOwner(p); err != nil {
		return nil, err
	}
	kind := s.iface["type"]
	if p.MAC != "" && kind != "internal" || p.MAC == "" && kind != "" && kind != "system" {
		return nil, fmt.Errorf("unexpected OVS interface type %v for %s", kind, p.Name)
	}
	// Ownership was verified above. Keep all other interface metadata.
	delete(iface, "external_ids")
	ops := s.verifyOwner()
	if len(iface) > 0 {
		ops = append(ops, ovsdb.Operation{Op: ovsdb.OperationUpdate, Table: "Interface", Where: byID(s.iface), Row: iface})
	}
	if len(port) > 0 {
		ops = append(ops, ovsdb.Operation{Op: ovsdb.OperationUpdate, Table: "Port", Where: byID(s.port), Row: port})
	}
	return ops, nil
}

func (d *Databases) EnsurePort(ctx context.Context, p Port) error {
	s, err := d.readOVS(ctx, p.Bridge, p.Name)
	if err != nil {
		return err
	}
	if s.bridge == nil || p.Name == "" {
		return fmt.Errorf("missing bridge or port name for %s/%s", p.Bridge, p.Name)
	}
	ops, err := s.portOps(p)
	if err != nil {
		return err
	}
	if s.port == nil {
		ops = append(ops, ovsMutate("Bridge", s.bridge, ovsdb.Mutation{Column: "ports", Mutator: ovsdb.MutateOperationInsert, Value: Set(UUID("port"))}))
	}
	return d.commitOVS(ctx, s.root, p.Name, ops...)
}

func (d *Databases) InitSwitch(ctx context.Context, uid, remote string) error {
	return d.ensureBridge(ctx, Port{Bridge: "br-int"}, map[string]string{
		"system-id": uid, "ovn-remote": remote, "ovn-encap-type": "geneve", "ovn-encap-ip": "127.0.0.1",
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
	var ops []ovsdb.Operation
	if p.Name != "" {
		ops, err = s.portOps(p)
		if err != nil {
			return err
		}
	}
	bridge := ovsdb.Row{}
	if ids != nil {
		ops = append(ops, replaceExternalIDs(s.root, ids))
		bridge["fail_mode"] = "secure"
	}
	if s.bridge == nil {
		// As with add-br, the local port is an internal interface named after
		// its bridge. All references, including any uplink, commit atomically.
		ports := []any{UUID("localPort")}
		if p.Name != "" {
			ports = append(ports, UUID("port"))
		}
		bridge["name"], bridge["ports"] = p.Bridge, Set(ports...)
		ops = append(ops,
			ovsdb.Operation{Op: ovsdb.OperationInsert, Table: "Interface", UUIDName: "localIface", Row: ovsdb.Row{"name": p.Bridge, "type": "internal"}},
			ovsdb.Operation{Op: ovsdb.OperationInsert, Table: "Port", UUIDName: "localPort", Row: ovsdb.Row{"name": p.Bridge, "interfaces": Set(UUID("localIface"))}},
			ovsdb.Operation{Op: ovsdb.OperationInsert, Table: "Bridge", UUIDName: "bridge", Row: bridge},
			ovsMutate("Open_vSwitch", s.root, ovsdb.Mutation{Column: "bridges", Mutator: ovsdb.MutateOperationInsert, Value: Set(UUID("bridge"))}))
	} else {
		if len(bridge) > 0 {
			ops = append(ops, ovsdb.Operation{Op: ovsdb.OperationUpdate, Table: "Bridge", Where: byID(s.bridge), Row: bridge})
		}
		if p.Name != "" && s.port == nil {
			ops = append(ops, ovsMutate("Bridge", s.bridge, ovsdb.Mutation{Column: "ports", Mutator: ovsdb.MutateOperationInsert, Value: Set(UUID("port"))}))
		}
	}
	iface := p.Name
	if iface == "" {
		iface = p.Bridge
	}
	return d.commitOVS(ctx, s.root, iface, ops...)
}

// Removing the parent's strong reference lets OVSDB collect the subtree.
func (d *Databases) DeletePort(ctx context.Context, bridge, name, ifaceID string) error {
	s, err := d.readOVS(ctx, bridge, name)
	if err != nil || s.port == nil {
		return err
	}
	if err = s.checkOwner(Port{Bridge: bridge, Name: name, IfaceID: ifaceID}); err != nil {
		return err
	}
	detach := ovsMutate("Bridge", s.bridge, ovsdb.Mutation{Column: "ports", Mutator: ovsdb.MutateOperationDelete, Value: Set(s.port["_uuid"])})
	return d.commitOVS(ctx, s.root, "", append(s.verifyOwner(), detach)...)
}

var fabricBridge = regexp.MustCompile(`^kb[0-9a-f]{10}$`)

func (d *Databases) DeleteBridge(ctx context.Context, bridge string) error {
	if !fabricBridge.MatchString(bridge) {
		return fmt.Errorf("refusing to remove unmanaged OVS bridge %s", bridge)
	}
	s, err := d.readOVS(ctx, bridge, "")
	if err != nil || s.bridge == nil {
		return err
	}
	return d.commitOVS(ctx, s.root, "", ovsMutate("Open_vSwitch", s.root, ovsdb.Mutation{Column: "bridges", Mutator: ovsdb.MutateOperationDelete, Value: Set(s.bridge["_uuid"])}))
}

func (d *Databases) ConfigureEVPN(ctx context.Context, ports, locals, mappings []string) error {
	s, err := d.readOVS(ctx, "", "")
	if err != nil {
		return err
	}
	// Preserve the site's external gateway provider bridges.
	old := StringMap(s.root["external_ids"])["ovn-bridge-mappings"]
	for entry := range strings.SplitSeq(old, ",") {
		if _, br, ok := strings.Cut(entry, ":"); ok && !fabricBridge.MatchString(br) {
			mappings = append(mappings, entry)
		}
	}
	slices.Sort(ports)
	slices.Sort(locals)
	slices.Sort(mappings)
	update := replaceExternalIDs(s.root, map[string]string{
		"ovn-evpn-vxlan-ports": strings.Join(ports, ","),
		"ovn-evpn-local-ip":    strings.Join(locals, ","),
		"ovn-bridge-mappings":  strings.Join(mappings, ","),
	})
	return d.commitOVS(ctx, s.root, "", verifyColumn("Open_vSwitch", s.root, "external_ids"), update)
}
