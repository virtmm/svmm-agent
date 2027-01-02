// Package fake is an in-memory hypervisor for development and tests. It pretends
// to be a machine with a few VMs, so the SVMM server, the UI and the command loop
// can be exercised without libvirt. It implements hypervisor.Hypervisor, so the
// agent runs exactly the code it will run against libvirt.
package fake

import (
	"cmp"
	"context"
	"fmt"
	"hash/fnv"
	"io"
	"math"
	"net"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/virtmm/svmm-agent/internal/domainxml"
	"github.com/virtmm/svmm-agent/internal/hypervisor"
	"github.com/virtmm/svmm-agent/internal/imagecheck"
	"github.com/virtmm/svmm-agent/internal/imagefetch"
	"github.com/virtmm/svmm-agent/internal/profile"
	"github.com/virtmm/svmm-agent/internal/progress"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
	"libvirt.org/go/libvirtxml"
)

// Config describes the fake machine.
type Config struct {
	AgentID  string
	HostUUID string
	Hostname string
	Session  bool   // report a qemu:///session connection
	User     string // session user
	VMs      int    // number of VMs
	VNCAddr  string // host:port the fake VMs' consoles relay to; empty = no console
	// CopyTime is how long a pretend volume copy takes; zero is instant. It makes the progress
	// of a clone visible when trying the server and the UI.
	CopyTime time.Duration
	// Profile, when set, is the machine to pretend to be: its CPU, capabilities, NICs, networks,
	// pools, devices and topology (see internal/profile). The UUID, host name, agent id and the
	// MAC addresses are the fake's own, so many fakes can share one profile.
	Profile *profile.Profile
}

// Hypervisor is an in-memory hypervisor. It is safe for concurrent use.
type Hypervisor struct {
	cfg Config

	mu  sync.Mutex
	vms map[string]*agentv1.Vm
	// order keeps ListVMs stable.
	order []string
	seq   int
	usage map[string]*usageState
	// nets are the virtual networks, in the order they were made.
	nets []*agentv1.HostResources_Network
	// extraPools are the storage pools made after start, next to the built-in default and iso.
	extraPools []*agentv1.HostResources_StoragePool
	// volumes are the volumes of each pool.
	volumes map[string][]*agentv1.PoolVolumes_Volume
	// snaps are the snapshots of each VM in the order they were taken; the VM's snapshot_count
	// always equals their number.
	snaps map[string][]*agentv1.VmSnapshots_Snapshot
}

var _ hypervisor.Hypervisor = (*Hypervisor)(nil)

// New creates the fake machine: every third VM starts shut off, the rest run.
func New(cfg Config) *Hypervisor {
	h := &Hypervisor{cfg: cfg, vms: map[string]*agentv1.Vm{}, volumes: fakeVolumes(), snaps: map[string][]*agentv1.VmSnapshots_Snapshot{}}
	h.nets = []*agentv1.HostResources_Network{
		{
			Name: "default", Uuid: cfg.HostUUID + "-net-default", Active: true, Persistent: true, Autostart: true,
			Bridge: "virbr0", ForwardMode: "nat", Address: "192.168.122.1/24", Dhcp: true,
			DhcpStart: "192.168.122.2", DhcpEnd: "192.168.122.254", Domain: "fake.lab", Ipv6Address: "fd00:122::1/64",
			StaticHosts: []*agentv1.HostResources_HostEntry{{Mac: "52:54:00:00:00:01", Name: "web", Ip: "192.168.122.10"}},
			Leases:      []*agentv1.HostResources_Lease{{Mac: "52:54:00:00:00:02", Ip: "192.168.122.55", Hostname: "guest2", ExpiresAt: time.Now().Add(time.Hour).Unix()}},
		},
		{Name: "isolated", Uuid: cfg.HostUUID + "-net-isolated", Persistent: true, Bridge: "virbr1", Address: "10.10.0.1/24"},
	}
	h.applyProfile()
	now := time.Now()
	for i := 0; i < cfg.VMs; i++ {
		vm := h.newVM(i, now)
		h.vms[vm.GetUuid()] = vm
		h.order = append(h.order, vm.GetUuid())
		h.seedSnapshots(vm, now)
	}
	return h
}

func (h *Hypervisor) newVM(i int, now time.Time) *agentv1.Vm {
	c := h.cfg
	uuid := fmt.Sprintf("%s-%s-vm-%d", c.HostUUID, c.AgentID, i)
	state := agentv1.Vm_STATE_RUNNING
	if i%3 == 2 {
		state = agentv1.Vm_STATE_SHUTOFF
	}
	memory := uint64(1+i%4) << 30
	autostart, persistent := i%2 == 0, true
	// The third VM has a raw disk, so an internal snapshot of it fails the way it does on a
	// real host; the others have qcow2 disks.
	format := "qcow2"
	if i == 2 {
		format = "raw"
	}
	vm := &agentv1.Vm{
		Uuid:        uuid,
		Name:        fmt.Sprintf("%s-vm%d", c.Hostname, i),
		State:       state,
		Vcpus:       uint32(1 + i%4),
		MemoryBytes: memory,
		Autostart:   &autostart,
		Persistent:  &persistent,
		// What libvirt knows beyond the XML: the ceiling of the balloon and of the vCPUs.
		MaxMemoryBytes: 2 * memory, CurrentMemoryBytes: memory, OnlineVcpus: uint32(1 + i%4), MaxVcpus: uint32(2 * (1 + i%4)),
		Xml: fmt.Sprintf(`<domain type="kvm">
  <name>%s-vm%d</name>
  <uuid>%s</uuid>
  <memory unit="GiB">%d</memory>
  <vcpu>%d</vcpu>
  <os><type arch="x86_64">hvm</type></os>
  <devices>
    <disk type="file" device="disk"><driver name="qemu" type="%s"/><source file="/fake/default/%s-vm%d.%s"/><target dev="vda" bus="virtio"/></disk>
    <interface type="network"><mac address="%s"/><source network="%s"/></interface>
  </devices>
</domain>`, c.Hostname, i, uuid, 1+i%4, 1+i%4, format, c.Hostname, i, format, h.vmMAC(i), h.firstNetwork()),
		ObservedAt: timestamppb.New(now),
	}
	if i == 0 {
		vm.SnapshotCount = 2 // the VM with snapshots
	}
	if i == 1 && state == agentv1.Vm_STATE_RUNNING {
		// A change waits for the next start: the saved definition has more memory.
		vm.InactiveXml = strings.Replace(vm.Xml, `<memory unit="GiB">2</memory>`, `<memory unit="GiB">4</memory>`, 1)
	}
	return vm
}

// seedSnapshots gives the VM with a snapshot count its pretend snapshots, each the child of the
// one before.
func (h *Hypervisor) seedSnapshots(vm *agentv1.Vm, now time.Time) {
	n := int(vm.GetSnapshotCount())
	for i := 0; i < n; i++ {
		s := &agentv1.VmSnapshots_Snapshot{
			Name:        fmt.Sprintf("snap-%d", i+1),
			Description: fmt.Sprintf("pretend snapshot %d", i+1),
			State:       "shutoff",
			CreatedAt:   timestamppb.New(now.Add(-time.Duration(n-i) * time.Hour)),
			Current:     i+1 == n,
			Kind:        "internal",
		}
		if i > 0 {
			s.Parent = fmt.Sprintf("snap-%d", i)
		}
		h.snaps[vm.GetUuid()] = append(h.snaps[vm.GetUuid()], s)
	}
}

// VMSnapshots lists the snapshots of a VM.
func (h *Hypervisor) VMSnapshots(_ context.Context, uuid string) (*agentv1.VmSnapshots, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.vms[uuid]; !ok {
		return nil, hypervisor.ErrNotFound
	}
	out := &agentv1.VmSnapshots{VmUuid: uuid}
	for _, s := range h.snaps[uuid] {
		out.Snapshots = append(out.Snapshots, proto.Clone(s).(*agentv1.VmSnapshots_Snapshot))
	}
	return out, nil
}

// Registration describes the fake connection and machine.
func (h *Hypervisor) Registration(context.Context) (*agentv1.Registration, error) {
	if h.cfg.Profile != nil {
		return h.profileRegistration(), nil
	}
	ct := agentv1.Registration_CONNECTION_TYPE_SYSTEM
	if h.cfg.Session {
		ct = agentv1.Registration_CONNECTION_TYPE_SESSION
	}
	return &agentv1.Registration{
		ConnectionType: ct,
		User:           h.cfg.User,
		Host: &agentv1.HostHardware{
			Uuid:          h.cfg.HostUUID,
			Hostname:      h.cfg.Hostname,
			Os:            &agentv1.OperatingSystem{Name: "linux", Version: "Fake Linux 1", Kernel: "6.0.0-fake", Id: "fake", VersionId: "1"},
			CpuModel:      "Fake CPU @ 3.0GHz",
			CpuGeneration: "Fake-CPU-v2",
			CpuVendor:     "Fake",
			CpuCount:      16,
			MemoryBytes:   64 << 30,
			Nics: []*agentv1.NetworkInterface{
				{Name: "eno1", Mac: "02:00:00:00:00:01", LinkUp: true, Addresses: []string{"192.0.2.10/24"}},
				{Name: "eno2", Mac: "02:00:00:00:00:02", LinkUp: false},
			},
		},
		Capabilities: &agentv1.HostCapabilities{
			LibvirtVersion:         "10.0.0",
			HypervisorType:         "QEMU",
			HypervisorVersion:      "8.2.0",
			HardwareVirtualization: true,
			MaxVcpus:               255,
			GuestArchitectures:     []string{"aarch64", "x86_64"},
			AvailableTools:         []string{"qemu-img", "swtpm"},
			TunedProfile:           "virtual-host",
			ImageFormats:           []string{"raw", "qcow2", "vmdk"},
			Vhostmd: &agentv1.Vhostmd{
				Installed: true, Active: true, VirtioTransport: true,
				ChannelPath: "/run/libvirt/qemu/channel", LibvirtChannelDir: "/run/libvirt/qemu/channel",
			},
			Domain: &agentv1.DomainCapabilities{
				Arch: "x86_64", Machine: "q35", MaxVcpus: 255, Uefi: true,
				FirmwareValues: []string{"bios", "efi"}, CpuHostModel: "Fake-CPU",
				CpuModels:    []string{"Fake-CPU", "Fake-CPU-v2"},
				DiskBusTypes: []string{"virtio", "sata", "scsi", "usb"},
				DiskDevices:  []string{"disk", "cdrom", "floppy", "lun"},
				DiskModels:   []string{"virtio", "virtio-transitional", "virtio-non-transitional"},
				Filesystem:   proto.Bool(true), FilesystemDrivers: []string{"path", "virtiofs"},
				MemoryBackingSources: []string{"file", "anonymous", "memfd"},
				Vnc:                  true, Tpm: true, DiskSnapshot: true, ExternalSnapshot: true,
			},
		},
	}, nil
}

// ListVMs returns copies of all VMs in a stable order.
func (h *Hypervisor) ListVMs(context.Context) ([]*agentv1.Vm, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]*agentv1.Vm, 0, len(h.order))
	for _, uuid := range h.order {
		out = append(out, proto.Clone(h.vms[uuid]).(*agentv1.Vm))
	}
	return out, nil
}

// GetVM returns a copy of one VM, or hypervisor.ErrNotFound.
func (h *Hypervisor) GetVM(_ context.Context, uuid string) (*agentv1.Vm, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	vm, ok := h.vms[uuid]
	if !ok {
		return nil, hypervisor.ErrNotFound
	}
	return proto.Clone(vm).(*agentv1.Vm), nil
}

// CloneVM copies a shut-off VM: the fake has no disks, so only the definition changes (name and
// UUID).
func (h *Hypervisor) CloneVM(_ context.Context, cmd *agentv1.CloneVmCommand) (hypervisor.Cloned, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	src, ok := h.vms[cmd.GetSourceUuid()]
	switch {
	case !ok:
		return hypervisor.Cloned{}, hypervisor.ErrNotFound
	case src.GetState() != agentv1.Vm_STATE_SHUTOFF:
		return hypervisor.Cloned{}, fmt.Errorf("%w: the VM must be shut off to be cloned", hypervisor.ErrInvalidState)
	case !domainxml.ValidName(cmd.GetName()):
		return hypervisor.Cloned{}, fmt.Errorf("%w: invalid name", domainxml.ErrInvalidSpec)
	}
	for _, vm := range h.vms {
		if vm.GetName() == cmd.GetName() {
			return hypervisor.Cloned{}, fmt.Errorf("%w: a VM named %q", hypervisor.ErrAlreadyExists, cmd.GetName())
		}
	}
	uuid := cmd.GetUuid()
	if uuid == "" {
		h.seq++
		uuid = fmt.Sprintf("%s-%s-clone-%d", h.cfg.HostUUID, h.cfg.AgentID, h.seq)
	}
	if _, dup := h.vms[uuid]; dup {
		return hypervisor.Cloned{}, fmt.Errorf("%w: a VM with uuid %s", hypervisor.ErrAlreadyExists, uuid)
	}
	vm := proto.Clone(src).(*agentv1.Vm)
	vm.Uuid, vm.Name, vm.ObservedAt = uuid, cmd.GetName(), timestamppb.Now()
	vm.Xml = strings.Replace(strings.Replace(vm.Xml, src.GetName(), cmd.GetName(), 1), src.GetUuid(), uuid, 1)
	h.vms[uuid] = vm
	return hypervisor.Cloned{
		VMRef: hypervisor.VMRef{UUID: uuid, Name: cmd.GetName()},
		Notes: []string{"The network interfaces have new MAC addresses."},
	}, nil
}

// DeleteVM forgets a VM. The fake has no disks to remove.
func (h *Hypervisor) DeleteVM(_ context.Context, uuid string, _ bool, _ []string, _ bool) (hypervisor.Deleted, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.vms[uuid]; !ok {
		return hypervisor.Deleted{}, hypervisor.ErrNotFound
	}
	h.forget(uuid)
	return hypervisor.Deleted{}, nil
}

// StartVM runs a VM. Starting a running VM is a no-op.

func (h *Hypervisor) StartVM(_ context.Context, uuid string) error {
	return h.setState(uuid, agentv1.Vm_STATE_RUNNING)
}

// StopVM shuts a VM off. Stopping a stopped VM is a no-op; the fake treats a
// graceful shutdown and a forced one alike.
func (h *Hypervisor) StopVM(_ context.Context, uuid string, _ bool) error {
	return h.setState(uuid, agentv1.Vm_STATE_SHUTOFF)
}

// VNCEndpoint returns the configured fake VNC address for a running VM, so the
// console tunnel can be tried without libvirt.
func (h *Hypervisor) VNCEndpoint(_ context.Context, uuid string) (hypervisor.Endpoint, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	vm, ok := h.vms[uuid]
	if !ok {
		return hypervisor.Endpoint{}, hypervisor.ErrNotFound
	}
	if vm.State != agentv1.Vm_STATE_RUNNING {
		return hypervisor.Endpoint{}, hypervisor.ErrInvalidState
	}
	if h.cfg.VNCAddr == "" {
		return hypervisor.Endpoint{}, fmt.Errorf("%w: the fake agent has no VNC address", hypervisor.ErrNoConsole)
	}
	return hypervisor.Endpoint{Network: "tcp", Address: h.cfg.VNCAddr}, nil
}

// RebootVM reboots a running VM; it stays running. A VM that is not running
// cannot be rebooted.
func (h *Hypervisor) RebootVM(_ context.Context, uuid string) error {
	return h.transition(uuid, func(s agentv1.Vm_State) (agentv1.Vm_State, bool) {
		return agentv1.Vm_STATE_RUNNING, s == agentv1.Vm_STATE_RUNNING
	})
}

// PauseVM pauses a running VM. Pausing a paused VM is a no-op.
func (h *Hypervisor) PauseVM(_ context.Context, uuid string) error {
	return h.transition(uuid, func(s agentv1.Vm_State) (agentv1.Vm_State, bool) {
		return agentv1.Vm_STATE_PAUSED, s == agentv1.Vm_STATE_RUNNING || s == agentv1.Vm_STATE_PAUSED
	})
}

// ResumeVM resumes a paused VM. Resuming a running VM is a no-op.
func (h *Hypervisor) ResumeVM(_ context.Context, uuid string) error {
	return h.transition(uuid, func(s agentv1.Vm_State) (agentv1.Vm_State, bool) {
		return agentv1.Vm_STATE_RUNNING, s == agentv1.Vm_STATE_PAUSED || s == agentv1.Vm_STATE_RUNNING
	})
}

// transition moves a VM to the state next returns, or fails with
// hypervisor.ErrInvalidState when next says the current state does not allow it.
func (h *Hypervisor) transition(uuid string, next func(agentv1.Vm_State) (agentv1.Vm_State, bool)) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	vm, ok := h.vms[uuid]
	if !ok {
		return hypervisor.ErrNotFound
	}
	state, allowed := next(vm.State)
	if !allowed {
		return hypervisor.ErrInvalidState
	}
	vm.State = state
	vm.ObservedAt = timestamppb.Now()
	return nil
}

func (h *Hypervisor) setState(uuid string, state agentv1.Vm_State) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	vm, ok := h.vms[uuid]
	if !ok {
		return hypervisor.ErrNotFound
	}
	vm.State = state
	vm.ObservedAt = timestamppb.Now()
	return nil
}

// SerialConsole returns a tiny pretend login prompt that echoes what is typed, so
// the serial console can be tried in the browser without libvirt.
func (h *Hypervisor) SerialConsole(_ context.Context, uuid string) (io.ReadWriteCloser, error) {
	h.mu.Lock()
	vm, ok := h.vms[uuid]
	if !ok {
		h.mu.Unlock()
		return nil, hypervisor.ErrNotFound
	}
	running := vm.State == agentv1.Vm_STATE_RUNNING
	name := vm.Name
	h.mu.Unlock()
	if !running {
		return nil, hypervisor.ErrInvalidState
	}

	client, guest := net.Pipe()
	go func() {
		defer func() { _ = guest.Close() }()
		_, _ = fmt.Fprintf(guest, "\x1b[1mfake serial console of %s\x1b[0m\r\n%s login: ", name, name)
		buf := make([]byte, 256)
		for {
			n, err := guest.Read(buf)
			if err != nil {
				return
			}
			out := make([]byte, 0, n*2)
			for _, b := range buf[:n] {
				switch b {
				case '\r':
					out = append(out, "\r\n"...)
					out = append(out, name+" login: "...)
				case 0x7f:
					out = append(out, "\b \b"...)
				default:
					out = append(out, b)
				}
			}
			if _, err := guest.Write(out); err != nil {
				return
			}
		}
	}()
	return client, nil
}

// DefineVM defines a VM from XML. The XML is stored as given; only its name,
// UUID, memory and vCPUs are read, to fill in the VM record.
func (h *Hypervisor) DefineVM(_ context.Context, domXML string, start bool) (hypervisor.VMRef, error) {
	var d libvirtxml.Domain
	if err := d.Unmarshal(domXML); err != nil {
		return hypervisor.VMRef{}, fmt.Errorf("%w: %v", domainxml.ErrInvalidSpec, err)
	}
	if d.Name == "" {
		return hypervisor.VMRef{}, fmt.Errorf("%w: the domain has no name", domainxml.ErrInvalidSpec)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, vm := range h.vms {
		if vm.GetName() == d.Name {
			return hypervisor.VMRef{}, fmt.Errorf("%w: a VM named %q", hypervisor.ErrAlreadyExists, d.Name)
		}
	}
	uuid := d.UUID
	if uuid == "" {
		h.seq++
		uuid = fmt.Sprintf("%s-%s-new-%d", h.cfg.HostUUID, h.cfg.AgentID, h.seq)
	}
	if _, dup := h.vms[uuid]; dup {
		return hypervisor.VMRef{}, fmt.Errorf("%w: a VM with uuid %s", hypervisor.ErrAlreadyExists, uuid)
	}
	vm := &agentv1.Vm{Uuid: uuid, Name: d.Name, State: agentv1.Vm_STATE_SHUTOFF, Xml: domXML, ObservedAt: timestamppb.Now()}
	if d.VCPU != nil {
		vm.Vcpus = uint32(d.VCPU.Value)
	}
	if d.Memory != nil {
		vm.MemoryBytes = memoryBytes(d.Memory.Value, d.Memory.Unit)
	}
	if start {
		vm.State = agentv1.Vm_STATE_RUNNING
	}
	h.vms[uuid] = vm
	h.order = append(h.order, uuid)
	return hypervisor.VMRef{UUID: uuid, Name: d.Name}, nil
}

// CreateVM builds the XML like the libvirt hypervisor does, for a KVM x86_64 host.
func (h *Hypervisor) CreateVM(ctx context.Context, spec *agentv1.VmSpec, start bool) (hypervisor.VMRef, error) {
	path := ""
	switch {
	case domainxml.NewDisk(spec):
		path = "/fake/" + domainxml.Pool(spec) + "/" + domainxml.VolumeName(spec)
	case domainxml.HasDisk(spec):
		path = spec.GetDisk().GetPath()
	}
	host := domainxml.Host{Arch: "x86_64", KVM: true}
	if len(spec.GetHostDevices()) > 0 {
		// The same devices the fake reports, so passthrough is checked as on a real host.
		if res, err := h.Resources(ctx); err == nil {
			host.Devices = res.GetDevices()
		}
	}
	domXML, err := domainxml.Build(spec, host, path)
	if err != nil {
		return hypervisor.VMRef{}, err
	}
	return h.DefineVM(ctx, domXML, start)
}

// memoryBytes converts a libvirt memory value (default unit KiB) to bytes.
func memoryBytes(v uint, unit string) uint64 {
	switch unit {
	case "b", "bytes":
		return uint64(v)
	case "KB":
		return uint64(v) * 1000
	case "MiB", "M":
		return uint64(v) << 20
	case "GiB", "G":
		return uint64(v) << 30
	}
	return uint64(v) << 10
}

// usageState is the running counter of one fake VM.
type usageState struct {
	at    time.Time
	cpuNs uint64
}

// Usage fabricates plausible numbers for the running VMs: a load that wanders
// between about 5 % and 95 % of the VM's vCPUs (different for each VM) and memory
// use between 30 % and 70 % of what the VM has. The CPU counter only ever grows,
// and restarts at zero when a VM was off.
func (h *Hypervisor) Usage(context.Context) ([]*agentv1.VmUsage_Sample, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.usage == nil {
		h.usage = map[string]*usageState{}
	}
	now := time.Now()
	var out []*agentv1.VmUsage_Sample
	for i, uuid := range h.order {
		vm := h.vms[uuid]
		if vm.GetState() != agentv1.Vm_STATE_RUNNING {
			delete(h.usage, uuid)
			continue
		}
		st, ok := h.usage[uuid]
		if !ok {
			st = &usageState{at: now}
			h.usage[uuid] = st
		}
		phase := float64(i)*1.7 + float64(now.Unix())/40
		load := 0.5 + 0.45*math.Sin(phase)
		st.cpuNs += uint64(now.Sub(st.at).Seconds() * load * float64(vm.GetVcpus()) * 1e9)
		st.at = now
		memFrac := 0.5 + 0.2*math.Sin(phase/3)
		out = append(out, &agentv1.VmUsage_Sample{
			VmUuid:           uuid,
			ObservedAt:       timestamppb.New(now),
			Vcpus:            vm.GetVcpus(),
			CpuTimeNs:        st.cpuNs,
			MemoryTotalBytes: vm.GetMemoryBytes(),
			MemoryUsedBytes:  uint64(float64(vm.GetMemoryBytes()) * memFrac),
			MemoryUsedKnown:  true,
		})
	}
	return out, nil
}

// started is when the counters of HostUsage were zero.
var started = time.Now()

// HostUsage fabricates a host of 16 CPUs that are 40 % busy, with 40 of its 64 GiB available.
func (h *Hypervisor) HostUsage(context.Context) (*agentv1.HostUsage, error) {
	now := time.Now()
	total := uint64(now.Sub(started)) * 16
	return &agentv1.HostUsage{
		ObservedAt: timestamppb.New(now), CpuTotalNs: total, CpuIdleNs: total / 10 * 6,
		MemoryTotalBytes: 64 << 30, MemoryAvailableBytes: 40 << 30,
	}, nil
}

// Resources reports a default NAT network, an isolated one, and two storage pools whose
// allocation follows the number of VMs.
func (h *Hypervisor) Resources(context.Context) (*agentv1.HostResources, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	const gib = 1 << 30
	used := uint64(len(h.vms)) * 20 * gib
	capacity := uint64(500 * gib)
	res := &agentv1.HostResources{
		Networks: h.networkList(),
		Devices: []*agentv1.HostResources_NodeDevice{
			{Name: "pci_0000_01_00_0", Type: "pci", Address: "0000:01:00.0", VendorId: "10de", ProductId: "2684", Vendor: "NVIDIA Corporation", Product: "AD102 [GeForce RTX 4090]", Class: "0x030000", IommuGroup: 14, Driver: "nvidia", NumaNode: 0, Assignable: ptr(false), AssignableReason: "the host's display (boot VGA)"},
			{Name: "pci_0000_01_00_1", Type: "pci", Address: "0000:01:00.1", VendorId: "10de", ProductId: "22ba", Vendor: "NVIDIA Corporation", Product: "AD102 High Definition Audio", Class: "0x040300", IommuGroup: 14, Driver: "snd_hda_intel", NumaNode: 0, Assignable: ptr(false), AssignableReason: "iommu group shared with 0000:01:00.0"},
			{Name: "pci_0000_03_00_0", Type: "pci", Address: "0000:03:00.0", VendorId: "144d", ProductId: "a80a", Vendor: "Samsung", Product: "NVMe SSD Controller", Class: "0x010802", IommuGroup: 20, Driver: "nvme", NumaNode: 0, Assignable: ptr(false), AssignableReason: "used by the host (nvme0n1)"},
			{Name: "pci_0000_41_00_0", Type: "pci", Address: "0000:41:00.0", VendorId: "8086", ProductId: "1572", Vendor: "Intel Corporation", Product: "Ethernet Controller X710", Class: "0x020000", IommuGroup: 21, Driver: "vfio-pci", NumaNode: 1, Assignable: ptr(true)},
		},
		Topology:     fakeTopology(),
		DefaultRoute: &agentv1.HostResources_DefaultRoute{Present: true, Gateway: "10.0.0.1", Interface: "br0", GatewayResolved: true},
		Interfaces: []*agentv1.HostResources_HostInterface{
			{Name: "eno1", Kind: "physical", Mac: "aa:bb:cc:00:00:01", Mtu: 1500, LinkUp: true, SpeedMbps: 10000, Driver: "ixgbe", Master: "br0"},
			{Name: "eno2", Kind: "physical", Mac: "aa:bb:cc:00:00:02", Mtu: 1500, Driver: "ixgbe"},
			{Name: "br0", Kind: "bridge", Mac: "aa:bb:cc:00:00:01", Mtu: 1500, LinkUp: true, Addresses: []string{"10.0.0.2/24"}},
			{Name: "virbr0", Kind: "bridge", Mac: "52:54:00:aa:bb:cc", Mtu: 1500, LinkUp: true, Addresses: []string{"192.168.122.1/24"}},
		},
		Pools: []*agentv1.HostResources_StoragePool{
			{
				Name: "default", Uuid: h.cfg.HostUUID + "-pool-default", Active: true, Persistent: true, Autostart: true,
				Type: "dir", Path: "/var/lib/libvirt/images", CapacityBytes: capacity, AllocationBytes: used,
				AvailableBytes: capacity - used, VolumeCount: uint32(len(h.vms)),
			},
			{Name: "iso", Uuid: h.cfg.HostUUID + "-pool-iso", Persistent: true, Type: "dir", Path: "/isos"},
		},
	}
	for _, p := range h.extraPools {
		res.Pools = append(res.Pools, proto.Clone(p).(*agentv1.HostResources_StoragePool))
	}
	if h.cfg.Profile != nil {
		res = h.profileResources(res)
	}
	return res, nil
}

func ptr[T any](v T) *T { return &v }

// fakeTopology is a two-socket machine with a NUMA cell per socket and 2 MiB and 1 GiB huge pages.
func fakeTopology() *agentv1.HostResources_HostTopology {
	const gib = 1 << 30
	cell := func(id uint32, free uint64, cpus []uint32, dist []uint32, hp2m, hp1g [2]uint64) *agentv1.HostResources_NumaCell {
		return &agentv1.HostResources_NumaCell{
			Id: id, MemoryBytes: 32 * gib, FreeBytes: free, Cpus: cpus, Distances: dist,
			Hugepages: []*agentv1.HostResources_HugePages{
				{SizeKib: 2048, Total: hp2m[0], Free: hp2m[1]},
				{SizeKib: 1048576, Total: hp1g[0], Free: hp1g[1]},
			},
		}
	}
	return &agentv1.HostResources_HostTopology{
		Sockets: 2, CoresPerSocket: 4, ThreadsPerCore: 2, CpuMhz: 3000, MemoryBytes: 64 * gib,
		NumaCells: []*agentv1.HostResources_NumaCell{
			cell(0, 18*gib, []uint32{0, 1, 2, 3, 4, 5, 6, 7}, []uint32{10, 21}, [2]uint64{1024, 900}, [2]uint64{4, 2}),
			cell(1, 25*gib, []uint32{8, 9, 10, 11, 12, 13, 14, 15}, []uint32{21, 10}, [2]uint64{1024, 1024}, [2]uint64{4, 4}),
		},
		Hugepages: []*agentv1.HostResources_HugePages{
			{SizeKib: 2048, Total: 2048, Free: 1924},
			{SizeKib: 1048576, Total: 8, Free: 6},
		},
	}
}

// networkList copies the networks, so a report never shares memory with later changes.
func (h *Hypervisor) networkList() []*agentv1.HostResources_Network {
	out := make([]*agentv1.HostResources_Network, 0, len(h.nets))
	for _, n := range h.nets {
		out = append(out, proto.Clone(n).(*agentv1.HostResources_Network))
	}
	return out
}

func (h *Hypervisor) network(name string) (int, *agentv1.HostResources_Network) {
	for i, n := range h.nets {
		if n.GetName() == name {
			return i, n
		}
	}
	return -1, nil
}

// CreateNetwork checks the request like the real agent and adds the network.
func (h *Hypervisor) CreateNetwork(_ context.Context, cmd *agentv1.CreateNetworkCommand) error {
	if _, err := domainxml.BuildNetwork(cmd); err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, n := h.network(cmd.GetName()); n != nil {
		return fmt.Errorf("%w: a network named %q exists", invalidNetwork, cmd.GetName())
	}
	n := &agentv1.HostResources_Network{
		Name: cmd.GetName(), Uuid: fmt.Sprintf("%s-net-%s", h.cfg.HostUUID, cmd.GetName()),
		Active: cmd.GetStart(), Persistent: true, Autostart: cmd.GetAutostart(),
		Bridge: cmd.GetBridge(), Address: cmd.GetAddress(), Dhcp: cmd.GetDhcp(),
	}
	switch cmd.GetMode() {
	case agentv1.CreateNetworkCommand_MODE_NAT:
		n.ForwardMode = "nat"
	case agentv1.CreateNetworkCommand_MODE_BRIDGE:
		n.ForwardMode = "bridge"
	}
	if n.Bridge == "" {
		n.Bridge = fmt.Sprintf("virbr%d", len(h.nets))
	}
	h.nets = append(h.nets, n)
	return nil
}

// NetworkAction acts on a fake network like libvirt would.
func (h *Hypervisor) NetworkAction(_ context.Context, name string, action agentv1.NetworkActionCommand_Action) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	i, n := h.network(name)
	if n == nil {
		return hypervisor.ErrNotFound
	}
	switch action {
	case agentv1.NetworkActionCommand_ACTION_START:
		n.Active = true
	case agentv1.NetworkActionCommand_ACTION_STOP:
		n.Active = false
	case agentv1.NetworkActionCommand_ACTION_DELETE:
		if n.GetActive() {
			return hypervisor.ErrInvalidState
		}
		h.nets = append(h.nets[:i], h.nets[i+1:]...)
	case agentv1.NetworkActionCommand_ACTION_AUTOSTART_ON:
		n.Autostart = true
	case agentv1.NetworkActionCommand_ACTION_AUTOSTART_OFF:
		n.Autostart = false
	default:
		return hypervisor.ErrUnsupported
	}
	return nil
}

// fakeVolumes are the volumes the fake pools start with; deleting one removes it for good.
func fakeVolumes() map[string][]*agentv1.PoolVolumes_Volume {
	const gib = 1 << 30
	return map[string][]*agentv1.PoolVolumes_Volume{
		"default": {
			{Name: "orphan.qcow2", Path: "/var/lib/libvirt/images/orphan.qcow2", Format: "qcow2", CapacityBytes: 10 * gib, AllocationBytes: gib},
			{Name: "scratch.raw", Path: "/var/lib/libvirt/images/scratch.raw", Format: "raw", CapacityBytes: 5 * gib, AllocationBytes: 5 * gib},
		},
		"iso": {
			{Name: "debian.iso", Path: "/isos/debian.iso", Format: "iso", CapacityBytes: 650 << 20, AllocationBytes: 650 << 20},
			{Name: "fedora.iso", Path: "/isos/fedora.iso", Format: "iso", CapacityBytes: 2 * gib, AllocationBytes: 2 * gib},
		},
	}
}

// Volumes lists the volumes of a fake pool.
func (h *Hypervisor) Volumes(_ context.Context, pool string) (*agentv1.PoolVolumes, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	vols, ok := h.volumes[pool]
	if !ok {
		return nil, hypervisor.ErrNotFound
	}
	out := &agentv1.PoolVolumes{Pool: pool}
	for _, v := range vols {
		out.Volumes = append(out.Volumes, proto.Clone(v).(*agentv1.PoolVolumes_Volume))
	}
	return out, nil
}

// DeleteVolume removes a fake volume.
func (h *Hypervisor) DeleteVolume(_ context.Context, pool, name string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	vols, ok := h.volumes[pool]
	if !ok {
		return hypervisor.ErrNotFound
	}
	for i, v := range vols {
		if v.GetName() == name {
			h.volumes[pool] = append(vols[:i:i], vols[i+1:]...)
			return nil
		}
	}
	return hypervisor.ErrNotFound
}

// ChangeMedia accepts the change for a VM that exists; the fake VMs have no drives to show it.
func (h *Hypervisor) ChangeMedia(_ context.Context, uuid, _, _ string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.vms[uuid]; !ok {
		return hypervisor.ErrNotFound
	}
	return nil
}

func (h *Hypervisor) extraPool(name string) (int, *agentv1.HostResources_StoragePool) {
	for i, p := range h.extraPools {
		if p.GetName() == name {
			return i, p
		}
	}
	return -1, nil
}

// CreatePool checks the request like the real agent and adds the pool.
func (h *Hypervisor) CreatePool(_ context.Context, cmd *agentv1.CreatePoolCommand) error {
	if _, err := domainxml.BuildPool(cmd); err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, p := h.extraPool(cmd.GetName()); p != nil || cmd.GetName() == "default" || cmd.GetName() == "iso" {
		return fmt.Errorf("%w: a pool named %q exists", invalidPool, cmd.GetName())
	}
	typ := "dir"
	if cmd.GetType() == agentv1.CreatePoolCommand_TYPE_NETFS {
		typ = "netfs"
	}
	h.extraPools = append(h.extraPools, &agentv1.HostResources_StoragePool{
		Name: cmd.GetName(), Uuid: fmt.Sprintf("%s-pool-%s", h.cfg.HostUUID, cmd.GetName()),
		Active: cmd.GetStart(), Persistent: true, Autostart: cmd.GetAutostart(), Type: typ, Path: cmd.GetTargetPath(),
		Source: fakeSource(cmd),
	})
	return nil
}

// PoolAction acts on a fake pool. The built-in pools can be started and stopped like the
// others only in name: they are always reported as they are.
func (h *Hypervisor) PoolAction(_ context.Context, name string, action agentv1.PoolActionCommand_Action, _ bool) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	i, p := h.extraPool(name)
	if p == nil {
		if name == "default" || name == "iso" {
			if action == agentv1.PoolActionCommand_ACTION_DELETE {
				return hypervisor.ErrInvalidState
			}
			return nil
		}
		return hypervisor.ErrNotFound
	}
	switch action {
	case agentv1.PoolActionCommand_ACTION_START:
		p.Active = true
	case agentv1.PoolActionCommand_ACTION_STOP:
		p.Active = false
	case agentv1.PoolActionCommand_ACTION_REFRESH:
		if !p.GetActive() {
			return hypervisor.ErrInvalidState
		}
	case agentv1.PoolActionCommand_ACTION_DELETE:
		h.extraPools = append(h.extraPools[:i], h.extraPools[i+1:]...)
	case agentv1.PoolActionCommand_ACTION_AUTOSTART_ON:
		p.Autostart = true
	case agentv1.PoolActionCommand_ACTION_AUTOSTART_OFF:
		p.Autostart = false
	default:
		return hypervisor.ErrUnsupported
	}
	return nil
}

// ChangeInterface checks the request and accepts it for a VM that exists; the fake VMs have
// no NICs to show it.
func (h *Hypervisor) ChangeInterface(_ context.Context, cmd *agentv1.ChangeInterfaceCommand) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.vms[cmd.GetVmUuid()]; !ok {
		return hypervisor.ErrNotFound
	}
	if cmd.GetOp() == agentv1.ChangeInterfaceCommand_OP_ADD {
		_, err := domainxml.BuildInterface(domainxml.Interface{
			Type: cmd.GetType(), Source: cmd.GetSource(), Model: cmp.Or(cmd.GetModel(), "virtio"),
			MAC: cmp.Or(cmd.GetMac(), domainxml.RandomMAC()),
		})
		return err
	}
	return nil
}

// vmMAC is the MAC address of the first NIC of the i-th made-up VM. It depends on the host, so
// two fake hosts never have two VMs with one address.
func (h *Hypervisor) vmMAC(i int) string {
	sum := fnv.New32a()
	_, _ = sum.Write([]byte(h.cfg.HostUUID))
	s := sum.Sum32()
	return fmt.Sprintf("52:54:00:%02x:%02x:%02x", byte(s>>8), byte(s), i+1)
}

// subnet is the third octet of the guests' addresses (192.168.N.x): a different one for each fake
// host, so the guests of two hosts of one cluster do not share an address.
func (h *Hypervisor) subnet() int {
	sum := fnv.New32a()
	_, _ = sum.Write([]byte(h.cfg.HostUUID))
	return 100 + int(sum.Sum32()%100)
}

// firstNetwork is the network the made-up VMs use: the first one of the machine.
func (h *Hypervisor) firstNetwork() string {
	if len(h.nets) > 0 {
		return h.nets[0].GetName()
	}
	return "default"
}

// Addresses reports one address for every running VM, each from a different source in turn
// (guest agent, DHCP lease, ARP), so the UI shows all three.
func (h *Hypervisor) Addresses(context.Context) (*agentv1.VmAddresses, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := &agentv1.VmAddresses{}
	for i, uuid := range h.order {
		if h.vms[uuid].GetState() != agentv1.Vm_STATE_RUNNING {
			continue
		}
		src := []string{"agent", "lease", "arp"}[i%3]
		prefix := uint32(24)
		if src == "arp" {
			prefix = 0
		}
		out.Vms = append(out.Vms, &agentv1.VmAddresses_Vm{VmUuid: uuid, Interfaces: []*agentv1.VmAddresses_Interface{{
			Name: "eth0", Mac: h.vmMAC(i),
			Addresses: []*agentv1.VmAddresses_Address{{
				Ip: fmt.Sprintf("192.168.%d.%d", h.subnet(), 10+i), Prefix: prefix, Family: "ipv4", Source: src,
			}},
		}}})
	}
	return out, nil
}

func fakeSource(cmd *agentv1.CreatePoolCommand) string {
	if cmd.GetType() == agentv1.CreatePoolCommand_TYPE_NETFS {
		return cmd.GetSourceHost() + ":" + cmd.GetSourceDir()
	}
	return ""
}

// ChangeDisk checks the request and accepts it for a VM that exists; a new volume is added to
// its pool, so the volume list shows it.
func (h *Hypervisor) ChangeDisk(_ context.Context, cmd *agentv1.ChangeDiskCommand) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.vms[cmd.GetVmUuid()]; !ok {
		return hypervisor.ErrNotFound
	}
	if err := domainxml.CheckDiskOptions(cmd.GetCache(), cmd.GetDiscard(), cmd.GetIo()); err != nil && cmd.GetOp() == agentv1.ChangeDiskCommand_OP_ADD {
		return err
	}
	switch cmd.GetOp() {
	case agentv1.ChangeDiskCommand_OP_ADD:
		if cmd.GetPath() == "" && (cmd.GetPool() == "" || cmd.GetVolume() == "") {
			return fmt.Errorf("%w: a new disk needs a path, or a pool and a volume", invalidDisk)
		}
		if cmd.GetSizeBytes() > 0 && cmd.GetPool() != "" {
			_, err := h.createVolume(cmd.GetPool(), cmd.GetVolume(), cmp.Or(cmd.GetFormat(), "qcow2"), cmd.GetSizeBytes())
			return err
		}
	case agentv1.ChangeDiskCommand_OP_EDIT, agentv1.ChangeDiskCommand_OP_REMOVE:
		if !domainxml.ValidDev(cmd.GetTarget()) {
			return hypervisor.ErrNotFound
		}
	}
	return nil
}

// ChangeFilesystem checks the request and accepts it for a VM that exists.
func (h *Hypervisor) ChangeFilesystem(_ context.Context, cmd *agentv1.ChangeFilesystemCommand) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.vms[cmd.GetVmUuid()]; !ok {
		return hypervisor.ErrNotFound
	}
	if cmd.GetOp() == agentv1.ChangeFilesystemCommand_OP_ADD {
		_, err := domainxml.BuildFilesystem(domainxml.FilesystemShare{Dir: cmd.GetSourceDir(), Tag: cmd.GetTarget(), ReadOnly: cmd.GetReadonly()})
		return err
	}
	if !domainxml.ValidTag(cmd.GetTarget()) {
		return fmt.Errorf("%w: the mount tag is invalid", invalidShare)
	}
	return nil
}

// poolPath is the directory the fake pool keeps its volumes in.
func (h *Hypervisor) poolPath(pool string) (string, bool) {
	switch pool {
	case "default":
		return "/var/lib/libvirt/images", true
	case "iso":
		return "/isos", true
	}
	if _, p := h.extraPool(pool); p != nil {
		return p.GetPath(), true
	}
	return "", false
}

func (h *Hypervisor) createVolume(pool, name, format string, capacity uint64) (string, error) {
	dir, ok := h.poolPath(pool)
	if !ok {
		return "", hypervisor.ErrNotFound
	}
	if !domainxml.ValidVolumeName(name) || !domainxml.ValidFormat(format) || capacity == 0 {
		return "", fmt.Errorf("%w: a volume needs a valid name, format and size", invalidVolume)
	}
	for _, v := range h.volumes[pool] {
		if v.GetName() == name {
			return "", fmt.Errorf("%w: the volume %s is in %s", hypervisor.ErrAlreadyExists, name, pool)
		}
	}
	path := dir + "/" + name
	h.volumes[pool] = append(h.volumes[pool], &agentv1.PoolVolumes_Volume{Name: name, Path: path, Format: format, CapacityBytes: capacity})
	return path, nil
}

// ChangeVolume creates, grows or copies a volume of a fake pool.
func (h *Hypervisor) ChangeVolume(ctx context.Context, cmd *agentv1.ChangeVolumeCommand) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.poolPath(cmd.GetPool()); !ok {
		return "", hypervisor.ErrNotFound
	}
	var src *agentv1.PoolVolumes_Volume
	for _, v := range h.volumes[cmd.GetPool()] {
		if v.GetName() == cmd.GetName() {
			src = v
		}
	}
	switch cmd.GetOp() {
	case agentv1.ChangeVolumeCommand_OP_CREATE:
		if cmd.GetBacking() != "" {
			ok := false
			for _, v := range h.volumes[cmd.GetPool()] {
				ok = ok || v.GetName() == cmd.GetBacking()
			}
			if !ok || cmp.Or(cmd.GetFormat(), "qcow2") != "qcow2" {
				return "", fmt.Errorf("%w: the backing volume must exist and the format be qcow2", invalidVolume)
			}
		}
		return h.createVolume(cmd.GetPool(), cmd.GetName(), cmp.Or(cmd.GetFormat(), "qcow2"), cmd.GetCapacityBytes())
	case agentv1.ChangeVolumeCommand_OP_RESIZE:
		if src == nil {
			return "", hypervisor.ErrNotFound
		}
		if cmd.GetCapacityBytes() < src.GetCapacityBytes() {
			return "", fmt.Errorf("%w: a volume cannot shrink", invalidVolume)
		}
		src.CapacityBytes = cmd.GetCapacityBytes()
		return "", nil
	case agentv1.ChangeVolumeCommand_OP_CLONE:
		if src == nil {
			return "", hypervisor.ErrNotFound
		}
		newPool := cmp.Or(cmd.GetNewPool(), cmd.GetPool())
		if _, ok := h.poolPath(newPool); !ok {
			return "", hypervisor.ErrNotFound
		}
		// The copy takes a while and must not hold the lock the heartbeats need.
		total := src.GetCapacityBytes()
		h.mu.Unlock()
		err := h.pretendCopy(ctx, cmd.GetName(), total)
		h.mu.Lock()
		if err != nil {
			return "", err
		}
		path, err := h.createVolume(newPool, cmd.GetNewName(), cmp.Or(cmd.GetFormat(), src.GetFormat()), src.GetCapacityBytes())
		return path, err
	case agentv1.ChangeVolumeCommand_OP_DOWNLOAD:
		// Nothing is fetched: the request is checked as a real agent would, and a volume appears.
		if err := imagefetch.Validate(imagefetch.Options{URL: cmd.GetUrl(), SHA256: cmd.GetSha256(), MaxBytes: 1}); err != nil {
			return "", fmt.Errorf("%w: %v", domainxml.ErrInvalidSpec, err)
		}
		if !imagecheck.Valid(cmd.GetFormat()) {
			return "", fmt.Errorf("%w: the image format must be qcow2, raw or iso", invalidVolume)
		}
		const size = 600 << 20
		h.mu.Unlock()
		err := h.pretendCopy(ctx, cmd.GetName(), size)
		h.mu.Lock()
		if err != nil {
			return "", err
		}
		return h.createVolume(cmd.GetPool(), cmd.GetName(), cmd.GetFormat(), size)
	}
	return "", hypervisor.ErrUnsupported
}

// pretendCopy takes cfg.CopyTime to "copy" total bytes, reporting its progress in tenths.
func (h *Hypervisor) pretendCopy(ctx context.Context, name string, total uint64) error {
	const parts = 10
	for i := 1; i <= parts; i++ {
		if h.cfg.CopyTime > 0 {
			select {
			case <-time.After(h.cfg.CopyTime / parts):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		progress.Bytes(ctx, "copying", "Copying "+name, total/parts*uint64(i), total)
	}
	return nil
}

// invalidKind is an invalid-parameters error that names what was refused ("invalid pool: ..."), as
// the libvirt adapter's: the message does not say "invalid VM spec" about a pool or a disk.
type invalidKind string

func (k invalidKind) Error() string        { return "invalid " + string(k) }
func (k invalidKind) Is(target error) bool { return target == domainxml.ErrInvalidSpec }

const (
	invalidPool    invalidKind = "pool"
	invalidVolume  invalidKind = "volume"
	invalidDisk    invalidKind = "disk"
	invalidNetwork invalidKind = "network"
	invalidShare   invalidKind = "shared directory"
)
