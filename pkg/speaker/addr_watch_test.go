package speaker

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
)

func TestNotifyCoalesces(t *testing.T) {
	trigger := make(chan struct{}, 1)
	notify(trigger)
	notify(trigger) // must not block
	require.Len(t, trigger, 1)
}

func TestRunReconcileLoop(t *testing.T) {
	stopCh := make(chan struct{})
	trigger := make(chan struct{}, 1)
	calls := make(chan struct{}, 10)
	exited := make(chan struct{})
	go func() {
		runReconcileLoop(stopCh, trigger, time.Hour, func() { calls <- struct{}{} })
		close(exited)
	}()

	waitCall := func() {
		t.Helper()
		select {
		case <-calls:
		case <-time.After(5 * time.Second):
			t.Fatal("reconcile was not called")
		}
	}

	// Reconciles right away, then on each trigger
	waitCall()
	notify(trigger)
	waitCall()
	notify(trigger)
	waitCall()

	close(stopCh)
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Fatal("loop did not stop")
	}
}

func TestRunReconcileLoopPeriodic(t *testing.T) {
	stopCh := make(chan struct{})
	defer close(stopCh)
	var calls atomic.Int32
	go runReconcileLoop(stopCh, make(chan struct{}), 10*time.Millisecond, func() { calls.Add(1) })
	require.Eventually(t, func() bool { return calls.Load() >= 3 }, 5*time.Second, 5*time.Millisecond)
}

// fakeAddrSubscriber hands each subscription's channels to the test.
type fakeAddrSubscriber struct {
	failures int
	subs     chan fakeAddrSubscription
}

type fakeAddrSubscription struct {
	ch   chan<- netlink.AddrUpdate
	done <-chan struct{}
}

func (f *fakeAddrSubscriber) subscribe(ch chan<- netlink.AddrUpdate, done <-chan struct{}) error {
	if f.failures > 0 {
		f.failures--
		return errors.New("subscription failed")
	}
	f.subs <- fakeAddrSubscription{ch: ch, done: done}
	return nil
}

func (f *fakeAddrSubscriber) next(t *testing.T) fakeAddrSubscription {
	t.Helper()
	select {
	case sub := <-f.subs:
		return sub
	case <-time.After(10 * time.Second):
		t.Fatal("no subscription")
		return fakeAddrSubscription{}
	}
}

func waitTrigger(t *testing.T, trigger <-chan struct{}) {
	t.Helper()
	select {
	case <-trigger:
	case <-time.After(5 * time.Second):
		t.Fatal("trigger not notified")
	}
}

func waitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s not closed", what)
	}
}

func TestWatchLocalAddresses(t *testing.T) {
	stopCh := make(chan struct{})
	trigger := make(chan struct{}, 1)
	fake := &fakeAddrSubscriber{failures: 1, subs: make(chan fakeAddrSubscription)}
	exited := make(chan struct{})
	go func() {
		watchLocalAddresses(stopCh, trigger, fake.subscribe)
		close(exited)
	}()

	// A failed subscription is retried, and a new subscription catches up on missed changes
	sub := fake.next(t)
	waitTrigger(t, trigger)

	// Each address change triggers a reconciliation
	sub.ch <- netlink.AddrUpdate{NewAddr: true}
	waitTrigger(t, trigger)
	sub.ch <- netlink.AddrUpdate{NewAddr: false}
	waitTrigger(t, trigger)

	// A subscription closed by the kernel is released and replaced
	close(sub.ch)
	waitClosed(t, sub.done, "done of the closed subscription")
	sub = fake.next(t)
	waitTrigger(t, trigger)

	// Stopping releases the subscription
	close(stopCh)
	waitClosed(t, exited, "watcher")
	waitClosed(t, sub.done, "done of the last subscription")
}
