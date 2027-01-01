// Package wire keeps the short lived CNI executable independent of Kubernetes.
// A request and its sandbox descriptors are received as a single unit.
package wire

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"slices"
	"sync"
	"time"

	current "github.com/containernetworking/cni/pkg/types/100"
	"github.com/vishvananda/netlink/nl"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"
)

const (
	Version100    = "1.0.0"
	Version110    = "1.1.0"
	CommandAdd    = "ADD"
	CommandDel    = "DEL"
	CommandCheck  = "CHECK"
	CommandGC     = "GC"
	CommandStatus = "STATUS"
	CommandPing   = "PING"

	DefaultRunDir     = "/run/kubeovn"
	SocketName        = "cni.sock"
	DefaultSocketPath = DefaultRunDir + "/" + SocketName
	socketNetwork     = "unixpacket"
	socketMode        = 0o600
	maxPacket         = 192 << 10
	responseChunk     = 16 << 10
	maxResponse       = 8 << 20
	sandboxFDCount    = 2 // Network namespace and route socket.

	// Allow time for the handler to return an error and for the peer to read it.
	handlerTimeout = 90 * time.Second
	deadlineSlack  = 5 * time.Second
	serverTimeout  = handlerTimeout + deadlineSlack
	clientTimeout  = serverTimeout + deadlineSlack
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

func Call(path string, req Request) (*current.Result, error) {
	return CallContext(context.Background(), path, req)
}

func CallContext(ctx context.Context, path string, req Request) (*current.Result, error) {
	ctx, cancel := context.WithTimeout(ctx, clientTimeout)
	defer cancel()
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, socketNetwork, path)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	c := conn.(*net.UnixConn)
	deadline, _ := ctx.Deadline()
	if err := c.SetDeadline(deadline); err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer stop()
	var rights []byte
	if req.Command == CommandAdd || req.Command == CommandCheck {
		file, err := os.Open(req.Netns)
		if err != nil {
			return nil, err
		}
		defer file.Close()
		if !isNetworkNamespace(int(file.Fd())) {
			return nil, errors.New("invalid network namespace")
		}
		// The runtime invokes fabric-cni on the host. Open the route socket
		// here so the long-running agent never needs setns (CAP_SYS_ADMIN).
		route, err := nl.GetNetlinkSocketAt(netns.NsHandle(file.Fd()), netns.None(), unix.NETLINK_ROUTE)
		if err != nil {
			return nil, fmt.Errorf("open sandbox netlink: %w", err)
		}
		defer route.Close()
		rights = unix.UnixRights(int(file.Fd()), route.GetFd())
	}
	data, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	if _, _, err = c.WriteMsgUnix(data, rights, nil); err != nil {
		return nil, err
	}
	buf := make([]byte, responseChunk)
	var response []byte
	for {
		n, _, flags, _, err := c.ReadMsgUnix(buf, nil)
		if err != nil {
			return nil, err
		}
		if n == 0 || flags&(unix.MSG_TRUNC|unix.MSG_CTRUNC) != 0 || len(response)+n > maxResponse {
			return nil, errors.New("invalid or oversized CNI response")
		}
		response = append(response, buf[:n]...)
		if buf[n-1] == '\n' {
			break
		}
	}
	var reply Response
	if err = json.Unmarshal(response, &reply); err != nil {
		return nil, err
	}
	if reply.Error != "" {
		return nil, errors.New(reply.Error)
	}
	return reply.Result, nil
}

// Sandbox borrows both descriptors for the duration of a single request.
type Sandbox struct {
	Namespace netns.NsHandle
	RouteFD   int
}

type Handler func(context.Context, Request, *Sandbox) (*current.Result, error)

func Serve(ctx context.Context, path string, handler Handler) error {
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return fmt.Errorf("refusing to remove non-socket %s", path)
		}
		if err := os.Remove(path); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	listener, err := net.ListenUnix(socketNetwork, &net.UnixAddr{Name: path, Net: socketNetwork})
	if err != nil {
		return err
	}
	defer listener.Close()
	if err = os.Chmod(path, socketMode); err != nil {
		return err
	}
	var clients sync.WaitGroup
	ctx, cancel := context.WithCancel(ctx)
	defer clients.Wait()
	defer cancel()
	stop := context.AfterFunc(ctx, func() { _ = listener.Close() })
	defer stop()
	for {
		c, err := listener.AcceptUnix()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		clients.Go(func() {
			defer c.Close()
			stop := context.AfterFunc(ctx, func() { _ = c.Close() })
			defer stop()
			_ = c.SetDeadline(time.Now().Add(serverTimeout))
			ctx, cancel := context.WithTimeout(ctx, handlerTimeout)
			defer cancel()
			res, err := receive(ctx, c, handler)
			reply := Response{Result: res}
			if err != nil {
				reply.Error = err.Error()
			}
			if err := sendResponse(c, reply); err != nil && ctx.Err() == nil {
				slog.Warn("send CNI response", "error", err)
			}
		})
	}
}

// Multi-interface results can exceed a Unix packet. Only the request
// carries descriptors and must remain a single packet.
func sendResponse(c *net.UnixConn, reply Response) error {
	data, err := json.Marshal(reply)
	if err != nil || len(data) >= maxResponse {
		data, err = json.Marshal(Response{Error: "invalid or oversized CNI response"})
		if err != nil {
			return err
		}
	}
	for packet := range slices.Chunk(append(data, '\n'), responseChunk) {
		if _, err := c.Write(packet); err != nil {
			return err
		}
	}
	return nil
}

func receive(ctx context.Context, c *net.UnixConn, h Handler) (*current.Result, error) {
	data := make([]byte, maxPacket)
	oob := make([]byte, unix.CmsgSpace(sandboxFDCount*unix.SizeofInt))
	n, m, flags, _, err := c.ReadMsgUnix(data, oob)
	if err != nil {
		return nil, err
	}
	msgs, err := unix.ParseSocketControlMessage(oob[:m])
	if err != nil {
		return nil, err
	}
	var descriptors []int
	for _, msg := range msgs {
		fds, err := unix.ParseUnixRights(&msg)
		if err != nil {
			return nil, err
		}
		for _, fd := range fds {
			defer unix.Close(fd)
			descriptors = append(descriptors, fd)
		}
	}
	if flags&(unix.MSG_TRUNC|unix.MSG_CTRUNC) != 0 {
		return nil, fmt.Errorf("truncated CNI request")
	}
	var req Request
	if err = json.Unmarshal(data[:n], &req); err != nil {
		return nil, err
	}
	if req.Command == CommandAdd || req.Command == CommandCheck {
		if len(descriptors) != sandboxFDCount {
			return nil, errors.New("expected a network namespace and route socket")
		}
		if !isNetworkNamespace(descriptors[0]) {
			return nil, errors.New("invalid network namespace")
		}
		fd := descriptors[1]
		family, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_DOMAIN)
		if err != nil || family != unix.AF_NETLINK {
			return nil, errors.New("invalid sandbox socket family")
		}
		protocol, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_PROTOCOL)
		if err != nil || protocol != unix.NETLINK_ROUTE {
			return nil, errors.New("invalid sandbox socket protocol")
		}
		return h(ctx, req, &Sandbox{Namespace: netns.NsHandle(descriptors[0]), RouteFD: fd})
	}
	if len(descriptors) != 0 {
		return nil, errors.New("unexpected sandbox descriptors")
	}
	return h(ctx, req, nil)
}

func isNetworkNamespace(fd int) bool {
	kind, err := unix.IoctlRetInt(fd, unix.NS_GET_NSTYPE)
	if !errors.Is(err, unix.ENOTTY) {
		return err == nil && kind == unix.CLONE_NEWNET
	}
	// Procfs-backed namespaces may not implement NS_GET_NSTYPE. Verify
	// the received descriptor itself, never a path supplied by the caller.
	var fs unix.Statfs_t
	var stat unix.Stat_t
	if unix.Fstatfs(fd, &fs) != nil || (fs.Type != unix.NSFS_MAGIC && fs.Type != unix.PROC_SUPER_MAGIC) || unix.Fstat(fd, &stat) != nil {
		return false
	}
	name, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", fd))
	return err == nil && name == fmt.Sprintf("net:[%d]", stat.Ino)
}
