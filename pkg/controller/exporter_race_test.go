package controller

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	ipam "github.com/kubeovn/kube-ovn/pkg/ipam"
)

func TestExportSubnetIPAMInfoConcurrentWithMutation(t *testing.T) {
	const subnetName = "subnet"
	ipamInstance := ipam.NewIPAM()
	require.NoError(t, ipamInstance.AddOrUpdateSubnet(subnetName, "192.0.2.0/24", "192.0.2.1", nil))

	controller := &Controller{ipam: ipamInstance}
	subnet := &kubeovnv1.Subnet{
		Name: subnetName,
		Spec: kubeovnv1.SubnetSpec{
			CIDRBlock: "192.0.2.0/24",
			Protocol:  kubeovnv1.ProtocolIPv4,
		},
	}

	done := make(chan struct{})
	ready := make(chan struct{}, 2)
	var readers sync.WaitGroup
	for range 2 {
		readers.Go(func() {
			ready <- struct{}{}
			for {
				select {
				case <-done:
					return
				default:
					controller.exportSubnetIPAMInfo(subnet)
					controller.exportSubnetIPAssignedInfo(subnet)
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
		resetSubnetMetrics()
	}()

	for range 200 {
		require.NoError(t, ipamInstance.AddOrUpdateSubnet(subnetName, "192.0.2.0/24", "192.0.2.1", nil))
		_, _, _, err := ipamInstance.GetStaticAddress("pod", "nic", "192.0.2.200", nil, subnetName, false)
		require.NoError(t, err)
		require.NoError(t, ipamInstance.AddOrUpdateSubnet(subnetName, "192.0.2.0/25", "192.0.2.1", nil))
		ipamInstance.DeleteSubnet(subnetName)
	}
}
