package util

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	nadv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
)

// VpcNatGwNameDefaultPrefix is the default prefix appended to the name of the NAT gateways
const VpcNatGwNameDefaultPrefix = "vpc-nat-gw"

// NatGwConntrackSyncDefaultPort is the UDP port the NAT gateway replicas synchronize their
// conntrack entries over when spec.conntrackSync.port is unset. It matches the CRD default.
const NatGwConntrackSyncDefaultPort = 3780

// VpcNatGwNamePrefix is appended to the name of the StatefulSet and Pods for NAT gateways
var VpcNatGwNamePrefix = VpcNatGwNameDefaultPrefix

const (
	// StatefulSet controller appends "-<10-char-hash>" to controller-revision-hash label value.
	statefulSetRevisionHashSuffixLength = 11
	// To keep controller-revision-hash valid, statefulset name must not exceed 52 chars.
	NatGwStatefulSetNameMaxLength = validation.LabelValueMaxLength - statefulSetRevisionHashSuffixLength
)

// AllocatedIptablesEipIP returns the address recorded before the gateway
// install, even if spec.v4ip was edited before status was published.
func AllocatedIptablesEipIP(eip *kubeovnv1.IptablesEIP) string {
	if eip.Status.IP != "" {
		return eip.Status.IP
	}
	if slices.Contains(eip.Finalizers, KubeOVNControllerFinalizer) && eip.Spec.MacAddress != "" &&
		eip.Labels[SubnetNameLabel] == GetExternalNetwork(eip.Spec.ExternalSubnet) &&
		eip.Labels[VpcNatGatewayNameLabel] == eip.Spec.NatGwDp {
		return eip.Labels[EipV4IpLabel]
	}
	return ""
}

// NftableLbSvcOwnerKey returns the owning Service key (namespace/name) encoded in an nftable
// LB Service accounting record, or "" for an object that is not a valid record. It is the
// single decoder shared by the controller and the validating webhook.
func NftableLbSvcOwnerKey(labels map[string]string) string {
	ns := labels[NftableLbSvcNsLabel]
	name := labels[NftableLbSvcNameLabel]
	if ns == "" || name == "" {
		return ""
	}
	return ns + "/" + name
}

// NftableLbSvcOwnerID returns the owning Service incarnation (namespace/name/uid) encoded in
// the labels, or "" when the rule is not managed by the feature. Ownership decisions compare
// this instead of NftableLbSvcOwnerKey: a Service that is deleted and recreated under the same
// name is a different owner, and its predecessor's rules must not be treated as its own.
func NftableLbSvcOwnerID(labels map[string]string) string {
	key := NftableLbSvcOwnerKey(labels)
	if key == "" {
		return ""
	}
	return key + "/" + labels[NftableLbSvcUIDLabel]
}

// IsNftableLbSvcRecord identifies a share DNAT accounting record generated for a Service. Such
// records are written by the Service controller and never own a data-plane operation.
func IsNftableLbSvcRecord(labels map[string]string) bool {
	return labels[NftableLbSvcRecordLabel] == "true" && NftableLbSvcOwnerKey(labels) != ""
}

// GenNatGwName returns the full name of a NAT gateway StatefulSet/Deployment
func GenNatGwName(name string) string {
	return GenNatGwNameWithPrefix(VpcNatGwNamePrefix, name)
}

// GenNatGwNameWithPrefix returns the full name of a NAT gateway StatefulSet/Deployment
// with an explicit name prefix.
func GenNatGwNameWithPrefix(prefix, name string) string {
	if prefix == "" {
		prefix = VpcNatGwNameDefaultPrefix
	}
	return fmt.Sprintf("%s-%s", prefix, name)
}

// GenNatGwPodName returns the full name of the NAT gateway pod within a StatefulSet
func GenNatGwPodName(name string) string {
	return GenNatGwPodNameWithPrefix(VpcNatGwNamePrefix, name)
}

// GenNatGwPodNameWithPrefix returns the full name of the NAT gateway pod within a StatefulSet
// with an explicit name prefix.
func GenNatGwPodNameWithPrefix(prefix, name string) string {
	if prefix == "" {
		prefix = VpcNatGwNameDefaultPrefix
	}
	return fmt.Sprintf("%s-%s-0", prefix, name)
}

// ValidateNatGwStatefulSetNameLength validates generated NAT GW StatefulSet name length.
// This check is stricter than the plain 63-char label value limit because StatefulSet
// controller appends a hash suffix to `controller-revision-hash` label values.
func ValidateNatGwStatefulSetNameLength(prefix, gwName string) error {
	statefulSetName := GenNatGwNameWithPrefix(prefix, gwName)
	if len(statefulSetName) > NatGwStatefulSetNameMaxLength {
		return fmt.Errorf("generated NAT gateway statefulset name %q length %d exceeds max %d; choose a shorter NAT gateway name",
			statefulSetName, len(statefulSetName), NatGwStatefulSetNameMaxLength)
	}
	return nil
}

// GetNatGwExternalNetwork returns the external network attached to a NAT gateway
func GetNatGwExternalNetwork(externalNets []string) string {
	if len(externalNets) == 0 {
		return vpcExternalNet
	}
	return externalNets[0]
}

// GenNatGwLabels returns the labels to set on a NAT gateway
func GenNatGwLabels(gwName string) map[string]string {
	return map[string]string{
		"app":              GenNatGwName(gwName),
		VpcNatGatewayLabel: "true",
	}
}

// GenNatGwSelectors returns the selectors of a NAT gateway
func GenNatGwSelectors(selectors []string) map[string]string {
	s := make(map[string]string, len(selectors))
	for _, v := range selectors {
		parts := strings.Split(strings.TrimSpace(v), ":")
		if len(parts) != 2 {
			continue
		}
		s[strings.TrimSpace(parts[0])] = strings.TrimSpace(parts[1])
	}

	return s
}

// GenNatGwPodAnnotations generates Pod template annotations for a NAT gateway.
// userAnnotations contains user-defined annotations from gw.Spec.Annotations. System annotations
// are set on top of it, overwriting any conflicts. additionalNetworks is optional, used when
// users specify extra NADs in gw.Annotations. enableNonPrimaryCNI indicates whether Kube-OVN is
// running as a non-primary CNI; in that mode eth0 must stay on the cluster's primary CNI pod
// network (e.g. Calico) so the gateway pod can reach the Kubernetes control plane, so the
// v1.multus-cni.io/default-network override is skipped.
func GenNatGwPodAnnotations(userAnnotations map[string]string, gw *kubeovnv1.VpcNatGateway, externalNadNamespace, externalNadName, provider, additionalNetworks string, enableNonPrimaryCNI bool) (map[string]string, error) {
	p := provider
	if p == "" {
		p = OvnProvider
	}

	attachedNetworks := fmt.Sprintf("%s/%s", externalNadNamespace, externalNadName)
	if additionalNetworks != "" {
		attachedNetworks = additionalNetworks + ", " + attachedNetworks
	}

	// Create a new map to avoid modifying the input map (which may be from informer cache)
	result := make(map[string]string, len(userAnnotations)+5)
	maps.Copy(result, userAnnotations)

	// Set system annotations (overwrites any conflicting user annotations)
	result[nadv1.NetworkAttachmentAnnot] = attachedNetworks
	result[VpcNatGatewayAnnotation] = gw.Name
	result[fmt.Sprintf(LogicalSwitchAnnotationTemplate, p)] = gw.Spec.Subnet

	// An empty LAN IP requests dynamic allocation. HA gateways always allocate
	// one address per replica dynamically: a single-valued annotation in a shared Pod
	// template would make every replica request the very same address.
	//
	// TODO: support pinned addresses in HA mode. It needs a list field carrying one address
	// per replica, applied through the ip_pool annotation like VpcEgressGateway does, plus a
	// spare address once the rolling update strategy allows surge. Stability is not required
	// for correctness today, since the controller re-derives the OVN policy route next hops
	// and BFD sessions from the running Pods on every reconcile, but pinning would keep
	// failover purely BFD-driven instead of waiting for that reconcile.
	if !IsNatGwHAMode(gw) && gw.Spec.LanIP != "" {
		result[fmt.Sprintf(IPAddressAnnotationTemplate, p)] = gw.Spec.LanIP
	} else {
		delete(result, fmt.Sprintf(IPAddressAnnotationTemplate, p))
	}

	// Validate the custom provider string whenever it isn't the built-in ovn one, regardless of
	// the CNI mode, so that malformed providers are caught early rather than producing bogus
	// annotation keys for LogicalSwitch/IPAddress.
	if p != OvnProvider {
		// Subdivide the provider so we can infer the namespace/name of the NetworkAttachmentDefinition
		providerSplit := strings.Split(provider, ".")
		if len(providerSplit) != 3 || providerSplit[2] != OvnProvider {
			return nil, fmt.Errorf("name of the provider must have syntax 'name.namespace.ovn', got %s", provider)
		}

		// Override the default network of the pod only under primary CNI mode, so the default
		// VPC/Subnet of the cluster isn't accidentally injected. In non-primary CNI mode eth0
		// belongs to the cluster's primary CNI and overriding it with a tenant NAD would break
		// pod/control-plane connectivity (see issue #6632).
		if !enableNonPrimaryCNI {
			name, namespace := providerSplit[0], providerSplit[1]
			result[DefaultNetworkAnnotation] = fmt.Sprintf("%s/%s", namespace, name)
		}
	}

	return result, nil
}

// GenNatGwBgpSpeakerContainer crafts a BGP speaker container for a VPC gateway
func GenNatGwBgpSpeakerContainer(speakerParams kubeovnv1.VpcBgpSpeaker, speakerImage, gatewayName string) (*corev1.Container, error) {
	// We need a speaker image configured in the NAT GW ConfigMap
	if speakerImage == "" {
		return nil, fmt.Errorf("%s should have bgp speaker image field if bgp enabled", VpcNatConfig)
	}

	args := []string{
		"--nat-gw-mode", // Force speaker to run in NAT GW mode, we're not announcing Pod IPs or Services, only EIPs
	}

	if speakerParams.RouterID != "" { // Override default auto-selected RouterID
		args = append(args, "--router-id="+speakerParams.RouterID)
	}

	if speakerParams.Password != "" { // Password for TCP MD5 BGP
		args = append(args, "--auth-password="+speakerParams.Password)
	}

	if speakerParams.EnableGracefulRestart { // Enable graceful restart
		args = append(args, "--graceful-restart")
	}

	if speakerParams.HoldTime != (metav1.Duration{}) { // Hold time
		args = append(args, "--holdtime="+speakerParams.HoldTime.Duration.String())
	}

	if speakerParams.ASN == 0 { // The ASN we use to speak
		return nil, errors.New("ASN not set, but must be non-zero value")
	}

	if speakerParams.RemoteASN == 0 { // The ASN we speak to
		return nil, errors.New("remote ASN not set, but must be non-zero value")
	}

	args = append(args, fmt.Sprintf("--cluster-as=%d", speakerParams.ASN))
	args = append(args, fmt.Sprintf("--neighbor-as=%d", speakerParams.RemoteASN))

	if len(speakerParams.Neighbors) == 0 {
		return nil, errors.New("no BGP neighbors specified")
	}

	var neighIPv4 []string
	var neighIPv6 []string
	for _, neighbor := range speakerParams.Neighbors {
		switch CheckProtocol(neighbor) {
		case kubeovnv1.ProtocolIPv4:
			neighIPv4 = append(neighIPv4, neighbor)
		case kubeovnv1.ProtocolIPv6:
			neighIPv6 = append(neighIPv6, neighbor)
		default:
			return nil, fmt.Errorf("unsupported protocol for peer %s", neighbor)
		}
	}

	argNeighIPv4 := strings.Join(neighIPv4, ",")
	argNeighIPv6 := strings.Join(neighIPv6, ",")
	argNeighIPv4 = "--neighbor-address=" + argNeighIPv4
	argNeighIPv6 = "--neighbor-ipv6-address=" + argNeighIPv6

	if len(neighIPv4) > 0 {
		args = append(args, argNeighIPv4)
	}

	if len(neighIPv6) > 0 {
		args = append(args, argNeighIPv6)
	}

	// Extra args to start the speaker with, for example, logging levels...
	args = append(args, speakerParams.ExtraArgs...)

	bgpSpeakerContainer := &corev1.Container{
		Name:            "vpc-nat-gw-speaker",
		Image:           speakerImage,
		Command:         []string{"/kube-ovn/kube-ovn-speaker"},
		ImagePullPolicy: corev1.PullIfNotPresent,
		Env: []corev1.EnvVar{
			{
				Name:  EnvGatewayName,
				Value: gatewayName,
			},
			{
				Name: EnvPodIP,
				ValueFrom: &corev1.EnvVarSource{
					FieldRef: &corev1.ObjectFieldSelector{
						FieldPath: "status.podIP",
					},
				},
			},
			{
				Name: EnvPodIPs,
				ValueFrom: &corev1.EnvVarSource{
					FieldRef: &corev1.ObjectFieldSelector{
						FieldPath: "status.podIPs",
					},
				},
			},
		},
		Args: args,
	}

	return bgpSpeakerContainer, nil
}

// IsNatGwHAMode returns true if the NAT gateway should use HA mode (Deployment with replicas > 1).
func IsNatGwHAMode(gw *kubeovnv1.VpcNatGateway) bool {
	return gw.Spec.Replicas > 1
}

// IsNatGwActiveBackup returns true if a single replica of the HA NAT gateway carries the traffic
// while the other replicas stand by.
func IsNatGwActiveBackup(gw *kubeovnv1.VpcNatGateway) bool {
	return IsNatGwHAMode(gw) && gw.Spec.HAMode == kubeovnv1.VpcNatGatewayHAModeActiveBackup
}

// IsNatGwConntrackSyncEnabled returns true if the NAT gateway replicas must synchronize their
// conntrack entries. Synchronization only makes sense in HA mode, where several replicas NAT the
// traffic of the same VPC.
func IsNatGwConntrackSyncEnabled(gw *kubeovnv1.VpcNatGateway) bool {
	return IsNatGwHAMode(gw) && gw.Spec.ConntrackSync.Enabled
}

// GenNatGwConntrackSyncGroup derives a multicast group from a NAT gateway UID. The group is stable
// for a given gateway and spreads over 239.0.0.0/8, the administratively scoped block, so that two
// gateways sharing a subnet do not exchange their conntrack entries.
func GenNatGwConntrackSyncGroup(uid string) string {
	sum := sha256.Sum256([]byte(uid))
	// Keep the second octet out of the 239.255.0.0/16 local scope, which carries well-known
	// groups such as SSDP, and the last octet out of the reserved .0 and .255 addresses.
	return fmt.Sprintf("239.%d.%d.%d", sum[0]%255, sum[1], sum[2]%254+1)
}

// NatGwConntrackSyncGroup returns the multicast group the replicas of a NAT gateway synchronize
// their conntrack entries over, deriving one from the gateway UID when none is configured.
func NatGwConntrackSyncGroup(gw *kubeovnv1.VpcNatGateway) string {
	if group := gw.Spec.ConntrackSync.MulticastGroup; group != "" {
		return group
	}
	return GenNatGwConntrackSyncGroup(string(gw.UID))
}

// NatGwConntrackSyncPort returns the UDP port the replicas of a NAT gateway synchronize their
// conntrack entries over.
func NatGwConntrackSyncPort(gw *kubeovnv1.VpcNatGateway) int32 {
	if port := gw.Spec.ConntrackSync.Port; port != 0 {
		return port
	}
	return NatGwConntrackSyncDefaultPort
}

// GroupInternalCIDRsAndNextHops groups internal CIDRs and next hops by address family.
func GroupInternalCIDRsAndNextHops(internalCIDRs []string, nextHops map[string]string) (map[int][]string, map[int]map[string]string) {
	cidrsByAF := map[int][]string{4: {}, 6: {}}
	for _, cidr := range internalCIDRs {
		af := 4
		if CheckProtocol(cidr) == kubeovnv1.ProtocolIPv6 {
			af = 6
		}
		cidrsByAF[af] = append(cidrsByAF[af], cidr)
	}

	nextHopsByAF := map[int]map[string]string{4: {}, 6: {}}
	for node, ip := range nextHops {
		af := 4
		if CheckProtocol(ip) == kubeovnv1.ProtocolIPv6 {
			af = 6
		}
		nextHopsByAF[af][node] = ip
	}

	return cidrsByAF, nextHopsByAF
}

// GetImagePullSecrets returns a list of image pull secrets for a given secret name
func GetImagePullSecrets(secretName string) []corev1.LocalObjectReference {
	secretName = strings.TrimSpace(secretName)
	if secretName == "" {
		return nil
	}

	return []corev1.LocalObjectReference{
		{
			Name: secretName,
		},
	}
}
