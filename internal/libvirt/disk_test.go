package libvirt_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	lv "libvirt.org/go/libvirt"

	"github.com/virtmm/svmm-agent/internal/domainxml"
	"github.com/virtmm/svmm-agent/internal/hypervisor"
	"github.com/virtmm/svmm-agent/internal/libvirt"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

func (d fakeDomain) BlockResize(path string, size uint64) error {
	if d.conn != nil {
		d.conn.resized = append(d.conn.resized, path)
	}
	return d.conn.resizeErr
}

func (c *fakeConn) CreateBackedVolume(pool, name, format string, capacity uint64, backing string) (string, error) {
	c.backed = append(c.backed, pool+"/"+name+"<-"+backing)
	return "/pool/" + name, nil
}

func (c *fakeConn) ResizeVolume(pool, name string, capacity uint64) error {
	c.grown = append(c.grown, pool+"/"+name)
	return nil
}

func (c *fakeConn) CloneVolume(pool, name, newPool, newName, format string) (string, error) {
	c.cloned = append(c.cloned, pool+"/"+name+"->"+newPool+"/"+newName+":"+format)
	return "/pool2/" + newName, nil
}

const disksXML = `<domain><devices>
<disk type="file" device="disk"><driver name="qemu" type="qcow2" cache="none"/><source file="/pool/a.qcow2"/><target dev="vda" bus="virtio"/><address type="pci" slot="0x05"/></disk>
<disk type="file" device="disk"><driver name="qemu" type="raw"/><source file="/pool/b.img"/><target dev="vdb" bus="virtio"/></disk>
<disk type="file" device="cdrom"><driver name="qemu" type="raw"/><target dev="sda" bus="sata"/><readonly/></disk>
</devices></domain>`

func diskHV(state lv.DomainState) (*libvirt.Hypervisor, *fakeConn) {
	hv, c := newHV(state)
	c.dom.configXML = disksXML
	c.poolVols = map[string][]libvirt.VolumeInfo{"default": {
		{Name: "data.qcow2", Path: "/pool/data.qcow2", Format: "qcow2", Capacity: 10},
	}}
	c.poolInfos = []libvirt.PoolInfo{dirPoolInfo("default", "/pool")}
	return hv, c
}

// dirPoolInfo is an active directory pool of the host, as ListStoragePools describes it.
func dirPoolInfo(name, dir string) libvirt.PoolInfo {
	return libvirt.PoolInfo{Name: name, Active: true, Available: 1 << 40,
		XML: `<pool type="dir"><name>` + name + `</name><target><path>` + dir + `</path></target></pool>`}
}

func TestAddDisk(t *testing.T) {
	ctx := context.Background()
	hv, c := diskHV(lv.DOMAIN_RUNNING)
	// A new volume: the next free virtio name, applied live.
	err := hv.ChangeDisk(ctx, &agentv1.ChangeDiskCommand{VmUuid: "vm-1", Op: agentv1.ChangeDiskCommand_OP_ADD,
		Pool: "default", Volume: "new.qcow2", SizeBytes: 1 << 30, Cache: "none", Discard: "unmap"})
	if err != nil {
		t.Fatal(err)
	}
	if len(c.volumes) != 1 || c.volumes[0] != "default/new.qcow2:qcow2" {
		t.Fatalf("volumes %v", c.volumes)
	}
	x := c.attached[0]
	for _, w := range []string{`dev="vdc"`, `bus="virtio"`, `/pool/new.qcow2`, `discard="unmap"`} {
		if !strings.Contains(x, w) {
			t.Errorf("missing %s in %s", w, x)
		}
	}
	if !c.devLive[0] {
		t.Error("not applied live")
	}

	// An existing volume, on sata (the cdrom has sda), and a block device path.
	if err := hv.ChangeDisk(ctx, &agentv1.ChangeDiskCommand{VmUuid: "vm-1", Op: agentv1.ChangeDiskCommand_OP_ADD,
		Pool: "default", Volume: "data.qcow2", Bus: "sata", Readonly: proto_bool(true)}); err != nil {
		t.Fatal(err)
	}
	if x := c.attached[1]; !strings.Contains(x, `dev="sdb"`) || !strings.Contains(x, "<readonly>") || !strings.Contains(x, `type="qcow2"`) {
		t.Fatalf("xml %s", x)
	}
	if err := hv.ChangeDisk(ctx, &agentv1.ChangeDiskCommand{VmUuid: "vm-1", Op: agentv1.ChangeDiskCommand_OP_ADD, Path: "/dev/sdz"}); err != nil {
		t.Fatal(err)
	}
	if x := c.attached[2]; !strings.Contains(x, `type="block"`) || !strings.Contains(x, `type="raw"`) {
		t.Fatalf("xml %s", x)
	}
	if err := hv.ChangeDisk(ctx, &agentv1.ChangeDiskCommand{VmUuid: "vm-1", Op: agentv1.ChangeDiskCommand_OP_ADD, Path: "/pool/x.qcow2"}); err != nil || !strings.Contains(c.attached[3], `type="qcow2"`) {
		t.Fatalf("%v %v", err, c.attached)
	}
}

func proto_bool(b bool) *bool { return &b }

func TestAddDiskRefusals(t *testing.T) {
	ctx := context.Background()
	hv, c := diskHV(lv.DOMAIN_SHUTOFF)
	add := func(cmd *agentv1.ChangeDiskCommand) error {
		cmd.VmUuid, cmd.Op = "vm-1", agentv1.ChangeDiskCommand_OP_ADD
		return hv.ChangeDisk(ctx, cmd)
	}
	for name, cmd := range map[string]*agentv1.ChangeDiskCommand{
		"nothing":    {},
		"both":       {Path: "/a", Pool: "default", Volume: "v"},
		"bad cache":  {Path: "/a", Cache: "x"},
		"bad bus":    {Path: "/a", Bus: "ide"},
		"bad name":   {Pool: "default", Volume: "a b", SizeBytes: 1},
		"bad format": {Pool: "default", Volume: "v", SizeBytes: 1, Format: "a b"},
		"relative":   {Path: "a"},
	} {
		if err := add(cmd); !errors.Is(err, domainxml.ErrInvalidSpec) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := add(&agentv1.ChangeDiskCommand{Pool: "none", Volume: "v"}); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Errorf("unknown pool: %v", err)
	}
	if err := add(&agentv1.ChangeDiskCommand{Pool: "default", Volume: "nope"}); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Errorf("unknown volume: %v", err)
	}
	if err := add(&agentv1.ChangeDiskCommand{Pool: "default", Volume: "data.qcow2", SizeBytes: 5}); !errors.Is(err, hypervisor.ErrAlreadyExists) {
		t.Errorf("existing: %v", err)
	}
	if len(c.attached) != 0 {
		t.Fatalf("attached %v", c.attached)
	}
	// A failed attach removes the volume made for it.
	if err := add(&agentv1.ChangeDiskCommand{Pool: "default", Volume: "v.qcow2", SizeBytes: 5, Bus: "ide"}); err == nil || len(c.deleted) != 1 {
		t.Errorf("cleanup: %v %v", err, c.deleted)
	}
}

func TestEditDisk(t *testing.T) {
	ctx := context.Background()
	hv, c := diskHV(lv.DOMAIN_RUNNING)
	err := hv.ChangeDisk(ctx, &agentv1.ChangeDiskCommand{VmUuid: "vm-1", Op: agentv1.ChangeDiskCommand_OP_EDIT, Target: "vda",
		Cache: "default", Discard: "unmap", Io: "native", Readonly: proto_bool(true), Shareable: proto_bool(true)})
	if err != nil {
		t.Fatal(err)
	}
	x := c.defined[0]
	if strings.Contains(x, "cache=") || !strings.Contains(x, `discard="unmap"`) || !strings.Contains(x, `io="native"`) ||
		!strings.Contains(x, "<readonly") || !strings.Contains(x, "<shareable") || !strings.Contains(x, `slot="0x05"`) ||
		!strings.Contains(x, `/pool/b.img`) || !strings.Contains(x, `dev="sda"`) {
		t.Fatalf("xml %s", x)
	}
	// Unset flags and options are kept.
	if err := hv.ChangeDisk(ctx, &agentv1.ChangeDiskCommand{VmUuid: "vm-1", Op: agentv1.ChangeDiskCommand_OP_EDIT, Target: "vda", Io: "threads"}); err != nil {
		t.Fatal(err)
	}
	if x := c.defined[1]; !strings.Contains(x, `cache="none"`) || !strings.Contains(x, `io="threads"`) {
		t.Fatalf("xml %s", x)
	}
	// Clearing the flags.
	_ = hv.ChangeDisk(ctx, &agentv1.ChangeDiskCommand{VmUuid: "vm-1", Op: agentv1.ChangeDiskCommand_OP_EDIT, Target: "vda", Readonly: proto_bool(false)})

	for name, cmd := range map[string]*agentv1.ChangeDiskCommand{
		"cdrom":   {Target: "sda"},
		"missing": {Target: "vdz"},
		"bad":     {Target: "vda", Cache: "x"},
	} {
		cmd.VmUuid, cmd.Op = "vm-1", agentv1.ChangeDiskCommand_OP_EDIT
		err := hv.ChangeDisk(ctx, cmd)
		if (name == "missing") != errors.Is(err, hypervisor.ErrNotFound) || err == nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	c.defineErr = errors.New("boom")
	if err := hv.ChangeDisk(ctx, &agentv1.ChangeDiskCommand{VmUuid: "vm-1", Op: agentv1.ChangeDiskCommand_OP_EDIT, Target: "vda", Io: "threads"}); err == nil {
		t.Error("define error swallowed")
	}
}

func TestRemoveDisk(t *testing.T) {
	ctx := context.Background()
	hv, c := diskHV(lv.DOMAIN_RUNNING)
	c.dom.xml = disksXML
	rm := func(target string, del bool) error {
		return hv.ChangeDisk(ctx, &agentv1.ChangeDiskCommand{VmUuid: "vm-1", Op: agentv1.ChangeDiskCommand_OP_REMOVE, Target: target, DeleteImage: del})
	}
	if err := rm("vdb", false); err != nil || len(c.detached) != 2 || !strings.Contains(c.detached[0], "/pool/b.img") || !c.devLive[0] || c.devLive[1] || len(c.removedByPath) != 0 {
		t.Fatalf("%v %v", err, c.detached)
	}
	// A running VM still has the image open: it is not deleted under it.
	if err := rm("vdb", true); !errors.Is(err, hypervisor.ErrInvalidState) || len(c.removedByPath) != 0 {
		t.Fatalf("running: %v %v", err, c.removedByPath)
	}
	hv, c = diskHV(lv.DOMAIN_SHUTOFF)
	c.dom.xml = disksXML
	if err := rm("vdb", true); err != nil || len(c.devLive) != 1 || c.devLive[0] || len(c.removedByPath) != 1 || c.removedByPath[0] != "/pool/b.img" {
		t.Fatalf("%v %v", err, c.removedByPath)
	}
	// An image another VM uses stays.
	c.others = []fakeDomain{{uuid: "vm-2", name: "other", configXML: `<domain><devices><disk type="file"><source file="/pool/a.qcow2"/><target dev="vda"/></disk></devices></domain>`}}
	if err := rm("vda", true); err != nil || len(c.removedByPath) != 1 {
		t.Fatalf("%v %v", err, c.removedByPath)
	}
	c.others = nil
	c.removeByPathOf = map[string]error{"/pool/a.qcow2": errors.New("busy")}
	if err := rm("vda", true); err == nil || !strings.Contains(err.Error(), "removed") {
		t.Fatalf("delete failure: %v", err)
	}
	if err := rm("sda", false); !errors.Is(err, domainxml.ErrInvalidSpec) {
		t.Fatalf("cdrom: %v", err)
	}
	if err := rm("vdq", false); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
	if err := hv.ChangeDisk(ctx, &agentv1.ChangeDiskCommand{VmUuid: "vm-1"}); !errors.Is(err, hypervisor.ErrUnsupported) {
		t.Fatalf("unspecified: %v", err)
	}
	if err := hv.ChangeDisk(ctx, &agentv1.ChangeDiskCommand{VmUuid: "nope", Op: agentv1.ChangeDiskCommand_OP_ADD}); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Fatalf("no vm: %v", err)
	}
}

// A guest that is paused, still booting or without an OS keeps the disk and libvirt gives no
// error. The saved definition must keep it too, so that the removal can be tried again.
func TestRemoveDeviceTheGuestKeeps(t *testing.T) {
	ctx := context.Background()
	hv, c := diskHV(lv.DOMAIN_RUNNING)
	both := strings.Replace(disksXML, "</devices>", nicsXML[strings.Index(nicsXML, "<interface"):strings.Index(nicsXML, "</devices>")]+"</devices>", 1)
	c.dom.xml, c.dom.configXML = both, both
	for name, rm := range map[string]func() error{
		"disk": func() error {
			return hv.ChangeDisk(ctx, &agentv1.ChangeDiskCommand{VmUuid: "vm-1", Op: agentv1.ChangeDiskCommand_OP_REMOVE, Target: "vdb"})
		},
		"nic": func() error {
			return hv.ChangeInterface(ctx, nicCmd(agentv1.ChangeInterfaceCommand_OP_REMOVE, "52:54:00:00:00:02"))
		},
	} {
		c.detached, c.devLive, c.guestKeeps, c.released = nil, nil, true, false
		if err := rm(); !errors.Is(err, hypervisor.ErrBusy) || len(c.devLive) != 1 || !c.devLive[0] {
			t.Errorf("%s kept: %v, live %v", name, err, c.devLive)
		}
		// The guest released it after the answer: only the saved definition is left to change.
		c.released = true
		if err := rm(); err != nil || len(c.devLive) != 2 || c.devLive[1] {
			t.Errorf("%s again: %v, live %v", name, err, c.devLive)
		}
	}
}

// The running VM can have a disk that the saved definition does not.
func TestAddDiskSkipsTheNamesOfTheRunningVM(t *testing.T) {
	hv, c := diskHV(lv.DOMAIN_RUNNING)
	c.dom.xml = strings.Replace(disksXML, `dev="vdb"`, `dev="vdc"`, 1)
	err := hv.ChangeDisk(context.Background(), &agentv1.ChangeDiskCommand{VmUuid: "vm-1", Op: agentv1.ChangeDiskCommand_OP_ADD, Path: "/pool/x.qcow2"})
	if err != nil || !strings.Contains(c.attached[0], `dev="vdd"`) {
		t.Fatalf("%v %v", err, c.attached)
	}
}

const fsDomain = `<domain><memory>1</memory><devices><disk type="file"/></devices></domain>`

func TestChangeFilesystem(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	hv, c := newHV(lv.DOMAIN_SHUTOFF)
	c.dom.configXML = fsDomain
	add := func(tag string) error {
		return hv.ChangeFilesystem(ctx, &agentv1.ChangeFilesystemCommand{VmUuid: "vm-1", Op: agentv1.ChangeFilesystemCommand_OP_ADD, SourceDir: dir, Target: tag, Readonly: true})
	}
	if err := add("data"); err != nil {
		t.Fatal(err)
	}
	x := c.defined[0]
	for _, w := range []string{`<memoryBacking><source type="memfd"/><access mode="shared"/></memoryBacking>`, `type="virtiofs"`, `<target dir="data">`, "<readonly"} {
		if !strings.Contains(x, w) {
			t.Errorf("missing %s in %s", w, x)
		}
	}

	// A second share on a VM that has the backing already; a duplicate tag is refused.
	c.dom.configXML = x
	if err := add("more"); err != nil || strings.Count(c.defined[1], "<memoryBacking>") != 1 {
		t.Fatalf("%v %s", err, c.defined)
	}
	if err := add("data"); !errors.Is(err, domainxml.ErrInvalidSpec) {
		t.Fatalf("dup: %v", err)
	}

	// Removal.
	rm := func(tag string) error {
		return hv.ChangeFilesystem(ctx, &agentv1.ChangeFilesystemCommand{VmUuid: "vm-1", Op: agentv1.ChangeFilesystemCommand_OP_REMOVE, Target: tag})
	}
	if err := rm("data"); err != nil || strings.Contains(c.defined[len(c.defined)-1], `dir="data"`) {
		t.Fatalf("%v %v", err, c.defined)
	}
	if err := rm("zzz"); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}

	// Memory backings.
	for cfg, want := range map[string]error{
		`<domain><memoryBacking><hugepages/></memoryBacking><devices></devices></domain>`:            hypervisor.ErrInvalidState,
		`<domain><memoryBacking><access mode='shared'/></memoryBacking><devices></devices></domain>`: nil,
		`<domain><memoryBacking/><devices></devices></domain>`:                                       nil,
		`<domain><memory>1</memory></domain>`:                                                        domainxml.ErrInvalidSpec,
	} {
		c.dom.configXML = cfg
		if err := add("t"); !errors.Is(err, want) || (want == nil && err != nil) {
			t.Errorf("%s: %v", cfg, err)
		}
	}
	for name, err := range map[string]error{
		"bad tag":   add("a b"),
		"unspec":    hv.ChangeFilesystem(ctx, &agentv1.ChangeFilesystemCommand{VmUuid: "vm-1", Target: "t"}),
		"no vm":     hv.ChangeFilesystem(ctx, &agentv1.ChangeFilesystemCommand{VmUuid: "x", Op: agentv1.ChangeFilesystemCommand_OP_REMOVE, Target: "t"}),
		"not a dir": hv.ChangeFilesystem(ctx, &agentv1.ChangeFilesystemCommand{VmUuid: "vm-1", Op: agentv1.ChangeFilesystemCommand_OP_ADD, SourceDir: "/nonexistent-dir", Target: "t"}),
	} {
		if err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestChangeVolume(t *testing.T) {
	ctx := context.Background()
	hv, c := diskHV(lv.DOMAIN_SHUTOFF)
	c.poolVols["other"] = []libvirt.VolumeInfo{{Name: "x", Path: "/o/x"}}
	c.poolVols["default"] = append(c.poolVols["default"], libvirt.VolumeInfo{Name: "a.qcow2", Path: "/pool/a.qcow2", Format: "qcow2", Capacity: 100})
	do := func(cmd *agentv1.ChangeVolumeCommand) (string, error) { return hv.ChangeVolume(ctx, cmd) }

	p, err := do(&agentv1.ChangeVolumeCommand{Op: agentv1.ChangeVolumeCommand_OP_CREATE, Pool: "default", Name: "n.qcow2", CapacityBytes: 5})
	if err != nil || p != "/pool/n.qcow2" || c.volumes[0] != "default/n.qcow2:qcow2" {
		t.Fatalf("create %q %v %v", p, err, c.volumes)
	}
	if p, err = do(&agentv1.ChangeVolumeCommand{Op: agentv1.ChangeVolumeCommand_OP_CREATE, Pool: "default", Name: "o.qcow2", CapacityBytes: 5, Backing: "data.qcow2"}); err != nil || c.backed[0] != "default/o.qcow2<-data.qcow2" {
		t.Fatalf("backed %q %v %v", p, err, c.backed)
	}
	for name, cmd := range map[string]*agentv1.ChangeVolumeCommand{
		"exists":       {Op: agentv1.ChangeVolumeCommand_OP_CREATE, Pool: "default", Name: "data.qcow2", CapacityBytes: 5},
		"no size":      {Op: agentv1.ChangeVolumeCommand_OP_CREATE, Pool: "default", Name: "q"},
		"raw backing":  {Op: agentv1.ChangeVolumeCommand_OP_CREATE, Pool: "default", Name: "q", CapacityBytes: 1, Format: "raw", Backing: "data.qcow2"},
		"no backing":   {Op: agentv1.ChangeVolumeCommand_OP_CREATE, Pool: "default", Name: "q", CapacityBytes: 1, Backing: "zz"},
		"bad format":   {Op: agentv1.ChangeVolumeCommand_OP_CREATE, Pool: "default", Name: "q", CapacityBytes: 1, Format: "a b"},
		"bad name":     {Op: agentv1.ChangeVolumeCommand_OP_CREATE, Pool: "default", Name: "a b", CapacityBytes: 1},
		"shrink":       {Op: agentv1.ChangeVolumeCommand_OP_RESIZE, Pool: "default", Name: "data.qcow2", CapacityBytes: 5},
		"resize none":  {Op: agentv1.ChangeVolumeCommand_OP_RESIZE, Pool: "default", Name: "zz", CapacityBytes: 50},
		"clone none":   {Op: agentv1.ChangeVolumeCommand_OP_CLONE, Pool: "default", Name: "zz", NewName: "c"},
		"clone name":   {Op: agentv1.ChangeVolumeCommand_OP_CLONE, Pool: "default", Name: "data.qcow2", NewName: "a b"},
		"clone taken":  {Op: agentv1.ChangeVolumeCommand_OP_CLONE, Pool: "default", Name: "data.qcow2", NewName: "a.qcow2"},
		"clone format": {Op: agentv1.ChangeVolumeCommand_OP_CLONE, Pool: "default", Name: "data.qcow2", NewName: "c", Format: "a b"},
		"clone pool":   {Op: agentv1.ChangeVolumeCommand_OP_CLONE, Pool: "default", Name: "data.qcow2", NewName: "c", NewPool: "nope"},
		"clone taken2": {Op: agentv1.ChangeVolumeCommand_OP_CLONE, Pool: "default", Name: "data.qcow2", NewName: "x", NewPool: "other"},
		"no pool":      {Op: agentv1.ChangeVolumeCommand_OP_CREATE, Pool: "nope", Name: "q", CapacityBytes: 1},
		"unspecified":  {Pool: "default", Name: "data.qcow2"},
		"empty":        {},
	} {
		if _, err := do(cmd); err == nil {
			t.Errorf("%s accepted", name)
		}
	}

	// Resize: through the volume when nothing runs it, equal size is a no-op.
	if _, err := do(&agentv1.ChangeVolumeCommand{Op: agentv1.ChangeVolumeCommand_OP_RESIZE, Pool: "default", Name: "data.qcow2", CapacityBytes: 50}); err != nil || len(c.grown) != 1 || len(c.resized) != 0 {
		t.Fatalf("resize %v %v %v", err, c.grown, c.resized)
	}
	if _, err := do(&agentv1.ChangeVolumeCommand{Op: agentv1.ChangeVolumeCommand_OP_RESIZE, Pool: "default", Name: "data.qcow2", CapacityBytes: 10}); err != nil || len(c.grown) != 1 {
		t.Fatalf("same size %v %v", err, c.grown)
	}
	// Clone, with the format of the source, to another pool.
	if p, err := do(&agentv1.ChangeVolumeCommand{Op: agentv1.ChangeVolumeCommand_OP_CLONE, Pool: "default", Name: "data.qcow2", NewName: "copy", NewPool: "other", Format: "raw"}); err != nil || p != "/pool2/copy" || c.cloned[0] != "default/data.qcow2->other/copy:raw" {
		t.Fatalf("clone %q %v %v", p, err, c.cloned)
	}
	if _, err := do(&agentv1.ChangeVolumeCommand{Op: agentv1.ChangeVolumeCommand_OP_CLONE, Pool: "default", Name: "data.qcow2", NewName: "copy2"}); err != nil || c.cloned[1] != "default/data.qcow2->default/copy2:qcow2" {
		t.Fatalf("clone2 %v %v", err, c.cloned)
	}
}

func TestChangeVolumeOfARunningVM(t *testing.T) {
	ctx := context.Background()
	hv, c := newHV(lv.DOMAIN_RUNNING)
	c.dom.xml = disksXML
	c.poolVols = map[string][]libvirt.VolumeInfo{"default": {{Name: "a.qcow2", Path: "/pool/a.qcow2", Format: "qcow2", Capacity: 100}}}
	c.poolInfos = []libvirt.PoolInfo{dirPoolInfo("default", "/pool")}

	// Grown online through the VM that runs it.
	if _, err := hv.ChangeVolume(ctx, &agentv1.ChangeVolumeCommand{Op: agentv1.ChangeVolumeCommand_OP_RESIZE, Pool: "default", Name: "a.qcow2", CapacityBytes: 200}); err != nil {
		t.Fatal(err)
	}
	if len(c.resized) != 1 || c.resized[0] != "/pool/a.qcow2" || len(c.grown) != 0 {
		t.Fatalf("resized %v grown %v", c.resized, c.grown)
	}
	c.resizeErr = errors.New("no")
	if _, err := hv.ChangeVolume(ctx, &agentv1.ChangeVolumeCommand{Op: agentv1.ChangeVolumeCommand_OP_RESIZE, Pool: "default", Name: "a.qcow2", CapacityBytes: 300}); err == nil {
		t.Fatal("block resize error swallowed")
	}

	// Cloning is refused while a VM writes it; a read-only attachment does not count.
	clone := &agentv1.ChangeVolumeCommand{Op: agentv1.ChangeVolumeCommand_OP_CLONE, Pool: "default", Name: "a.qcow2", NewName: "c"}
	if _, err := hv.ChangeVolume(ctx, clone); !errors.Is(err, hypervisor.ErrInUse) || len(c.cloned) != 0 {
		t.Fatalf("clone: %v %v", err, c.cloned)
	}
	c.dom.xml = strings.Replace(disksXML, `<source file="/pool/a.qcow2"/><target dev="vda" bus="virtio"/>`, `<source file="/pool/a.qcow2"/><target dev="vda" bus="virtio"/><readonly/>`, 1)
	if _, err := hv.ChangeVolume(ctx, clone); err != nil || len(c.cloned) != 1 {
		t.Fatalf("clone read-only: %v %v", err, c.cloned)
	}
}

func TestScsiDiskGetsAVirtioScsiController(t *testing.T) {
	ctx := context.Background()
	add := func(hv *libvirt.Hypervisor) error {
		return hv.ChangeDisk(ctx, &agentv1.ChangeDiskCommand{VmUuid: "vm-1", Op: agentv1.ChangeDiskCommand_OP_ADD,
			Path: "/pool/s.img", Bus: "scsi"})
	}
	hv, c := diskHV(lv.DOMAIN_RUNNING)
	if err := add(hv); err != nil {
		t.Fatal(err)
	}
	if len(c.attached) != 2 || !strings.Contains(c.attached[0], `model="virtio-scsi"`) || !strings.Contains(c.attached[1], `bus="scsi"`) {
		t.Fatalf("attached %v", c.attached)
	}

	// A VM that has a SCSI controller keeps it.
	hv, c = diskHV(lv.DOMAIN_RUNNING)
	c.dom.configXML = strings.Replace(disksXML, "<devices>", `<devices><controller type="scsi" index="0" model="virtio-scsi"/>`, 1)
	if err := add(hv); err != nil || len(c.attached) != 1 {
		t.Fatalf("%v %v", err, c.attached)
	}
}
