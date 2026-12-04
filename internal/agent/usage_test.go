package agent_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/virtmm/svmm-agent/internal/agent"
	"github.com/virtmm/svmm-agent/internal/fake"
	"github.com/virtmm/svmm-agent/internal/hypervisor"
	"github.com/virtmm/svmm-proto/events"
	cloudeventsv1 "github.com/virtmm/svmm-proto/gen/go/io/cloudevents/v1"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

// nextUsage skips other events until a usage report arrives.
func nextUsage(t *testing.T, ch <-chan *cloudeventsv1.CloudEvent) *agentv1.VmUsage {
	t.Helper()
	for {
		ev := next(t, ch)
		if ev.GetType() == events.TypeVMUsage {
			u, err := events.ParseVMUsage(ev)
			if err != nil {
				t.Fatal(err)
			}
			return u
		}
	}
}

func TestReportsUsageOfRunningVMs(t *testing.T) {
	srv := &fakeServer{got: make(chan *cloudeventsv1.CloudEvent, 256)}
	hv := fake.New(fake.Config{AgentID: "a1", HostUUID: "h1", Hostname: "kvm1", VMs: 3})
	a := agent.New(start(t, srv), agent.Options{
		AgentID: "a1", HeartbeatInterval: time.Hour, UsageInterval: 20 * time.Millisecond, Hypervisor: hv,
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = a.Run(ctx) }()

	// Two of the three fake VMs run.
	first := nextUsage(t, srv.got)
	second := nextUsage(t, srv.got)
	if len(first.GetSamples()) != 2 || len(second.GetSamples()) != 2 {
		t.Fatalf("samples: %d then %d", len(first.GetSamples()), len(second.GetSamples()))
	}
}

// failingUsage counts calls and fails them.
type failingUsage struct {
	hypervisor.Unsupported
	calls atomic.Int32
	err   error
}

func (f *failingUsage) Usage(context.Context) ([]*agentv1.VmUsage_Sample, error) {
	f.calls.Add(1)
	return nil, f.err
}

func TestUsageStopsWhenUnsupportedAndRetriesOtherErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		err      error
		retrying bool
	}{
		"unsupported": {hypervisor.ErrUnsupported, false},
		"transient":   {errors.New("libvirt restarting"), true},
	} {
		srv := &fakeServer{got: make(chan *cloudeventsv1.CloudEvent, 256)}
		hv := &failingUsage{err: tc.err}
		a := agent.New(start(t, srv), agent.Options{
			AgentID: "a1", HeartbeatInterval: time.Hour, UsageInterval: 10 * time.Millisecond, Hypervisor: hv,
		})
		ctx, cancel := context.WithCancel(context.Background())
		go func() { _ = a.Run(ctx) }()

		time.Sleep(150 * time.Millisecond)
		cancel()
		calls := hv.calls.Load()
		if tc.retrying && calls < 3 {
			t.Errorf("%s: only %d attempts", name, calls)
		}
		if !tc.retrying && calls != 1 {
			t.Errorf("%s: %d attempts, want 1", name, calls)
		}
	}
}

func TestNoUsageWhenDisabled(t *testing.T) {
	srv := &fakeServer{got: make(chan *cloudeventsv1.CloudEvent, 64)}
	hv := &failingUsage{err: errors.New("x")}
	a := agent.New(start(t, srv), agent.Options{AgentID: "a1", HeartbeatInterval: 10 * time.Millisecond, Hypervisor: hv})
	ctx, cancel := context.WithCancel(context.Background())
	go func() { _ = a.Run(ctx) }()
	time.Sleep(80 * time.Millisecond)
	cancel()
	if hv.calls.Load() != 0 {
		t.Fatal("usage collected although disabled")
	}
}

func TestReportsHostResources(t *testing.T) {
	srv := &fakeServer{got: make(chan *cloudeventsv1.CloudEvent, 256)}
	hv := fake.New(fake.Config{AgentID: "a1", HostUUID: "h1", Hostname: "kvm1", VMs: 1})
	a := agent.New(start(t, srv), agent.Options{
		AgentID: "a1", HeartbeatInterval: time.Hour, ResourcesInterval: 20 * time.Millisecond, Hypervisor: hv,
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = a.Run(ctx) }()

	for range 2 {
		for {
			ev := next(t, srv.got)
			if ev.GetType() != events.TypeHostResources {
				continue
			}
			res, err := events.ParseHostResources(ev)
			if err != nil || len(res.GetNetworks()) != 2 {
				t.Fatalf("res=%v err=%v", res, err)
			}
			break
		}
	}
}
