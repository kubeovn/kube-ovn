# Node-local OVN v2alpha1 API design

This document defines the first API stage for the node-local OVN deployment profile. The resources use `kubeovn.io/v2alpha1` and form a new contract. The profile does not alias, embed, or convert an earlier Kube-OVN API type.

## Resource model

```text
NetworkFabric (one node-local deployment profile)
  ├── OvnZone (one Kubernetes node and one local OVN NB/SB pair)
  ├── RoutingDomain (one VPC forwarding domain)
  │     └── NetworkSegment (shared or node-partitioned address domain)
  │            └── SegmentSlice (one segment attachment in one zone)
  └── transport pools (router-facing TS addresses)
```

`NetworkFabric` selects the node-local topology, Kubernetes-backed control plane, Geneve encapsulation, eligible nodes, and transport address pools. `OvnZone` records the node incarnation and the observed local OVN endpoints. `RoutingDomain` is the VPC-level logical router domain. `NetworkSegment` selects the address topology and Pod interface contract. `SegmentSlice` is the durable per-segment, per-zone allocation and readiness record.

## NetworkFabric

```yaml
apiVersion: kubeovn.io/v2alpha1
kind: NetworkFabric
metadata:
  name: node-local
spec:
  mode: NodeLocal
  controlPlane: Kubernetes
  encapsulation: Geneve
  transportPools:
    ipv4CIDR: 172.31.0.0/16
    ipv6CIDR: 2001:db8:31::/48
```

The transport pools are reserved for router-facing Transit Switch links. They are separate from every workload pool. `controlPlane: Kubernetes` means the Kubernetes API and etcd are the shared intent and allocation store. No shared interconnect database is part of this contract.

## RoutingDomain and NetworkSegment

```yaml
apiVersion: kubeovn.io/v2alpha1
kind: RoutingDomain
metadata:
  name: production
spec:
  fabricRef: node-local
  allowInterSegmentTraffic: true
---
apiVersion: kubeovn.io/v2alpha1
kind: NetworkSegment
metadata:
  name: shared-web
spec:
  routingDomainRef: production
  topology: Shared
  podInterface: HostRoute
  addressPools:
    ipv4CIDR: 10.10.0.0/24
    ipv6CIDR: 2001:db8:10::/64
  gatewayPolicy:
    mode: PerZone
---
apiVersion: kubeovn.io/v2alpha1
kind: NetworkSegment
metadata:
  name: isolated-payments
spec:
  routingDomainRef: production
  topology: NodePartitioned
  podInterface: HostRoute
  addressPools:
    ipv4CIDR: 10.30.0.0/24
    ipv6CIDR: 2001:db8:30::/64
  childPrefixLengths:
    ipv4: 26
    ipv6: 80
  gatewayPolicy:
    mode: PerZone
```

`topology` and `podInterface` are independent choices. `Shared` keeps one allocation pool and one segment Transit Switch across zones. `NodePartitioned` allocates a disjoint child prefix to each admitted zone and forwards remote child prefixes through the RoutingDomain's router-facing Transit Switch. `OnLink` uses the selected segment or child prefix on the Pod interface. `HostRoute` uses `/32` and `/128`, installs a link-scope route to the local gateway, and sends same-segment traffic through the local logical router.

The `GatewayPolicy` is `PerZone` in the first stage. Each admitted zone receives an independent LRP IP and MAC. The actual assignment is recorded in `SegmentSlice`, allowing the node-local controller to use the local gateway as the Pod's default route without a gateway-owner node.

## OvnZone and SegmentSlice

```yaml
apiVersion: kubeovn.io/v2alpha1
kind: OvnZone
metadata:
  name: node-a
spec:
  fabricRef: node-local
  nodeName: worker-a
  nodeUID: 4e1d0b8d-7c70-4e1e-8e2c-9c4d8f1c1234
  lifecycle: Active
---
apiVersion: kubeovn.io/v2alpha1
kind: SegmentSlice
metadata:
  name: isolated-payments-node-a
spec:
  segmentRef: isolated-payments
  zoneRef: node-a
  prefixes:
    ipv4CIDR: 10.30.0.0/26
    ipv6CIDR: 2001:db8:30::/80
  gateway:
    ipv4: 10.30.0.1
    ipv6: 2001:db8:30::1
    mac: 02:00:00:30:00:01
  lifecycle: Active
```

For a shared segment, `SegmentSlice.spec.prefixes` is empty because all slices use the segment pool. The slice still carries a per-zone gateway. For a node-partitioned segment, `prefixes` is the allocated child prefix and is the only connected workload prefix on that zone's child switch. The cluster controller owns allocation and lifecycle. The node controller reports `status.appliedRevision`, local switch/router names, and readiness after the local NB/SB has applied the record.

## Immutability and status

The following desired fields are immutable after the resource is admitted: fabric mode, control-plane mode, encapsulation, segment topology, address pools, child prefix lengths, and the node identity of a zone. Changing a topology or attachment mode requires draining and recreating affected Pod interfaces. Controllers set `status.observedGeneration` and `status.conditions` using the standard Kubernetes condition shape. A status record is observational and never becomes the source of allocation truth.

The first implementation stage intentionally stops at the API contract, generated CRDs, and scheme types. Controllers, conversion webhooks, CNI changes, and node-local OVN programming are later stages.
