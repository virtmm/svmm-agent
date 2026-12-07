package agent_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/virtmm/svmm-agent/internal/agent"
	"github.com/virtmm/svmm-agent/internal/hypervisor"
	"github.com/virtmm/svmm-proto/events"
	cloudeventsv1 "github.com/virtmm/svmm-proto/gen/go/io/cloudevents/v1"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

// changingVMs lists VMs the test edits while the agent watches them.
type changingVMs struct {
	hypervisor.Unsupported
	mu  sync.Mutex
	vms []*agentv1.Vm
}

func (c *changingVMs) ListVMs(context.Context) ([]*agentv1.Vm, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]*agentv1.Vm, len(c.vms))
	for i, v := range c.vms {
		out[i] = &agentv1.Vm{Uuid: v.Uuid, Name: v.Name, State: v.State, Xml: v.Xml}
	}
	return out, nil
}

func (c *changingVMs) set(vms ...*agentv1.Vm) {
	c.mu.Lock()
	c.vms = vms
	c.mu.Unlock()
}

func nextVM(t *testing.T, ch <-chan *cloudeventsv1.CloudEvent) *agentv1.Vm {
	t.Helper()
	for {
		ev := next(t, ch)
		if ev.GetType() == events.TypeVM {
			vm, err := events.ParseVM(ev)
			if err != nil {
				t.Fatal(err)
			}
			return vm
		}
	}
}

func TestWatcherReportsChangesMadeOutsideSVMM(t *testing.T) {
	srv := &fakeServer{got: make(chan *cloudeventsv1.CloudEvent, 256)}
	hv := &changingVMs{}
	hv.set(
		&agentv1.Vm{Uuid: "a", Name: "a", State: agentv1.Vm_STATE_RUNNING},
		&agentv1.Vm{Uuid: "b", Name: "b", State: agentv1.Vm_STATE_SHUTOFF},
	)
	a := agent.New(start(t, srv), agent.Options{
		AgentID: "a1", HeartbeatInterval: time.Hour, WatchInterval: 10 * time.Millisecond, Hypervisor: hv,
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = a.Run(ctx) }()

	// The first pass reports what there is.
	seen := map[string]agentv1.Vm_Change{}
	for len(seen) < 2 {
		vm := nextVM(t, srv.got)
		seen[vm.GetUuid()] = vm.GetChange()
	}
	if seen["a"] != agentv1.Vm_CHANGE_ADDED || seen["b"] != agentv1.Vm_CHANGE_ADDED {
		t.Fatalf("first pass: %v", seen)
	}

	// A guest shuts down, and a VM is undefined with virsh.
	hv.set(&agentv1.Vm{Uuid: "a", Name: "a", State: agentv1.Vm_STATE_SHUTOFF})
	got := map[string]*agentv1.Vm{}
	for len(got) < 2 {
		vm := nextVM(t, srv.got)
		got[vm.GetUuid()] = vm
	}
	if got["a"].GetChange() != agentv1.Vm_CHANGE_MODIFIED || got["a"].GetState() != agentv1.Vm_STATE_SHUTOFF {
		t.Fatalf("changed VM: %v", got["a"])
	}
	if got["b"].GetChange() != agentv1.Vm_CHANGE_REMOVED {
		t.Fatalf("removed VM: %v", got["b"])
	}

	// Nothing changed: nothing is sent.
	select {
	case ev := <-srv.got:
		if ev.GetType() == events.TypeVM {
			t.Fatalf("an unchanged VM was reported again: %v", ev)
		}
	case <-time.After(100 * time.Millisecond):
	}
}

// eventedVMs is changingVMs with libvirt-style events.
type eventedVMs struct {
	*changingVMs
	wake chan struct{}
}

func (e *eventedVMs) Changes(context.Context) (<-chan struct{}, error) { return e.wake, nil }

func TestWatcherWakesOnEventsWithoutPolling(t *testing.T) {
	srv := &fakeServer{got: make(chan *cloudeventsv1.CloudEvent, 256)}
	hv := &eventedVMs{changingVMs: &changingVMs{}, wake: make(chan struct{}, 1)}
	hv.set(&agentv1.Vm{Uuid: "a", Name: "a", State: agentv1.Vm_STATE_RUNNING})
	a := agent.New(start(t, srv), agent.Options{
		AgentID: "a1", HeartbeatInterval: time.Hour, WatchInterval: 10 * time.Millisecond, Hypervisor: hv,
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = a.Run(ctx) }()

	if vm := nextVM(t, srv.got); vm.GetChange() != agentv1.Vm_CHANGE_ADDED {
		t.Fatalf("first pass: %v", vm)
	}

	// With events the WatchInterval is not the trigger (the safety net is a minute): a change
	// is not seen until libvirt says so.
	hv.set(&agentv1.Vm{Uuid: "a", Name: "a", State: agentv1.Vm_STATE_SHUTOFF})
	select {
	case ev := <-srv.got:
		if ev.GetType() == events.TypeVM {
			t.Fatalf("seen without an event: %v", ev)
		}
	case <-time.After(300 * time.Millisecond):
	}

	hv.wake <- struct{}{}
	vm := nextVM(t, srv.got)
	if vm.GetChange() != agentv1.Vm_CHANGE_MODIFIED || vm.GetState() != agentv1.Vm_STATE_SHUTOFF {
		t.Fatalf("after the event: %v", vm)
	}
}
