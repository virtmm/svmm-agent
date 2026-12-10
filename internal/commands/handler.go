// Package commands executes the commands the server sends and builds their results.
package commands

import (
	"context"
	"errors"
	"github.com/virtmm/svmm-agent/internal/domainxml"
	"io"
	"net"
	"strings"
	"time"

	"github.com/virtmm/svmm-agent/internal/hypervisor"
	"github.com/virtmm/svmm-proto/events"
	cloudeventsv1 "github.com/virtmm/svmm-proto/gen/go/io/cloudevents/v1"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

// DefaultTimeout bounds one command (the agent spec's command_timeout).
const DefaultTimeout = 60 * time.Second

// Outcome is what handling a command produced: the result to send, and what the
// agent should report afterwards.
type Outcome struct {
	// CommandID is the id of the command answered; it goes in the result's correlation id.
	CommandID string
	Result    *agentv1.CommandResult
	// ChangedVM is the UUID of a VM whose state may have changed (report it).
	ChangedVM string
	// Snapshots asks to send the VM's snapshot list too, after the VM itself (ChangedVM).
	Snapshots bool
	// Volumes is a storage pool whose volumes should be reported (after listing or deleting).
	Volumes string
	// RemovedVM is the UUID of a VM that no longer exists (tell the server).
	RemovedVM string
	// Console, when set, is a console tunnel to open once the result is sent.
	Console *Console
	// Resources asks for a fresh report of the networks and storage pools.
	Resources bool
	// Refresh asks for a full report (registration, all VMs, sync marker).
	Refresh bool
}

// Console describes a tunnel the agent must open after accepting open_console.
type Console struct {
	// SessionKey is the secret the server expects as the tunnel's first frame.
	SessionKey string
	// Label says what is relayed, for the log (never the key).
	Label string
	// Open connects to the VM's console. For VNC it dials the local endpoint; for
	// serial it hands over the libvirt stream opened when the command was accepted.
	Open func(context.Context) (io.ReadWriteCloser, error)
}

// Handler runs commands against a hypervisor.
type Handler struct {
	hv      hypervisor.Hypervisor
	timeout time.Duration
}

// New returns a handler. A zero timeout uses DefaultTimeout.
func New(hv hypervisor.Hypervisor, timeout time.Duration) *Handler {
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	return &Handler{hv: hv, timeout: timeout}
}

// IsCommand reports whether the event is a command from the server (any type
// under io.svmm.command., except results, which flow the other way).
func IsCommand(ev *cloudeventsv1.CloudEvent) bool {
	switch ev.GetType() {
	case events.TypePing, events.TypeStartVM, events.TypeStopVM, events.TypeFullRefresh,
		events.TypeRebootVM, events.TypePauseVM, events.TypeResumeVM, events.TypeOpenConsole,
		events.TypeDefineVM, events.TypeCreateVM, events.TypeCreateNetwork, events.TypeNetworkAction, events.TypeDeleteVM,
		events.TypeCreatePool, events.TypePoolAction, events.TypeChangeInterface,
		events.TypeListVolumes, events.TypeDeleteVolume, events.TypeChangeMedia,
		events.TypeChangeDisk, events.TypeChangeFilesystem, events.TypeChangeVolume,
		events.TypeSetAutostart, events.TypeUndefineVM, events.TypeCreateSnapshot,
		events.TypeRevertSnapshot, events.TypeDeleteSnapshot:
		return true
	}
	return false
}

// Handle executes a command event. It always returns an Outcome: failures are
// expressed in the result, never as a Go error, so the server always gets an answer.
func (h *Handler) Handle(ctx context.Context, ev *cloudeventsv1.CloudEvent) Outcome {
	ctx, cancel := context.WithTimeout(ctx, h.timeout)
	defer cancel()

	out := Outcome{CommandID: ev.GetId()}
	switch ev.GetType() {
	case events.TypePing:
		out.Result = h.ping(ev)
	case events.TypeStartVM:
		out.Result, out.ChangedVM = h.start(ctx, ev)
	case events.TypeStopVM:
		out.Result, out.ChangedVM = h.stop(ctx, ev)
	case events.TypeRebootVM:
		out.Result, out.ChangedVM = vmAction(ctx, ev, "reboot_vm", events.ParseRebootVM, h.hv.RebootVM, h.fromError)
	case events.TypePauseVM:
		out.Result, out.ChangedVM = vmAction(ctx, ev, "pause_vm", events.ParsePauseVM, h.hv.PauseVM, h.fromError)
	case events.TypeResumeVM:
		out.Result, out.ChangedVM = vmAction(ctx, ev, "resume_vm", events.ParseResumeVM, h.hv.ResumeVM, h.fromError)
	case events.TypeOpenConsole:
		out.Result, out.Console = h.openConsole(ctx, ev)
	case events.TypeDefineVM:
		out.Result, out.ChangedVM = h.defineVM(ctx, ev)
	case events.TypeCreateVM:
		out.Result, out.ChangedVM = h.createVM(ctx, ev)
	case events.TypeListVolumes:
		out.Result, out.Volumes = h.listVolumes(ev)
	case events.TypeDeleteVolume:
		out.Result, out.Volumes = h.deleteVolume(ctx, ev)
		out.Resources = out.Volumes != ""
	case events.TypeChangeMedia:
		out.Result, out.ChangedVM = h.changeMedia(ctx, ev)
	case events.TypeDeleteVM:
		out.Result, out.RemovedVM = h.deleteVM(ctx, ev)
	case events.TypeCreateNetwork:
		out.Result, out.Resources = h.createNetwork(ctx, ev)
	case events.TypeNetworkAction:
		out.Result, out.Resources = h.networkAction(ctx, ev)
	case events.TypeCreatePool:
		out.Result, out.Resources = h.createPool(ctx, ev)
	case events.TypePoolAction:
		out.Result, out.Resources = h.poolAction(ctx, ev)
	case events.TypeChangeInterface:
		out.Result, out.ChangedVM = h.changeInterface(ctx, ev)
	case events.TypeChangeDisk:
		out.Result, out.ChangedVM, out.Resources = h.changeDisk(ctx, ev)
	case events.TypeChangeFilesystem:
		out.Result, out.ChangedVM = h.changeFilesystem(ctx, ev)
	case events.TypeChangeVolume:
		out.Result, out.Volumes = h.changeVolume(ctx, ev)
		out.Resources = out.Volumes != ""
	case events.TypeSetAutostart:
		out.Result, out.ChangedVM = h.setAutostart(ctx, ev)
	case events.TypeUndefineVM:
		out.Result, out.RemovedVM = h.undefineVM(ctx, ev)
	case events.TypeCreateSnapshot:
		out.Result, out.ChangedVM = h.createSnapshot(ctx, ev)
		out.Snapshots = out.ChangedVM != ""
	case events.TypeRevertSnapshot:
		out.Result, out.ChangedVM = h.revertSnapshot(ctx, ev)
		out.Snapshots = out.ChangedVM != ""
	case events.TypeDeleteSnapshot:
		out.Result, out.ChangedVM = h.deleteSnapshot(ctx, ev)
		out.Snapshots = out.ChangedVM != ""
	case events.TypeFullRefresh:
		out.Result, out.Refresh = h.fullRefresh(ctx, ev)
	default:
		out.Result = failure(agentv1.CommandResult_ERROR_CODE_UNSUPPORTED, "unknown command "+ev.GetType())
	}
	return out
}

func (h *Handler) ping(ev *cloudeventsv1.CloudEvent) *agentv1.CommandResult {
	cmd, err := events.ParsePing(ev)
	if err != nil {
		return failure(agentv1.CommandResult_ERROR_CODE_INVALID_PARAMS, err.Error())
	}
	res := success()
	res.Data = map[string]string{"echo": cmd.GetEcho()}
	return res
}

func (h *Handler) start(ctx context.Context, ev *cloudeventsv1.CloudEvent) (*agentv1.CommandResult, string) {
	cmd, err := events.ParseStartVM(ev)
	if err != nil || cmd.GetVmUuid() == "" {
		return failure(agentv1.CommandResult_ERROR_CODE_INVALID_PARAMS, "start_vm needs a vm_uuid"), ""
	}
	if err := h.hv.StartVM(ctx, cmd.GetVmUuid()); err != nil {
		return h.fromError(err), ""
	}
	return success(), cmd.GetVmUuid()
}

func (h *Handler) stop(ctx context.Context, ev *cloudeventsv1.CloudEvent) (*agentv1.CommandResult, string) {
	cmd, err := events.ParseStopVM(ev)
	if err != nil || cmd.GetVmUuid() == "" {
		return failure(agentv1.CommandResult_ERROR_CODE_INVALID_PARAMS, "stop_vm needs a vm_uuid"), ""
	}
	if err := h.hv.StopVM(ctx, cmd.GetVmUuid(), cmd.GetForce()); err != nil {
		return h.fromError(err), ""
	}
	return success(), cmd.GetVmUuid()
}

// listVolumes accepts a request for the volumes of a pool; the agent sends them after the result.
func (h *Handler) listVolumes(ev *cloudeventsv1.CloudEvent) (*agentv1.CommandResult, string) {
	cmd, err := events.ParseListVolumes(ev)
	if err != nil || cmd.GetPool() == "" {
		return failure(agentv1.CommandResult_ERROR_CODE_INVALID_PARAMS, "list_volumes needs a pool"), ""
	}
	return success(), cmd.GetPool()
}

func (h *Handler) deleteVolume(ctx context.Context, ev *cloudeventsv1.CloudEvent) (*agentv1.CommandResult, string) {
	cmd, err := events.ParseDeleteVolume(ev)
	if err != nil || cmd.GetPool() == "" || cmd.GetName() == "" {
		return failure(agentv1.CommandResult_ERROR_CODE_INVALID_PARAMS, "delete_volume needs a pool and a volume name"), ""
	}
	if err := h.hv.DeleteVolume(ctx, cmd.GetPool(), cmd.GetName()); err != nil {
		return h.fromError(err), ""
	}
	return success(), cmd.GetPool()
}

func (h *Handler) changeMedia(ctx context.Context, ev *cloudeventsv1.CloudEvent) (*agentv1.CommandResult, string) {
	cmd, err := events.ParseChangeMedia(ev)
	if err != nil || cmd.GetVmUuid() == "" || cmd.GetTarget() == "" {
		return failure(agentv1.CommandResult_ERROR_CODE_INVALID_PARAMS, "change_media needs a vm_uuid and a drive"), ""
	}
	if err := h.hv.ChangeMedia(ctx, cmd.GetVmUuid(), cmd.GetTarget(), cmd.GetPath()); err != nil {
		return h.fromError(err), ""
	}
	return success(), cmd.GetVmUuid()
}

// deleteVM removes a VM, and its disks when asked. The result data says which images went and
// which stayed; the VM to forget is returned only when it is gone.
func (h *Handler) deleteVM(ctx context.Context, ev *cloudeventsv1.CloudEvent) (*agentv1.CommandResult, string) {
	cmd, err := events.ParseDeleteVM(ev)
	if err != nil || cmd.GetVmUuid() == "" {
		return failure(agentv1.CommandResult_ERROR_CODE_INVALID_PARAMS, "delete_vm needs a vm_uuid"), ""
	}
	deleted, err := h.hv.DeleteVM(ctx, cmd.GetVmUuid(), cmd.GetRemoveStorage(), cmd.GetRemovePaths())
	res := success()
	if err != nil {
		res = h.fromError(err)
	}
	res.Data = map[string]string{
		"vm_uuid": cmd.GetVmUuid(),
		"removed": strings.Join(deleted.Removed, ","),
		"kept":    strings.Join(deleted.Kept, ","),
	}
	if err != nil && len(deleted.Removed) == 0 {
		return res, ""
	}
	return res, cmd.GetVmUuid()
}

// uuidCommand is the payload of the commands that only name a VM.

type uuidCommand interface{ GetVmUuid() string }

// vmAction runs a command whose only parameter is the VM UUID and returns its
// result and the VM to report.
func vmAction[T uuidCommand](
	ctx context.Context, ev *cloudeventsv1.CloudEvent, name string,
	parse func(*cloudeventsv1.CloudEvent) (T, error),
	do func(context.Context, string) error,
	fail func(error) *agentv1.CommandResult,
) (*agentv1.CommandResult, string) {
	cmd, err := parse(ev)
	if err != nil || cmd.GetVmUuid() == "" {
		return failure(agentv1.CommandResult_ERROR_CODE_INVALID_PARAMS, name+" needs a vm_uuid"), ""
	}
	if err := do(ctx, cmd.GetVmUuid()); err != nil {
		return fail(err), ""
	}
	return success(), cmd.GetVmUuid()
}

// openConsole checks that the VM has a console the agent may relay. The tunnel
// itself is opened by the caller after this result is sent.
func (h *Handler) openConsole(ctx context.Context, ev *cloudeventsv1.CloudEvent) (*agentv1.CommandResult, *Console) {
	cmd, err := events.ParseOpenConsole(ev)
	if err != nil || cmd.GetVmUuid() == "" || cmd.GetSessionKey() == "" {
		return failure(agentv1.CommandResult_ERROR_CODE_INVALID_PARAMS, "open_console needs a vm_uuid and a session_key"), nil
	}
	switch cmd.GetKind() {
	case agentv1.OpenConsoleCommand_KIND_VNC:
		ep, err := h.hv.VNCEndpoint(ctx, cmd.GetVmUuid())
		if err != nil {
			return h.fromError(err), nil
		}
		return success(), &Console{
			SessionKey: cmd.GetSessionKey(),
			Label:      "vnc " + ep.Network + " " + ep.Address,
			Open:       dialEndpoint(ep),
		}
	case agentv1.OpenConsoleCommand_KIND_SERIAL:
		// Opened now so that "ok" means the console really is there and free.
		stream, err := h.hv.SerialConsole(ctx, cmd.GetVmUuid())
		if err != nil {
			return h.fromError(err), nil
		}
		return success(), &Console{
			SessionKey: cmd.GetSessionKey(),
			Label:      "serial",
			Open:       func(context.Context) (io.ReadWriteCloser, error) { return stream, nil },
		}
	}
	return failure(agentv1.CommandResult_ERROR_CODE_UNSUPPORTED, "unknown console kind"), nil
}

func (h *Handler) fullRefresh(ctx context.Context, ev *cloudeventsv1.CloudEvent) (*agentv1.CommandResult, bool) {
	if _, err := events.ParseFullRefresh(ev); err != nil {
		return failure(agentv1.CommandResult_ERROR_CODE_INVALID_PARAMS, err.Error()), false
	}
	// Fail now, in the result, if there is nothing to report.
	if _, err := h.hv.Registration(ctx); err != nil {
		return h.fromError(err), false
	}
	return success(), true
}

func success() *agentv1.CommandResult {
	return &agentv1.CommandResult{Status: agentv1.CommandResult_STATUS_OK}
}

func failure(code agentv1.CommandResult_ErrorCode, msg string) *agentv1.CommandResult {
	return &agentv1.CommandResult{Status: agentv1.CommandResult_STATUS_ERROR, ErrorCode: code, Message: msg}
}

// fromError turns what the hypervisor returned into the result the server reads: an error code
// it can act on, and the text for people. A hypervisor that can read its own errors
// (hypervisor.Classifier) marks them first, so libvirt's "already exists" or "no space left"
// arrive as such and not as a general hypervisor error.
func (h *Handler) fromError(err error) *agentv1.CommandResult {
	if c, ok := h.hv.(hypervisor.Classifier); ok {
		err = c.ClassifyError(err)
	}
	switch {
	case errors.Is(err, domainxml.ErrInvalidSpec):
		return failure(agentv1.CommandResult_ERROR_CODE_INVALID_PARAMS, err.Error())
	case errors.Is(err, hypervisor.ErrNotFound):
		return failure(agentv1.CommandResult_ERROR_CODE_NOT_FOUND, err.Error())
	case errors.Is(err, hypervisor.ErrAlreadyExists):
		return failure(agentv1.CommandResult_ERROR_CODE_ALREADY_EXISTS, err.Error())
	case errors.Is(err, hypervisor.ErrInUse):
		return failure(agentv1.CommandResult_ERROR_CODE_IN_USE, err.Error())
	case errors.Is(err, hypervisor.ErrBusy):
		return failure(agentv1.CommandResult_ERROR_CODE_BUSY, err.Error())
	case errors.Is(err, hypervisor.ErrNoSpace):
		return failure(agentv1.CommandResult_ERROR_CODE_NO_SPACE, err.Error())
	case errors.Is(err, hypervisor.ErrPermissionDenied):
		return failure(agentv1.CommandResult_ERROR_CODE_PERMISSION_DENIED, err.Error())
	case errors.Is(err, hypervisor.ErrNoConsole):
		return failure(agentv1.CommandResult_ERROR_CODE_UNSUPPORTED, err.Error())
	case errors.Is(err, hypervisor.ErrInvalidState):
		return failure(agentv1.CommandResult_ERROR_CODE_INVALID_STATE, err.Error())
	case errors.Is(err, hypervisor.ErrUnsupported):
		return failure(agentv1.CommandResult_ERROR_CODE_UNSUPPORTED, err.Error())
	case errors.Is(err, context.DeadlineExceeded):
		return failure(agentv1.CommandResult_ERROR_CODE_TIMEOUT, "hypervisor did not answer in time")
	case errors.Is(err, context.Canceled):
		return failure(agentv1.CommandResult_ERROR_CODE_CANCELLED, "the command was stopped before it finished")
	default:
		return failure(agentv1.CommandResult_ERROR_CODE_HYPERVISOR_ERROR, err.Error())
	}
}

// consoleDialTimeout bounds reaching a VM's local VNC server.
const consoleDialTimeout = 5 * time.Second

// dialEndpoint connects to a VM's VNC endpoint. The endpoint comes from the VM's
// own XML (see hypervisor.VNCEndpoint), never from the server.
func dialEndpoint(ep hypervisor.Endpoint) func(context.Context) (io.ReadWriteCloser, error) {
	return func(ctx context.Context) (io.ReadWriteCloser, error) {
		d := net.Dialer{Timeout: consoleDialTimeout}
		return d.DialContext(ctx, ep.Network, ep.Address)
	}
}

// defineVM defines a VM from raw XML.
func (h *Handler) defineVM(ctx context.Context, ev *cloudeventsv1.CloudEvent) (*agentv1.CommandResult, string) {
	cmd, err := events.ParseDefineVM(ev)
	if err != nil || cmd.GetXml() == "" {
		return failure(agentv1.CommandResult_ERROR_CODE_INVALID_PARAMS, "define_vm needs the domain xml"), ""
	}
	return h.created(h.hv.DefineVM(ctx, cmd.GetXml(), cmd.GetStart()))
}

// createVM builds a VM from the options and defines it.
func (h *Handler) createVM(ctx context.Context, ev *cloudeventsv1.CloudEvent) (*agentv1.CommandResult, string) {
	cmd, err := events.ParseCreateVM(ev)
	if err != nil || cmd.GetSpec() == nil {
		return failure(agentv1.CommandResult_ERROR_CODE_INVALID_PARAMS, "create_vm needs a spec"), ""
	}
	return h.created(h.hv.CreateVM(ctx, cmd.GetSpec(), cmd.GetStart()))
}

// created builds the result of defining a VM. The new VM's identity is in the
// result data even when starting it failed, so the server can show the VM that
// now exists.
func (h *Handler) created(ref hypervisor.VMRef, err error) (*agentv1.CommandResult, string) {
	res := success()
	if err != nil {
		res = h.fromError(err)
	}
	if ref.UUID != "" {
		res.Data = map[string]string{"vm_uuid": ref.UUID, "name": ref.Name}
	}
	return res, ref.UUID
}

// createNetwork defines a virtual network. The second result says the resources
// changed and should be reported again.
func (h *Handler) createNetwork(ctx context.Context, ev *cloudeventsv1.CloudEvent) (*agentv1.CommandResult, bool) {
	cmd, err := events.ParseCreateNetwork(ev)
	if err != nil || cmd.GetName() == "" {
		return failure(agentv1.CommandResult_ERROR_CODE_INVALID_PARAMS, "create_network needs a name"), false
	}
	if err := h.hv.CreateNetwork(ctx, cmd); err != nil {
		// A network that was defined but did not start exists: report it anyway.
		return h.fromError(err), !errors.Is(err, domainxml.ErrInvalidSpec)
	}
	return success(), true
}

// networkAction acts on an existing virtual network.
func (h *Handler) networkAction(ctx context.Context, ev *cloudeventsv1.CloudEvent) (*agentv1.CommandResult, bool) {
	cmd, err := events.ParseNetworkAction(ev)
	if err != nil || cmd.GetName() == "" || cmd.GetAction() == agentv1.NetworkActionCommand_ACTION_UNSPECIFIED {
		return failure(agentv1.CommandResult_ERROR_CODE_INVALID_PARAMS, "network_action needs a name and an action"), false
	}
	if err := h.hv.NetworkAction(ctx, cmd.GetName(), cmd.GetAction()); err != nil {
		return h.fromError(err), false
	}
	return success(), true
}

// createPool defines a storage pool. A pool that was defined but did not start exists, so the
// resources are reported again unless the request itself was invalid.
func (h *Handler) createPool(ctx context.Context, ev *cloudeventsv1.CloudEvent) (*agentv1.CommandResult, bool) {
	cmd, err := events.ParseCreatePool(ev)
	if err != nil || cmd.GetName() == "" {
		return failure(agentv1.CommandResult_ERROR_CODE_INVALID_PARAMS, "create_pool needs a name"), false
	}
	if err := h.hv.CreatePool(ctx, cmd); err != nil {
		return h.fromError(err), !errors.Is(err, domainxml.ErrInvalidSpec)
	}
	return success(), true
}

// poolAction acts on an existing storage pool.
func (h *Handler) poolAction(ctx context.Context, ev *cloudeventsv1.CloudEvent) (*agentv1.CommandResult, bool) {
	cmd, err := events.ParsePoolAction(ev)
	if err != nil || cmd.GetName() == "" || cmd.GetAction() == agentv1.PoolActionCommand_ACTION_UNSPECIFIED {
		return failure(agentv1.CommandResult_ERROR_CODE_INVALID_PARAMS, "pool_action needs a name and an action"), false
	}
	if err := h.hv.PoolAction(ctx, cmd.GetName(), cmd.GetAction(), cmd.GetDeleteVolumes()); err != nil {
		return h.fromError(err), false
	}
	return success(), true
}

// changeInterface adds, edits, removes or plugs a NIC; the changed VM is reported again.
func (h *Handler) changeInterface(ctx context.Context, ev *cloudeventsv1.CloudEvent) (*agentv1.CommandResult, string) {
	cmd, err := events.ParseChangeInterface(ev)
	if err != nil || cmd.GetVmUuid() == "" || cmd.GetOp() == agentv1.ChangeInterfaceCommand_OP_UNSPECIFIED {
		return failure(agentv1.CommandResult_ERROR_CODE_INVALID_PARAMS, "change_interface needs a vm_uuid and an operation"), ""
	}
	if err := h.hv.ChangeInterface(ctx, cmd); err != nil {
		return h.fromError(err), ""
	}
	return success(), cmd.GetVmUuid()
}

// changeDisk adds, edits or removes a disk; the changed VM is reported again, and so are the
// resources when the change made or deleted an image.
func (h *Handler) changeDisk(ctx context.Context, ev *cloudeventsv1.CloudEvent) (*agentv1.CommandResult, string, bool) {
	cmd, err := events.ParseChangeDisk(ev)
	if err != nil || cmd.GetVmUuid() == "" || cmd.GetOp() == agentv1.ChangeDiskCommand_OP_UNSPECIFIED {
		return failure(agentv1.CommandResult_ERROR_CODE_INVALID_PARAMS, "change_disk needs a vm_uuid and an operation"), "", false
	}
	if err := h.hv.ChangeDisk(ctx, cmd); err != nil {
		return h.fromError(err), "", false
	}
	storage := cmd.GetDeleteImage() || cmd.GetSizeBytes() > 0
	return success(), cmd.GetVmUuid(), storage
}

// changeFilesystem adds or removes a virtiofs share; the changed VM is reported again.
func (h *Handler) changeFilesystem(ctx context.Context, ev *cloudeventsv1.CloudEvent) (*agentv1.CommandResult, string) {
	cmd, err := events.ParseChangeFilesystem(ev)
	if err != nil || cmd.GetVmUuid() == "" || cmd.GetOp() == agentv1.ChangeFilesystemCommand_OP_UNSPECIFIED {
		return failure(agentv1.CommandResult_ERROR_CODE_INVALID_PARAMS, "change_filesystem needs a vm_uuid and an operation"), ""
	}
	if err := h.hv.ChangeFilesystem(ctx, cmd); err != nil {
		return h.fromError(err), ""
	}
	return success(), cmd.GetVmUuid()
}

// changeVolume creates, grows or copies a volume. The result data holds the path of a new
// volume ({"path": ...}); the volumes of the pool that changed are sent after the result.
func (h *Handler) changeVolume(ctx context.Context, ev *cloudeventsv1.CloudEvent) (*agentv1.CommandResult, string) {
	cmd, err := events.ParseChangeVolume(ev)
	if err != nil || cmd.GetPool() == "" || cmd.GetName() == "" || cmd.GetOp() == agentv1.ChangeVolumeCommand_OP_UNSPECIFIED {
		return failure(agentv1.CommandResult_ERROR_CODE_INVALID_PARAMS, "change_volume needs a pool, a volume name and an operation"), ""
	}
	path, err := h.hv.ChangeVolume(ctx, cmd)
	if err != nil {
		return h.fromError(err), ""
	}
	res := success()
	if path != "" {
		res.Data = map[string]string{"path": path}
	}
	pool := cmd.GetPool()
	if cmd.GetOp() == agentv1.ChangeVolumeCommand_OP_CLONE && cmd.GetNewPool() != "" {
		pool = cmd.GetNewPool()
	}
	return res, pool
}
