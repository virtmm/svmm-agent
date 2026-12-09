package fake_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/virtmm/svmm-agent/internal/domainxml"
	"github.com/virtmm/svmm-agent/internal/fake"
	"github.com/virtmm/svmm-agent/internal/hypervisor"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

func newHV(vms int) *fake.Hypervisor {
	return fake.New(fake.Config{AgentID: "a1", HostUUID: "h1", Hostname: "kvm1", VMs: vms})
}

func TestRegistrationSystemAndSession(t *testing.T) {
	reg, err := newHV(0).Registration(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if reg.GetConnectionType() != agentv1.Registration_CONNECTION_TYPE_SYSTEM || reg.GetHost().GetUuid() != "h1" {
		t.Fatalf("registration = %v", reg)
	}

	ses := fake.New(fake.Config{HostUUID: "h1", Hostname: "k", Session: true, User: "alice"})
	reg, _ = ses.Registration(context.Background())
	if reg.GetConnectionType() != agentv1.Registration_CONNECTION_TYPE_SESSION || reg.GetUser() != "alice" {
		t.Fatalf("session registration = %v", reg)
	}
}

func TestListVMsIsStableAndDefensive(t *testing.T) {
	h := newHV(3)
	vms, _ := h.ListVMs(context.Background())
	if len(vms) != 3 || vms[0].GetXml() == "" {
		t.Fatalf("vms = %v", vms)
	}
	if vms[0].GetState() != agentv1.Vm_STATE_RUNNING || vms[2].GetState() != agentv1.Vm_STATE_SHUTOFF {
		t.Fatalf("states = %v, %v", vms[0].GetState(), vms[2].GetState())
	}

	// Mutating a returned VM must not change the fake.
	vms[0].State = agentv1.Vm_STATE_CRASHED
	again, _ := h.ListVMs(context.Background())
	if again[0].GetState() != agentv1.Vm_STATE_RUNNING || again[0].GetUuid() != vms[0].GetUuid() {
		t.Fatal("ListVMs must return copies in a stable order")
	}
}

func TestStartAndStopAreIdempotent(t *testing.T) {
	h := newHV(3)
	ctx := context.Background()
	stopped := "h1-a1-vm-2" // every third VM starts shut off

	for i := 0; i < 2; i++ {
		if err := h.StartVM(ctx, stopped); err != nil {
			t.Fatal(err)
		}
	}
	if vm, _ := h.GetVM(ctx, stopped); vm.GetState() != agentv1.Vm_STATE_RUNNING {
		t.Fatalf("state = %v", vm.GetState())
	}

	for i := 0; i < 2; i++ {
		if err := h.StopVM(ctx, stopped, false); err != nil {
			t.Fatal(err)
		}
	}
	if vm, _ := h.GetVM(ctx, stopped); vm.GetState() != agentv1.Vm_STATE_SHUTOFF {
		t.Fatalf("state = %v", vm.GetState())
	}
}

func TestUnknownVMIsNotFound(t *testing.T) {
	h := newHV(1)
	ctx := context.Background()
	if _, err := h.GetVM(ctx, "nope"); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Errorf("GetVM = %v", err)
	}
	if err := h.StartVM(ctx, "nope"); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Errorf("StartVM = %v", err)
	}
	if err := h.StopVM(ctx, "nope", true); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Errorf("StopVM = %v", err)
	}
}

func TestRebootPauseResumeFollowTheState(t *testing.T) {
	ctx := context.Background()
	h := newHV(3) // vm 0 runs, vm 2 is shut off
	vms, _ := h.ListVMs(ctx)
	running, off := vms[0].GetUuid(), vms[2].GetUuid()
	state := func(uuid string) agentv1.Vm_State {
		vm, _ := h.GetVM(ctx, uuid)
		return vm.GetState()
	}

	if err := h.RebootVM(ctx, running); err != nil || state(running) != agentv1.Vm_STATE_RUNNING {
		t.Fatalf("reboot: %v, state %v", err, state(running))
	}
	if err := h.PauseVM(ctx, running); err != nil || state(running) != agentv1.Vm_STATE_PAUSED {
		t.Fatalf("pause: %v, state %v", err, state(running))
	}
	if err := h.PauseVM(ctx, running); err != nil {
		t.Fatalf("pausing twice: %v", err)
	}
	if err := h.RebootVM(ctx, running); !errors.Is(err, hypervisor.ErrInvalidState) {
		t.Fatalf("reboot of a paused VM: %v", err)
	}
	if err := h.ResumeVM(ctx, running); err != nil || state(running) != agentv1.Vm_STATE_RUNNING {
		t.Fatalf("resume: %v, state %v", err, state(running))
	}
	if err := h.ResumeVM(ctx, running); err != nil {
		t.Fatalf("resuming twice: %v", err)
	}

	for name, fn := range map[string]func(context.Context, string) error{
		"reboot": h.RebootVM, "pause": h.PauseVM, "resume": h.ResumeVM,
	} {
		if err := fn(ctx, off); !errors.Is(err, hypervisor.ErrInvalidState) {
			t.Errorf("%s of a shut off VM: %v", name, err)
		}
		if err := fn(ctx, "nope"); !errors.Is(err, hypervisor.ErrNotFound) {
			t.Errorf("%s of a missing VM: %v", name, err)
		}
	}
}

func TestRegistrationReportsCapabilities(t *testing.T) {
	reg, _ := newHV(0).Registration(context.Background())
	if reg.GetCapabilities().GetLibvirtVersion() == "" || !reg.GetCapabilities().GetHardwareVirtualization() {
		t.Fatalf("capabilities = %v", reg.GetCapabilities())
	}
}

func TestSerialConsolePromptsAndEchoes(t *testing.T) {
	ctx := context.Background()
	h := newHV(3)
	vms, _ := h.ListVMs(ctx)

	rw, err := h.SerialConsole(ctx, vms[0].GetUuid())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rw.Close() }()

	read := func(want string) {
		t.Helper()
		var got []byte
		buf := make([]byte, 128)
		for !strings.Contains(string(got), want) {
			n, err := rw.Read(buf)
			if err != nil {
				t.Fatalf("read: %v (got %q)", err, got)
			}
			got = append(got, buf[:n]...)
		}
	}
	read("login: ")
	if _, err := rw.Write([]byte("root\r")); err != nil {
		t.Fatal(err)
	}
	read("root\r\n")

	if _, err := h.SerialConsole(ctx, vms[2].GetUuid()); !errors.Is(err, hypervisor.ErrInvalidState) {
		t.Fatalf("shut off VM: %v", err)
	}
	if _, err := h.SerialConsole(ctx, "nope"); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Fatalf("missing VM: %v", err)
	}
}

func TestVNCEndpointOfFake(t *testing.T) {
	ctx := context.Background()
	h := fake.New(fake.Config{HostUUID: "h", Hostname: "k", VMs: 3, VNCAddr: "127.0.0.1:5900"})
	vms, _ := h.ListVMs(ctx)

	ep, err := h.VNCEndpoint(ctx, vms[0].GetUuid())
	if err != nil || ep.Address != "127.0.0.1:5900" || ep.Network != "tcp" {
		t.Fatalf("running VM: %+v, %v", ep, err)
	}
	if _, err := h.VNCEndpoint(ctx, vms[2].GetUuid()); !errors.Is(err, hypervisor.ErrInvalidState) {
		t.Fatalf("shut off VM: %v", err)
	}
	if _, err := h.VNCEndpoint(ctx, "nope"); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Fatalf("missing VM: %v", err)
	}
	// No address configured: no console.
	if _, err := newHV(1).VNCEndpoint(ctx, vms[0].GetUuid()); err == nil {
		t.Fatal("a fake agent without -vnc-addr offered a VNC console")
	}
}

func TestFakeDefineAndCreateVM(t *testing.T) {
	ctx := context.Background()
	h := fake.New(fake.Config{AgentID: "a", HostUUID: "h", Hostname: "n", VMs: 1})

	ref, err := h.DefineVM(ctx, `<domain><name>raw</name><memory unit="MiB">512</memory><vcpu>3</vcpu></domain>`, true)
	if err != nil || ref.Name != "raw" || ref.UUID == "" {
		t.Fatalf("ref=%+v err=%v", ref, err)
	}
	vm, err := h.GetVM(ctx, ref.UUID)
	if err != nil || vm.GetVcpus() != 3 || vm.GetMemoryBytes() != 512<<20 || vm.GetState() != agentv1.Vm_STATE_RUNNING {
		t.Fatalf("vm=%v err=%v", vm, err)
	}
	if _, err := h.DefineVM(ctx, `<domain><name>raw</name></domain>`, false); err == nil {
		t.Fatal("duplicate name accepted")
	}
	if _, err := h.DefineVM(ctx, `<domain><name>x</name><uuid>`+ref.UUID+`</uuid></domain>`, false); err == nil {
		t.Fatal("duplicate uuid accepted")
	}
	if _, err := h.DefineVM(ctx, `<domain>`, false); !errors.Is(err, domainxml.ErrInvalidSpec) {
		t.Fatalf("broken xml: %v", err)
	}
	if _, err := h.DefineVM(ctx, `<domain/>`, false); !errors.Is(err, domainxml.ErrInvalidSpec) {
		t.Fatalf("no name: %v", err)
	}

	spec := &agentv1.VmSpec{
		Name: "built", MemoryBytes: 1 << 30, Vcpus: 2,
		Disk: &agentv1.VmSpec_Disk{Kind: agentv1.VmSpec_Disk_KIND_NEW_QCOW2, SizeBytes: 1 << 30},
	}
	ref, err = h.CreateVM(ctx, spec, false)
	if err != nil {
		t.Fatal(err)
	}
	vm, _ = h.GetVM(ctx, ref.UUID)
	if vm.GetState() != agentv1.Vm_STATE_SHUTOFF || vm.GetMemoryBytes() != 1<<30 || !strings.Contains(vm.GetXml(), "/fake/default/built.qcow2") {
		t.Fatalf("vm = %v", vm)
	}
	spec.Name = "x y"
	if _, err := h.CreateVM(ctx, spec, false); !errors.Is(err, domainxml.ErrInvalidSpec) {
		t.Fatalf("invalid: %v", err)
	}
	spec.Name, spec.Disk = "existing", &agentv1.VmSpec_Disk{Kind: agentv1.VmSpec_Disk_KIND_EXISTING, Path: "/a.img"}
	if _, err := h.CreateVM(ctx, spec, false); err != nil {
		t.Fatal(err)
	}
}

func TestFakeUsage(t *testing.T) {
	h := fake.New(fake.Config{AgentID: "a", HostUUID: "h", Hostname: "n", VMs: 3})
	first, err := h.Usage(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// VM 2 is shut off: no sample.
	if len(first) != 2 {
		t.Fatalf("samples = %d", len(first))
	}
	time.Sleep(20 * time.Millisecond)
	second, _ := h.Usage(context.Background())
	for i, s := range second {
		if s.GetCpuTimeNs() < first[i].GetCpuTimeNs() || !s.GetMemoryUsedKnown() || s.GetMemoryUsedBytes() > s.GetMemoryTotalBytes() {
			t.Fatalf("sample %d: %v then %v", i, first[i], s)
		}
	}
	// Stopping a VM drops its sample.
	_ = h.StopVM(context.Background(), first[0].GetVmUuid(), true)
	third, _ := h.Usage(context.Background())
	if len(third) != 1 {
		t.Fatalf("after stop: %d", len(third))
	}
	if reg, _ := h.Registration(context.Background()); !reg.GetCapabilities().GetDomain().GetUefi() {
		t.Fatal("fake reports no domain capabilities")
	}
}

func TestFakeResources(t *testing.T) {
	h := fake.New(fake.Config{AgentID: "a", HostUUID: "h", Hostname: "n", VMs: 3})
	res, err := h.Resources(context.Background())
	if err != nil || len(res.GetNetworks()) != 2 || len(res.GetPools()) != 2 {
		t.Fatalf("res=%v err=%v", res, err)
	}
	if p := res.GetPools()[0]; p.GetVolumeCount() != 3 || p.GetAllocationBytes()+p.GetAvailableBytes() != p.GetCapacityBytes() {
		t.Fatalf("pool = %v", p)
	}
}

func TestFakeReportsVMSettings(t *testing.T) {
	h := newHV(3)
	vms, _ := h.ListVMs(context.Background())
	if !vms[0].GetAutostart() || !vms[0].GetPersistent() || vms[0].GetSnapshotCount() != 2 || vms[1].GetAutostart() {
		t.Fatalf("settings = %v %v", vms[0], vms[1])
	}
	if vms[1].GetState() == agentv1.Vm_STATE_RUNNING && (vms[1].GetInactiveXml() == "" || vms[1].GetInactiveXml() == vms[1].GetXml()) {
		t.Fatalf("no pending change on %v", vms[1].GetName())
	}
	snaps, err := h.VMSnapshots(context.Background(), vms[0].GetUuid())
	if err != nil || len(snaps.GetSnapshots()) != 2 || snaps.GetSnapshots()[1].GetParent() != "snap-1" || !snaps.GetSnapshots()[1].GetCurrent() {
		t.Fatalf("snaps = %v err=%v", snaps, err)
	}
	if _, err := h.VMSnapshots(context.Background(), "nope"); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
}

func TestFakeReportsTopologyAndAssignability(t *testing.T) {
	res, err := newHV(1).Resources(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	top := res.GetTopology()
	if len(top.GetNumaCells()) != 2 || len(top.GetHugepages()) != 2 || len(top.GetNumaCells()[0].GetHugepages()) != 2 {
		t.Fatalf("topology = %v", top)
	}
	var no, yes int
	for _, d := range res.GetDevices() {
		switch {
		case d.Assignable != nil && !*d.Assignable && d.GetAssignableReason() != "":
			no++
		case d.Assignable != nil && *d.Assignable:
			yes++
		}
	}
	if no == 0 || yes == 0 {
		t.Fatalf("assignable: %d no, %d yes", no, yes)
	}
	n := res.GetNetworks()[0]
	if n.GetDhcpStart() == "" || len(n.GetLeases()) == 0 || len(n.GetStaticHosts()) == 0 {
		t.Fatalf("network = %v", n)
	}
}
