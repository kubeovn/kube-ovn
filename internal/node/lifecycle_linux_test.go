package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kubeovn/kube-ovn/v2/internal/model"
	"github.com/kubeovn/kube-ovn/v2/internal/ovn"
	"github.com/kubeovn/kube-ovn/v2/internal/wire"
	dra "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	plugin "k8s.io/dynamic-resource-allocation/kubeletplugin"
)

type testController struct {
	plan model.Snapshot
	pod  model.Pod
	fail string
	last model.Signal
}

func (c *testController) RoundTrip(r *http.Request) (*http.Response, error) {
	defer r.Body.Close()
	var reply model.Reply
	switch r.URL.Path {
	case "/plan":
		reply = model.Reply{Snapshot: c.plan, Revision: "v1", Ready: true}
	case "/prepare":
		reply.Pod = c.pod
	case "/signal":
		var signal model.Signal
		if err := json.NewDecoder(r.Body).Decode(&signal); err != nil {
			return nil, err
		}
		c.last = signal
		if signal.Phase == c.fail {
			return nil, errors.New("lost signal reply")
		}
	default:
		return nil, errors.New("unknown request")
	}
	data, err := json.Marshal(reply)
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(data))}, nil
}

// Runs inside TestSandboxLinks' isolated host with a separate pod netns.
func testLifecycle(t *testing.T, dir, netns string) {
	plan, pod, req := linkFixture()
	plan.Host = model.Host{Name: "worker", UID: "node-id"}
	pod.Namespace, pod.Name, pod.UID, pod.ClaimUID = "ns", "demo", "pod-id", "claim-id"
	req.Namespace, req.Pod, req.UID, req.Netns = pod.Namespace, pod.Name, pod.UID, netns
	controller := &testController{plan: plan, pod: pod}
	a := &agent{
		Config:  Config{Name: plan.Host.Name, Data: dir, Control: "controller", OVS: ovn.Client{Run: dir}},
		entries: map[string]entry{}, plan: plan, revision: "v1", applied: time.Now(),
		tokenPath: filepath.Join(dir, "token"), client: &http.Client{Transport: controller},
	}
	if err := os.WriteFile(a.tokenPath, []byte("token"), 0o600); err != nil {
		t.Fatal(err)
	}
	a.readyUntil.Store(time.Now().Add(time.Minute).Unix())
	ctx, cancel := context.WithCancel(t.Context())
	socket := filepath.Join(dir, "cni.sock")
	done := make(chan error, 1)
	go func() { done <- wire.Serve(ctx, socket, a.handle) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	for deadline := time.Now().Add(2 * time.Second); ; {
		if _, err := os.Stat(socket); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("socket not ready")
		}
		time.Sleep(time.Millisecond)
	}
	claim := &dra.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Namespace: pod.Namespace, Name: "claim", UID: types.UID(pod.ClaimUID)}}
	claim.Status.Allocation = &dra.AllocationResult{Devices: dra.DeviceAllocationResult{Results: []dra.DeviceRequestAllocationResult{
		{Request: "nic", Driver: model.Driver, Pool: "pool", Device: "device"},
	}}}
	prepare := func() error {
		res, err := a.PrepareResourceClaims(ctx, []*dra.ResourceClaim{claim})
		if err != nil {
			t.Fatal(err)
		}
		r := res[claim.UID]
		if r.Err == nil && (len(r.Devices) != 1 || r.Devices[0].DeviceName != "device") {
			t.Fatal("unexpected devices", r.Devices)
		}
		return r.Err
	}
	for range 2 {
		if err := prepare(); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{a.tokenPath, "/proc/self/ns/mnt"} {
		invalid := req
		invalid.Command, invalid.Netns = "ADD", path
		if _, err := wire.Call(socket, invalid); err == nil || err.Error() != "invalid network namespace" {
			t.Fatalf("expected descriptor rejection for %s, got %v", path, err)
		}
	}
	call := func(command string, wantErr bool) {
		t.Helper()
		req.Command = command
		result, err := wire.Call(socket, req)
		if (err != nil) != wantErr {
			t.Fatalf("%s wantErr=%t: %v", command, wantErr, err)
		}
		if command == "ADD" && !wantErr {
			if result == nil || len(result.IPs) != 3 || result.IPs[0].Address.String() != "10.10.0.2/24" || result.IPs[1].Gateway.String() != "fd00::1" || result.Interfaces[*result.IPs[0].Interface].Sandbox != netns {
				t.Fatalf("bad CNI result over socket: %+v", result)
			}
			a.mu.Lock()
			signal := controller.last
			a.mu.Unlock()
			if signal.Phase != "Bound" || signal.IfName != req.IfName {
				t.Fatalf("bad signal: %+v", signal)
			}
		}
	}
	failSignal := func(phase string) {
		a.mu.Lock()
		defer a.mu.Unlock()
		controller.fail = phase
	}
	reload := func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		data, err := os.ReadFile(filepath.Join(dir, "claims"))
		if err != nil {
			t.Fatal(err)
		}
		a.entries = nil
		if err := json.Unmarshal(data, &a.entries); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("FAIL_BIND", "1")
	call("ADD", true)
	t.Setenv("FAIL_BIND", "")
	reload()
	req.ContainerID = "replacement"
	primary, _ := linkIdentity(pod.Ports[1], req)
	t.Setenv("PRIMARY_VETH", primary)
	call("ADD", false)
	failSignal("Bound")
	call("ADD", true)
	failSignal("")
	reload()
	call("CHECK", false)
	req.UID = "old-pod"
	call("DEL", false)
	req.UID = pod.UID
	req.Valid = []wire.Attachment{{ContainerID: req.ContainerID, IfName: req.IfName}}
	call("GC", false)
	req.Valid = nil
	call("CHECK", false)
	call("GC", false)
	call("CHECK", true)
	call("ADD", false)
	call("DEL", false)
	call("DEL", false)
	call("ADD", false)
	unprepare := func() error {
		res, err := a.UnprepareResourceClaims(ctx, []plugin.NamespacedObject{{
			NamespacedName: types.NamespacedName{Namespace: claim.Namespace, Name: claim.Name}, UID: claim.UID,
		}})
		if err != nil {
			t.Fatal(err)
		}
		return res[claim.UID]
	}
	failSignal("Released")
	if unprepare() == nil {
		t.Fatal("lost release response ignored")
	}
	reload()
	failSignal("")
	call("ADD", true)
	if prepare() == nil {
		t.Fatal("accepted prepare during release")
	}
	for range 2 {
		if err := unprepare(); err != nil {
			t.Fatal(err)
		}
	}
	reload()
	if len(a.entries) != 0 {
		t.Fatal("released journal entry survived")
	}
}
