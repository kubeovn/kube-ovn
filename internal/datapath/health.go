package datapath

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"path/filepath"
	"strings"
)

const (
	maxVersionReply  = 16 << 10
	versionRequestID = 1
)

// CheckDaemon speaks the unixctl JSON-RPC protocol directly. A socket
// left behind by a dead process is insufficient evidence of liveness.
func CheckDaemon(ctx context.Context, run, name string) error {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", filepath.Join(run, name+".ctl"))
	if err != nil {
		return err
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		return err
	}
	request := struct {
		Method string   `json:"method"`
		Params []string `json:"params"`
		ID     int      `json:"id"`
	}{"version", []string{}, versionRequestID}
	if err := json.NewEncoder(conn).Encode(request); err != nil {
		return err
	}
	var reply struct {
		ID     int
		Result string
		Error  any
	}
	if err := json.NewDecoder(io.LimitReader(conn, maxVersionReply)).Decode(&reply); err != nil {
		return err
	}
	if reply.ID != versionRequestID || reply.Error != nil || strings.TrimSpace(reply.Result) == "" {
		return errors.New("invalid unixctl version response")
	}
	return nil
}
