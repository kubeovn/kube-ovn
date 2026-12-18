package util

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net"
	"net/netip"
	"sync"
	"time"

	"github.com/mdlayher/arp"
	"k8s.io/klog/v2"
)

func ArpResolve(nic, dstIP string, timeout time.Duration, maxRetry int, done <-chan struct{}) (net.HardwareAddr, int, error) {
	target, err := netip.ParseAddr(dstIP)
	if err != nil {
		klog.Error(err)
		return nil, 0, fmt.Errorf("failed to parse target address %s: %w", dstIP, err)
	}

	count := 1
	var ifi *net.Interface
	timer := time.NewTimer(timeout)
	for ; count <= maxRetry; count++ {
		if ifi, err = net.InterfaceByName(nic); err == nil {
			break
		}
		select {
		case <-timer.C:
			timer.Reset(timeout)
			continue
		case <-done:
			return nil, count, fmt.Errorf("operation canceled after %d retries", count)
		}
	}
	if err != nil {
		klog.Error(err)
		return nil, count, fmt.Errorf("failed to get interface %s: %w", nic, err)
	}

	var client *arp.Client
	for ; count < maxRetry; count++ {
		if client, err = arp.Dial(ifi); err == nil {
			defer client.Close()
			break
		}
		select {
		case <-timer.C:
			timer.Reset(timeout)
			continue
		case <-done:
			return nil, count, fmt.Errorf("operation canceled after %d retries", count)
		}
	}
	if err != nil {
		klog.Error(err)
		return nil, count, fmt.Errorf("failed to set up ARP client: %w", err)
	}

	var mac net.HardwareAddr
	for ; count < maxRetry; count++ {
		if err = client.SetDeadline(time.Now().Add(timeout)); err != nil {
			continue
		}
		if mac, err = client.Resolve(target); err == nil {
			return mac, count + 1, nil
		}
		select {
		case <-timer.C:
			timer.Reset(timeout)
			continue
		case <-done:
			return nil, count, fmt.Errorf("operation canceled after %d retries", count)
		}
	}

	return nil, count, fmt.Errorf("resolve MAC address of %s timeout: %w", dstIP, err)
}

func macEqual(a, b net.HardwareAddr) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// https://www.ietf.org/rfc/rfc5227.txt
// returns MAC of the host if the ip address is in use
func ArpDetectIPConflict(nic, ip string, mac net.HardwareAddr) (net.HardwareAddr, error) {
	return ArpDetectIPConflictWithContext(context.Background(), nic, ip, mac)
}

func ArpDetectIPConflictWithContext(ctx context.Context, nic, ip string, mac net.HardwareAddr) (net.HardwareAddr, error) {
	const (
		probeWait        = 1 * time.Second // initial random delay
		probeNum         = 3               // number of probe packets
		probeMinimum     = 1 * time.Second // minimum delay until repeated probe
		probeMaximum     = 2 * time.Second // maximum delay until repeated probe
		announceWait     = 2 * time.Second // delay before announcing
		announceNum      = 2               // number of Announcement packets
		announceInterval = 2 * time.Second // time between Announcement packets
	)

	if err := contextError(ctx); err != nil {
		return nil, err
	}

	tpa, err := netip.ParseAddr(ip)
	if err != nil {
		klog.Error(err)
		return nil, fmt.Errorf("failed to parse IP address %s: %w", ip, err)
	}
	ip = tpa.String()

	spa := netip.AddrFrom4([4]byte{0, 0, 0, 0})
	tha := net.HardwareAddr{0, 0, 0, 0, 0, 0}
	pkt, err := arp.NewPacket(arp.OperationRequest, mac, spa, tha, tpa)
	if err != nil {
		klog.Error(err)
		return nil, err
	}

	ifi, err := net.InterfaceByName(nic)
	if err != nil {
		klog.Error(err)
		return nil, err
	}

	client, err := arp.Dial(ifi)
	if err != nil {
		klog.Error(err)
		return nil, err
	}

	deadline := time.Now()
	durations := make([]time.Duration, probeNum)
	// wait for a random time interval selected uniformly in the range zero to
	// PROBE_WAIT seconds
	durations[0] = time.Duration(rand.Int64N(int64(probeWait))) // #nosec G404
	deadline = deadline.Add(durations[0])
	for i := 1; i < probeNum; i++ {
		// send PROBE_NUM probe packets, each of these probe packets spaced
		// randomly and uniformly, PROBE_MIN to PROBE_MAX seconds apart
		durations[i] = probeMinimum + time.Duration(rand.Int64N(int64(probeMaximum-probeMinimum))) // #nosec G404
		deadline = deadline.Add(durations[i])
	}

	var readErr error
	var wg sync.WaitGroup
	ch := make(chan net.HardwareAddr, 1)
	wg.Go(func() {
		for !time.Now().After(deadline) {
			if err := contextError(ctx); err != nil {
				readErr = err
				return
			}
			if readErr = client.SetReadDeadline(deadline); readErr != nil {
				klog.Error(readErr)
				return
			}

			pkt, _, err := client.Read()
			if err != nil {
				if opErr, ok := err.(*net.OpError); ok {
					if netErr, ok := opErr.Err.(net.Error); ok && netErr.Timeout() {
						// read timeout, ignore
						return
					}
				}
				klog.Error(err)
				readErr = err
				return
			}

			if pkt.SenderIP.String() == ip {
				ch <- pkt.SenderHardwareAddr
				return
			}

			spa := pkt.SenderIP.As4()
			if pkt.Operation == arp.OperationRequest &&
				net.IP(spa[:]).Equal(net.IPv4zero) &&
				macEqual(pkt.TargetHardwareAddr, tha) &&
				pkt.TargetIP.String() == ip &&
				!macEqual(pkt.SenderHardwareAddr, mac) {
				// received probe from another host
				// treat this as an address conflict
				klog.Infof("received IPv4 address probe for %s from host %s", ip, pkt.SenderHardwareAddr.String())
				ch <- pkt.SenderHardwareAddr
				return
			}
		}
	})
	var closeOnce sync.Once
	closeClient := func() {
		closeOnce.Do(func() { _ = client.Close() })
	}
	defer func() {
		closeClient()
		wg.Wait()
	}()

	dstMac := net.HardwareAddr{0xff, 0xff, 0xff, 0xff, 0xff, 0xff}
	for i := range probeNum {
		timer := time.NewTimer(durations[i])
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, contextError(ctx)
		case <-timer.C:
		}

		select {
		case mac := <-ch:
			// the IPv4 address is in use by another host
			return mac, nil
		default:
		}
		if err := contextError(ctx); err != nil {
			return nil, err
		}

		if err = client.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
			klog.Error(err)
			return nil, err
		}
		if err = client.WriteTo(pkt, dstMac); err != nil {
			klog.Error(err)
			return nil, err
		}
	}

	waitDone := make(chan struct{})
	go func() {
		wg.Wait()
		close(waitDone)
	}()
	select {
	case <-ctx.Done():
		return nil, contextError(ctx)
	case <-waitDone:
	}

	if readErr != nil {
		klog.Error(readErr)
		return nil, readErr
	}

	// The address may be used safely. Broadcast ANNOUNCE_NUM ARP
	// Announcements, spaced ANNOUNCE_INTERVAL seconds apart. An ARP
	// Announcement is identical to the ARP Probe described above,
	// except that now the sender and target IP addresses are both
	// set to the host's newly selected IPv4 address.
	if err = AnnounceArpAddressWithContext(ctx, nic, ip, mac, announceNum, announceInterval); err != nil {
		klog.Error(err)
		return nil, err
	}

	return nil, nil
}

func AnnounceArpAddress(nic, ip string, mac net.HardwareAddr, announceNum int, announceInterval time.Duration) error {
	return AnnounceArpAddressWithContext(context.Background(), nic, ip, mac, announceNum, announceInterval)
}

func AnnounceArpAddressWithContext(ctx context.Context, nic, ip string, mac net.HardwareAddr, announceNum int, announceInterval time.Duration) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	klog.Infof("announce arp address nic %s, ip %s, with mac %v", nic, ip, mac)
	netInterface, err := net.InterfaceByName(nic)
	if err != nil {
		klog.Error(err)
		return err
	}

	client, err := arp.Dial(netInterface)
	if err != nil {
		klog.Error(err)
		return err
	}
	defer client.Close()

	tpa, err := netip.ParseAddr(ip)
	if err != nil {
		klog.Errorf("failed to parse IP address %s: %v", ip, err)
		return err
	}
	tha := net.HardwareAddr{0, 0, 0, 0, 0, 0}
	pkt, err := arp.NewPacket(arp.OperationRequest, mac, tpa, tha, tpa)
	if err != nil {
		klog.Error(err)
		return err
	}

	dstMac := net.HardwareAddr{0xff, 0xff, 0xff, 0xff, 0xff, 0xff}
	for i := range announceNum {
		if err := contextError(ctx); err != nil {
			return err
		}
		c := time.NewTimer(announceInterval)
		if err = client.SetDeadline(time.Now().Add(announceInterval)); err != nil {
			klog.Error(err)
			return err
		}
		if err = client.WriteTo(pkt, dstMac); err != nil {
			klog.Error(err)
			return err
		}
		if i == announceNum-1 {
			// the last one, no need to wait
			c.Stop()
		} else {
			select {
			case <-ctx.Done():
				c.Stop()
				return contextError(ctx)
			case <-c.C:
			}
		}
	}

	return nil
}

func contextError(ctx context.Context) error {
	if err := context.Cause(ctx); err != nil {
		return err
	}
	return ctx.Err()
}
