package agent_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/virtmm/svmm-agent/internal/agent"
	"github.com/virtmm/svmm-agent/internal/hypervisor"
	"github.com/virtmm/svmm-proto/events"
	cloudeventsv1 "github.com/virtmm/svmm-proto/gen/go/io/cloudevents/v1"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

// snapHV lists VMs the test edits, stamps each listing with a new observation time (as libvirt's
// does), and lists snapshots like a hypervisor that has them.
type snapHV struct {
	hypervisor.Unsupported
	mu      sync.Mutex
	vms     []*agentv1.Vm
	listErr error
	asked   []string
}

func (h *snapHV) set(vms ...*agentv1.Vm) {
	h.mu.Lock()
	h.vms = vms
	h.mu.Unlock()
}

func (h *snapHV) Registration(context.Context) (*agentv1.Registration, error) {
	return &agentv1.Registration{}, nil
}

func (h *snapHV) ListVMs(context.Context) ([]*agentv1.Vm, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]*agentv1.Vm, len(h.vms))
	for i, v := range h.vms {
		c := proto.Clone(v).(*agentv1.Vm)
		c.ObservedAt = timestamppb.Now()
		out[i] = c
	}
	return out, nil
}

func (h *snapHV) VMSnapshots(_ context.Context, uuid string) (*agentv1.VmSnapshots, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.asked = append(h.asked, uuid)
	if h.listErr != nil {
		return nil, h.listErr
	}
	out := &agentv1.VmSnapshots{VmUuid: uuid}
	for _, v := range h.vms {
		if v.GetUuid() == uuid {
			for i := range v.GetSnapshotCount() {
				out.Snapshots = append(out.Snapshots, &agentv1.VmSnapshots_Snapshot{Name: string(rune('a' + i))})
			}
		}
	}
	return out, nil
}

func (h *snapHV) times(uuid string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, u := range h.asked {
		if u == uuid {
			n++
		}
	}
	return n
}

func nextSnapshots(t *testing.T, ch <-chan *cloudeventsv1.CloudEvent) *agentv1.VmSnapshots {
	t.Helper()
	for {
		ev := next(t, ch)
		if ev.GetType() == events.TypeVMSnapshots {
			s, err := events.ParseVMSnapshots(ev)
			if err != nil {
				t.Fatal(err)
			}
			return s
		}
	}
}

func TestSnapshotsAreSentAfterTheRefreshAndWhenTheirNumberChanges(t *testing.T) {
	srv := &fakeServer{got: make(chan *cloudeventsv1.CloudEvent, 256)}
	hv := &snapHV{}
	hv.set(
		&agentv1.Vm{Uuid: "a", Name: "a", State: agentv1.Vm_STATE_SHUTOFF, SnapshotCount: 2},
		&agentv1.Vm{Uuid: "b", Name: "b", State: agentv1.Vm_STATE_SHUTOFF},
	)
	a := agent.New(start(t, srv), agent.Options{
		AgentID: "a1", HeartbeatInterval: time.Hour, WatchInterval: 10 * time.Millisecond, Hypervisor: hv,
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = a.Run(ctx) }()

	// After the full refresh (its sync marker comes first), the list of the VM that has some.
	first := nextSnapshots(t, srv.got)
	if first.GetVmUuid() != "a" || len(first.GetSnapshots()) != 2 {
		t.Fatalf("first = %v", first)
	}

	// One more snapshot: the whole list again.
	hv.set(
		&agentv1.Vm{Uuid: "a", Name: "a", State: agentv1.Vm_STATE_SHUTOFF, SnapshotCount: 3},
		&agentv1.Vm{Uuid: "b", Name: "b", State: agentv1.Vm_STATE_SHUTOFF},
	)
	var s *agentv1.VmSnapshots
	for s = nextSnapshots(t, srv.got); len(s.GetSnapshots()) != 3; s = nextSnapshots(t, srv.got) {
	}
	if s.GetVmUuid() != "a" {
		t.Fatalf("second = %v", s)
	}

	// All gone: an empty list, so the server forgets them.
	hv.set(&agentv1.Vm{Uuid: "a", Name: "a", State: agentv1.Vm_STATE_SHUTOFF}, &agentv1.Vm{Uuid: "b", Name: "b"})
	for s = nextSnapshots(t, srv.got); len(s.GetSnapshots()) != 0; s = nextSnapshots(t, srv.got) {
	}

	if hv.times("b") != 0 {
		t.Fatal("snapshots were asked for a VM that has none")
	}
}

func TestAnUnchangedVMIsNotSentAgainEvenThoughItIsReadAgain(t *testing.T) {
	srv := &fakeServer{got: make(chan *cloudeventsv1.CloudEvent, 256)}
	hv := &snapHV{}
	hv.set(&agentv1.Vm{Uuid: "a", Name: "a", State: agentv1.Vm_STATE_RUNNING, Xml: "<d/>"})
	a := agent.New(start(t, srv), agent.Options{
		AgentID: "a1", HeartbeatInterval: time.Hour, WatchInterval: 5 * time.Millisecond, Hypervisor: hv,
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = a.Run(ctx) }()

	// The refresh and the watcher's first pass each send the VM once.
	nextVM(t, srv.got)
	nextVM(t, srv.got)
	// Every pass reads the VM with a new observation time; that is not a change.
	deadline := time.After(300 * time.Millisecond)
	for {
		select {
		case ev := <-srv.got:
			if ev.GetType() == events.TypeVM {
				t.Fatalf("resent: %v", ev)
			}
		case <-deadline:
			return
		}
	}
}

func TestChangesOfAutostartAndPendingDefinitionAreReported(t *testing.T) {
	srv := &fakeServer{got: make(chan *cloudeventsv1.CloudEvent, 256)}
	hv := &snapHV{}
	yes := true
	hv.set(&agentv1.Vm{Uuid: "a", Name: "a", State: agentv1.Vm_STATE_RUNNING, Xml: "<d/>"})
	a := agent.New(start(t, srv), agent.Options{
		AgentID: "a1", HeartbeatInterval: time.Hour, WatchInterval: 5 * time.Millisecond, Hypervisor: hv,
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = a.Run(ctx) }()
	nextVM(t, srv.got)
	nextVM(t, srv.got)

	hv.set(&agentv1.Vm{Uuid: "a", Name: "a", State: agentv1.Vm_STATE_RUNNING, Xml: "<d/>", Autostart: &yes})
	for vm := nextVM(t, srv.got); !vm.GetAutostart(); vm = nextVM(t, srv.got) {
	}
	hv.set(&agentv1.Vm{Uuid: "a", Name: "a", State: agentv1.Vm_STATE_RUNNING, Xml: "<d/>", Autostart: &yes, InactiveXml: "<d saved/>"})
	for vm := nextVM(t, srv.got); vm.GetInactiveXml() == ""; vm = nextVM(t, srv.got) {
	}
}

func TestSnapshotsThatCannotBeReadAreRetried(t *testing.T) {
	srv := &fakeServer{got: make(chan *cloudeventsv1.CloudEvent, 256)}
	hv := &snapHV{listErr: errors.New("libvirt busy")}
	hv.set(&agentv1.Vm{Uuid: "a", Name: "a", State: agentv1.Vm_STATE_SHUTOFF, SnapshotCount: 1})
	a := agent.New(start(t, srv), agent.Options{
		AgentID: "a1", HeartbeatInterval: time.Hour, WatchInterval: 5 * time.Millisecond, Hypervisor: hv,
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = a.Run(ctx) }()
	nextVM(t, srv.got)

	// The listing failed: the connection and the VM are fine, and a later change retries.
	deadline := time.Now().Add(2 * time.Second)
	for hv.times("a") < 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	hv.mu.Lock()
	hv.listErr = nil
	hv.mu.Unlock()
	hv.set(&agentv1.Vm{Uuid: "a", Name: "a", State: agentv1.Vm_STATE_RUNNING, SnapshotCount: 1})
	if s := nextSnapshots(t, srv.got); len(s.GetSnapshots()) != 1 {
		t.Fatalf("snapshots = %v", s)
	}
}
