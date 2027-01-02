// The E2E runner installs this binary only in temporary Pods and peer namespaces.
package main

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"golang.org/x/net/ipv4"
)

const timeout = 6 * time.Second

func main() {
	if len(os.Args) < 2 {
		log.Fatal("missing probe command")
	}
	var err error
	switch os.Args[1] {
	case "api":
		err = apiVersion()
	case "ethernet":
		err = ethernet(os.Args[2:])
	case "source":
		server := http.Server{
			Addr:              ":8080",
			ReadHeaderTimeout: timeout,
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				host, _, err := net.SplitHostPort(r.RemoteAddr)
				if err != nil {
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}
				fmt.Fprintln(w, host)
			}),
		}
		err = server.ListenAndServe()
	case "join", "send":
		err = multicast(os.Args[1], os.Args[2:])
	case "dhcp6":
		err = solicit()
	default:
		err = fmt.Errorf("unknown probe %s", os.Args[1])
	}
	if err != nil {
		log.Fatal(err)
	}
}

func apiVersion() error {
	const mount = "/var/run/secrets/kubernetes.io/serviceaccount/"
	ca, err := os.ReadFile(mount + "ca.crt")
	if err != nil {
		return err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return fmt.Errorf("invalid service account CA")
	}
	token, err := os.ReadFile(mount + "token")
	if err != nil {
		return err
	}
	client := http.Client{
		Timeout:   timeout,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}},
	}
	endpoint := net.JoinHostPort(os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT"))
	req, err := http.NewRequest(http.MethodGet, "https://"+endpoint+"/version", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var version struct{ GitVersion string }
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&version) != nil || version.GitVersion == "" {
		return fmt.Errorf("invalid API response: %s", resp.Status)
	}
	fmt.Println(version.GitVersion)
	return nil
}

func multicast(command string, args []string) error {
	if len(args) != 2 {
		return fmt.Errorf("expected group and message")
	}
	nic, err := net.InterfaceByName("eth0")
	if err != nil {
		return err
	}
	dst := &net.UDPAddr{IP: net.ParseIP(args[0]), Port: 47800}
	if command == "send" {
		conn, err := net.ListenUDP("udp4", nil)
		if err != nil {
			return err
		}
		defer conn.Close()
		group := ipv4.NewPacketConn(conn)
		if err := group.SetMulticastInterface(nic); err != nil {
			return err
		}
		if err := group.SetMulticastTTL(8); err != nil {
			return err
		}
		_, err = conn.WriteToUDP([]byte(args[1]), dst)
		return err
	}
	conn, err := net.ListenMulticastUDP("udp4", nic, dst)
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := conn.SetReadDeadline(time.Now().Add(15 * time.Second)); err != nil {
		return err
	}
	fmt.Println("joined")
	var buf [256]byte
	for {
		n, _, err := conn.ReadFromUDP(buf[:])
		if err != nil {
			return err
		}
		if string(buf[:n]) == args[1] {
			fmt.Println("received", args[1])
			return nil
		}
	}
}
