# ActiveActive conntrack synchronization for VPC Egress Gateway

Set `spec.conntrackSync.enabled` to replicate forwarding state across replicas of an
L3 BGP VPC Egress Gateway. Each active replica has its own internal and external
addresses. OVN continues to select egress next hops, and every replica advertises
the configured non-SNAT source prefixes as return routes. Configure multipath on
the upstream router if it should use more than one return next hop.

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
  policies:
    - snat: false
      subnets:
        - tenant-a-workloads
  conntrackSync:
    enabled: true
```

Use two or more replicas. The standard Kube-OVN image supplies conntrackd and
its startup script. A custom workload image must supply both.

The internal network must carry multicast between gateway Pods, including across
nodes. The default transport is IPv4 when available and IPv6 on an IPv6-only
subnet. Allow the group and UDP port on that network, and enable multicast
forwarding or snooping on the CNI and underlay where required. Restrict access to
the internal gateway network to trusted workloads because conntrackd multicast is
unauthenticated. The default group is derived from the gateway UID, using the
`239.0.0.0/8` range for IPv4 or transient site-scoped multicast (`ff15::/16`)
for IPv6. The default UDP port is 3780. An explicit `multicastGroup` chooses
the transport family and must match an address family of the internal subnet.
Use a transient IPv6 group with scope larger than link-local.
Choose a group and port that are unique among gateways on that network.

Each source address family requires an internal and external gateway and an
upstream BGP neighbour of the same family. FRR exports the CIDRs from the policies
and the CIDRs of referenced subnets. SNAT policies, selectors, and EVPN are
unsupported with this option.

The sidecar replicates IPv4 and IPv6 TCP, UDP, and ICMP conntrack entries. New
replicas request a copy of the peers' state after startup and after multicast
traffic returns. During rolling updates, Kubernetes keeps an old replica
available while the replacement has time to request state. Replication is
best-effort, so a route can converge before the replica receives a flow entry.
An outage that lasts through a rolling update can leave a flow without a
surviving copy.
The `ConntrackSyncReady` condition reports whether conntrackd is running and each
replica has recently received multicast traffic from a peer. It does not attest
to a complete conntrack table or probe BGP convergence. A multicast outage
degrades state synchronization while the gateway continues forwarding traffic.
