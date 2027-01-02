package node

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"

	current "github.com/containernetworking/cni/pkg/types/100"
	dra "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	plugin "k8s.io/dynamic-resource-allocation/kubeletplugin"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
	"github.com/kubeovn/kube-ovn/v2/internal/wire"
)

func (a *agent) HandleError(_ context.Context, err error, message string) {
	slog.Error(message, "error", err)
	if !errors.Is(err, plugin.ErrRecoverable) {
		a.stop(err)
	}
}

func (*agent) WatchHealthStatus(context.Context, chan<- plugin.DeviceHealthReport) error {
	return plugin.ErrHealthNotSupported
}

func (a *agent) store(e entry, remove bool) error {
	next := maps.Clone(a.entries)
	if remove {
		delete(next, e.Claim.UID)
	} else {
		next[e.Claim.UID] = e
	}
	if err := a.save(claimsJournal, next); err != nil {
		return err
	}
	a.entries = next
	return nil
}

func (a *agent) PrepareResourceClaims(ctx context.Context, claims []*dra.ResourceClaim) (map[types.UID]plugin.PrepareResult, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	results := map[types.UID]plugin.PrepareResult{}
	for _, c := range claims {
		result := plugin.PrepareResult{Err: a.prepare(ctx, c)}
		if result.Err == nil {
			for _, dev := range c.Status.Allocation.Devices.Results {
				result.Devices = append(result.Devices, plugin.Device{Requests: []string{dev.Request}, PoolName: dev.Pool, DeviceName: dev.Device})
			}
		}
		results[c.UID] = result
	}
	return results, nil
}

func (a *agent) prepare(ctx context.Context, c *dra.ResourceClaim) error {
	if !a.ready() || c.Status.Allocation == nil {
		return errors.New("network or allocation not ready")
	}
	if len(c.Status.Allocation.Devices.Results) == 0 {
		return errors.New("empty device allocation")
	}
	for _, dev := range c.Status.Allocation.Devices.Results {
		if dev.Driver != model.Driver {
			return fmt.Errorf("unexpected device driver %q", dev.Driver)
		}
	}
	req := model.Prepare{Namespace: c.Namespace, Claim: c.Name, UID: string(c.UID)}
	// Persist the intent first. Unprepare can then release a partially committed allocation.
	e, found := a.entries[req.UID]
	if !found {
		e.Claim = req
		owner := metav1.GetControllerOf(c)
		if owner == nil || owner.Kind != model.PodKind || owner.UID == "" {
			return errors.New("missing Pod owner for claim")
		}
		e.OwnerUID = string(owner.UID)
		if err := a.store(e, false); err != nil {
			return err
		}
	} else if e.Claim != req {
		return errors.New("claim identity changed")
	} else if e.Releasing {
		return errors.New("claim release in progress")
	}
	reply, err := a.post(ctx, model.PreparePath, req)
	if err != nil {
		return err
	}
	pod := reply.Pod
	if pod.ClaimUID != req.UID || pod.UID == "" || pod.Namespace != req.Namespace || len(pod.Ports) == 0 {
		return errors.New("invalid controller allocation")
	}
	if e.OwnerUID != pod.UID || e.Pod.UID != "" && model.ID(e.Pod) != model.ID(pod) {
		return errors.New("prepared allocation changed")
	}
	e.Pod = pod
	return a.store(e, false)
}

func (a *agent) UnprepareResourceClaims(ctx context.Context, claims []plugin.NamespacedObject) (map[types.UID]error, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	results := map[types.UID]error{}
	for _, c := range claims {
		results[c.UID] = nil
		e, ok := a.entries[string(c.UID)]
		if !ok {
			continue
		}
		if e.Claim.Namespace != c.Namespace || e.Claim.Claim != c.Name {
			results[c.UID] = errors.New("stale claim")
			continue
		}
		results[c.UID] = a.detach(ctx, e, true)
	}
	return results, nil
}

func (a *agent) signal(ctx context.Context, e entry, phase string) error {
	_, err := a.post(ctx, model.SignalPath, model.Signal{Namespace: e.Claim.Namespace, Claim: e.Claim.Claim, ClaimUID: e.Claim.UID, PodUID: e.Pod.UID, Phase: phase, IfName: e.Request.IfName})
	return err
}

func (a *agent) detach(ctx context.Context, e entry, release bool) error {
	// A lost Released response may mean the controller already freed the
	// leases. Persist the fence before cleanup so even a restart blocks ADD.
	if e.Bound || release && !e.Releasing {
		e.Bound = false
		e.Releasing = release || e.Releasing
		if err := a.store(e, false); err != nil {
			return err
		}
	}
	if e.Request.ContainerID != "" {
		if err := a.advertise(ctx); err != nil {
			return err
		}
		if err := disconnect(ctx, a.ports, e.Pod, e.Request); err != nil {
			return err
		}
		detached := e
		e.Request = wire.Request{}
		if err := a.store(e, false); err != nil {
			return err
		}
		if !e.Releasing {
			// DEL also runs after Pod deletion, when there is no Claim status to update.
			if err := a.signal(ctx, detached, api.PhasePrepared); err != nil {
				slog.Warn("report CNI deletion", "error", err)
			}
		}
	}
	if release {
		if err := a.signal(ctx, e, api.PhaseReleased); err != nil {
			return err
		}
		return a.store(e, true)
	}
	return nil
}

// collectClaims runs under the same lock as Prepare, Unprepare and CNI.
// A missing port is only a hint. Never detach an allocation on the basis
// of a policy snapshot, elapsed time, or an unsuccessful controller read.
func (a *agent) collectClaims(ctx context.Context) error {
	// Bound the entire sweep while it shares the CNI and kubelet lock.
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	candidates := map[string]string{}
	var errs []error
	for uid, e := range a.entries {
		if ctx.Err() != nil {
			return errors.Join(append(errs, ctx.Err())...)
		}
		if e.Claim.UID != uid || uid == "" {
			continue
		}
		switch {
		case e.Releasing:
			errs = append(errs, a.detach(ctx, e, true))
		case e.Pod.UID == "" && e.Request.ContainerID == "" && !e.Bound:
			// Prepare may have committed before the response was lost.
			candidates[uid] = e.OwnerUID
		case e.Pod.UID != "" && !a.portsReady(e.Pod):
			candidates[uid] = e.Pod.UID
		}
	}
	if len(candidates) > 0 {
		reply, err := a.post(ctx, model.GCPath, candidates)
		if err != nil {
			return errors.Join(append(errs, err)...)
		}
		for _, uid := range reply.OrphanClaims {
			if ctx.Err() != nil {
				return errors.Join(append(errs, ctx.Err())...)
			}
			if _, ok := candidates[uid]; ok {
				delete(candidates, uid)
				errs = append(errs, a.detach(ctx, a.entries[uid], true))
			}
		}
	}
	return errors.Join(errs...)
}

func (a *agent) handle(ctx context.Context, r wire.Request, sandbox *wire.Sandbox) (*current.Result, error) {
	if r.Command == wire.CommandPing {
		return nil, nil
	}
	if r.Command == wire.CommandStatus {
		if !a.ready() {
			return nil, errors.New("node not ready")
		}
		return nil, nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	switch r.Command {
	case wire.CommandDel, wire.CommandGC:
		if r.Command == wire.CommandGC && r.Valid == nil {
			return nil, errors.New("missing GC attachment list")
		}
		var errs []error
		for _, e := range a.entries {
			if e.Request.ContainerID == "" {
				continue
			}
			id := wire.Attachment{ContainerID: e.Request.ContainerID, IfName: e.Request.IfName}
			if r.Command == wire.CommandGC {
				if slices.Contains(r.Valid, id) {
					continue
				}
			} else if r.ContainerID != id.ContainerID || r.IfName != id.IfName || r.UID != "" && r.UID != e.Pod.UID {
				continue
			}
			errs = append(errs, a.detach(ctx, e, false))
		}
		return nil, errors.Join(errs...)
	case wire.CommandAdd, wire.CommandCheck:
		if !a.ready() || r.ContainerID == "" || r.IfName == "" || r.Namespace == "" || r.Pod == "" || sandbox == nil {
			return nil, errors.New("node unavailable or incomplete CNI arguments")
		}
	default:
		return nil, fmt.Errorf("unknown command %q", r.Command)
	}
	var matches []entry
	for _, e := range a.entries {
		if !e.Releasing && e.Pod.Namespace == r.Namespace && e.Pod.Name == r.Pod && (r.UID == "" || e.Pod.UID == r.UID) {
			matches = append(matches, e)
		} else if e.Request.ContainerID == r.ContainerID && e.Request.IfName == r.IfName {
			return nil, errors.New("sandbox belongs to another allocation")
		}
	}
	if len(matches) != 1 {
		return nil, errors.New("expected one prepared Pod allocation")
	}
	e := matches[0]
	if e.Request.ContainerID != "" && (e.Request.ContainerID != r.ContainerID || e.Request.IfName != r.IfName) {
		if e.Bound || r.Command != wire.CommandAdd {
			return nil, errors.New("previous sandbox is still attached")
		}
		// A failed ADD may have left an intent, even after rolling back its
		// links. Finish cleanup before accepting a replacement sandbox.
		if err := a.detach(ctx, e, false); err != nil {
			return nil, err
		}
		e = a.entries[e.Claim.UID]
	}
	if r.Command == wire.CommandAdd {
		// Refresh policy after Prepare and before exposing the port to the workload.
		if err := a.sync(ctx); err != nil {
			return nil, err
		}
		if !a.ready() {
			return nil, errors.New("network topology converging")
		}
	} else if !e.Bound {
		return nil, errors.New("sandbox not bound")
	}
	if !a.portsReady(e.Pod) {
		return nil, errors.New("missing workload port")
	}
	if r.Command == wire.CommandCheck {
		return nil, check(ctx, a.ports, a.plan, e.Pod, r, sandbox)
	}
	wasBound := e.Bound
	if !wasBound {
		e.Request = r
		if err := a.store(e, false); err != nil {
			return nil, err
		}
	}
	result, err := connect(ctx, a.ports, a.plan, e.Pod, r, sandbox)
	if err != nil {
		return nil, err
	}
	e.Request = r
	e.Bound = true
	if err = a.store(e, false); err == nil {
		err = a.advertise(ctx)
	}
	if err == nil {
		err = a.signal(ctx, e, api.PhaseBound)
	}
	if err != nil {
		if wasBound {
			return nil, err
		}
		return nil, errors.Join(err, a.detach(ctx, e, false))
	}
	return result, nil
}
