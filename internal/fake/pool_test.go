package fake_test

import (
	"context"
	"errors"
	"testing"

	"github.com/virtmm/svmm-agent/internal/domainxml"
	"github.com/virtmm/svmm-agent/internal/fake"
	"github.com/virtmm/svmm-agent/internal/hypervisor"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

func TestFakePools(t *testing.T) {
	ctx := context.Background()
	h := fake.New(fake.Config{HostUUID: "h1", VMs: 1})
	pool := func(name string) *agentv1.HostResources_StoragePool {
		res, _ := h.Resources(ctx)
		for _, p := range res.GetPools() {
			if p.GetName() == name {
				return p
			}
		}
		return nil
	}
	cmd := &agentv1.CreatePoolCommand{Name: "extra", Type: agentv1.CreatePoolCommand_TYPE_DIR, TargetPath: "/srv/x", Autostart: true}
	if err := h.CreatePool(ctx, cmd); err != nil {
		t.Fatal(err)
	}
	if p := pool("extra"); p == nil || p.GetActive() || !p.GetAutostart() || p.GetPath() != "/srv/x" {
		t.Fatalf("pool = %v", p)
	}
	if err := h.CreatePool(ctx, cmd); !errors.Is(err, domainxml.ErrInvalidSpec) {
		t.Fatalf("duplicate = %v", err)
	}
	if err := h.CreatePool(ctx, &agentv1.CreatePoolCommand{Name: "default", Type: cmd.Type, TargetPath: "/x"}); !errors.Is(err, domainxml.ErrInvalidSpec) {
		t.Fatalf("built-in name = %v", err)
	}
	if err := h.CreatePool(ctx, &agentv1.CreatePoolCommand{}); !errors.Is(err, domainxml.ErrInvalidSpec) {
		t.Fatalf("invalid = %v", err)
	}
	do := func(a agentv1.PoolActionCommand_Action) error { return h.PoolAction(ctx, "extra", a, false) }
	if err := do(agentv1.PoolActionCommand_ACTION_REFRESH); !errors.Is(err, hypervisor.ErrInvalidState) {
		t.Fatalf("refresh inactive = %v", err)
	}
	_ = do(agentv1.PoolActionCommand_ACTION_START)
	if err := do(agentv1.PoolActionCommand_ACTION_REFRESH); err != nil || !pool("extra").GetActive() {
		t.Fatalf("start/refresh: %v", err)
	}
	_ = do(agentv1.PoolActionCommand_ACTION_AUTOSTART_OFF)
	_ = do(agentv1.PoolActionCommand_ACTION_AUTOSTART_ON)
	_ = do(agentv1.PoolActionCommand_ACTION_STOP)
	if p := pool("extra"); p.GetActive() || !p.GetAutostart() {
		t.Fatalf("pool = %v", p)
	}
	if err := do(agentv1.PoolActionCommand_ACTION_UNSPECIFIED); !errors.Is(err, hypervisor.ErrUnsupported) {
		t.Fatalf("unknown = %v", err)
	}
	_ = do(agentv1.PoolActionCommand_ACTION_DELETE)
	if pool("extra") != nil {
		t.Fatal("pool not deleted")
	}
	if err := do(agentv1.PoolActionCommand_ACTION_START); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Fatalf("gone = %v", err)
	}
	if err := h.PoolAction(ctx, "default", agentv1.PoolActionCommand_ACTION_DELETE, false); !errors.Is(err, hypervisor.ErrInvalidState) {
		t.Fatalf("built-in delete = %v", err)
	}
	if err := h.PoolAction(ctx, "iso", agentv1.PoolActionCommand_ACTION_START, false); err != nil {
		t.Fatalf("built-in start = %v", err)
	}
}

func TestFakeChangeInterface(t *testing.T) {
	ctx := context.Background()
	h := fake.New(fake.Config{HostUUID: "h1", VMs: 1})
	vms, _ := h.ListVMs(ctx)
	uuid := vms[0].GetUuid()
	add := &agentv1.ChangeInterfaceCommand{VmUuid: uuid, Op: agentv1.ChangeInterfaceCommand_OP_ADD, Type: "network", Source: "default"}
	if err := h.ChangeInterface(ctx, add); err != nil {
		t.Fatal(err)
	}
	add.Type = "tap"
	if err := h.ChangeInterface(ctx, add); !errors.Is(err, domainxml.ErrInvalidSpec) {
		t.Fatalf("bad type = %v", err)
	}
	rm := &agentv1.ChangeInterfaceCommand{VmUuid: uuid, Op: agentv1.ChangeInterfaceCommand_OP_REMOVE}
	if err := h.ChangeInterface(ctx, rm); err != nil {
		t.Fatal(err)
	}
	rm.VmUuid = "nope"
	if err := h.ChangeInterface(ctx, rm); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Fatalf("unknown VM = %v", err)
	}
}

func TestFakeChangeDiskFilesystemAndVolume(t *testing.T) {
	ctx := context.Background()
	h := fake.New(fake.Config{HostUUID: "h1", VMs: 1})
	vms, _ := h.ListVMs(ctx)
	uuid := vms[0].GetUuid()

	add := &agentv1.ChangeDiskCommand{VmUuid: uuid, Op: agentv1.ChangeDiskCommand_OP_ADD, Pool: "default", Volume: "d.qcow2", SizeBytes: 1 << 30}
	if err := h.ChangeDisk(ctx, add); err != nil {
		t.Fatal(err)
	}
	if err := h.ChangeDisk(ctx, add); !errors.Is(err, hypervisor.ErrAlreadyExists) {
		t.Fatalf("duplicate volume = %v", err)
	}
	for name, cmd := range map[string]*agentv1.ChangeDiskCommand{
		"nothing":   {VmUuid: uuid, Op: agentv1.ChangeDiskCommand_OP_ADD},
		"bad cache": {VmUuid: uuid, Op: agentv1.ChangeDiskCommand_OP_ADD, Path: "/x", Cache: "x"},
		"bad dev":   {VmUuid: uuid, Op: agentv1.ChangeDiskCommand_OP_REMOVE, Target: "!"},
		"no vm":     {VmUuid: "nope", Op: agentv1.ChangeDiskCommand_OP_REMOVE, Target: "vda"},
	} {
		if err := h.ChangeDisk(ctx, cmd); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if err := h.ChangeDisk(ctx, &agentv1.ChangeDiskCommand{VmUuid: uuid, Op: agentv1.ChangeDiskCommand_OP_EDIT, Target: "vda"}); err != nil {
		t.Fatal(err)
	}

	fs := &agentv1.ChangeFilesystemCommand{VmUuid: uuid, Op: agentv1.ChangeFilesystemCommand_OP_ADD, SourceDir: "/srv", Target: "data"}
	if err := h.ChangeFilesystem(ctx, fs); err != nil {
		t.Fatal(err)
	}
	fs.Op = agentv1.ChangeFilesystemCommand_OP_REMOVE
	if err := h.ChangeFilesystem(ctx, fs); err != nil {
		t.Fatal(err)
	}
	fs.Target = "a b"
	if err := h.ChangeFilesystem(ctx, fs); !errors.Is(err, domainxml.ErrInvalidSpec) {
		t.Fatalf("bad tag = %v", err)
	}
	fs.VmUuid = "nope"
	if err := h.ChangeFilesystem(ctx, fs); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Fatalf("no vm = %v", err)
	}
	fs.VmUuid, fs.Op, fs.Target, fs.SourceDir = uuid, agentv1.ChangeFilesystemCommand_OP_ADD, "t", "rel"
	if err := h.ChangeFilesystem(ctx, fs); !errors.Is(err, domainxml.ErrInvalidSpec) {
		t.Fatalf("relative dir = %v", err)
	}

	vol := func(op agentv1.ChangeVolumeCommand_Op, pool, name string, size uint64) *agentv1.ChangeVolumeCommand {
		return &agentv1.ChangeVolumeCommand{Op: op, Pool: pool, Name: name, CapacityBytes: size}
	}
	p, err := h.ChangeVolume(ctx, vol(agentv1.ChangeVolumeCommand_OP_CREATE, "default", "n.qcow2", 1<<20))
	if err != nil || p != "/var/lib/libvirt/images/n.qcow2" {
		t.Fatalf("create %q %v", p, err)
	}
	back := vol(agentv1.ChangeVolumeCommand_OP_CREATE, "default", "o.qcow2", 1<<20)
	back.Backing = "n.qcow2"
	if _, err := h.ChangeVolume(ctx, back); err != nil {
		t.Fatal(err)
	}
	back.Name, back.Backing = "p.qcow2", "zz"
	if _, err := h.ChangeVolume(ctx, back); !errors.Is(err, domainxml.ErrInvalidSpec) {
		t.Fatalf("missing backing = %v", err)
	}
	if _, err := h.ChangeVolume(ctx, vol(agentv1.ChangeVolumeCommand_OP_RESIZE, "default", "n.qcow2", 2<<20)); err != nil {
		t.Fatal(err)
	}
	if _, err := h.ChangeVolume(ctx, vol(agentv1.ChangeVolumeCommand_OP_RESIZE, "default", "n.qcow2", 1)); !errors.Is(err, domainxml.ErrInvalidSpec) {
		t.Fatalf("shrink = %v", err)
	}
	if _, err := h.ChangeVolume(ctx, vol(agentv1.ChangeVolumeCommand_OP_RESIZE, "default", "zz", 1)); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Fatalf("resize unknown = %v", err)
	}
	clone := vol(agentv1.ChangeVolumeCommand_OP_CLONE, "default", "n.qcow2", 0)
	clone.NewName, clone.NewPool = "c", "iso"
	if p, err := h.ChangeVolume(ctx, clone); err != nil || p != "/isos/c" {
		t.Fatalf("clone %q %v", p, err)
	}
	if _, err := h.ChangeVolume(ctx, clone); !errors.Is(err, hypervisor.ErrAlreadyExists) {
		t.Fatalf("clone twice = %v", err)
	}
	clone.NewPool = "nope"
	if _, err := h.ChangeVolume(ctx, clone); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Fatalf("clone to unknown pool = %v", err)
	}
	clone.Name = "zz"
	if _, err := h.ChangeVolume(ctx, clone); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Fatalf("clone unknown = %v", err)
	}
	if _, err := h.ChangeVolume(ctx, vol(agentv1.ChangeVolumeCommand_OP_CREATE, "nope", "x", 1)); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Fatalf("unknown pool = %v", err)
	}
	if _, err := h.ChangeVolume(ctx, vol(agentv1.ChangeVolumeCommand_OP_CREATE, "default", "a b", 1)); !errors.Is(err, domainxml.ErrInvalidSpec) {
		t.Fatalf("bad name = %v", err)
	}
	if _, err := h.ChangeVolume(ctx, vol(agentv1.ChangeVolumeCommand_OP_UNSPECIFIED, "default", "n.qcow2", 1)); !errors.Is(err, hypervisor.ErrUnsupported) {
		t.Fatalf("unspecified = %v", err)
	}

	// An NFS pool reports where it comes from.
	if err := h.CreatePool(ctx, &agentv1.CreatePoolCommand{Name: "nfs", Type: agentv1.CreatePoolCommand_TYPE_NETFS, TargetPath: "/mnt/n", SourceHost: "nas", SourceDir: "/export"}); err != nil {
		t.Fatal(err)
	}
	res, _ := h.Resources(ctx)
	found := false
	for _, p := range res.GetPools() {
		if p.GetName() == "nfs" {
			found = p.GetSource() == "nas:/export"
		}
	}
	if !found {
		t.Fatal("nfs pool has no source")
	}
}
