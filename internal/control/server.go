package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	apps "k8s.io/api/apps/v1"
	auth "k8s.io/api/authentication/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/ipam"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
	"github.com/kubeovn/kube-ovn/v2/internal/policy"
	"github.com/kubeovn/kube-ovn/v2/internal/routing"
)

const (
	ServiceAccountPrefix = "system:serviceaccount:"
	ControllerIdentity   = "fabric-controller"
	nodeIdentity         = "fabric-node"
	ReadyPath            = "/readyz"
	publishInterval      = 10 * time.Second
	readTimeout          = 10 * time.Second
	writeTimeout         = 45 * time.Second
	idleTimeout          = time.Minute
	maxRequestBytes      = 2 << 20
)

type nodeState struct {
	plan   model.Snapshot
	unused map[types.UID]bool
	ready  bool
	seen   time.Time
}
type Controller struct {
	client.Client
	apiServer                                        netip.AddrPort
	Namespace, Backend, FRRNamespace, Listen, TLSDir string
	CNP                                              bool
	Window, PeerPort                                 int
	mu                                               sync.Mutex
	states                                           map[string]*nodeState
	slots                                            map[string]ipam.Slot
}

func (c *Controller) Setup(mgr ctrl.Manager) error {
	// Use only the controller's trusted bootstrap address. DNS names and
	// loopback kubeconfigs do not identify a target routable from every node.
	if server, err := url.Parse(mgr.GetConfig().Host); err == nil && server.Scheme == "https" {
		if endpoint, err := netip.ParseAddrPort(server.Host); err == nil && endpoint.Port() != 0 && endpoint.Addr().IsGlobalUnicast() {
			c.apiServer = endpoint
		}
	}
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
	if err := c.collectTopology(ctx); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: publishInterval}, c.publish(ctx)
}
func (c *Controller) NeedLeaderElection() bool { return true }
func (c *Controller) Start(ctx context.Context) error {
	server := &http.Server{Handler: c, Addr: c.Listen, ReadTimeout: readTimeout, WriteTimeout: writeTimeout, IdleTimeout: idleTimeout}
	go func() { <-ctx.Done(); _ = server.Close() }()
	err := server.ListenAndServeTLS(filepath.Join(c.TLSDir, core.TLSCertKey), filepath.Join(c.TLSDir, core.TLSPrivateKeyKey))
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func (c *Controller) identity(ctx context.Context, header string) (*core.Node, error) {
	raw, ok := strings.CutPrefix(header, model.BearerPrefix)
	if !ok || raw == "" {
		return nil, errors.New("missing token")
	}
	review := &auth.TokenReview{Spec: auth.TokenReviewSpec{Token: raw, Audiences: []string{ControllerIdentity}}}
	if err := c.Create(ctx, review); err != nil {
		return nil, err
	}
	u := review.Status.User
	if !review.Status.Authenticated || !slices.Contains(review.Status.Audiences, ControllerIdentity) || u.Username != ServiceAccountPrefix+c.Namespace+":"+nodeIdentity {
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
	if p.DeletionTimestamp != nil || string(p.UID) != uids[0] || p.Spec.ServiceAccountName != nodeIdentity || !p.Spec.HostNetwork || p.Spec.NodeName == "" {
		return nil, errors.New("invalid agent pod")
	}
	if owner == nil || owner.APIVersion != apps.SchemeGroupVersion.String() || owner.Name != nodeIdentity || owner.Kind != "DaemonSet" {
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
	if n.Labels[model.RuntimeLabel] != model.WorkerRuntime || n.DeletionTimestamp != nil {
		return nil, errors.New("inactive worker")
	}
	if names, ok := u.Extra["authentication.kubernetes.io/node-name"]; ok && (len(names) != 1 || names[0] != n.Name) {
		return nil, errors.New("token belongs to a different node")
	}
	if ids, ok := u.Extra["authentication.kubernetes.io/node-uid"]; ok && (len(ids) != 1 || ids[0] != string(n.UID)) {
		return nil, errors.New("stale node token")
	}
	return &n, nil
}

func (c *Controller) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == ReadyPath {
		w.WriteHeader(http.StatusOK)
		return
	}
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	ctx := r.Context()
	node, err := c.identity(ctx, r.Header.Get(model.AuthorizationHeader))
	if err != nil {
		http.Error(w, "invalid node identity", http.StatusForbidden)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBytes))
	if err != nil || !json.Valid(body) {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}
	reply, err := c.handleNode(ctx, node, r.URL.Path, body)
	if err != nil {
		log.FromContext(ctx).Error(err, "node request", "node", node.Name, "method", r.URL.Path)
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	w.Header().Set(model.ContentTypeHeader, model.JSONContentType)
	_ = json.NewEncoder(w).Encode(reply)
}

func (c *Controller) handleNode(ctx context.Context, node *core.Node, path string, body []byte) (model.Reply, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var reply model.Reply
	if path == model.PlanPath {
		var report model.Report
		if err := json.Unmarshal(body, &report); err != nil {
			return reply, err
		}
		return c.report(ctx, node, report)
	}
	st := c.states[node.Name]
	if st == nil || st.plan.Host.UID != string(node.UID) {
		return reply, errors.New("node must register before handling claims")
	}
	switch path {
	case model.PreparePath:
		var req model.Prepare
		if err := json.Unmarshal(body, &req); err != nil {
			return reply, err
		}
		pod, err := c.prepare(ctx, node.Name, req)
		return model.Reply{Pod: pod}, err
	case model.GCPath:
		var candidates map[string]string
		if err := json.Unmarshal(body, &candidates); err != nil {
			return reply, err
		}
		return c.orphanClaims(ctx, candidates)
	case model.SignalPath:
		var sig model.Signal
		if err := json.Unmarshal(body, &sig); err != nil {
			return reply, err
		}
		return reply, c.signal(ctx, node.Name, sig)
	default:
		return reply, errors.New("unknown operation")
	}
}

func (c *Controller) report(ctx context.Context, n *core.Node, req model.Report) (model.Reply, error) {
	var reply model.Reply
	if req.Backend != c.Backend || n.Name != req.Host.Name || req.Host.UID != "" && req.Host.UID != string(n.UID) {
		return reply, errors.New("node or backend mismatch")
	}
	if n.Labels[api.NodeUIDLabel] != string(n.UID) {
		old := n.DeepCopy()
		n.Labels[api.NodeUIDLabel] = string(n.UID)
		if err := c.Patch(ctx, n, client.MergeFromWithOptions(old, client.MergeFromWithOptimisticLock{})); err != nil {
			return reply, err
		}
	}
	if old := c.states[n.Name]; old != nil {
		// A failed replacement plan cannot acknowledge a drain.
		old.ready = false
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
	plan.APIServer = c.apiServer
	if err = policy.Compile(ctx, c.Client, &plan, c.CNP); err != nil {
		return reply, err
	}
	// Pod policy changes do not invalidate the node's topology acknowledgement.
	topologySegments := slices.Clone(plan.Segments)
	for i := range topologySegments {
		topologySegments[i].EgressSources = nil
	}
	rev := model.ID(h.UID, topologySegments, plan.Profiles, plan.Native)
	if err = t.l2Destinations(ctx, &plan); err != nil {
		return reply, err
	}
	ready := req.Revision == rev && req.Installed
	bgp, err := plan.BGP(c.PeerPort, nil)
	if err != nil {
		return reply, err
	}
	if c.Backend == routing.BackendFRRK8s && ready {
		ready, err = routing.ReconcileFRR(ctx, c.Client, c.FRRNamespace, n.Name, h.UID, bgp)
		if err != nil {
			return reply, err
		}
	} else if c.Backend == routing.BackendGoBGP {
		ready = ready && req.Ready
	}
	if err = c.record(ctx, plan, ready, t.blocks); err != nil {
		delete(c.states, n.Name)
		return reply, err
	}
	c.retainReservations(t.reserved)
	st := &nodeState{plan: plan, ready: ready, seen: time.Now()}
	if ready {
		st.unused = t.unusedReservations(h.UID)
	}
	c.states[n.Name] = st
	reply = model.Reply{Snapshot: plan, Revision: rev, Ready: ready}
	return reply, nil
}

func (c *Controller) record(ctx context.Context, p model.Snapshot, ready bool, blocks map[string]api.NodeSubnetBlock) error {
	states := map[string]*api.NodeNetworkState{}
	for _, seg := range p.Segments {
		state := states[seg.NetworkUID]
		if state == nil {
			state = &api.NodeNetworkState{
				ObjectMeta: metav1.ObjectMeta{Name: nodeStatePrefix + model.ID(seg.NetworkUID, p.Host.UID)},
				Spec: api.NodeNetworkStateSpec{
					NetworkUID:   seg.NetworkUID,
					NodeUID:      p.Host.UID,
					Roles:        []string{api.NodeRoleAccess},
					Revision:     1,
					DesiredState: api.NodeStateActive,
					Transports:   []api.NodeTransport{},
					Dependencies: []api.Revision{{
						UID:      seg.NetworkUID,
						Revision: 1,
					}},
				},
			}
			state.OwnerReferences = []metav1.OwnerReference{topologyOwner(api.KindNetwork, seg.Network, seg.NetworkUID)}
			states[seg.NetworkUID] = state
		}
		if !seg.Transit {
			item := api.NodeNetworkStateSpecSubnets{SubnetUID: seg.UID, Roles: []string{api.NodeRoleAccess}}
			if b, ok := blocks[blockPrefix+model.ID(seg.UID, p.Host.UID)]; ok {
				item.BlockUID = string(b.UID)
			}
			for _, ip := range seg.ServiceGateways {
				item.ServiceAddresses = append(item.ServiceAddresses, ip.String())
			}
			for _, ip := range seg.Hosts {
				item.HostAddresses = append(item.HostAddresses, ip.String())
			}
			state.Spec.Subnets = append(state.Spec.Subnets, item)
		}
		if seg.VNI == 0 {
			continue
		}
		index := slices.IndexFunc(state.Spec.Transports, func(tr api.NodeTransport) bool { return tr.Name == seg.Spec.TransportRef })
		if index == -1 {
			index = len(state.Spec.Transports)
			state.Spec.Transports = append(state.Spec.Transports, api.NodeTransport{Name: seg.Spec.TransportRef, Source: seg.Source, VNI: int64(seg.VNI)})
		}
		if seg.Transit {
			tr := &state.Spec.Transports[index]
			tr.VNI = int64(seg.VNI)
			for _, ip := range seg.Gateways {
				tr.TransitAddresses = append(tr.TransitAddresses, ip.String())
			}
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
		phase := api.PhaseAllocated
		if ready {
			phase = api.PhaseSchedulable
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
