# KubeOVN Fabric CNI

这是面向 Kubernetes 1.37 及以上版本的 Linux CNI 实现。API 组为 `kubeovn.io/v2alpha1`，插件声明 CNI 1.0.0 和 1.1.0。镜像内的两个 Go 程序分别承担容器运行时调用和集群常驻服务。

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

每台工作节点独立运行 OVSDB、OVN NB/SB、northd、ovs-vswitchd 和 ovn-controller。每套 SB 只注册当前 Node UID 对应的 Chassis。控制器使用 controller-runtime 选主、监听集群对象并通过 HTTPS 向节点返回配置。节点用绑定到 DaemonSet Pod 的令牌认证。宿主机上的 `fabric-cni` 在 ADD 和 CHECK 时打开目标网络命名空间及其中的 rtnetlink 套接字，经本地 Unix socket 一次传给 agent。agent 通过这两个描述符创建 veth、配置地址和路由。节点在磁盘记录准备、绑定和释放进度，支持重复调用和失败重试。

## 构建和验证

`draft/v2` 的后续变更按全新部署设计。API、配置、节点状态格式和组件间协议可以直接调整，CRD、Chart、镜像和宿主机 CNI 插件使用同一版本。

```bash
make build
make test
make lint
CNI_COMMAND=VERSION ./bin/fabric-cni
make image IMAGE=registry.example.net/network/fabric:v2alpha1
docker push registry.example.net/network/fabric:v2alpha1
```

构建使用 Go 1.27.5，镜像从 OVN 26.09.0 和它引用的 OVS 源码编译。将示例镜像名换成可访问的仓库。默认镜像名只作为 Helm 配置值。

升级 OVN 时，将对应源码中的 `ovs/vswitchd/vswitch.ovsschema`、`ovn-nb.ovsschema` 和 `ovn-sb.ovsschema` 复制到 `internal/db/`。在仓库根目录运行 `go generate ./internal/db`，由 go.mod 锁定的 libovsdb modelgen 重新生成 `ovs`、`nb` 和 `sb` 三个包。

镜像包含 `ovsdb-client`、`ovs-appctl`、`ovs-ofctl` 和三个数据库的调试工具。使用默认运行目录时，可在节点数据面容器中执行以下查询。

```bash
ovs-vsctl --no-wait --db=unix:/run/kubeovn/ovs/ovs.sock show
ovn-nbctl --db=unix:/run/kubeovn/ovs/nb.sock show
ovn-sbctl --db=unix:/run/kubeovn/ovs/sb.sock show
```

### 隔离测试

- `make test-api` 需要 Linux 用户和网络命名空间、etcd、kube-apiserver、kube-scheduler、kubectl、Helm、OpenSSL、curl、jq 和 iproute2。将 Kubernetes 1.37 的二进制放入 PATH。脚本在隔离网络内创建临时 API、RBAC、准入 webhook 与调度器。测试创建两台 Node 对象，调用控制器方法模拟 kubelet 的准备和释放。另启动实际控制器，验证 HTTPS、TokenReview、绑定到节点代理 Pod 的令牌和节点身份校验。临时 API Server 设置 `--allow-privileged=false`，对数据面和控制面工作负载执行服务端校验。测试环境关闭了 ServiceAccount 准入插件。
- `make test-nft` 在独立网络命名空间中验证双栈 nftables 事务、失败回滚、清理及 IPv4 SNAT 往返流量。需要支持 inet NAT、conntrack zone、FIB、路由下一跳及 veth 的 Linux 内核。
- `make test-ovn` 需要在 PATH 中提供镜像内的 OVS/OVN 工具，并设置 `OVS_SCHEMA_DIR` 和 `OVN_SCHEMA_DIR` 指向对应 schema 目录。测试使用真实守护进程和 dummy datapath 验证三库初始化、网桥和端口、北向事务回滚、双栈 DHCP 和资源回收。节点包的 `TestSandboxLinks` 使用内存端口实现，在隔离网络中验证 veth、双栈、多地址和路由。

## 部署

先选取专用工作节点。内核需要 OVS、VXLAN、bridge、VRF、conntrack、nftables NAT，开启相应地址族的转发。运行时需要能为 Pod 创建网络命名空间，集群需允许 Chart 使用 `hostNetwork`、`hostPath` 和下表列出的 Linux capabilities。工作节点上的本地 OVS 和 `br-int` 由这套数据面独占。确认 kubelet 插件目录、CRI 使用的 CNI 路径和配置优先级，默认见 [values.yaml](charts/fabric/values.yaml)。开启 DRA 并使用支持 DRA 的调度器。准入和控制器通过 hostNetwork 直接连接 API 地址。

### 运行用户和资源

所有容器都设置 `privileged: false`、`allowPrivilegeEscalation: false`、只读根文件系统和 `RuntimeDefault` seccomp。每个容器先丢弃全部 capabilities。镜像默认使用 UID/GID 65532。按容器名设置 `resources.<容器名>.requests` 和 `resources.<容器名>.limits`，Helm 要求 CPU 和内存上限均为正数。

| 容器 | UID | 附加能力及用途 |
| --- | ---: | --- |
| `controller`、`admission` | 65532 | 仅在本地监听端口低于 1024 时添加 `NET_BIND_SERVICE` |
| `ovsdb-ovs`、`ovsdb-nb`、`ovsdb-sb`、`init-switch`、`ovn-northd`、`ovn-controller` | 65531 | 无，通过共享组访问数据库和 OpenFlow 套接字 |
| `datapath` | 65531 | 安装空库并提供数据面健康检查，低端口时添加 `NET_BIND_SERVICE` |
| `prepare-datapath` | 0 | 无，初始化宿主机创建的运行目录和数据库目录的属组与权限后退出 |
| `ovs-vswitchd` | 0 | `NET_ADMIN`、`NET_RAW`，操作内核数据面和原始套接字 |
| `agent` | 0 | 访问 kubelet 插件目录和节点凭据，通过 `NET_ADMIN` 管理网络。GoBGP 或健康检查监听低端口时添加 `NET_BIND_SERVICE` |
| `installer` | 0 | 向宿主机 root 管理的 CNI 目录原子写入插件与配置，健康检查监听低端口时添加 `NET_BIND_SERVICE` |

`fabric-datapath` 的 `datapath` 容器从镜像中原子安装缺失的空库，随后提供健康检查。kubelet 依次启动 OVS、NB、SB 三个独立的 `ovsdb-server` sidecar，各自配置资源预算并通过 libovsdb Echo 检查。三库就绪后启动 `ovs-vswitchd`。这些守护进程启动时通过 `umask 007` 保留 Unix 套接字的组写权限。`init-switch` 读取 agent 写入的 Node UID 并初始化 `br-int`，随后启动 `ovn-northd` 和 `ovn-controller`。就绪探针检查 SB 中唯一的 Chassis 是否属于本节点。默认数据库文件位于 `/var/lib/kubeovn/db`，数据面套接字位于 `/run/kubeovn/ovs`，agent 的 `/run/kubeovn/cni.sock` 仅允许 root 访问。

kubelet 使用 HTTP(S) 探针。工作节点的 `node.agentHealthPort`、`node.installerHealthPort`、`node.datapathHealthPort` 分别默认为 18082、18083、18084，监听 `127.0.0.1`。节点探针通过 CNI Unix socket 检查 PING 和 STATUS。数据面探针通过 unixctl JSON-RPC 查询守护进程。主机出网规则通过 Netlink 原子更新 `inet kubeovn_egress` 表。

### 安装

```bash
kubectl create namespace fabric-system
kubectl label node control-a control-b kubeovn.io/runtime=control
kubectl label node node-a node-b kubeovn.io/runtime=worker
kubectl label node node-a kubeovn.io/lan=enabled
kubectl -n fabric-system create secret tls fabric-controller-tls --cert=controller.crt --key=controller.key
kubectl -n fabric-system create secret tls fabric-admission-tls --cert=admission.crt --key=admission.key
kubectl -n fabric-system create configmap fabric-control-ca --from-file=ca.crt=controller-ca.crt
```

为各入口证书配置对应地址的 SAN。控制和准入各默认两个副本，需要两台控制节点。单控制节点环境把两项 replicas 调成 1。准备如下 `site.yaml`，将文档网段地址替换为实际可达地址。多副本使用外部四层入口，控制器入口只转发到在 **RPC 监听端口** 上响应 HTTPS `/readyz` 的 leader。独立的 `healthPort` 用于进程健康检查。准入入口对所有 HTTPS `/healthz` 健康的副本转发。单副本可直接填主机 IP。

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

BGP 选择一个后端。

- `gobgp` 在 fabric-node 的 agent 进程中运行 GoBGP v4。TCP 认证 Secret 放在发布命名空间，将需要的名称逐条加入 `bgp.gobgp.authSecrets`。节点在本地状态目录记录转发表写前日志，重启后按收到的路由重建或撤销所管理的路由、FDB 和邻居项。主动连接模式设 `bgp.gobgp.activeOnly`。
- `frr-k8s` 为 Chart 默认值。先独立部署 FRR-K8s 及其 CRD，配置 `bgp.frrNamespace`。控制器生成按节点选择的 FRRConfiguration，并读取 FRRNodeState 与 BGPSessionState。FRR 的本地监听端口由独立部署配置。当前适配的 v0.0.27 配置每个域最多 10 个 L2 VNI，对端端口上限 16384。

先安装运行组件和 CRD。根据现场配置替换 [网络示例](examples/network.yaml) 中的 BGP 邻居、ASN、VTEP 接口、地址范围、VNI 和 MTU。示例需要能交换 EVPN 路由的对端。VTEP 源地址须在指定接口上唯一匹配。检查底层路由、MTU 和 UDP 端口可达性，`FabricProfile.spec.vxlanPort` 控制线上 VXLAN 端口，节点辅助端口池要避开它。每个 peer 可指定 `remotePort`。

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

确认准入地址对 API Server 可达后注册 webhook，注册后维持这两个 Helm 参数。先完成引导再创建普通工作负载。安装器在节点 agent 就绪后写入 `fabric-cni` 和 `10-fabric.conflist`。两个 DaemonSet 使用 `OnDelete` 更新策略。

## 网络、调度和路由

- 唯一的 Main 网络使用表 254，其他网络使用独立 VRF。网络与子网的 nodeSelector 取交集。每个 L3 块前两个可用地址分别分给 LR 和主机 internal port。VXLAN 模式的业务流量由逻辑路由器选择中转 VNI，EVPN Type 2 和 Type 3 负责 MAC/IP 与 VTEP 成员信息。
- [原生路由示例](examples/route.yaml) 是独立的 Main 网络配置，在安装时与 network.yaml 二选一。用实际节点名、主机名标签和三层上联地址替换样例值。Route 通过独立的路由链路和 BGP 单播前缀传输。租户三层上联需预先归属相应 VRF。混合网络中，VXLAN 子网设置 `nativeInteropRef` 为同一个 route profile 才允许与远端 Route 子网进行原生互通。双栈时设置 secondaryLinkPool，另一族须在同一接口有唯一可用下一跳地址。
- L2 使用共享地址池。reserved 只允许手动申请，excluded 禁止使用。网关、主机口、DHCP 和 Service 地址池从 Pod 地址中扣除。外部网关设 `gateway.mode: External` 并提供地址。桥接使用专用、无全局 IP 的物理接口。当前选择匹配条件且按节点名排序的首个桥接节点。
- Pod 注解 `kubeovn.io/network`、`kubeovn.io/subnet` 和 `kubeovn.io/ip` 可指定网络、子网和固定地址。未显式指定时依次查找 NetworkBinding、命名空间注解、Main 网络默认子网。NetworkBinding 支持 podSelector 或 workloadRef。静态地址和 MAC 请求的提交者需要对目标 Subnet 的 `use` 权限。MACOnly 用于次级 L2 接口，指定允许的非 IP EtherType。
- PodRoutePolicy 和 ClusterPodRoutePolicy 在 CNI ADD 时合并路由。按网络、子网、命名空间、工作负载、Pod、节点和接口筛选，支持 Add 和 Replace。对同一前缀以更高优先级的 Replace 覆盖已有路由。变更路由配置后重建 Pod 网络沙箱。

```bash
kubectl create namespace research
kubectl annotate namespace research kubeovn.io/network=cluster
kubectl apply -f examples/workload.yaml
kubectl -n research run demo --image=busybox:1.37 --labels=app=dual-homed --command -- sleep 3600
kubectl -n research get pod,resourceclaim,podattachment -o wide
kubectl -n research exec demo -- ip address
kubectl -n research exec demo -- ip route
kubectl get addressleases,macleases
```

[双网卡示例](examples/workload.yaml) 在 eth0 使用 application 子网，在 net1 请求保留地址 10.60.0.8 和一个自动地址。额外路由经 10.60.0.13 访问 198.51.100.0/24。该下一跳位于 Pod 禁用地址段，需由现场外部路由器提供并接入 shared 广播域。

## Service、策略和出口

OVN LB 从受管 Pod、附件和 EndpointSlice 计算后端。网络和子网的 serviceScope 控制范围。L2 使用 serviceRange 分配各节点服务路由器地址，双栈补充 secondaryServiceRange。主接口通过服务路由器访问集群 ServiceCIDR。默认网络的 L3 客户端访问 kubernetes.default 时使用可信的同族 API 地址和端口，Host 出口策略需允许该连接。标准 NetworkPolicy 编译为 OVN ACL。可选 ClusterNetworkPolicy 使用 `policy.networking.k8s.io/v1beta1`，安装对应 API 后开启 `clusterNetworkPolicy`。

[集中式出口示例](examples/egress.yaml) 选用 Host SNAT。配置节点标签、网卡和上联地址后，将目标 L3 子网的 `egressRef` 指向 internet。节点策略先选取唯一最高优先级，按规则顺序匹配源节点、源和目的网段、协议、端口、实际出接口和路由。支持 Fixed、InterfaceAddress、RoutePreferredSource、Masquerade、NoSNAT 和 Drop。Local 在本地处理，Centralized 使用被选中的网关，可开启 ECMP。网关也须被网络和子网选中。Route 的集中出口额外配置 nativeTransit。OVN 网关出口和 nativeTransit 需要提前在节点这套 OVS 中配置对应 physnet 的 provider bridge 映射。

## 当前验证边界

- 单节点 OVN 事务、调度和隔离网络测试可通过上述命令复现。真实 kubelet 与 CRI、物理交换机、多机 VRF、BGP 收敛、VXLAN 转发、nftables NAT 和 ECMP 故障切换仍需在目标集群联调。
- DHCP 当前提供 OVN 原生选项，地址由 DRA 分配并由 CNI 直接配置。外部 DHCP 租约适配、跨节点三层组播、EVPN Type 5 边界和 GoBGP BFD 尚未实现。组播覆盖 L2 Flood、Snooping 和 L3 LocalRelay。跨节点 L2 与 Route 的混合 Service 需要额外代理。
- 节点退役后，控制器检查原 Node、Pod 和 ResourceClaim 的 UID，三者均已消失才回收遗留的 IP 和 MAC 租约。缺少 Pod UID 标签且找不到关联地址租约的旧 PrimaryIP 记录会保留，需人工核对。
- 节点以完整配置确认就绪。无效配置会影响该节点上新的分配。节点通过 libovsdb 连接本地 OVS、OVN 北向库和南向库。拓扑变更在单个北向事务内提交，等待本机 chassis 确认配置生效。构建镜像时使用 `ovsdb-tool create` 生成与该版本 schema 对应的空库模板。
