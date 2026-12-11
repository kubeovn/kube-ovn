#! /usr/bin/env bash

set -o errexit
set -o nounset
set -o pipefail

OVS_VERSION="4.0"
OVN_VERSION="26.09"

# download vswitch/nb/sb schema files
curl -sSf -L --retry 5 -o vswitch.ovsschema \
    https://raw.githubusercontent.com/openvswitch/ovs/refs/heads/branch-${OVS_VERSION}/vswitchd/vswitch.ovsschema
curl -sSf -L --retry 5 -o ovn-nb.ovsschema \
    https://raw.githubusercontent.com/ovn-org/ovn/refs/heads/branch-${OVN_VERSION}/ovn-nb.ovsschema
curl -sSf -L --retry 5 -o ovn-sb.ovsschema \
    https://raw.githubusercontent.com/ovn-org/ovn/refs/heads/branch-${OVN_VERSION}/ovn-sb.ovsschema

# remove old generated files
rm -rfv pkg/ovsdb/vswitch pkg/ovsdb/ovnnb pkg/ovsdb/ovnsb

# generate go code from vswitch/nb/sb schema files
go tool github.com/ovn-kubernetes/libovsdb/cmd/modelgen \
    -p vswitch -o pkg/ovsdb/vswitch vswitch.ovsschema
go tool github.com/ovn-kubernetes/libovsdb/cmd/modelgen \
    -p ovnnb -o pkg/ovsdb/ovnnb ovn-nb.ovsschema
go tool github.com/ovn-kubernetes/libovsdb/cmd/modelgen \
    -p ovnsb -o pkg/ovsdb/ovnsb ovn-sb.ovsschema

# Keep the upstream schemas embedded in model.go, but omit unused fields that
# cannot be mapped against both OVN 26.03 and 26.09 during a rolling upgrade.
sed -i '/ovsdb:"options"/d' pkg/ovsdb/ovnnb/address_set.go pkg/ovsdb/ovnsb/address_set.go
sed -i '/ovsdb:"outport"/d' pkg/ovsdb/ovnnb/network_function.go
sed -i '/ovsdb:"nb_cfg_timestamp"/d' pkg/ovsdb/ovnsb/sb_global.go
gofmt -w pkg/ovsdb/ovnnb/{address_set,network_function}.go pkg/ovsdb/ovnsb/{address_set,sb_global}.go

# remove downloaded schema files
rm -fv vswitch.ovsschema ovn-nb.ovsschema ovn-sb.ovsschema

# add generated files to git
git add pkg/ovsdb/vswitch pkg/ovsdb/ovnnb pkg/ovsdb/ovnsb
