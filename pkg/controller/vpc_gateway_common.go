package controller

import (
	"fmt"
	"maps"
	"slices"
	"strconv"

	"golang.org/x/exp/collection/set"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/intstr"
	appsv1listers "k8s.io/client-go/listers/apps/v1"
	"k8s.io/klog/v2"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	kubeovnv1lister "github.com/kubeovn/kube-ovn/pkg/client/listers/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnnb"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

var (
	// Default resource requirements for gateway containers
	gwSleepResourceCPU         = resource.MustParse("10m")
	gwSleepResourceMemory      = resource.MustParse("10Mi")
	gwBFDDResourceCPU          = resource.MustParse("200m")
	gwBFDDResourceMemory       = resource.MustParse("50Mi")
	gwConntrackdResourceCPU    = resource.MustParse("100m")
	gwConntrackdResourceMemory = resource.MustParse("100Mi")
	gwResourceEphemeralStorage = resource.MustParse("1Gi")
)

// natGwConntrackSyncInterface is the NAT gateway interface attached to the gateway subnet, the
// only network every replica of a gateway shares. Conntrack entries are synchronized over it.
const natGwConntrackSyncInterface = "eth0"

// genNatGwConntrackdContainer creates a conntrackd container for HA NAT gateways. The daemon
// multicasts the conntrack entries of its own Pod to the other replicas and writes the entries it
// receives straight into the kernel table, so that any replica can translate a flow NATed by
// another one.
//
// Only the IPv4 TCP, UDP and ICMP entries are synchronized, over an IPv4 channel: these are the
// flows the gateway translates.
//
// The container shares the Pod network namespace, and therefore the conntrack table, with the
// vpc-nat-gw container. It runs from the NAT gateway image, which is the one shipping
// conntrack-tools.
//
// Parameters:
//   - image: NAT gateway container image
//   - group: IPv4 multicast group used to synchronize entries
//   - port: UDP port used to synchronize entries
//
// Returns a container specification ready to be added to a pod template.
func genNatGwConntrackdContainer(image, group string, port int32) corev1.Container {
	return corev1.Container{
		Name:            "conntrackd",
		Image:           image,
		ImagePullPolicy: corev1.PullIfNotPresent,
		Command:         []string{"bash", "/kube-ovn/start-conntrackd.sh"},
		Env: []corev1.EnvVar{
			{
				// Addresses conntrackd picks the source of the multicast socket from. They are
				// the ones of the gateway subnet interface, never an EIP: EIPs move between
				// replicas. The script keeps the IPv4 one, which a dual-stack subnet does not
				// necessarily list first.
				Name: "POD_IPS",
				ValueFrom: &corev1.EnvVarSource{
					FieldRef: &corev1.ObjectFieldSelector{
						FieldPath: "status.podIPs",
					},
				},
			},
			{
				Name:  "CONNTRACK_SYNC_INTERFACE",
				Value: natGwConntrackSyncInterface,
			},
			{
				Name:  "CONNTRACK_SYNC_GROUP",
				Value: group,
			},
			{
				Name:  "CONNTRACK_SYNC_PORT",
				Value: strconv.Itoa(int(port)),
			},
		},
		ReadinessProbe: &corev1.Probe{
			Exec: &corev1.ExecAction{
				// conntrackd -s only answers once the daemon is running and its socket is up.
				Command: []string{"conntrackd", "-s"},
			},
			InitialDelaySeconds: 3,
			PeriodSeconds:       3,
			TimeoutSeconds:      10,
			FailureThreshold:    1,
		},
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    gwConntrackdResourceCPU,
				corev1.ResourceMemory: gwConntrackdResourceMemory,
			},
			Limits: corev1.ResourceList{
				corev1.ResourceCPU:              gwConntrackdResourceCPU,
				corev1.ResourceMemory:           gwConntrackdResourceMemory,
				corev1.ResourceEphemeralStorage: gwResourceEphemeralStorage,
			},
		},
		// conntrackd writes entries into the Pod conntrack table and tunes the netfilter sysctls
		// of the network namespace it shares with the gateway container.
		SecurityContext: &corev1.SecurityContext{
			Privileged:               new(true),
			AllowPrivilegeEscalation: new(true),
		},
	}
}

// genGatewayBFDDContainer creates a BFD daemon container for VPC gateways (both Egress and NAT).
// The container runs OpenBFDD to establish BFD sessions with the VPC's BFD port for health monitoring.
//
// Parameters:
//   - image: Container image to use
//   - bfdIP: IP address(es) of the BFD peer (VPC BFD port), comma-separated for dual-stack
//   - minTX: BFD minimum transmit interval in milliseconds
//   - minRX: BFD minimum receive interval in milliseconds
//   - multiplier: BFD detection multiplier
//
// Returns a container specification ready to be added to a pod template.
func genGatewayBFDDContainer(image, bfdIP string, minTX, minRX, multiplier int32) corev1.Container {
	return corev1.Container{
		Name:            "bfdd",
		Image:           image,
		ImagePullPolicy: corev1.PullIfNotPresent,
		Command:         []string{"bash", "/kube-ovn/start-bfdd.sh"},
		Env: []corev1.EnvVar{
			{
				Name: "POD_IPS",
				ValueFrom: &corev1.EnvVarSource{
					FieldRef: &corev1.ObjectFieldSelector{
						FieldPath: "status.podIPs",
					},
				},
			},
			{
				Name:  "BFD_PEER_IPS",
				Value: bfdIP,
			},
			{
				Name:  "BFD_MIN_TX",
				Value: strconv.Itoa(int(minTX)),
			},
			{
				Name:  "BFD_MIN_RX",
				Value: strconv.Itoa(int(minRX)),
			},
			{
				Name:  "BFD_MULTI",
				Value: strconv.Itoa(int(multiplier)),
			},
		},
		// Wait for the BFD process to be running and initialize the BFD configuration
		StartupProbe: &corev1.Probe{
			Exec: &corev1.ExecAction{
				Command: []string{"bash", "/kube-ovn/bfdd-prestart.sh"},
			},
			InitialDelaySeconds: 1,
			FailureThreshold:    1,
		},
		LivenessProbe: &corev1.Probe{
			Exec: &corev1.ExecAction{
				// Only check that bfdd answers: it creates its sessions passively when OVN probes it,
				// so having none is normal while OVN does not probe this replica.
				Command: []string{"bfdd-control", "status"},
			},
			InitialDelaySeconds: 1,
			PeriodSeconds:       5,
			TimeoutSeconds:      10,
		},
		ReadinessProbe: &corev1.Probe{
			Exec: &corev1.ExecAction{
				Command: []string{"bfdd-control", "status"},
			},
			InitialDelaySeconds: 3,
			PeriodSeconds:       3,
			TimeoutSeconds:      10,
			FailureThreshold:    1,
		},
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    gwBFDDResourceCPU,
				corev1.ResourceMemory: gwBFDDResourceMemory,
			},
			Limits: corev1.ResourceList{
				corev1.ResourceCPU:              gwBFDDResourceCPU,
				corev1.ResourceMemory:           gwBFDDResourceMemory,
				corev1.ResourceEphemeralStorage: gwResourceEphemeralStorage,
			},
		},
		SecurityContext: &corev1.SecurityContext{
			Privileged: new(false),
			RunAsUser:  new(int64(65534)),
			Capabilities: &corev1.Capabilities{
				Add:  []corev1.Capability{"NET_ADMIN", "NET_BIND_SERVICE", "NET_RAW"},
				Drop: []corev1.Capability{"ALL"},
			},
		},
		VolumeMounts: []corev1.VolumeMount{
			{
				Name:      "usr-local-sbin",
				MountPath: "/usr/local/sbin",
			},
		},
	}
}

// genGatewaySleepContainer creates a minimal sleep container for gateways.
// This container runs indefinitely and is used as the main container when the gateway
// only needs to run BFD or other sidecar containers.
func genGatewaySleepContainer(image string) corev1.Container {
	return corev1.Container{
		Name:            "gateway",
		Image:           image,
		ImagePullPolicy: corev1.PullIfNotPresent,
		Command:         []string{"sleep", "infinity"},
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    gwSleepResourceCPU,
				corev1.ResourceMemory: gwSleepResourceMemory,
			},
			Limits: corev1.ResourceList{
				corev1.ResourceCPU:              gwSleepResourceCPU,
				corev1.ResourceMemory:           gwSleepResourceMemory,
				corev1.ResourceEphemeralStorage: gwResourceEphemeralStorage,
			},
		},
		SecurityContext: &corev1.SecurityContext{
			Privileged: new(false),
			RunAsUser:  new(int64(65534)),
			Capabilities: &corev1.Capabilities{
				Add:  []corev1.Capability{"NET_ADMIN", "NET_RAW"},
				Drop: []corev1.Capability{"ALL"},
			},
		},
		VolumeMounts: []corev1.VolumeMount{
			{
				Name:      "usr-local-sbin",
				MountPath: "/usr/local/sbin",
			},
		},
	}
}

// genGatewayPodAntiAffinity creates pod anti-affinity rules for gateway instances.
func genGatewayPodAntiAffinity(labels map[string]string, mode string) *corev1.Affinity {
	term := corev1.PodAffinityTerm{
		LabelSelector: &metav1.LabelSelector{MatchLabels: labels},
		TopologyKey:   corev1.LabelHostname,
	}
	antiAffinity := &corev1.PodAntiAffinity{}
	if mode == kubeovnv1.PodAntiAffinityPreferred {
		antiAffinity.PreferredDuringSchedulingIgnoredDuringExecution = []corev1.WeightedPodAffinityTerm{{
			Weight:          100,
			PodAffinityTerm: term,
		}}
	} else {
		antiAffinity.RequiredDuringSchedulingIgnoredDuringExecution = []corev1.PodAffinityTerm{term}
	}
	return &corev1.Affinity{PodAntiAffinity: antiAffinity}
}

// genGatewayDeploymentStrategy creates the standard rolling update strategy for gateway deployments.
// MaxUnavailable=1 ensures only one instance is updated at a time.
// MaxSurge=0 ensures no extra instances are created during updates.
func genGatewayDeploymentStrategy() appsv1.DeploymentStrategy {
	maxUnavailable := intstr.FromInt(1)
	maxSurge := intstr.FromInt(0)
	return appsv1.DeploymentStrategy{
		Type: appsv1.RollingUpdateDeploymentStrategyType,
		RollingUpdate: &appsv1.RollingUpdateDeployment{
			MaxUnavailable: &maxUnavailable,
			MaxSurge:       &maxSurge,
		},
	}
}

// mergeGatewayAffinity merges multiple affinity configurations into one.
// Later affinities take precedence over earlier ones.
func mergeGatewayAffinity(affinities ...*corev1.Affinity) *corev1.Affinity {
	result := &corev1.Affinity{}
	for _, aff := range affinities {
		if aff == nil {
			continue
		}
		if aff.NodeAffinity != nil {
			result.NodeAffinity = aff.NodeAffinity
		}
		if aff.PodAffinity != nil {
			result.PodAffinity = aff.PodAffinity
		}
		if aff.PodAntiAffinity != nil {
			result.PodAntiAffinity = aff.PodAntiAffinity
		}
	}
	return result
}

// reconcileGatewayBFD reconciles OVN BFD entries for a gateway.
// It creates BFD sessions for new nexthops, identifies stale sessions for cleanup,
// and returns the mapping of nexthop IPs to BFD UUIDs.
//
// Parameters:
//   - ovnClient: OVN northbound client for BFD operations
//   - bfdIP: BFD port IP (empty string disables BFD)
//   - lrpName: Logical router port name for BFD sessions
//   - nextHops: Set of nexthop IPs
//   - minTX, minRX, multiplier: BFD timing parameters
//   - externalIDs: External IDs for tagging BFD sessions
//
// Returns:
//   - bfdIDs: Set of active BFD UUIDs
//   - bfdMap: Map of nexthop IP to BFD UUID
//   - staleBFDIDs: Set of stale BFD UUIDs to delete
func reconcileGatewayBFD(
	ovnClient gatewayBFDClient,
	bfdIP string,
	lrpName string,
	nextHops set.Set[string],
	minTX, minRX, multiplier int32,
	externalIDs map[string]string,
) (bfdIDs set.Set[string], bfdMap map[string]string, staleBFDIDs set.Set[string], err error) {
	bfdList, err := ovnClient.FindBFD(externalIDs)
	if err != nil {
		klog.Error(err)
		return nil, nil, nil, err
	}

	bfdIDs = set.Of[string]()
	staleBFDIDs = set.Of[string]()
	bfdDstIPs := nextHops.Clone()
	bfdMap = make(map[string]string, bfdDstIPs.Len())

	// Process existing BFD sessions
	for i := range bfdList {
		bfd := &bfdList[i]
		if bfdIP == "" || bfd.LogicalPort != lrpName || !bfdDstIPs.Contains(bfd.DstIP) {
			// Mark stale: either BFD disabled, wrong port, or nexthop no longer exists
			staleBFDIDs.Insert(bfd.UUID)
		}
		if bfdIP == "" || (bfd.LogicalPort == lrpName && bfdDstIPs.Contains(bfd.DstIP)) {
			// TODO: update min_rx, min_tx and multiplier if changed
			if bfdIP != "" {
				bfdIDs.Insert(bfd.UUID)
				bfdMap[bfd.DstIP] = bfd.UUID
			}
			bfdDstIPs.Delete(bfd.DstIP)
		}
	}

	// Create BFD sessions for new nexthops
	if bfdIP != "" {
		for _, dstIP := range slices.Collect(bfdDstIPs.All()) {
			// Note: minRX/minTX values are swapped intentionally - the BFD daemon in the pod
			// uses opposite values (what we TX, the daemon RX, and vice versa)
			bfd, err := ovnClient.CreateBFD(lrpName, dstIP, int(minTX), int(minRX), int(multiplier), externalIDs)
			if err != nil {
				klog.Error(err)
				return nil, nil, nil, err
			}
			klog.V(3).Infof("created BFD session for nexthop %s: UUID %s", dstIP, bfd.UUID)
			bfdIDs.Insert(bfd.UUID)
			bfdMap[bfd.DstIP] = bfd.UUID
		}
	}

	return bfdIDs, bfdMap, staleBFDIDs, nil
}

// cleanupStaleBFD deletes stale BFD sessions that are no longer needed.
func cleanupStaleBFD(ovnClient gatewayBFDClient, staleBFDIDs set.Set[string]) error {
	for _, bfdID := range slices.Collect(staleBFDIDs.All()) {
		if err := ovnClient.DeleteBFD(bfdID); err != nil {
			klog.Errorf("failed to delete bfd %s: %v", bfdID, err)
			return err
		}
		klog.V(3).Infof("deleted stale BFD session %s", bfdID)
	}
	return nil
}

// reconcileGatewayBFDWithCleanup reconciles OVN BFD sessions for a gateway and cleans up stale sessions.
// This is a convenience wrapper around reconcileGatewayBFD that also handles cleanup.
//
// Parameters:
//   - ovnClient: OVN northbound client for BFD operations
//   - bfdIP: BFD port IP (empty string disables BFD)
//   - lrpName: Logical router port name for BFD sessions
//   - nextHops: Set of nexthop IPs
//   - minTX, minRX, multiplier: BFD timing parameters
//   - externalIDs: External IDs for tagging BFD sessions (should include gateway-specific identifiers)
//
// Returns:
//   - bfdIDs: Set of active BFD UUIDs
//   - error: Any error encountered during reconciliation or cleanup
func reconcileGatewayBFDWithCleanup(
	ovnClient gatewayBFDClient,
	bfdIP string,
	lrpName string,
	nextHops set.Set[string],
	minTX, minRX, multiplier int32,
	externalIDs map[string]string,
) (set.Set[string], error) {
	// Reconcile OVN BFD entries
	bfdIDs, _, staleBFDIDs, err := reconcileGatewayBFD(
		ovnClient,
		bfdIP,
		lrpName,
		nextHops,
		minTX,
		minRX,
		multiplier,
		externalIDs,
	)
	if err != nil {
		return nil, err
	}

	// Cleanup stale BFD sessions
	if err = cleanupStaleBFD(ovnClient, staleBFDIDs); err != nil {
		return nil, err
	}

	return bfdIDs, nil
}

// getWorkloadNodes returns the list of nodes where the workload's pods are currently running.
func getWorkloadNodes(pods []*corev1.Pod, selector *metav1.LabelSelector) ([]string, error) {
	s, err := metav1.LabelSelectorAsSelector(selector)
	if err != nil {
		klog.Errorf("failed to create label selector: %v", err)
		return nil, err
	}

	nodes := make([]string, 0, len(pods))
	for _, pod := range pods {
		if pod.Spec.NodeName != "" && s.Matches(labels.Set(pod.Labels)) {
			nodes = append(nodes, pod.Spec.NodeName)
		}
	}
	return nodes, nil
}

// updateNatGwWorkloadStatus updates the workload information in the VPC NAT Gateway status.
// pods must be the freshly read gateway Pods, see Controller.listNatGwPods.
func updateNatGwWorkloadStatus(
	gw *kubeovnv1.VpcNatGateway,
	pods []*corev1.Pod,
	deployLister appsv1listers.DeploymentLister,
	stsLister appsv1listers.StatefulSetLister,
	natGwNamespace string,
) bool {
	workloadName := util.GenNatGwName(gw.Name)
	var workloadKind, workloadAPIVersion string
	var workloadNodes []string
	var ready bool
	var err error

	if util.IsNatGwHAMode(gw) {
		workloadKind = util.KindDeployment
		workloadAPIVersion = "apps/v1"
		var deploy *appsv1.Deployment
		if deployLister != nil {
			deploy, err = deployLister.Deployments(natGwNamespace).Get(workloadName)
		}
		if err == nil && deploy != nil {
			workloadNodes, err = getWorkloadNodes(pods, deploy.Spec.Selector)
			ready = util.DeploymentIsReady(deploy)
		}
	} else {
		workloadKind = util.KindStatefulSet
		workloadAPIVersion = "apps/v1"
		var sts *appsv1.StatefulSet
		if stsLister != nil {
			sts, err = stsLister.StatefulSets(natGwNamespace).Get(workloadName)
		}
		if err == nil && sts != nil {
			workloadNodes, err = getWorkloadNodes(pods, sts.Spec.Selector)
			ready = util.StatefulSetIsReady(sts)
		}
	}

	if err != nil {
		klog.Errorf("failed to get workload nodes for %s %s/%s: %v", workloadKind, natGwNamespace, workloadName, err)
	}

	var changed bool
	if gw.Status.Workload.Kind != workloadKind {
		gw.Status.Workload.Kind = workloadKind
		changed = true
	}
	if gw.Status.Workload.APIVersion != workloadAPIVersion {
		gw.Status.Workload.APIVersion = workloadAPIVersion
		changed = true
	}
	if gw.Status.Workload.Name != workloadName {
		gw.Status.Workload.Name = workloadName
		changed = true
	}
	slices.Sort(workloadNodes)
	if !slices.Equal(gw.Status.Workload.Nodes, workloadNodes) {
		gw.Status.Workload.Nodes = workloadNodes
		changed = true
	}
	if gw.Status.Ready != ready {
		gw.Status.Ready = ready
		changed = true
	}

	return changed
}

// resolveInternalCIDRs resolves internal CIDRs from subnet names and direct CIDRs.
func resolveInternalCIDRs(subnetLister kubeovnv1lister.SubnetLister, subnetNames, directCIDRs []string) []string {
	internalCIDRs := make([]string, 0, len(subnetNames)+len(directCIDRs))
	for _, subnetName := range subnetNames {
		subnet, err := subnetLister.Get(subnetName)
		if err != nil {
			klog.Warningf("failed to get subnet %s: %v", subnetName, err)
			continue
		}
		if subnet.Spec.CIDRBlock != "" {
			v4CIDR, v6CIDR := util.SplitStringIP(subnet.Spec.CIDRBlock)
			if v4CIDR != "" {
				internalCIDRs = append(internalCIDRs, v4CIDR)
			}
			if v6CIDR != "" {
				internalCIDRs = append(internalCIDRs, v6CIDR)
			}
		}
	}
	internalCIDRs = append(internalCIDRs, directCIDRs...)
	return internalCIDRs
}

// reconcileNatGatewayPolicies reconciles OVN logical router policies for NAT gateway routing.
// Uses policy-based routing with BFD sessions for automatic failover.
//
// Parameters:
//   - ovnClient: OVN northbound client for policy operations
//   - gwName: NAT gateway name (for logging)
//   - lrName: Logical router name
//   - af: Address family (4 for IPv4, 6 for IPv6)
//   - bfdEnabled: Whether BFD is enabled
//   - bfdIDs: Set of active BFD UUIDs
//   - internalCIDRs: List of internal CIDRs to route to the gateway
//   - nextHops: Map of node names to nexthop IPs
//   - externalIDs: External IDs for tagging policies
//
// Returns error if any OVN operation fails.
func reconcileNatGatewayPolicies(
	ovnClient gatewayPolicyClient,
	gwName string,
	lrName string,
	af int,
	bfdEnabled bool,
	bfdIDs set.Set[string],
	internalCIDRs []string,
	nextHops map[string]string,
	externalIDs map[string]string,
) error {
	if len(internalCIDRs) == 0 || len(nextHops) == 0 {
		// No internal CIDRs/nexthops configured, delete any existing policies
		if err := ovnClient.DeleteLogicalRouterPolicies(lrName, util.NatGatewayPolicyPriority, externalIDs); err != nil {
			klog.Errorf("failed to delete policies for NAT gateway %s: %v", gwName, err)
			return err
		}
		klog.V(3).Infof("deleted policies for NAT gateway %s", gwName)
		if err := ovnClient.DeleteLogicalRouterPolicies(lrName, util.NatGatewayDropPolicyPriority, externalIDs); err != nil {
			klog.Errorf("failed to delete drop policies for NAT gateway %s: %v", gwName, err)
			return err
		}
		klog.V(3).Infof("deleted drop policies for NAT gateway %s", gwName)
		return nil
	}

	// Get existing main policies
	policies, err := ovnClient.ListLogicalRouterPolicies(lrName, util.NatGatewayPolicyPriority, externalIDs, false)
	if err != nil {
		klog.Error(err)
		return err
	}

	// Build match expressions for each internal CIDR
	matches := set.Of[string]()
	for _, cidr := range internalCIDRs {
		matches.Insert(fmt.Sprintf("ip%d.src == %s", af, cidr))
	}

	bfdIPs := set.Collect(maps.Values(nextHops))
	bfdSessions := slices.Collect(bfdIDs.All())

	// Update existing policies or mark for deletion
	for _, policy := range policies {
		if matches.Contains(policy.Match) {
			// Policy exists, check if nexthops or BFD sessions need updating
			if !bfdIPs.Equal(set.Of(policy.Nexthops...)) || !bfdIDs.Equal(set.Of(policy.BFDSessions...)) {
				policy.Nexthops, policy.BFDSessions = slices.Collect(bfdIPs.All()), bfdSessions
				if err = ovnClient.UpdateLogicalRouterPolicy(policy, &policy.Nexthops, &policy.BFDSessions); err != nil {
					err = fmt.Errorf("failed to update bfd sessions of logical router policy %s: %w", policy.UUID, err)
					klog.Error(err)
					return err
				}
				klog.V(3).Infof("updated policy for NAT gateway %s: match %s, nexthops %v, bfdSessions %v", gwName, policy.Match, policy.Nexthops, policy.BFDSessions)
			}
			matches.Delete(policy.Match)
			continue
		}
		// Stale policy, delete it
		if err = ovnClient.DeleteLogicalRouterPolicyByUUID(lrName, policy.UUID); err != nil {
			err = fmt.Errorf("failed to delete ovn lr policy %q: %w", policy.Match, err)
			klog.Error(err)
			return err
		}
		klog.V(3).Infof("deleted policy for NAT gateway %s: match %s", gwName, policy.Match)
	}

	// Create missing policies
	for _, match := range slices.Collect(matches.All()) {
		if err = ovnClient.AddLogicalRouterPolicy(lrName, util.NatGatewayPolicyPriority, match,
			ovnnb.LogicalRouterPolicyActionReroute, slices.Collect(bfdIPs.All()), bfdSessions, externalIDs); err != nil {
			klog.Error(err)
			return err
		}
		klog.V(3).Infof("added policy for NAT gateway %s: match %s, nexthops %v, bfdSessions %v", gwName, match, slices.Collect(bfdIPs.All()), bfdSessions)
	}

	// Handle drop policies (only when BFD is enabled)
	if bfdEnabled {
		// drop traffic if no nexthop is available
		if policies, err = ovnClient.ListLogicalRouterPolicies(lrName, util.NatGatewayDropPolicyPriority, externalIDs, false); err != nil {
			klog.Error(err)
			return err
		}
		matches = set.Of[string]()
		for _, cidr := range internalCIDRs {
			matches.Insert(fmt.Sprintf("ip%d.src == %s", af, cidr))
		}
		for _, policy := range policies {
			if matches.Contains(policy.Match) {
				matches.Delete(policy.Match)
				continue
			}
			if err = ovnClient.DeleteLogicalRouterPolicyByUUID(lrName, policy.UUID); err != nil {
				err = fmt.Errorf("failed to delete ovn lr policy %q: %w", policy.Match, err)
				klog.Error(err)
				return err
			}
			klog.V(3).Infof("deleted drop policy for NAT gateway %s: match %s", gwName, policy.Match)
		}
		for _, match := range slices.Collect(matches.All()) {
			if err = ovnClient.AddLogicalRouterPolicy(lrName, util.NatGatewayDropPolicyPriority, match,
				ovnnb.LogicalRouterPolicyActionDrop, nil, nil, externalIDs); err != nil {
				klog.Error(err)
				return err
			}
			klog.V(3).Infof("added drop policy for NAT gateway %s: match %s", gwName, match)
		}
	} else if err = ovnClient.DeleteLogicalRouterPolicies(lrName, util.NatGatewayDropPolicyPriority, externalIDs); err != nil {
		klog.Error(err)
		return err
	} else {
		klog.V(3).Infof("deleted drop policies for NAT gateway %s (BFD disabled)", gwName)
	}

	return nil
}

// reconcileNatGatewayStandbyPolicies reconciles the policies routing the internal CIDRs to the
// standby replicas of an ActiveBackup gateway, with their BFD sessions. OVN only probes a BFD
// session whose destination is a next hop of a policy, so these policies are what keeps the
// standby replicas probed: a failover then elects a replica whose path is known to work, and
// does not wait for its session to come up. They never carry traffic, as they are below the drop
// policy with the same matches: they must only exist while the drop policy does.
// No policy is kept when standbyNextHops or internalCIDRs is empty.
func reconcileNatGatewayStandbyPolicies(
	ovnClient gatewayPolicyClient,
	gwName, lrName string,
	af int,
	bfdIDs set.Set[string],
	internalCIDRs []string,
	standbyNextHops map[string]string,
	externalIDs map[string]string,
) error {
	if len(internalCIDRs) == 0 || len(standbyNextHops) == 0 {
		if err := ovnClient.DeleteLogicalRouterPolicies(lrName, util.NatGatewayStandbyPolicyPriority, externalIDs); err != nil {
			klog.Errorf("failed to delete standby policies for NAT gateway %s: %v", gwName, err)
			return err
		}
		return nil
	}

	policies, err := ovnClient.ListLogicalRouterPolicies(lrName, util.NatGatewayStandbyPolicyPriority, externalIDs, false)
	if err != nil {
		klog.Error(err)
		return err
	}

	matches := set.Of[string]()
	for _, cidr := range internalCIDRs {
		matches.Insert(fmt.Sprintf("ip%d.src == %s", af, cidr))
	}
	nextHops := set.Collect(maps.Values(standbyNextHops))
	for _, policy := range policies {
		if !matches.Contains(policy.Match) {
			if err = ovnClient.DeleteLogicalRouterPolicyByUUID(lrName, policy.UUID); err != nil {
				err = fmt.Errorf("failed to delete ovn lr policy %q: %w", policy.Match, err)
				klog.Error(err)
				return err
			}
			klog.V(3).Infof("deleted standby policy for NAT gateway %s: match %s", gwName, policy.Match)
			continue
		}
		matches.Delete(policy.Match)
		if nextHops.Equal(set.Of(policy.Nexthops...)) && bfdIDs.Equal(set.Of(policy.BFDSessions...)) {
			continue
		}
		policy.Nexthops, policy.BFDSessions = slices.Collect(nextHops.All()), slices.Collect(bfdIDs.All())
		if err = ovnClient.UpdateLogicalRouterPolicy(policy, &policy.Nexthops, &policy.BFDSessions); err != nil {
			err = fmt.Errorf("failed to update standby logical router policy %s: %w", policy.UUID, err)
			klog.Error(err)
			return err
		}
		klog.V(3).Infof("updated standby policy for NAT gateway %s: match %s, nexthops %v", gwName, policy.Match, policy.Nexthops)
	}

	for match := range matches.All() {
		if err = ovnClient.AddLogicalRouterPolicy(lrName, util.NatGatewayStandbyPolicyPriority, match,
			ovnnb.LogicalRouterPolicyActionReroute, slices.Collect(nextHops.All()), slices.Collect(bfdIDs.All()), externalIDs); err != nil {
			klog.Error(err)
			return err
		}
		klog.V(3).Infof("added standby policy for NAT gateway %s: match %s, nexthops %v", gwName, match, slices.Collect(nextHops.All()))
	}
	return nil
}

// reconcileNatGatewayPolicies uses the same reconciliation algorithm for table
// providers and legacy clients; only the OVN access operations differ.
func (c *Controller) reconcileNatGatewayPolicies(
	gwName, lrName string, af int, bfdEnabled bool, bfdIDs set.Set[string],
	internalCIDRs []string, nextHops, externalIDs map[string]string,
) error {
	if c.OVNNbTables == nil {
		return fmt.Errorf("OVN NB table provider is nil for NAT gateway %q", gwName)
	}
	return reconcileNatGatewayPolicies(gatewayTableClient{c}, gwName, lrName, af, bfdEnabled, bfdIDs, internalCIDRs, nextHops, externalIDs)
}

// reconcileNatGatewayStandbyPolicies is the controller entry point of reconcileNatGatewayStandbyPolicies.
func (c *Controller) reconcileNatGatewayStandbyPolicies(
	gwName, lrName string, af int, bfdIDs set.Set[string],
	internalCIDRs []string, standbyNextHops, externalIDs map[string]string,
) error {
	if c.OVNNbTables == nil {
		return fmt.Errorf("OVN NB table provider is nil for NAT gateway %q", gwName)
	}
	return reconcileNatGatewayStandbyPolicies(gatewayTableClient{c}, gwName, lrName, af, bfdIDs, internalCIDRs, standbyNextHops, externalIDs)
}
