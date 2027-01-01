package db

// The schemas come from OVN v26.09.0 and its pinned OVS submodule.
//go:generate go tool modelgen -p ovs -o ovs vswitch.ovsschema
//go:generate go tool modelgen -p nb -o nb ovn-nb.ovsschema
//go:generate go tool modelgen -p sb -o sb ovn-sb.ovsschema
