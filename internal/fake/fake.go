// Package fake is an in-memory hypervisor for development and tests. It pretends
// to be a machine with a few VMs, so the SVMM server, the UI and the command loop
// can be exercised without libvirt. It implements hypervisor.Hypervisor, so the
// agent runs exactly the code it will run against libvirt.
package fake

import (
	"context"
	"fmt"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/virtmm/svmm-agent/internal/hypervisor"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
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
}

// Hypervisor is an in-memory hypervisor. It is safe for concurrent use.
type Hypervisor struct {
	cfg Config

	mu  sync.Mutex
	vms map[string]*agentv1.Vm
	// order keeps ListVMs stable.
	order []string
}

var _ hypervisor.Hypervisor = (*Hypervisor)(nil)

// New creates the fake machine: every third VM starts shut off, the rest run.
func New(cfg Config) *Hypervisor {
	h := &Hypervisor{cfg: cfg, vms: map[string]*agentv1.Vm{}}
	now := time.Now()
	for i := 0; i < cfg.VMs; i++ {
		vm := h.newVM(i, now)
		h.vms[vm.GetUuid()] = vm
		h.order = append(h.order, vm.GetUuid())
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
	return &agentv1.Vm{
		Uuid:        uuid,
		Name:        fmt.Sprintf("%s-vm%d", c.Hostname, i),
		State:       state,
		Vcpus:       uint32(1 + i%4),
		MemoryBytes: uint64(1+i%4) << 30,
		Xml: fmt.Sprintf(`<domain type="kvm">
  <name>%s-vm%d</name>
  <uuid>%s</uuid>
  <memory unit="GiB">%d</memory>
  <vcpu>%d</vcpu>
  <os><type arch="x86_64">hvm</type></os>
  <devices>
    <interface type="network"><source network="default"/></interface>
  </devices>
</domain>`, c.Hostname, i, uuid, 1+i%4, 1+i%4),
		ObservedAt: timestamppb.New(now),
	}
}

// Registration describes the fake connection and machine.
func (h *Hypervisor) Registration(context.Context) (*agentv1.Registration, error) {
	ct := agentv1.Registration_CONNECTION_TYPE_SYSTEM
	if h.cfg.Session {
		ct = agentv1.Registration_CONNECTION_TYPE_SESSION
	}
	return &agentv1.Registration{
		ConnectionType: ct,
		User:           h.cfg.User,
		Host: &agentv1.HostHardware{
			Uuid:        h.cfg.HostUUID,
			Hostname:    h.cfg.Hostname,
			Os:          &agentv1.OperatingSystem{Name: "linux", Version: "Fake Linux 1", Kernel: "6.0.0-fake"},
			CpuModel:    "Fake CPU @ 3.0GHz",
			CpuCount:    16,
			MemoryBytes: 64 << 30,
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
