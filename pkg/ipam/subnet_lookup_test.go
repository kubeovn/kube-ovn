package ipam

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSubnetLookupConcurrentWithMutation(t *testing.T) {
	ipam := NewIPAM()
	const subnetName = "subnet"
	const subnetCIDR = "192.0.2.0/24"

	require.NoError(t, ipam.AddOrUpdateSubnet(subnetName, subnetCIDR, "192.0.2.1", nil))
	stats, ok := ipam.GetSubnetIPAMStatistics(subnetName)
	require.True(t, ok)
	require.NotEmpty(t, stats.V4Free)
	v4IPToPod, v6IPToPod, ok := ipam.GetSubnetIPAssignments(subnetName)
	require.True(t, ok)
	require.NotNil(t, v4IPToPod)
	require.NotNil(t, v6IPToPod)
	require.True(t, ipam.HasSubnet(subnetName))

	done := make(chan struct{})
	ready := make(chan struct{}, 4)
	var readers sync.WaitGroup
	var snapshotsRead atomic.Bool
	for range 4 {
		readers.Go(func() {
			ready <- struct{}{}
			for {
				select {
				case <-done:
					return
				default:
					stats, ok := ipam.GetSubnetIPAMStatistics(subnetName)
					if ok {
						snapshotsRead.Store(true)
						_ = stats.V4Free
						_ = stats.V4Using
					}
					v4IPToPod, v6IPToPod, ok := ipam.GetSubnetIPAssignments(subnetName)
					if ok {
						snapshotsRead.Store(true)
						for ip, pod := range v4IPToPod {
							_, _ = ip, pod
						}
						for ip, pod := range v6IPToPod {
							_, _ = ip, pod
						}
					}
					_ = ipam.HasSubnet(subnetName)
				}
			}
		})
	}
	for range 4 {
		<-ready
	}
	defer func() {
		close(done)
		readers.Wait()
	}()

	for range 200 {
		require.NoError(t, ipam.AddOrUpdateSubnet(subnetName, "192.0.2.0/24", "192.0.2.1", nil))
		_, _, _, err := ipam.GetStaticAddress("pod", "nic", "192.0.2.200", nil, subnetName, false)
		require.NoError(t, err)
		require.NoError(t, ipam.AddOrUpdateSubnet(subnetName, "192.0.2.0/25", "192.0.2.1", nil))
		ipam.DeleteSubnet(subnetName)
	}
	require.NoError(t, ipam.AddOrUpdateSubnet(subnetName, subnetCIDR, "192.0.2.1", nil))
	require.Eventually(t, snapshotsRead.Load, time.Second, time.Millisecond)
}

func TestSubnetIPSnapshotsRemainStableAfterMutation(t *testing.T) {
	ipam := NewIPAM()
	const subnetName = "subnet"

	require.NoError(t, ipam.AddOrUpdateSubnet(subnetName, "192.0.2.0/24", "192.0.2.1", nil))
	_, _, _, err := ipam.GetStaticAddress("pod", "nic", "192.0.2.200", nil, subnetName, false)
	require.NoError(t, err)
	v4IPToPod, _, ok := ipam.GetSubnetIPAssignments(subnetName)
	require.True(t, ok)

	require.NoError(t, ipam.AddOrUpdateSubnet(subnetName, "192.0.2.0/25", "192.0.2.1", nil))
	require.Equal(t, "pod", v4IPToPod["192.0.2.200"])
	currentV4IPToPod, _, ok := ipam.GetSubnetIPAssignments(subnetName)
	require.True(t, ok)
	require.NotContains(t, currentV4IPToPod, "192.0.2.200")
}

func TestSubnetIPSnapshotsConcurrentWithDirectMutation(t *testing.T) {
	ipam := NewIPAM()
	const subnetName = "subnet"
	require.NoError(t, ipam.AddOrUpdateSubnet(subnetName, "192.0.2.0/24", "192.0.2.1", nil))
	subnet := ipam.Subnets[subnetName]

	done := make(chan struct{})
	ready := make(chan struct{}, 2)
	var readers sync.WaitGroup
	var snapshotsRead atomic.Bool
	for range 2 {
		readers.Go(func() {
			ready <- struct{}{}
			for {
				select {
				case <-done:
					return
				default:
					stats, ok := ipam.GetSubnetIPAMStatistics(subnetName)
					if ok {
						snapshotsRead.Store(true)
						_ = stats.V4Free
					}
					v4IPToPod, _, ok := ipam.GetSubnetIPAssignments(subnetName)
					if ok {
						snapshotsRead.Store(true)
						for ip, pod := range v4IPToPod {
							_, _ = ip, pod
						}
					}
				}
			}
		})
	}
	for range 2 {
		<-ready
	}
	defer func() {
		close(done)
		readers.Wait()
	}()

	for range 200 {
		_, _, _, err := subnet.GetRandomAddress("", "pod", "nic", nil, nil, false)
		require.NoError(t, err)
		subnet.ReleaseAddressWithNicName("pod", "nic")
	}
	require.Eventually(t, snapshotsRead.Load, time.Second, time.Millisecond)
}
