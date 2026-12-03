package commands_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/virtmm/svmm-agent/internal/commands"
	"github.com/virtmm/svmm-agent/internal/hypervisor"
	"github.com/virtmm/svmm-proto/events"
	cloudeventsv1 "github.com/virtmm/svmm-proto/gen/go/io/cloudevents/v1"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

// mock records calls and returns the configured error.
type mock struct {
	hypervisor.Unsupported
	err      error
	started  []string
	stopped  []string
	forced   bool
	calls    []string
	regCalls int
	block    bool
}

func (m *mock) Registration(ctx context.Context) (*agentv1.Registration, error) {
	m.regCalls++
	return &agentv1.Registration{}, m.err
}

func (m *mock) StartVM(ctx context.Context, uuid string) error {
	if m.block {
		<-ctx.Done()
		return ctx.Err()
	}
	m.started = append(m.started, uuid)
	return m.err
}

func (m *mock) StopVM(_ context.Context, uuid string, force bool) error {
	m.stopped = append(m.stopped, uuid)
	m.forced = force
	return m.err
}

func (m *mock) RebootVM(_ context.Context, uuid string) error {
	m.calls = append(m.calls, "reboot:"+uuid)
	return m.err
}

func (m *mock) PauseVM(_ context.Context, uuid string) error {
	m.calls = append(m.calls, "pause:"+uuid)
	return m.err
}

func (m *mock) ResumeVM(_ context.Context, uuid string) error {
	m.calls = append(m.calls, "resume:"+uuid)
	return m.err
}

func (m *mock) VNCEndpoint(_ context.Context, uuid string) (hypervisor.Endpoint, error) {
	m.calls = append(m.calls, "vnc:"+uuid)
	return hypervisor.Endpoint{Network: "tcp", Address: "127.0.0.1:5900"}, m.err
}

func TestOpenConsole(t *testing.T) {
	m := &mock{}
	ev, _ := events.NewOpenConsole("vm-1", agentv1.OpenConsoleCommand_KIND_VNC, "key-1", time.Now())
	out := commands.New(m, 0).Handle(context.Background(), ev)

	if out.Result.GetStatus() != agentv1.CommandResult_STATUS_OK || out.Console == nil {
		t.Fatalf("outcome = %+v", out)
	}
	if out.Console.SessionKey != "key-1" || out.Console.Endpoint.Address != "127.0.0.1:5900" {
		t.Fatalf("console = %+v", out.Console)
	}
	if out.ChangedVM != "" {
		t.Fatal("opening a console must not report the VM")
	}
}

func TestOpenConsoleFailures(t *testing.T) {
	now := time.Now()
	vnc := agentv1.OpenConsoleCommand_KIND_VNC

	for name, tc := range map[string]struct {
		vm, key string
		kind    agentv1.OpenConsoleCommand_Kind
		err     error
		code    agentv1.CommandResult_ErrorCode
	}{
		"no vm":        {"", "k", vnc, nil, agentv1.CommandResult_ERROR_CODE_INVALID_PARAMS},
		"no key":       {"vm-1", "", vnc, nil, agentv1.CommandResult_ERROR_CODE_INVALID_PARAMS},
		"unknown kind": {"vm-1", "k", agentv1.OpenConsoleCommand_KIND_UNSPECIFIED, nil, agentv1.CommandResult_ERROR_CODE_UNSUPPORTED},
		"not running":  {"vm-1", "k", vnc, hypervisor.ErrInvalidState, agentv1.CommandResult_ERROR_CODE_INVALID_STATE},
		"no console":   {"vm-1", "k", vnc, hypervisor.ErrNoConsole, agentv1.CommandResult_ERROR_CODE_UNSUPPORTED},
		"missing vm":   {"vm-1", "k", vnc, hypervisor.ErrNotFound, agentv1.CommandResult_ERROR_CODE_NOT_FOUND},
	} {
		ev, _ := events.NewOpenConsole(tc.vm, tc.kind, tc.key, now)
		out := commands.New(&mock{err: tc.err}, 0).Handle(context.Background(), ev)
		if out.Result.GetErrorCode() != tc.code || out.Console != nil {
			t.Errorf("%s: %+v", name, out)
		}
	}
}

func TestRebootPauseResumeCommands(t *testing.T) {
	now := time.Now()
	reboot, _ := events.NewRebootVM("vm-1", now)
	pause, _ := events.NewPauseVM("vm-1", now)
	resume, _ := events.NewResumeVM("vm-1", now)

	m := &mock{}
	h := commands.New(m, 0)
	for _, ev := range []*cloudeventsv1.CloudEvent{reboot, pause, resume} {
		if !commands.IsCommand(ev) {
			t.Fatalf("%s is not recognised as a command", ev.GetType())
		}
		out := h.Handle(context.Background(), ev)
		if out.Result.GetStatus() != agentv1.CommandResult_STATUS_OK || out.ChangedVM != "vm-1" {
			t.Fatalf("%s: %+v", ev.GetType(), out)
		}
	}
	if got := m.calls; len(got) != 3 || got[0] != "reboot:vm-1" || got[1] != "pause:vm-1" || got[2] != "resume:vm-1" {
		t.Fatalf("calls = %v", got)
	}
}

func TestVMActionFailures(t *testing.T) {
	ev, _ := events.NewRebootVM("", time.Now())
	out := commands.New(&mock{}, 0).Handle(context.Background(), ev)
	if out.Result.GetErrorCode() != agentv1.CommandResult_ERROR_CODE_INVALID_PARAMS {
		t.Fatalf("empty uuid: %v", out.Result)
	}

	ev, _ = events.NewPauseVM("vm-1", time.Now())
	out = commands.New(&mock{err: hypervisor.ErrInvalidState}, 0).Handle(context.Background(), ev)
	if out.Result.GetErrorCode() != agentv1.CommandResult_ERROR_CODE_INVALID_STATE || out.ChangedVM != "" {
		t.Fatalf("invalid state: %+v", out)
	}
}

func TestPingEchoes(t *testing.T) {
	ev, _ := events.NewPing("hello", time.Now())
	out := commands.New(&mock{}, 0).Handle(context.Background(), ev)

	if out.CommandID != ev.GetId() {
		t.Fatalf("command id = %q, want %q", out.CommandID, ev.GetId())
	}
	if out.Result.GetStatus() != agentv1.CommandResult_STATUS_OK || out.Result.GetData()["echo"] != "hello" {
		t.Fatalf("result = %v", out.Result)
	}
	if out.ChangedVM != "" || out.Refresh {
		t.Fatalf("ping must not trigger reports: %+v", out)
	}
}

func TestStartAndStopAreForwardedAndReportTheVM(t *testing.T) {
	m := &mock{}
	h := commands.New(m, 0)

	start, _ := events.NewStartVM("vm-1", time.Now())
	out := h.Handle(context.Background(), start)
	if out.Result.GetStatus() != agentv1.CommandResult_STATUS_OK || out.ChangedVM != "vm-1" {
		t.Fatalf("start = %+v", out)
	}

	stop, _ := events.NewStopVM("vm-2", true, time.Now())
	out = h.Handle(context.Background(), stop)
	if out.Result.GetStatus() != agentv1.CommandResult_STATUS_OK || out.ChangedVM != "vm-2" {
		t.Fatalf("stop = %+v", out)
	}
	if len(m.started) != 1 || m.started[0] != "vm-1" || len(m.stopped) != 1 || !m.forced {
		t.Fatalf("calls: started=%v stopped=%v forced=%v", m.started, m.stopped, m.forced)
	}
}

func TestMissingVMUUIDIsInvalidParams(t *testing.T) {
	h := commands.New(&mock{}, 0)
	for name, mk := range map[string]func() (*cloudeventsv1.CloudEvent, error){
		"start": func() (*cloudeventsv1.CloudEvent, error) { return events.NewStartVM("", time.Now()) },
		"stop":  func() (*cloudeventsv1.CloudEvent, error) { return events.NewStopVM("", false, time.Now()) },
	} {
		ev, _ := mk()
		out := h.Handle(context.Background(), ev)
		if out.Result.GetErrorCode() != agentv1.CommandResult_ERROR_CODE_INVALID_PARAMS || out.ChangedVM != "" {
			t.Errorf("%s: %+v", name, out)
		}
	}
}

func TestHypervisorErrorsMapToErrorCodes(t *testing.T) {
	cases := []struct {
		err  error
		want agentv1.CommandResult_ErrorCode
	}{
		{hypervisor.ErrNotFound, agentv1.CommandResult_ERROR_CODE_NOT_FOUND},
		{hypervisor.ErrUnsupported, agentv1.CommandResult_ERROR_CODE_UNSUPPORTED},
		{context.DeadlineExceeded, agentv1.CommandResult_ERROR_CODE_TIMEOUT},
		{errors.New("libvirt exploded"), agentv1.CommandResult_ERROR_CODE_HYPERVISOR_ERROR},
	}
	for _, c := range cases {
		h := commands.New(&mock{err: c.err}, 0)
		ev, _ := events.NewStartVM("vm-1", time.Now())
		out := h.Handle(context.Background(), ev)

		res := out.Result
		if res.GetStatus() != agentv1.CommandResult_STATUS_ERROR || res.GetErrorCode() != c.want {
			t.Errorf("%v: result = %v, want code %v", c.err, res, c.want)
		}
		if out.ChangedVM != "" {
			t.Errorf("%v: a failed command must not report a VM", c.err)
		}
	}
	// The libvirt text is passed through for the operator.
	h := commands.New(&mock{err: errors.New("libvirt exploded")}, 0)
	ev, _ := events.NewStartVM("vm-1", time.Now())
	if msg := h.Handle(context.Background(), ev).Result.GetMessage(); msg != "libvirt exploded" {
		t.Errorf("message = %q", msg)
	}
}

func TestCommandTimeout(t *testing.T) {
	h := commands.New(&mock{block: true}, 20*time.Millisecond)
	ev, _ := events.NewStartVM("vm-1", time.Now())

	out := h.Handle(context.Background(), ev)
	if out.Result.GetErrorCode() != agentv1.CommandResult_ERROR_CODE_TIMEOUT {
		t.Fatalf("result = %v", out.Result)
	}
}

func TestFullRefresh(t *testing.T) {
	ev, _ := events.NewFullRefresh(time.Now())

	out := commands.New(&mock{}, 0).Handle(context.Background(), ev)
	if out.Result.GetStatus() != agentv1.CommandResult_STATUS_OK || !out.Refresh {
		t.Fatalf("ok case: %+v", out)
	}

	// Nothing to report: fail in the result instead of claiming success.
	out = commands.New(&mock{err: hypervisor.ErrUnsupported}, 0).Handle(context.Background(), ev)
	if out.Result.GetErrorCode() != agentv1.CommandResult_ERROR_CODE_UNSUPPORTED || out.Refresh {
		t.Fatalf("unsupported case: %+v", out)
	}
}

func TestUnknownTypeIsUnsupported(t *testing.T) {
	ev := &cloudeventsv1.CloudEvent{Id: "x", Type: "io.svmm.command.reboot.v1"}
	out := commands.New(&mock{}, 0).Handle(context.Background(), ev)
	if out.Result.GetErrorCode() != agentv1.CommandResult_ERROR_CODE_UNSUPPORTED || out.CommandID != "x" {
		t.Fatalf("out = %+v", out)
	}
}

func TestMalformedPayloadsAreInvalidParams(t *testing.T) {
	h := commands.New(&mock{}, 0)
	for _, typ := range []string{events.TypePing, events.TypeFullRefresh} {
		// Right type, no payload at all.
		out := h.Handle(context.Background(), &cloudeventsv1.CloudEvent{Id: "x", Type: typ})
		if out.Result.GetErrorCode() != agentv1.CommandResult_ERROR_CODE_INVALID_PARAMS {
			t.Errorf("%s: %v", typ, out.Result)
		}
	}
}

func TestIsCommand(t *testing.T) {
	for _, typ := range []string{events.TypePing, events.TypeStartVM, events.TypeStopVM, events.TypeFullRefresh} {
		if !commands.IsCommand(&cloudeventsv1.CloudEvent{Type: typ}) {
			t.Errorf("%s should be a command", typ)
		}
	}
	for _, typ := range []string{events.TypeCommandResult, events.TypeHeartbeat, "other", ""} {
		if commands.IsCommand(&cloudeventsv1.CloudEvent{Type: typ}) {
			t.Errorf("%q should not be a command", typ)
		}
	}
}
