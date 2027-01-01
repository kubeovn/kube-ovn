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
		if conf.CNIVersion != "1.0.0" && conf.CNIVersion != "1.1.0" {
			return fmt.Errorf("unsupported CNI version %s", conf.CNIVersion)
		}
		if conf.Socket == "" {
			conf.Socket = "/run/kubeovn/cni.sock"
		}
		if op == "GC" {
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
		req := wire.Request{Command: op, ContainerID: args.ContainerID, IfName: args.IfName, Netns: args.Netns, Namespace: values["K8S_POD_NAMESPACE"], Pod: values["K8S_POD_NAME"], UID: values["K8S_POD_UID"], Valid: conf.Valid}
		res, err := wire.Call(conf.Socket, req)
		if err != nil {
			return err
		}
		if op == "ADD" {
			if res == nil {
				return fmt.Errorf("empty ADD response")
			}
			return types.PrintResult(res, conf.CNIVersion)
		}
		return nil
	}
}

func main() {
	skel.PluginMainFuncs(skel.CNIFuncs{Add: command("ADD"), Del: command("DEL"), Check: command("CHECK"), GC: command("GC"), Status: command("STATUS")}, version.PluginSupports("1.0.0", "1.1.0"), "KubeOVN fabric CNI")
}
