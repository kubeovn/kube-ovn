# MetalLB underlay localport interfaces

`Subnet.spec.externalLBInterface` opts an IPv4, IPv6, or dual-stack underlay subnet into a
service-addressless L2 speaker interface. An empty value retains the existing MetalLB
integration and its per-Service provider bridge flows.

```text
MetalLB speaker -> mlb0 (ARP/NDP only) -> shared localport -> localnet -> physical LAN
physical LAN -> localnet -> OVN load balancer -> underlay backend
```

The shared logical switch port is `external-lb_<subnet>` with type `localport`,
addresses `unknown`, no port security, and option
`localnet-neighbor-discovery-only=true`.
Every eligible node binds its own `br-int` internal interface to that port.
Its locally administered unicast MAC is derived from the node name and Subnet
UID, so advertisements from different nodes do not move the same source MAC
between physical switch ports. In OVN 26.03 localports do not learn logical FDB
entries; the per-node MACs therefore do not compete for one logical FDB entry.
The explicit option also makes the logical switch local to a node that has only
the speaker port, so MetalLB can learn that the interface is ready on every
eligible node.

## Requirements

- Rebuild the Kube-OVN base image with the included OVN controller patch, then
  deploy that image on **all** participating nodes before enabling this field.
  An older OVN controller ignores the option and continues blocking localport
  ARP and IPv6 Neighbor Discovery to localnet. A Kubernetes readiness label does not
  verify OVN patch support.
- Use the normal base image for underlay Service traffic. Enable OVN load
  balancing and the `ls_dnat_mod_dl_dst` NB option for backend MAC rewriting.
  Use the default VPC, `enableExternalLBAddress: true`, and an IPv4, IPv6, or
  dual-stack VLAN subnet without `logicalGateway`, `u2oInterconnection`, or
  routed mode.
- Use `ExternalTrafficPolicy: Local`. External packets enter the node selected
  by MetalLB and OVN applies DNAT there. A reply from a backend on another node
  would leave through that backend node's localnet port without traversing the
  announcing node's conntrack state, so Cluster-policy traffic cannot preserve
  the client IP or reliably return through the Service VIP. Keep MetalLB on
  nodes that have a local backend for the Service.
- Use a unique Linux interface name (1–15 letters, digits, underscores or
  hyphens) per opted-in subnet. The daemon refuses to take over unrelated Linux
  interfaces, OVS interfaces or OVS ports. Reserved names are rejected.
- Keep `net.ipv4.conf.all.proxy_arp` and `proxy_arp_pvlan` at zero for IPv4 and
  dual-stack subnets, and `net.ipv6.conf.all.proxy_ndp` at zero for IPv6 and
  dual-stack subnets. The daemon refuses to bind an interface when host-wide
  proxy resolution is enabled for an address family in use.
- Do not assign an IPv4 or global IPv6 address to this interface or let a host
  network manager configure it. For IPv6 and dual-stack subnets the daemon adds
  one stable `fe80::/64` link-local address derived from the interface's unique
  MAC because MetalLB's NDP responder requires it. The daemon removes every
  other address and disables automatic IPv6 address generation. The OVN port
  carries only ARP and IPv6 Neighbor Solicitation/Advertisement; other IPv4 and
  IPv6 traffic is dropped in both directions.

## Configuration

Add the following to an existing eligible Subnet:

```yaml
spec:
  enableExternalLBAddress: true
  externalLBInterface: mlb0
```

Wait for `ovn.kubernetes.io/external-lb-mlb0=true` on participating nodes, then
configure the relevant MetalLB advertisement:

```yaml
apiVersion: metallb.io/v1beta1
kind: L2Advertisement
metadata:
  name: underlay
  namespace: metallb-system
spec:
  ipAddressPools:
    - underlay
  interfaces:
    - mlb0
  nodeSelectors:
    - matchLabels:
        ovn.kubernetes.io/external-lb-mlb0: "true"
```

For interface names ending in a hyphen or underscore, append `.ready` to the
label key. For example, `mlb_` uses `ovn.kubernetes.io/external-lb-mlb_.ready`.

MetalLB interface selectors do not themselves limit leader election to nodes
with that interface. Keep the readiness selector and ensure other advertisements
for the same pool do not broaden the eligible nodes or interfaces. Existing
provider network exclusions and readiness also determine which nodes get mlb0.

For IPv4 and dual-stack subnets, the internal interface has `arp_ignore=8` and
IPv4 proxy resolution and forwarding disabled. For IPv6 and dual-stack subnets,
it adds only the NDP link-local address, disables automatic address generation,
and refuses to publish readiness unless global and interface `proxy_ndp` are
zero. It keeps ARP enabled
at the link level because MetalLB excludes NOARP interfaces. These settings
suppress kernel replies for addresses on other host interfaces, including IPVS
VIPs, while allowing MetalLB's raw ARP and ICMPv6 replies. The patched OVN
controller admits only ARP and ICMPv6 Neighbor Solicitation/Advertisement in
either direction at this port, so router advertisements, redirects, and other IP
traffic never reach the host stack. It also keeps the port's local-only tunnel
behavior. Ordinary localports retain the original localnet restriction.

Service IP packets enter through localnet and run OVN DNAT and the existing
backend destination MAC rewrite. They do not traverse the speaker interface or
the Linux IP stack. Provider bridge Service flows are omitted in this mode;
cached rules from the previous mode are removed. Keep the existing Service annotation
`ovn.kubernetes.io/service_external_ip_from_subnet` and address-pool integration
for the target Subnet as described in the standard MetalLB underlay guide.

## Lifecycle and rollback

The daemon reconciles every three seconds. It creates missing owned interfaces,
repairs their configuration, restores the IPv6 NDP link-local address, removes
other accidentally assigned addresses, and removes
stale interfaces and readiness labels after rename, disable, Subnet deletion or
provider exclusion. New interfaces remain unbound until host isolation succeeds;
failed host configuration unbinds an existing interface. Changes are eventually
consistent with MetalLB election and OVN programming.

To return to the existing integration, update the MetalLB interface and node
selectors for that integration, then clear `externalLBInterface`. The controller
removes the shared localport; the daemon removes owned internal interfaces and
restores legacy per-Service flows through Service reconciliation. Coordinate the
advertisement change with this switch because it can briefly interrupt access.

## Validation

Unit tests cover scope validation, stable distinct MACs, kernel isolation errors,
address removal, provider eligibility, foreign interface ownership, LSP drift
repair and deletion, and removal of cached flows after Subnet deletion or mode
changes. The OVN patch extends the existing localport gARP regression with option
enablement and removal. The base-image CI runs a dummy-datapath packet test
against the packaged OVN/OVS binaries before uploading normal and DPDK images.
The test runs byte-identical daemon copies from an executable temporary filesystem
without inheriting file capability xattrs, so it can keep all container capabilities
dropped. The image filesystem and its production binaries remain read-only.
It verifies default ARP suppression, bidirectional ARP and IPv6 Neighbor
Discovery with the option enabled, bidirectional IPv4 and IPv6 drops, no
localport FDB learning, suppression after removing the option, and ARP/NDP
advertisement from a switch with no local backend or router port. Normal images
also verify the northd backend destination MAC rewrite.
The same test runs in the scheduled base-image workflows, including normal
multi-architecture builds.

The MetalLB E2E suite runs the localport case using the rebuilt image from
the PR build. It checks unique service-addressless interfaces and kernel isolation,
external access without source NAT, a local backend on the advertising node,
absence of provider Service flows, VIP migration between two backend nodes,
accidental address removal, internal port recreation, CNI daemon restart,
provider exclusion and restoration, and cleanup and connectivity after returning
to legacy mode. The supported data path requires a backend on the announcing
node. Leader checks use ServiceL2Status and the speaker MAC rather than the
physical NIC MAC used by the legacy integration.
