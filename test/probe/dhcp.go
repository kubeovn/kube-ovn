package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"net"
	"time"
)

const (
	dhcpSolicit         = 1
	dhcpAdvertise       = 2
	clientID            = 1
	serverID            = 2
	identityAssociation = 3
	assignedAddress     = 5
	associationHeader   = 12
)

func option(data []byte, code uint16) []byte {
	for len(data) >= 4 {
		kind := binary.BigEndian.Uint16(data)
		size := int(binary.BigEndian.Uint16(data[2:]))
		data = data[4:]
		if size > len(data) {
			return nil
		}
		if kind == code {
			return data[:size]
		}
		data = data[size:]
	}
	return nil
}

// Ask OVN for the address without replacing the CNI-managed configuration.
func solicit() error {
	nic, err := net.InterfaceByName("eth0")
	if err != nil {
		return err
	}
	addrs, err := nic.Addrs()
	if err != nil {
		return err
	}
	const port = 546
	conn, err := net.ListenUDP("udp6", &net.UDPAddr{Port: port})
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		return err
	}
	// DUID-LL with hardware type Ethernet and IA_NA with IAID 1.
	msg := []byte{dhcpSolicit, 0x11, 0x22, 0x33, 0, clientID, 0, 10, 0, 3, 0, 1}
	msg = append(msg, nic.HardwareAddr...)
	msg = append(msg, 0, identityAssociation, 0, associationHeader, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0, 0)
	peer := &net.UDPAddr{IP: net.ParseIP("ff02::1:2"), Port: port + 1, Zone: nic.Name}
	if _, err := conn.WriteToUDP(msg, peer); err != nil {
		return err
	}
	var buf [1500]byte
	n, from, err := conn.ReadFromUDP(buf[:])
	if err != nil {
		return err
	}
	if n < 4 || from.Port != peer.Port || buf[0] != dhcpAdvertise || !bytes.Equal(buf[1:4], msg[1:4]) {
		return fmt.Errorf("invalid DHCPv6 advertisement from %s", from)
	}
	opts := buf[4:n]
	ia := option(opts, identityAssociation)
	if len(ia) < associationHeader || len(option(opts, serverID)) == 0 || !bytes.Equal(option(opts, clientID), option(msg[4:], clientID)) {
		return fmt.Errorf("missing DHCPv6 identity in %x", opts)
	}
	value := option(ia[associationHeader:], assignedAddress)
	if len(value) < net.IPv6len {
		return fmt.Errorf("missing IA address in %x", ia)
	}
	addr := net.IP(value[:net.IPv6len])
	for _, a := range addrs {
		if a.(*net.IPNet).IP.Equal(addr) && addr.IsGlobalUnicast() {
			fmt.Println(addr)
			return nil
		}
	}
	return fmt.Errorf("advertised address %s differs from %v", addr, addrs)
}
