package speaker

import (
	"time"

	"github.com/vishvananda/netlink"
	"k8s.io/klog/v2"
)

const (
	// reconcileInterval is the period of the full reconciliation of the announcements.
	reconcileInterval = 5 * time.Second
	// addrResubscribeDelay is the delay before subscribing again to address changes after the
	// subscription failed or was closed by the kernel.
	addrResubscribeDelay = time.Second
)

// addrSubscribeFunc subscribes to the address changes of the local interfaces, see netlink.AddrSubscribeWithOptions.
type addrSubscribeFunc func(ch chan<- netlink.AddrUpdate, done <-chan struct{}) error

func netlinkAddrSubscribe(ch chan<- netlink.AddrUpdate, done <-chan struct{}) error {
	return netlink.AddrSubscribeWithOptions(ch, done, netlink.AddrSubscribeOptions{
		ErrorCallback: func(err error) { klog.Warningf("address subscription: %v", err) },
	})
}

// runReconcileLoop calls reconcile every interval and each time trigger fires, until stopCh is
// closed. The reconciliations never run concurrently.
func runReconcileLoop(stopCh, trigger <-chan struct{}, interval time.Duration, reconcile func()) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		reconcile()
		select {
		case <-stopCh:
			return
		case <-ticker.C:
		case <-trigger:
			// The periodic reconciliation would be redundant right after this one
			ticker.Reset(interval)
		}
	}
}

// watchLocalAddresses notifies trigger each time an address is added to or removed from a local
// interface, until stopCh is closed. In a NAT gateway, the controller moves the EIP addresses
// between the replicas of an ActiveBackup gateway: this lets the speaker announce or withdraw them
// right away instead of on the next periodic reconciliation. trigger must be buffered, as
// notifications are dropped while one is already pending.
func watchLocalAddresses(stopCh <-chan struct{}, trigger chan<- struct{}, subscribe addrSubscribeFunc) {
	for {
		updates := make(chan netlink.AddrUpdate, 16)
		done := make(chan struct{})
		if err := subscribe(updates, done); err != nil {
			klog.Errorf("failed to subscribe to address changes, relying on the periodic reconciliation: %v", err)
			close(done)
		} else {
			// Catch up on the changes made while not subscribed
			notify(trigger)
			stopped := forwardAddrUpdates(stopCh, updates, trigger)
			close(done)
			if stopped {
				return
			}
			klog.Warning("address subscription closed, subscribing again")
		}

		select {
		case <-stopCh:
			return
		case <-time.After(addrResubscribeDelay):
		}
	}
}

// forwardAddrUpdates notifies trigger for each update until updates is closed or stopCh is closed,
// in which case it returns true.
func forwardAddrUpdates(stopCh <-chan struct{}, updates <-chan netlink.AddrUpdate, trigger chan<- struct{}) bool {
	for {
		select {
		case <-stopCh:
			return true
		case update, ok := <-updates:
			if !ok {
				return false
			}
			klog.V(3).Infof("local address %s %s, reconciling announcements", update.LinkAddress.String(), addrUpdateAction(update))
			notify(trigger)
		}
	}
}

func addrUpdateAction(update netlink.AddrUpdate) string {
	if update.NewAddr {
		return "added"
	}
	return "removed"
}

// notify sends on trigger without blocking: a pending notification already covers this one.
func notify(trigger chan<- struct{}) {
	select {
	case trigger <- struct{}{}:
	default:
	}
}
