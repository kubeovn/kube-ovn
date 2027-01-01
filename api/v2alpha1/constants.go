package v2alpha1

const (
	GroupName = "kubeovn.io"
	Version   = "v2alpha1"

	NodeUIDLabel = GroupName + "/node-uid"

	KindNetwork       = "Network"
	KindSubnet        = "Subnet"
	KindFabricProfile = "FabricProfile"
	KindEgressPolicy  = "EgressPolicy"

	SubnetTypeL2        = "L2"
	SubnetTypeL3        = "L3"
	L3ModeRoute         = "Route"
	GatewayModeExternal = "External"

	AddressModeMACOnly   = "MACOnly"
	AddressModeManaged   = "Managed"
	AddressRequestStatic = "Static"
	AddressRequestAuto   = "Auto"
	FamilyIPv4           = "IPv4"
	FamilyIPv6           = "IPv6"
	FamilyMAC            = "MAC"

	ServiceScopeNetwork  = "Network"
	ServiceScopeSubnet   = "Subnet"
	ServiceScopeDisabled = "Disabled"

	DHCPModeOVNNative = "OVNNative"
	DHCPModeDisabled  = "Disabled"

	MulticastModeDisabled   = "Disabled"
	MulticastModeLocalRelay = "LocalRelay"
	MulticastModeSnooping   = "Snooping"

	EgressModeLocal            = "Local"
	EgressModeCentralized      = "Centralized"
	SNATBackendHost            = "Host"
	SNATActionDrop             = "Drop"
	SNATActionNoSNAT           = "NoSNAT"
	SNATActionSNAT             = "SNAT"
	SNATSourceFixed            = "Fixed"
	SNATSourceRoutePreferred   = "RoutePreferredSource"
	SNATSourceInterfaceAddress = "InterfaceAddress"
	SNATSourceMasquerade       = "Masquerade"
	SNATSelectionLowestIP      = "LowestIP"
	SNATInterfaceAnyAllowed    = "AnyAllowed"

	RouteViaSubnetGateway = "SubnetGateway"
	RouteActionReplace    = "Replace"

	HostRoutingMain = "Main"

	DomainMain          = "Main"
	DomainTable         = "Table"
	DomainFabricVNI     = "FabricVNI"
	DomainNodeVNI       = "NodeVNI"
	DomainSystemAddress = "SystemAddress"
	DomainPrimaryIP     = "PrimaryIP"

	PhasePrepared    = "Prepared"
	PhaseBound       = "Bound"
	PhaseReleased    = "Released"
	PhaseCommitted   = "Committed"
	PhaseAllocated   = "Allocated"
	PhaseSchedulable = "Schedulable"

	NodeRoleAccess  = "Access"
	NodeStateActive = "Active"
)
