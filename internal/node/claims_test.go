package node

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/vishvananda/netns"
	dra "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	plugin "k8s.io/dynamic-resource-allocation/kubeletplugin"

	"github.com/kubeovn/kube-ovn/v2/internal/model"
	"github.com/kubeovn/kube-ovn/v2/internal/wire"
)

func claimFixture(t *testing.T) (*agent, *testController, *dra.ResourceClaim) {
	t.Helper()
	plan, pod, _ := linkFixture()
	plan.Host = model.Host{Name: "worker", UID: "node-1"}
	pod.Namespace, pod.Name, pod.UID, pod.ClaimUID = "team", "demo", "pod-1", "claim-1"
	controller := &testController{plan: plan, pod: pod}
	dir := t.TempDir()
	a := &agent{
		Config: Config{Name: "worker", Data: dir, Control: "controller"},
		client: &http.Client{Transport: controller}, tokenPath: filepath.Join(dir, "token"),
		entries: map[string]entry{}, plan: plan, revision: "v1", applied: time.Now(),
	}
	if err := os.WriteFile(a.tokenPath, []byte("token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a.readyUntil.Store(time.Now().Add(time.Minute).Unix())
	claim := &dra.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Namespace: pod.Namespace, Name: "claim", UID: types.UID(pod.ClaimUID)}}
	claim.OwnerReferences = []metav1.OwnerReference{{Kind: model.PodKind, UID: types.UID(pod.UID), Controller: new(true)}}
	claim.Status.Allocation = &dra.AllocationResult{Devices: dra.DeviceAllocationResult{Results: []dra.DeviceRequestAllocationResult{
		{Request: "nic", Driver: model.Driver, Pool: "pool", Device: "ip"},
		{Request: "extra", Driver: model.Driver, Pool: "lan", Device: "mac"},
	}}}
	return a, controller, claim
}

func TestPrepareBatch(t *testing.T) {
	a, c, claim := claimFixture(t)
	ctx := t.Context()
	missing, empty, foreign := claim.DeepCopy(), claim.DeepCopy(), claim.DeepCopy()
	missing.UID, missing.Status.Allocation = "missing", nil
	empty.UID, empty.Status.Allocation = "empty", &dra.AllocationResult{}
	foreign.UID = "foreign"
	foreign.Status.Allocation.Devices.Results[1].Driver = "other.io"
	for range 2 {
		res, err := a.PrepareResourceClaims(ctx, []*dra.ResourceClaim{missing, empty, claim, foreign})
		if err != nil || len(res) != 4 {
			t.Fatal(res, err)
		}
		for _, uid := range []types.UID{"missing", "empty", "foreign"} {
			if res[uid].Err == nil || len(res[uid].Devices) > 0 {
				t.Fatalf("bad result for %s: %+v", uid, res[uid])
			}
		}
		want := []plugin.Device{
			{Requests: []string{"nic"}, PoolName: "pool", DeviceName: "ip"},
			{Requests: []string{"extra"}, PoolName: "lan", DeviceName: "mac"},
		}
		if r := res[claim.UID]; r.Err != nil || !reflect.DeepEqual(r.Devices, want) {
			t.Fatalf("devices: %+v", r)
		}
	}
	stale := claim.DeepCopy()
	stale.Namespace = "other"
	if err := a.prepare(ctx, stale); err == nil || !strings.Contains(err.Error(), "identity") {
		t.Fatal(err)
	}
	c.pod.UID = "replacement"
	if err := a.prepare(ctx, claim); err == nil || !strings.Contains(err.Error(), "allocation changed") {
		t.Fatal(err)
	}
	if len(a.entries) != 1 || a.entries[string(claim.UID)].Pod.UID != "pod-1" {
		t.Fatalf("mutated journal: %+v", a.entries)
	}
}

func TestReleaseFenceAcrossRestart(t *testing.T) {
	a, c, claim := claimFixture(t)
	ctx := t.Context()
	key := plugin.NamespacedObject{Namespace: claim.Namespace, Name: claim.Name, UID: claim.UID}
	release := func(k plugin.NamespacedObject) error {
		t.Helper()
		res, err := a.UnprepareResourceClaims(ctx, []plugin.NamespacedObject{k})
		if err != nil || len(res) != 1 {
			t.Fatal(res, err)
		}
		return res[k.UID]
	}
	reload := func() {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(a.Data, "claims"))
		if err != nil {
			t.Fatal(err)
		}
		a.entries = nil
		if err := json.Unmarshal(data, &a.entries); err != nil {
			t.Fatal(err)
		}
	}
	c.pod.ClaimUID = "other"
	if err := a.prepare(ctx, claim); err == nil || !strings.Contains(err.Error(), "invalid controller") {
		t.Fatal(err)
	}
	reload()
	if e := a.entries[string(key.UID)]; e.Claim.Claim != claim.Name || e.Pod.UID != "" {
		t.Fatalf("invalid prepare intent: %+v", e)
	}
	c.pod.ClaimUID = string(key.UID)
	if err := a.prepare(ctx, claim); err != nil {
		t.Fatal(err)
	}
	stale := key
	stale.Name = "other"
	if err := release(stale); err == nil || c.last.Phase != "" {
		t.Fatalf("stale release: %v, %+v", err, c.last)
	}
	c.fail = "Released"
	if err := release(key); err == nil || c.last.ClaimUID != string(key.UID) || c.last.PodUID != c.pod.UID {
		t.Fatalf("lost reply: %v, %+v", err, c.last)
	}
	reload()
	if e := a.entries[string(key.UID)]; !e.Releasing || e.Bound {
		t.Fatalf("lost release fence: %+v", e)
	}
	if err := a.prepare(ctx, claim); err == nil || !strings.Contains(err.Error(), "release in progress") {
		t.Fatal(err)
	}
	req := wire.Request{Command: "ADD", ContainerID: "sandbox", IfName: "eth0", Namespace: c.pod.Namespace, Pod: c.pod.Name, UID: c.pod.UID}
	if _, err := a.handle(ctx, req, &wire.Sandbox{}); err == nil || !strings.Contains(err.Error(), "expected one") {
		t.Fatalf("ADD during release: %v", err)
	}
	c.fail = ""
	if err := release(key); err != nil {
		t.Fatal(err)
	}
	reload()
	if len(a.entries) != 0 {
		t.Fatalf("stale entries: %+v", a.entries)
	}
	c.fail = "Released"
	if err := release(key); err != nil {
		t.Fatal(err)
	}
}

func TestJournalWriteFailure(t *testing.T) {
	a, _, claim := claimFixture(t)
	a.Data = filepath.Join(a.Data, "missing")
	if err := a.prepare(t.Context(), claim); !os.IsNotExist(err) || len(a.entries) != 0 {
		t.Fatalf("prepare write: %v, %+v", err, a.entries)
	}
	e := entry{Claim: model.Prepare{UID: string(claim.UID)}, Bound: true}
	a.entries[e.Claim.UID] = e
	if err := a.detach(t.Context(), e, true); !os.IsNotExist(err) || !a.entries[e.Claim.UID].Bound {
		t.Fatalf("release write: %v, %+v", err, a.entries)
	}
}

func TestMissingWorkloadPort(t *testing.T) {
	a, c, claim := claimFixture(t)
	if err := a.prepare(t.Context(), claim); err != nil {
		t.Fatal(err)
	}
	delete(c.plan.WorkloadPorts, "primary")
	req := wire.Request{Command: "ADD", Namespace: claim.Namespace, Pod: c.pod.Name, UID: c.pod.UID, ContainerID: "sandbox", IfName: "eth0"}
	if _, err := a.handle(t.Context(), req, &wire.Sandbox{}); err == nil || !strings.Contains(err.Error(), "missing workload port") {
		t.Fatalf("stale ADD: %v", err)
	}
	if e := a.entries[string(claim.UID)]; e.Request.ContainerID != "" || e.Bound {
		t.Fatalf("stale ADD changed journal: %+v", e)
	}
	c.plan.WorkloadPorts["primary"] = "ether"
	if a.portsReady(c.pod) {
		t.Fatal("accepted policy for another switch")
	}
	c.plan.WorkloadPorts["primary"] = "ip"
	delete(c.plan.WorkloadPorts, "extra")
	if a.portsReady(c.pod) {
		t.Fatal("accepted deleted MAC-only attachment")
	}
	c.plan.WorkloadPorts["extra"] = "ether"
	if !a.portsReady(c.pod) {
		t.Fatal("failed to recover MAC-only attachment")
	}
}

func TestSandboxOwnership(t *testing.T) {
	a, c, claim := claimFixture(t)
	ctx := t.Context()
	if err := a.prepare(ctx, claim); err != nil {
		t.Fatal(err)
	}
	id := string(claim.UID)
	req := wire.Request{Command: "CHECK", Namespace: claim.Namespace, Pod: c.pod.Name, UID: c.pod.UID, ContainerID: "sandbox", IfName: "eth0"}
	check := func(r wire.Request, want string) {
		t.Helper()
		_, err := a.handle(ctx, r, &wire.Sandbox{})
		if (err == nil) != (want == "") || err != nil && !strings.Contains(err.Error(), want) {
			t.Fatalf("%+v: %v, want %q", r, err, want)
		}
	}
	check(req, "not bound")
	e := a.entries[id]
	e.Request, e.Bound = req, true
	a.entries[id] = e
	stale := req
	stale.UID = "old"
	check(stale, "another allocation")
	stale.Command = "DEL"
	check(stale, "")
	check(wire.Request{Command: "GC", Valid: []wire.Attachment{{ContainerID: req.ContainerID, IfName: req.IfName}}}, "")
	if !a.entries[id].Bound {
		t.Fatal("lost current sandbox")
	}
	other := req
	other.ContainerID = "replacement"
	check(other, "still attached")
	check(wire.Request{Command: "UNKNOWN"}, "unknown command")
	check(wire.Request{Command: "ADD"}, "incomplete")
	check(wire.Request{Command: "STATUS"}, "")
	a.readyUntil.Store(0)
	check(wire.Request{Command: "PING"}, "")
	check(wire.Request{Command: "STATUS"}, "not ready")
	if err := a.prepare(ctx, claim); err == nil {
		t.Fatal("prepared on unavailable node")
	}
}

func TestPlanIdentityAndPluginErrors(t *testing.T) {
	a, c, _ := claimFixture(t)
	a.readyUntil.Store(0)
	if err := a.sync(t.Context()); err != nil || !a.ready() {
		t.Fatalf("refresh: %v", err)
	}
	c.plan.Host.UID = "other"
	if err := a.sync(t.Context()); err == nil || !strings.Contains(err.Error(), "plan identity") || a.plan.Host.UID != "node-1" {
		t.Fatalf("identity: %v, %+v", err, a.plan.Host)
	}
	ctx, stop := context.WithCancelCause(t.Context())
	defer stop(nil)
	a.stop = stop
	a.HandleError(ctx, plugin.ErrRecoverable, "transient")
	if ctx.Err() != nil {
		t.Fatal(ctx.Err())
	}
	fatal := errors.New("fatal")
	a.HandleError(ctx, fatal, "permanent")
	if !errors.Is(context.Cause(ctx), fatal) {
		t.Fatalf("cause: %v", context.Cause(ctx))
	}
}

func TestFailedAddIntentAndGarbageCollection(t *testing.T) {
	a, c, claim := claimFixture(t)
	ctx := t.Context()
	ports := &testPorts{hosts: map[string]string{}}
	a.ports = ports
	if err := a.prepare(ctx, claim); err != nil {
		t.Fatal(err)
	}
	// The missing sandbox fails before any veth creation. The intent must
	// survive for GC even when no host link ever existed.
	req := wire.Request{Command: "ADD", ContainerID: t.TempDir(), IfName: "eth0", Namespace: c.pod.Namespace, Pod: c.pod.Name, UID: c.pod.UID}
	sandbox := &wire.Sandbox{Namespace: netns.None(), RouteFD: -1}
	if _, err := a.handle(ctx, req, sandbox); err == nil || !strings.Contains(err.Error(), "separate pod network namespace") {
		t.Fatal(err)
	}
	id := string(claim.UID)
	e := a.entries[id]
	if e.Bound || e.Request.ContainerID != req.ContainerID || c.last.Phase != "" {
		t.Fatalf("failed ADD: %+v, %+v", e, c.last)
	}
	gc := wire.Request{Command: "GC"}
	if _, err := a.handle(ctx, gc, nil); err == nil || a.entries[id].Request.ContainerID != req.ContainerID {
		t.Fatalf("GC accepted a missing attachment list: %v", err)
	}
	// Simulate a stale OVS binding. GC must retain its intent until cleanup succeeds.
	ports.hosts["extra"] = "stale"
	gc.Valid = []wire.Attachment{}
	if _, err := a.handle(ctx, gc, nil); err == nil || a.entries[id].Request.ContainerID == "" {
		t.Fatalf("lost cleanup intent: %v", err)
	}
	delete(ports.hosts, "extra")
	if _, err := a.handle(ctx, gc, nil); err != nil {
		t.Fatal(err)
	}
	if a.entries[id].Request.ContainerID != "" || c.last.Phase != "Prepared" || c.last.IfName != "eth0" {
		t.Fatalf("GC: %+v, %+v", a.entries[id], c.last)
	}
	if _, err := a.handle(ctx, gc, nil); err != nil {
		t.Fatal(err)
	}
}

func TestControllerTokenRotation(t *testing.T) {
	a, _, _ := claimFixture(t)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.Header.Get("Content-Type") != "application/json" || r.URL.Path != "/signal" {
			t.Errorf("unexpected request: %s %s %s", r.Method, r.URL, r.Header.Get("Content-Type"))
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var sig model.Signal
		if err := json.NewDecoder(r.Body).Decode(&sig); err != nil || sig.Phase != "Prepared" {
			t.Errorf("bad signal: %+v, %v", sig, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch r.Header.Get("Authorization") {
		case "Bearer token":
			http.Error(w, "expired", http.StatusUnauthorized)
		case "Bearer rotated":
			w.Write([]byte(`{"Ready":true}`))
		default:
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer server.Close()
	a.Control = strings.TrimPrefix(server.URL, "https://")
	a.client = server.Client()
	signal := model.Signal{Phase: "Prepared"}
	if _, err := a.post(t.Context(), "/signal", signal); err == nil || !strings.Contains(err.Error(), "401 Unauthorized: expired") {
		t.Fatal(err)
	}
	if err := os.WriteFile(a.tokenPath, []byte("rotated\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if reply, err := a.post(t.Context(), "/signal", signal); err != nil || !reply.Ready {
		t.Fatal(reply, err)
	}
	if err := os.Remove(a.tokenPath); err != nil {
		t.Fatal(err)
	}
	if _, err := a.post(t.Context(), "/signal", signal); !os.IsNotExist(err) {
		t.Fatalf("used stale credentials: %v", err)
	}
}

func TestRouteReadiness(t *testing.T) {
	s, _, _ := linkFixture()
	if hasRoutes(s) {
		t.Fatal("local-only network needs BGP readiness")
	}
	s.Segments[1].VNI = 11
	if !hasRoutes(s) {
		t.Fatal("EVPN segment ignored")
	}
	s.Segments[1].VNI = 0
	s.Segments[0].Spec.L3Mode = "Route"
	if !hasRoutes(s) {
		t.Fatal("native routed segment ignored")
	}
}

func TestCollectClaimsAfterMissedUnprepare(t *testing.T) {
	a, c, claim := claimFixture(t)
	ctx := t.Context()
	ports := &testPorts{hosts: map[string]string{"extra": "wrong-owner"}}
	a.ports = ports
	if err := a.prepare(ctx, claim); err != nil {
		t.Fatal(err)
	}
	uid := string(claim.UID)
	e := a.entries[uid]
	e.Request = wire.Request{ContainerID: "unprepared", IfName: "eth0"}
	e.Bound = true
	a.entries[uid] = e
	if err := a.collectClaims(ctx); err != nil || c.candidates != nil {
		t.Fatalf("probed a healthy binding: %v %v", err, c.candidates)
	}
	delete(a.plan.WorkloadPorts, "primary")
	c.fail = "GC"
	if err := a.collectClaims(ctx); err == nil || !a.entries[uid].Bound {
		t.Fatal("failed owner lookup changed binding")
	}
	c.fail = ""
	c.orphans = []string{"unrequested"}
	if err := a.collectClaims(ctx); err != nil || c.candidates[uid] != e.Pod.UID || !a.entries[uid].Bound {
		t.Fatalf("unconfirmed claim: %v, %v", err, c.candidates)
	}
	c.orphans = []string{uid, uid}
	if err := a.collectClaims(ctx); err == nil || !a.entries[uid].Releasing || c.last.Phase != "" {
		t.Fatal("released a claim before port cleanup")
	}
	delete(ports.hosts, "extra")
	c.fail = "Released"
	if err := a.collectClaims(ctx); err == nil || a.entries[uid].Request.ContainerID != "" {
		t.Fatal("lost cleanup fence")
	}
	c.fail = ""
	if err := a.collectClaims(ctx); err != nil || len(a.entries) != 0 || c.last.ClaimUID != uid || c.last.Phase != "Released" {
		t.Fatalf("retry: %v, %+v", err, c.last)
	}
	if err := a.collectClaims(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestCollectPartialPrepare(t *testing.T) {
	a, c, claim := claimFixture(t)
	c.pod = model.Pod{}
	if err := a.prepare(t.Context(), claim); err == nil {
		t.Fatal("expected incomplete Prepare")
	}
	c.orphans = []string{string(claim.UID)}
	if err := a.collectClaims(t.Context()); err != nil || len(a.entries) != 0 || c.candidates[string(claim.UID)] != "pod-1" || c.last.Phase != "Released" {
		t.Fatalf("partial Prepare: %v, %v, %+v", err, c.candidates, c.last)
	}
}

func TestPlanCleanupSurvivesRestart(t *testing.T) {
	a, _, _ := claimFixture(t)
	ctx := t.Context()
	load := func() planRecord {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(a.Data, planJournal))
		if err != nil {
			t.Fatal(err)
		}
		var record planRecord
		if err := json.Unmarshal(data, &record); err != nil {
			t.Fatal(err)
		}
		return record
	}
	next := model.Snapshot{Host: a.plan.Host, Segments: []model.Segment{{UID: "partial", VNI: 11001, HostName: "kh1"}}}
	fail := func(_ context.Context, _, _ model.Snapshot, _ []model.Segment) error {
		if len(load().Pending) != 1 {
			t.Fatal("missing intent before OVS update")
		}
		return errors.New("interrupted after OVS update")
	}
	for range 2 {
		if err := a.applyPlan(ctx, next, fail); err == nil {
			t.Fatal("accepted failed update")
		}
		record := load()
		if model.ID(record.Snapshot) != model.ID(a.plan) {
			t.Fatal("published an incomplete plan")
		}
		a.plan, a.pending = record.Snapshot, record.Pending
	}
	empty := model.Snapshot{Host: next.Host}
	recoverPlan := func(_ context.Context, desired, previous model.Snapshot, pending []model.Segment) error {
		if len(desired.Segments) != 0 || len(previous.Segments) == 0 || len(pending) != 1 || pending[0].VNI != 11001 || pending[0].HostName != "kh1" {
			t.Fatalf("incomplete recovery inventory: %+v", pending)
		}
		return nil
	}
	if err := a.applyPlan(ctx, empty, recoverPlan); err != nil {
		t.Fatal(err)
	}
	if record := load(); len(record.Pending) != 0 || len(record.Segments) != 0 || len(a.pending) != 0 {
		t.Fatalf("uncollected state: %+v", record)
	}
}
