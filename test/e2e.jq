# Adapt the shipped IPv4 examples to the kind workers and requested stack.
def with_v6($values):
  if $stack == "ipv4" then .
  elif $stack == "dual" then . + $values
  else $values end;

def pool($firstKey; $secondKey; $value):
  if $stack == "ipv6" then .[$firstKey] = $value
  elif $stack == "dual" then .[$secondKey] = $value
  else . end;

def configure:
  if .kind == "FabricProfile" then
    .spec.peers[0].address = $second |
    .spec.overrides = [{nodeName: $worker, peers: [.spec.peers[0] + {address: $first}]}] |
    if $stack == "ipv6" then
      .spec.routerID = "192.0.2.1" |
      .spec.overrides[0].routerID = "192.0.2.2"
    else . end
  elif .kind == "Network" then
    .spec.transports[0].source = {interface: "eth0", family: (if $stack == "ipv6" then "IPv6" else "IPv4" end)} |
    .spec.transports[0].transit |= pool("cidr"; "secondaryCIDR"; "fd30:10::/64")
  elif .kind == "Subnet" and .spec.type == "L3" then
    .spec.cidrs |= with_v6(["fd40::/56"]) |
    .spec.nodePrefixLength |= with_v6({ipv6: 64})
  elif .kind == "Subnet" then
    .spec.cidrs |= with_v6(["fd60::/64"]) |
    .spec |= pool("serviceRange"; "secondaryServiceRange"; "fd60::200-fd60::239") |
    .spec.hostAccess |= pool("range"; "secondaryRange"; "fd60::160-fd60::199") |
    .spec.ipam.reserved |= with_v6(["fd60::8-fd60::12"]) |
    .spec.ipam.excluded |= with_v6(["fd60::13-fd60::15"])
  elif .kind == "NetworkBinding" then
    .spec.attachments[1].addressRequests |= with_v6([
      {family: "IPv6", mode: "Static", primary: true, address: "fd60::8"},
      {family: "IPv6", mode: "Auto", count: 1}
    ])
  elif .kind == "PodRoutePolicy" then
    .spec.routes |= with_v6([{action: "Add", dst: "2001:db8:51::/64", via: "fd60::13", metric: 50}])
  else . end;

{apiVersion: "v1", kind: "List", items: [
  .[] | (if .kind == "List" then .items[] else . end) | configure
]}
