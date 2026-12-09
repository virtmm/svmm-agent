package commands_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"github.com/virtmm/svmm-agent/internal/commands"
	"github.com/virtmm/svmm-agent/internal/domainxml"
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
	deleted  hypervisor.Deleted
	block    bool
	ref      hypervisor.VMRef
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

func (m *mock) SerialConsole(_ context.Context, uuid string) (io.ReadWriteCloser, error) {
	m.calls = append(m.calls, "serial:"+uuid)
	if m.err != nil {
		return nil, m.err
	}
	c, _ := net.Pipe()
	return c, nil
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
	if out.Console.SessionKey != "key-1" || out.Console.Label != "vnc tcp 127.0.0.1:5900" || out.Console.Open == nil {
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
		{context.Canceled, agentv1.CommandResult_ERROR_CODE_CANCELLED},
		{fmt.Errorf("volume x: %w", hypervisor.ErrAlreadyExists), agentv1.CommandResult_ERROR_CODE_ALREADY_EXISTS},
		{hypervisor.ErrInUse, agentv1.CommandResult_ERROR_CODE_IN_USE},
		{hypervisor.ErrBusy, agentv1.CommandResult_ERROR_CODE_BUSY},
		{hypervisor.ErrNoSpace, agentv1.CommandResult_ERROR_CODE_NO_SPACE},
		{hypervisor.ErrPermissionDenied, agentv1.CommandResult_ERROR_CODE_PERMISSION_DENIED},
		{hypervisor.ErrInvalidState, agentv1.CommandResult_ERROR_CODE_INVALID_STATE},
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

func TestOpenSerialConsole(t *testing.T) {
	m := &mock{}
	ev, _ := events.NewOpenConsole("vm-1", agentv1.OpenConsoleCommand_KIND_SERIAL, "key-2", time.Now())
	out := commands.New(m, 0).Handle(context.Background(), ev)

	if out.Result.GetStatus() != agentv1.CommandResult_STATUS_OK || out.Console == nil {
		t.Fatalf("outcome = %+v", out)
	}
	if out.Console.Label != "serial" || out.Console.SessionKey != "key-2" {
		t.Fatalf("console = %+v", out.Console)
	}
	// The stream was opened when the command was accepted, and Open hands it over.
	if len(m.calls) != 1 || m.calls[0] != "serial:vm-1" {
		t.Fatalf("calls = %v", m.calls)
	}
	rw, err := out.Console.Open(context.Background())
	if err != nil || rw == nil {
		t.Fatalf("Open = %v, %v", rw, err)
	}
	_ = rw.Close()
}

func TestOpenSerialConsoleFailures(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		code agentv1.CommandResult_ErrorCode
	}{
		"not running": {hypervisor.ErrInvalidState, agentv1.CommandResult_ERROR_CODE_INVALID_STATE},
		"no serial":   {hypervisor.ErrNoConsole, agentv1.CommandResult_ERROR_CODE_UNSUPPORTED},
		"missing vm":  {hypervisor.ErrNotFound, agentv1.CommandResult_ERROR_CODE_NOT_FOUND},
	} {
		ev, _ := events.NewOpenConsole("vm-1", agentv1.OpenConsoleCommand_KIND_SERIAL, "k", time.Now())
		out := commands.New(&mock{err: tc.err}, 0).Handle(context.Background(), ev)
		if out.Result.GetErrorCode() != tc.code || out.Console != nil {
			t.Errorf("%s: %+v", name, out)
		}
	}
}

func (m *mock) DefineVM(_ context.Context, xml string, start bool) (hypervisor.VMRef, error) {
	m.calls = append(m.calls, "define:"+xml)
	if m.ref.UUID == "" && m.err == nil {
		m.ref = hypervisor.VMRef{UUID: "new-1", Name: "fresh"}
	}
	return m.ref, m.err
}

func (m *mock) CreateVM(_ context.Context, spec *agentv1.VmSpec, start bool) (hypervisor.VMRef, error) {
	m.calls = append(m.calls, "create:"+spec.GetName())
	if m.ref.UUID == "" && m.err == nil {
		m.ref = hypervisor.VMRef{UUID: "new-2", Name: spec.GetName()}
	}
	return m.ref, m.err
}

func TestDefineAndCreateVM(t *testing.T) {
	now := time.Now()
	m := &mock{}
	h := commands.New(m, 0)

	def, _ := events.NewDefineVM("<domain/>", true, now)
	if !commands.IsCommand(def) {
		t.Fatal("define_vm is not a command")
	}
	out := h.Handle(context.Background(), def)
	if out.Result.GetStatus() != agentv1.CommandResult_STATUS_OK || out.ChangedVM != "new-1" ||
		out.Result.GetData()["vm_uuid"] != "new-1" || out.Result.GetData()["name"] != "fresh" {
		t.Fatalf("define = %+v", out)
	}

	m.ref = hypervisor.VMRef{}
	cr, _ := events.NewCreateVM(&agentv1.VmSpec{Name: "web"}, false, now)
	out = h.Handle(context.Background(), cr)
	if out.ChangedVM != "new-2" || out.Result.GetData()["name"] != "web" {
		t.Fatalf("create = %+v", out)
	}
	if len(m.calls) != 2 || m.calls[0] != "define:<domain/>" || m.calls[1] != "create:web" {
		t.Fatalf("calls = %v", m.calls)
	}
}

func TestDefineAndCreateFailures(t *testing.T) {
	now := time.Now()
	empty, _ := events.NewDefineVM("", false, now)
	out := commands.New(&mock{}, 0).Handle(context.Background(), empty)
	if out.Result.GetErrorCode() != agentv1.CommandResult_ERROR_CODE_INVALID_PARAMS {
		t.Fatalf("empty xml: %+v", out)
	}
	nospec, _ := events.NewCreateVM(nil, false, now)
	out = commands.New(&mock{}, 0).Handle(context.Background(), nospec)
	if out.Result.GetErrorCode() != agentv1.CommandResult_ERROR_CODE_INVALID_PARAMS {
		t.Fatalf("no spec: %+v", out)
	}

	// An invalid spec is the caller's mistake.
	cr, _ := events.NewCreateVM(&agentv1.VmSpec{Name: "x"}, false, now)
	out = commands.New(&mock{err: fmt.Errorf("%w: bad", domainxml.ErrInvalidSpec)}, 0).Handle(context.Background(), cr)
	if out.Result.GetErrorCode() != agentv1.CommandResult_ERROR_CODE_INVALID_PARAMS || out.ChangedVM != "" || out.Result.GetData() != nil {
		t.Fatalf("invalid spec: %+v", out)
	}

	// Defined but not started: an error that still names the VM.
	def, _ := events.NewDefineVM("<domain/>", true, now)
	m := &mock{err: errors.New("could not start"), ref: hypervisor.VMRef{UUID: "u", Name: "n"}}
	out = commands.New(m, 0).Handle(context.Background(), def)
	if out.Result.GetStatus() != agentv1.CommandResult_STATUS_ERROR || out.ChangedVM != "u" || out.Result.GetData()["vm_uuid"] != "u" {
		t.Fatalf("partial: %+v", out)
	}
}

func (m *mock) CreateNetwork(_ context.Context, cmd *agentv1.CreateNetworkCommand) error {
	m.calls = append(m.calls, "net:"+cmd.GetName())
	return m.err
}

func (m *mock) NetworkAction(_ context.Context, name string, a agentv1.NetworkActionCommand_Action) error {
	m.calls = append(m.calls, "netact:"+name+":"+a.String())
	return m.err
}

func TestCreateNetworkCommand(t *testing.T) {
	now := time.Now()
	m := &mock{}
	h := commands.New(m, 0)

	ev, _ := events.NewCreateNetwork(&agentv1.CreateNetworkCommand{Name: "lab"}, now)
	if !commands.IsCommand(ev) {
		t.Fatal("create_network is not a command")
	}
	out := h.Handle(context.Background(), ev)
	if out.Result.GetStatus() != agentv1.CommandResult_STATUS_OK || !out.Resources || out.ChangedVM != "" {
		t.Fatalf("out = %+v", out)
	}

	noName, _ := events.NewCreateNetwork(&agentv1.CreateNetworkCommand{}, now)
	out = h.Handle(context.Background(), noName)
	if out.Result.GetErrorCode() != agentv1.CommandResult_ERROR_CODE_INVALID_PARAMS || out.Resources {
		t.Fatalf("no name: %+v", out)
	}

	// An invalid request changes nothing; any other failure may have left a network behind.
	m.err = domainxml.ErrInvalidSpec
	out = h.Handle(context.Background(), ev)
	if out.Result.GetErrorCode() != agentv1.CommandResult_ERROR_CODE_INVALID_PARAMS || out.Resources {
		t.Fatalf("invalid: %+v", out)
	}
	m.err = errors.New("address in use")
	out = h.Handle(context.Background(), ev)
	if out.Result.GetErrorCode() != agentv1.CommandResult_ERROR_CODE_HYPERVISOR_ERROR || !out.Resources {
		t.Fatalf("start failure: %+v", out)
	}
}

func TestNetworkActionCommand(t *testing.T) {
	now := time.Now()
	m := &mock{}
	h := commands.New(m, 0)

	ev, _ := events.NewNetworkAction("lab", agentv1.NetworkActionCommand_ACTION_DELETE, now)
	if !commands.IsCommand(ev) {
		t.Fatal("network_action is not a command")
	}
	out := h.Handle(context.Background(), ev)
	if out.Result.GetStatus() != agentv1.CommandResult_STATUS_OK || !out.Resources ||
		len(m.calls) != 1 || m.calls[0] != "netact:lab:ACTION_DELETE" {
		t.Fatalf("out = %+v calls = %v", out, m.calls)
	}

	for name, bad := range map[string]struct {
		n string
		a agentv1.NetworkActionCommand_Action
	}{
		"no name":   {"", agentv1.NetworkActionCommand_ACTION_START},
		"no action": {"lab", agentv1.NetworkActionCommand_ACTION_UNSPECIFIED},
	} {
		ev, _ := events.NewNetworkAction(bad.n, bad.a, now)
		out := h.Handle(context.Background(), ev)
		if out.Result.GetErrorCode() != agentv1.CommandResult_ERROR_CODE_INVALID_PARAMS || out.Resources {
			t.Fatalf("%s: %+v", name, out)
		}
	}

	m.err = hypervisor.ErrInvalidState
	ev2, _ := events.NewNetworkAction("lab", agentv1.NetworkActionCommand_ACTION_DELETE, now)
	out = h.Handle(context.Background(), ev2)
	if out.Result.GetErrorCode() != agentv1.CommandResult_ERROR_CODE_INVALID_STATE || out.Resources {
		t.Fatalf("active network: %+v", out)
	}
	m.err = hypervisor.ErrNotFound
	out = h.Handle(context.Background(), ev2)
	if out.Result.GetErrorCode() != agentv1.CommandResult_ERROR_CODE_NOT_FOUND {
		t.Fatalf("unknown network: %+v", out)
	}
}

func (m *mock) DeleteVM(_ context.Context, uuid string, removeStorage bool, paths []string) (hypervisor.Deleted, error) {
	m.calls = append(m.calls, fmt.Sprintf("delete:%s:%v:%v", uuid, removeStorage, paths))
	return m.deleted, m.err
}

func TestDeleteVMCommand(t *testing.T) {
	now := time.Now()
	m := &mock{deleted: hypervisor.Deleted{Removed: []string{"/i/a.qcow2"}, Kept: []string{"/i/b (shared)"}}}
	h := commands.New(m, 0)

	ev, _ := events.NewDeleteVM("vm-1", true, []string{"/i/a.qcow2"}, now)
	if !commands.IsCommand(ev) {
		t.Fatal("delete_vm is not a command")
	}
	out := h.Handle(context.Background(), ev)
	if out.Result.GetStatus() != agentv1.CommandResult_STATUS_OK || out.RemovedVM != "vm-1" ||
		m.calls[0] != "delete:vm-1:true:[/i/a.qcow2]" ||
		out.Result.GetData()["removed"] != "/i/a.qcow2" || out.Result.GetData()["kept"] != "/i/b (shared)" {
		t.Fatalf("out = %+v calls = %v", out, m.calls)
	}

	bad, _ := events.NewDeleteVM("", false, nil, now)
	if out := h.Handle(context.Background(), bad); out.Result.GetErrorCode() != agentv1.CommandResult_ERROR_CODE_INVALID_PARAMS || out.RemovedVM != "" {
		t.Fatalf("no uuid: %+v", out)
	}

	m.err = hypervisor.ErrNotFound
	m.deleted = hypervisor.Deleted{}
	out = h.Handle(context.Background(), ev)
	if out.Result.GetErrorCode() != agentv1.CommandResult_ERROR_CODE_NOT_FOUND || out.RemovedVM != "" {
		t.Fatalf("unknown vm: %+v", out)
	}
}

func (m *mock) Volumes(_ context.Context, pool string) (*agentv1.PoolVolumes, error) {
	m.calls = append(m.calls, "volumes:"+pool)
	return &agentv1.PoolVolumes{Pool: pool}, m.err
}

func (m *mock) DeleteVolume(_ context.Context, pool, name string) error {
	m.calls = append(m.calls, "delvol:"+pool+"/"+name)
	return m.err
}

func (m *mock) ChangeMedia(_ context.Context, uuid, target, path string) error {
	m.calls = append(m.calls, "media:"+uuid+":"+target+":"+path)
	return m.err
}

func TestVolumeAndMediaCommands(t *testing.T) {
	now := time.Now()
	m := &mock{}
	h := commands.New(m, 0)
	ctx := context.Background()

	lv, _ := events.NewListVolumes("images", now)
	if out := h.Handle(ctx, lv); out.Result.GetStatus() != agentv1.CommandResult_STATUS_OK || out.Volumes != "images" || out.Resources {
		t.Fatalf("list: %+v", out)
	}
	bad, _ := events.NewListVolumes("", now)
	if out := h.Handle(ctx, bad); out.Result.GetErrorCode() != agentv1.CommandResult_ERROR_CODE_INVALID_PARAMS || out.Volumes != "" {
		t.Fatalf("list without pool: %+v", out)
	}

	dv, _ := events.NewDeleteVolume("images", "a.qcow2", now)
	if out := h.Handle(ctx, dv); out.Volumes != "images" || !out.Resources || m.calls[len(m.calls)-1] != "delvol:images/a.qcow2" {
		t.Fatalf("delete: %+v %v", out, m.calls)
	}
	m.err = hypervisor.ErrInvalidState
	if out := h.Handle(ctx, dv); out.Result.GetErrorCode() != agentv1.CommandResult_ERROR_CODE_INVALID_STATE || out.Volumes != "" || out.Resources {
		t.Fatalf("delete in use: %+v", out)
	}
	m.err = nil

	cm, _ := events.NewChangeMedia("vm-1", "sda", "/i/a.iso", now)
	if out := h.Handle(ctx, cm); out.ChangedVM != "vm-1" || m.calls[len(m.calls)-1] != "media:vm-1:sda:/i/a.iso" {
		t.Fatalf("media: %+v %v", out, m.calls)
	}
	eject, _ := events.NewChangeMedia("vm-1", "sda", "", now)
	if out := h.Handle(ctx, eject); out.Result.GetStatus() != agentv1.CommandResult_STATUS_OK {
		t.Fatalf("eject: %+v", out)
	}
	noDrive, _ := events.NewChangeMedia("vm-1", "", "", now)
	if out := h.Handle(ctx, noDrive); out.Result.GetErrorCode() != agentv1.CommandResult_ERROR_CODE_INVALID_PARAMS {
		t.Fatalf("no drive: %+v", out)
	}
}

func (m *mock) CreatePool(_ context.Context, cmd *agentv1.CreatePoolCommand) error {
	m.calls = append(m.calls, "mkpool:"+cmd.GetName())
	return m.err
}

func (m *mock) PoolAction(_ context.Context, name string, a agentv1.PoolActionCommand_Action, del bool) error {
	m.calls = append(m.calls, fmt.Sprintf("poolact:%s:%s:%v", name, a, del))
	return m.err
}

func (m *mock) ChangeInterface(_ context.Context, cmd *agentv1.ChangeInterfaceCommand) error {
	m.calls = append(m.calls, "nic:"+cmd.GetVmUuid()+":"+cmd.GetOp().String())
	return m.err
}

func TestPoolCommands(t *testing.T) {
	now := time.Now()
	m := &mock{}
	h := commands.New(m, 0)
	ctx := context.Background()

	create, _ := events.NewCreatePool(&agentv1.CreatePoolCommand{Name: "p"}, now)
	act, _ := events.NewPoolAction("p", agentv1.PoolActionCommand_ACTION_DELETE, true, now)
	for _, ev := range []*cloudeventsv1.CloudEvent{create, act} {
		if !commands.IsCommand(ev) {
			t.Fatalf("%s is not a command", ev.GetType())
		}
		if out := h.Handle(ctx, ev); out.Result.GetStatus() != agentv1.CommandResult_STATUS_OK || !out.Resources {
			t.Fatalf("out = %+v", out)
		}
	}
	if len(m.calls) != 2 || m.calls[0] != "mkpool:p" || m.calls[1] != "poolact:p:ACTION_DELETE:true" {
		t.Fatalf("calls = %v", m.calls)
	}

	noName, _ := events.NewCreatePool(&agentv1.CreatePoolCommand{}, now)
	noAction, _ := events.NewPoolAction("p", agentv1.PoolActionCommand_ACTION_UNSPECIFIED, false, now)
	for _, ev := range []*cloudeventsv1.CloudEvent{noName, noAction} {
		out := h.Handle(ctx, ev)
		if out.Result.GetErrorCode() != agentv1.CommandResult_ERROR_CODE_INVALID_PARAMS || out.Resources {
			t.Fatalf("%s: %+v", ev.GetType(), out)
		}
	}

	m.err = domainxml.ErrInvalidSpec
	if out := h.Handle(ctx, create); out.Resources {
		t.Fatalf("an invalid pool is not reported: %+v", out)
	}
	m.err = errors.New("did not start")
	if out := h.Handle(ctx, create); out.Result.GetStatus() == agentv1.CommandResult_STATUS_OK || !out.Resources {
		t.Fatalf("a defined pool that failed to start is reported: %+v", out)
	}
	m.err = hypervisor.ErrInvalidState
	if out := h.Handle(ctx, act); out.Result.GetErrorCode() != agentv1.CommandResult_ERROR_CODE_INVALID_STATE || out.Resources {
		t.Fatalf("pool in use: %+v", out)
	}
}

func TestChangeInterfaceCommand(t *testing.T) {
	now := time.Now()
	m := &mock{}
	h := commands.New(m, 0)
	ctx := context.Background()

	ev, _ := events.NewChangeInterface(&agentv1.ChangeInterfaceCommand{VmUuid: "vm-1", Op: agentv1.ChangeInterfaceCommand_OP_ADD}, now)
	if !commands.IsCommand(ev) {
		t.Fatal("change_interface is not a command")
	}
	out := h.Handle(ctx, ev)
	if out.Result.GetStatus() != agentv1.CommandResult_STATUS_OK || out.ChangedVM != "vm-1" || m.calls[0] != "nic:vm-1:OP_ADD" {
		t.Fatalf("out = %+v calls = %v", out, m.calls)
	}
	bad, _ := events.NewChangeInterface(&agentv1.ChangeInterfaceCommand{VmUuid: "vm-1"}, now)
	if out := h.Handle(ctx, bad); out.Result.GetErrorCode() != agentv1.CommandResult_ERROR_CODE_INVALID_PARAMS || out.ChangedVM != "" {
		t.Fatalf("no op: %+v", out)
	}
	m.err = hypervisor.ErrNotFound
	if out := h.Handle(ctx, ev); out.Result.GetErrorCode() != agentv1.CommandResult_ERROR_CODE_NOT_FOUND || out.ChangedVM != "" {
		t.Fatalf("unknown VM: %+v", out)
	}
}

func (m *mock) ChangeDisk(_ context.Context, cmd *agentv1.ChangeDiskCommand) error {
	m.calls = append(m.calls, "disk:"+cmd.GetVmUuid()+":"+cmd.GetOp().String())
	return m.err
}

func (m *mock) ChangeFilesystem(_ context.Context, cmd *agentv1.ChangeFilesystemCommand) error {
	m.calls = append(m.calls, "fs:"+cmd.GetVmUuid()+":"+cmd.GetOp().String())
	return m.err
}

func (m *mock) ChangeVolume(_ context.Context, cmd *agentv1.ChangeVolumeCommand) (string, error) {
	m.calls = append(m.calls, "vol:"+cmd.GetPool()+"/"+cmd.GetName()+":"+cmd.GetOp().String())
	if m.err != nil {
		return "", m.err
	}
	if cmd.GetOp() == agentv1.ChangeVolumeCommand_OP_RESIZE {
		return "", nil
	}
	return "/p/" + cmd.GetName(), nil
}

func TestChangeDiskAndFilesystemCommands(t *testing.T) {
	now := time.Now()
	m := &mock{}
	h := commands.New(m, 0)
	ctx := context.Background()

	ev, _ := events.NewChangeDisk(&agentv1.ChangeDiskCommand{VmUuid: "vm-1", Op: agentv1.ChangeDiskCommand_OP_ADD, Pool: "p", Volume: "v", SizeBytes: 5}, now)
	if !commands.IsCommand(ev) {
		t.Fatal("change_disk is not a command")
	}
	out := h.Handle(ctx, ev)
	if out.Result.GetStatus() != agentv1.CommandResult_STATUS_OK || out.ChangedVM != "vm-1" || !out.Resources || m.calls[0] != "disk:vm-1:OP_ADD" {
		t.Fatalf("out = %+v calls = %v", out, m.calls)
	}
	ev, _ = events.NewChangeDisk(&agentv1.ChangeDiskCommand{VmUuid: "vm-1", Op: agentv1.ChangeDiskCommand_OP_EDIT, Target: "vda"}, now)
	if out := h.Handle(ctx, ev); out.Resources || out.ChangedVM != "vm-1" {
		t.Fatalf("edit: %+v", out)
	}
	bad, _ := events.NewChangeDisk(&agentv1.ChangeDiskCommand{VmUuid: "vm-1"}, now)
	if out := h.Handle(ctx, bad); out.Result.GetErrorCode() != agentv1.CommandResult_ERROR_CODE_INVALID_PARAMS {
		t.Fatalf("no op: %+v", out)
	}
	m.err = hypervisor.ErrNotFound
	if out := h.Handle(ctx, ev); out.Result.GetErrorCode() != agentv1.CommandResult_ERROR_CODE_NOT_FOUND || out.ChangedVM != "" {
		t.Fatalf("unknown VM: %+v", out)
	}
	m.err = nil

	fs, _ := events.NewChangeFilesystem(&agentv1.ChangeFilesystemCommand{VmUuid: "vm-1", Op: agentv1.ChangeFilesystemCommand_OP_ADD, Target: "t"}, now)
	if !commands.IsCommand(fs) {
		t.Fatal("change_filesystem is not a command")
	}
	if out := h.Handle(ctx, fs); out.Result.GetStatus() != agentv1.CommandResult_STATUS_OK || out.ChangedVM != "vm-1" {
		t.Fatalf("fs: %+v", out)
	}
	bad, _ = events.NewChangeFilesystem(&agentv1.ChangeFilesystemCommand{Op: agentv1.ChangeFilesystemCommand_OP_ADD}, now)
	if out := h.Handle(ctx, bad); out.Result.GetErrorCode() != agentv1.CommandResult_ERROR_CODE_INVALID_PARAMS {
		t.Fatalf("no vm: %+v", out)
	}
	m.err = hypervisor.ErrInvalidState
	if out := h.Handle(ctx, fs); out.Result.GetErrorCode() != agentv1.CommandResult_ERROR_CODE_INVALID_STATE || out.ChangedVM != "" {
		t.Fatalf("refused: %+v", out)
	}
}

func TestChangeVolumeCommand(t *testing.T) {
	now := time.Now()
	m := &mock{}
	h := commands.New(m, 0)
	ctx := context.Background()

	ev, _ := events.NewChangeVolume(&agentv1.ChangeVolumeCommand{Op: agentv1.ChangeVolumeCommand_OP_CREATE, Pool: "p", Name: "v"}, now)
	if !commands.IsCommand(ev) {
		t.Fatal("change_volume is not a command")
	}
	out := h.Handle(ctx, ev)
	if out.Result.GetStatus() != agentv1.CommandResult_STATUS_OK || out.Result.GetData()["path"] != "/p/v" || out.Volumes != "p" || !out.Resources {
		t.Fatalf("create: %+v", out)
	}
	ev, _ = events.NewChangeVolume(&agentv1.ChangeVolumeCommand{Op: agentv1.ChangeVolumeCommand_OP_RESIZE, Pool: "p", Name: "v"}, now)
	if out := h.Handle(ctx, ev); len(out.Result.GetData()) != 0 || out.Volumes != "p" {
		t.Fatalf("resize: %+v", out)
	}
	ev, _ = events.NewChangeVolume(&agentv1.ChangeVolumeCommand{Op: agentv1.ChangeVolumeCommand_OP_CLONE, Pool: "p", Name: "v", NewName: "c", NewPool: "q"}, now)
	if out := h.Handle(ctx, ev); out.Result.GetData()["path"] != "/p/v" || out.Volumes != "q" {
		t.Fatalf("clone: %+v", out)
	}
	bad, _ := events.NewChangeVolume(&agentv1.ChangeVolumeCommand{Pool: "p", Name: "v"}, now)
	if out := h.Handle(ctx, bad); out.Result.GetErrorCode() != agentv1.CommandResult_ERROR_CODE_INVALID_PARAMS || out.Volumes != "" {
		t.Fatalf("no op: %+v", out)
	}
	m.err = hypervisor.ErrNotFound
	if out := h.Handle(ctx, ev); out.Result.GetErrorCode() != agentv1.CommandResult_ERROR_CODE_NOT_FOUND || out.Volumes != "" || out.Resources {
		t.Fatalf("failure: %+v", out)
	}
}

// classifying is a hypervisor that reads its own errors, as the libvirt one does.
type classifying struct {
	mock
}

func (c *classifying) ClassifyError(err error) error {
	if err.Error() == "disk is full" {
		return hypervisor.Mark(hypervisor.ErrNoSpace, err)
	}
	return err
}

func TestAHypervisorThatClassifiesItsErrorsGivesTheServerACode(t *testing.T) {
	h := commands.New(&classifying{mock{err: errors.New("disk is full")}}, 0)
	ev, _ := events.NewStartVM("vm-1", time.Now())
	res := h.Handle(context.Background(), ev).Result
	if res.GetErrorCode() != agentv1.CommandResult_ERROR_CODE_NO_SPACE || res.GetMessage() != "disk is full" {
		t.Fatalf("result = %v", res)
	}

	// An error it does not know stays a general hypervisor error.
	h = commands.New(&classifying{mock{err: errors.New("odd")}}, 0)
	res = h.Handle(context.Background(), ev).Result
	if res.GetErrorCode() != agentv1.CommandResult_ERROR_CODE_HYPERVISOR_ERROR {
		t.Fatalf("result = %v", res)
	}
}

func TestMarkKeepsTheTextAndSetsTheKind(t *testing.T) {
	base := errors.New("boom")
	m := hypervisor.Mark(hypervisor.ErrBusy, base)
	if !errors.Is(m, hypervisor.ErrBusy) || !errors.Is(m, base) || m.Error() != "boom" {
		t.Fatalf("marked = %v", m)
	}
	if hypervisor.Mark(hypervisor.ErrBusy, nil) != nil {
		t.Fatal("nil was marked")
	}
	if again := hypervisor.Mark(hypervisor.ErrBusy, m); again != m {
		t.Fatal("an error of that kind was wrapped again")
	}
}
