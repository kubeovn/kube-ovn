package main

import (
	"github.com/vishvananda/netlink"
	"k8s.io/klog/v2"
	libcap "kernel.org/pub/linux/libs/security/libcap/cap"

	"github.com/kubeovn/kube-ovn/pkg/daemon"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

var (
	linkByName           = netlink.LinkByName
	turnOnNicTxChecksum  = daemon.TurnOnNicTxChecksum
	turnOffNicTxChecksum = daemon.TurnOffNicTxChecksum
)

func printCaps() {
	currentCaps := libcap.GetProc()
	klog.Infof("current capabilities: %s", currentCaps.String())
}

func initForOS(setGeneveTxOff bool) error {
	if _, err := linkByName(util.GeneveNic); err != nil {
		if _, ok := err.(netlink.LinkNotFoundError); ok {
			return nil
		}
		if !setGeneveTxOff {
			klog.Warningf("failed to get link %s: %v", util.GeneveNic, err)
			return nil
		}
		klog.Errorf("failed to get link %s: %v", util.GeneveNic, err)
		return err
	}

	if setGeneveTxOff {
		return turnOffNicTxChecksum(util.GeneveNic)
	}
	// Daemons that predate --set-geneve-tx-off turned TX checksum off at
	// every start, and the device outlives the daemon, so an upgraded node
	// keeps it off (and loses TSO on the tunnel) until something turns it
	// back on. Failing to restore an offload is no reason to keep the CNI down.
	if err := turnOnNicTxChecksum(util.GeneveNic); err != nil {
		klog.Warningf("failed to turn TX checksum back on for %s: %v", util.GeneveNic, err)
	}
	return nil
}

func setVxlanNicTxOff() error {
	if _, err := netlink.LinkByName(util.VxlanNic); err != nil {
		if _, ok := err.(netlink.LinkNotFoundError); ok {
			return nil
		}
		klog.Errorf("failed to get link %s: %v", util.VxlanNic, err)
		return err
	}

	// disable checksum for vxlan_sys_4789 as default
	return daemon.TurnOffNicTxChecksum(util.VxlanNic)
}
