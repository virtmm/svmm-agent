package fake

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/virtmm/svmm-agent/internal/hypervisor"
	"github.com/virtmm/svmm-agent/internal/progress"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
	"libvirt.org/go/libvirtxml"
)

var (
	_ hypervisor.DefinitionManager = (*Hypervisor)(nil)
	_ hypervisor.SnapshotManager   = (*Hypervisor)(nil)
)

// forget removes a VM and its snapshots. The caller holds the lock.
func (h *Hypervisor) forget(uuid string) {
	delete(h.vms, uuid)
	delete(h.snaps, uuid)
	h.order = slices.DeleteFunc(h.order, func(u string) bool { return u == uuid })
}

func running(vm *agentv1.Vm) bool {
	return vm.GetState() == agentv1.Vm_STATE_RUNNING || vm.GetState() == agentv1.Vm_STATE_PAUSED
}

// SetAutostart sets the flag; a transient VM has no saved definition to keep it in.
func (h *Hypervisor) SetAutostart(_ context.Context, uuid string, autostart bool) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	vm, ok := h.vms[uuid]
	if !ok {
		return hypervisor.ErrNotFound
	}
	if vm.Persistent != nil && !vm.GetPersistent() {
		return fmt.Errorf("%w: a transient VM has no saved definition to set autostart on", hypervisor.ErrInvalidState)
	}
	vm.Autostart = &autostart
	vm.ObservedAt = timestamppb.Now()
	return nil
}

// UndefineVM forgets a VM that is shut off. A running one stays as a transient VM, like on
// libvirt, and goes when it stops.
func (h *Hypervisor) UndefineVM(_ context.Context, cmd *agentv1.UndefineVmCommand) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	vm, ok := h.vms[cmd.GetVmUuid()]
	if !ok {
		return hypervisor.ErrNotFound
	}
	if cmd.GetRequireShutoff() && vm.GetState() != agentv1.Vm_STATE_SHUTOFF {
		return fmt.Errorf("%w: the VM is not shut off", hypervisor.ErrInvalidState)
	}
	if n := len(h.snaps[vm.GetUuid()]); n > 0 && !cmd.GetRemoveSnapshotMetadata() {
		return fmt.Errorf("%w: cannot undefine a VM with %d snapshots unless their metadata is removed too", hypervisor.ErrInvalidState, n)
	}
	if vm.GetState() != agentv1.Vm_STATE_SHUTOFF {
		persistent := false
		vm.Persistent, vm.Autostart = &persistent, nil
		vm.ObservedAt = timestamppb.Now()
		h.setSnapshots(vm, nil)
		return nil
	}
	h.forget(vm.GetUuid())
	return nil
}

// hasRawDisk says whether a writable disk of the VM is not qcow2, which an internal snapshot
// cannot cover.
func hasRawDisk(vm *agentv1.Vm) (string, bool) {
	var d libvirtxml.Domain
	if d.Unmarshal(vm.GetXml()) != nil || d.Devices == nil {
		return "", false
	}
	for _, disk := range d.Devices.Disks {
		if (disk.Device != "" && disk.Device != "disk") || disk.ReadOnly != nil || disk.Target == nil {
			continue
		}
		if disk.Driver == nil || disk.Driver.Type != "qcow2" {
			return disk.Target.Dev, true
		}
	}
	return "", false
}

// CreateSnapshot adds a snapshot as the child of the current one.
func (h *Hypervisor) CreateSnapshot(ctx context.Context, cmd *agentv1.CreateSnapshotCommand) (string, error) {
	name, err := h.takeSnapshot(ctx, cmd)
	if err == nil {
		progress.Report(ctx, progress.Update{Step: "done", Message: "Done", Percent: -1})
	}
	return name, err
}

func (h *Hypervisor) takeSnapshot(ctx context.Context, cmd *agentv1.CreateSnapshotCommand) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	vm, ok := h.vms[cmd.GetVmUuid()]
	if !ok {
		return "", hypervisor.ErrNotFound
	}
	up := running(vm)
	external := cmd.GetKind() == agentv1.CreateSnapshotCommand_KIND_EXTERNAL
	switch {
	case cmd.GetMemory() && !up:
		return "", fmt.Errorf("%w: a snapshot with memory needs a running VM", hypervisor.ErrInvalidState)
	case cmd.GetQuiesce() && !up:
		return "", fmt.Errorf("%w: freezing the guest's file systems needs a running VM", hypervisor.ErrInvalidState)
	case external && cmd.GetMemory():
		return "", fmt.Errorf("%w: external snapshots with memory are not supported yet", hypervisor.ErrUnsupported)
	case !external && up && !cmd.GetMemory():
		return "", fmt.Errorf("%w: an internal snapshot of a running VM includes its memory; ask for memory, or shut the VM down first", hypervisor.ErrInvalidState)
	}
	if dev, raw := hasRawDisk(vm); raw && !external {
		return "", fmt.Errorf("%w: internal snapshots need qcow2 disks, but disk %s is raw; take an external snapshot instead", hypervisor.ErrInvalidState, dev)
	}
	name := cmd.GetName()
	if name == "" {
		name = "snap-" + time.Now().Format("20060102-150405")
	}
	list := h.snaps[vm.GetUuid()]
	if slices.ContainsFunc(list, func(s *agentv1.VmSnapshots_Snapshot) bool { return s.GetName() == name }) {
		return "", fmt.Errorf("%w: the VM already has a snapshot named %q", hypervisor.ErrAlreadyExists, name)
	}
	if cmd.GetQuiesce() {
		progress.Report(ctx, progress.Update{Step: "freezing", Message: "Freezing", Percent: -1})
	}
	progress.Report(ctx, progress.Update{Step: "snapshot", Message: "Taking snapshot", Percent: -1})

	snap := &agentv1.VmSnapshots_Snapshot{
		Name: name, Description: cmd.GetDescription(), CreatedAt: timestamppb.Now(), Current: true,
		Kind: "internal", Memory: cmd.GetMemory(), State: "shutoff",
	}
	if external {
		snap.Kind = "external"
	}
	switch {
	case cmd.GetMemory():
		snap.State = "running"
	case up:
		snap.State = "disk-snapshot"
	}
	for _, s := range list {
		if s.GetCurrent() {
			snap.Parent = s.GetName()
		}
		s.Current = false
	}
	h.setSnapshots(vm, append(list, snap))
	return name, nil
}

// setSnapshots stores the list and keeps the VM's snapshot_count equal to it.
func (h *Hypervisor) setSnapshots(vm *agentv1.Vm, list []*agentv1.VmSnapshots_Snapshot) {
	if len(list) == 0 {
		delete(h.snaps, vm.GetUuid())
	} else {
		h.snaps[vm.GetUuid()] = list
	}
	vm.SnapshotCount = uint32(len(list))
	vm.ObservedAt = timestamppb.Now()
}

func find(list []*agentv1.VmSnapshots_Snapshot, name string) *agentv1.VmSnapshots_Snapshot {
	for _, s := range list {
		if s.GetName() == name {
			return s
		}
	}
	return nil
}

// RevertSnapshot makes a snapshot the current one and sets the VM's state to what it holds.
func (h *Hypervisor) RevertSnapshot(_ context.Context, cmd *agentv1.RevertSnapshotCommand) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	vm, ok := h.vms[cmd.GetVmUuid()]
	if !ok {
		return hypervisor.ErrNotFound
	}
	snap := find(h.snaps[vm.GetUuid()], cmd.GetName())
	if snap == nil {
		return fmt.Errorf("%w: the VM has no snapshot named %q", hypervisor.ErrNotFound, cmd.GetName())
	}
	if snap.GetKind() == "external" {
		return fmt.Errorf("%w: revert of external snapshots is not supported yet", hypervisor.ErrUnsupported)
	}
	for _, s := range h.snaps[vm.GetUuid()] {
		s.Current = s == snap
	}
	switch {
	case cmd.GetStart() || snap.GetMemory():
		vm.State = agentv1.Vm_STATE_RUNNING
	default:
		vm.State = agentv1.Vm_STATE_SHUTOFF
	}
	vm.ObservedAt = timestamppb.Now()
	return nil
}

// DeleteSnapshot removes a snapshot, its children or only its metadata, by the rules of libvirt.
func (h *Hypervisor) DeleteSnapshot(_ context.Context, cmd *agentv1.DeleteSnapshotCommand) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	vm, ok := h.vms[cmd.GetVmUuid()]
	if !ok {
		return hypervisor.ErrNotFound
	}
	list := h.snaps[vm.GetUuid()]
	snap := find(list, cmd.GetName())
	if snap == nil {
		return fmt.Errorf("%w: the VM has no snapshot named %q", hypervisor.ErrNotFound, cmd.GetName())
	}
	if snap.GetKind() == "external" && !cmd.GetMetadataOnly() {
		return fmt.Errorf("%w: deleting an external snapshot needs a merge that is not supported yet", hypervisor.ErrUnsupported)
	}
	children := func(parent string) (out []*agentv1.VmSnapshots_Snapshot) {
		for _, s := range list {
			if s.GetParent() == parent {
				out = append(out, s)
			}
		}
		return out
	}
	if len(children(snap.GetName())) > 0 && !cmd.GetWithChildren() && !cmd.GetChildrenOnly() && !cmd.GetMetadataOnly() {
		return fmt.Errorf("%w: snapshot %q has children; delete them too, or delete only its children", hypervisor.ErrInvalidState, snap.GetName())
	}

	drop := map[*agentv1.VmSnapshots_Snapshot]bool{}
	var descendants func(string)
	descendants = func(parent string) {
		for _, c := range children(parent) {
			drop[c] = true
			descendants(c.GetName())
		}
	}
	if cmd.GetWithChildren() || cmd.GetChildrenOnly() {
		descendants(snap.GetName())
	}
	if !cmd.GetChildrenOnly() {
		drop[snap] = true
		for _, c := range children(snap.GetName()) {
			if !drop[c] {
				c.Parent = snap.GetParent() // metadata only: the children move up
			}
		}
	}
	var kept []*agentv1.VmSnapshots_Snapshot
	for _, s := range list {
		if !drop[s] {
			kept = append(kept, s)
		}
	}
	// The snapshot the VM is based on is gone: its nearest ancestor that is left takes over,
	// as in libvirt.
	for cur := find(list, currentName(list)); cur != nil && drop[cur]; {
		cur = find(list, cur.GetParent())
		if cur != nil && !drop[cur] {
			cur.Current = true
		}
	}
	h.setSnapshots(vm, kept)
	return nil
}

func currentName(list []*agentv1.VmSnapshots_Snapshot) string {
	for _, s := range list {
		if s.GetCurrent() {
			return s.GetName()
		}
	}
	return ""
}
