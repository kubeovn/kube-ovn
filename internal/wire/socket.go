// Package wire keeps the short lived CNI executable independent of Kubernetes.
// A packet and its namespace descriptor are received as a single unit.
package wire

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	current "github.com/containernetworking/cni/pkg/types/100"
	"golang.org/x/sys/unix"
	"net"
	"os"
	"time"
)

type Attachment struct {
	ContainerID string `json:"containerID"`
	IfName      string `json:"ifname"`
}
type Request struct {
	Command, ContainerID, IfName, Netns, Namespace, Pod, UID string
	Valid                                                    []Attachment
}
type Response struct {
	Result *current.Result
	Error  string
}

const maxPacket = 192 << 10

func Call(path string, req Request) (*current.Result, error) {
	c, err := net.DialUnix("unixpacket", nil, &net.UnixAddr{Name: path, Net: "unixpacket"})
	if err != nil {
		return nil, err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(100 * time.Second))
	var rights []byte
	if req.Command == "ADD" || req.Command == "CHECK" {
		file, err := os.Open(req.Netns)
		if err != nil {
			return nil, err
		}
		defer file.Close()
		rights = unix.UnixRights(int(file.Fd()))
	}
	data, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	if _, _, err = c.WriteMsgUnix(data, rights, nil); err != nil {
		return nil, err
	}
	buf := make([]byte, maxPacket)
	n, err := c.Read(buf)
	if err != nil {
		return nil, err
	}
	var reply Response
	if err = json.Unmarshal(buf[:n], &reply); err != nil {
		return nil, err
	}
	if reply.Error != "" {
		return nil, errors.New(reply.Error)
	}
	return reply.Result, nil
}

type Handler func(context.Context, Request, *os.File) (*current.Result, error)

func Serve(ctx context.Context, path string, handler Handler) error {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	listener, err := net.ListenUnix("unixpacket", &net.UnixAddr{Name: path, Net: "unixpacket"})
	if err != nil {
		return err
	}
	defer listener.Close()
	if err = os.Chmod(path, 0600); err != nil {
		return err
	}
	go func() { <-ctx.Done(); _ = listener.Close() }()
	for {
		c, err := listener.AcceptUnix()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		go func() {
			defer c.Close()
			_ = c.SetDeadline(time.Now().Add(95 * time.Second))
			ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
			defer cancel()
			res, err := receive(ctx, c, handler)
			reply := Response{Result: res}
			if err != nil {
				reply.Error = err.Error()
			}
			_ = json.NewEncoder(c).Encode(reply)
		}()
	}
}
func receive(ctx context.Context, c *net.UnixConn, h Handler) (*current.Result, error) {
	data := make([]byte, maxPacket)
	oob := make([]byte, unix.CmsgSpace(4))
	n, m, flags, _, err := c.ReadMsgUnix(data, oob)
	if err != nil {
		return nil, err
	}
	msgs, err := unix.ParseSocketControlMessage(oob[:m])
	if err != nil {
		return nil, err
	}
	var file *os.File
	for _, msg := range msgs {
		fds, err := unix.ParseUnixRights(&msg)
		if err != nil {
			return nil, err
		}
		for _, fd := range fds {
			file = os.NewFile(uintptr(fd), "namespace")
			defer file.Close()
		}
	}
	if flags&(unix.MSG_TRUNC|unix.MSG_CTRUNC) != 0 {
		return nil, fmt.Errorf("truncated CNI request")
	}
	var req Request
	if err = json.Unmarshal(data[:n], &req); err != nil {
		return nil, err
	}
	if req.Command == "ADD" || req.Command == "CHECK" {
		if file == nil {
			return nil, errors.New("missing network namespace")
		}
		kind, err := unix.IoctlRetInt(int(file.Fd()), unix.NS_GET_NSTYPE)
		if err != nil || kind != unix.CLONE_NEWNET {
			return nil, errors.New("invalid network namespace")
		}
	}
	return h(ctx, req, file)
}
