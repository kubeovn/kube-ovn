package controller

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func TestSubnetStatusEventFanoutReplaysCoalescedPendingEvents(t *testing.T) {
	fanout := newSubnetStatusEventFanout()
	fanout.publish("subnet-a", "IP")
	fanout.publish("subnet-a", "Pod")
	fanout.publish("subnet-b", "VIP")

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	events := make(chan subnetStatusEvent, 2)
	unsubscribe := fanout.subscribe(ctx, func(name, sourceKind string) {
		events <- subnetStatusEvent{name: name, sourceKind: sourceKind}
	})
	defer unsubscribe()

	got := []subnetStatusEvent{<-events, <-events}
	require.ElementsMatch(t, []subnetStatusEvent{
		{name: "subnet-a", sourceKind: "Pod"},
		{name: "subnet-b", sourceKind: "VIP"},
	}, got)
}

func TestSubnetStatusEventFanoutNilContextRequiresExplicitUnsubscribe(t *testing.T) {
	fanout := newSubnetStatusEventFanout()
	events := make(chan subnetStatusEvent, 1)
	var nilContext context.Context
	unsubscribe := fanout.subscribe(nilContext, func(name, sourceKind string) {
		events <- subnetStatusEvent{name: name, sourceKind: sourceKind}
	})

	fanout.publish("subnet-a", "IP")
	require.Equal(t, subnetStatusEvent{name: "subnet-a", sourceKind: "IP"}, <-events)
	unsubscribe()
	fanout.publish("subnet-b", "IP")
	select {
	case event := <-events:
		t.Fatalf("received event after explicit unsubscribe: %+v", event)
	case <-time.After(20 * time.Millisecond):
	}
}

func TestEnqueueSubnetStatusPreservesLegacyQueueAndFansOut(t *testing.T) {
	c := &Controller{
		updateSubnetStatusQueue: newTypedRateLimitingQueue[string]("UpdateSubnetStatus", nil),
		subnetStatusEvents:      newSubnetStatusEventFanout(),
	}
	t.Cleanup(c.updateSubnetStatusQueue.ShutDown)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	events := make(chan subnetStatusEvent, 1)
	unsubscribe := c.SubscribeSubnetStatusEvents(ctx, func(name, sourceKind string) {
		events <- subnetStatusEvent{name: name, sourceKind: sourceKind}
	})
	defer unsubscribe()

	c.enqueueSubnetStatus("subnet-a", "EIP")
	item, shutdown := c.updateSubnetStatusQueue.Get()
	require.False(t, shutdown)
	require.Equal(t, "subnet-a", item)
	c.updateSubnetStatusQueue.Done(item)
	c.updateSubnetStatusQueue.Forget(item)
	require.Equal(t, subnetStatusEvent{name: "subnet-a", sourceKind: "EIP"}, <-events)
}

func TestEnqueueSubnetStatusAfterDelaysFanout(t *testing.T) {
	c := &Controller{
		updateSubnetStatusQueue: newTypedRateLimitingQueue[string]("UpdateSubnetStatus", nil),
		subnetStatusEvents:      newSubnetStatusEventFanout(),
	}
	t.Cleanup(c.updateSubnetStatusQueue.ShutDown)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	events := make(chan subnetStatusEvent, 1)
	unsubscribe := c.SubscribeSubnetStatusEvents(ctx, func(name, sourceKind string) {
		events <- subnetStatusEvent{name: name, sourceKind: sourceKind}
	})
	defer unsubscribe()

	c.enqueueSubnetStatusAfter("subnet-a", "VIP", 10*time.Millisecond)
	select {
	case event := <-events:
		require.Equal(t, subnetStatusEvent{name: "subnet-a", sourceKind: "VIP"}, event)
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for delayed status fan-out")
	}
}

func TestSubnetWriterStatusEventsDoNotEnqueueActiveLifecycle(t *testing.T) {
	config := &Configuration{ControllerRuntimeMode: ControllerRuntimeModeSubnetWriter}
	c := &Controller{
		config:                  config,
		updateSubnetStatusQueue: newTypedRateLimitingQueue[string]("UpdateSubnetStatus", nil),
		subnetRuntimeEvents:     newSubnetRuntimeEventFanout(),
		subnetStatusEvents:      newSubnetStatusEventFanoutForConfig(config),
	}
	t.Cleanup(c.updateSubnetStatusQueue.ShutDown)

	events := make(chan subnetStatusEvent, 2)
	unsubscribe := c.SubscribeSubnetStatusEvents(t.Context(), func(name, sourceKind string) {
		events <- subnetStatusEvent{name: name, sourceKind: sourceKind}
	})
	defer unsubscribe()
	c.enqueueSubnetStatus("subnet-a", "IP")
	select {
	case event := <-events:
		require.Equal(t, subnetStatusEvent{name: "subnet-a", sourceKind: "IP"}, event)
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for Subnet IP status event")
	}

	c.enqueueSubnetStatusAfter("subnet-a", "VIP", time.Millisecond)
	select {
	case event := <-events:
		require.Equal(t, subnetStatusEvent{name: "subnet-a", sourceKind: "VIP"}, event)
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for delayed Subnet status event")
	}
	require.Empty(t, c.subnetRuntimeEvents.pending)
	require.Zero(t, c.updateSubnetStatusQueue.Len())
}

func TestSubnetWriterAuxiliaryIPAddAndDeleteEnqueueStatus(t *testing.T) {
	c := &Controller{
		config:              &Configuration{ControllerRuntimeMode: ControllerRuntimeModeSubnetWriter},
		subnetRuntimeEvents: newSubnetRuntimeEventFanout(),
		subnetStatusEvents:  newSubnetStatusEventFanout(),
	}
	for _, name := range []string{fmt.Sprintf(util.McastQuerierName, "subnet-a"), fmt.Sprintf(util.U2OInterconnName, "ovn-cluster", "subnet-a")} {
		ip := &kubeovnv1.IP{Name: name, Spec: kubeovnv1.IPSpec{Subnet: "subnet-a"}}
		c.enqueueAddIP(ip)
		require.Equal(t, subnetStatusEvent{name: "subnet-a", sourceKind: "IP"}, c.subnetStatusEvents.pending["subnet-a"])
		delete(c.subnetStatusEvents.pending, "subnet-a")
		c.enqueueDelIP(ip)
		require.Equal(t, subnetStatusEvent{name: "subnet-a", sourceKind: "IP"}, c.subnetStatusEvents.pending["subnet-a"])
		delete(c.subnetStatusEvents.pending, "subnet-a")
	}
	require.Empty(t, c.subnetRuntimeEvents.pending)
}
