// Package node serves the kubelet DRA plugin and the local CNI socket.
package node

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"
	"k8s.io/client-go/kubernetes"
	plugin "k8s.io/dynamic-resource-allocation/kubeletplugin"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/datapath"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
	"github.com/kubeovn/kube-ovn/v2/internal/ovn"
	"github.com/kubeovn/kube-ovn/v2/internal/routing"
	"github.com/kubeovn/kube-ovn/v2/internal/state"
	"github.com/kubeovn/kube-ovn/v2/internal/wire"
)

const (
	claimsJournal     = "claims"
	planJournal       = "plan"
	controllerCAFile  = "/etc/fabric/trust/ca.crt"
	identityTokenFile = "/etc/fabric/identity/token"
	nodeIDFileMode    = 0o640
	maxErrorBody      = 4 << 10
	requestTimeout    = 25 * time.Second
	reconcileInterval = 4 * time.Second
	fullSyncInterval  = time.Minute
)

type Config struct {
	Name, Backend, Control, Data, KubeletRoot, Run string
	OVS                                            ovn.Client
	PeerPort                                       int
	BGP                                            *routing.Agent
}
type entry struct {
	Claim     model.Prepare
	OwnerUID  string
	Pod       model.Pod
	Request   wire.Request
	Bound     bool
	Releasing bool
}
type planRecord struct {
	model.Snapshot
	Pending map[string]model.Segment `json:",omitempty"`
}

type agent struct {
	Config
	ports      portManager
	client     *http.Client
	tokenPath  string
	stop       context.CancelCauseFunc
	mu         sync.Mutex
	entries    map[string]entry
	plan       model.Snapshot
	pending    map[string]model.Segment
	revision   string
	applied    time.Time
	readyUntil atomic.Int64
}

func (a *agent) post(ctx context.Context, path string, body any) (model.Reply, error) {
	var reply model.Reply
	token, err := os.ReadFile(a.tokenPath)
	if err != nil {
		return reply, err
	}
	data, err := json.Marshal(body)
	if err != nil {
		return reply, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+a.Control+path, bytes.NewReader(data))
	if err != nil {
		return reply, err
	}
	req.Header.Set(model.ContentTypeHeader, model.JSONContentType)
	req.Header.Set(model.AuthorizationHeader, model.BearerPrefix+strings.TrimSpace(string(token)))
	resp, err := a.client.Do(req)
	if err != nil {
		return reply, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
		return reply, fmt.Errorf("controller %s: %s: %s", path, resp.Status, b)
	}
	err = json.NewDecoder(resp.Body).Decode(&reply)
	return reply, err
}

func (cfg Config) Start(parent context.Context, client kubernetes.Interface) error {
	if cfg.Name == "" || cfg.Control == "" {
		return errors.New("NODE_NAME and control endpoint required")
	}
	registry := filepath.Join(cfg.KubeletRoot, "plugins_registry")
	driver := filepath.Join(cfg.KubeletRoot, "plugins", model.Driver)
	for _, dir := range []string{cfg.Data, cfg.Run, registry, driver} {
		if err := os.MkdirAll(dir, state.PrivateDirMode); err != nil {
			return err
		}
	}
	ca, err := os.ReadFile(controllerCAFile)
	if err != nil {
		return err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return errors.New("invalid controller CA")
	}
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	group, ctx := errgroup.WithContext(ctx)
	a := &agent{
		Config: cfg, ports: cfg.OVS, stop: cancel, entries: map[string]entry{},
		tokenPath: identityTokenFile,
		client: &http.Client{
			Timeout:       requestTimeout,
			Transport:     &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	var record planRecord
	for name, to := range map[string]any{claimsJournal: &a.entries, planJournal: &record} {
		data, err := os.ReadFile(filepath.Join(cfg.Data, name))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if err = json.Unmarshal(data, to); err != nil {
			return fmt.Errorf("read %s: %w", name, err)
		}
	}
	a.plan, a.pending = record.Snapshot, record.Pending
	if a.entries == nil {
		return errors.New("invalid claims journal")
	}
	helper, err := plugin.Start(ctx, a, plugin.DriverName(model.Driver), plugin.KubeClient(client), plugin.NodeName(cfg.Name),
		plugin.RegistrarDirectoryPath(registry), plugin.PluginDataDirectoryPath(driver),
		plugin.NodeV1(true), plugin.NodeV1beta1(false), plugin.HealthService(false), plugin.Serialize(true))
	if err != nil {
		return err
	}
	defer helper.Stop()
	if a.BGP != nil {
		group.Go(func() error { return a.BGP.Start(ctx) })
	}
	group.Go(func() error { return wire.Serve(ctx, filepath.Join(cfg.Run, wire.SocketName), a.handle) })
	group.Go(func() error {
		var nextGC time.Time
		for ctx.Err() == nil {
			a.mu.Lock()
			err := a.sync(ctx)
			if err != nil {
				slog.Error("node reconciliation", "error", err)
				if !a.ready() && a.BGP != nil && time.Since(a.applied) > model.NodeReadinessTTL {
					_ = a.BGP.Apply(ctx, routing.Plan{})
				}
			}
			if time.Now().After(nextGC) {
				if err := a.collectClaims(ctx); err != nil {
					slog.Error("collect orphan claims", "error", err)
				}
				nextGC = time.Now().Add(fullSyncInterval)
			}
			a.mu.Unlock()
			select {
			case <-ctx.Done():
			case <-time.After(reconcileInterval):
			}
		}
		return nil
	})
	if err = group.Wait(); err != nil {
		return err
	}
	if parent.Err() == nil {
		return context.Cause(ctx)
	}
	return nil
}

func (a *agent) save(name string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return state.Write(filepath.Join(a.Data, name), data, state.PrivateFileMode)
}
func (a *agent) ready() bool { return time.Now().Unix() < a.readyUntil.Load() }
func (a *agent) sync(ctx context.Context) error {
	h := model.Host{Name: a.Name, UID: a.plan.Host.UID, Addresses: map[string][]netip.Addr{}}
	ifaces, err := net.Interfaces()
	if err != nil {
		return err
	}
	for _, dev := range ifaces {
		if dev.Flags&net.FlagUp == 0 {
			continue
		}
		addrs, err := dev.Addrs()
		if err != nil {
			return err
		}
		for _, addr := range addrs {
			if p, err := netip.ParsePrefix(addr.String()); err == nil && p.Addr().IsGlobalUnicast() {
				h.Addresses[dev.Name] = append(h.Addresses[dev.Name], p.Addr())
			}
		}
	}
	reply, err := a.post(ctx, model.PlanPath, model.Report{Host: h, Backend: a.Backend, Revision: a.revision, Installed: a.revision != "", Ready: a.BGP == nil || a.BGP.Ready() || !hasRoutes(a.plan)})
	if err != nil {
		return err
	}
	s := reply.Snapshot
	if s.Host.Name != a.Name || s.Host.UID == "" || s.Backend != a.Backend || reply.Revision == "" || h.UID != "" && s.Host.UID != h.UID {
		return errors.New("unexpected controller plan identity")
	}
	if a.revision == "" {
		if err = state.Write(filepath.Join(a.Run, datapath.RunSubdir, datapath.NodeIDFile), []byte(s.Host.UID), nodeIDFileMode); err != nil {
			return err
		}
	}
	if !reply.Ready {
		a.readyUntil.Store(0)
	}
	if a.revision != reply.Revision || model.ID(s) != model.ID(a.plan) || time.Since(a.applied) > fullSyncInterval {
		a.revision = ""
		if err = a.applyPlan(ctx, s, a.OVS.Apply); err != nil {
			a.readyUntil.Store(0)
			return err
		}
		a.applied = time.Now()
	}
	if err = a.advertise(ctx); err != nil {
		a.readyUntil.Store(0)
		return err
	}
	a.revision = reply.Revision
	if reply.Ready {
		a.readyUntil.Store(time.Now().Add(model.NodeReadinessTTL).Unix())
	}
	return nil
}

// OVS and netlink updates can succeed before a later step fails. Keep
// cleanup identities from every attempt until the new plan is durable.
// Never advertise or acknowledge a partially installed snapshot.
func (a *agent) applyPlan(ctx context.Context, next model.Snapshot, apply func(context.Context, model.Snapshot, model.Snapshot, []model.Segment) error) error {
	previous := slices.Collect(maps.Values(a.pending))
	pending := ovn.CleanupInventory(next, a.pending)
	record := planRecord{Snapshot: a.plan, Pending: pending}
	if record.Host.UID == "" {
		record.Host = next.Host
	}
	if err := a.save(planJournal, record); err != nil {
		return err
	}
	a.pending = pending
	if err := apply(ctx, next, a.plan, previous); err != nil {
		return err
	}
	if err := a.save(planJournal, planRecord{Snapshot: next}); err != nil {
		return err
	}
	a.plan, a.pending = next, nil
	return nil
}

func hasRoutes(s model.Snapshot) bool {
	for _, seg := range s.Segments {
		if seg.VNI != 0 || seg.Spec.L3Mode == api.L3ModeRoute {
			return true
		}
	}
	return false
}

func (a *agent) portsReady(pod model.Pod) bool {
	for _, p := range pod.Ports {
		if p.Switch == "" || a.plan.WorkloadPorts[p.Name] != p.Switch {
			return false
		}
	}
	return true
}

func (a *agent) advertise(ctx context.Context) error {
	if a.BGP == nil {
		return nil
	}
	var pods []model.Pod
	for _, e := range a.entries {
		if e.Bound {
			pods = append(pods, e.Pod)
		}
	}
	plan, err := a.plan.BGP(a.PeerPort, pods)
	if err != nil {
		return err
	}
	return a.BGP.Apply(ctx, plan)
}
