package ipam

import (
	"cmp"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync"

	"golang.org/x/exp/collection/set"
	"k8s.io/klog/v2"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/internal"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

type Subnet struct {
	Name         string
	SubnetUID    string
	Mutex        sync.RWMutex
	CIDR         string
	Protocol     string
	V4CIDR       *net.IPNet
	V4Free       *IPRangeList
	V4Reserved   *IPRangeList
	V4Available  *IPRangeList
	V4Using      *IPRangeList
	V4NicToIP    map[string]IP
	V4IPToPod    map[string]string
	V6CIDR       *net.IPNet
	V6Free       *IPRangeList
	V6Reserved   *IPRangeList
	V6Available  *IPRangeList
	V6Using      *IPRangeList
	V6NicToIP    map[string]IP
	V6IPToPod    map[string]string
	NicToMac     map[string]string
	NicToOwner   map[string]AllocationOwner
	MacToPod     map[string]string
	sharedMACs   map[string]struct{}
	PodToNicList map[string][]string
	V4Gw         string
	V6Gw         string
	GatewayMAC   string

	IPPools map[string]*IPPool
}

func NewSubnet(name, cidrStr string, excludeIps []string) (*Subnet, error) {
	var cidrs []*net.IPNet
	for cidrBlock := range strings.SplitSeq(cidrStr, ",") {
		_, cidr, err := net.ParseCIDR(cidrBlock)
		if err != nil {
			klog.Error(err)
			return nil, ErrInvalidCIDR
		}
		cidrs = append(cidrs, cidr)
	}

	// subnet.Spec.ExcludeIps contains both v4 and v6 addresses
	excludeIps = util.ExpandExcludeIPs(excludeIps, cidrStr)
	v4ExcludeIps, v6ExcludeIps := util.SplitIpsByProtocol(excludeIps)
	v4Reserved, err := NewIPRangeListFrom(v4ExcludeIps...)
	if err != nil {
		klog.Error(err)
		return nil, err
	}
	v6Reserved, err := NewIPRangeListFrom(v6ExcludeIps...)
	if err != nil {
		klog.Error(err)
		return nil, err
	}

	protocol := util.CheckProtocol(cidrStr)
	subnet := &Subnet{
		Name:         name,
		CIDR:         cidrStr,
		Protocol:     protocol,
		V4Free:       NewEmptyIPRangeList(),
		V6Free:       NewEmptyIPRangeList(),
		V4Reserved:   v4Reserved,
		V6Reserved:   v6Reserved,
		V4Using:      NewEmptyIPRangeList(),
		V6Using:      NewEmptyIPRangeList(),
		V4NicToIP:    map[string]IP{},
		V6NicToIP:    map[string]IP{},
		V4IPToPod:    map[string]string{},
		V6IPToPod:    map[string]string{},
		MacToPod:     map[string]string{},
		NicToMac:     map[string]string{},
		NicToOwner:   map[string]AllocationOwner{},
		PodToNicList: map[string][]string{},
		IPPools:      make(map[string]*IPPool, 0),
	}
	switch protocol {
	case kubeovnv1.ProtocolIPv4:
		firstIP, _ := util.FirstIP(cidrStr)
		lastIP, _ := util.LastIP(cidrStr)
		subnet.V4CIDR = cidrs[0]
		subnet.V4Free, _ = NewIPRangeListFrom(fmt.Sprintf("%s..%s", firstIP, lastIP))
	case kubeovnv1.ProtocolIPv6:
		firstIP, _ := util.FirstIP(cidrStr)
		lastIP, _ := util.LastIP(cidrStr)
		subnet.V6CIDR = cidrs[0]
		subnet.V6Free, _ = NewIPRangeListFrom(fmt.Sprintf("%s..%s", firstIP, lastIP))
	default:
		subnet.V4CIDR = cidrs[0]
		subnet.V6CIDR = cidrs[1]
		cidrBlocks := strings.Split(cidrStr, ",")
		v4FirstIP, _ := util.FirstIP(cidrBlocks[0])
		v4LastIP, _ := util.LastIP(cidrBlocks[0])
		v6FirstIP, _ := util.FirstIP(cidrBlocks[1])
		v6LastIP, _ := util.LastIP(cidrBlocks[1])
		subnet.V4Free, _ = NewIPRangeListFrom(fmt.Sprintf("%s..%s", v4FirstIP, v4LastIP))
		subnet.V6Free, _ = NewIPRangeListFrom(fmt.Sprintf("%s..%s", v6FirstIP, v6LastIP))
	}

	pool := &IPPool{
		V4IPs:      subnet.V4Free.Clone(),
		V6IPs:      subnet.V6Free.Clone(),
		V4Released: NewEmptyIPRangeList(),
		V6Released: NewEmptyIPRangeList(),
		V4Using:    NewEmptyIPRangeList(),
		V6Using:    NewEmptyIPRangeList(),
	}
	subnet.V4Free = subnet.V4Free.Separate(subnet.V4Reserved)
	subnet.V6Free = subnet.V6Free.Separate(subnet.V6Reserved)
	subnet.V4Available = subnet.V4Free.Clone()
	subnet.V6Available = subnet.V6Free.Clone()
	pool.V4Free = subnet.V4Free.Clone()
	pool.V6Free = subnet.V6Free.Clone()
	pool.V4Available = subnet.V4Available.Clone()
	pool.V6Available = subnet.V6Available.Clone()
	pool.V4Reserved = subnet.V4Reserved.Clone()
	pool.V6Reserved = subnet.V6Reserved.Clone()
	subnet.IPPools = map[string]*IPPool{"": pool}

	return subnet, nil
}

// NewMacOnlySubnet creates a subnet entry for an underlay subnet that has no CIDR
// (BYO-DHCP / external DHCP). Such a subnet only tracks MAC allocations - it has no
// IP ranges. Registering it in IPAM keeps MAC allocation idempotent per NIC and
// prevents the GC from treating the subnet's IP/LSP resources as orphaned.
func NewMacOnlySubnet(name string) *Subnet {
	return &Subnet{
		Name:         name,
		Protocol:     kubeovnv1.ProtocolMac,
		V4Free:       NewEmptyIPRangeList(),
		V6Free:       NewEmptyIPRangeList(),
		V4Reserved:   NewEmptyIPRangeList(),
		V6Reserved:   NewEmptyIPRangeList(),
		V4Available:  NewEmptyIPRangeList(),
		V6Available:  NewEmptyIPRangeList(),
		V4Using:      NewEmptyIPRangeList(),
		V6Using:      NewEmptyIPRangeList(),
		V4NicToIP:    map[string]IP{},
		V6NicToIP:    map[string]IP{},
		V4IPToPod:    map[string]string{},
		V6IPToPod:    map[string]string{},
		MacToPod:     map[string]string{},
		NicToMac:     map[string]string{},
		NicToOwner:   map[string]AllocationOwner{},
		PodToNicList: map[string][]string{},
		IPPools: map[string]*IPPool{"": {
			V4IPs:       NewEmptyIPRangeList(),
			V6IPs:       NewEmptyIPRangeList(),
			V4Free:      NewEmptyIPRangeList(),
			V6Free:      NewEmptyIPRangeList(),
			V4Available: NewEmptyIPRangeList(),
			V6Available: NewEmptyIPRangeList(),
			V4Reserved:  NewEmptyIPRangeList(),
			V6Reserved:  NewEmptyIPRangeList(),
			V4Released:  NewEmptyIPRangeList(),
			V6Released:  NewEmptyIPRangeList(),
			V4Using:     NewEmptyIPRangeList(),
			V6Using:     NewEmptyIPRangeList(),
		}},
	}
}

func (s *Subnet) GetRandomMac(podName, nicName string) string {
	if mac, ok := s.NicToMac[nicName]; ok {
		return mac
	}

	var exclusionMACs []string
	if s.GatewayMAC != "" {
		exclusionMACs = append(exclusionMACs, s.GatewayMAC)
	}

	for {
		mac := util.GenerateMacWithExclusion(exclusionMACs)
		if _, ok := s.MacToPod[mac]; !ok {
			s.MacToPod[mac] = podName
			s.NicToMac[nicName] = mac
			return mac
		}
	}
}

func (s *Subnet) GetStaticMac(podName, nicName, mac string, checkConflict bool) error {
	if mac == "" {
		return nil
	}
	owner, allocated := s.MacToPod[mac]
	if checkConflict {
		if allocated && owner != podName {
			klog.Errorf("mac %s has been allocated to pod %s", mac, owner)
			return ErrConflict
		}
		// Check if static MAC conflicts with gateway MAC
		if s.GatewayMAC != "" && mac == s.GatewayMAC {
			klog.Errorf("static MAC %s conflicts with gateway MAC", mac)
			return ErrConflict
		}
	} else if allocated && owner != podName {
		// Only unchecked allocations can share a MAC across owners.
		if s.sharedMACs == nil {
			s.sharedMACs = make(map[string]struct{})
		}
		s.sharedMACs[mac] = struct{}{}
	}
	s.MacToPod[mac] = podName
	s.NicToMac[nicName] = mac
	return nil
}

func (s *Subnet) deleteMACOwner(mac string) {
	delete(s.MacToPod, mac)
	delete(s.sharedMACs, mac)
}

func (s *Subnet) pushPodNic(podName, nicName string) {
	if s.V4NicToIP[nicName] != nil || s.V6NicToIP[nicName] != nil || s.NicToMac[nicName] != "" {
		s.PodToNicList[podName] = slices.Compact(append(s.PodToNicList[podName], nicName))
	}
}

func (s *Subnet) popPodNic(podName, nicName string) {
	s.PodToNicList[podName] = util.RemoveString(s.PodToNicList[podName], nicName)
	if len(s.PodToNicList[podName]) == 0 {
		delete(s.PodToNicList, podName)
	}
}

func (s *Subnet) GetRandomAddress(poolName, podName, nicName string, mac *string, skippedAddrs []string, checkConflict bool) (IP, IP, string, error) {
	return s.GetRandomAddressWithFamily(poolName, podName, nicName, mac, "", skippedAddrs, checkConflict)
}

func (s *Subnet) GetRandomAddressWithFamily(poolName, podName, nicName string, mac *string, ipFamily string, skippedAddrs []string, checkConflict bool) (IP, IP, string, error) {
	s.Mutex.Lock()
	defer s.Mutex.Unlock()

	if s.Protocol == kubeovnv1.ProtocolMac {
		v4, v6, macStr, err := s.getMacOnlyAddress(podName, nicName, mac, checkConflict)
		if err == nil {
			s.pushPodNic(podName, nicName)
		}
		return v4, v6, macStr, err
	}
	defer s.pushPodNic(podName, nicName)

	if ipFamily != "" && s.Protocol != kubeovnv1.ProtocolDual && ipFamily != s.Protocol {
		return nil, nil, "", ErrInvalidIPFamily
	}

	switch s.Protocol {
	case kubeovnv1.ProtocolDual:
		switch ipFamily {
		case kubeovnv1.ProtocolIPv4:
			return s.getV4RandomAddress(poolName, podName, nicName, mac, skippedAddrs, checkConflict)
		case kubeovnv1.ProtocolIPv6:
			return s.getV6RandomAddress(poolName, podName, nicName, mac, skippedAddrs, checkConflict)
		}
		return s.getDualRandomAddress(poolName, podName, nicName, mac, skippedAddrs, checkConflict)
	case kubeovnv1.ProtocolIPv4:
		return s.getV4RandomAddress(poolName, podName, nicName, mac, skippedAddrs, checkConflict)
	default:
		return s.getV6RandomAddress(poolName, podName, nicName, mac, skippedAddrs, checkConflict)
	}
}

// getMacOnlyAddress allocates only a MAC address (no IP) for a mac-only subnet.
// Allocation is idempotent per NIC: a NIC that already has a MAC keeps it. When a
// static MAC is requested it is validated for conflicts (unless checkConflict is
// false, e.g. for live-migration). Must be called with s.Mutex held.
func (s *Subnet) getMacOnlyAddress(podName, nicName string, mac *string, checkConflict bool) (IP, IP, string, error) {
	if mac == nil || *mac == "" {
		return nil, nil, s.GetRandomMac(podName, nicName), nil
	}
	if err := s.GetStaticMac(podName, nicName, *mac, checkConflict); err != nil {
		klog.Error(err)
		return nil, nil, "", err
	}
	return nil, nil, *mac, nil
}

func (s *Subnet) getDualRandomAddress(poolName, podName, nicName string, mac *string, skippedAddrs []string, checkConflict bool) (IP, IP, string, error) {
	// record whether the v4 half is already cached on this nic — if so,
	// getV4RandomAddress will fast-path it without mutating any state and
	// we must keep that IP intact if the v6 half later fails.
	existingV4 := s.V4NicToIP[nicName]

	v4IP, _, _, err := s.getV4RandomAddress(poolName, podName, nicName, mac, skippedAddrs, checkConflict)
	if err != nil {
		klog.Error(err)
		return nil, nil, "", err
	}
	_, v6IP, macStr, err := s.getV6RandomAddress(poolName, podName, nicName, mac, skippedAddrs, checkConflict)
	if err != nil {
		// only roll back the v4 half if this call actually allocated it.
		// a fast-path return means the v4 counters were never mutated and
		// tearing them down would silently revoke the pod's working IPv4.
		if existingV4 == nil || !existingV4.Equal(v4IP) {
			s.releaseV4Addr(podName, nicName)
			s.popPodNic(podName, nicName)
		}
		klog.Error(err)
		return nil, nil, "", err
	}

	// allocated IPv4 address may be released in getV6RandomAddress()
	if !s.V4NicToIP[nicName].Equal(v4IP) {
		v4IP, _, _, _ = s.getV4RandomAddress(poolName, podName, nicName, mac, skippedAddrs, checkConflict)
	}

	return v4IP, v6IP, macStr, nil
}

func (s *Subnet) getV4RandomAddress(ippoolName, podName, nicName string, mac *string, skippedAddrs []string, checkConflict bool) (IP, IP, string, error) {
	// After 'macAdd' introduced to support only static mac address, pod restart will run into error mac AddressConflict
	// controller will re-enqueue the new pod then wait for old pod deleted and address released.
	// here will return only if both ip and mac exist, otherwise only ip without mac returned will trigger CreatePort error.
	if s.V4NicToIP[nicName] != nil && (s.NicToMac[nicName] != "" || (mac != nil && *mac == "")) {
		if !slices.Contains(skippedAddrs, s.V4NicToIP[nicName].String()) {
			return s.V4NicToIP[nicName], nil, s.NicToMac[nicName], nil
		}
		// only the skipped IPv4 half may be released; the IPv6 half (if any) on
		// the same nic must stay untouched, as in the mac-conflict path below.
		s.releaseV4Addr(podName, nicName)
	}

	pool := s.IPPools[ippoolName]
	if pool == nil || pool.allocationsBlocked {
		klog.Errorf("ip pool %s in subnet %s is unavailable", ippoolName, s.Name)
		return nil, nil, "", ErrNoAvailable
	}

	pool.V4Free = pool.V4Free.Separate(pool.V4Reserved)
	if pool.V4Free.Len() == 0 {
		pool.V4Free = pool.V4Released.Separate(pool.V4Reserved)
		pool.V4Released = NewEmptyIPRangeList()
		if pool.V4Free.Len() == 0 {
			klog.Errorf("no free v4 ip in ip pool %s", ippoolName)
			return nil, nil, "", ErrNoAvailable
		}
	}

	skipped := make([]IP, 0, len(skippedAddrs))
	for _, s := range skippedAddrs {
		if ip, _ := NewIP(s); ip != nil {
			skipped = append(skipped, ip)
		}
	}
	ip := pool.V4Free.Allocate(skipped)
	if ip == nil {
		klog.Errorf("no free v4 ip in ip pool %s", ippoolName)
		return nil, nil, "", ErrConflict
	}

	pool.V4Available.Remove(ip)
	pool.V4Using.Add(ip)
	s.V4Free.Remove(ip)
	s.V4Available.Remove(ip)
	s.V4Using.Add(ip)

	s.V4NicToIP[nicName] = ip
	s.V4IPToPod[ip.String()] = podName
	s.pushPodNic(podName, nicName)
	if mac == nil {
		return ip, nil, s.GetRandomMac(podName, nicName), nil
	}
	if err := s.GetStaticMac(podName, nicName, *mac, checkConflict); err != nil {
		// the IPv4 counters were already mutated above, release just the v4
		// half so retries do not leak IPs out of the pool. The IPv6 half
		// (if any) on the same nic must stay untouched.
		s.releaseV4Addr(podName, nicName)
		s.popPodNic(podName, nicName)
		klog.Error(err)
		return nil, nil, "", err
	}
	return ip, nil, *mac, nil
}

func (s *Subnet) getV6RandomAddress(ippoolName, podName, nicName string, mac *string, skippedAddrs []string, checkConflict bool) (IP, IP, string, error) {
	// After 'macAdd' introduced to support only static mac address, pod restart will run into error mac AddressConflict
	// controller will re-enqueue the new pod then wait for old pod deleted and address released.
	// here will return only if both ip and mac exist, otherwise only ip without mac returned will trigger CreatePort error.
	if s.V6NicToIP[nicName] != nil && (s.NicToMac[nicName] != "" || (mac != nil && *mac == "")) {
		if !slices.Contains(skippedAddrs, s.V6NicToIP[nicName].String()) {
			return nil, s.V6NicToIP[nicName], s.NicToMac[nicName], nil
		}
		// only the skipped IPv6 half may be released; the IPv4 half (if any) on
		// the same nic must stay untouched, as in the mac-conflict path below.
		s.releaseV6Addr(podName, nicName)
	}

	pool := s.IPPools[ippoolName]
	if pool == nil || pool.allocationsBlocked {
		klog.Errorf("ip pool %s in subnet %s is unavailable", ippoolName, s.Name)
		return nil, nil, "", ErrNoAvailable
	}

	pool.V6Free = pool.V6Free.Separate(pool.V6Reserved)
	if pool.V6Free.Len() == 0 {
		pool.V6Free = pool.V6Released.Separate(pool.V6Reserved)
		pool.V6Released = NewEmptyIPRangeList()
		if pool.V6Free.Len() == 0 {
			klog.Errorf("no free v6 ip in ip pool %s", ippoolName)
			return nil, nil, "", ErrNoAvailable
		}
	}

	skipped := make([]IP, 0, len(skippedAddrs))
	for _, s := range skippedAddrs {
		if ip, _ := NewIP(s); ip != nil {
			skipped = append(skipped, ip)
		}
	}
	ip := pool.V6Free.Allocate(skipped)
	if ip == nil {
		klog.Errorf("no free v6 ip in ip pool %s", ippoolName)
		return nil, nil, "", ErrConflict
	}

	pool.V6Available.Remove(ip)
	pool.V6Using.Add(ip)
	s.V6Free.Remove(ip)
	s.V6Available.Remove(ip)
	s.V6Using.Add(ip)

	s.V6NicToIP[nicName] = ip
	s.V6IPToPod[ip.String()] = podName
	s.pushPodNic(podName, nicName)
	if mac == nil {
		return nil, ip, s.GetRandomMac(podName, nicName), nil
	}
	if err := s.GetStaticMac(podName, nicName, *mac, checkConflict); err != nil {
		// the IPv6 counters were already mutated above, release just the v6
		// half so retries do not leak IPs out of the pool. The IPv4 half
		// (if any) on the same nic must stay untouched.
		s.releaseV6Addr(podName, nicName)
		s.popPodNic(podName, nicName)
		klog.Error(err)
		return nil, nil, "", err
	}
	return nil, ip, *mac, nil
}

func (s *Subnet) GetStaticAddress(podName, nicName string, ip IP, mac *string, force, checkConflict bool) (IP, string, error) {
	s.Mutex.Lock()
	defer s.Mutex.Unlock()

	family, err := s.staticAddressFamilyForIP(ip, checkConflict)
	if err != nil {
		return nil, "", err
	}
	if family.allocationsBlocked && (family.nicToIP[nicName] == nil || !family.nicToIP[nicName].Equal(ip)) {
		return nil, "", ErrNoAvailable
	}
	releaseCurrentStaticAddress(family, podName, nicName, ip)
	defer s.pushPodNic(podName, nicName)

	var macStr string
	if mac == nil {
		if m, ok := s.NicToMac[nicName]; ok {
			macStr = m
		} else {
			macStr = s.GetRandomMac(podName, nicName)
		}
	} else {
		if err := s.GetStaticMac(podName, nicName, *mac, checkConflict); err != nil {
			klog.Error(err)
			return nil, "", err
		}
		macStr = *mac
	}

	allocated, err := allocateStaticAddress(family, podName, nicName, ip, force, checkConflict)
	if err != nil {
		return nil, "", err
	}
	if allocated {
		markStaticAddressAllocated(family, ip)
	}
	return ip, macStr, nil
}

func (s *Subnet) staticAddressFamilyForIP(ip IP, checkConflict bool) (staticAddressFamily, error) {
	v4 := ip.To4() != nil
	cidr := s.V6CIDR
	gateway := s.V6Gw
	if v4 {
		cidr = s.V4CIDR
		gateway = s.V4Gw
	}
	if cidr == nil || !cidr.Contains(net.IP(ip)) {
		klog.Errorf("ip %s is out of range", ip)
		return staticAddressFamily{}, ErrOutOfRange
	}

	for _, pool := range s.IPPools {
		inPool := pool.V6IPs.Contains(ip)
		if v4 {
			inPool = pool.V4IPs.Contains(ip)
		}
		if !inPool {
			continue
		}
		if checkConflict && net.IP(ip).Equal(net.ParseIP(gateway)) {
			klog.Errorf("ip %s conflicts with subnet gateway", ip)
			return staticAddressFamily{}, ErrConflict
		}
		if v4 {
			return s.v4StaticAddressFamily(pool), nil
		}
		return s.v6StaticAddressFamily(pool), nil
	}

	klog.Errorf("ip %s is out of range", ip)
	return staticAddressFamily{}, ErrOutOfRange
}

type staticAddressFamily struct {
	allocationsBlocked bool
	nicToIP            map[string]IP
	ipToPod            map[string]string
	subnetFree         *IPRangeList
	subnetAvailable    *IPRangeList
	subnetUsing        *IPRangeList
	poolFree           *IPRangeList
	poolAvailable      *IPRangeList
	poolReserved       *IPRangeList
	poolReleased       *IPRangeList
	poolUsing          *IPRangeList
	release            func(string, string)
}

func (s *Subnet) v4StaticAddressFamily(pool *IPPool) staticAddressFamily {
	return staticAddressFamily{
		allocationsBlocked: pool.allocationsBlocked,
		nicToIP:            s.V4NicToIP, ipToPod: s.V4IPToPod,
		subnetFree: s.V4Free, subnetAvailable: s.V4Available, subnetUsing: s.V4Using,
		poolFree: pool.V4Free, poolAvailable: pool.V4Available, poolReserved: pool.V4Reserved,
		poolReleased: pool.V4Released, poolUsing: pool.V4Using, release: s.releaseV4Addr,
	}
}

func (s *Subnet) v6StaticAddressFamily(pool *IPPool) staticAddressFamily {
	return staticAddressFamily{
		allocationsBlocked: pool.allocationsBlocked,
		nicToIP:            s.V6NicToIP, ipToPod: s.V6IPToPod,
		subnetFree: s.V6Free, subnetAvailable: s.V6Available, subnetUsing: s.V6Using,
		poolFree: pool.V6Free, poolAvailable: pool.V6Available, poolReserved: pool.V6Reserved,
		poolReleased: pool.V6Released, poolUsing: pool.V6Using, release: s.releaseV6Addr,
	}
}

func releaseCurrentStaticAddress(family staticAddressFamily, podName, nicName string, ip IP) {
	if current := family.nicToIP[nicName]; current != nil && !current.Equal(ip) {
		family.release(podName, nicName)
	}
}

func allocateStaticAddress(family staticAddressFamily, podName, nicName string, ip IP, force, checkConflict bool) (bool, error) {
	if existPod, ok := family.ipToPod[ip.String()]; ok {
		pods := strings.Split(existPod, ",")
		if !slices.Contains(pods, podName) {
			if !checkConflict {
				family.nicToIP[nicName] = ip
				family.ipToPod[ip.String()] = fmt.Sprintf("%s,%s", existPod, podName)
				return false, nil
			}
			klog.Errorf("ip %s has been allocated to %v", ip, pods)
			return false, ErrConflict
		}
		if !force {
			return false, nil
		}
	}

	switch {
	case family.poolReserved.Contains(ip):
	case family.poolFree.Remove(ip):
		family.subnetFree.Remove(ip)
	case family.poolReleased.Remove(ip):
	default:
		klog.Errorf("no available ip")
		return false, ErrNoAvailable
	}
	family.nicToIP[nicName] = ip
	family.ipToPod[ip.String()] = podName
	return true, nil
}

func markStaticAddressAllocated(family staticAddressFamily, ip IP) {
	family.subnetAvailable.Remove(ip)
	family.subnetUsing.Add(ip)
	family.poolAvailable.Remove(ip)
	family.poolUsing.Add(ip)
}

// releaseV4Addr drops a pod's IPv4 lease from this subnet without touching
// the IPv6 half. The MAC mapping is only cleared when the nic no longer
// holds an IPv6 lease, so dual-stack rollback paths can undo just the IPv4
// half they allocated.
func (s *Subnet) releaseV4Addr(podName, nicName string) {
	ip, ok := s.V4NicToIP[nicName]
	if !ok {
		return
	}
	oldPods := strings.Split(s.V4IPToPod[ip.String()], ",")
	if len(oldPods) > 1 {
		newPods := util.RemoveString(oldPods, podName)
		s.V4IPToPod[ip.String()] = strings.Join(newPods, ",")
		return
	}
	delete(s.V4NicToIP, nicName)
	delete(s.V4IPToPod, ip.String())
	var mac string
	if m, hasMac := s.NicToMac[nicName]; hasMac {
		mac = m
		if _, hasV6 := s.V6NicToIP[nicName]; !hasV6 {
			delete(s.NicToMac, nicName)
			s.deleteMACOwner(mac)
		}
	}
	var changed bool
	// When CIDR changed, do not relocate ip to CIDR list
	if !s.V4CIDR.Contains(net.IP(ip)) {
		klog.Infof("release v4 %s mac %s from subnet %s for %s, ignore ip", ip, mac, s.Name, podName)
		changed = true
	}
	if s.V4Reserved.Contains(ip) {
		klog.Infof("release v4 %s mac %s from subnet %s for %s, ip is in reserved list", ip, mac, s.Name, podName)
		changed = true
	}
	s.V4Using.Remove(ip)
	if !changed {
		s.V4Available.Add(ip)
	}
	for _, pool := range s.IPPools {
		if pool.V4Using.Remove(ip) {
			if !changed {
				pool.V4Available.Add(ip)
				if pool.V4Released.Add(ip) {
					klog.Infof("release v4 %s mac %s from subnet %s for %s, add ip to released list", ip, mac, s.Name, podName)
				}
			}
			break
		}
	}
}

// releaseV6Addr is the IPv6 counterpart of releaseV4Addr.
func (s *Subnet) releaseV6Addr(podName, nicName string) {
	ip, ok := s.V6NicToIP[nicName]
	if !ok {
		return
	}
	oldPods := strings.Split(s.V6IPToPod[ip.String()], ",")
	if len(oldPods) > 1 {
		newPods := util.RemoveString(oldPods, podName)
		s.V6IPToPod[ip.String()] = strings.Join(newPods, ",")
		return
	}
	delete(s.V6NicToIP, nicName)
	delete(s.V6IPToPod, ip.String())
	var mac string
	if m, hasMac := s.NicToMac[nicName]; hasMac {
		mac = m
		if _, hasV4 := s.V4NicToIP[nicName]; !hasV4 {
			delete(s.NicToMac, nicName)
			s.deleteMACOwner(mac)
		}
	}
	var changed bool
	if !s.V6CIDR.Contains(net.IP(ip)) {
		klog.Infof("release v6 %s mac %s from subnet %s for %s, ignore ip", ip, mac, s.Name, podName)
		changed = true
	}
	if s.V6Reserved.Contains(ip) {
		klog.Infof("release v6 %s mac %s from subnet %s for %s, ip is in reserved list", ip, mac, s.Name, podName)
		changed = true
	}
	s.V6Using.Remove(ip)
	if !changed {
		s.V6Available.Add(ip)
	}
	for _, pool := range s.IPPools {
		if pool.V6Using.Remove(ip) {
			if !changed {
				pool.V6Available.Add(ip)
				if pool.V6Released.Add(ip) {
					klog.Infof("release v6 %s mac %s from subnet %s for %s, add ip to released list", ip, mac, s.Name, podName)
				}
			}
			break
		}
	}
}

func (s *Subnet) releaseAddr(podName, nicName string) {
	s.releaseV4Addr(podName, nicName)
	s.releaseV6Addr(podName, nicName)
	// A mac-only NIC has no V4/V6 IP entry, so the IP release paths above are no-ops
	// and leave the MAC behind. Clean it up here. For IP-backed NICs this is a no-op
	// because releaseV4Addr/releaseV6Addr already removed the MAC once the last IP
	// family was released.
	if _, hasV4 := s.V4NicToIP[nicName]; hasV4 {
		return
	}
	if _, hasV6 := s.V6NicToIP[nicName]; hasV6 {
		return
	}
	if mac, ok := s.NicToMac[nicName]; ok {
		delete(s.NicToMac, nicName)
		s.deleteMACOwner(mac)
	}
}

func (s *Subnet) ReleaseAddress(podName string) {
	s.Mutex.Lock()
	defer s.Mutex.Unlock()
	for _, nicName := range s.PodToNicList[podName] {
		s.releaseAddr(podName, nicName)
		s.popPodNic(podName, nicName)
	}
}

func (s *Subnet) ReleaseAddressWithNicName(podName, nicName string) {
	s.Mutex.Lock()
	defer s.Mutex.Unlock()

	s.releaseAddr(podName, nicName)
	s.popPodNic(podName, nicName)
}

func (s *Subnet) releaseAddressByNicIfOwned(podName, nicName string) bool {
	s.Mutex.Lock()
	defer s.Mutex.Unlock()

	if !s.podOwnsNic(podName, nicName) {
		return false
	}
	s.releaseAddr(podName, nicName)
	s.popPodNic(podName, nicName)
	return true
}

func (s *Subnet) releaseOwnedAddressByNicIfMatches(podName, nicName, expectedV4, expectedV6, expectedMAC string) bool {
	s.Mutex.Lock()
	defer s.Mutex.Unlock()

	if !slices.Contains(s.PodToNicList[podName], nicName) || (expectedV4 == "" && expectedV6 == "" && expectedMAC == "") {
		return false
	}
	v4, v6, mac := s.V4NicToIP[nicName], s.V6NicToIP[nicName], s.NicToMac[nicName]
	v4Owners, v6Owners, macOwner := s.V4IPToPod[v4.String()], s.V6IPToPod[v6.String()], s.MacToPod[mac]
	_, sharedMAC := s.sharedMACs[mac]
	ownsV4 := v4 != nil && slices.Contains(strings.Split(v4Owners, ","), podName)
	ownsV6 := v6 != nil && slices.Contains(strings.Split(v6Owners, ","), podName)
	if !ownsV4 {
		v4 = nil
	}
	if !ownsV6 {
		v6 = nil
	}
	if !matchesAllocatedIP(expectedV4, v4) || !matchesAllocatedIP(expectedV6, v6) ||
		(expectedMAC != "" && !strings.EqualFold(expectedMAC, mac)) {
		return false
	}
	macOnly := s.Protocol == kubeovnv1.ProtocolMac && mac != ""
	if !ownsV4 && !ownsV6 && (((!macOnly || !sharedMAC) && macOwner != podName) || s.V4NicToIP[nicName] != nil || s.V6NicToIP[nicName] != nil) {
		return false
	}

	keepV4, v4MACOwner := s.sharedAddressReferences(podName, nicName, mac, s.V4NicToIP, v4Owners)
	keepV6, v6MACOwner := s.sharedAddressReferences(podName, nicName, mac, s.V6NicToIP, v6Owners)
	if ownsV4 {
		s.releaseV4Addr(podName, nicName)
		if !keepV4 {
			delete(s.V4NicToIP, nicName)
		}
	}
	if ownsV6 {
		s.releaseV6Addr(podName, nicName)
		if !keepV6 {
			delete(s.V6NicToIP, nicName)
		}
	}
	keepMACOnlyNIC := macOnly && sharedMAC && s.hasOtherMACOnlyNICOwner(podName, nicName)
	if s.V4NicToIP[nicName] == nil && s.V6NicToIP[nicName] == nil && !keepMACOnlyNIC {
		delete(s.NicToMac, nicName)
	}
	if mac != "" {
		// The reverse MAC index records one owner even when several NICs use the MAC.
		if macOwner == podName && !s.hasMACOnOtherNIC(podName, nicName, mac) {
			macOwner = cmp.Or(v4MACOwner, v6MACOwner)
			if macOwner == "" && sharedMAC {
				// Other owners may still use the MAC with a different address.
				macOwner = s.findOtherMACOwner(podName, mac)
			}
		}
		if macOwner == "" {
			s.deleteMACOwner(mac)
		} else {
			s.MacToPod[mac] = macOwner
			if sharedMAC {
				s.sharedMACs[mac] = struct{}{}
			}
		}
	}
	s.popPodNic(podName, nicName)
	return true
}

func (s *Subnet) hasOtherMACOnlyNICOwner(podName, nicName string) bool {
	for owner, nics := range s.PodToNicList {
		if owner != podName && slices.Contains(nics, nicName) {
			return true
		}
	}
	return false
}

func (s *Subnet) hasMACOnOtherNIC(podName, nicName, mac string) bool {
	return slices.ContainsFunc(s.PodToNicList[podName], func(other string) bool {
		return other != nicName && s.NicToMac[other] == mac
	})
}

// findOtherMACOwner requires the subnet lock. For IP subnets, only consider active
// IP owners because a failed allocation can leave a stale pod-to-NIC reference.
func (s *Subnet) findOtherMACOwner(podName, mac string) string {
	for owner, nics := range s.PodToNicList {
		if owner == podName {
			continue
		}
		for _, nic := range nics {
			if s.NicToMac[nic] != mac {
				continue
			}
			v4, v6 := s.V4NicToIP[nic], s.V6NicToIP[nic]
			if s.Protocol == kubeovnv1.ProtocolMac || (v4 != nil && slices.Contains(strings.Split(s.V4IPToPod[v4.String()], ","), owner)) ||
				(v6 != nil && slices.Contains(strings.Split(s.V6IPToPod[v6.String()], ","), owner)) {
				return owner
			}
		}
	}
	return ""
}

// sharedAddressReferences finds other owners that still use the NIC or MAC.
// The caller holds the subnet lock.
func (s *Subnet) sharedAddressReferences(podName, nicName, mac string, addresses map[string]IP, owners string) (bool, string) {
	var keepNIC bool
	var macOwner string
	for owner := range strings.SplitSeq(owners, ",") {
		if owner == "" || owner == podName {
			continue
		}
		for _, nic := range s.PodToNicList[owner] {
			if addresses[nic] == nil || !addresses[nic].Equal(addresses[nicName]) {
				continue
			}
			keepNIC = keepNIC || nic == nicName
			if s.NicToMac[nic] == mac {
				macOwner = owner
			}
		}
	}
	return keepNIC, macOwner
}

func matchesAllocatedIP(expected string, allocated IP) bool {
	if expected == "" {
		return allocated == nil
	}
	return allocated != nil && net.IP(allocated).Equal(net.ParseIP(expected))
}

// podOwnsNic requires the caller to hold the subnet lock.
func (s *Subnet) podOwnsNic(podName, nicName string) bool {
	if !slices.Contains(s.PodToNicList[podName], nicName) {
		return false
	}
	// A cached NIC may point to an allocation owned by a same-name VIP or shared with another pod.
	v4, v6, mac := s.V4NicToIP[nicName], s.V6NicToIP[nicName], s.NicToMac[nicName]
	return (v4 != nil || v6 != nil || mac != "") &&
		(v4 == nil || s.V4IPToPod[v4.String()] == podName) &&
		(v6 == nil || s.V6IPToPod[v6.String()] == podName) &&
		(mac == "" || s.MacToPod[mac] == podName)
}

func (s *Subnet) ContainAddress(address IP) bool {
	s.Mutex.RLock()
	defer s.Mutex.RUnlock()

	if _, ok := s.V4IPToPod[address.String()]; ok {
		return true
	} else if _, ok := s.V6IPToPod[address.String()]; ok {
		return true
	}
	return false
}

// This func is only called in ipam.GetPodAddress, move mutex to caller
func (s *Subnet) GetPodAddress(nicName string) (IP, IP, string, string) {
	switch s.Protocol {
	case kubeovnv1.ProtocolIPv4:
		ip, mac := s.V4NicToIP[nicName], s.NicToMac[nicName]
		return ip, nil, mac, kubeovnv1.ProtocolIPv4
	case kubeovnv1.ProtocolIPv6:
		ip, mac := s.V6NicToIP[nicName], s.NicToMac[nicName]
		return nil, ip, mac, kubeovnv1.ProtocolIPv6
	default:
		v4IP, v6IP, mac := s.V4NicToIP[nicName], s.V6NicToIP[nicName], s.NicToMac[nicName]
		return v4IP, v6IP, mac, kubeovnv1.ProtocolDual
	}
}

func (s *Subnet) isIPAssignedToOtherPod(ip, podName string) (string, bool) {
	if existPod, ok := s.V4IPToPod[ip]; ok {
		klog.V(4).Infof("v4 check ip assigned, existPod %s, podName %s", existPod, podName)
		pods := strings.Split(existPod, ",")
		if !slices.Contains(pods, podName) {
			return existPod, true
		}
	}
	if existPod, ok := s.V6IPToPod[ip]; ok {
		klog.V(4).Infof("v6 check ip assigned, existPod %s, podName %s", existPod, podName)
		pods := strings.Split(existPod, ",")
		if !slices.Contains(pods, podName) {
			return existPod, true
		}
	}
	return "", false
}

// SelectIPPoolIPs picks the addresses of a named pool by per-family counts, without
// committing them - ActivateIPPoolIPs applies a selection once the caller is ready to
// expose it. The selection is deterministic for unchanged IPAM state and prefers, in
// order:
//   - entries of keep - the addresses recorded for the pool so far - are retained in
//     their recorded order while still usable, so the selection stays stable across
//     reconciles and restarts;
//   - addresses the pool already reserves, including a failed preparation, are
//     retained next;
//   - the rest is taken from the subnet's default pool in ascending address order.
//
// Retained entries that no longer belong to the subnet's usable range - e.g. became
// the network or broadcast address after a CIDR change, or got reserved by an expanded
// excludeIps - or that are owned by another pool in the meantime are dropped and
// replaced by new picks.
func (s *Subnet) SelectIPPoolIPs(name string, keep []string, v4Count, v6Count int) (v4, v6 []string, err error) {
	s.Mutex.Lock()
	defer s.Mutex.Unlock()

	return s.selectIPPoolIPsLocked(name, keep, v4Count, v6Count)
}

// ActivateIPPoolIPs revalidates and reserves the selection before preparing the data
// plane and persistence. Failed preparation keeps both old and selected members
// reserved, but blocks new allocations until a retry commits a consistent membership.
// Preparation runs without allocation locks; reservations protect ownership and
// the selection is revalidated before activation if the subnet changed meanwhile.
func (s *Subnet) ActivateIPPoolIPs(name string, selected []string, v4Count, v6Count int, prepareAndPersist func() error) error {
	s.Mutex.Lock()
	defer s.Mutex.Unlock()

	if s.IPPools[""] == nil {
		return fmt.Errorf("subnet %s has no default pool yet, cannot activate ippool %s", s.Name, name)
	}
	if err := s.validateIPPoolSelectionLocked(name, selected, v4Count, v6Count); err != nil {
		return err
	}
	if prepareAndPersist != nil {
		reserved := slices.Clone(selected)
		if held := s.IPPools[name]; held != nil {
			for _, ranges := range []*IPRangeList{held.V4IPs, held.V6IPs} {
				for i := 0; i < ranges.Len(); i++ {
					r := ranges.At(i)
					reserved = append(reserved, fmt.Sprintf("%s..%s", r.Start(), r.End()))
				}
			}
		}
		if err := s.setIPPoolLocked(name, reserved); err != nil {
			return err
		}
		s.IPPools[name].allocationsBlocked = true
		err := func() error {
			s.Mutex.Unlock()
			defer s.Mutex.Lock()
			return prepareAndPersist()
		}()
		if err != nil {
			return err
		}
		if err := s.validateIPPoolSelectionLocked(name, selected, v4Count, v6Count); err != nil {
			return err
		}
	}
	return s.setIPPoolLocked(name, selected)
}

func (s *Subnet) validateIPPoolSelectionLocked(name string, selected []string, v4Count, v6Count int) error {
	v4, v6, err := s.selectIPPoolIPsLocked(name, selected, v4Count, v6Count)
	if err != nil {
		return err
	}
	selV4, selV6 := util.SplitIpsByProtocol(selected)
	if !slices.Equal(v4, selV4) || !slices.Equal(v6, selV6) {
		return fmt.Errorf("%w: ippool %s in subnet %s, selection %v is stale, select again",
			ErrSelectionChanged, name, s.Name, selected)
	}
	return nil
}

// selectIPPoolIPsLocked implements SelectIPPoolIPs; the caller must hold the subnet
// lock.
func (s *Subnet) selectIPPoolIPsLocked(name string, keep []string, v4Count, v6Count int) (v4, v6 []string, err error) {
	var heldV4, heldV6 *IPRangeList
	if held := s.IPPools[name]; held != nil {
		heldV4, heldV6 = held.V4IPs, held.V6IPs
	}
	var defaultV4Available, defaultV6Available *IPRangeList
	if defaultPool := s.IPPools[""]; defaultPool != nil {
		defaultV4Available = defaultPool.V4Available
		defaultV6Available = defaultPool.V6Available
	}

	keepV4, keepV6 := util.SplitIpsByProtocol(keep)
	// the usable range subtracts the subnet's reserved addresses: an address moved into
	// excludeIps is not allocatable even for the pool holding it, so retaining it would
	// pin an unusable member to the pool instead of replacing it
	v4Range, err := usableRange(s.V4CIDR)
	if err != nil {
		return nil, nil, err
	}
	v6Range, err := usableRange(s.V6CIDR)
	if err != nil {
		return nil, nil, err
	}
	v4 = s.pickIPPoolIPs(name, slices.Clone(keepV4), v4Count, v4Range.Separate(s.V4Reserved), heldV4, defaultV4Available)
	v6 = s.pickIPPoolIPs(name, slices.Clone(keepV6), v6Count, v6Range.Separate(s.V6Reserved), heldV6, defaultV6Available)
	if len(v4) < v4Count || len(v6) < v6Count {
		return nil, nil, fmt.Errorf("subnet %s does not have enough free addresses for ippool %s: got %d/%d IPv4 and %d/%d IPv6 addresses",
			s.Name, name, len(v4), v4Count, len(v6), v6Count)
	}
	return v4, v6, nil
}

// pickIPPoolIPs retains up to count candidates that are still usable - entries of the
// recorded keep list in their recorded order first, addresses the pool already holds
// next - and tops the result up from the default pool's available addresses. A
// candidate is unusable when it falls outside usable - the subnet's address range
// without its reserved addresses - or is owned by someone else now; it is dropped and
// replaced by a new pick instead of conflicting.
func (s *Subnet) pickIPPoolIPs(name string, candidates []string, count int, usable, held, available *IPRangeList) []string {
	contains := func(list *IPRangeList, ip IP) bool {
		return list != nil && list.Contains(ip)
	}
	picked := make([]string, 0, count)
	seen := make(set.Set[string], len(candidates))
	for _, candidate := range append(candidates, takeIPs(held.Intersect(usable), count)...) {
		if len(picked) == count {
			break
		}
		if _, ok := seen[candidate]; ok {
			continue
		}
		seen[candidate] = struct{}{}
		ip, err := NewIP(candidate)
		if err != nil {
			klog.Warningf("ippool %s: skipping invalid recorded address %s: %v", name, candidate, err)
			continue
		}
		if !contains(usable, ip) || (!contains(held, ip) && !contains(available, ip)) {
			klog.Infof("ippool %s: dropping unusable recorded address %s in subnet %s", name, candidate, s.Name)
			continue
		}
		picked = append(picked, candidate)
	}
	// top up from the default pool; retained candidates came from the same list, so
	// over-fetch and skip them instead of picking one address twice
	for _, candidate := range takeIPs(available, count+len(seen)) {
		if len(picked) == count {
			break
		}
		if _, ok := seen[candidate]; ok {
			continue
		}
		seen[candidate] = struct{}{}
		picked = append(picked, candidate)
	}
	return picked
}

// usableRange returns the subnet's usable address range, i.e. without the network and
// broadcast addresses, using the same boundary rules as the subnet allocator.
func usableRange(cidr *net.IPNet) (*IPRangeList, error) {
	if cidr == nil {
		return NewEmptyIPRangeList(), nil
	}
	firstIP, err := util.FirstIP(cidr.String())
	if err != nil {
		return nil, fmt.Errorf("get first usable IP for %s: %w", cidr, err)
	}
	lastIP, err := util.LastIP(cidr.String())
	if err != nil {
		return nil, fmt.Errorf("get last usable IP for %s: %w", cidr, err)
	}
	r, err := NewIPRangeListFrom(fmt.Sprintf("%s..%s", firstIP, lastIP))
	if err != nil {
		return nil, fmt.Errorf("build usable IP range for %s: %w", cidr, err)
	}
	return r, nil
}

func takeIPs(list *IPRangeList, count int) []string {
	if list == nil || count <= 0 {
		return nil
	}
	ips := make([]string, 0, count)
	for i := 0; i < list.Len() && len(ips) < count; i++ {
		r := list.At(i)
		for ip := r.Start(); len(ips) < count; ip = ip.Add(1) {
			ips = append(ips, ip.String())
			if ip.Equal(r.End()) {
				break
			}
		}
	}
	return ips
}

func (s *Subnet) AddOrUpdateIPPool(name string, ips []string) error {
	s.Mutex.Lock()
	defer s.Mutex.Unlock()

	return s.setIPPoolLocked(name, ips)
}

// setIPPoolLocked replaces the addresses of a named pool, moving previously held
// addresses that are not part of the new set back to the default pool. The caller
// must hold the subnet lock.
func (s *Subnet) setIPPoolLocked(name string, ips []string) error {
	pool := &IPPool{
		V4IPs:       NewEmptyIPRangeList(),
		V6IPs:       NewEmptyIPRangeList(),
		V4Free:      NewEmptyIPRangeList(),
		V6Free:      NewEmptyIPRangeList(),
		V4Available: NewEmptyIPRangeList(),
		V6Available: NewEmptyIPRangeList(),
		V4Reserved:  NewEmptyIPRangeList(),
		V6Reserved:  NewEmptyIPRangeList(),
		V4Released:  NewEmptyIPRangeList(),
		V6Released:  NewEmptyIPRangeList(),
		V4Using:     NewEmptyIPRangeList(),
		V6Using:     NewEmptyIPRangeList(),
	}

	var err error
	v4IPs, v6IPs := util.SplitIpsByProtocol(ips)
	if s.V4CIDR != nil {
		if pool.V4IPs, err = NewIPRangeListFrom(v4IPs...); err != nil {
			klog.Error(err)
			return err
		}
		for k, v := range s.IPPools {
			if k == "" || k == name {
				continue
			}
			if r := pool.V4IPs.Intersect(v.V4IPs); r.Len() != 0 {
				return fmt.Errorf("ippool %s has conflict IPs with ippool %s: %s", name, k, r.String())
			}
		}

		firstIP, _ := util.FirstIP(s.V4CIDR.String())
		lastIP, _ := util.LastIP(s.V4CIDR.String())
		pool.V4Reserved = s.V4Reserved.Intersect(pool.V4IPs)
		pool.V4Using = s.V4Using.Intersect(pool.V4IPs)
		pool.V4Free, _ = NewIPRangeListFrom(fmt.Sprintf("%s..%s", firstIP, lastIP))
		pool.V4Free = pool.V4Free.Intersect(pool.V4IPs).Separate(pool.V4Using).Separate(pool.V4Reserved)
	}
	if s.V6CIDR != nil {
		if pool.V6IPs, err = NewIPRangeListFrom(v6IPs...); err != nil {
			klog.Error(err)
			return err
		}
		for k, v := range s.IPPools {
			if k == "" || k == name {
				continue
			}
			if r := pool.V6IPs.Intersect(v.V6IPs); r.Len() != 0 {
				return fmt.Errorf("ippool %s has conflict IPs with ippool %s: %s", name, k, r.String())
			}
		}

		firstIP, _ := util.FirstIP(s.V6CIDR.String())
		lastIP, _ := util.LastIP(s.V6CIDR.String())
		pool.V6Reserved = s.V6Reserved.Intersect(pool.V6IPs)
		pool.V6Using = s.V6Using.Intersect(pool.V6IPs)
		pool.V6Free, _ = NewIPRangeListFrom(fmt.Sprintf("%s..%s", firstIP, lastIP))
		pool.V6Free = pool.V6Free.Intersect(pool.V6IPs).Separate(pool.V6Using).Separate(pool.V6Reserved)
	}

	defaultPool := s.IPPools[""]
	if p := s.IPPools[name]; p != nil {
		defaultPool.V4IPs = defaultPool.V4IPs.Merge(p.V4IPs).Separate(pool.V4IPs)
		defaultPool.V6IPs = defaultPool.V6IPs.Merge(p.V6IPs).Separate(pool.V6IPs)
		defaultPool.V4Using = defaultPool.V4Using.Merge(p.V4Using).Separate(pool.V4Using)
		defaultPool.V6Using = defaultPool.V6Using.Merge(p.V6Using).Separate(pool.V6Using)
		defaultPool.V4Reserved = defaultPool.V4Reserved.Merge(p.V4Reserved).Separate(pool.V4Reserved)
		defaultPool.V6Reserved = defaultPool.V6Reserved.Merge(p.V6Reserved).Separate(pool.V6Reserved)
		defaultPool.V4Free = defaultPool.V4Available.Merge(p.V4Available).Separate(pool.V4Free).Separate(s.V4Reserved)
		defaultPool.V6Free = defaultPool.V6Available.Merge(p.V6Available).Separate(pool.V6Free).Separate(s.V6Reserved)
		defaultPool.V4Available = defaultPool.V4Free.Clone()
		defaultPool.V6Available = defaultPool.V6Free.Clone()
	} else {
		defaultPool.V4IPs = defaultPool.V4IPs.Separate(pool.V4IPs)
		defaultPool.V6IPs = defaultPool.V6IPs.Separate(pool.V6IPs)
		defaultPool.V4Using = defaultPool.V4Using.Separate(pool.V4Using)
		defaultPool.V6Using = defaultPool.V6Using.Separate(pool.V6Using)
		defaultPool.V4Reserved = defaultPool.V4Reserved.Separate(pool.V4Reserved)
		defaultPool.V6Reserved = defaultPool.V6Reserved.Separate(pool.V6Reserved)
		defaultPool.V4Free = defaultPool.V4Available.Separate(pool.V4Free).Separate(s.V4Reserved)
		defaultPool.V6Free = defaultPool.V6Available.Separate(pool.V6Free).Separate(s.V6Reserved)
		defaultPool.V4Available = defaultPool.V4Free.Clone()
		defaultPool.V6Available = defaultPool.V6Free.Clone()
	}
	defaultPool.V4Released = NewEmptyIPRangeList()
	defaultPool.V6Released = NewEmptyIPRangeList()
	pool.V4Available = pool.V4Free.Clone()
	pool.V6Available = pool.V6Free.Clone()
	s.IPPools[name] = pool

	return nil
}

func (s *Subnet) RemoveIPPool(name string) {
	s.Mutex.Lock()
	defer s.Mutex.Unlock()

	p := s.IPPools[name]
	if p == nil {
		return
	}

	defaultPool := s.IPPools[""]
	defaultPool.V4IPs = defaultPool.V4IPs.Merge(p.V4IPs)
	defaultPool.V6IPs = defaultPool.V6IPs.Merge(p.V6IPs)
	defaultPool.V4Free = defaultPool.V4Free.Merge(p.V4Free)
	defaultPool.V6Free = defaultPool.V6Free.Merge(p.V6Free)
	defaultPool.V4Available = defaultPool.V4Available.Merge(p.V4Available)
	defaultPool.V6Available = defaultPool.V6Available.Merge(p.V6Available)
	defaultPool.V4Using = defaultPool.V4Using.Merge(p.V4Using)
	defaultPool.V6Using = defaultPool.V6Using.Merge(p.V6Using)
	defaultPool.V4Reserved = defaultPool.V4Reserved.Merge(p.V4Reserved)
	defaultPool.V6Reserved = defaultPool.V6Reserved.Merge(p.V6Reserved)
	defaultPool.V4Released = defaultPool.V4Released.Merge(p.V4Released)
	defaultPool.V6Released = defaultPool.V6Released.Merge(p.V6Released)

	delete(s.IPPools, name)
}

func (s *Subnet) IPPoolStatistics(ippool string) (
	v4Available, v4Using, v6Available, v6Using internal.BigInt,
	v4AvailableRange, v4UsingRange, v6AvailableRange, v6UsingRange string,
) {
	s.Mutex.Lock()
	defer s.Mutex.Unlock()

	p := s.IPPools[ippool]
	if p == nil {
		return v4Available, v4Using, v6Available, v6Using, v4AvailableRange, v4UsingRange, v6AvailableRange, v6UsingRange
	}

	if !p.allocationsBlocked {
		v4Available = p.V4Available.Count()
		v6Available = p.V6Available.Count()
		v4AvailableRange = p.V4Available.String()
		v6AvailableRange = p.V6Available.String()
	}
	v4Using = p.V4Using.Count()
	v6Using = p.V6Using.Count()
	v4UsingRange = p.V4Using.String()
	v6UsingRange = p.V6Using.String()

	return v4Available, v4Using, v6Available, v6Using, v4AvailableRange, v4UsingRange, v6AvailableRange, v6UsingRange
}
