package ipam

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSubnetLookupConcurrentWithMutation(t *testing.T) {
	ipam := NewIPAM()
	const subnetName = "subnet"
	const subnetCIDR = "192.0.2.0/24"

	require.NoError(t, ipam.AddOrUpdateSubnet(subnetName, subnetCIDR, "192.0.2.1", nil))
	subnet, ok := ipam.GetSubnet(subnetName)
	require.True(t, ok)
	require.NotNil(t, subnet)
	require.True(t, ipam.HasSubnet(subnetName))

	done := make(chan struct{})
	var readers sync.WaitGroup
	for range 4 {
		readers.Go(func() {
			for {
				select {
				case <-done:
					return
				default:
					_, _ = ipam.GetSubnet(subnetName)
					_ = ipam.HasSubnet(subnetName)
				}
			}
		})
	}
	defer func() {
		close(done)
		readers.Wait()
	}()

	for range 500 {
		ipam.DeleteSubnet(subnetName)
		require.NoError(t, ipam.AddOrUpdateSubnet(subnetName, subnetCIDR, "192.0.2.1", nil))
	}
}
