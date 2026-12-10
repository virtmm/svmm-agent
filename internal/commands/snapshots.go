package commands

import (
	"context"

	"github.com/virtmm/svmm-proto/events"
	cloudeventsv1 "github.com/virtmm/svmm-proto/gen/go/io/cloudevents/v1"

	"github.com/virtmm/svmm-agent/internal/hypervisor"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

// The commands that edit a VM's definition and snapshots. The hypervisor offers them through
// the optional interfaces hypervisor.DefinitionManager and hypervisor.SnapshotManager; one
// that does not gives UNSUPPORTED.

func (h *Handler) definitions() (hypervisor.DefinitionManager, *agentv1.CommandResult) {
	m, ok := h.hv.(hypervisor.DefinitionManager)
	if !ok {
		return nil, h.fromError(hypervisor.ErrUnsupported)
	}
	return m, nil
}

func (h *Handler) snapshots() (hypervisor.SnapshotManager, *agentv1.CommandResult) {
	m, ok := h.hv.(hypervisor.SnapshotManager)
	if !ok {
		return nil, h.fromError(hypervisor.ErrUnsupported)
	}
	return m, nil
}

func (h *Handler) setAutostart(ctx context.Context, ev *cloudeventsv1.CloudEvent) (*agentv1.CommandResult, string) {
	cmd, err := events.ParseSetAutostart(ev)
	if err != nil || cmd.GetVmUuid() == "" {
		return failure(agentv1.CommandResult_ERROR_CODE_INVALID_PARAMS, "set_autostart needs a vm_uuid"), ""
	}
	m, res := h.definitions()
	if m == nil {
		return res, ""
	}
	if err := m.SetAutostart(ctx, cmd.GetVmUuid(), cmd.GetAutostart()); err != nil {
		return h.fromError(err), ""
	}
	return success(), cmd.GetVmUuid()
}

// undefineVM answers with the VM to report as gone; a VM that was running stays as a transient
// one, and reportRemoved then reports it as it is.
func (h *Handler) undefineVM(ctx context.Context, ev *cloudeventsv1.CloudEvent) (*agentv1.CommandResult, string) {
	cmd, err := events.ParseUndefineVM(ev)
	if err != nil || cmd.GetVmUuid() == "" {
		return failure(agentv1.CommandResult_ERROR_CODE_INVALID_PARAMS, "undefine_vm needs a vm_uuid"), ""
	}
	m, res := h.definitions()
	if m == nil {
		return res, ""
	}
	if err := m.UndefineVM(ctx, cmd); err != nil {
		return h.fromError(err), ""
	}
	return success(), cmd.GetVmUuid()
}

func (h *Handler) createSnapshot(ctx context.Context, ev *cloudeventsv1.CloudEvent) (*agentv1.CommandResult, string) {
	cmd, err := events.ParseCreateSnapshot(ev)
	if err != nil || cmd.GetVmUuid() == "" {
		return failure(agentv1.CommandResult_ERROR_CODE_INVALID_PARAMS, "create_snapshot needs a vm_uuid"), ""
	}
	m, res := h.snapshots()
	if m == nil {
		return res, ""
	}
	name, err := m.CreateSnapshot(ctx, cmd)
	if err != nil {
		return h.fromError(err), ""
	}
	res = success()
	res.Data = map[string]string{"name": name}
	return res, cmd.GetVmUuid()
}

func (h *Handler) revertSnapshot(ctx context.Context, ev *cloudeventsv1.CloudEvent) (*agentv1.CommandResult, string) {
	cmd, err := events.ParseRevertSnapshot(ev)
	if err != nil || cmd.GetVmUuid() == "" || cmd.GetName() == "" {
		return failure(agentv1.CommandResult_ERROR_CODE_INVALID_PARAMS, "revert_snapshot needs a vm_uuid and a name"), ""
	}
	m, res := h.snapshots()
	if m == nil {
		return res, ""
	}
	if err := m.RevertSnapshot(ctx, cmd); err != nil {
		return h.fromError(err), ""
	}
	return success(), cmd.GetVmUuid()
}

func (h *Handler) deleteSnapshot(ctx context.Context, ev *cloudeventsv1.CloudEvent) (*agentv1.CommandResult, string) {
	cmd, err := events.ParseDeleteSnapshot(ev)
	if err != nil || cmd.GetVmUuid() == "" || cmd.GetName() == "" {
		return failure(agentv1.CommandResult_ERROR_CODE_INVALID_PARAMS, "delete_snapshot needs a vm_uuid and a name"), ""
	}
	m, res := h.snapshots()
	if m == nil {
		return res, ""
	}
	if err := m.DeleteSnapshot(ctx, cmd); err != nil {
		return h.fromError(err), ""
	}
	return success(), cmd.GetVmUuid()
}
