package main

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/containernetworking/cni/pkg/skel"
	current "github.com/containernetworking/cni/pkg/types/100"

	"github.com/kubeovn/kube-ovn/v2/internal/wire"
	"github.com/kubeovn/kube-ovn/v2/test"
)

func TestCommand(t *testing.T) {
	received := make(chan wire.Request, 3)
	path := test.Socket(t, func(_ context.Context, req wire.Request, _ *wire.Sandbox) (*current.Result, error) {
		if req.Command == "STATUS" {
			return nil, errors.New("agent offline")
		}
		received <- req
		return nil, nil
	})
	args := &skel.CmdArgs{
		ContainerID: "cid", IfName: "net1", Netns: "/ns/pod",
		Args:      "K8S_POD_NAME=demo;IgnoreUnknown=1;K8S_POD_NAMESPACE=team;K8S_POD_UID=uid",
		StdinData: []byte(fmt.Sprintf(`{"cniVersion":"1.0.0","socket":%q}`, path)),
	}
	if err := command("DEL")(args); err != nil {
		t.Fatal(err)
	}
	want := wire.Request{Command: "DEL", ContainerID: "cid", IfName: "net1", Netns: "/ns/pod", Namespace: "team", Pod: "demo", UID: "uid"}
	if got := <-received; !reflect.DeepEqual(got, want) {
		t.Fatalf("DEL request: %+v", got)
	}
	if err := command("STATUS")(args); err == nil || err.Error() != "agent offline" {
		t.Fatalf("STATUS: %v", err)
	}
	for _, tc := range []struct {
		fields string
		want   []wire.Attachment
	}{
		{`"cni.dev/valid-attachments":[{"containerID":"a","ifname":"net1"}]`, []wire.Attachment{{ContainerID: "a", IfName: "net1"}}},
		{`"cni.dev/valid-attachments":[]`, []wire.Attachment{}},
	} {
		conf := fmt.Sprintf(`{"cniVersion":"1.1.0","socket":%q,%s}`, path, tc.fields)
		if err := command("GC")(&skel.CmdArgs{StdinData: []byte(conf)}); err != nil {
			t.Fatal(err)
		}
		if got := <-received; got.Command != "GC" || !reflect.DeepEqual(got.Valid, tc.want) {
			t.Errorf("GC request: %+v", got)
		}
	}
}

func TestRejectInvalidConfig(t *testing.T) {
	for _, tc := range []struct{ conf, want string }{
		{"{", "unexpected end"},
		{`{"cniVersion":"0.4.0"}`, "unsupported CNI version"},
		{`{"cniVersion":"1.1.0"}`, "GC requires"},
		{`{"cniVersion":"1.1.0","cni.dev/valid-attachments":null}`, "GC requires"},
		{`{"cniVersion":"1.1.0","cni.dev/valid-attachments":[{"containerID":"a"}]}`, "incomplete GC attachment"},
		{`{"cniVersion":"1.1.0","cni.dev/valid-attachments":[{"ifname":"eth0"}]}`, "incomplete GC attachment"},
	} {
		err := command("GC")(&skel.CmdArgs{StdinData: []byte(tc.conf)})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want %q", tc.conf, err, tc.want)
		}
	}
}
