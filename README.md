# KubeOVN Fabric CNI

KubeOVN Fabric is a Linux CNI for Kubernetes 1.37 and later. It uses the
`kubeovn.io/v2alpha1` API and supports CNI 1.0.0 and 1.1.0. The image includes
two Go binaries. The container runtime invokes `fabric-cni`, and `fabric` runs
the cluster services.

```text
API server -> admission -> Pod + gate
controller -> ResourceClaim + PodAttachment -> scheduler <- ResourceSlice
kubelet -> DRA plugin -> Prepare -> IP/MAC leases
CRI -> fabric-cni -> netns + rtnetlink FDs -> agent -> veth -> br-int
                                                            |
                 +------------------------------------------+
                 |
                 +-- L2 LS ------ EVPN / VXLAN or physical bridge
                 +-- L3 LS ------ local LR ---- transit LS ---- VXLAN
                        |             |
                   host internal      +---- route link ---- Linux FIB
                        |                                      |
                        +----------- main or tenant VRF -------+
```

Each worker runs its own OVSDB, OVN northbound (NB) and southbound (SB)
databases, `ovn-northd`, `ovs-vswitchd`, and `ovn-controller`. Each SB database
registers a single chassis identified by the local Node UID.

The controller uses controller-runtime for leader election and watches
Kubernetes objects. It serves node configuration over HTTPS. Each node
authenticates with a token bound to its DaemonSet Pod.

During ADD and CHECK, `fabric-cni` opens the target network namespace and an
rtnetlink socket inside it. The plugin passes both file descriptors to the agent
in a single message over a local Unix socket. The agent uses them to create the
veth pair and configure addresses and routes. The node records progress on disk
during preparation, binding, and release so it can handle repeated calls and
retry failed operations. Before updating OVS and host networking, the agent
journals the resources it may create. A successful reconciliation clears the
pending inventory after cleaning up obsolete ports, bridges, links and routes.

Once a minute, the agent checks incomplete preparations and missing workload
ports with the controller. When both the Pod and ResourceClaim UIDs are gone,
it withdraws advertisements and removes local ports before releasing leases.
It also resumes interrupted releases. After a selector change, the controller
waits for the node to acknowledge its new topology and for attachments and
leases to drain before reclaiming unused node reservations. FRR configurations
belong to the Node UID and follow Kubernetes owner-reference garbage collection.

## Build and verify

The `draft/v2` branch targets fresh installations. APIs, configuration, on-disk
node state, and component protocols can change between revisions. Use the same
revision for the CRDs, Helm chart, image, and host CNI plugin.

```bash
make build
make test
make lint
CNI_COMMAND=VERSION ./bin/fabric-cni
make image IMAGE=registry.example.net/network/fabric:v2alpha1
docker push registry.example.net/network/fabric:v2alpha1
```

The build uses Go 1.27.5. The image builds OVN 26.09.0 and the OVS revision it
references from source. Replace the example image name with a registry and
repository you can access. The default image name is a Helm configuration value.

When upgrading OVN, copy `ovs/vswitchd/vswitch.ovsschema`, `ovn-nb.ovsschema`,
and `ovn-sb.ovsschema` from the corresponding source tree into `internal/db/`.
Run `go generate ./internal/db` from the repository root to regenerate the
`ovs`, `nb`, and `sb` packages with the libovsdb model generator pinned in
`go.mod`.

The image includes `ovsdb-client`, `ovs-appctl`, `ovs-ofctl`, and debugging
tools for all three databases. With the default runtime directory, run these
queries in a node datapath container.

```bash
ovs-vsctl --no-wait --db=unix:/run/kubeovn/ovs/ovs.sock show
ovn-nbctl --db=unix:/run/kubeovn/ovs/nb.sock show
ovn-sbctl --db=unix:/run/kubeovn/ovs/sb.sock show
```

### Isolated tests

- `make test-api` requires Linux user and network namespaces, etcd,
  kube-apiserver, kube-scheduler, kubectl, Helm, OpenSSL, curl, jq, and
  iproute2. Put the Kubernetes 1.37 binaries on `PATH`. The script starts a
  temporary API server with RBAC, an admission webhook, and a scheduler in an
  isolated network. It creates two Node objects and calls controller methods to
  simulate kubelet preparation and release. It also starts the controller to
  test HTTPS, TokenReview, agent Pod-bound tokens, and node identity checks. The
  API server runs with `--allow-privileged=false` and validates both control
  plane and datapath workloads. The test disables the ServiceAccount admission
  plugin.
- `make test-nft` checks dual-stack nftables transactions, rollback, cleanup,
  and bidirectional IPv4 and IPv6 SNAT traffic in a separate network namespace. The Linux
  kernel must support inet NAT, conntrack zones, FIB lookups, route next hops,
  and veth pairs.
- `make test-evpn` installs and withdraws unicast and flood entries on a real
  VXLAN interface in a private network namespace. The kernel must permit FDB
  deletion in a user namespace.
- `make test-ovn` requires the OVS and OVN utilities from the image on `PATH`.
  Set `OVS_SCHEMA_DIR` and `OVN_SCHEMA_DIR` to the corresponding schema
  directories. The test runs real daemons with a dummy datapath to check
  database initialization, bridges and ports, NB transaction rollback,
  dual-stack DHCP, and cleanup. The node package also includes
  `TestSandboxLinks`, which uses an in-memory port implementation to test veth
  pairs, dual-stack networking, multiple addresses, and routes in an isolated
  network.

### Multi-node E2E tests

Use a Linux Docker host with Open vSwitch, VXLAN, VRF, VLAN and nftables
support. Install Go, kind v0.33.0, kubectl, Helm, OpenSSL, curl and jq.
Each invocation builds a static test probe, creates a Kubernetes 1.37 cluster
with a private kubeconfig and deletes the cluster on exit. Fabric CI builds
one runtime image per commit and runs these seven jobs independently.

```bash
make image
make test-e2e
IP_FAMILY=ipv6 make test-e2e
IP_FAMILY=dual make test-e2e
E2E_SUITE=topology IP_FAMILY=dual make test-e2e
E2E_SUITE=routing make test-e2e
E2E_SUITE=frr make test-e2e
E2E_SUITE=egress make test-e2e
```

- The standard IPv4, IPv6 and dual-stack jobs check admission, DRA placement,
  reserved and excluded IPs, multiple interfaces and addresses, Pod routes,
  EVPN, Service traffic, NetworkPolicy and lease reuse. The IPv6 cluster
  uses IPv6 for the API, VTEPs, BGP sessions and workloads.
- The dual-stack job also installs the ClusterNetworkPolicy v1beta1 CRD. It
  tests namespace and workload selection, competing claims, MAC-only Ethernet
  frames, Service scope, endpoint changes, named ports, ACL precedence,
  API port isolation, controller and agent restarts, and CNI version handling,
  STATUS, CHECK, ADD, GC and DEL against a running sandbox.
- The topology job tests local and remote L3 routing, L2 and L3 host ports,
  DHCPv4 leases and DHCPv6 advertisements, multicast, an external VLAN gateway,
  VRF isolation, per-node VTEP selection, dual-stack tenant SNAT and cleanup.
- The routing and FRR jobs exercise unicast BGP, VXLAN interoperability,
  workload ingress policy, prefix withdrawal and recovery. The GoBGP job uses
  authenticated native sessions and verifies periodic RIB repair. The FRR job
  installs the FRR-K8s chart from the pinned Go module and enables kube-proxy
  for its bootstrap. All other jobs use OVN alone for Services.
- The egress job uses three workers and isolated external endpoints. It checks
  the source address seen by the peer for Host and OVN SNAT, rule selection,
  untranslated traffic, drops, ECMP routes and individual gateway withdrawal.

## Deployment

Choose dedicated workers. The kernel must support the networking features
listed under Installation. Host egress in a VRF uses nftables `sdifname`
to identify the original ingress device in the forwarding hook. Enable
forwarding for each address family in use.
The agent requires `NS_GET_NSTYPE` to validate Pod network namespace descriptors
from the CNI plugin. Allow `hostNetwork`, `hostPath`, and the Linux capabilities
listed below. The datapath requires exclusive use of local OVS and `br-int` on
each worker.

Check the kubelet plugin directories, the CNI paths used by the CRI runtime, and
the order in which the runtime loads CNI configurations. See
[values.yaml](charts/fabric/values.yaml) for the defaults. Enable Dynamic
Resource Allocation (DRA) and use a DRA-capable scheduler. The admission service
and controller connect directly to the API server over `hostNetwork`.

### Chart configuration

Use a values file to customize the release. The
[override example](test/chart-values.yaml) exercises all four workloads in the
API server integration test. Replace its test addresses, registry, and node
labels before using it in a cluster.

- `controller` and `admission` configure their respective Deployments.
  `node` configures the agent and installer DaemonSet. `datapath` configures
  the OVS and OVN DaemonSet.
- `controlNodeSelector` and `workerNodeSelector` define the default node
  pools. A workload's `nodeSelector` replaces its pool selector. All Pods
  require Linux. Set `node.nodeSelector`, `node.tolerations`, `node.affinity`,
  `node.schedulerName`, and `node.topologySpreadConstraints` once for both
  worker DaemonSets. Control replicas always use hostname anti-affinity in
  addition to custom affinity rules.
- Each workload accepts Pod labels and annotations, DNS settings, priority and
  runtime classes, extra volumes, and rollout settings. `pdb.maxUnavailable`
  takes precedence over `pdb.minAvailable`. The worker DaemonSets support
  `OnDelete` and `RollingUpdate` with a configurable `maxUnavailable`.
- `image`, `imagePullPolicy`, and `imagePullSecrets` apply to all containers.
  Override the image and pull policy by container name under `containers`.
  Use `extraEnv`, `extraEnvFrom`, and `extraVolumeMounts` there to extend a
  container. OVS and OVN daemons also accept `extraArgs`.
- Every long-running container has startup, liveness, and readiness probes.
  By default, one failed readiness check marks the container unready and
  three consecutive liveness failures trigger a restart. Set shared timings
  under `probes`, the OVSDB interval under `probes.databasePeriodSeconds`,
  and individual fields under `containers.<name>.probes.<startup|liveness|readiness>`.
  The one-shot `prepare-datapath` and `init-switch` containers use exit status.
- `listenAddress` and `listenPort` control local HTTPS listeners independently
  of the advertised `address` and `port`. Use an unbracketed IPv6 address.
  Set `clientQPS` and `clientBurst` together to tune API access per component.
- `serviceAccounts.create`, `rbac.create`, and `deviceClass.create` let an
  operator manage these resources externally. Precreate the same identities
  and bindings shown by the default chart. The agent authenticates as
  `fabric-node` and requests tokens for the `fabric-controller` audience.

Preview your settings before installation.

```bash
helm lint charts/fabric --kube-version 1.37.0 -f site.yaml
helm template fabric charts/fabric -n fabric-system --kube-version 1.37.0 \
  -f site.yaml
```

### Container identities and resources

All containers set `privileged: false` and `allowPrivilegeEscalation: false`,
use a read-only root filesystem and the `RuntimeDefault` seccomp profile, and
drop all capabilities before adding the ones listed below. The image defaults to
UID and GID 65532. Set `resources.<container>.requests` and
`resources.<container>.limits` by container name. Helm requires positive CPU and
memory limits. Configure non-root UIDs and GIDs under `security`. The
agent and datapath share `security.datapathGID` for socket access.

| Container | Default UID | Capabilities |
| --- | ---: | --- |
| `controller`, `admission` | 65532 | `NET_BIND_SERVICE` for low ports |
| `ovsdb-ovs`, `ovsdb-nb`, `ovsdb-sb` | 65531 | None |
| `init-switch`, `ovn-northd` | 65531 | None |
| `ovn-controller` | 0 | `NET_ADMIN` |
| `datapath` | 65531 | `NET_BIND_SERVICE` for low ports |
| `prepare-datapath` | 0 | None |
| `ovs-vswitchd` | 0 | `NET_ADMIN`, `NET_RAW` |
| `agent` | 0 | `NET_ADMIN`, `NET_BIND_SERVICE` for low ports |
| `installer` | 0 | `NET_BIND_SERVICE` for low ports |

The chart adds `NET_BIND_SERVICE` only when a container listens on a port below
1024. This applies to the controller and admission listeners, GoBGP, and health
checks. A shared group grants access to the database and OpenFlow sockets.

- `prepare-datapath` queries the required OVS Generic Netlink families before
  setting group ownership and permissions on the runtime and database directories.
  Linux can load `openvswitch` on demand during this lookup. Built-in OVS also
  works. If a lookup fails, the kubelet retries this init container before
  starting the databases and `ovs-vswitchd`.
- `ovs-vswitchd` manages the kernel datapath and uses raw sockets.
- `ovn-controller` synchronizes EVPN neighbors on the local Linux bridges.
- The agent accesses kubelet plugin directories and node credentials. It uses
  `NET_ADMIN` to manage networking.
- The installer writes the plugin and configuration atomically to root-owned
  CNI directories on the host.

The `datapath` container in `fabric-datapath` atomically installs an empty
database from the image for each missing database and then serves health checks.
The kubelet starts three independent `ovsdb-server` sidecars in order for OVS,
NB, and SB. Each has its own resource budget and a libovsdb Echo probe. Once all
three databases are ready, the kubelet starts `ovs-vswitchd`. These daemons and
`ovn-controller` start with `umask 007` to keep their Unix sockets group-writable.

The `init-switch` container reads the Node UID written by the agent and
initializes `br-int` before `ovn-northd` and `ovn-controller` start. The
`ovn-controller` readiness probe checks its unixctl socket, all three databases,
and whether the sole chassis in SB belongs to this node.
Database files default to `/var/lib/kubeovn/db` and datapath sockets to
`/run/kubeovn/ovs`. Only root can access the agent socket at
`/run/kubeovn/cni.sock`.

The kubelet uses HTTP or HTTPS probes. On workers, `node.agentHealthPort`,
`node.installerHealthPort`, and `node.datapathHealthPort` default to 18082,
18083, and 18084 respectively, all on `127.0.0.1`. The agent uses CNI socket
PING for liveness and STATUS for readiness. The installer checks its own HTTP
listener for liveness and requires both the installation marker and a successful
STATUS for readiness. Datapath probes query daemons over unixctl JSON-RPC.
The agent updates host egress rules in the `inet kubeovn_egress` table
atomically through Netlink.

### Installation

Linux can provide these features built in or load modules on demand.
Only the OVS family check runs in `prepare-datapath`. The agent requests
devices and nftables rules as it reconciles each worker's configuration.

| Feature | Kernel support | First use |
| --- | --- | --- |
| OVS kernel datapath | `openvswitch` with conntrack and NAT support | Generic Netlink lookup in `prepare-datapath` |
| Pod interfaces | `veth` | CNI ADD |
| EVPN over VXLAN | `vxlan`, `bridge`, `dummy` | Tunnel and EVPN link creation |
| VRF routing | `vrf` | First selected network using a VRF |
| Linux VLAN interfaces | `8021q` | Creating a Linux VLAN device, such as the external peer in the topology test. Fabric configures VLAN trunks directly on OVS ports. |
| Host rules and SNAT | `nf_tables`, `nf_conntrack`, `nf_nat` and nftables support for inet NAT, zones, marks, FIB, route lookup and masquerading | Netfilter transactions for table cleanup, API access and host egress |

On nodes with restricted module autoloading, have the node provisioner
load the modules required by the selected features before starting Fabric.
For example, run `sudo modprobe openvswitch` on the node and add
`openvswitch` to `/etc/modules-load.d/openvswitch.conf` on systemd hosts
for subsequent boots. Install modules matching the running kernel. The
kernel version and distribution determine how nftables expressions are
packaged. The chart requires neither `CAP_SYS_MODULE` nor a host
`/lib/modules` mount.

```bash
kubectl create namespace fabric-system
kubectl label node control-a control-b kubeovn.io/runtime=control
kubectl label node node-a node-b kubeovn.io/runtime=worker
kubectl label node node-a kubeovn.io/lan=enabled
kubectl -n fabric-system create secret tls fabric-controller-tls \
  --cert=controller.crt --key=controller.key
kubectl -n fabric-system create secret tls fabric-admission-tls \
  --cert=admission.crt --key=admission.key
kubectl -n fabric-system create configmap fabric-control-ca --from-file=ca.crt=controller-ca.crt
```

Include each endpoint address in the subject alternative names (SANs) of its
certificate. The controller and admission service each default to two replicas
and require two control nodes. For a single control node, set both `replicas`
values to 1.

Create `site.yaml` using reachable addresses in place of the documentation
addresses below. For multiple replicas, use an external Layer 4 load balancer.
Forward controller traffic only to the leader that passes the HTTPS `/readyz`
check on the **RPC listen port**. The separate `healthPort` checks process
health. Forward admission traffic to every replica that passes the HTTPS
`/healthz` check. For a single replica, you can use the host IP directly.

```yaml
image: registry.example.net/network/fabric:v2alpha1
api:
  address: 192.0.2.240
  port: 6443
controller:
  address: 192.0.2.241
  port: 19444
  listenPort: 19444
  healthPort: 18081
admission:
  address: 192.0.2.242
  port: 20443
  listenPort: 20443
bgp:
  backend: gobgp
  peerPort: 179
  gobgp:
    listenPort: 179
    ribSyncSeconds: 60
vxlan:
  auxiliaryPortMin: 20000
  auxiliaryPortMax: 20999
clusterNetworkPolicy: false
```

Choose one BGP backend.

- `gobgp` runs GoBGP v4 inside the `fabric-node` agent process. Place TCP
  authentication Secrets in the Helm release namespace and list their names
  individually under `bgp.gobgp.authSecrets`. The node keeps a write-ahead log
  for forwarding state in its local state directory. After a restart, it uses
  received routes to rebuild or withdraw managed routes, forwarding database
  (FDB) entries, and neighbor entries. Set `bgp.gobgp.activeOnly` to initiate
  all connections locally.
- `frr-k8s` is the chart default. Deploy FRR-K8s and its CRDs separately before
  installation and set `bgp.frrNamespace`. The controller generates
  FRRConfiguration objects with node selectors and reads FRRNodeState and
  BGPSessionState. Configure the local FRR listen port in the FRR-K8s
  deployment. The supported v0.0.27 configuration allows up to 10 L2 VNIs per
  domain and a maximum peer port of 16384.

Install the runtime components and CRDs first. Before applying the
[network example](examples/network.yaml), adjust the BGP peers, ASNs, VTEP
interface, address ranges, VNIs, and MTU for your environment. The example
requires a peer that exchanges EVPN routes. Exactly one VTEP source address must
match on the specified interface.

Check underlay routing, MTU, and UDP reachability.
`FabricProfile.spec.vxlanPort` sets the VXLAN port on the wire. Keep this port
outside the node auxiliary port pool. Each peer can specify its own
`remotePort`.

```bash
helm upgrade --install fabric charts/fabric -n fabric-system -f site.yaml
kubectl apply -f examples/network.yaml
kubectl -n fabric-system get pods -o wide
kubectl get nodenetworkstates,resourceslices
kubectl -n fabric-system rollout status deployment/fabric-admission
kubectl -n fabric-system wait --timeout=5m --for=condition=Ready pod -l app.kubernetes.io/name=fabric-datapath
kubectl -n fabric-system wait --timeout=5m --for=condition=Ready pod -l app.kubernetes.io/name=fabric-node
helm upgrade fabric charts/fabric -n fabric-system -f site.yaml \
  --set admission.register=true --set-file admission.caPEM=admission-ca.crt
```

Run the final Helm upgrade to register the webhook once the API server can reach
the admission endpoint. Keep both admission flags on subsequent upgrades.
Complete bootstrap before creating regular workloads. The installer writes
`fabric-cni` and `10-fabric.conflist` once the node agent is ready. Both
DaemonSets default to the `OnDelete` update strategy.

## Networking, scheduling, and routing

### Network and subnet selection

The single `Main` network uses routing table 254. Each other network uses a
separate VRF. Nodes must match both the network and subnet `nodeSelector`.

Use the Pod annotations `kubeovn.io/network`, `kubeovn.io/subnet`, and
`kubeovn.io/ip` to request a network, subnet, and static IP. Selection falls
back to a NetworkBinding, then namespace annotations, then the default subnet of
the `Main` network. A NetworkBinding can select Pods by `podSelector` or
`workloadRef`. Requesting a static IP or MAC address requires `use` permission
on the target Subnet. For secondary L2 interfaces in `MACOnly` mode, specify the
allowed non-IP EtherTypes.

### IPv6 and dual-stack

Set one prefix per family in `Subnet.spec.cidrs`. Automatic requests allocate
one primary address per configured family. For a static pair, set the Pod
annotation `kubeovn.io/ip: "10.60.0.9,fd60::9"`. A single address requests
only its own family. Use `NetworkBinding.spec.attachments[].addressRequests`
to combine static and automatic addresses or request additional IPs.

For example, use these fields on the L3 application subnet in
[network.yaml](examples/network.yaml).

```yaml
spec:
  networkRef: cluster
  type: L3
  cidrs:
    - 10.40.0.0/16
    - fd40::/56
  nodePrefixLength:
    ipv4: 24
    ipv6: 64
  transportRef: primary
```

Set `transit.cidr: 172.30.10.0/24` and `transit.secondaryCIDR: fd30:10::/64`
on the corresponding Network transport. An IPv6-only setup uses the IPv6
prefix in `transit.cidr`, one IPv6 subnet CIDR and only `nodePrefixLength.ipv6`.
Each routed subnet needs a matching transit or native link prefix for each
family. Centralized native egress also needs those families in `nativeTransit`.

Select the outer VXLAN family independently with `source.family`. With an IPv6
VTEP, give each node a unique IPv4-format BGP `routerID` through the fabric
profile overrides. An IPv6 peer defaults to the selected IPv6 source or the
sole global unicast IPv6 address on the selected interface. Set
`peers[].sourceAddress` explicitly to choose another local address.
For dual-stack Services, configure both Kubernetes Service CIDRs and use
`ipFamilyPolicy: RequireDualStack`.

### L3 forwarding

The first two usable addresses in each L3 block go to the logical router and the
host internal port, respectively. In VXLAN mode the logical router selects the
transit VNI. EVPN Type 2 routes advertise MAC/IP bindings and Type 3 routes
advertise VTEP membership.

The [native routing example](examples/route.yaml) defines a separate `Main`
network. Choose either this example or `network.yaml` during installation.
Replace the sample node names, hostname labels, and L3 uplink addresses with
your own. `Route` mode uses dedicated routing links and BGP unicast prefixes.
Assign each tenant uplink to its VRF before deployment.

For native connectivity to remote `Route` subnets in a mixed network, set
`nativeInteropRef` on the VXLAN subnet to the same route profile. For dual-stack
operation, also set `secondaryLinkPool`. The same interface must have exactly
one usable next-hop address for the other family.

### L2 addressing and bridging

L2 subnets share an address pool across nodes. Addresses in `reserved` require
manual requests. Addresses in `excluded` are prohibited for all Pod requests.
The allocator removes gateway, host port, DHCP, and Service addresses from the
Pod pool.

To use an external gateway, set `gateway.mode: External` and supply the gateway
address. Supply `secondaryAddress` for a second gateway. An IPv6 gateway or
Pod route next hop can be a link-local address such as `fe80::1`. Omit the
zone suffix since the CNI selects the outgoing interface. Set
`hostAccess.secondaryRange` to reach the host in both families.

For L2 `Snooping`, set `multicast.querierMAC` to enable MLD queries on IPv6.
The querier derives a link-local address from that MAC. Set `querierAddress`
for IPv4 IGMP queries as well.

Bridging requires a dedicated physical interface without a global IP
address. The first eligible bridge node in lexicographic order by node name
becomes active.

### Pod routes and multiple interfaces

During CNI ADD, the plugin merges routes from PodRoutePolicy and
ClusterPodRoutePolicy. Policies can select by network, subnet, namespace,
workload, Pod, node, and interface. Use `Add` to add a route or a
higher-priority `Replace` to override an existing route for the same prefix.
Recreate the Pod network sandbox to apply policy changes.

```bash
kubectl create namespace research
kubectl annotate namespace research kubeovn.io/network=cluster
kubectl apply -f examples/workload.yaml
kubectl -n research run demo --image=busybox:1.37 \
  --labels=app=dual-homed --command -- sleep 3600
kubectl -n research get pod,resourceclaim,podattachment -o wide
kubectl -n research exec demo -- ip address
kubectl -n research exec demo -- ip route
kubectl get addressleases,macleases
```

The [dual-interface example](examples/workload.yaml) uses the `application`
subnet on `eth0` and requests the reserved address `10.60.0.8` and one automatic
address on `net1`. An additional route reaches `198.51.100.0/24` via
`10.60.0.13`. This next hop falls within the range excluded from Pod allocation.
Provide it on an external router connected to the `shared` broadcast domain.

## Services, policies, and egress

OVN load balancers derive their backends from managed Pods, attachments, and
EndpointSlices. The network and subnet `serviceScope` fields control visibility.
L2 subnets allocate per-node service router addresses from `serviceRange`. Add
`secondaryServiceRange` for dual-stack networking.

The primary interface reaches the cluster ServiceCIDR through the service
router. L3 clients on the default network reach `kubernetes.default` through the
trusted API endpoint for the same address family. Host egress policies must
allow traffic to that address and port.

The controller compiles Kubernetes NetworkPolicy objects into OVN ACLs. The
optional ClusterNetworkPolicy feature uses `policy.networking.k8s.io/v1beta1`.
Install that API before enabling `clusterNetworkPolicy`.

The [centralized egress example](examples/egress.yaml) uses Host SNAT. Configure
the node labels, interfaces, and uplink addresses, then set `egressRef` on the
target L3 subnet to `internet`. Each node selects the unique highest-priority
matching policy. The first matching rule wins. Rules can match the source node,
source and destination prefixes, protocol, ports, outgoing interface, and
selected route. SNAT sources include `Fixed`, `InterfaceAddress`,
`RoutePreferredSource`, and `Masquerade`. Rules can also specify `NoSNAT` or
`Drop`.

`Local` handles egress on the source node. `Centralized` uses selected gateways
and optionally supports ECMP. Gateways must match both network and subnet
selectors. Centralized egress in `Route` mode also requires `nativeTransit`. For
OVN gateway egress and `nativeTransit`, configure the provider bridge mapping
for the corresponding physnet in the local OVS instance in advance.

## Verification and limitations

- The commands above reproduce single-node OVN transaction tests, scheduling
  tests, and isolated network tests. Validate kubelet and CRI integration,
  physical switches, multi-node VRFs, BGP convergence, VXLAN forwarding,
  nftables NAT, and ECMP failover in your target cluster.
- OVN supplies native DHCP options. DRA allocates addresses and CNI configures
  them directly. Multicast support covers L2 `Flood` and `Snooping` and L3
  `LocalRelay`. External DHCP lease integration, cross-node L3 multicast, EVPN
  Type 5 boundaries, and GoBGP BFD are currently unsupported. Services spanning
  L2 and `Route` subnets across nodes require an additional proxy.
- After node retirement, the controller reclaims orphaned IP and MAC leases once
  it confirms that the original Node, Pod, and ResourceClaim UIDs are all gone.
  A `PrimaryIP` record with a missing Pod UID label and no corresponding address
  lease requires manual review.
- A node reports readiness for its entire configuration. Invalid settings can
  block new allocations on that node. Nodes use libovsdb to connect to the local
  OVS, NB, and SB databases. Each topology update commits in a single NB
  transaction and waits for the local chassis to confirm that it applied the
  configuration. The image build runs `ovsdb-tool create` to produce empty
  database templates from the matching schemas.
