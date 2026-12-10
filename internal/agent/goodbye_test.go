package agent_test

import (
	"context"
	"testing"
	"time"

	"github.com/virtmm/svmm-agent/internal/agent"
	"github.com/virtmm/svmm-proto/events"
	cloudeventsv1 "github.com/virtmm/svmm-proto/gen/go/io/cloudevents/v1"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

// goodbyeFrom waits for the goodbye an agent sends when it is stopped.
func goodbyeFrom(t *testing.T, ch <-chan *cloudeventsv1.CloudEvent) *agentv1.Goodbye {
	t.Helper()
	for {
		ev := next(t, ch)
		if ev.GetType() == events.TypeGoodbye {
			g, err := events.ParseGoodbye(ev)
			if err != nil {
				t.Fatal(err)
			}
			return g
		}
	}
}

func stopAgent(t *testing.T, opts agent.Options) *agentv1.Goodbye {
	t.Helper()
	srv := &fakeServer{got: make(chan *cloudeventsv1.CloudEvent, 64)}
	opts.AgentID, opts.HeartbeatInterval = "a1", time.Hour
	a := agent.New(start(t, srv), opts)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	if _, err := events.ParseRegistration(next(t, srv.got)); err != nil {
		t.Fatal(err)
	}
	// Stop only once the agent is idle in its loop, which its first heartbeat shows. Cancelling
	// while it is still sending its startup reports fails those sends and skips the goodbye,
	// which a slow machine makes likely.
	for ev := next(t, srv.got); ev.GetType() != events.TypeHeartbeat; ev = next(t, srv.got) {
	}
	cancel()
	g := goodbyeFrom(t, srv.got)
	if err := <-done; err != context.Canceled {
		t.Fatalf("Run returned %v", err)
	}
	return g
}

func TestAStoppedAgentSaysGoodbye(t *testing.T) {
	// By default only the agent restarts.
	if g := stopAgent(t, agent.Options{}); g.GetReason() != agentv1.Goodbye_REASON_AGENT_RESTART {
		t.Fatalf("goodbye = %v", g)
	}
	// The reason comes from the caller, with the expected time away.
	g := stopAgent(t, agent.Options{Goodbye: agent.GoodbyeFunc("reboot", 90*time.Second, nil)})
	if g.GetReason() != agentv1.Goodbye_REASON_REBOOT || g.GetExpectedSeconds() != 90 {
		t.Fatalf("goodbye = %v", g)
	}
	// Without an override the reason is detected when the agent stops.
	g = stopAgent(t, agent.Options{Goodbye: agent.GoodbyeFunc("", 0, func() agentv1.Goodbye_Reason {
		return agentv1.Goodbye_REASON_POWEROFF
	})})
	if g.GetReason() != agentv1.Goodbye_REASON_POWEROFF || g.GetExpectedSeconds() != 0 {
		t.Fatalf("goodbye = %v", g)
	}
	// A function with nothing to say falls back to the default.
	g = stopAgent(t, agent.Options{Goodbye: func() *agentv1.Goodbye { return nil }})
	if g.GetReason() != agentv1.Goodbye_REASON_AGENT_RESTART {
		t.Fatalf("goodbye = %v", g)
	}
}

func TestParseGoodbyeReason(t *testing.T) {
	for in, want := range map[string]agentv1.Goodbye_Reason{
		"reboot": agentv1.Goodbye_REASON_REBOOT, "Power-Off": agentv1.Goodbye_REASON_POWEROFF,
		"halt": agentv1.Goodbye_REASON_POWEROFF, "maintenance": agentv1.Goodbye_REASON_MAINTENANCE,
		"agent-restart": agentv1.Goodbye_REASON_AGENT_RESTART, "restart": agentv1.Goodbye_REASON_AGENT_RESTART,
	} {
		if got, ok := agent.ParseGoodbyeReason(in); !ok || got != want {
			t.Errorf("%q = %v %v", in, got, ok)
		}
	}
	for _, in := range []string{"", "later", "kill"} {
		if _, ok := agent.ParseGoodbyeReason(in); ok {
			t.Errorf("%q accepted", in)
		}
	}
}

func TestReasonFromSystemdJobs(t *testing.T) {
	for jobs, want := range map[string]agentv1.Goodbye_Reason{
		"":                              agentv1.Goodbye_REASON_AGENT_RESTART,
		"512 sshd.service stop running": agentv1.Goodbye_REASON_AGENT_RESTART,
		"900 reboot.target start waiting\n1 a b c":                   agentv1.Goodbye_REASON_REBOOT,
		"901 systemd-reboot.service start running":                   agentv1.Goodbye_REASON_AGENT_RESTART,
		"902 poweroff.target start waiting":                          agentv1.Goodbye_REASON_POWEROFF,
		"903 halt.target start waiting":                              agentv1.Goodbye_REASON_POWEROFF,
		"904 kexec.target start waiting":                             agentv1.Goodbye_REASON_REBOOT,
		"902 poweroff.target start waiting\n900 reboot.target start": agentv1.Goodbye_REASON_REBOOT,
	} {
		if got := agent.ReasonFromJobs(jobs); got != want {
			t.Errorf("%q = %v, want %v", jobs, got, want)
		}
	}
	// Whatever this machine says, it is one of the reasons an agent can have.
	switch agent.DetectShutdown() {
	case agentv1.Goodbye_REASON_AGENT_RESTART, agentv1.Goodbye_REASON_REBOOT, agentv1.Goodbye_REASON_POWEROFF:
	default:
		t.Fatal("unexpected reason")
	}
}
