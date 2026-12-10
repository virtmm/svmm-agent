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

// managing is a mock that can also edit definitions and manage snapshots.
type managing struct {
	mock
	got  any
	name string
}

func (m *managing) SetAutostart(_ context.Context, uuid string, on bool) error {
	m.got = []any{uuid, on}
	return m.err
}
func (m *managing) UndefineVM(_ context.Context, cmd *agentv1.UndefineVmCommand) error {
	m.got = cmd
	return m.err
}
func (m *managing) CreateSnapshot(_ context.Context, cmd *agentv1.CreateSnapshotCommand) (string, error) {
	m.got = cmd
	return m.name, m.err
}
func (m *managing) RevertSnapshot(_ context.Context, cmd *agentv1.RevertSnapshotCommand) error {
	m.got = cmd
	return m.err
}
func (m *managing) DeleteSnapshot(_ context.Context, cmd *agentv1.DeleteSnapshotCommand) error {
	m.got = cmd
	return m.err
}

func TestDefinitionAndSnapshotCommands(t *testing.T) {
	now := time.Now()
	m := &managing{name: "before"}
	h := commands.New(m, 0)
	ctx := context.Background()
	ok := agentv1.CommandResult_STATUS_OK

	auto, _ := events.NewSetAutostart(&agentv1.SetAutostartCommand{VmUuid: "vm-1", Autostart: true}, now)
	undef, _ := events.NewUndefineVM(&agentv1.UndefineVmCommand{VmUuid: "vm-1", RequireShutoff: true, RemoveNvram: true}, now)
	create, _ := events.NewCreateSnapshot(&agentv1.CreateSnapshotCommand{VmUuid: "vm-1", Name: "before", Memory: true}, now)
	revert, _ := events.NewRevertSnapshot(&agentv1.RevertSnapshotCommand{VmUuid: "vm-1", Name: "before", Start: true, Force: true}, now)
	del, _ := events.NewDeleteSnapshot(&agentv1.DeleteSnapshotCommand{VmUuid: "vm-1", Name: "before", WithChildren: true}, now)
	for _, ev := range []*cloudeventsv1.CloudEvent{auto, undef, create, revert, del} {
		if !commands.IsCommand(ev) {
			t.Fatalf("%s is not a command", ev.GetType())
		}
	}

	out := h.Handle(ctx, auto)
	if out.Result.GetStatus() != ok || out.ChangedVM != "vm-1" || out.Snapshots || m.got.([]any)[1] != true {
		t.Fatalf("set_autostart: %+v %v", out, m.got)
	}

	out = h.Handle(ctx, undef)
	if got := m.got.(*agentv1.UndefineVmCommand); out.Result.GetStatus() != ok || out.RemovedVM != "vm-1" || out.ChangedVM != "" || !got.GetRequireShutoff() || !got.GetRemoveNvram() {
		t.Fatalf("undefine_vm: %+v %v", out, m.got)
	}

	out = h.Handle(ctx, create)
	if out.Result.GetStatus() != ok || out.Result.GetData()["name"] != "before" || out.ChangedVM != "vm-1" || !out.Snapshots || !m.got.(*agentv1.CreateSnapshotCommand).GetMemory() {
		t.Fatalf("create_snapshot: %+v", out)
	}

	out = h.Handle(ctx, revert)
	if got := m.got.(*agentv1.RevertSnapshotCommand); out.Result.GetStatus() != ok || out.ChangedVM != "vm-1" || !out.Snapshots || !got.GetStart() || !got.GetForce() {
		t.Fatalf("revert_snapshot: %+v", out)
	}

	out = h.Handle(ctx, del)
	if got := m.got.(*agentv1.DeleteSnapshotCommand); out.Result.GetStatus() != ok || out.ChangedVM != "vm-1" || !out.Snapshots || !got.GetWithChildren() {
		t.Fatalf("delete_snapshot: %+v", out)
	}
}

func TestDefinitionAndSnapshotCommandsNeedTheirParameters(t *testing.T) {
	now := time.Now()
	h := commands.New(&managing{}, 0)
	var evs []*cloudeventsv1.CloudEvent
	for _, f := range []func() (*cloudeventsv1.CloudEvent, error){
		func() (*cloudeventsv1.CloudEvent, error) {
			return events.NewSetAutostart(&agentv1.SetAutostartCommand{}, now)
		},
		func() (*cloudeventsv1.CloudEvent, error) {
			return events.NewUndefineVM(&agentv1.UndefineVmCommand{}, now)
		},
		func() (*cloudeventsv1.CloudEvent, error) {
			return events.NewCreateSnapshot(&agentv1.CreateSnapshotCommand{}, now)
		},
		func() (*cloudeventsv1.CloudEvent, error) {
			return events.NewRevertSnapshot(&agentv1.RevertSnapshotCommand{VmUuid: "vm-1"}, now)
		},
		func() (*cloudeventsv1.CloudEvent, error) {
			return events.NewDeleteSnapshot(&agentv1.DeleteSnapshotCommand{VmUuid: "vm-1"}, now)
		},
	} {
		ev, err := f()
		if err != nil {
			t.Fatal(err)
		}
		evs = append(evs, ev)
	}
	for _, ev := range evs {
		out := h.Handle(context.Background(), ev)
		if out.Result.GetErrorCode() != agentv1.CommandResult_ERROR_CODE_INVALID_PARAMS || out.ChangedVM != "" || out.RemovedVM != "" || out.Snapshots {
			t.Errorf("%s: %+v", ev.GetType(), out)
		}
	}
}

func TestDefinitionAndSnapshotFailuresKeepTheirCodeAndReportNothing(t *testing.T) {
	now := time.Now()
	create, _ := events.NewCreateSnapshot(&agentv1.CreateSnapshotCommand{VmUuid: "vm-1", Name: "s"}, now)
	undef, _ := events.NewUndefineVM(&agentv1.UndefineVmCommand{VmUuid: "vm-1"}, now)
	auto, _ := events.NewSetAutostart(&agentv1.SetAutostartCommand{VmUuid: "vm-1"}, now)
	revert, _ := events.NewRevertSnapshot(&agentv1.RevertSnapshotCommand{VmUuid: "vm-1", Name: "s"}, now)
	del, _ := events.NewDeleteSnapshot(&agentv1.DeleteSnapshotCommand{VmUuid: "vm-1", Name: "s"}, now)

	for err, code := range map[error]agentv1.CommandResult_ErrorCode{
		hypervisor.ErrNotFound:      agentv1.CommandResult_ERROR_CODE_NOT_FOUND,
		hypervisor.ErrAlreadyExists: agentv1.CommandResult_ERROR_CODE_ALREADY_EXISTS,
		hypervisor.ErrNoSpace:       agentv1.CommandResult_ERROR_CODE_NO_SPACE,
		hypervisor.ErrInvalidState:  agentv1.CommandResult_ERROR_CODE_INVALID_STATE,
		hypervisor.ErrUnsupported:   agentv1.CommandResult_ERROR_CODE_UNSUPPORTED,
	} {
		h := commands.New(&managing{mock: mock{err: err}}, 0)
		for _, ev := range []*cloudeventsv1.CloudEvent{create, undef, auto, revert, del} {
			out := h.Handle(context.Background(), ev)
			if out.Result.GetErrorCode() != code || out.ChangedVM != "" || out.RemovedVM != "" || out.Snapshots || out.Result.GetData()["name"] != "" {
				t.Errorf("%s with %v: %+v", ev.GetType(), err, out)
			}
		}
	}

	// The message of the hypervisor is kept, so the operator can read why.
	h := commands.New(&managing{mock: mock{err: errors.New("anything")}}, 0)
	if out := h.Handle(context.Background(), create); out.Result.GetErrorCode() != agentv1.CommandResult_ERROR_CODE_HYPERVISOR_ERROR || out.Result.GetMessage() != "anything" {
		t.Fatalf("other error: %+v", out)
	}
}

func TestAHypervisorWithoutDefinitionOrSnapshotSupportAnswersUnsupported(t *testing.T) {
	now := time.Now()
	h := commands.New(&mock{}, 0) // embeds hypervisor.Unsupported only
	for _, f := range []func() (*cloudeventsv1.CloudEvent, error){
		func() (*cloudeventsv1.CloudEvent, error) {
			return events.NewSetAutostart(&agentv1.SetAutostartCommand{VmUuid: "v"}, now)
		},
		func() (*cloudeventsv1.CloudEvent, error) {
			return events.NewUndefineVM(&agentv1.UndefineVmCommand{VmUuid: "v"}, now)
		},
		func() (*cloudeventsv1.CloudEvent, error) {
			return events.NewCreateSnapshot(&agentv1.CreateSnapshotCommand{VmUuid: "v"}, now)
		},
		func() (*cloudeventsv1.CloudEvent, error) {
			return events.NewRevertSnapshot(&agentv1.RevertSnapshotCommand{VmUuid: "v", Name: "s"}, now)
		},
		func() (*cloudeventsv1.CloudEvent, error) {
			return events.NewDeleteSnapshot(&agentv1.DeleteSnapshotCommand{VmUuid: "v", Name: "s"}, now)
		},
	} {
		ev, _ := f()
		if out := h.Handle(context.Background(), ev); out.Result.GetErrorCode() != agentv1.CommandResult_ERROR_CODE_UNSUPPORTED {
			t.Errorf("%s: %+v", ev.GetType(), out)
		}
	}
}
