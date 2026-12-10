package fake_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/virtmm/svmm-agent/internal/fake"
	"github.com/virtmm/svmm-agent/internal/hypervisor"
	"github.com/virtmm/svmm-agent/internal/progress"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

// VMs of newHV(6): 0 runs with two snapshots, 1 runs, 2 is shut off with a raw disk, 3 runs,
// 4 runs, 5 is shut off.
func vmID(i int) string { return "h1-a1-vm-" + string(rune('0'+i)) }

func snapNames(t *testing.T, h *fake.Hypervisor, uuid string) []string {
	t.Helper()
	s, err := h.VMSnapshots(context.Background(), uuid)
	if err != nil {
		t.Fatal(err)
	}
	vm, _ := h.GetVM(context.Background(), uuid)
	if int(vm.GetSnapshotCount()) != len(s.GetSnapshots()) {
		t.Fatalf("snapshot_count %d but %d listed", vm.GetSnapshotCount(), len(s.GetSnapshots()))
	}
	var names []string
	for _, sn := range s.GetSnapshots() {
		names = append(names, sn.GetName())
	}
	return names
}

func TestFakeRegistrationHasACPUVendor(t *testing.T) {
	reg, _ := newHV(0).Registration(context.Background())
	if reg.GetHost().GetCpuVendor() != "Fake" {
		t.Fatalf("vendor = %q", reg.GetHost().GetCpuVendor())
	}
}

func TestFakeVMDisks(t *testing.T) {
	h := newHV(4)
	for i, want := range []string{`type="qcow2"`, `type="qcow2"`, `type="raw"`, `type="qcow2"`} {
		vm, _ := h.GetVM(context.Background(), vmID(i))
		if !strings.Contains(vm.GetXml(), want) {
			t.Errorf("vm %d: %s", i, vm.GetXml())
		}
	}
}

func TestFakeSetAutostart(t *testing.T) {
	ctx := context.Background()
	h := newHV(2)
	if err := h.SetAutostart(ctx, vmID(1), true); err != nil {
		t.Fatal(err)
	}
	if vm, _ := h.GetVM(ctx, vmID(1)); !vm.GetAutostart() {
		t.Fatal("autostart not set")
	}
	if err := h.SetAutostart(ctx, "nope", true); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Fatalf("unknown VM: %v", err)
	}
	// Undefining a running VM leaves a transient one, which cannot carry the flag.
	if err := h.UndefineVM(ctx, &agentv1.UndefineVmCommand{VmUuid: vmID(1), RemoveSnapshotMetadata: true}); err != nil {
		t.Fatal(err)
	}
	if err := h.SetAutostart(ctx, vmID(1), false); !errors.Is(err, hypervisor.ErrInvalidState) {
		t.Fatalf("transient VM: %v", err)
	}
}

func TestFakeUndefineVM(t *testing.T) {
	ctx := context.Background()
	h := newHV(6)
	cmd := func(uuid string) *agentv1.UndefineVmCommand {
		return &agentv1.UndefineVmCommand{VmUuid: uuid, RemoveSnapshotMetadata: true}
	}
	if err := h.UndefineVM(ctx, &agentv1.UndefineVmCommand{VmUuid: "nope"}); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Fatalf("unknown VM: %v", err)
	}
	// Running with require_shutoff: refused, and nothing changed.
	c := cmd(vmID(1))
	c.RequireShutoff = true
	if err := h.UndefineVM(ctx, c); !errors.Is(err, hypervisor.ErrInvalidState) {
		t.Fatalf("running: %v", err)
	}
	// Snapshots stand in the way unless their metadata goes too.
	stopped := &agentv1.UndefineVmCommand{VmUuid: vmID(0)}
	if err := h.StopVM(ctx, vmID(0), true); err != nil {
		t.Fatal(err)
	}
	if err := h.UndefineVM(ctx, stopped); !errors.Is(err, hypervisor.ErrInvalidState) || !strings.Contains(err.Error(), "2 snapshots") {
		t.Fatalf("snapshots: %v", err)
	}
	if err := h.UndefineVM(ctx, cmd(vmID(0))); err != nil {
		t.Fatal(err)
	}
	if _, err := h.GetVM(ctx, vmID(0)); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Fatalf("shut off VM is still there: %v", err)
	}
	if vms, _ := h.ListVMs(ctx); len(vms) != 5 {
		t.Fatalf("%d VMs listed", len(vms))
	}
	// A running VM stays, as a transient one.
	if err := h.UndefineVM(ctx, cmd(vmID(3))); err != nil {
		t.Fatal(err)
	}
	if vm, err := h.GetVM(ctx, vmID(3)); err != nil || vm.GetPersistent() {
		t.Fatalf("running VM after undefine: %v %v", vm, err)
	}
}

func TestFakeCreateSnapshot(t *testing.T) {
	var steps []string
	ctx := progress.WithReporter(context.Background(), func(u progress.Update) {
		if u.Percent != -1 {
			t.Errorf("update %v has a percentage", u)
		}
		steps = append(steps, u.Message)
	})
	h := newHV(6)

	// Running VM, internal, with memory: a child of the current snapshot.
	name, err := h.CreateSnapshot(ctx, &agentv1.CreateSnapshotCommand{VmUuid: vmID(0), Name: "live", Description: "d", Memory: true, Quiesce: true})
	if err != nil || name != "live" {
		t.Fatalf("name %q err %v", name, err)
	}
	if strings.Join(steps, ",") != "Freezing,Taking snapshot,Done" {
		t.Fatalf("steps = %v", steps)
	}
	s, _ := h.VMSnapshots(ctx, vmID(0))
	last := s.GetSnapshots()[2]
	if last.GetName() != "live" || last.GetParent() != "snap-2" || !last.GetCurrent() || !last.GetMemory() || last.GetKind() != "internal" || s.GetSnapshots()[1].GetCurrent() {
		t.Fatalf("snapshots = %v", s.GetSnapshots())
	}
	if got := snapNames(t, h, vmID(0)); len(got) != 3 {
		t.Fatalf("names = %v", got)
	}

	// No name: one is made up. Stopped VM, qcow2... VM 5 is shut off with a qcow2 disk.
	name, err = h.CreateSnapshot(ctx, &agentv1.CreateSnapshotCommand{VmUuid: vmID(5)})
	if err != nil || !strings.HasPrefix(name, "snap-") {
		t.Fatalf("generated %q %v", name, err)
	}

	// External: disk-only, marked as such.
	if _, err := h.CreateSnapshot(ctx, &agentv1.CreateSnapshotCommand{VmUuid: vmID(2), Name: "ext", Kind: agentv1.CreateSnapshotCommand_KIND_EXTERNAL}); err != nil {
		t.Fatal(err)
	}
	if s, _ := h.VMSnapshots(ctx, vmID(2)); s.GetSnapshots()[0].GetKind() != "external" || s.GetSnapshots()[0].GetMemory() {
		t.Fatalf("external = %v", s.GetSnapshots())
	}
	// Running + external: a disk snapshot of the running VM.
	if _, err := h.CreateSnapshot(ctx, &agentv1.CreateSnapshotCommand{VmUuid: vmID(1), Name: "e", Kind: agentv1.CreateSnapshotCommand_KIND_EXTERNAL}); err != nil {
		t.Fatal(err)
	}
	if s, _ := h.VMSnapshots(ctx, vmID(1)); s.GetSnapshots()[0].GetState() != "disk-snapshot" {
		t.Fatalf("state = %v", s.GetSnapshots()[0])
	}
}

func TestFakeCreateSnapshotRefusals(t *testing.T) {
	ctx := context.Background()
	h := newHV(6)
	ext := agentv1.CreateSnapshotCommand_KIND_EXTERNAL
	cases := []struct {
		name string
		cmd  *agentv1.CreateSnapshotCommand
		want error
		text string
	}{
		{"unknown VM", &agentv1.CreateSnapshotCommand{VmUuid: "nope"}, hypervisor.ErrNotFound, ""},
		{"memory of a stopped VM", &agentv1.CreateSnapshotCommand{VmUuid: vmID(5), Memory: true}, hypervisor.ErrInvalidState, "running"},
		{"quiesce of a stopped VM", &agentv1.CreateSnapshotCommand{VmUuid: vmID(5), Quiesce: true}, hypervisor.ErrInvalidState, "running"},
		{"external with memory", &agentv1.CreateSnapshotCommand{VmUuid: vmID(1), Kind: ext, Memory: true}, hypervisor.ErrUnsupported, "memory"},
		{"internal of a running VM without memory", &agentv1.CreateSnapshotCommand{VmUuid: vmID(1)}, hypervisor.ErrInvalidState, "memory"},
		{"internal on a raw disk", &agentv1.CreateSnapshotCommand{VmUuid: vmID(2), Name: "x"}, hypervisor.ErrInvalidState, "qcow2"},
		{"duplicate name", &agentv1.CreateSnapshotCommand{VmUuid: vmID(0), Name: "snap-1", Memory: true}, hypervisor.ErrAlreadyExists, "snap-1"},
	}
	for _, tc := range cases {
		_, err := h.CreateSnapshot(ctx, tc.cmd)
		if !errors.Is(err, tc.want) || !strings.Contains(err.Error(), tc.text) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
	if got := snapNames(t, h, vmID(0)); len(got) != 2 {
		t.Fatalf("a refused snapshot was kept: %v", got)
	}
}

func TestFakeRevertSnapshot(t *testing.T) {
	ctx := context.Background()
	h := newHV(6)
	if err := h.RevertSnapshot(ctx, &agentv1.RevertSnapshotCommand{VmUuid: "nope", Name: "x"}); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Fatalf("unknown VM: %v", err)
	}
	if err := h.RevertSnapshot(ctx, &agentv1.RevertSnapshotCommand{VmUuid: vmID(0), Name: "nope"}); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Fatalf("unknown snapshot: %v", err)
	}
	// Without start the VM is as the snapshot says: shut off (no memory).
	if err := h.RevertSnapshot(ctx, &agentv1.RevertSnapshotCommand{VmUuid: vmID(0), Name: "snap-1"}); err != nil {
		t.Fatal(err)
	}
	if vm, _ := h.GetVM(ctx, vmID(0)); vm.GetState() != agentv1.Vm_STATE_SHUTOFF {
		t.Fatalf("state = %v", vm.GetState())
	}
	if s, _ := h.VMSnapshots(ctx, vmID(0)); !s.GetSnapshots()[0].GetCurrent() || s.GetSnapshots()[1].GetCurrent() {
		t.Fatalf("current = %v", s.GetSnapshots())
	}
	if err := h.RevertSnapshot(ctx, &agentv1.RevertSnapshotCommand{VmUuid: vmID(0), Name: "snap-2", Start: true}); err != nil {
		t.Fatal(err)
	}
	if vm, _ := h.GetVM(ctx, vmID(0)); vm.GetState() != agentv1.Vm_STATE_RUNNING {
		t.Fatalf("state = %v", vm.GetState())
	}
	// A snapshot with memory comes back running.
	if _, err := h.CreateSnapshot(ctx, &agentv1.CreateSnapshotCommand{VmUuid: vmID(1), Name: "m", Memory: true}); err != nil {
		t.Fatal(err)
	}
	_ = h.StopVM(ctx, vmID(1), true)
	if err := h.RevertSnapshot(ctx, &agentv1.RevertSnapshotCommand{VmUuid: vmID(1), Name: "m"}); err != nil {
		t.Fatal(err)
	}
	if vm, _ := h.GetVM(ctx, vmID(1)); vm.GetState() != agentv1.Vm_STATE_RUNNING {
		t.Fatalf("state = %v", vm.GetState())
	}

	// External snapshots cannot be reverted to yet.
	if _, err := h.CreateSnapshot(ctx, &agentv1.CreateSnapshotCommand{VmUuid: vmID(2), Name: "ext", Kind: agentv1.CreateSnapshotCommand_KIND_EXTERNAL}); err != nil {
		t.Fatal(err)
	}
	err := h.RevertSnapshot(ctx, &agentv1.RevertSnapshotCommand{VmUuid: vmID(2), Name: "ext"})
	if !errors.Is(err, hypervisor.ErrUnsupported) || !strings.Contains(err.Error(), "revert of external snapshots is not supported yet") {
		t.Fatalf("external: %v", err)
	}
}

func TestFakeDeleteSnapshot(t *testing.T) {
	ctx := context.Background()
	h := newHV(6)
	del := func(uuid, name string, f func(*agentv1.DeleteSnapshotCommand)) error {
		c := &agentv1.DeleteSnapshotCommand{VmUuid: uuid, Name: name}
		if f != nil {
			f(c)
		}
		return h.DeleteSnapshot(ctx, c)
	}
	if err := del("nope", "x", nil); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Fatalf("unknown VM: %v", err)
	}
	if err := del(vmID(0), "x", nil); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Fatalf("unknown snapshot: %v", err)
	}
	// snap-1 has a child: refused without a flag, and nothing changed.
	if err := del(vmID(0), "snap-1", nil); !errors.Is(err, hypervisor.ErrInvalidState) || !strings.Contains(err.Error(), "children") {
		t.Fatalf("children: %v", err)
	}
	if len(snapNames(t, h, vmID(0))) != 2 {
		t.Fatal("the refused delete removed something")
	}
	// Children only: snap-2 goes, snap-1 stays and becomes current.
	if err := del(vmID(0), "snap-1", func(c *agentv1.DeleteSnapshotCommand) { c.ChildrenOnly = true }); err != nil {
		t.Fatal(err)
	}
	if got := snapNames(t, h, vmID(0)); len(got) != 1 || got[0] != "snap-1" {
		t.Fatalf("names = %v", got)
	}
	if s, _ := h.VMSnapshots(ctx, vmID(0)); !s.GetSnapshots()[0].GetCurrent() {
		t.Fatalf("current = %v", s.GetSnapshots())
	}
	if err := del(vmID(0), "snap-1", nil); err != nil {
		t.Fatal(err)
	}
	if len(snapNames(t, h, vmID(0))) != 0 {
		t.Fatal("snap-1 is still there")
	}

	// A chain a > b > c: metadata only moves c up; with children takes the rest.
	for _, n := range []string{"a", "b", "c"} {
		if _, err := h.CreateSnapshot(ctx, &agentv1.CreateSnapshotCommand{VmUuid: vmID(5), Name: n}); err != nil {
			t.Fatal(err)
		}
	}
	if err := del(vmID(5), "b", func(c *agentv1.DeleteSnapshotCommand) { c.MetadataOnly = true }); err != nil {
		t.Fatal(err)
	}
	s, _ := h.VMSnapshots(ctx, vmID(5))
	if len(s.GetSnapshots()) != 2 || s.GetSnapshots()[1].GetName() != "c" || s.GetSnapshots()[1].GetParent() != "a" || !s.GetSnapshots()[1].GetCurrent() {
		t.Fatalf("after metadata only: %v", s.GetSnapshots())
	}
	if err := del(vmID(5), "a", func(c *agentv1.DeleteSnapshotCommand) { c.WithChildren = true }); err != nil {
		t.Fatal(err)
	}
	if len(snapNames(t, h, vmID(5))) != 0 {
		t.Fatal("with_children left something")
	}

	// Deleting the current leaf makes its parent current.
	for _, n := range []string{"p", "q"} {
		if _, err := h.CreateSnapshot(ctx, &agentv1.CreateSnapshotCommand{VmUuid: vmID(5), Name: n}); err != nil {
			t.Fatal(err)
		}
	}
	if err := del(vmID(5), "q", nil); err != nil {
		t.Fatal(err)
	}
	if s, _ := h.VMSnapshots(ctx, vmID(5)); len(s.GetSnapshots()) != 1 || !s.GetSnapshots()[0].GetCurrent() {
		t.Fatalf("after leaf delete: %v", s.GetSnapshots())
	}

	// External: only the metadata may go.
	if _, err := h.CreateSnapshot(ctx, &agentv1.CreateSnapshotCommand{VmUuid: vmID(2), Name: "ext", Kind: agentv1.CreateSnapshotCommand_KIND_EXTERNAL}); err != nil {
		t.Fatal(err)
	}
	err := del(vmID(2), "ext", nil)
	if !errors.Is(err, hypervisor.ErrUnsupported) || !strings.Contains(err.Error(), "deleting an external snapshot needs a merge that is not supported yet") {
		t.Fatalf("external: %v", err)
	}
	if err := del(vmID(2), "ext", func(c *agentv1.DeleteSnapshotCommand) { c.MetadataOnly = true }); err != nil {
		t.Fatal(err)
	}
}
