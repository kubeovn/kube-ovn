package main

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/containernetworking/cni/pkg/skel"
	"github.com/containernetworking/cni/pkg/types"
	"github.com/containernetworking/cni/pkg/version"
	"github.com/kubeovn/kube-ovn/v2/internal/wire"
)

const (
	podNamespaceArg = "K8S_POD_NAMESPACE"
	podNameArg      = "K8S_POD_NAME"
	podUIDArg       = "K8S_POD_UID"
)

func command(op string) func(*skel.CmdArgs) error {
	return func(args *skel.CmdArgs) error {
		var conf struct {
			CNIVersion  string            `json:"cniVersion"`
			Socket      string            `json:"socket"`
			Valid       []wire.Attachment `json:"cni.dev/valid-attachments"`
			Attachments []wire.Attachment `json:"cni.dev/attachments"`
		}
		if err := json.Unmarshal(args.StdinData, &conf); err != nil {
			return err
		}
		if conf.CNIVersion != wire.Version100 && conf.CNIVersion != wire.Version110 {
			return fmt.Errorf("unsupported CNI version %s", conf.CNIVersion)
		}
		if conf.Socket == "" {
			conf.Socket = wire.DefaultSocketPath
		}
		if op == wire.CommandGC {
			// Older runtimes use the original CNI 1.1 field name.
			if conf.Valid == nil {
				conf.Valid = conf.Attachments
			}
			for _, attachment := range conf.Valid {
				if attachment.ContainerID == "" || attachment.IfName == "" {
					return fmt.Errorf("incomplete GC attachment")
				}
			}
		}
		values := map[string]string{}
		for _, arg := range strings.Split(args.Args, ";") {
			key, value, _ := strings.Cut(arg, "=")
			values[key] = value
		}
		req := wire.Request{Command: op, ContainerID: args.ContainerID, IfName: args.IfName, Netns: args.Netns, Namespace: values[podNamespaceArg], Pod: values[podNameArg], UID: values[podUIDArg], Valid: conf.Valid}
		res, err := wire.Call(conf.Socket, req)
		if err != nil {
			return err
		}
		if op == wire.CommandAdd {
			if res == nil {
				return fmt.Errorf("empty ADD response")
			}
			return types.PrintResult(res, conf.CNIVersion)
		}
		return nil
	}
}

func main() {
	skel.PluginMainFuncs(skel.CNIFuncs{
		Add:    command(wire.CommandAdd),
		Del:    command(wire.CommandDel),
		Check:  command(wire.CommandCheck),
		GC:     command(wire.CommandGC),
		Status: command(wire.CommandStatus),
	}, version.PluginSupports(wire.Version100, wire.Version110), "KubeOVN fabric CNI")
}
