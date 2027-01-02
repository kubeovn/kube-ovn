package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"net"
	"time"

	"golang.org/x/sys/unix"
)

// Both peers send the two experimental EtherTypes over the same MAC-only link.
// Keep transmitting after convergence to allow for different startup times.
func ethernet(args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("expected peer MAC")
	}
	peer, err := net.ParseMAC(args[0])
	if err != nil || len(peer) != 6 {
		return fmt.Errorf("invalid peer MAC %q", args[0])
	}
	link, err := net.InterfaceByName("wire")
	if err != nil {
		return err
	}
	addresses, err := link.Addrs()
	if err != nil {
		return err
	}
	if link.Flags&net.FlagUp == 0 || len(addresses) != 0 {
		return fmt.Errorf("expected wire up with no addresses, got %s %v", link.Flags, addresses)
	}
	var protocol [2]byte
	binary.BigEndian.PutUint16(protocol[:], unix.ETH_P_ALL)
	addr := &unix.SockaddrLinklayer{Ifindex: link.Index, Protocol: binary.NativeEndian.Uint16(protocol[:])}
	fd, err := unix.Socket(unix.AF_PACKET, unix.SOCK_RAW|unix.SOCK_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	if err := unix.Bind(fd, addr); err != nil {
		return err
	}

	const allowed, blocked = 0x88b5, 0x88b6
	frame := make([]byte, 60)
	copy(frame, peer)
	copy(frame[6:], link.HardwareAddr)
	copy(frame[14:], "fabric-ethernet")
	received := make([]byte, 1500)
	count := 0
	for deadline := time.Now().Add(60 * time.Second); time.Now().Before(deadline); {
		for _, typ := range []uint16{blocked, allowed} {
			binary.BigEndian.PutUint16(frame[12:], typ)
			if err := unix.Sendto(fd, frame, 0, addr); err != nil {
				return err
			}
		}
		time.Sleep(100 * time.Millisecond)
		for {
			n, _, err := unix.Recvfrom(fd, received, 0)
			if err == unix.EAGAIN {
				break
			}
			if err != nil {
				return err
			}
			if n < len(frame) || !bytes.Equal(received[6:12], peer) || !bytes.Equal(received[14:len(frame)], frame[14:]) {
				continue
			}
			switch binary.BigEndian.Uint16(received[12:]) {
			case blocked:
				return fmt.Errorf("wire accepted forbidden EtherType 0x%04x", blocked)
			case allowed:
				if count == 0 {
					deadline = time.Now().Add(5 * time.Second)
				}
				count++
			}
		}
	}
	if count < 3 {
		return fmt.Errorf("only %d allowed frames from %s", count, peer)
	}
	return nil
}
