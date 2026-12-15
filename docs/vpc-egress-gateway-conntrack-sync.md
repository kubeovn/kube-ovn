# ActiveActive shared-VIP SNAT for VPC Egress Gateways

Set `spec.conntrackSync.enabled` to run a BGP-based VPC Egress Gateway as a shared-VIP, ActiveActive SNAT gateway. Every ready replica uses the same external VIP as its explicit SNAT source, advertises that VIP through IP BGP or EVPN Type 5, and synchronizes its NAT entries with the other replicas.

```yaml
apiVersion: kubeovn.io/v1
kind: VpcEgressGateway
metadata:
  name: routed-egress
  namespace: tenant-a
spec:
  replicas: 2
  internalSubnet: tenant-a-gateway
  externalSubnet: underlay
  bgpConf: upstream-routers
  externalIPPool: gateway-next-hops
  externalVIPs:
    - 192.0.2.20
  policies:
    - snat: true
      subnets:
        - tenant-a-workloads
  conntrackSync:
    enabled: true
```

`externalVIPs` gives all replicas one shared SNAT identity. It is independent of `externalIPs`, which retains its existing per-replica meaning. Use the external subnet's IPAM, explicit `externalIPs`, or `externalIPPool` to give each replica a distinct external address for its BGP next hop; `externalIPs` and `externalIPPool` remain mutually exclusive.

Put each VIP in the external subnet's `spec.excludeIps` so IPAM cannot later assign it to a Pod. Do not include a VIP in any IPPool. The admission and controller validation reject a VIP that is not explicitly excluded, belongs to an IPPool, is already allocated, or overlaps another gateway's address.

Use at least two replicas and explicit SNAT policies. Selectors, non-SNAT policies, PrimaryCNI external networks, and more than one VIP per address family are rejected. Every policy address family needs an internal gateway, external gateway, external VIP, and routing peer. An ordinary IP BGP peer must use the prefix address family. An EVPN session may carry an IPv4 or IPv6 Type 5 route over either BGP transport family. Reserve VIPs explicitly; they must not overlap a replica address or another gateway's VIP.

Each replica installs explicit SNAT rules for the policy source prefixes to the shared VIP. It does not use per-Pod MASQUERADE in this mode. Inbound forwarding from the external interface is dropped unless it matches an `ESTABLISHED` or `RELATED` conntrack entry, because the advertised VIP is a return identity rather than an inbound service address.

Without EVPN, FRR advertises the VIP as an IPv4 `/32` or IPv6 `/128` in the BGP unicast address family, and does not advertise the policy source prefixes. Duplicate advertisements intentionally provide alternate return paths. Upstream BGP must use multipath to distribute replies across replicas; receivers that keep only the best path select one replica and move the route when that path fails.

With `evpnConf`, each replica injects the VIP host route into its EVPN VRF and advertises an EVPN Type 5 IP Prefix route. The route's next hop is the replica's VXLAN VTEP, while the VNI and route target identify the EVPN routing domain. Each replica derives a different RD from its own Pod address so the same VIP from different replicas is not treated as an update to one route. EVPN Type 5 is used because the shared VIP does not own a MAC or VTEP; Type 2 MAC/IP routes would assign both to one replica. An EVPN receiver imports the route target, installs one route or an EVPN multipath set according to its policy, and returns the packet through VXLAN. The receiving replica reverses the synchronized NAT entry and routes the packet back to the VPC. EVPN route convergence still determines when a reply can reach a surviving VTEP.

Leave `bgpConf.spec.routerID` empty for a shared-VIP gateway. Each replica derives a unique BGP router ID and EVPN RD from its own Pod address. A single global router ID can make remote BGP path selection discard identical paths from another replica even though their RDs differ, so controller validation rejects a non-empty shared router ID.

The internal network must carry multicast between gateway Pods, including across nodes. The default transport is IPv4 when available and IPv6 on an IPv6-only subnet. Allow the group and UDP port on that network, and enable multicast forwarding or snooping on the CNI and underlay where required. Restrict access to the internal gateway network because conntrackd multicast is unauthenticated. The default group is derived from the gateway UID, using the `239.0.0.0/8` range for IPv4 or transient site-scoped multicast (`ff15::/16`) for IPv6. The default UDP port is 3780.

The sidecar replicates IPv4 and IPv6 TCP, UDP, and ICMP connections whose shared-SNAT source matches a configured policy prefix. Connections local to a replica, including its routing, management, and synchronization traffic, remain local. New replicas request a copy of their peers' state after startup and after multicast traffic returns. Replication is best-effort. Replicas allocate source ports independently, so two replicas can race to create the same translated tuple; synchronization cannot prevent that collision. A replica can also stop before its entry reaches a peer, or BGP/EVPN can converge before the replacement receives the entry. Existing connections can therefore fail even when synchronization is enabled.

`ConntrackSyncReady` reports that conntrackd is running and each replica has recently received multicast traffic from a peer. It does not attest to a complete table, collision-free allocations, or BGP convergence. A multicast outage degrades state synchronization while the gateway continues forwarding new traffic. ActiveBackup ownership, leader election, fencing, and lossless failover are not provided by this mode.
