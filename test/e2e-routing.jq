# Use dedicated eBGP sessions for the native and EVPN address families.
def native_node($node; $id; $source; $peer):
  .node = $node |
  .routerID = $id |
  .source = {interface: "eth0", address: $source} |
  .peers[0] += {
    address: $peer, sourceAddress: $source, remotePort: $port,
    families: ["unicast"], holdSeconds: 30, keepaliveSeconds: 10, ebgpMultiHop: 2
  } |
  if $backend == "gobgp" then
    .peers[0].authSecretRef = {namespace: "fabric-system", name: "native-peer", key: "password"}
  else . end;

def configure:
  .default as $network |
  $network.spec.routeProfiles[0].nodes as $nodes |
  .datacenter.spec |= (
    .localASN = $nodes[0].localASN |
    .peers[0] += {address: $second, remoteASN: $nodes[1].localASN} |
    .overrides = [{
      nodeName: $worker2, localASN: $nodes[1].localASN,
      peers: [.peers[0] + {address: $first, remoteASN: $nodes[0].localASN}]
    }]
  ) |
  .default.spec.fabricRef = .datacenter.metadata.name |
  .default.spec.transports = .cluster.spec.transports |
  .default.spec.transports[0] |= (
    .source = {interface: "eth0", address: $first} |
    .overrides = [{nodeName: $worker2, source: {interface: "eth0", address: $second}}]
  ) |
  .default.spec.nodeSelector.matchExpressions[0].values = [$worker, $worker2] |
  .default.spec.routeProfiles[0].nodes[0] |= native_node($worker; $first; $native1; $native2) |
  .default.spec.routeProfiles[0].nodes[1] |= native_node($worker2; $second; $native2; $native1) |
  .application.spec.networkRef = $network.metadata.name |
  .application.spec.nativeInteropRef = .compute.spec.routeRef |
  {apiVersion: "v1", kind: "List", items: [.datacenter, .default, .compute, .application]};

[.[] | if .kind == "List" then .items[] else . end] | INDEX(.metadata.name) | configure
