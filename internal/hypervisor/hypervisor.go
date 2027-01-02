// Package hypervisor is the agent's view of the machine it runs on. The command
// handler and the reporting code depend only on this interface, so libvirt can be
// mocked in tests and replaced by an in-memory fake for development.
package hypervisor

import (
	"context"
	"errors"
	"io"

	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

var (
	// ErrNotFound means the VM does not exist.
	ErrNotFound = errors.New("not found")
	// ErrUnsupported means this agent has no hypervisor access for the operation.
	ErrUnsupported = errors.New("operation not supported")
	// ErrInvalidState means the VM's current state does not allow the operation,
	// for example rebooting a VM that is shut off.
	ErrInvalidState = errors.New("operation not allowed in the vm's current state")
	// ErrAlreadyExists means something with that name exists already.
	ErrAlreadyExists = errors.New("already exists")
	// ErrInUse means something else uses the target: a volume that is a VM's disk, a pool a VM
	// has a disk in.
	ErrInUse = errors.New("in use")
	// ErrBusy means another operation, or the guest, holds the target right now.
	ErrBusy = errors.New("busy")
	// ErrNoSpace means the host ran out of room.
	ErrNoSpace = errors.New("no space left")
	// ErrPermissionDenied means the host refused the agent's user.
	ErrPermissionDenied = errors.New("permission denied")
	// ErrNoConsole means the VM has no console the agent may relay: none
	// configured, or it is reachable from the network, or this connection does not
	// support consoles.
	ErrNoConsole = errors.New("no usable console")
)

// Endpoint is where a local service listens, to be dialled with net.Dial.
type Endpoint struct {
	// Network is "unix" or "tcp".
	Network string
	// Address is a socket path, or host:port on the loopback interface.
	Address string
}

// Hypervisor reads and controls the VMs of one libvirt connection.
//
// StartVM, StopVM, PauseVM and ResumeVM must be idempotent: starting a running
// VM, stopping a stopped one, pausing a paused one or resuming a running one
// returns nil, because a command may be re-sent after a failover.
type Hypervisor interface {
	// Registration describes the connection and the physical machine. The agent
	// fills in its own version.
	Registration(ctx context.Context) (*agentv1.Registration, error)
	// ListVMs returns every VM of the connection, with its raw XML.
	ListVMs(ctx context.Context) ([]*agentv1.Vm, error)
	// GetVM returns one VM, or ErrNotFound.
	GetVM(ctx context.Context, uuid string) (*agentv1.Vm, error)
	StartVM(ctx context.Context, uuid string) error
	// StopVM shuts the VM down, or destroys it when force is set.
	StopVM(ctx context.Context, uuid string, force bool) error
	// RebootVM asks a running VM to reboot. ErrInvalidState when it is not running.
	RebootVM(ctx context.Context, uuid string) error
	// PauseVM suspends a running VM in memory. ErrInvalidState when it is not
	// running or paused.
	PauseVM(ctx context.Context, uuid string) error
	// ResumeVM resumes a paused VM. ErrInvalidState when it is shut off.
	ResumeVM(ctx context.Context, uuid string) error
	// VNCEndpoint returns where the running VM's VNC server listens. Only a unix
	// socket or the loopback interface qualifies; anything reachable from the
	// network is refused with ErrNoConsole, as are session connections. A VM that
	// is not running gives ErrInvalidState.
	VNCEndpoint(ctx context.Context, uuid string) (Endpoint, error)
	// SerialConsole opens the running VM's serial console (its first pty console)
	// as a byte stream. Closing it releases the console. A VM without one gives
	// ErrNoConsole, a VM that is not running ErrInvalidState.
	SerialConsole(ctx context.Context, uuid string) (io.ReadWriteCloser, error)
	// Usage samples the VMs that are running: one sample each, with cumulative vCPU
	// time and memory. VMs that are not running have none.
	Usage(ctx context.Context) ([]*agentv1.VmUsage_Sample, error)
	// HostUsage reads what the whole host uses, also outside this connection: cumulative CPU
	// time and memory.
	HostUsage(ctx context.Context) (*agentv1.HostUsage, error)
	// Resources lists the virtual networks and storage pools of the connection.
	Resources(ctx context.Context) (*agentv1.HostResources, error)
	// Addresses finds the IP addresses of the running VMs (guest agent, DHCP lease, ARP).
	Addresses(ctx context.Context) (*agentv1.VmAddresses, error)
	// CreateNetwork defines a virtual network (see package domainxml) and starts it
	// when asked. Invalid requests fail with an error wrapping domainxml.ErrInvalidSpec.
	CreateNetwork(ctx context.Context, cmd *agentv1.CreateNetworkCommand) error
	// NetworkAction starts, stops or deletes a virtual network, or sets its autostart.
	// ErrNotFound for an unknown network; ErrInvalidState for deleting an active one.
	NetworkAction(ctx context.Context, name string, action agentv1.NetworkActionCommand_Action) error
	// CreatePool defines a storage pool (dir or netfs) and starts it when asked. Invalid
	// requests fail with an error wrapping domainxml.ErrInvalidSpec.
	CreatePool(ctx context.Context, cmd *agentv1.CreatePoolCommand) error
	// PoolAction starts, stops, refreshes or deletes a storage pool, or sets its autostart.
	// ErrNotFound for an unknown pool; ErrInvalidState for deleting a pool a VM uses.
	PoolAction(ctx context.Context, name string, action agentv1.PoolActionCommand_Action, deleteVolumes bool) error
	// ChangeInterface adds, edits, removes or plugs/unplugs a NIC of a VM, live and in the
	// saved definition. ErrNotFound for an unknown VM or NIC.
	ChangeInterface(ctx context.Context, cmd *agentv1.ChangeInterfaceCommand) error
	// Volumes lists the volumes of a storage pool (at most a limit; the report says when
	// there were more). ErrNotFound for an unknown pool.
	Volumes(ctx context.Context, pool string) (*agentv1.PoolVolumes, error)
	// DeleteVolume deletes a volume no VM of the host uses. ErrNotFound for an unknown pool
	// or volume, ErrInUse for one that a VM or another image of the pool needs.
	DeleteVolume(ctx context.Context, pool, name string) error
	// ChangeMedia inserts the image at path in a VM's CD-ROM drive, or ejects it when path is
	// empty, in the running VM and the saved definition. ErrNotFound for an unknown VM or drive.
	ChangeMedia(ctx context.Context, uuid, target, path string) error
	// ChangeDisk adds, edits or removes a disk of a VM; ChangeFilesystem adds or removes a virtiofs
	// share. ChangeVolume creates, grows or copies a volume of a storage pool and returns the path
	// of the new volume for create and clone.
	ChangeDisk(ctx context.Context, cmd *agentv1.ChangeDiskCommand) error
	ChangeFilesystem(ctx context.Context, cmd *agentv1.ChangeFilesystemCommand) error
	ChangeVolume(ctx context.Context, cmd *agentv1.ChangeVolumeCommand) (string, error)
	// DeleteVM destroys the VM when it runs and removes its definition (NVRAM, snapshot
	// metadata and managed save included). With removeStorage it also deletes the file
	// disks the VM owns, never a CD-ROM, a read-only or shareable image, or one another VM
	// uses. With paths it deletes exactly those, each of which must be a file disk of the VM
	// (a CD-ROM or read-only one too, when picked) that no other VM uses; paths wins over
	// removeStorage. ErrNotFound for an unknown VM.
	DeleteVM(ctx context.Context, uuid string, removeStorage bool, paths []string, snapshotFiles bool) (Deleted, error)
	// CloneVM makes a full copy of a shut-off VM of this host (see CloneVmCommand). It copies the
	// file disks and the UEFI variable store, defines the copy and leaves it shut off. After a
	// failure nothing is left behind. ErrNotFound for an unknown source, ErrInvalidState for one
	// that is not shut off, ErrAlreadyExists for a taken name or UUID, domainxml.ErrInvalidSpec for
	// a VM that cannot be copied (shared, block or network disk, host device).
	CloneVM(ctx context.Context, cmd *agentv1.CloneVmCommand) (Cloned, error)
	// DefineVM defines a persistent VM from raw domain XML, which is passed to
	// libvirt untouched, and starts it when start is set. When the VM was defined
	// but could not be started the VMRef is still returned, with the error.
	DefineVM(ctx context.Context, xml string, start bool) (VMRef, error)
	// CreateVM builds a VM from spec (see package domainxml), creating its disk
	// volume when asked, then defines and optionally starts it. Invalid specs fail
	// with an error wrapping domainxml.ErrInvalidSpec. After a partial failure the
	// VMRef is returned with the error; a volume made for a VM that was not
	// defined is removed again.
	CreateVM(ctx context.Context, spec *agentv1.VmSpec, start bool) (VMRef, error)
}

// Deleted says what happened to the disks of a deleted VM.
type Deleted struct {
	// Removed are the images that were deleted.
	Removed []string
	// Kept are the disks that were left, with the reason, when removal was asked for.
	Kept []string
}

// Cloned says what a clone made.
type Cloned struct {
	VMRef
	// Volumes are the paths of the new disk images.
	Volumes []string
	// Notes say what was changed or left out compared with the source, one sentence each.
	Notes []string
}

// VMRef names a VM that was just defined.

type VMRef struct {
	UUID string
	Name string
}

// Unsupported is the hypervisor of an agent with no libvirt access yet: every
// operation fails with ErrUnsupported.
type Unsupported struct{}

var _ Hypervisor = Unsupported{}

func (Unsupported) Registration(context.Context) (*agentv1.Registration, error) {
	return nil, ErrUnsupported
}
func (Unsupported) ListVMs(context.Context) ([]*agentv1.Vm, error)     { return nil, ErrUnsupported }
func (Unsupported) GetVM(context.Context, string) (*agentv1.Vm, error) { return nil, ErrUnsupported }
func (Unsupported) StartVM(context.Context, string) error              { return ErrUnsupported }
func (Unsupported) StopVM(context.Context, string, bool) error         { return ErrUnsupported }
func (Unsupported) RebootVM(context.Context, string) error             { return ErrUnsupported }
func (Unsupported) PauseVM(context.Context, string) error              { return ErrUnsupported }
func (Unsupported) ResumeVM(context.Context, string) error             { return ErrUnsupported }
func (Unsupported) VNCEndpoint(context.Context, string) (Endpoint, error) {
	return Endpoint{}, ErrUnsupported
}
func (Unsupported) Usage(context.Context) ([]*agentv1.VmUsage_Sample, error) {
	return nil, ErrUnsupported
}
func (Unsupported) HostUsage(context.Context) (*agentv1.HostUsage, error) {
	return nil, ErrUnsupported
}
func (Unsupported) Resources(context.Context) (*agentv1.HostResources, error) {
	return nil, ErrUnsupported
}
func (Unsupported) Addresses(context.Context) (*agentv1.VmAddresses, error) {
	return nil, ErrUnsupported
}
func (Unsupported) Volumes(context.Context, string) (*agentv1.PoolVolumes, error) {
	return nil, ErrUnsupported
}
func (Unsupported) DeleteVolume(context.Context, string, string) error { return ErrUnsupported }
func (Unsupported) ChangeMedia(context.Context, string, string, string) error {
	return ErrUnsupported
}
func (Unsupported) DeleteVM(context.Context, string, bool, []string, bool) (Deleted, error) {
	return Deleted{}, ErrUnsupported
}
func (Unsupported) CloneVM(context.Context, *agentv1.CloneVmCommand) (Cloned, error) {
	return Cloned{}, ErrUnsupported
}
func (Unsupported) DefineVM(context.Context, string, bool) (VMRef, error) {
	return VMRef{}, ErrUnsupported
}
func (Unsupported) CreateVM(context.Context, *agentv1.VmSpec, bool) (VMRef, error) {
	return VMRef{}, ErrUnsupported
}
func (Unsupported) SerialConsole(context.Context, string) (io.ReadWriteCloser, error) {
	return nil, ErrUnsupported
}

func (Unsupported) CreateNetwork(context.Context, *agentv1.CreateNetworkCommand) error {
	return ErrUnsupported
}
func (Unsupported) NetworkAction(context.Context, string, agentv1.NetworkActionCommand_Action) error {
	return ErrUnsupported
}

func (Unsupported) CreatePool(context.Context, *agentv1.CreatePoolCommand) error {
	return ErrUnsupported
}
func (Unsupported) PoolAction(context.Context, string, agentv1.PoolActionCommand_Action, bool) error {
	return ErrUnsupported
}
func (Unsupported) ChangeInterface(context.Context, *agentv1.ChangeInterfaceCommand) error {
	return ErrUnsupported
}
func (Unsupported) ChangeDisk(context.Context, *agentv1.ChangeDiskCommand) error {
	return ErrUnsupported
}
func (Unsupported) ChangeFilesystem(context.Context, *agentv1.ChangeFilesystemCommand) error {
	return ErrUnsupported
}
func (Unsupported) ChangeVolume(context.Context, *agentv1.ChangeVolumeCommand) (string, error) {
	return "", ErrUnsupported
}

// ChangeNotifier is implemented by a hypervisor that can say when its VMs changed, so the agent
// need not look for changes made outside SVMM on a short timer.
type ChangeNotifier interface {
	// Changes returns a channel that receives when a VM may have changed (the sends coalesce:
	// one pending value means "look again"). It ends with ctx. ErrUnsupported when the
	// connection has no events.
	Changes(ctx context.Context) (<-chan struct{}, error)
}

// Classifier is implemented by a hypervisor whose own errors (libvirt's) say more than the
// sentinels above. ClassifyError returns err marked with the sentinel that fits, keeping the
// original text; an error it does not know comes back unchanged.
type Classifier interface {
	ClassifyError(err error) error
}

// Mark returns err so that errors.Is(result, kind) is true while Error() stays err's text.
// A nil err or an err that already is kind is returned as it is.
func Mark(kind, err error) error {
	if err == nil || errors.Is(err, kind) {
		return err
	}
	return &marked{kind: kind, err: err}
}

type marked struct{ kind, err error }

func (m *marked) Error() string        { return m.err.Error() }
func (m *marked) Unwrap() error        { return m.err }
func (m *marked) Is(target error) bool { return target == m.kind }

// SnapshotLister is implemented by a hypervisor that can list the snapshots of a VM. The agent
// asks for them for the VMs whose snapshot count says there are some.
type SnapshotLister interface {
	// VMSnapshots lists every snapshot of the VM. ErrNotFound for an unknown VM.
	VMSnapshots(ctx context.Context, uuid string) (*agentv1.VmSnapshots, error)
}

// DefinitionManager is implemented by a hypervisor that can change what a VM's saved definition
// says about the host (autostart) or remove the definition without touching the disks. The
// command handler finds it by type assertion, so other hypervisors need not implement it.
type DefinitionManager interface {
	// SetAutostart sets whether the VM starts with the host. ErrNotFound for an unknown VM,
	// ErrInvalidState for a transient one (it has no saved definition to carry the setting).
	SetAutostart(ctx context.Context, uuid string, autostart bool) error
	// UndefineVM removes the VM's definition and, per the command, its NVRAM, snapshot
	// metadata and managed save image; the disks stay. With require_shutoff a VM that is not
	// shut off gives ErrInvalidState, and so does a VM whose snapshots stand in the way.
	UndefineVM(ctx context.Context, cmd *agentv1.UndefineVmCommand) error
}

// SettingsChanged says what a settings change did.
type SettingsChanged struct {
	VMRef
	// Changed names what was changed ("name", "memory", "vcpus", "firmware", "secure_boot",
	// "boot_order"); empty when the VM already had every value asked for.
	Changed []string
	// Notes say what the operator should know, one sentence each.
	Notes []string
}

// SettingsManager is implemented by a hypervisor that can change the settings of a VM's saved
// definition (found by type assertion). ChangeVMSettings changes nothing when it fails.
// ErrNotFound for an unknown VM, domainxml.ErrInvalidSpec for a malformed value,
// ErrInvalidState for a request the VM's state or definition does not allow, ErrAlreadyExists
// for a taken name.
type SettingsManager interface {
	ChangeVMSettings(ctx context.Context, cmd *agentv1.ChangeVmSettingsCommand) (SettingsChanged, error)
}

// SnapshotManager is implemented by a hypervisor that can create, revert and delete the
// snapshots of a VM (found by type assertion).
type SnapshotManager interface {
	// CreateSnapshot takes a snapshot and returns its name (the one asked for, or the one the
	// agent chose). ErrAlreadyExists for a taken name; ErrInvalidState when the VM's state or
	// disks do not allow what was asked (memory of a VM that is not running, a quiesce the guest
	// agent cannot do, an internal snapshot of a disk that is not qcow2).
	CreateSnapshot(ctx context.Context, cmd *agentv1.CreateSnapshotCommand) (string, error)
	// RevertSnapshot returns the VM to a snapshot. ErrNotFound for an unknown VM or snapshot,
	// ErrUnsupported for an external snapshot.
	RevertSnapshot(ctx context.Context, cmd *agentv1.RevertSnapshotCommand) error
	// DeleteSnapshot removes a snapshot (and, per the command, its children or only its
	// metadata). ErrNotFound for an unknown VM or snapshot, ErrInvalidState for a snapshot with
	// children when the command does not say what to do with them, ErrUnsupported for an
	// external snapshot (its overlay would need a merge) unless only the metadata goes.
	DeleteSnapshot(ctx context.Context, cmd *agentv1.DeleteSnapshotCommand) error
}
