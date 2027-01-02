package control

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"testing"

	apps "k8s.io/api/apps/v1"
	auth "k8s.io/api/authentication/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
)

func TestNodeAPI(t *testing.T) {
	ds := &apps.DaemonSet{ObjectMeta: metav1.ObjectMeta{Name: "fabric-node", Namespace: "system", UID: "ds"}}
	pod := &core.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "agent", Namespace: ds.Namespace, UID: "agent",
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(ds, apps.SchemeGroupVersion.WithKind("DaemonSet"))},
		},
		Spec: core.PodSpec{NodeName: "worker", HostNetwork: true, ServiceAccountName: "fabric-node"},
	}
	node := &core.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker", UID: "node", Labels: map[string]string{model.Key + "runtime": "worker"}}}
	review := auth.TokenReviewStatus{
		Authenticated: true, Audiences: []string{"fabric-controller"},
		User: auth.UserInfo{Username: "system:serviceaccount:system:fabric-node", Extra: map[string]auth.ExtraValue{
			"authentication.kubernetes.io/pod-name":  {"agent"},
			"authentication.kubernetes.io/pod-uid":   {"agent"},
			"authentication.kubernetes.io/node-name": {"worker"},
			"authentication.kubernetes.io/node-uid":  {"node"},
		}},
	}
	k := interceptor.NewClient(controlClient(t, ds, pod, node), interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			r, ok := obj.(*auth.TokenReview)
			if !ok {
				return c.Create(ctx, obj, opts...)
			}
			if !slices.Equal(r.Spec.Audiences, []string{"fabric-controller"}) {
				t.Fatalf("unexpected token audience: %v", r.Spec.Audiences)
			}
			r.Status = *review.DeepCopy()
			switch r.Spec.Token {
			case "valid":
			case "wrong audience":
				r.Status.Audiences = []string{"other"}
			case "wrong service account":
				r.Status.User.Username = "system:serviceaccount:other:fabric-node"
			case "unbound":
				delete(r.Status.User.Extra, "authentication.kubernetes.io/pod-uid")
			case "old pod":
				r.Status.User.Extra["authentication.kubernetes.io/pod-uid"] = auth.ExtraValue{"gone"}
			case "other node":
				r.Status.User.Extra["authentication.kubernetes.io/node-name"] = auth.ExtraValue{"elsewhere"}
			case "old node":
				r.Status.User.Extra["authentication.kubernetes.io/node-uid"] = auth.ExtraValue{"old"}
			default:
				r.Status.Authenticated = false
			}
			return nil
		},
	})
	c := Controller{Client: k, Namespace: ds.Namespace, Backend: "gobgp", PeerPort: 179, states: map[string]*nodeState{}}
	if !c.NeedLeaderElection() {
		t.Fatal("node RPC must be handled only by the leader")
	}
	call := func(method, path, token string, body []byte, code int) model.Reply {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), method, path, bytes.NewReader(body))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		c.ServeHTTP(w, req)
		if w.Code != code {
			t.Fatalf("%s %s: HTTP %d, want %d: %s", method, path, w.Code, code, w.Body.String())
		}
		var reply model.Reply
		if w.Code == http.StatusOK && method == http.MethodPost {
			if w.Header().Get("Content-Type") != "application/json" {
				t.Fatalf("content type: %s", w.Header().Get("Content-Type"))
			}
			requireSuccess(t, json.Unmarshal(w.Body.Bytes(), &reply))
		}
		return reply
	}
	call(http.MethodGet, "/readyz", "", nil, http.StatusOK)
	call(http.MethodGet, "/plan", "", nil, http.StatusMethodNotAllowed)
	for _, token := range []string{"", "invalid", "wrong audience", "wrong service account", "unbound", "old pod", "other node", "old node"} {
		call(http.MethodPost, "/plan", token, nil, http.StatusForbidden)
	}
	call(http.MethodPost, "/plan", "valid", []byte("{"), http.StatusBadRequest)
	call(http.MethodPost, "/plan", "valid", []byte(strings.Repeat(" ", 2<<20)+"{}"), http.StatusBadRequest)
	call(http.MethodPost, "/prepare", "valid", []byte("{}"), http.StatusConflict)
	call(http.MethodPost, "/plan", "valid", []byte(`{"Host":{"Name":"elsewhere"},"Backend":"gobgp"}`), http.StatusConflict)
	if len(c.states) != 0 {
		t.Fatal("failed requests registered node")
	}

	report := model.Report{Backend: "gobgp", Host: model.Host{Name: node.Name, Labels: map[string]string{"untrusted": "yes"}}}
	send := func() model.Reply {
		t.Helper()
		body, err := json.Marshal(report)
		requireSuccess(t, err)
		return call(http.MethodPost, "/plan", "valid", body, http.StatusOK)
	}
	first := send()
	if first.Ready || first.Revision == "" || first.Snapshot.Host.UID != "node" ||
		first.Snapshot.Host.Labels["untrusted"] != "" || first.Snapshot.Host.Labels[model.Key+"node-uid"] != "node" {
		t.Fatalf("unexpected registration response: %+v", first)
	}
	report.Installed = true
	report.Revision = first.Revision
	if send().Ready {
		t.Fatal("ready before GoBGP acknowledgement")
	}
	report.Ready = true
	if !send().Ready || !c.states[node.Name].ready {
		t.Fatal("acknowledged topology unavailable")
	}
	gc := call(http.MethodPost, "/gc", "valid", []byte(`{"orphan":"absent","active":"agent"}`), http.StatusOK)
	if !slices.Equal(gc.OrphanClaims, []string{"orphan"}) {
		t.Fatalf("unexpected GC response: %v", gc.OrphanClaims)
	}
	report.Revision = "stale"
	if send().Ready || c.states[node.Name].ready {
		t.Fatal("obsolete revision accepted")
	}
	for _, path := range []string{"/signal", "/prepare", "/unknown"} {
		call(http.MethodPost, path, "valid", []byte("{}"), http.StatusConflict)
	}
	requireSuccess(t, k.Get(t.Context(), client.ObjectKeyFromObject(pod), pod))
	pod.OwnerReferences[0].UID = "replaced"
	requireSuccess(t, k.Update(t.Context(), pod))
	call(http.MethodPost, "/plan", "valid", []byte("{}"), http.StatusForbidden)
	pod.OwnerReferences = nil
	requireSuccess(t, k.Update(t.Context(), pod))
	call(http.MethodPost, "/plan", "valid", []byte("{}"), http.StatusForbidden)
}

func TestRecordNetworkState(t *testing.T) {
	top, host := overlayTopology(t)
	c := Controller{Client: top.Client}
	ctx := t.Context()
	plan, err := top.plan(ctx, host, "gobgp")
	requireSuccess(t, err)
	record := func(ready bool) api.NodeNetworkState {
		t.Helper()
		requireSuccess(t, c.record(ctx, plan, ready, top.blocks))
		var states api.NodeNetworkStateList
		requireSuccess(t, c.List(ctx, &states))
		if len(states.Items) != 1 {
			t.Fatalf("network state count: %d", len(states.Items))
		}
		return states.Items[0]
	}
	first := record(false)
	if first.Spec.NodeUID != host.UID || first.Spec.NetworkUID != "network" || first.Spec.Revision != 1 ||
		first.Status.Phase != "Allocated" || len(first.Spec.Subnets) != 2 || len(first.Spec.Transports) != 1 {
		t.Fatalf("initial state: %+v", first)
	}
	tr := first.Spec.Transports[0]
	if tr.Name != "uplink" || tr.VNI != 8100 || !slices.Equal(tr.TransitAddresses, []string{"172.31.0.1", "fd03::1"}) {
		t.Fatalf("transit state: %+v", tr)
	}
	for _, sub := range first.Spec.Subnets {
		switch sub.SubnetUID {
		case "app":
			if sub.BlockUID == "" || !slices.Equal(sub.HostAddresses, []string{"10.2.0.2", "fd02::2"}) {
				t.Fatalf("L3 state: %+v", sub)
			}
		case "lan":
			if !slices.Equal(sub.ServiceAddresses, []string{"10.1.0.10", "fd01::10"}) {
				t.Fatalf("L2 state: %+v", sub)
			}
		default:
			t.Fatalf("unexpected access subnet: %+v", sub)
		}
	}
	ready := record(true)
	if ready.Status.Phase != "Schedulable" || ready.Status.AppliedRevision != 1 || record(true).ResourceVersion != ready.ResourceVersion {
		t.Fatalf("unstable acknowledgement: %+v", ready)
	}
	for i := range plan.Segments {
		if plan.Segments[i].Name == "lan" {
			plan.Segments[i].Hosts[0] = netip.MustParseAddr("10.1.0.27")
		}
	}
	changed := record(false)
	if changed.Status.Phase != "Allocated" || changed.Spec.Revision != 2 || changed.Status.AppliedRevision != 1 {
		t.Fatalf("unexpected reconfiguration: %+v", changed)
	}
	if got := record(true).Status.AppliedRevision; got != 2 {
		t.Fatalf("acknowledged revision: %d", got)
	}
}
