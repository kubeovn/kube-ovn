package ipam

import (
	"fmt"
	"net"
	"testing"

	"github.com/stretchr/testify/require"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
)

func TestNewIPAM(t *testing.T) {
	ipam := NewIPAM()
	require.NotNil(t, ipam)
	require.NotNil(t, ipam.Subnets)
	require.Equal(t, 0, len(ipam.Subnets))
}

func TestGetRandomAddress(t *testing.T) {
	ipam := NewIPAM()
	// test v4 subnet
	v4ExcludeIps := []string{
		"10.0.0.2", "10.0.0.4", "10.0.0.100",
		"10.0.0.252", "10.0.0.253", "10.0.0.254",
	}
	v4SubnetName := "v4Subnet"
	v4Subnet, err := NewSubnet(v4SubnetName, "10.0.0.0/24", v4ExcludeIps)
	require.NoError(t, err)
	require.NotNil(t, v4Subnet)
	ipam.Subnets[v4SubnetName] = v4Subnet
	v4PodName := "pod1.default"
	v4NicName := "pod1.default"
	var mac *string
	v4, v6, macStr, err := ipam.GetRandomAddress(v4PodName, v4NicName, mac, v4SubnetName, "", nil, true)
	require.NoError(t, err)
	require.Equal(t, "10.0.0.1", v4)
	require.Empty(t, v6)
	require.NotEmpty(t, macStr)
	// test v6 subnet
	v6ExcludeIps := []string{
		"2001:db8::2", "2001:db8::4", "2001:db8::100",
		"2001:db8::252", "2001:db8::253", "2001:db8::254",
	}
	v6SubnetName := "v6Subnet"
	v6Subnet, err := NewSubnet(v6SubnetName, "2001:db8::/64", v6ExcludeIps)
	require.NoError(t, err)
	require.NotNil(t, v6Subnet)
	ipam.Subnets[v6SubnetName] = v6Subnet
	v6PodName := "pod2.default"
	v6NicName := "pod2.default"
	v4, v6, macStr, err = ipam.GetRandomAddress(v6PodName, v6NicName, mac, v6SubnetName, "", nil, true)
	require.NoError(t, err)
	require.Empty(t, v4)
	require.Equal(t, "2001:db8::1", v6)
	require.NotEmpty(t, macStr)
	// test dual stack subnet
	dualSubnetName := "dualSubnet"
	dualExcludeIps := []string{
		"10.0.0.2", "10.0.0.4", "10.0.0.100",
		"10.0.0.252", "10.0.0.253", "10.0.0.254",
		"2001:db8::2", "2001:db8::4", "2001:db8::100",
		"2001:db8::252", "2001:db8::253", "2001:db8::254",
	}
	dualSubnet, err := NewSubnet(dualSubnetName, "10.0.0.0/24,2001:db8::/64", dualExcludeIps)
	require.NoError(t, err)
	require.NotNil(t, dualSubnet)
	ipam.Subnets[dualSubnetName] = dualSubnet
	dualPodName := "pod3.default"
	dualNicName := "pod3.default"
	v4, v6, macStr, err = ipam.GetRandomAddress(dualPodName, dualNicName, mac, dualSubnetName, "", nil, true)
	require.NoError(t, err)
	require.Equal(t, "10.0.0.1", v4)
	require.Equal(t, "2001:db8::1", v6)
	require.NotEmpty(t, macStr)
	// test v4 subnet with skipped addresses
	v4ExcludeIps = []string{
		"10.0.0.2", "10.0.0.4", "10.0.0.100",
		"10.0.0.252", "10.0.0.253", "10.0.0.254",
	}
	v4SubnetName = "v4Subnet"
	v4Subnet, err = NewSubnet(v4SubnetName, "10.0.0.0/24", v4ExcludeIps)
	require.NoError(t, err)
	require.NotNil(t, v4Subnet)
	ipam.Subnets[v4SubnetName] = v4Subnet
	v4PodName = "pod4.default"
	v4NicName = "pod4.default"
	skippedAddrs := []string{"10.0.0.1", "10.0.0.3"}
	v4, v6, macStr, err = ipam.GetRandomAddress(v4PodName, v4NicName, mac, v4SubnetName, "", skippedAddrs, true)
	require.NoError(t, err)
	require.Equal(t, "10.0.0.5", v4)
	require.Empty(t, v6)
	require.NotEmpty(t, macStr)
	// test v6 subnet with skipped addresses
	v6SubnetName = "v6Subnet"
	v6ExcludeIps = []string{
		"2001:db8::2", "2001:db8::4", "2001:db8::100",
		"2001:db8::252", "2001:db8::253", "2001:db8::254",
	}
	v6Subnet, err = NewSubnet(v6SubnetName, "2001:db8::/64", v6ExcludeIps)
	require.NoError(t, err)
	require.NotNil(t, v6Subnet)
	ipam.Subnets[v6SubnetName] = v6Subnet
	v6PodName = "pod5.default"
	v6NicName = "pod5.default"
	skippedAddrs = []string{"2001:db8::1", "2001:db8::3"}
	v4, v6, macStr, err = ipam.GetRandomAddress(v6PodName, v6NicName, mac, v6SubnetName, "", skippedAddrs, true)
	require.NoError(t, err)
	require.Empty(t, v4)
	require.Equal(t, "2001:db8::5", v6)
	require.NotEmpty(t, macStr)
	// test dual stack subnet with skipped addresses
	dualSubnetName = "dualSubnet2"
	dualExcludeIps = []string{
		"10.0.0.2", "10.0.0.4", "10.0.0.100",
		"10.0.0.252", "10.0.0.253", "10.0.0.254",
		"2001:db8::2", "2001:db8::4", "2001:db8::100",
		"2001:db8::252", "2001:db8::253", "2001:db8::254",
	}
	dualSubnet, err = NewSubnet(dualSubnetName, "10.0.0.0/24,2001:db8::/64", dualExcludeIps)
	require.NoError(t, err)
	require.NotNil(t, dualSubnet)
	ipam.Subnets[dualSubnetName] = dualSubnet
	dualPodName = "pod6.default"
	dualNicName = "pod6.default"
	skippedAddrs = []string{"10.0.0.1", "10.0.0.3", "2001:db8::1", "2001:db8::3"}
	v4, v6, macStr, err = ipam.GetRandomAddress(dualPodName, dualNicName, mac, dualSubnetName, "", skippedAddrs, true)
	require.NoError(t, err)
	require.Equal(t, "10.0.0.5", v4)
	require.Equal(t, "2001:db8::5", v6)
	require.NotEmpty(t, macStr)
}

func TestGetRandomAddressWithFamily(t *testing.T) {
	ipam := NewIPAM()
	subnetName := "dualSubnet"
	subnet, err := NewSubnet(subnetName, "10.0.0.0/24,2001:db8::/64", nil)
	require.NoError(t, err)
	ipam.Subnets[subnetName] = subnet

	v4, v6, macStr, err := ipam.GetRandomAddressWithFamily("pod1.default", "pod1.default", nil, subnetName, "", "", nil, true)
	require.NoError(t, err)
	require.Equal(t, "10.0.0.1", v4)
	require.Equal(t, "2001:db8::1", v6)
	require.NotEmpty(t, macStr)
	ip, err := NewIP("10.0.0.1")
	require.NoError(t, err)
	require.True(t, subnet.V4Using.Contains(ip))
	ip, err = NewIP("2001:db8::1")
	require.NoError(t, err)
	require.True(t, subnet.V6Using.Contains(ip))

	v4, v6, macStr, err = ipam.GetRandomAddressWithFamily("pod2.default", "pod2.default", nil, subnetName, "", kubeovnv1.ProtocolIPv4, nil, true)
	require.NoError(t, err)
	require.Equal(t, "10.0.0.2", v4)
	require.Empty(t, v6)
	require.NotEmpty(t, macStr)
	ip, err = NewIP("10.0.0.2")
	require.NoError(t, err)
	require.True(t, subnet.V4Using.Contains(ip))
	ip, err = NewIP("2001:db8::2")
	require.NoError(t, err)
	require.False(t, subnet.V6Using.Contains(ip))

	v4, v6, macStr, err = ipam.GetRandomAddressWithFamily("pod3.default", "pod3.default", nil, subnetName, "", kubeovnv1.ProtocolIPv6, nil, true)
	require.NoError(t, err)
	require.Empty(t, v4)
	require.Equal(t, "2001:db8::2", v6)
	require.NotEmpty(t, macStr)
	ip, err = NewIP("10.0.0.3")
	require.NoError(t, err)
	require.False(t, subnet.V4Using.Contains(ip))
	ip, err = NewIP("2001:db8::2")
	require.NoError(t, err)
	require.True(t, subnet.V6Using.Contains(ip))
}

func TestGetStaticAddress(t *testing.T) {
	ipam := NewIPAM()
	// test v4 subnet
	v4ExcludeIps := []string{
		"10.0.0.2", "10.0.0.4", "10.0.0.100",
		"10.0.0.252", "10.0.0.253", "10.0.0.254",
	}
	v4SubnetName := "v4Subnet"
	v4Subnet, err := NewSubnet(v4SubnetName, "10.0.0.0/24", v4ExcludeIps)
	require.NoError(t, err)
	require.NotNil(t, v4Subnet)
	ipam.Subnets[v4SubnetName] = v4Subnet
	v4PodName := "pod1.default"
	v4NicName := "pod1.default"
	var mac *string
	v4StaticIP := "10.0.0.1"
	v4, v6, macStr, err := ipam.GetStaticAddress(v4PodName, v4NicName, v4StaticIP, mac, v4SubnetName, true)
	require.NoError(t, err)
	require.Equal(t, v4StaticIP, v4)
	require.Empty(t, v6)
	require.NotEmpty(t, macStr)
	// should conflict with v4 static ip
	v4PodName = "pod2.default"
	v4NicName = "pod2.default"
	v4StaticIP = "10.0.0.1"
	v4, v6, macStr, err = ipam.GetStaticAddress(v4PodName, v4NicName, v4StaticIP, mac, v4SubnetName, true)
	require.Error(t, err)
	require.Empty(t, v4)
	require.Empty(t, v6)
	require.Empty(t, macStr)
	// test v6 subnet
	v6SubnetName := "v6Subnet1"
	v6ExcludeIps := []string{
		"2001:db8::2", "2001:db8::4", "2001:db8::100",
		"2001:db8::252", "2001:db8::253", "2001:db8::254",
	}
	v6Subnet, err := NewSubnet(v6SubnetName, "2001:db8::/64", v6ExcludeIps)
	require.NoError(t, err)
	require.NotNil(t, v6Subnet)
	ipam.Subnets[v6SubnetName] = v6Subnet
	v6PodName := "pod3.default"
	v6NicName := "pod3.default"
	v6StaticIP := "2001:db8::1"
	v4, v6, macStr, err = ipam.GetStaticAddress(v6PodName, v6NicName, v6StaticIP, mac, v6SubnetName, true)
	require.NoError(t, err)
	require.Empty(t, v4)
	require.Equal(t, v6StaticIP, v6)
	require.NotEmpty(t, macStr)
	// should conflict with v6 static ip
	v6PodName = "pod4.default"
	v6NicName = "pod4.default"
	v6StaticIP = "2001:db8::1"
	v4, v6, macStr, err = ipam.GetStaticAddress(v6PodName, v6NicName, v6StaticIP, mac, v6SubnetName, true)
	require.Error(t, err)
	require.Empty(t, v4)
	require.Empty(t, v6)
	require.Empty(t, macStr)

	// test dual stack subnet
	dualSubnetName := "dualSubnet1"
	dualExcludeIps := []string{
		"10.0.0.2", "10.0.0.4", "10.0.0.100",
		"10.0.0.252", "10.0.0.253", "10.0.0.254",
		"2001:db8::2", "2001:db8::4", "2001:db8::100",
		"2001:db8::252", "2001:db8::253", "2001:db8::254",
	}
	dualSubnet, err := NewSubnet(dualSubnetName, "10.0.0.0/24,2001:db8::/64", dualExcludeIps)
	require.NoError(t, err)
	require.NotNil(t, dualSubnet)
	ipam.Subnets[dualSubnetName] = dualSubnet
	dualPodName := "pod5.default"
	dualNicName := "pod5.default"
	dualStaticIP := "10.0.0.1,2001:db8::1"
	v4, v6, macStr, err = ipam.GetStaticAddress(dualPodName, dualNicName, dualStaticIP, mac, dualSubnetName, true)
	require.NoError(t, err)
	require.Equal(t, v4StaticIP, v4)
	require.Equal(t, v6StaticIP, v6)
	require.NotEmpty(t, macStr)
	// should conflict with v4 static ip
	dualPodName = "pod6.default"
	dualNicName = "pod6.default"
	dualStaticIP = "10.0.0.1,2001:db8::3"
	v4, v6, macStr, err = ipam.GetStaticAddress(dualPodName, dualNicName, dualStaticIP, mac, dualSubnetName, true)
	require.Error(t, err)
	require.Empty(t, v4)
	require.Empty(t, v6)
	require.Empty(t, macStr)
	ip, err := NewIP("2001:db8::3")
	require.NoError(t, err)
	require.NotEmpty(t, ip)
	require.False(t, dualSubnet.V6Using.Contains(ip))
	// should conflict with v6 static ip
	dualPodName = "pod7.default"
	dualNicName = "pod7.default"
	dualStaticIP = "10.0.0.3,2001:db8::1"
	v4, v6, macStr, err = ipam.GetStaticAddress(dualPodName, dualNicName, dualStaticIP, mac, dualSubnetName, true)
	require.Error(t, err)
	require.Empty(t, v4)
	require.Empty(t, v6)
	require.Empty(t, macStr)
	ip, err = NewIP("10.0.0.3")
	require.NoError(t, err)
	require.NotEmpty(t, ip)
	require.False(t, dualSubnet.V4Using.Contains(ip))
}

func TestGetStaticAddressWithFamily(t *testing.T) {
	ipam := NewIPAM()
	subnetName := "dualSubnet"
	subnet, err := NewSubnet(subnetName, "10.0.0.0/24,2001:db8::/64", nil)
	require.NoError(t, err)
	ipam.Subnets[subnetName] = subnet

	v4, v6, macStr, err := ipam.GetStaticAddressWithFamily("pod1.default", "pod1.default", "10.0.0.10", nil, subnetName, kubeovnv1.ProtocolIPv4, true)
	require.NoError(t, err)
	require.Equal(t, "10.0.0.10", v4)
	require.Empty(t, v6)
	require.NotEmpty(t, macStr)
	ip, err := NewIP("10.0.0.10")
	require.NoError(t, err)
	require.True(t, subnet.V4Using.Contains(ip))
	ip, err = NewIP("2001:db8::10")
	require.NoError(t, err)
	require.False(t, subnet.V6Using.Contains(ip))

	v4, v6, macStr, err = ipam.GetStaticAddressWithFamily("pod2.default", "pod2.default", "2001:db8::10", nil, subnetName, kubeovnv1.ProtocolIPv6, true)
	require.NoError(t, err)
	require.Empty(t, v4)
	require.Equal(t, "2001:db8::10", v6)
	require.NotEmpty(t, macStr)
	ip, err = NewIP("10.0.0.10")
	require.NoError(t, err)
	require.True(t, subnet.V4Using.Contains(ip))
	ip, err = NewIP("2001:db8::10")
	require.NoError(t, err)
	require.True(t, subnet.V6Using.Contains(ip))

	_, _, _, err = ipam.GetStaticAddressWithFamily("pod3.default", "pod3.default", "2001:db8::11", nil, subnetName, kubeovnv1.ProtocolIPv4, true)
	require.ErrorIs(t, err, ErrInvalidIPFamily)
	ip, err = NewIP("2001:db8::11")
	require.NoError(t, err)
	require.False(t, subnet.V6Using.Contains(ip))

	_, _, _, err = ipam.GetStaticAddressWithFamily("pod3.default", "pod3.default", "10.0.0.11,2001:db8::11", nil, subnetName, kubeovnv1.ProtocolIPv4, true)
	require.ErrorIs(t, err, ErrInvalidIPFamily)
	ip, err = NewIP("10.0.0.11")
	require.NoError(t, err)
	require.False(t, subnet.V4Using.Contains(ip))
	ip, err = NewIP("2001:db8::11")
	require.NoError(t, err)
	require.False(t, subnet.V6Using.Contains(ip))

	_, _, _, err = ipam.GetStaticAddressWithFamily("pod3.default", "pod3.default", "not-an-ip", nil, subnetName, kubeovnv1.ProtocolIPv4, true)
	require.Error(t, err)
	require.Contains(t, err.Error(), `invalid IP address "not-an-ip"`)
	require.NotErrorIs(t, err, ErrInvalidIPFamily)

	v4, v6, macStr, err = ipam.GetStaticAddressWithFamily("pod4.default", "pod4.default", "10.0.0.11", nil, subnetName, "", true)
	require.NoError(t, err)
	require.Equal(t, "10.0.0.11", v4)
	require.Equal(t, "2001:db8::1", v6)
	require.NotEmpty(t, macStr)
	ip, err = NewIP("10.0.0.11")
	require.NoError(t, err)
	require.True(t, subnet.V4Using.Contains(ip))
	ip, err = NewIP("2001:db8::1")
	require.NoError(t, err)
	require.True(t, subnet.V6Using.Contains(ip))
}

func TestGetStaticAddressDualStackPreserveCounters(t *testing.T) {
	t.Run("ReplaceV4PreserveV6", func(t *testing.T) {
		testIPAMStaticAddressPreservesOtherFamily(t, kubeovnv1.ProtocolIPv4)
	})
	t.Run("ReplaceV6PreserveV4", func(t *testing.T) {
		testIPAMStaticAddressPreservesOtherFamily(t, kubeovnv1.ProtocolIPv6)
	})
	t.Run("ReplaceV4PreserveV6RandomExhaustion", func(t *testing.T) {
		testIPAMPreservedAddressIsNotReissued(t, kubeovnv1.ProtocolIPv6)
	})
	t.Run("ReplaceV6PreserveV4RandomExhaustion", func(t *testing.T) {
		testIPAMPreservedAddressIsNotReissued(t, kubeovnv1.ProtocolIPv4)
	})
}

func testIPAMStaticAddressPreservesOtherFamily(t *testing.T, replacedFamily string) {
	ipam := NewIPAM()
	subnetName := "dualPreserveSubnet"
	subnet, err := NewSubnet(subnetName, "10.0.0.0/30,2001:db8::/125", nil)
	require.NoError(t, err)
	ipam.Subnets[subnetName] = subnet
	podName := "pod1.default"
	oldV4, oldV6 := "10.0.0.1", "2001:db8::1"
	newV4, newV6 := oldV4, "2001:db8::2"
	if replacedFamily == kubeovnv1.ProtocolIPv4 {
		newV4, newV6 = "10.0.0.2", oldV6
	}

	_, _, oldMAC, err := ipam.GetStaticAddress(podName, podName, oldV4+","+oldV6, nil, subnetName, true)
	require.NoError(t, err)
	v4, v6, newMAC, err := ipam.GetStaticAddress(podName, podName, newV4+","+newV6, nil, subnetName, true)
	require.NoError(t, err)
	require.Equal(t, newV4, v4)
	require.Equal(t, newV6, v6)
	require.Equal(t, oldMAC, newMAC)

	preserved, err := NewIP(oldV4)
	require.NoError(t, err)
	replaced, err := NewIP(oldV6)
	require.NoError(t, err)
	preservedFamily := kubeovnv1.ProtocolIPv4
	if replacedFamily == kubeovnv1.ProtocolIPv4 {
		preserved, err = NewIP(oldV6)
		require.NoError(t, err)
		replaced, err = NewIP(oldV4)
		require.NoError(t, err)
		preservedFamily = kubeovnv1.ProtocolIPv6
	}
	assertPreservedAddressViews(t, subnet, podName, podName, preserved, preservedFamily)
	if replacedFamily == kubeovnv1.ProtocolIPv4 {
		require.Empty(t, subnet.V4IPToPod[replaced.String()])
		require.False(t, subnet.V4Using.Contains(replaced))
		require.True(t, subnet.V4Available.Contains(replaced))
	} else {
		require.Empty(t, subnet.V6IPToPod[replaced.String()])
		require.False(t, subnet.V6Using.Contains(replaced))
		require.True(t, subnet.V6Available.Contains(replaced))
	}
}

func testIPAMPreservedAddressIsNotReissued(t *testing.T, preservedFamily string) {
	ipam := NewIPAM()
	subnetName := "dualPreserveSubnetExhaustion"
	subnet, err := NewSubnet(subnetName, "10.0.0.0/29,2001:db8::/125", nil)
	require.NoError(t, err)
	ipam.Subnets[subnetName] = subnet
	podName := "pod1.default"
	initial := "10.0.0.1,2001:db8::1"
	replacement := "10.0.0.2,2001:db8::1"
	family := kubeovnv1.ProtocolIPv6
	preserved := "2001:db8::1"
	if preservedFamily == kubeovnv1.ProtocolIPv4 {
		replacement = "10.0.0.1,2001:db8::2"
		family = kubeovnv1.ProtocolIPv4
		preserved = "10.0.0.1"
	}
	_, _, _, err = ipam.GetStaticAddress(podName, podName, initial, nil, subnetName, true)
	require.NoError(t, err)
	_, _, _, err = ipam.GetStaticAddress(podName, podName, replacement, nil, subnetName, true)
	require.NoError(t, err)

	for i := 2; i <= 6; i++ {
		pod := fmt.Sprintf("pod%d.default", i)
		v4, v6, _, err := ipam.GetRandomAddressWithFamily(pod, pod, nil, subnetName, "", family, nil, true)
		require.NoError(t, err, "pod %s should get an address before exhaustion", pod)
		require.NotEqual(t, preserved, v4+v6, "pod %s received the preserved address", pod)
	}
	v4, v6, _, err := ipam.GetRandomAddressWithFamily("pod7.default", "pod7.default", nil, subnetName, "", family, nil, true)
	require.ErrorIs(t, err, ErrNoAvailable, "pool exhausted: allocation must not recycle %s (got %s%s)", preserved, v4, v6)
}

func TestCheckAndAppendIpsForDual(t *testing.T) {
	ipam := NewIPAM()
	dualExcludeIps := []string{
		"10.0.0.2", "10.0.0.4", "10.0.0.100",
		"10.0.0.252", "10.0.0.253", "10.0.0.254",
		"2001:db8::2", "2001:db8::4", "2001:db8::100",
		"2001:db8::252", "2001:db8::253", "2001:db8::254",
	}
	dualSubnetName := "dualSubnet1"
	dualSubnet, err := NewSubnet(dualSubnetName, "10.0.0.0/24,2001:db8::/64", dualExcludeIps)
	require.NoError(t, err)
	require.NotNil(t, dualSubnet)
	ipam.Subnets[dualSubnetName] = dualSubnet
	// test only v4 ip
	v4PodName := "pod1.default"
	v4NicName := "pod1.default"
	var onlyV4Ips []IP
	onlyV4Ips = append(onlyV4Ips, IP(net.ParseIP("10.0.0.1")))
	mac := "00:00:00:00:00:01"
	newIps, err := checkAndAppendIpsForDual(onlyV4Ips, mac, v4PodName, v4NicName, dualSubnet, true)
	require.NoError(t, err)
	require.Len(t, newIps, 2)
	require.Contains(t, newIps[0].String(), "10.0.0.1")
	require.Contains(t, newIps[1].String(), "2001:db8::1")
	// test only v6 ip
	v6PodName := "pod2.default"
	v6NicName := "pod2.default"
	var onlyV6Ips []IP
	onlyV6Ips = append(onlyV6Ips, IP(net.ParseIP("2001:db8::1")))
	mac = "00:00:00:00:00:02"
	newIps, err = checkAndAppendIpsForDual(onlyV6Ips, mac, v6PodName, v6NicName, dualSubnet, true)
	require.NoError(t, err)
	require.Len(t, newIps, 2)
	require.Contains(t, newIps[0].String(), "10.0.0.1")
	require.Contains(t, newIps[1].String(), "2001:db8::1")
	// test mac conflict
	v4PodName = "pod3.default"
	v4NicName = "pod3.default"
	var v4Ips []IP
	v4Ips = append(v4Ips, IP(net.ParseIP("10.0.0.3")))
	mac = "00:00:00:00:00:01"
	newIps, err = checkAndAppendIpsForDual(v4Ips, mac, v4PodName, v4NicName, dualSubnet, true)
	require.Error(t, err)
	require.Len(t, newIps, 0)
}

func TestReleaseAddressByPod(t *testing.T) {
	ipam := NewIPAM()
	// test v4 subnet
	v4ExcludeIps := []string{
		"10.0.0.2", "10.0.0.4", "10.0.0.100",
		"10.0.0.252", "10.0.0.253", "10.0.0.254",
	}
	v4SubnetName := "v4Subnet"
	v4Subnet, err := NewSubnet(v4SubnetName, "10.0.0.0/24", v4ExcludeIps)
	require.NoError(t, err)
	require.NotNil(t, v4Subnet)
	ipam.Subnets[v4SubnetName] = v4Subnet
	v4PodName := "pod1.default"
	v4NicName := "pod1.default"
	var mac *string
	v4, v6, macStr, err := ipam.GetRandomAddress(v4PodName, v4NicName, mac, v4SubnetName, "", nil, true)
	require.NoError(t, err)
	require.Equal(t, "10.0.0.1", v4)
	require.Empty(t, v6)
	require.NotEmpty(t, macStr)
	require.Equal(t, 1, v4Subnet.V4Using.Len())
	ipam.ReleaseAddressByPod(v4PodName, v4SubnetName)
	require.Equal(t, 0, v4Subnet.V4Using.Len())

	// test v6 subnet
	v6ExcludeIps := []string{
		"2001:db8::2", "2001:db8::4", "2001:db8::100",
		"2001:db8::252", "2001:db8::253", "2001:db8::254",
	}
	v6SubnetName := "v6Subnet"
	v6Subnet, err := NewSubnet("v6Subnet", "2001:db8::/64", v6ExcludeIps)
	require.NoError(t, err)
	require.NotNil(t, v6Subnet)
	ipam.Subnets[v6SubnetName] = v6Subnet
	v6PodName := "pod2.default"
	v6NicName := "pod2.default"
	v4, v6, macStr, err = ipam.GetRandomAddress(v6PodName, v6NicName, mac, v6SubnetName, "", nil, true)
	require.NoError(t, err)
	require.Empty(t, v4)
	require.Equal(t, "2001:db8::1", v6)
	require.NotEmpty(t, macStr)
	require.Equal(t, 1, v6Subnet.V6Using.Len())
	ipam.ReleaseAddressByPod(v6PodName, "v6Subnet")
	require.Equal(t, 0, v6Subnet.V6Using.Len())

	// test dual stack subnet
	dualExcludeIps := []string{
		"10.0.0.2", "10.0.0.4", "10.0.0.100",
		"10.0.0.252", "10.0.0.253", "10.0.0.254",
		"2001:db8::2", "2001:db8::4", "2001:db8::100",
		"2001:db8::252", "2001:db8::253", "2001:db8::254",
	}
	dualSubnetName := "dualSubnet"
	dualSubnet, err := NewSubnet(dualSubnetName, "10.0.0.0/24,2001:db8::/64", dualExcludeIps)
	require.NoError(t, err)
	require.NotNil(t, dualSubnet)
	ipam.Subnets[dualSubnetName] = dualSubnet
	dualPodName := "pod3.default"
	dualNicName := "pod3.default"
	v4, v6, macStr, err = ipam.GetRandomAddress(dualPodName, dualNicName, mac, dualSubnetName, "", nil, true)
	require.NoError(t, err)
	require.Equal(t, "10.0.0.1", v4)
	require.Equal(t, "2001:db8::1", v6)
	require.NotEmpty(t, macStr)
	require.Equal(t, 1, dualSubnet.V4Using.Len())
	require.Equal(t, 1, dualSubnet.V6Using.Len())
	ipam.ReleaseAddressByPod(dualPodName, dualSubnetName)
	require.Equal(t, 0, dualSubnet.V4Using.Len())
	require.Equal(t, 0, dualSubnet.V6Using.Len())
}

func TestReleaseOwnedAddressByNicIfMatches(t *testing.T) {
	ipam := NewIPAM()
	const subnetName = "subnet"
	require.NoError(t, ipam.AddOrUpdateSubnet(subnetName, "192.0.2.0/24", "192.0.2.1", nil))

	podName := "default/vm"
	nicName := "vm.default.nad-a.default.ovn.pod34a0261db67"
	v4, _, mac, err := ipam.GetRandomAddress(podName, nicName, nil, subnetName, "", nil, true)
	require.NoError(t, err)
	require.NotEmpty(t, mac)

	require.False(t, ipam.ReleaseOwnedAddressByNicIfMatches(podName, nicName, subnetName, "192.0.2.99", "", mac))
	_, _, _, found := ipam.GetPodAddressByNic(podName, nicName, subnetName)
	require.True(t, found)
	require.False(t, ipam.ReleaseOwnedAddressByNicIfMatches(podName, nicName, "missing", v4, "", mac))
	require.False(t, ipam.ReleaseOwnedAddressByNicIfMatches(podName, nicName, subnetName, "", "", ""))
	require.True(t, ipam.ReleaseOwnedAddressByNicIfMatches(podName, nicName, subnetName, v4, "", mac))
	_, _, _, found = ipam.GetPodAddressByNic(podName, nicName, subnetName)
	require.False(t, found)
}

func TestReleaseOwnedAddressByNicMatchesBothFamilies(t *testing.T) {
	ipam := NewIPAM()
	const subnet, owner, nic = "subnet", "default/vm", "vm.default"
	require.NoError(t, ipam.AddOrUpdateSubnet(subnet, "192.0.2.0/24,2001:db8::/64", "192.0.2.1,2001:db8::1", nil))
	v4, v6, mac, err := ipam.GetStaticAddress(owner, nic, "192.0.2.2,2001:db8::2", nil, subnet, true)
	require.NoError(t, err)

	require.False(t, ipam.ReleaseOwnedAddressByNicIfMatches(owner, nic, subnet, v4, "", mac))
	gotV4, gotV6, _, found := ipam.GetPodAddressByNic(owner, nic, subnet)
	require.True(t, found)
	require.Equal(t, v4, gotV4)
	require.Equal(t, v6, gotV6)
	require.True(t, ipam.ReleaseOwnedAddressByNicIfMatches(owner, nic, subnet, v4, "2001:0db8:0:0:0:0:0:2", mac))
	_, _, _, found = ipam.GetPodAddressByNic(owner, nic, subnet)
	require.False(t, found)
}

func TestReleaseOwnedAddressByNicPreservesSharedAllocation(t *testing.T) {
	const subnet, address, mac = "subnet", "192.0.2.2", "02:00:00:00:00:02"
	for _, tc := range []struct {
		name, firstNIC, secondNIC string
		firstToRelease            int
	}{
		{name: "source goes first", firstNIC: "source-port", secondNIC: "target-port"},
		{name: "target goes first", firstNIC: "source-port", secondNIC: "target-port", firstToRelease: 1},
		{name: "owners share the NIC", firstNIC: "shared-port", secondNIC: "shared-port", firstToRelease: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			allocator := NewIPAM()
			require.NoError(t, allocator.AddOrUpdateSubnet(subnet, "192.0.2.0/24", "192.0.2.1", nil))
			pods := [2]string{"default/source", "default/target"}
			nics := [2]string{tc.firstNIC, tc.secondNIC}
			for i, pod := range pods {
				_, _, _, err := allocator.GetStaticAddress(pod, nics[i], address, new(mac), subnet, false)
				require.NoError(t, err)
			}
			first, second := tc.firstToRelease, 1-tc.firstToRelease
			require.True(t, allocator.ReleaseOwnedAddressByNicIfMatches(pods[first], nics[first], subnet, address, "", mac))
			require.False(t, allocator.ReleaseOwnedAddressByNicIfMatches(pods[first], nics[first], subnet, address, "", mac))
			_, _, _, found := allocator.GetPodAddressByNic(pods[first], nics[first], subnet)
			require.False(t, found)
			v4, _, gotMAC, found := allocator.GetPodAddressByNic(pods[second], nics[second], subnet)
			require.True(t, found)
			require.Equal(t, address, v4)
			require.Equal(t, mac, gotMAC)
			require.Equal(t, pods[second], allocator.Subnets[subnet].MacToPod[mac])
			require.True(t, allocator.ReleaseOwnedAddressByNicIfMatches(pods[second], nics[second], subnet, address, "", mac))
			_, _, _, err := allocator.GetStaticAddress("default/next", "next-port", address, new(mac), subnet, true)
			require.NoError(t, err)
		})
	}
}

func TestReleaseOwnedAddressByNicKeepsOtherFamilyOnSharedNIC(t *testing.T) {
	const subnet, nic, v4, v6, mac = "subnet", "shared-port", "192.0.2.2", "2001:db8::2", "02:00:00:00:00:02"
	allocator := NewIPAM()
	require.NoError(t, allocator.AddOrUpdateSubnet(subnet, "192.0.2.0/24,2001:db8::/64", "192.0.2.1,2001:db8::1", nil))
	_, _, _, err := allocator.GetStaticAddress("default/source", nic, v4+","+v6, new(mac), subnet, true)
	require.NoError(t, err)
	_, _, _, err = allocator.GetStaticAddressWithFamily("default/target", nic, v4, new(mac), subnet, kubeovnv1.ProtocolIPv4, false)
	require.NoError(t, err)

	require.True(t, allocator.ReleaseOwnedAddressByNicIfMatches("default/target", nic, subnet, v4, "", mac))
	gotV4, gotV6, gotMAC, ok := allocator.GetPodAddressByNic("default/source", nic, subnet)
	require.True(t, ok)
	require.Equal(t, v4, gotV4)
	require.Equal(t, v6, gotV6)
	require.Equal(t, mac, gotMAC)
	require.True(t, allocator.ReleaseOwnedAddressByNicIfMatches("default/source", nic, subnet, v4, v6, mac))
}

func TestReleaseOwnedAddressByNicKeepsOtherNICsMAC(t *testing.T) {
	const subnet, owner, mac = "subnet", "default/vm", "02:00:00:00:00:02"
	allocator := NewIPAM()
	require.NoError(t, allocator.AddOrUpdateSubnet(subnet, "192.0.2.0/24", "192.0.2.1", nil))
	_, _, _, err := allocator.GetStaticAddress(owner, "old-port", "192.0.2.2", new(mac), subnet, true)
	require.NoError(t, err)
	_, _, _, err = allocator.GetStaticAddress(owner, "kept-port", "192.0.2.3", new(mac), subnet, true)
	require.NoError(t, err)

	require.True(t, allocator.ReleaseOwnedAddressByNicIfMatches(owner, "old-port", subnet, "192.0.2.2", "", mac))
	require.Equal(t, owner, allocator.Subnets[subnet].MacToPod[mac])
	require.True(t, allocator.ReleaseOwnedAddressByNicIfMatches(owner, "kept-port", subnet, "192.0.2.3", "", mac))
	require.NotContains(t, allocator.Subnets[subnet].MacToPod, mac)
}

func TestReleaseOwnedAddressByNicKeepsMACUsedByDifferentIP(t *testing.T) {
	const subnet, mac = "subnet", "02:00:00:00:00:11"
	allocator := NewIPAM()
	require.NoError(t, allocator.AddOrUpdateSubnet(subnet, "192.0.2.0/24", "192.0.2.1", nil))
	_, _, _, err := allocator.GetStaticAddress("default/retained", "retained", "192.0.2.3", new(mac), subnet, false)
	require.NoError(t, err)
	_, _, _, err = allocator.GetStaticAddress("default/deleted", "deleted", "192.0.2.2", new(mac), subnet, false)
	require.NoError(t, err)
	_, _, _, err = allocator.GetStaticAddress("default/sharing-ip", "sharing-ip", "192.0.2.2", new("02:00:00:00:00:22"), subnet, false)
	require.NoError(t, err)

	require.True(t, allocator.ReleaseOwnedAddressByNicIfMatches("default/deleted", "deleted", subnet, "192.0.2.2", "", mac))
	_, _, _, err = allocator.GetStaticAddress("default/new", "new", "192.0.2.4", new(mac), subnet, true)
	require.ErrorIs(t, err, ErrConflict)
	require.Equal(t, "default/retained", allocator.Subnets[subnet].MacToPod[mac])
}

func TestReleaseOwnedAddressByNicKeepsMACWithoutSharedIP(t *testing.T) {
	const subnet, mac = "subnet", "02:00:00:00:00:11"
	allocator := NewIPAM()
	require.NoError(t, allocator.AddOrUpdateSubnet(subnet, "192.0.2.0/24", "192.0.2.1", nil))
	_, _, _, err := allocator.GetStaticAddress("retained", "retained", "192.0.2.2", new(mac), subnet, false)
	require.NoError(t, err)
	_, _, _, err = allocator.GetStaticAddress("deleted", "deleted", "192.0.2.3", new(mac), subnet, false)
	require.NoError(t, err)

	require.True(t, allocator.ReleaseOwnedAddressByNicIfMatches("deleted", "deleted", subnet, "192.0.2.3", "", mac))
	_, _, _, err = allocator.GetStaticAddress("new", "new", "192.0.2.4", new(mac), subnet, true)
	require.ErrorIs(t, err, ErrConflict)
	require.True(t, allocator.ReleaseOwnedAddressByNicIfMatches("retained", "retained", subnet, "192.0.2.2", "", mac))
	_, _, _, err = allocator.GetStaticAddress("new", "new", "192.0.2.4", new(mac), subnet, true)
	require.NoError(t, err)
}

func TestReleaseOwnedMACOnlyNICPreservesRemainingOwner(t *testing.T) {
	for _, tc := range []struct {
		name, firstNIC, secondNIC string
		deleteFirst               bool
	}{
		{name: "separate NICs first owner", firstNIC: "first", secondNIC: "second", deleteFirst: true},
		{name: "separate NICs second owner", firstNIC: "first", secondNIC: "second"},
		{name: "same NIC first owner", firstNIC: "shared", secondNIC: "shared", deleteFirst: true},
		{name: "same NIC second owner", firstNIC: "shared", secondNIC: "shared"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const subnet, mac = "subnet", "02:00:00:00:00:11"
			allocator := NewIPAM()
			require.NoError(t, allocator.AddOrUpdateSubnet(subnet, "", "", nil))
			_, _, _, err := allocator.GetStaticAddress("first", tc.firstNIC, "", new(mac), subnet, false)
			require.NoError(t, err)
			_, _, _, err = allocator.GetStaticAddress("second", tc.secondNIC, "", new(mac), subnet, false)
			require.NoError(t, err)
			// A conflicting request for an existing NIC must not create a third owner.
			_, _, _, err = allocator.GetStaticAddress("conflict", tc.secondNIC, "", new(mac), subnet, true)
			require.ErrorIs(t, err, ErrConflict)
			require.NotContains(t, allocator.Subnets[subnet].PodToNicList, "conflict")
			deleted, retained := "second", "first"
			deletedNIC, retainedNIC := tc.secondNIC, tc.firstNIC
			if tc.deleteFirst {
				deleted, retained = retained, deleted
				deletedNIC, retainedNIC = retainedNIC, deletedNIC
			}
			require.True(t, allocator.ReleaseOwnedAddressByNicIfMatches(deleted, deletedNIC, subnet, "", "", mac))
			_, _, gotMAC, found := allocator.GetPodAddressByNic(retained, retainedNIC, subnet)
			require.True(t, found)
			require.Equal(t, mac, gotMAC)
			require.Equal(t, retained, allocator.Subnets[subnet].MacToPod[mac])
			require.True(t, allocator.ReleaseOwnedAddressByNicIfMatches(retained, retainedNIC, subnet, "", "", mac))
			require.NotContains(t, allocator.Subnets[subnet].MacToPod, mac)
		})
	}
}

func TestMacOnlySubnet(t *testing.T) {
	ipam := NewIPAM()
	macOnlySubnetName := "macOnlySubnet"

	// Registering a subnet with an empty CIDR creates a mac-only subnet entry. This is
	// what keeps the GC (checkIPOwnerExists) from cleaning mac-only IP/LSP resources.
	err := ipam.AddOrUpdateSubnet(macOnlySubnetName, "", "", nil)
	require.NoError(t, err)
	subnet, ok := ipam.Subnets[macOnlySubnetName]
	require.True(t, ok)
	require.Equal(t, kubeovnv1.ProtocolMac, subnet.Protocol)
	require.Nil(t, subnet.V4CIDR)
	require.Nil(t, subnet.V6CIDR)

	// Re-registering an existing mac-only subnet is an idempotent no-op.
	err = ipam.AddOrUpdateSubnet(macOnlySubnetName, "", "", nil)
	require.NoError(t, err)

	// A random MAC is allocated, with no IP.
	podName := "pod1.default"
	nicName := "pod1.default"
	var mac *string
	v4, v6, macStr, err := ipam.GetRandomAddress(podName, nicName, mac, macOnlySubnetName, "", nil, true)
	require.NoError(t, err)
	require.Empty(t, v4)
	require.Empty(t, v6)
	require.NotEmpty(t, macStr)
	_, err = net.ParseMAC(macStr)
	require.NoError(t, err)

	// Allocation is idempotent per NIC: the same pod/NIC keeps the same MAC (no churn
	// on retries).
	v4, v6, macStr2, err := ipam.GetRandomAddress(podName, nicName, mac, macOnlySubnetName, "", nil, true)
	require.NoError(t, err)
	require.Empty(t, v4)
	require.Empty(t, v6)
	require.Equal(t, macStr, macStr2)

	// The MAC is tracked so the NIC is associated with the pod (required for release).
	require.Equal(t, macStr, subnet.NicToMac[nicName])
	require.Equal(t, podName, subnet.MacToPod[macStr])
	require.Contains(t, subnet.PodToNicList[podName], nicName)

	// Releasing the pod cleans up the MAC (no leak).
	ipam.ReleaseAddressByPod(podName, macOnlySubnetName)
	require.Empty(t, subnet.NicToMac[nicName])
	_, ok = subnet.MacToPod[macStr]
	require.False(t, ok)
	require.NotContains(t, subnet.PodToNicList[podName], nicName)

	// A static MAC is honored.
	staticMac := "00:11:22:33:44:55"
	staticPod := "pod2.default"
	staticNic := "pod2.default"
	v4, v6, macStr, err = ipam.GetRandomAddress(staticPod, staticNic, &staticMac, macOnlySubnetName, "", nil, true)
	require.NoError(t, err)
	require.Empty(t, v4)
	require.Empty(t, v6)
	require.Equal(t, staticMac, macStr)

	// Requesting the same static MAC for a different pod conflicts.
	_, _, _, err = ipam.GetRandomAddress("pod3.default", "pod3.default", &staticMac, macOnlySubnetName, "", nil, true)
	require.ErrorIs(t, err, ErrConflict)

	// Requesting the same static MAC for the same pod/NIC is idempotent.
	_, _, macStr, err = ipam.GetRandomAddress(staticPod, staticNic, &staticMac, macOnlySubnetName, "", nil, true)
	require.NoError(t, err)
	require.Equal(t, staticMac, macStr)

	// Allocating from an unregistered mac-only subnet fails (the controller must
	// register the subnet first).
	_, _, _, err = ipam.GetRandomAddress(podName, nicName, mac, "unregistered", "", nil, true)
	require.ErrorIs(t, err, ErrNoSubnet)
}

func TestMacOnlySubnetGetStaticAddress(t *testing.T) {
	ipam := NewIPAM()
	macOnlySubnetName := "macOnlySubnet"
	err := ipam.AddOrUpdateSubnet(macOnlySubnetName, "", "", nil)
	require.NoError(t, err)
	subnet := ipam.Subnets[macOnlySubnetName]

	// Recovering a mac-only IP CR on init passes an empty IP and the recorded MAC.
	// GetStaticAddress must register the MAC (instead of failing on the empty IP) so
	// the address is tracked in IPAM.
	staticMac := "00:11:22:33:44:55"
	podName := "pod1.default"
	nicName := "pod1.default"
	v4, v6, macStr, err := ipam.GetStaticAddress(podName, nicName, "", &staticMac, macOnlySubnetName, true)
	require.NoError(t, err)
	require.Empty(t, v4)
	require.Empty(t, v6)
	require.Equal(t, staticMac, macStr)
	require.Equal(t, staticMac, subnet.NicToMac[nicName])
	require.Equal(t, podName, subnet.MacToPod[staticMac])

	// Re-registering the same pod/NIC/MAC is idempotent.
	_, _, macStr, err = ipam.GetStaticAddress(podName, nicName, "", &staticMac, macOnlySubnetName, true)
	require.NoError(t, err)
	require.Equal(t, staticMac, macStr)

	// An empty IP with no requested MAC still gets a random MAC registered.
	v4, v6, macStr, err = ipam.GetStaticAddress("pod2.default", "pod2.default", "", nil, macOnlySubnetName, true)
	require.NoError(t, err)
	require.Empty(t, v4)
	require.Empty(t, v6)
	require.NotEmpty(t, macStr)
	_, err = net.ParseMAC(macStr)
	require.NoError(t, err)

	// The empty-IP fast path only applies to mac-only subnets: an empty IP on a
	// regular subnet still fails as before.
	v4SubnetName := "v4Subnet"
	err = ipam.AddOrUpdateSubnet(v4SubnetName, "10.0.0.0/24", "10.0.0.1", nil)
	require.NoError(t, err)
	_, _, _, err = ipam.GetStaticAddress("pod3.default", "pod3.default", "", &staticMac, v4SubnetName, true)
	require.Error(t, err)
}

func TestMacOnlySubnetCannotStripCIDR(t *testing.T) {
	ipam := NewIPAM()
	subnetName := "v4Subnet"
	err := ipam.AddOrUpdateSubnet(subnetName, "10.0.0.0/24", "10.0.0.1", nil)
	require.NoError(t, err)

	// Converting an existing IP subnet to mac-only (stripping its CIDR) is invalid.
	err = ipam.AddOrUpdateSubnet(subnetName, "", "", nil)
	require.ErrorIs(t, err, ErrInvalidCIDR)
	require.Equal(t, kubeovnv1.ProtocolIPv4, ipam.Subnets[subnetName].Protocol)
}

func TestDeleteSubnet(t *testing.T) {
	ipam := NewIPAM()
	// new v4 subnet
	v4ExcludeIps := []string{
		"10.0.0.2", "10.0.0.4", "10.0.0.100",
		"10.0.0.252", "10.0.0.253", "10.0.0.254",
	}
	v4SubnetName := "v4Subnet"
	v4Subnet, err := NewSubnet(v4SubnetName, "10.0.0.0/24", v4ExcludeIps)
	require.NoError(t, err)
	require.NotNil(t, v4Subnet)
	ipam.Subnets[v4SubnetName] = v4Subnet

	// new v6 subnet
	v6ExcludeIps := []string{
		"2001:db8::2", "2001:db8::4", "2001:db8::100",
		"2001:db8::252", "2001:db8::253", "2001:db8::254",
	}
	v6SubnetName := "v6Subnet"
	v6Subnet, err := NewSubnet("v6Subnet", "2001:db8::/64", v6ExcludeIps)
	require.NoError(t, err)
	require.NotNil(t, v6Subnet)
	ipam.Subnets[v6SubnetName] = v6Subnet

	// new dual stack subnet
	dualExcludeIps := []string{
		"10.0.0.2", "10.0.0.4", "10.0.0.100",
		"10.0.0.252", "10.0.0.253", "10.0.0.254",
		"2001:db8::2", "2001:db8::4", "2001:db8::100",
		"2001:db8::252", "2001:db8::253", "2001:db8::254",
	}
	dualSubnetName := "dualSubnet"
	dualSubnet, err := NewSubnet(dualSubnetName, "10.0.0.0/24,2001:db8::/64", dualExcludeIps)
	require.NoError(t, err)
	require.NotNil(t, dualSubnet)
	ipam.Subnets[dualSubnetName] = dualSubnet

	// test delete subnet
	require.Len(t, ipam.Subnets, 3)
	ipam.DeleteSubnet(v4SubnetName)
	require.Len(t, ipam.Subnets, 2)
	ipam.DeleteSubnet(v6SubnetName)
	require.Len(t, ipam.Subnets, 1)
	ipam.DeleteSubnet(dualSubnetName)
	require.Len(t, ipam.Subnets, 0)
}

func TestGetPodAddress(t *testing.T) {
	ipam := NewIPAM()
	// test v4 subnet
	v4ExcludeIps := []string{
		"10.0.0.2", "10.0.0.4", "10.0.0.100",
		"10.0.0.252", "10.0.0.253", "10.0.0.254",
	}
	v4SubnetName := "v4Subnet"
	v4Subnet, err := NewSubnet(v4SubnetName, "10.0.0.0/24", v4ExcludeIps)
	require.NoError(t, err)
	require.NotNil(t, v4Subnet)
	ipam.Subnets[v4SubnetName] = v4Subnet
	v4PodName := "pod1.default"
	v4NicName := "pod1.default"
	var mac *string
	v4, v6, macStr, err := ipam.GetRandomAddress(v4PodName, v4NicName, mac, v4SubnetName, "", nil, true)
	require.NoError(t, err)
	require.Equal(t, "10.0.0.1", v4)
	require.Empty(t, v6)
	require.NotEmpty(t, macStr)
	addresses := ipam.GetPodAddress(v4PodName)
	require.Len(t, addresses, 1)

	// test v6 subnet
	v6ExcludeIps := []string{
		"2001:db8::2", "2001:db8::4", "2001:db8::100",
		"2001:db8::252", "2001:db8::253", "2001:db8::254",
	}
	v6SubnetName := "v6Subnet"
	v6Subnet, err := NewSubnet("v6Subnet", "2001:db8::/64", v6ExcludeIps)
	require.NoError(t, err)
	require.NotNil(t, v6Subnet)
	ipam.Subnets[v6SubnetName] = v6Subnet
	v6PodName := "pod2.default"
	v6NicName := "pod2.default"
	v4, v6, macStr, err = ipam.GetRandomAddress(v6PodName, v6NicName, mac, v6SubnetName, "", nil, true)
	require.NoError(t, err)
	require.Empty(t, v4)
	require.Equal(t, "2001:db8::1", v6)
	require.NotEmpty(t, macStr)
	v6Addresses := ipam.GetPodAddress(v6PodName)
	require.Len(t, v6Addresses, 1)

	// test dual stack subnet
	dualExcludeIps := []string{
		"10.0.0.2", "10.0.0.4", "10.0.0.100",
		"10.0.0.252", "10.0.0.253", "10.0.0.254",
		"2001:db8::2", "2001:db8::4", "2001:db8::100",
		"2001:db8::252", "2001:db8::253", "2001:db8::254",
	}
	dualSubnetName := "dualSubnet"
	dualSubnet, err := NewSubnet(dualSubnetName, "10.0.0.0/24,2001:db8::/64", dualExcludeIps)
	require.NoError(t, err)
	require.NotNil(t, dualSubnet)
	ipam.Subnets[dualSubnetName] = dualSubnet
	dualPodName := "pod3.default"
	dualNicName := "pod3.default"
	v4, v6, macStr, err = ipam.GetRandomAddress(dualPodName, dualNicName, mac, dualSubnetName, "", nil, true)
	require.NoError(t, err)
	require.Equal(t, "10.0.0.1", v4)
	require.Equal(t, "2001:db8::1", v6)
	require.NotEmpty(t, macStr)
	dualAddresses := ipam.GetPodAddress(dualPodName)
	require.Len(t, dualAddresses, 2)
}

func TestListSubnetAddressAllocations(t *testing.T) {
	ipam := NewIPAM()
	const subnetName = "subnet"
	require.NoError(t, ipam.AddOrUpdateSubnet(subnetName, "10.0.0.0/29", "10.0.0.1", nil))
	_, _, _, err := ipam.GetRandomAddress("pod-b", "nic-b", nil, subnetName, "", nil, true)
	require.NoError(t, err)
	_, _, _, err = ipam.GetRandomAddress("pod-a", "nic-a", nil, subnetName, "", nil, true)
	require.NoError(t, err)

	allocations := ipam.ListSubnetAddressAllocations(subnetName)
	require.Len(t, allocations, 2)
	require.Equal(t, "pod-a", allocations[0].PodName)
	require.Equal(t, "nic-a", allocations[0].NICName)
	require.Equal(t, "10.0.0.2", allocations[0].V4)
	require.NotEmpty(t, allocations[0].MAC)
	require.Equal(t, "pod-b", allocations[1].PodName)
	require.Equal(t, "nic-b", allocations[1].NICName)
	require.Equal(t, "10.0.0.1", allocations[1].V4)
	require.NotEmpty(t, allocations[1].MAC)
	allocations = ipam.ListSubnetAddressAllocations("missing")
	require.Empty(t, allocations)
}

func TestContainAddress(t *testing.T) {
	ipam := NewIPAM()
	// test v4 subnet
	v4ExcludeIps := []string{
		"10.0.0.2", "10.0.0.4", "10.0.0.100",
		"10.0.0.252", "10.0.0.253", "10.0.0.254",
	}
	v4SubnetName := "v4Subnet"
	v4Subnet, err := NewSubnet(v4SubnetName, "10.0.0.0/24", v4ExcludeIps)
	require.NoError(t, err)
	require.NotNil(t, v4Subnet)
	ipam.Subnets[v4SubnetName] = v4Subnet
	v4PodName := "pod1.default"
	v4NicName := "pod1.default"
	var mac *string
	v4, v6, macStr, err := ipam.GetRandomAddress(v4PodName, v4NicName, mac, v4SubnetName, "", nil, true)
	require.NoError(t, err)
	require.Equal(t, "10.0.0.1", v4)
	require.Empty(t, v6)
	require.NotEmpty(t, macStr)
	isContained := ipam.ContainAddress(v4)
	require.True(t, isContained)
	notExistV4 := "10.0.0.10"
	isContained = ipam.ContainAddress(notExistV4)
	require.False(t, isContained)
	invalidV4 := "10.0.0.10.10"
	isContained = ipam.ContainAddress(invalidV4)
	require.False(t, isContained)

	// test v6 subnet
	v6ExcludeIps := []string{
		"2001:db8::2", "2001:db8::4", "2001:db8::100",
		"2001:db8::252", "2001:db8::253", "2001:db8::254",
	}
	v6SubnetName := "v6Subnet"
	v6Subnet, err := NewSubnet("v6Subnet", "2001:db8::/64", v6ExcludeIps)
	require.NoError(t, err)
	require.NotNil(t, v6Subnet)
	ipam.Subnets[v6SubnetName] = v6Subnet
	v6PodName := "pod2.default"
	v6NicName := "pod2.default"
	v4, v6, macStr, err = ipam.GetRandomAddress(v6PodName, v6NicName, mac, v6SubnetName, "", nil, true)
	require.NoError(t, err)
	require.Empty(t, v4)
	require.Equal(t, "2001:db8::1", v6)
	require.NotEmpty(t, macStr)
	isContained = ipam.ContainAddress(v6)
	require.True(t, isContained)
	notExistV6 := "2001:db8::10"
	isContained = ipam.ContainAddress(notExistV6)
	require.False(t, isContained)
	invalidV6 := "2001:db8::10.10"
	isContained = ipam.ContainAddress(invalidV6)
	require.False(t, isContained)

	// test dual stack subnet
	dualExcludeIps := []string{
		"10.10.0.2", "10.10.0.4", "10.10.0.100",
		"10.10.0.252", "10.10.0.253", "10.10.0.254",
		"2001:db88::2", "2001:db88::4", "2001:db88::100",
		"2001:db88::252", "2001:db88::253", "2001:db88::254",
	}
	dualSubnetName := "dualSubnet"
	dualSubnet, err := NewSubnet(dualSubnetName, "10.10.0.0/24,2001:db88::/64", dualExcludeIps)
	require.NoError(t, err)
	require.NotNil(t, dualSubnet)
	ipam.Subnets[dualSubnetName] = dualSubnet
	dualPodName := "pod3.default"
	dualNicName := "pod3.default"
	v4, v6, macStr, err = ipam.GetRandomAddress(dualPodName, dualNicName, mac, dualSubnetName, "", nil, true)
	require.NoError(t, err)
	require.Equal(t, "10.10.0.1", v4)
	require.Equal(t, "2001:db88::1", v6)
	require.NotEmpty(t, macStr)
	isContained = ipam.ContainAddress(v4)
	require.True(t, isContained)
	isContained = ipam.ContainAddress(v6)
	require.True(t, isContained)
	notExistDual := "10.10.0.10"
	isContained = ipam.ContainAddress(notExistDual)
	require.False(t, isContained)
	notExistDual = "2001:db88::10"
	isContained = ipam.ContainAddress(notExistDual)
	require.False(t, isContained)
	invalidDual := "10.10.0.10.10"
	isContained = ipam.ContainAddress(invalidDual)
	require.False(t, isContained)
}

func TestIsIPAssignedToOtherPod(t *testing.T) {
	ipam := NewIPAM()
	// test v4 subnet
	v4ExcludeIps := []string{
		"10.0.0.2", "10.0.0.4", "10.0.0.100",
		"10.0.0.252", "10.0.0.253", "10.0.0.254",
	}
	v4SubnetName := "v4Subnet"
	v4Subnet, err := NewSubnet(v4SubnetName, "10.0.0.0/24", v4ExcludeIps)
	require.NoError(t, err)
	require.NotNil(t, v4Subnet)
	ipam.Subnets[v4SubnetName] = v4Subnet
	v4PodName := "v4pod.default"
	v4NicName := "v4pod.default"
	var mac *string
	v4, _, _, err := ipam.GetRandomAddress(v4PodName, v4NicName, mac, v4SubnetName, "", nil, true)
	require.NoError(t, err)
	v4Pod2Name := "pod2.default"
	assignedPod, ok := ipam.IsIPAssignedToOtherPod(v4, v4SubnetName, v4Pod2Name)
	require.True(t, ok)
	require.Equal(t, v4PodName, assignedPod)
	notUsingV4 := "10.0.0.10"
	_, ok = ipam.IsIPAssignedToOtherPod(notUsingV4, v4SubnetName, v4Pod2Name)
	require.False(t, ok)

	// test v6 subnet
	v6ExcludeIps := []string{
		"2001:db8::2", "2001:db8::4", "2001:db8::100",
		"2001:db8::252", "2001:db8::253", "2001:db8::254",
	}
	v6SubnetName := "v6Subnet"
	v6Subnet, err := NewSubnet("v6Subnet", "2001:db8::/64", v6ExcludeIps)
	require.NoError(t, err)
	require.NotNil(t, v6Subnet)
	ipam.Subnets[v6SubnetName] = v6Subnet
	v6PodName := "v6pod.default"
	v6NicName := "v6pod.default"
	_, v6, _, err := ipam.GetRandomAddress(v6PodName, v6NicName, mac, v6SubnetName, "", nil, true)
	require.NoError(t, err)
	v6Pod2Name := "pod2.default"
	assignedPod, ok = ipam.IsIPAssignedToOtherPod(v6, v6SubnetName, v6Pod2Name)
	require.True(t, ok)
	require.Equal(t, v6PodName, assignedPod)
	notUsingV6 := "2001:db8::10"
	_, ok = ipam.IsIPAssignedToOtherPod(notUsingV6, v6SubnetName, v6Pod2Name)
	require.False(t, ok)

	// test dual stack subnet
	dualExcludeIps := []string{
		"10.10.0.2", "10.10.0.4", "10.10.0.100",
		"10.10.0.252", "10.10.0.253", "10.10.0.254",
		"2001:db88::2", "2001:db88::4", "2001:db88::100",
		"2001:db88::252", "2001:db88::253", "2001:db88::254",
	}
	dualSubnetName := "dualSubnet"
	dualSubnet, err := NewSubnet(dualSubnetName, "10.10.0.0/24,2001:db88::/64", dualExcludeIps)
	require.NoError(t, err)
	require.NotNil(t, dualSubnet)
	ipam.Subnets[dualSubnetName] = dualSubnet
	dualPodName := "dualpod.default"
	dualNicName := "dualpod.default"
	v4, v6, _, err = ipam.GetRandomAddress(dualPodName, dualNicName, mac, dualSubnetName, "", nil, true)
	require.NoError(t, err)
	dualPod2Name := "pod2.default"
	assignedPod, ok = ipam.IsIPAssignedToOtherPod(v4, dualSubnetName, dualPod2Name)
	require.True(t, ok)
	require.Equal(t, dualPodName, assignedPod)
	assignedPod, ok = ipam.IsIPAssignedToOtherPod(v6, dualSubnetName, dualPod2Name)
	require.True(t, ok)
	require.Equal(t, dualPodName, assignedPod)
	notUsingDualV4 := "10.10.0.10"
	_, ok = ipam.IsIPAssignedToOtherPod(notUsingDualV4, dualSubnetName, dualPod2Name)
	require.False(t, ok)
	notUsingDualV6 := "2001:db88::10"
	_, ok = ipam.IsIPAssignedToOtherPod(notUsingDualV6, dualSubnetName, dualPod2Name)
	require.False(t, ok)
	// test subnet not exist
	notExistSubnet := "notExistSubnet"
	_, ok = ipam.IsIPAssignedToOtherPod(v4, notExistSubnet, dualPod2Name)
	require.False(t, ok)
}

func TestIPAMAddOrUpdateSubnet(t *testing.T) {
	// test v4 subnet
	ipam := NewIPAM()
	v4ExcludeIps := []string{
		"10.0.0.2", "10.0.0.4", "10.0.0.100",
		"10.0.0.252", "10.0.0.253", "10.0.0.254",
	}
	v4SubnetName := "v4Subnet"
	ipv4CIDR := "10.0.0.0/24"
	v4Gw := "10.0.0.1"
	err := ipam.AddOrUpdateSubnet(v4SubnetName, ipv4CIDR, v4Gw, v4ExcludeIps)
	require.NoError(t, err)
	// test valid empty exclude ips
	v4ExcludeIps = []string{}
	err = ipam.AddOrUpdateSubnet(v4SubnetName, ipv4CIDR, v4Gw, v4ExcludeIps)
	require.NoError(t, err)
	// test valid empty gw
	v4Gw = ""
	err = ipam.AddOrUpdateSubnet(v4SubnetName, ipv4CIDR, v4Gw, v4ExcludeIps)
	require.NoError(t, err)
	// test invalid ipv4 cidr
	ipv4CIDR = "10.0.0./24"
	err = ipam.AddOrUpdateSubnet(v4SubnetName, ipv4CIDR, v4Gw, v4ExcludeIps)
	require.Equal(t, err, ErrInvalidCIDR)

	// test v6 subnet
	v6ExcludeIps := []string{
		"2001:db8::2", "2001:db8::4", "2001:db8::100",
		"2001:db8::252", "2001:db8::253", "2001:db8::254",
	}
	v6SubnetName := "v6Subnet"
	ipv6CIDR := "2001:db8::/64"
	v6Gw := "2001:db8::1"
	err = ipam.AddOrUpdateSubnet(v6SubnetName, ipv6CIDR, v6Gw, v6ExcludeIps)
	require.NoError(t, err)

	// test valid empty exclude ips
	v6ExcludeIps = []string{}
	err = ipam.AddOrUpdateSubnet(v6SubnetName, ipv6CIDR, v6Gw, v6ExcludeIps)
	require.NoError(t, err)

	// test valid empty gw
	v6Gw = ""
	err = ipam.AddOrUpdateSubnet(v6SubnetName, ipv6CIDR, v6Gw, v6ExcludeIps)
	require.NoError(t, err)

	// test invalid ipv6 cidr
	ipv6CIDR = "2001:g6::/64"
	err = ipam.AddOrUpdateSubnet(v6SubnetName, ipv6CIDR, v6Gw, v6ExcludeIps)
	require.Equal(t, err, ErrInvalidCIDR)

	// test dual stack subnet
	dualSubnetName := "dualSubnet"
	dualExcludeIps := []string{
		"10.0.0.2", "10.0.0.4", "10.0.0.100",
		"10.0.0.252", "10.0.0.253", "10.0.0.254",
		"2001:db8::2", "2001:db8::4", "2001:db8::100",
		"2001:db8::252", "2001:db8::253", "2001:db8::254",
	}
	cidr := "10.0.0.0/24,2001:db8::/64"
	gw := "10.0.0.1,2001:db8::1"
	err = ipam.AddOrUpdateSubnet(dualSubnetName, cidr, gw, dualExcludeIps)
	require.NoError(t, err)

	// test valid empty exclude ips
	dualExcludeIps = []string{}
	err = ipam.AddOrUpdateSubnet(dualSubnetName, cidr, gw, dualExcludeIps)
	require.NoError(t, err)

	// test invalid empty gw
	gw = ""
	err = ipam.AddOrUpdateSubnet(dualSubnetName, cidr, gw, dualExcludeIps)
	require.Error(t, err)

	// test invalid empty cidr
	cidr = ""
	err = ipam.AddOrUpdateSubnet(dualSubnetName, cidr, gw, dualExcludeIps)
	require.Error(t, err)
	// test invalid v4 cidr
	cidr = "10.0.0./24,2001:db8::/64"
	err = ipam.AddOrUpdateSubnet(dualSubnetName, cidr, gw, dualExcludeIps)
	require.Error(t, err)
	// test invalid v6 cidr
	cidr = "10.0.0./24,2001:db8::/64"
	err = ipam.AddOrUpdateSubnet(dualSubnetName, cidr, gw, dualExcludeIps)
	require.Error(t, err)
}

func TestIPAMAddOrUpdateIPPool(t *testing.T) {
	// test v4 subnet
	ipam := NewIPAM()
	v4ExcludeIps := []string{
		"10.0.0.2", "10.0.0.4", "10.0.0.100",
		"10.0.0.252", "10.0.0.253", "10.0.0.254",
	}
	v4SubnetName := "v4Subnet"
	ipv4CIDR := "10.0.0.0/24"
	v4Gw := "10.0.0.1"
	err := ipam.AddOrUpdateSubnet(v4SubnetName, ipv4CIDR, v4Gw, v4ExcludeIps)
	require.NoError(t, err)
	// create v4 pool in exist subnet
	v4PoolName := "v4Pool"
	v4PoolIPs := []string{"10.0.0.21", "10.0.0.41", "10.0.0.101"}
	err = ipam.AddOrUpdateIPPool(v4SubnetName, v4PoolName, v4PoolIPs)
	require.NoError(t, err)
	// create v4 pool in non-exist subnet
	nonExistSubnetName := "nonExistSubnet"
	v4PoolName = "v4Pool"
	err = ipam.AddOrUpdateIPPool(nonExistSubnetName, v4PoolName, v4PoolIPs)
	require.Error(t, err)

	// test v6 subnet
	v6ExcludeIps := []string{
		"2001:db8::2", "2001:db8::4", "2001:db8::100",
		"2001:db8::252", "2001:db8::253", "2001:db8::254",
	}
	v6SubnetName := "v6Subnet"
	ipv6CIDR := "2001:db8::/64"
	v6Gw := "2001:db8::1"
	err = ipam.AddOrUpdateSubnet(v6SubnetName, ipv6CIDR, v6Gw, v6ExcludeIps)
	require.NoError(t, err)
	// create v6 pool in exist subnet
	v6PoolName := "v6Pool"
	v6PoolIPs := []string{"2001:db8::21", "2001:db8::41", "2001:db8::101"}
	err = ipam.AddOrUpdateIPPool(v6SubnetName, v6PoolName, v6PoolIPs)
	require.NoError(t, err)
	// create v6 pool in non-exist subnet
	v6PoolName = "v6Pool"
	err = ipam.AddOrUpdateIPPool(nonExistSubnetName, v6PoolName, v6PoolIPs)
	require.Error(t, err)

	// test dual stack subnet
	dualSubnetName := "dualSubnet"
	dualExcludeIps := []string{
		"10.0.0.2", "10.0.0.4", "10.0.0.100",
		"10.0.0.252", "10.0.0.253", "10.0.0.254",
		"2001:db8::2", "2001:db8::4", "2001:db8::100",
		"2001:db8::252", "2001:db8::253", "2001:db8::254",
	}
	cidr := "10.0.0.0/24,2001:db8::/64"
	gw := "10.0.0.1,2001:db8::1"
	err = ipam.AddOrUpdateSubnet(dualSubnetName, cidr, gw, dualExcludeIps)
	require.NoError(t, err)
	dualPoolName := "dualPool"
	dualPoolIPs := []string{"10.0.0.21", "10.0.0.41", "2001:db8::21", "2001:db8::41"}
	err = ipam.AddOrUpdateIPPool(dualSubnetName, dualPoolName, dualPoolIPs)
	require.NoError(t, err)
	// create dual pool in non-exist subnet
	dualPoolName = "dualPool"
	err = ipam.AddOrUpdateIPPool(nonExistSubnetName, dualPoolName, dualPoolIPs)
	require.Error(t, err)
}

func TestIPAMAddOrUpdateSubnetWithIPPools(t *testing.T) {
	podName := "pod1.default"
	nicName := "pod1.default"

	// test v4 subnet
	ipam := NewIPAM()
	v4ExcludeIps := []string{
		"10.0.0.2", "10.0.0.4", "10.0.0.100",
		"10.0.0.252", "10.0.0.253", "10.0.0.254",
	}
	v4SubnetName := "v4Subnet"
	ipv4CIDR := "10.0.0.0/24"
	v4Gw := "10.0.0.1"
	err := ipam.AddOrUpdateSubnet(v4SubnetName, ipv4CIDR, v4Gw, v4ExcludeIps)
	require.NoError(t, err)
	// allocate random ip from subnet
	ipv4, _, _, err := ipam.GetRandomAddress(podName, nicName, nil, v4SubnetName, "", nil, true)
	require.NoError(t, err)
	// create v4 pool with the allocated ip
	v4PoolName := "v4Pool"
	v4PoolIPs := []string{ipv4}
	err = ipam.AddOrUpdateIPPool(v4SubnetName, v4PoolName, v4PoolIPs)
	require.NoError(t, err)
	require.Equal(t, ipv4, ipam.Subnets[v4SubnetName].IPPools[v4PoolName].V4Using.String())
	require.Equal(t, 0, ipam.Subnets[v4SubnetName].IPPools[v4PoolName].V4Free.Len())
	// update subnet
	v4ExcludeIps = append(v4ExcludeIps, "10.0.0.250")
	err = ipam.AddOrUpdateSubnet(v4SubnetName, ipv4CIDR, v4Gw, v4ExcludeIps)
	require.NoError(t, err)
	require.Equal(t, ipv4, ipam.Subnets[v4SubnetName].IPPools[v4PoolName].V4Using.String())
	require.Equal(t, 0, ipam.Subnets[v4SubnetName].IPPools[v4PoolName].V4Free.Len())

	// test v6 subnet
	v6ExcludeIps := []string{
		"2001:db8::2", "2001:db8::4", "2001:db8::100",
		"2001:db8::252", "2001:db8::253", "2001:db8::254",
	}
	v6SubnetName := "v6Subnet"
	ipv6CIDR := "2001:db8::/64"
	v6Gw := "2001:db8::1"
	err = ipam.AddOrUpdateSubnet(v6SubnetName, ipv6CIDR, v6Gw, v6ExcludeIps)
	require.NoError(t, err)
	// allocate random ip from subnet
	_, ipv6, _, err := ipam.GetRandomAddress(podName, nicName, nil, v6SubnetName, "", nil, true)
	require.NoError(t, err)
	// create v6 pool with the allocated ip
	v6PoolName := "v6Pool"
	v6PoolIPs := []string{ipv6}
	err = ipam.AddOrUpdateIPPool(v6SubnetName, v6PoolName, v6PoolIPs)
	require.NoError(t, err)
	require.Equal(t, ipv6, ipam.Subnets[v6SubnetName].IPPools[v6PoolName].V6Using.String())
	require.Equal(t, 0, ipam.Subnets[v6SubnetName].IPPools[v6PoolName].V6Free.Len())
	// update subnet
	v6ExcludeIps = append(v6ExcludeIps, "2001:db8::250")
	err = ipam.AddOrUpdateSubnet(v6SubnetName, ipv6CIDR, v6Gw, v6ExcludeIps)
	require.NoError(t, err)
	require.Equal(t, ipv6, ipam.Subnets[v6SubnetName].IPPools[v6PoolName].V6Using.String())
	require.Equal(t, 0, ipam.Subnets[v6SubnetName].IPPools[v6PoolName].V6Free.Len())

	// test dual stack subnet
	dualSubnetName := "dualSubnet"
	dualExcludeIps := []string{
		"10.0.0.2", "10.0.0.4", "10.0.0.100",
		"10.0.0.252", "10.0.0.253", "10.0.0.254",
		"2001:db8::2", "2001:db8::4", "2001:db8::100",
		"2001:db8::252", "2001:db8::253", "2001:db8::254",
	}
	cidr := "10.0.0.0/24,2001:db8::/64"
	gw := "10.0.0.1,2001:db8::1"
	err = ipam.AddOrUpdateSubnet(dualSubnetName, cidr, gw, dualExcludeIps)
	require.NoError(t, err)
	// allocate random ip from subnet
	ipv4, ipv6, _, err = ipam.GetRandomAddress(podName, nicName, nil, dualSubnetName, "", nil, true)
	require.NoError(t, err)
	// create dual-stack pool with the allocated ip
	dualPoolName := "dualPool"
	dualPoolIPs := []string{ipv4, ipv6}
	err = ipam.AddOrUpdateIPPool(dualSubnetName, dualPoolName, dualPoolIPs)
	require.NoError(t, err)
	require.Equal(t, ipv4, ipam.Subnets[v4SubnetName].IPPools[v4PoolName].V4Using.String())
	require.Equal(t, ipv6, ipam.Subnets[v6SubnetName].IPPools[v6PoolName].V6Using.String())
	require.Equal(t, 0, ipam.Subnets[v4SubnetName].IPPools[v4PoolName].V4Free.Len())
	require.Equal(t, 0, ipam.Subnets[v6SubnetName].IPPools[v6PoolName].V6Free.Len())
	// update subnet
	dualExcludeIps = append(dualExcludeIps, "10.0.0.250", "2001:db8::250")
	err = ipam.AddOrUpdateSubnet(dualSubnetName, cidr, gw, dualExcludeIps)
	require.NoError(t, err)
	require.Equal(t, ipv4, ipam.Subnets[v4SubnetName].IPPools[v4PoolName].V4Using.String())
	require.Equal(t, ipv6, ipam.Subnets[v6SubnetName].IPPools[v6PoolName].V6Using.String())
	require.Equal(t, 0, ipam.Subnets[v4SubnetName].IPPools[v4PoolName].V4Free.Len())
	require.Equal(t, 0, ipam.Subnets[v6SubnetName].IPPools[v6PoolName].V6Free.Len())
}

func TestIPAMRemoveIPPool(t *testing.T) {
	// test dual stack subnet
	ipam := NewIPAM()
	dualSubnetName := "dualSubnet"
	dualExcludeIps := []string{
		"10.0.0.2", "10.0.0.4", "10.0.0.100",
		"10.0.0.252", "10.0.0.253", "10.0.0.254",
		"2001:db8::2", "2001:db8::4", "2001:db8::100",
		"2001:db8::252", "2001:db8::253", "2001:db8::254",
	}
	cidr := "10.0.0.0/24,2001:db8::/64"
	gw := "10.0.0.1,2001:db8::1"
	err := ipam.AddOrUpdateSubnet(dualSubnetName, cidr, gw, dualExcludeIps)
	require.NoError(t, err)
	dualPoolName := "dualPool"
	dualPoolIPs := []string{"10.0.0.21", "10.0.0.41", "2001:db8::21", "2001:db8::41"}
	err = ipam.AddOrUpdateIPPool(dualSubnetName, dualPoolName, dualPoolIPs)
	require.NoError(t, err)
	// remove exist pool
	ipam.RemoveIPPool(dualSubnetName, dualPoolName)
	_, ok := ipam.Subnets[dualSubnetName].IPPools[dualPoolName]
	require.False(t, ok)

	// remove already exist pool
	ipam.RemoveIPPool(dualSubnetName, dualPoolName)
	_, ok = ipam.Subnets[dualSubnetName].IPPools[dualPoolName]
	require.False(t, ok)

	// remove non-exist pool
	nonExistPoolName := "nonExistPool"
	ipam.RemoveIPPool(dualSubnetName, nonExistPoolName)
}

func TestIPAMIPPoolStatistics(t *testing.T) {
	// test dual stack subnet
	ipam := NewIPAM()
	dualSubnetName := "dualSubnet"
	dualExcludeIps := []string{
		"10.0.0.2", "10.0.0.4", "10.0.0.100",
		"10.0.0.252", "10.0.0.253", "10.0.0.254",
		"2001:db8::2", "2001:db8::4", "2001:db8::100",
		"2001:db8::252", "2001:db8::253", "2001:db8::254",
	}
	cidr := "10.0.0.0/24,2001:db8::/64"
	gw := "10.0.0.1,2001:db8::1"
	err := ipam.AddOrUpdateSubnet(dualSubnetName, cidr, gw, dualExcludeIps)
	require.NoError(t, err)
	dualPoolName := "dualPool"
	dualPoolIPs := []string{"10.0.0.21", "10.0.0.41", "2001:db8::21", "2001:db8::41"}
	err = ipam.AddOrUpdateIPPool(dualSubnetName, dualPoolName, dualPoolIPs)
	require.NoError(t, err)
	// get exist pool statistics
	v4Available, v4Using, v6Available, v6Using, v4AvailableRange, v4UsingRange, v6AvailableRange, v6UsingRange := ipam.IPPoolStatistics(dualSubnetName, dualPoolName)
	require.Equal(t, "2", v4Available.String())
	require.Empty(t, v4Using)
	require.Equal(t, "2", v6Available.String())
	require.Empty(t, v6Using)
	require.Equal(t, "10.0.0.21,10.0.0.41", v4AvailableRange)
	require.Equal(t, "", v4UsingRange)
	require.Equal(t, "2001:db8::21,2001:db8::41", v6AvailableRange)
	require.Equal(t, "", v6UsingRange)
	// get non-exist pool statistics
	nonExistPoolName := "nonExistPool"
	v4Available, v4Using, v6Available, v6Using, v4AvailableRange, v4UsingRange, v6AvailableRange, v6UsingRange = ipam.IPPoolStatistics(dualSubnetName, nonExistPoolName)
	require.Equal(t, "0", v4Available.String())
	require.Empty(t, v4Using)
	require.Equal(t, "0", v6Available.String())
	require.Empty(t, v6Using)
	require.Empty(t, v4AvailableRange)
	require.Empty(t, v4UsingRange)
	require.Empty(t, v6AvailableRange)
	require.Empty(t, v6UsingRange)

	// get pool statistics from non-exist subnet
	nonExistSubnetName := "nonExistSubnet"
	v4Available, v4Using, v6Available, v6Using, v4AvailableRange, v4UsingRange, v6AvailableRange, v6UsingRange = ipam.IPPoolStatistics(nonExistSubnetName, dualPoolName)
	require.Equal(t, "0", v4Available.String())
	require.Empty(t, v4Using)
	require.Equal(t, "0", v6Available.String())
	require.Empty(t, v6Using)
	require.Empty(t, v4AvailableRange)
	require.Empty(t, v4UsingRange)
	require.Empty(t, v6AvailableRange)
	require.Empty(t, v6UsingRange)
}

func TestGetSubnetV4Mask(t *testing.T) {
	ipam := NewIPAM()
	// get mask for exist subnet
	v4ExcludeIps := []string{
		"10.0.0.2", "10.0.0.4", "10.0.0.100",
		"10.0.0.252", "10.0.0.253", "10.0.0.254",
	}
	v4SubnetName := "v4Subnet"
	ipv4CIDR := "10.0.0.0/24"
	v4Gw := "10.0.0.1"
	v4SubnetMask := "24"
	err := ipam.AddOrUpdateSubnet(v4SubnetName, ipv4CIDR, v4Gw, v4ExcludeIps)
	require.NoError(t, err)
	mask, err := ipam.GetSubnetV4Mask(v4SubnetName)
	require.NoError(t, err)
	require.Equal(t, mask, v4SubnetMask)

	// get mask for non-exist subnet
	nonExistSubnetName := "nonExistSubnet"
	mask, err = ipam.GetSubnetV4Mask(nonExistSubnetName)
	require.Equal(t, err, ErrNoAvailable)
	require.Empty(t, mask)
}

func TestIPAMNamedPoolDoesNotAllocateNewlyExcludedAddresses(t *testing.T) {
	tests := []struct {
		name    string
		cidr    string
		gateway string
		poolIP  string
		family  string
	}{
		{
			name:    "IPv4",
			cidr:    "10.0.0.0/30",
			gateway: "10.0.0.1",
			poolIP:  "10.0.0.2",
			family:  kubeovnv1.ProtocolIPv4,
		},
		{
			name:    "IPv6",
			cidr:    "fd00::/126",
			gateway: "fd00::1",
			poolIP:  "fd00::2",
			family:  kubeovnv1.ProtocolIPv6,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ipam := NewIPAM()
			require.NoError(t, ipam.AddOrUpdateSubnet("subnet", tt.cidr, tt.gateway, []string{tt.gateway}))
			require.NoError(t, ipam.AddOrUpdateIPPool("subnet", "pool", []string{tt.poolIP}))
			require.NoError(t, ipam.AddOrUpdateSubnet("subnet", tt.cidr, tt.gateway, []string{tt.gateway, tt.poolIP}))

			v4IP, v6IP, _, err := ipam.GetRandomAddressWithFamily("pod", "nic", nil, "subnet", "pool", tt.family, nil, true)
			require.ErrorIs(t, err, ErrNoAvailable)
			require.Empty(t, v4IP)
			require.Empty(t, v6IP)
		})
	}
}

func TestIPAMRemovedPoolReturnsAddressesToDefaultPool(t *testing.T) {
	tests := []struct {
		name     string
		cidr     string
		gateway  string
		poolIP   string
		wantV4IP string
		wantV6IP string
	}{
		{
			name:     "IPv4",
			cidr:     "10.0.0.0/29",
			gateway:  "10.0.0.1",
			poolIP:   "10.0.0.2",
			wantV4IP: "10.0.0.2",
		},
		{
			name:     "IPv6",
			cidr:     "fd00::/125",
			gateway:  "fd00::1",
			poolIP:   "fd00::2",
			wantV6IP: "fd00::2",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ipam := NewIPAM()
			require.NoError(t, ipam.AddOrUpdateSubnet("subnet", tt.cidr, tt.gateway, []string{tt.gateway}))
			require.NoError(t, ipam.AddOrUpdateIPPool("subnet", "pool", []string{tt.poolIP}))
			ipam.RemoveIPPool("subnet", "pool")

			v4IP, v6IP, _, err := ipam.GetStaticAddress("pod", "nic", tt.poolIP, nil, "subnet", true)
			require.NoError(t, err)
			require.Equal(t, tt.wantV4IP, v4IP)
			require.Equal(t, tt.wantV6IP, v6IP)
		})
	}
}

func TestIPAMReleasedExcludedAddressDoesNotBecomeAvailable(t *testing.T) {
	tests := []struct {
		name    string
		cidr    string
		gateway string
		poolIP  string
		family  string
		v4Using string
		v6Using string
	}{
		{
			name:    "IPv4",
			cidr:    "10.0.0.0/30",
			gateway: "10.0.0.1",
			poolIP:  "10.0.0.2",
			family:  kubeovnv1.ProtocolIPv4,
			v4Using: "1",
			v6Using: "0",
		},
		{
			name:    "IPv6",
			cidr:    "fd00::/126",
			gateway: "fd00::1",
			poolIP:  "fd00::2",
			family:  kubeovnv1.ProtocolIPv6,
			v4Using: "0",
			v6Using: "1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ipam := NewIPAM()
			require.NoError(t, ipam.AddOrUpdateSubnet("subnet", tt.cidr, tt.gateway, []string{tt.gateway}))
			require.NoError(t, ipam.AddOrUpdateIPPool("subnet", "pool", []string{tt.poolIP}))
			_, _, _, err := ipam.GetRandomAddressWithFamily("pod", "nic", nil, "subnet", "pool", tt.family, nil, true)
			require.NoError(t, err)

			require.NoError(t, ipam.AddOrUpdateSubnet("subnet", tt.cidr, tt.gateway, []string{tt.gateway, tt.poolIP}))
			_, defaultV4Using, _, defaultV6Using, _, _, _, _ := ipam.IPPoolStatistics("subnet", "")
			require.Equal(t, "0", defaultV4Using.String())
			require.Equal(t, "0", defaultV6Using.String())
			_, namedV4Using, _, namedV6Using, _, _, _, _ := ipam.IPPoolStatistics("subnet", "pool")
			require.Equal(t, tt.v4Using, namedV4Using.String())
			require.Equal(t, tt.v6Using, namedV6Using.String())

			ipam.ReleaseAddressByNic("pod", "nic", "subnet")

			v4Available, v4Using, v6Available, v6Using, v4AvailableRange, v4UsingRange, v6AvailableRange, v6UsingRange := ipam.IPPoolStatistics("subnet", "pool")
			require.Equal(t, "0", v4Available.String())
			require.Equal(t, "0", v4Using.String())
			require.Equal(t, "0", v6Available.String())
			require.Equal(t, "0", v6Using.String())
			require.Empty(t, v4AvailableRange)
			require.Empty(t, v4UsingRange)
			require.Empty(t, v6AvailableRange)
			require.Empty(t, v6UsingRange)
		})
	}
}

func TestIPAMNamedPoolStaticAddressRemainsAllocatableAfterSubnetUpdate(t *testing.T) {
	tests := []struct {
		name       string
		cidr       string
		gateway    string
		poolIP     string
		excludedIP string
		wantV4IP   string
		wantV6IP   string
	}{
		{
			name:       "IPv4",
			cidr:       "10.0.0.0/29",
			gateway:    "10.0.0.1",
			poolIP:     "10.0.0.2",
			excludedIP: "10.0.0.6",
			wantV4IP:   "10.0.0.2",
		},
		{
			name:       "IPv6",
			cidr:       "fd00::/125",
			gateway:    "fd00::1",
			poolIP:     "fd00::2",
			excludedIP: "fd00::6",
			wantV6IP:   "fd00::2",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Repeat with fresh IPAM instances to ensure allocation does not depend on Go map iteration order.
			for range 100 {
				ipam := NewIPAM()
				require.NoError(t, ipam.AddOrUpdateSubnet("subnet", tt.cidr, tt.gateway, []string{tt.gateway}))
				require.NoError(t, ipam.AddOrUpdateIPPool("subnet", "pool", []string{tt.poolIP}))
				require.NoError(t, ipam.AddOrUpdateSubnet("subnet", tt.cidr, tt.gateway, []string{tt.gateway, tt.excludedIP}))

				v4IP, v6IP, _, err := ipam.GetStaticAddress("pod", "nic", tt.poolIP, nil, "subnet", true)
				require.NoError(t, err)
				require.Equal(t, tt.wantV4IP, v4IP)
				require.Equal(t, tt.wantV6IP, v6IP)
			}
		})
	}
}

func TestIPAMRandomAddressSkipsReleasedExcludeIPsAfterIPPoolReconcile(t *testing.T) {
	ipam := NewIPAM()
	subnetName := "subnet"
	require.NoError(t, ipam.AddOrUpdateSubnet(subnetName, "10.10.0.0/24", "10.10.0.1", []string{
		"10.10.0.1",
		"10.10.0.2..10.10.0.5",
	}))
	require.NoError(t, ipam.AddOrUpdateIPPool(subnetName, "pool", []string{"10.10.0.200..10.10.0.210"}))

	v4IP, _, _, err := ipam.GetStaticAddress("static-pod", "static-pod", "10.10.0.2", nil, subnetName, true)
	require.NoError(t, err)
	require.Equal(t, "10.10.0.2", v4IP)
	ipam.ReleaseAddressByNic("static-pod", "static-pod", subnetName)

	require.NoError(t, ipam.AddOrUpdateIPPool(subnetName, "pool", []string{"10.10.0.200..10.10.0.210"}))

	excludedIP, err := NewIP("10.10.0.2")
	require.NoError(t, err)
	require.False(t, ipam.Subnets[subnetName].IPPools[""].V4Free.Contains(excludedIP))

	v4IP, _, _, err = ipam.GetRandomAddress("random-pod", "random-pod", nil, subnetName, "", nil, true)
	require.NoError(t, err)
	require.Equal(t, "10.10.0.6", v4IP)
}

func TestIPAMRandomAddressDoesNotRecycleReservedIPs(t *testing.T) {
	ipam := NewIPAM()
	subnetName := "subnet"
	require.NoError(t, ipam.AddOrUpdateSubnet(subnetName, "10.10.0.0/30", "10.10.0.1", []string{
		"10.10.0.1",
		"10.10.0.2",
	}))

	subnet := ipam.Subnets[subnetName]
	pool := subnet.IPPools[""]
	reservedIP, err := NewIP("10.10.0.2")
	require.NoError(t, err)
	require.True(t, pool.V4Released.Add(reservedIP))
	pool.V4Free = NewEmptyIPRangeList()
	subnet.V4Free = NewEmptyIPRangeList()

	_, _, _, err = ipam.GetRandomAddress("random-pod", "random-pod", nil, subnetName, "", nil, true)
	require.ErrorIs(t, err, ErrNoAvailable)
}

func TestIPAMDualRandomAddressHandlesV4OnV6Exhaustion(t *testing.T) {
	tests := []struct {
		name             string
		existingV4       string
		wantV4Using      string
		wantV4UsingRange string
	}{
		{name: "RollsBackNewV4", wantV4Using: "0"},
		{name: "PreservesExistingV4", existingV4: "10.0.0.2", wantV4Using: "1", wantV4UsingRange: "10.0.0.2"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ipam := NewIPAM()
			if tt.existingV4 != "" {
				require.NoError(t, ipam.AddOrUpdateSubnet("dual", "10.0.0.0/30", "10.0.0.1", []string{"10.0.0.1"}))
				v4IP, _, _, err := ipam.GetStaticAddress("pod", "pod", tt.existingV4, nil, "dual", true)
				require.NoError(t, err)
				require.Equal(t, tt.existingV4, v4IP)
			}
			require.NoError(t, ipam.AddOrUpdateSubnet(
				"dual", "10.0.0.0/30,fd00::/126", "10.0.0.1,fd00::1", []string{"10.0.0.1", "fd00::1..fd00::2"},
			))

			_, _, _, err := ipam.GetRandomAddress("pod", "pod", nil, "dual", "", nil, true)
			require.ErrorIs(t, err, ErrNoAvailable)

			_, v4Using, _, v6Using, _, v4UsingRange, _, _ := ipam.IPPoolStatistics("dual", "")
			require.Equal(t, tt.wantV4Using, v4Using.String())
			require.Equal(t, tt.wantV4UsingRange, v4UsingRange)
			require.Equal(t, "0", v6Using.String())
		})
	}
}

func TestIPAMSelectIPPoolIPs(t *testing.T) {
	ipam := NewIPAM()
	require.NoError(t, ipam.AddOrUpdateSubnet("subnetSelect", "10.0.0.0/24", "10.0.0.1", []string{"10.0.0.1"}))

	// selection alone does not commit the membership, activation does
	v4, v6, err := ipam.SelectIPPoolIPs("subnetSelect", "pool1", nil, 2, 0)
	require.NoError(t, err)
	require.Equal(t, []string{"10.0.0.2", "10.0.0.3"}, v4)
	require.Empty(t, v6, "an IPv4 subnet has no free IPv6 address")
	require.NoError(t, ipam.ActivateIPPoolIPs("subnetSelect", "pool1", v4, 2, 0, nil))

	// the activation holds: another pool cannot pick the same addresses
	v4, _, err = ipam.SelectIPPoolIPs("subnetSelect", "pool2", nil, 1, 0)
	require.NoError(t, err)
	require.Equal(t, []string{"10.0.0.4"}, v4)
	require.NoError(t, ipam.ActivateIPPoolIPs("subnetSelect", "pool2", v4, 1, 0, nil))

	// re-selecting recovers the held selection, e.g. after a failed status update
	v4, _, err = ipam.SelectIPPoolIPs("subnetSelect", "pool1", nil, 1, 0)
	require.NoError(t, err)
	require.Equal(t, []string{"10.0.0.2"}, v4)

	_, _, err = ipam.SelectIPPoolIPs("unknownSubnet", "pool1", nil, 1, 0)
	require.ErrorContains(t, err, "does not exist in IPAM")
	err = ipam.ActivateIPPoolIPs("unknownSubnet", "pool1", []string{"10.0.0.5"}, 1, 0, nil)
	require.ErrorContains(t, err, "does not exist in IPAM")
}

// TestIPAMActivateIPPoolIPsSelectionChanged covers the commit-time verification
// through the IPAM facade: a selection whose addresses were allocated in the meantime
// must be rejected without committing.
func TestIPAMActivateIPPoolIPsSelectionChanged(t *testing.T) {
	ipam := NewIPAM()
	require.NoError(t, ipam.AddOrUpdateSubnet("subnetRace", "10.0.0.0/29", "10.0.0.1", nil))

	v4, _, err := ipam.SelectIPPoolIPs("subnetRace", "pool1", nil, 2, 0)
	require.NoError(t, err)
	require.Equal(t, []string{"10.0.0.1", "10.0.0.2"}, v4)

	// a concurrent allocation takes one of the picked addresses from the default pool
	_, _, _, err = ipam.GetStaticAddress("pod1.default", "nic1", "10.0.0.2", nil, "subnetRace", false)
	require.NoError(t, err)

	err = ipam.ActivateIPPoolIPs("subnetRace", "pool1", v4, 2, 0, nil)
	require.ErrorIs(t, err, ErrSelectionChanged)
	require.Nil(t, ipam.Subnets["subnetRace"].IPPools["pool1"])

	// the retry selects the replacement and commits it
	v4, _, err = ipam.SelectIPPoolIPs("subnetRace", "pool1", v4, 2, 0)
	require.NoError(t, err)
	require.Equal(t, []string{"10.0.0.1", "10.0.0.3"}, v4)
	require.NoError(t, ipam.ActivateIPPoolIPs("subnetRace", "pool1", v4, 2, 0, nil))
}
