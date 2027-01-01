package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/ipam"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
	"github.com/kubeovn/kube-ovn/v2/internal/policy"
	"github.com/kubeovn/kube-ovn/v2/internal/routing"
	apps "k8s.io/api/apps/v1"
	auth "k8s.io/api/authentication/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"net/http"
	"path/filepath"
	"reflect"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"slices"
	"strings"
	"sync"
	"time"
)

type nodeState struct {
	plan  model.Snapshot
	ready bool
	seen  time.Time
}
type Controller struct {
	client.Client
	Namespace, Backend, FRRNamespace, Listen, TLSDir string
	CNP                                              bool
	Window, PeerPort                                 int
	mu                                               sync.Mutex
	states                                           map[string]*nodeState
	slots                                            map[string]ipam.Slot
}

func (c *Controller) Setup(mgr ctrl.Manager) error {
	c.states = map[string]*nodeState{}
	if err := mgr.Add(c); err != nil {
		return err
	}
	enqueue := handler.EnqueueRequestsFromMapFunc(func(context.Context, client.Object) []reconcile.Request {
		return []reconcile.Request{{NamespacedName: client.ObjectKey{Name: "cluster"}}}
	})
	b := ctrl.NewControllerManagedBy(mgr).Named("network-claims")
	for _, obj := range []client.Object{&core.Pod{}, &core.Node{}, &api.Subnet{}, &api.Network{}, &api.NetworkBinding{}} {
		b = b.Watches(obj, enqueue)
	}
	return b.Complete(c)
}
func (c *Controller) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return ctrl.Result{RequeueAfter: 10 * time.Second}, c.publish(ctx)
}
func (c *Controller) NeedLeaderElection() bool { return true }
func (c *Controller) Start(ctx context.Context) error {
	server := &http.Server{Handler: c, Addr: c.Listen, ReadTimeout: 10 * time.Second, WriteTimeout: 45 * time.Second, IdleTimeout: time.Minute}
	go func() { <-ctx.Done(); _ = server.Close() }()
	err := server.ListenAndServeTLS(filepath.Join(c.TLSDir, "tls.crt"), filepath.Join(c.TLSDir, "tls.key"))
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func (c *Controller) identity(ctx context.Context, header string) (*core.Node, error) {
	raw, ok := strings.CutPrefix(header, "Bearer ")
	if !ok || raw == "" {
		return nil, errors.New("missing token")
	}
	review := &auth.TokenReview{Spec: auth.TokenReviewSpec{Token: raw, Audiences: []string{"fabric-controller"}}}
	if err := c.Create(ctx, review); err != nil {
		return nil, err
	}
	u := review.Status.User
	if !review.Status.Authenticated || !slices.Contains(review.Status.Audiences, "fabric-controller") || u.Username != "system:serviceaccount:"+c.Namespace+":fabric-node" {
		return nil, errors.New("invalid identity")
	}
	names := u.Extra["authentication.kubernetes.io/pod-name"]
	uids := u.Extra["authentication.kubernetes.io/pod-uid"]
	if len(names) != 1 || len(uids) != 1 {
		return nil, errors.New("bound pod token required")
	}
	var p core.Pod
	if err := c.Get(ctx, client.ObjectKey{Namespace: c.Namespace, Name: names[0]}, &p); err != nil {
		return nil, err
	}
	owner := metav1.GetControllerOf(&p)
	if p.DeletionTimestamp != nil || string(p.UID) != uids[0] || p.Spec.ServiceAccountName != "fabric-node" || owner == nil || owner.Name != "fabric-node" || owner.Kind != "DaemonSet" {
		return nil, errors.New("invalid agent pod")
	}
	var ds apps.DaemonSet
	if err := c.Get(ctx, client.ObjectKey{Namespace: c.Namespace, Name: owner.Name}, &ds); err != nil {
		return nil, err
	}
	if ds.UID != owner.UID || ds.DeletionTimestamp != nil {
		return nil, errors.New("stale agent owner")
	}
	var n core.Node
	if err := c.Get(ctx, client.ObjectKey{Name: p.Spec.NodeName}, &n); err != nil {
		return nil, err
	}
	if n.Labels[model.Key+"runtime"] != "worker" || n.DeletionTimestamp != nil {
		return nil, errors.New("inactive worker")
	}
	return &n, nil
}

func (c *Controller) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/readyz" {
		w.WriteHeader(http.StatusOK)
		return
	}
	ctx := r.Context()
	node, err := c.identity(ctx, r.Header.Get("Authorization"))
	if err != nil {
		http.Error(w, "invalid node identity", http.StatusForbidden)
		return
	}
	if r.Method != "POST" {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<20))
	var reply model.Reply
	c.mu.Lock()
	switch r.URL.Path {
	case "/plan":
		var req model.Report
		if err = dec.Decode(&req); err == nil {
			reply, err = c.report(ctx, node, req)
		}
	case "/prepare":
		var req model.Prepare
		if err = dec.Decode(&req); err == nil {
			reply.Pod, err = c.prepare(ctx, node.Name, req)
		}
	case "/signal":
		var req model.Signal
		if err = dec.Decode(&req); err == nil {
			err = c.signal(ctx, node.Name, req)
		}
	default:
		err = errors.New("unknown operation")
	}
	c.mu.Unlock()
	if err != nil {
		log.FromContext(ctx).Error(err, "node request", "node", node.Name, "method", r.URL.Path)
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(reply)
}
func (c *Controller) report(ctx context.Context, n *core.Node, req model.Report) (model.Reply, error) {
	var reply model.Reply
	if req.Backend != c.Backend || n.Name != req.Host.Name || req.Host.UID != "" && req.Host.UID != string(n.UID) {
		return reply, errors.New("node or backend mismatch")
	}
	if n.Labels[model.Key+"node-uid"] != string(n.UID) {
		old := n.DeepCopy()
		n.Labels[model.Key+"node-uid"] = string(n.UID)
		if err := c.Patch(ctx, n, client.MergeFrom(old)); err != nil {
			return reply, err
		}
	}
	t := topology{Client: c.Client}
	if err := t.load(ctx); err != nil {
		return reply, err
	}
	h := req.Host
	h.Labels = n.Labels
	h.UID = string(n.UID)
	plan, err := t.plan(ctx, h, c.Backend)
	if err != nil {
		return reply, err
	}
	if err = policy.Compile(ctx, c.Client, &plan, c.CNP); err != nil {
		return reply, err
	}
	// Pod policy changes do not invalidate the node's topology acknowledgement.
	topologySegments := slices.Clone(plan.Segments)
	for i := range topologySegments {
		topologySegments[i].EgressSources = nil
	}
	rev := model.ID(h.UID, topologySegments, plan.Profiles, plan.Native)
	ready := req.Revision == rev && req.Installed
	bgp, err := plan.BGP(c.PeerPort, nil)
	if err != nil {
		return reply, err
	}
	if c.Backend == "frr-k8s" && ready {
		ready, err = routing.ReconcileFRR(ctx, c.Client, c.FRRNamespace, n.Name, h.UID, bgp)
		if err != nil {
			return reply, err
		}
	} else if c.Backend == "gobgp" {
		ready = ready && req.Ready
	}
	c.states[n.Name] = &nodeState{plan: plan, ready: ready, seen: time.Now()}
	if err = c.record(ctx, plan, ready, t.blocks); err != nil {
		return reply, err
	}
	reply = model.Reply{Snapshot: plan, Revision: rev, Ready: ready}
	return reply, nil
}

func (c *Controller) record(ctx context.Context, p model.Snapshot, ready bool, blocks map[string]api.NodeSubnetBlock) error {
	states := map[string]*api.NodeNetworkState{}
	for _, seg := range p.Segments {
		state := states[seg.NetworkUID]
		if state == nil {
			state = &api.NodeNetworkState{ObjectMeta: metav1.ObjectMeta{Name: "node-" + model.ID(seg.NetworkUID, p.Host.UID)}, Spec: api.NodeNetworkStateSpec{NetworkUID: seg.NetworkUID, NodeUID: p.Host.UID, Roles: []string{"Access"}, Revision: 1, DesiredState: "Active", Transports: []api.NodeTransport{}, Dependencies: []api.Revision{{UID: seg.NetworkUID, Revision: 1}}}}
			states[seg.NetworkUID] = state
		}
		if !seg.Transit {
			item := api.NodeNetworkStateSpecSubnets{SubnetUID: seg.UID, Roles: []string{"Access"}}
			if b, ok := blocks["block-"+model.ID(seg.UID, p.Host.UID)]; ok {
				item.BlockUID = string(b.UID)
			}
			for _, ip := range seg.Hosts {
				item.HostAddresses = append(item.HostAddresses, ip.String())
			}
			state.Spec.Subnets = append(state.Spec.Subnets, item)
		}
		if seg.VNI > 0 && !slices.ContainsFunc(state.Spec.Transports, func(tr api.NodeTransport) bool { return tr.Name == seg.Spec.TransportRef }) {
			tr := api.NodeTransport{Name: seg.Spec.TransportRef, Source: seg.Source, VNI: int64(seg.VNI)}
			if seg.Transit {
				for _, ip := range seg.Gateways {
					tr.TransitAddresses = append(tr.TransitAddresses, ip.String())
				}
			}
			state.Spec.Transports = append(state.Spec.Transports, tr)
		}
	}
	for _, s := range states {
		var existing api.NodeNetworkState
		if err := c.Get(ctx, client.ObjectKeyFromObject(s), &existing); err != nil {
			if client.IgnoreNotFound(err) != nil {
				return err
			}
			if err = c.Create(ctx, s); err != nil {
				return err
			}
		} else {
			s.Spec.Revision = existing.Spec.Revision
			if !reflect.DeepEqual(existing.Spec, s.Spec) {
				s.Spec.Revision++
				existing.Spec = s.Spec
				if err = c.Update(ctx, &existing); err != nil {
					return err
				}
			}
			s = &existing
		}
		phase := "Allocated"
		if ready {
			phase = "Schedulable"
		}
		if s.Status.ObservedGeneration == s.Generation && s.Status.Phase == phase {
			continue
		}
		s.Status.Phase = phase
		s.Status.ObservedGeneration = s.Generation
		if ready {
			s.Status.AppliedRevision = s.Spec.Revision
		}
		if err := c.Status().Update(ctx, s); err != nil {
			return fmt.Errorf("node state: %w", err)
		}
	}
	return nil
}
