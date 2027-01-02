package libvirt

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/virtmm/svmm-agent/internal/hypervisor"
	"github.com/virtmm/svmm-agent/internal/progress"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
	lv "libvirt.org/go/libvirt"
	"libvirt.org/go/libvirtxml"
)

// definitionDomain is what a Domain offers for the commands that edit its definition. The
// libvirt domain has both methods itself, so realDomain needs no adapter code.
type definitionDomain interface {
	SetAutostart(on bool) error
	UndefineFlags(flags lv.DomainUndefineFlagsValues) error
}

// snapshotDomain is what a Domain offers to create, revert and delete snapshots. A Domain that
// does not implement it cannot do those (the commands fail with ErrUnsupported).
type snapshotDomain interface {
	// CreateSnapshot takes a snapshot from its XML definition.
	CreateSnapshot(xml string, flags lv.DomainSnapshotCreateFlags) error
	// SnapshotXML is the definition of a snapshot; an unknown name is an error libvirt marks
	// ERR_NO_DOMAIN_SNAPSHOT.
	SnapshotXML(name string) (string, error)
	RevertSnapshot(name string, flags lv.DomainSnapshotRevertFlags) error
	DeleteSnapshot(name string, flags lv.DomainSnapshotDeleteFlags) error
}

// SetAutostart sets whether the VM starts with the host.
func (h *Hypervisor) SetAutostart(_ context.Context, uuid string, autostart bool) error {
	return h.withDomain(uuid, func(d Domain) error {
		dd, ok := d.(definitionDomain)
		if !ok {
			return hypervisor.ErrUnsupported
		}
		if det, ok := d.(domainDetails); ok {
			if persistent, err := det.Persistent(); err == nil && !persistent {
				return fmt.Errorf("%w: a transient VM has no saved definition to set autostart on", hypervisor.ErrInvalidState)
			}
		}
		return dd.SetAutostart(autostart)
	})
}

// UndefineVM removes the VM's definition and what the command asks to remove with it.
func (h *Hypervisor) UndefineVM(_ context.Context, cmd *agentv1.UndefineVmCommand) error {
	return h.withDomain(cmd.GetVmUuid(), func(d Domain) error {
		dd, ok := d.(definitionDomain)
		if !ok {
			return hypervisor.ErrUnsupported
		}
		if cmd.GetRequireShutoff() && active(d) {
			return fmt.Errorf("%w: the VM is not shut off", hypervisor.ErrInvalidState)
		}
		var flags lv.DomainUndefineFlagsValues
		if cmd.GetRemoveNvram() {
			flags |= lv.DOMAIN_UNDEFINE_NVRAM
		}
		if cmd.GetRemoveSnapshotMetadata() {
			flags |= lv.DOMAIN_UNDEFINE_SNAPSHOTS_METADATA
		}
		if cmd.GetRemoveManagedSave() {
			flags |= lv.DOMAIN_UNDEFINE_MANAGED_SAVE
		}
		// libvirt refuses, with its own message, a VM that still has snapshots or a managed
		// save the flags do not cover; that is an invalid state and is classified as such.
		return dd.UndefineFlags(flags)
	})
}

// CreateSnapshot takes a snapshot and returns its name.
func (h *Hypervisor) CreateSnapshot(ctx context.Context, cmd *agentv1.CreateSnapshotCommand) (string, error) {
	name := cmd.GetName()
	err := h.withDomain(cmd.GetVmUuid(), func(d Domain) error {
		sd, ok := d.(snapshotDomain)
		if !ok {
			return hypervisor.ErrUnsupported
		}
		running := activeState(domainState(d))
		external := cmd.GetKind() == agentv1.CreateSnapshotCommand_KIND_EXTERNAL
		switch {
		case cmd.GetMemory() && !running:
			return fmt.Errorf("%w: a snapshot with memory needs a running VM", hypervisor.ErrInvalidState)
		case cmd.GetQuiesce() && !running:
			return fmt.Errorf("%w: freezing the guest's file systems needs a running VM", hypervisor.ErrInvalidState)
		case external && cmd.GetMemory():
			return fmt.Errorf("%w: external snapshots with memory are not supported yet", hypervisor.ErrUnsupported)
		case !external && running && !cmd.GetMemory():
			return fmt.Errorf("%w: an internal snapshot of a running VM includes its memory; ask for memory, or shut the VM down first", hypervisor.ErrInvalidState)
		}
		if name == "" {
			name = "snap-" + time.Now().Format("20060102-150405")
		}
		if _, err := sd.SnapshotXML(name); err == nil {
			return fmt.Errorf("%w: the VM already has a snapshot named %q", hypervisor.ErrAlreadyExists, name)
		} else if !noSnapshot(err) {
			return err
		}
		domXML, err := d.ConfigXML()
		if err != nil {
			return err
		}
		def, flags, err := snapshotDefinition(domXML, name, cmd, running)
		if err != nil {
			return err
		}
		body, err := def.Marshal()
		if err != nil {
			return err
		}
		if err := h.vmStorageAnswers(ctx, d, cmd.GetMemory()); err != nil {
			return err
		}
		if cmd.GetQuiesce() {
			flags |= lv.DOMAIN_SNAPSHOT_CREATE_QUIESCE
			progress.Report(ctx, progress.Update{Step: "freezing", Message: "Freezing", Percent: -1})
		}
		progress.Report(ctx, progress.Update{Step: "snapshot", Message: "Taking snapshot", Percent: -1})
		if err := sd.CreateSnapshot(body, flags); err != nil {
			return err
		}
		progress.Report(ctx, progress.Update{Step: "done", Message: "Done", Percent: -1})
		return nil
	})
	return name, err
}

// vmStorageAnswers is snapshotStorageAnswers for the saved definition and for the one of the running
// VM: each can have disks the other has not.
func (h *Hypervisor) vmStorageAnswers(ctx context.Context, d Domain, starts bool) error {
	saved, err := d.ConfigXML()
	if err != nil {
		return err
	}
	if err := h.snapshotStorageAnswers(ctx, saved, starts); err != nil {
		return err
	}
	live, err := d.XML()
	if err != nil || live == saved {
		return err
	}
	return h.snapshotStorageAnswers(ctx, live, starts)
}

// snapshotStorageAnswers asks the storage of the disks a snapshot can cover and of the images below
// them, which qemu-img opens too. A CD-ROM, read-only, shareable or snapshot='no' disk only counts
// when the VM is started or stopped (starts): a snapshot alone does not open it. A snapshot with
// memory stops the VM, which flushes every disk it writes.
func (h *Hypervisor) snapshotStorageAnswers(ctx context.Context, domXML string, starts bool) error {
	c, err := h.connection()
	if err != nil {
		return err
	}
	list, err := disks(domXML)
	if err != nil {
		return err
	}
	if !starts {
		list = slices.DeleteFunc(list, func(dk disk) bool {
			return dk.Device != "" && dk.Device != "disk" || dk.ReadOnly != nil || dk.Shareable != nil || dk.Snapshot == "no"
		})
	}
	if err := h.disksAnswer(ctx, c, list); err != nil {
		return err
	}
	// The definition does not always list the images below a disk: their headers do.
	pools := map[string]map[string]VolumeInfo{}
	for _, dk := range list {
		path, err := h.imagePath(ctx, c, dk.Source, pools)
		if errors.Is(err, errNoAnswer) {
			return err
		}
		if err != nil || path == "" {
			continue // libvirt says what is wrong with it
		}
		if err := h.chainAnswers(path, cmp.Or(dk.Driver.Type, "raw")); err != nil {
			return err
		}
	}
	return nil
}

// revertStorageAnswers is snapshotStorageAnswers for a revert to the snapshot def. libvirt goes back
// to the definition kept in an internal snapshot, which can name other disks than the one of now.
func (h *Hypervisor) revertStorageAnswers(ctx context.Context, d Domain, def libvirtxml.DomainSnapshot, start bool) error {
	kind, _ := snapshotKind(def)
	// An external revert starts the VM only when asked to (see revertExternal).
	starts := start || kind != "external" && (def.State == "running" || def.State == "paused")
	if err := h.vmStorageAnswers(ctx, d, starts); err != nil {
		return err
	}
	if kind == "external" || def.Domain == nil {
		return nil
	}
	kept, err := def.Domain.Marshal()
	if err != nil {
		return err
	}
	return h.snapshotStorageAnswers(ctx, kept, starts)
}

// snapshotDefinition builds the snapshot's definition and the flags that go with it. An internal
// snapshot needs every writable disk to be qcow2; an external one is disk-only and atomic, with
// a new overlay file for each writable disk (libvirt names them after the original and the
// snapshot).
func snapshotDefinition(domXML, name string, cmd *agentv1.CreateSnapshotCommand, running bool) (*libvirtxml.DomainSnapshot, lv.DomainSnapshotCreateFlags, error) {
	var dom libvirtxml.Domain
	if err := dom.Unmarshal(domXML); err != nil {
		return nil, 0, fmt.Errorf("reading the VM's definition: %w", err)
	}
	def := &libvirtxml.DomainSnapshot{Name: name, Description: cmd.GetDescription()}
	var disks []libvirtxml.DomainSnapshotDisk
	external := cmd.GetKind() == agentv1.CreateSnapshotCommand_KIND_EXTERNAL
	for _, disk := range dom.Devices.Disks {
		if disk.Target == nil || !snapshotable(disk) {
			continue
		}
		if !external {
			if format := diskFormat(disk); format != "qcow2" {
				return nil, 0, fmt.Errorf("%w: internal snapshots need qcow2 disks, but disk %s is %s; take an external snapshot instead",
					hypervisor.ErrInvalidState, disk.Target.Dev, format)
			}
			continue
		}
		disks = append(disks, libvirtxml.DomainSnapshotDisk{
			Name: disk.Target.Dev, Snapshot: "external", Driver: &libvirtxml.DomainDiskDriver{Type: "qcow2"},
		})
	}
	if external {
		def.Memory = &libvirtxml.DomainSnapshotMemory{Snapshot: "no"}
		def.Disks = &libvirtxml.DomainSnapshotDisks{Disks: disks}
		return def, lv.DOMAIN_SNAPSHOT_CREATE_DISK_ONLY | lv.DOMAIN_SNAPSHOT_CREATE_ATOMIC, nil
	}
	if running {
		def.Memory = &libvirtxml.DomainSnapshotMemory{Snapshot: "internal"}
	}
	return def, 0, nil
}

// snapshotable is true for a disk a snapshot covers: a writable disk of the VM (not a CD-ROM,
// a read-only or shared disk, or one that opts out with snapshot='no').
func snapshotable(d libvirtxml.DomainDisk) bool {
	if d.Device != "" && d.Device != "disk" {
		return false
	}
	return d.ReadOnly == nil && d.Shareable == nil && d.Snapshot != "no"
}

func diskFormat(d libvirtxml.DomainDisk) string {
	if d.Driver != nil && d.Driver.Type != "" {
		return d.Driver.Type
	}
	return "raw" // libvirt's default when the XML names no format
}

// RevertSnapshot returns the VM to a snapshot.
func (h *Hypervisor) RevertSnapshot(ctx context.Context, cmd *agentv1.RevertSnapshotCommand) error {
	return h.withDomain(cmd.GetVmUuid(), func(d Domain) error {
		sd, ok := d.(snapshotDomain)
		if !ok {
			return hypervisor.ErrUnsupported
		}
		def, err := snapshotOf(sd, cmd.GetName())
		if err != nil {
			return err
		}
		if err := h.revertStorageAnswers(ctx, d, def, cmd.GetStart()); err != nil {
			return err
		}
		if kind, _ := snapshotKind(def); kind == "external" {
			c, err := h.connection()
			if err != nil {
				return err
			}
			return h.revertExternal(ctx, c, d, sd, def, cmd)
		}
		var flags lv.DomainSnapshotRevertFlags
		if cmd.GetStart() {
			flags |= lv.DOMAIN_SNAPSHOT_REVERT_RUNNING
		}
		if cmd.GetForce() {
			flags |= lv.DOMAIN_SNAPSHOT_REVERT_FORCE
		}
		return sd.RevertSnapshot(cmd.GetName(), flags)
	})
}

// DeleteSnapshot removes a snapshot, and its children or only its metadata when asked.
func (h *Hypervisor) DeleteSnapshot(ctx context.Context, cmd *agentv1.DeleteSnapshotCommand) error {
	return h.withDomain(cmd.GetVmUuid(), func(d Domain) error {
		sd, ok := d.(snapshotDomain)
		if !ok {
			return hypervisor.ErrUnsupported
		}
		def, err := snapshotOf(sd, cmd.GetName())
		if err != nil {
			return err
		}
		if !cmd.GetWithChildren() && !cmd.GetChildrenOnly() && !cmd.GetMetadataOnly() && hasChildren(d, cmd.GetName()) {
			return fmt.Errorf("%w: snapshot %q has children; delete them too, or delete only its children", hypervisor.ErrInvalidState, cmd.GetName())
		}
		if !cmd.GetMetadataOnly() {
			if err := h.vmStorageAnswers(ctx, d, false); err != nil {
				return err
			}
		}
		// An external snapshot is merged into the image below it, which libvirt cannot do.
		if kind, _ := snapshotKind(def); kind == "external" && !cmd.GetMetadataOnly() {
			c, err := h.connection()
			if err != nil {
				return err
			}
			return h.deleteExternal(ctx, c, d, sd, def, cmd)
		}
		var flags lv.DomainSnapshotDeleteFlags
		if cmd.GetWithChildren() {
			flags |= lv.DOMAIN_SNAPSHOT_DELETE_CHILDREN
		}
		if cmd.GetChildrenOnly() {
			flags |= lv.DOMAIN_SNAPSHOT_DELETE_CHILDREN_ONLY
		}
		if cmd.GetMetadataOnly() {
			flags |= lv.DOMAIN_SNAPSHOT_DELETE_METADATA_ONLY
		}
		return sd.DeleteSnapshot(cmd.GetName(), flags)
	})
}

// snapshotOf reads the definition of a snapshot; an unknown one is hypervisor.ErrNotFound.
func snapshotOf(sd snapshotDomain, name string) (libvirtxml.DomainSnapshot, error) {
	var def libvirtxml.DomainSnapshot
	body, err := sd.SnapshotXML(name)
	if err != nil {
		if noSnapshot(err) {
			return def, fmt.Errorf("%w: the VM has no snapshot named %q", hypervisor.ErrNotFound, name)
		}
		return def, err
	}
	if err := def.Unmarshal(body); err != nil {
		return def, fmt.Errorf("reading snapshot %q: %w", name, err)
	}
	return def, nil
}

// hasChildren says whether another snapshot of the domain has this one as its parent.
func hasChildren(d Domain, name string) bool {
	det, ok := d.(domainDetails)
	if !ok {
		return false
	}
	snaps, err := det.Snapshots()
	if err != nil {
		return false
	}
	for _, s := range snaps {
		var def libvirtxml.DomainSnapshot
		if def.Unmarshal(s.XML) == nil && def.Parent != nil && def.Parent.Name == name {
			return true
		}
	}
	return false
}

func noSnapshot(err error) bool {
	var lerr lv.Error
	return errors.As(err, &lerr) && lerr.Code == lv.ERR_NO_DOMAIN_SNAPSHOT
}
