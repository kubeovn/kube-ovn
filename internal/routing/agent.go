package routing

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/osrg/gobgp/v4/api"
	"github.com/osrg/gobgp/v4/pkg/apiutil"
	"github.com/osrg/gobgp/v4/pkg/server"
	"golang.org/x/sys/unix"
)

const (
	fallbackSyncInterval = 30 * time.Second
	secretDir            = "/etc/fabric/bgp"
)

type speaker struct {
	server    *server.BgpServer
	cancel    context.CancelFunc
	domain    Domain
	published map[pathKey]uuid.UUID
}

func (s *speaker) stop() {
	s.cancel()
	s.server.Stop()
}

// Agent is a controller-runtime Runnable. Only Start owns the lifetime of
// sessions. Apply may run under a shorter per-request context.
type Agent struct {
	mu       sync.Mutex
	speakers map[string]*speaker
	kernel   kernelTable
	port     int32
	interval time.Duration
	wake     chan struct{}
	ready    atomic.Bool
	closed   bool
}

func NewAgent(listenPort uint16, activeOnly bool, syncInterval time.Duration) *Agent {
	if syncInterval <= 0 {
		syncInterval = fallbackSyncInterval
	}
	port := int32(listenPort)
	if port == 0 {
		port = DefaultBGPPort
	}
	if activeOnly {
		port = -1
	}
	return &Agent{speakers: map[string]*speaker{}, kernel: newKernelTable(), port: port, interval: syncInterval, wake: make(chan struct{}, 1)}
}

func (a *Agent) Ready() bool { return a.ready.Load() }

func (a *Agent) NeedLeaderElection() bool { return false }

func (a *Agent) Start(ctx context.Context) error {
	ticker := time.NewTicker(a.interval)
	defer ticker.Stop()
	for {
		fullSync := false
		select {
		case <-ctx.Done():
			a.mu.Lock()
			defer a.mu.Unlock()
			a.closed = true
			return a.clear()
		case <-ticker.C:
			fullSync = true
		case <-a.wake:
		}
		a.mu.Lock()
		err := a.refresh(ctx, fullSync)
		a.mu.Unlock()
		if err != nil && ctx.Err() == nil {
			slog.Error("BGP route reconciliation failed", "error", err)
		}
	}
}

func (a *Agent) clear() error {
	a.ready.Store(false)
	for vrf, s := range a.speakers {
		s.stop()
		delete(a.speakers, vrf)
	}
	return a.kernel.reconcile(nil)
}

func (a *Agent) startSpeaker(ctx context.Context, d Domain) (*speaker, error) {
	var addresses []string
	for _, p := range d.Peers {
		source := p.defaults(d.RouterID).SourceAddress
		if !slices.Contains(addresses, source) {
			addresses = append(addresses, source)
		}
	}
	srv := server.NewBgpServer()
	go srv.Serve()
	global := &api.Global{Asn: d.ASN, RouterId: d.RouterID, BindToDevice: d.VRF, ListenAddresses: addresses, ListenPort: a.port}
	if err := srv.StartBgp(ctx, &api.StartBgpRequest{Global: global}); err != nil {
		srv.Stop()
		return nil, err
	}
	lifetime, cancel := context.WithCancel(context.Background())
	s := &speaker{server: srv, cancel: cancel, domain: d, published: map[pathKey]uuid.UUID{}}
	if err := installPolicy(ctx, srv, d); err != nil {
		s.stop()
		return nil, err
	}
	wake := func() {
		select {
		case a.wake <- struct{}{}:
		default:
		}
	}
	callbacks := server.WatchEventMessageCallbacks{
		OnPeerUpdate: func(*apiutil.WatchEventMessage_PeerEvent, time.Time) { wake() },
		OnBestPath:   func([]*apiutil.Path, time.Time) { wake() },
		OnPathEor:    func(*apiutil.Path, time.Time) { wake() },
	}
	if err := srv.WatchEvent(lifetime, callbacks, server.WatchPeer(), server.WatchBestPath(true), server.WatchEor(true)); err != nil {
		s.stop()
		return nil, err
	}
	for _, p := range d.Peers {
		if p.AuthSecretRef != nil && p.Password == "" {
			s.stop()
			return nil, fmt.Errorf("missing credential for peer %s", p.Address)
		}
		if err := srv.AddPeer(ctx, &api.AddPeerRequest{Peer: p.defaults(d.RouterID).bgpPeer(d.VRF)}); err != nil {
			s.stop()
			if p.Password != "" {
				return nil, fmt.Errorf("failed to add authenticated peer %s", p.Address)
			}
			return nil, err
		}
	}
	return s, nil
}

func sessionConfig(d Domain) Domain {
	d.Prefixes = nil
	d.VNIs = slices.Clone(d.VNIs)
	for i := range d.VNIs {
		d.VNIs[i].MACs = nil
	}
	return d
}

// The caller can reuse and edit its plan after Apply returns.
func snapshot(d Domain) Domain {
	d.Peers = slices.Clone(d.Peers)
	for i := range d.Peers {
		p := &d.Peers[i]
		p.Families = slices.Clone(p.Families)
		p.ImportPrefixes = slices.Clone(p.ImportPrefixes)
		p.ExportPrefixes = slices.Clone(p.ExportPrefixes)
		p.ImportRTs = slices.Clone(p.ImportRTs)
		p.ExportRTs = slices.Clone(p.ExportRTs)
		if p.AuthSecretRef != nil {
			ref := *p.AuthSecretRef
			p.AuthSecretRef = &ref
		}
	}
	d.Prefixes = slices.Clone(d.Prefixes)
	d.VNIs = slices.Clone(d.VNIs)
	for i := range d.VNIs {
		v := &d.VNIs[i]
		v.ImportRTs = slices.Clone(v.ImportRTs)
		v.ExportRTs = slices.Clone(v.ExportRTs)
		v.MACs = slices.Clone(v.MACs)
		for j := range v.MACs {
			v.MACs[j].IPs = slices.Clone(v.MACs[j].IPs)
		}
	}
	return d
}

func (a *Agent) Apply(ctx context.Context, plan Plan) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return fmt.Errorf("BGP agent stopped")
	}
	if err := Validate(plan, BackendGoBGP); err != nil {
		return errors.Join(err, a.clear())
	}
	domains := map[string]Domain{}
	for _, d := range plan.Domains {
		d = snapshot(d)
		for i := range d.Peers {
			peer := &d.Peers[i]
			if ref := peer.AuthSecretRef; ref != nil && peer.Password == "" {
				key, err := os.ReadFile(filepath.Join(secretDir, ref.Namespace, ref.Name, ref.Key))
				if err != nil || len(key) == 0 || len(key) > unix.TCP_MD5SIG_MAXKEYLEN {
					return errors.Join(fmt.Errorf("unavailable or invalid BGP secret for %s", peer.Address), a.clear())
				}
				peer.Password = string(key)
			}
		}
		domains[d.VRF] = d
	}
	for name, s := range a.speakers {
		if !reflect.DeepEqual(sessionConfig(s.domain), sessionConfig(domains[name])) {
			s.stop()
			delete(a.speakers, name)
		}
	}
	for _, d := range domains {
		s := a.speakers[d.VRF]
		if s == nil {
			var err error
			s, err = a.startSpeaker(ctx, d)
			if err != nil {
				return errors.Join(fmt.Errorf("start BGP VRF %q: %w", d.VRF, err), a.clear())
			}
			a.speakers[d.VRF] = s
		}
		if err := s.publish(d); err != nil {
			return errors.Join(err, a.clear())
		}
		s.domain = snapshot(d)
	}
	return a.refresh(ctx, false)
}

func (a *Agent) refresh(ctx context.Context, fullSync bool) error {
	rib := newRIB()
	ready := len(a.speakers) > 0
	for _, s := range a.speakers {
		established := 0
		err := s.server.ListPeer(ctx, &api.ListPeerRequest{}, func(peer *api.Peer) {
			if peer.GetState().GetSessionState() == api.PeerState_SESSION_STATE_ESTABLISHED {
				established++
			}
		})
		if err == nil {
			err = s.read(rib)
		}
		if err != nil {
			a.ready.Store(false)
			return err
		}
		ready = ready && established == len(s.domain.Peers)
	}
	entries, err := rib.finish()
	if fullSync {
		// An interface may have been recreated or a kernel entry flushed
		// without a BGP event. Replay once per periodic reconciliation.
		clear(a.kernel.installed)
	}
	err = errors.Join(err, a.kernel.reconcile(entries))
	a.ready.Store(ready && err == nil)
	return err
}
