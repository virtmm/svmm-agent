package libvirt

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	lv "libvirt.org/go/libvirt"

	"github.com/virtmm/svmm-agent/internal/hypervisor"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

// imageHost is a host with the directory pools "nfs" (/nfs) and "local" (/local) and some VMs. What
// the agent changes is in did; libvirt must never be asked to open anything on the storage that hangs.
type imageHost struct {
	Conn
	t     *testing.T
	hangs func(path string) bool
	vols  map[string][]VolumeInfo
	vms   []*imageVM
	pools []PoolInfo
	did   []string
	mu    sync.Mutex // for did: a probe that hangs reads it while the command goes on

	defineErr error
}

type imageVM struct {
	Domain
	host                 *imageHost
	uuid, cfg, snapshots string // snapshots is the definition of the only snapshot, if any
	live                 string // the running definition, when it differs from cfg
	running              bool
}

func (v *imageVM) UUID() (string, error)      { return v.uuid, nil }
func (v *imageVM) Name() (string, error)      { return v.uuid, nil }
func (v *imageVM) XML() (string, error)       { return cmp.Or(v.live, v.cfg), nil }
func (v *imageVM) ConfigXML() (string, error) { return v.cfg, nil }
func (v *imageVM) Free() error                { return nil }
func (v *imageVM) Info() (*lv.DomainInfo, error) {
	if v.running {
		return &lv.DomainInfo{State: lv.DOMAIN_RUNNING}, nil
	}
	return &lv.DomainInfo{State: lv.DOMAIN_SHUTOFF}, nil
}
func (v *imageVM) Undefine() error { return v.host.change("undefine " + v.uuid) }
func (v *imageVM) DetachDevice(string, bool) error {
	return v.host.change("detach")
}
func (v *imageVM) CreateSnapshot(string, lv.DomainSnapshotCreateFlags) error {
	return v.host.change("snapshot")
}
func (v *imageVM) SnapshotXML(string) (string, error) {
	if v.snapshots == "" {
		return "", lv.Error{Code: lv.ERR_NO_DOMAIN_SNAPSHOT}
	}
	return v.snapshots, nil
}
func (v *imageVM) RevertSnapshot(string, lv.DomainSnapshotRevertFlags) error {
	return v.host.change("revert")
}
func (v *imageVM) DeleteSnapshot(string, lv.DomainSnapshotDeleteFlags) error {
	return v.host.change("forget snapshot")
}

func (c *imageHost) change(what string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.did = append(c.did, what)
	return nil
}

// has says whether the command got as far as what; for the functions that say what hangs.
func (c *imageHost) has(what string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Contains(c.did, what)
}

// opens fails the test when libvirt would wait for path.
func (c *imageHost) opens(what, path string) {
	if c.hangs(path) {
		c.t.Errorf("libvirt was asked to %s %s", what, path)
	}
}

func (*imageHost) IsAlive() (bool, error)                  { return true, nil }
func (*imageHost) GetCapabilities() (string, error)        { return "<capabilities/>", nil }
func (c *imageHost) ListStoragePools() ([]PoolInfo, error) { return c.pools, nil }
func (c *imageHost) ListDomains() ([]Domain, error) {
	var out []Domain
	for _, v := range c.vms {
		out = append(out, v)
	}
	return out, nil
}
func (c *imageHost) LookupDomain(uuid string) (Domain, error) {
	for _, v := range c.vms {
		if v.uuid == uuid {
			return v, nil
		}
	}
	return nil, lv.Error{Code: lv.ERR_NO_DOMAIN}
}
func (c *imageHost) LookupDomainByName(name string) (Domain, error) { return c.LookupDomain(name) }
func (c *imageHost) DefineDomain(string) (Domain, error) {
	if c.defineErr != nil {
		return nil, c.defineErr
	}
	return &imageVM{host: c, uuid: "new"}, c.change("define")
}
func (c *imageHost) LookupPool(name string) (StoragePool, error) {
	return imagePool{host: c, dir: "/" + name}, nil
}
func (c *imageHost) ListVolumes(pool string, _ int) ([]VolumeInfo, bool, error) {
	c.opens("list", "/"+pool)
	return c.vols[pool], false, nil
}
func (c *imageHost) DeleteVolumeByPath(path string) error {
	c.opens("delete", path)
	return c.change("delete " + path)
}
func (c *imageHost) CloneVolume(pool, name, newPool, newName, _ string) (string, error) {
	c.opens("copy from", "/"+pool)
	c.opens("copy to", "/"+newPool)
	return "/" + newPool + "/" + newName, c.change("copy " + name)
}

type imagePool struct {
	StoragePool
	host *imageHost
	dir  string
}

func (p imagePool) TargetPath() (string, error) { return p.dir, nil }
func (p imagePool) Refresh() error              { p.host.opens("refresh", p.dir); return nil }
func (p imagePool) Free() error                 { return nil }

func fileDisk(dev, format, path string) string {
	return `<disk type="file" device="disk"><driver name="qemu" type="` + format + `"/><source file="` + path + `"/><target dev="` + dev + `" bus="virtio"/></disk>`
}

// newImageHost is a host where the paths that hangs names give no answer. below is the backing file
// of each image, as qemu-img reads it; each VM has the disks given for it.
func newImageHost(t *testing.T, hangs func(string) bool, below map[string]string, vms ...string) (*Hypervisor, *imageHost) {
	t.Helper()
	old := infoTimeout
	infoTimeout = 50 * time.Millisecond
	back := make(chan struct{})
	t.Cleanup(func() { close(back); infoTimeout = old })

	pool := func(name string) PoolInfo {
		return PoolInfo{Name: name, Active: true, Available: 1 << 40,
			XML: `<pool type="dir"><name>` + name + `</name><target><path>/` + name + `</path></target></pool>`}
	}
	c := &imageHost{t: t, hangs: hangs, pools: []PoolInfo{pool("nfs"), pool("local")}, vols: map[string][]VolumeInfo{
		"local": {{Name: "a.qcow2", Path: "/local/a.qcow2", Format: "qcow2"}, {Name: "s.qcow2", Path: "/local/s.qcow2", Format: "qcow2"}},
	}}
	for i, disks := range vms {
		name := "vm-" + string(rune('1'+i))
		c.vms = append(c.vms, &imageVM{host: c, uuid: name, cfg: "<domain><name>" + name + "</name><devices>" + disks + "</devices></domain>"})
	}
	h := New("test:///", nil)
	h.conn = c
	h.statfs = func(p string) error {
		if hangs(p) {
			<-back
		}
		return nil
	}
	h.findTool = func(string) (string, error) { return "qemu-img", nil }
	h.runToolAs = func(_ context.Context, _ *syscall.Credential, _ string, args ...string) ([]byte, error) {
		path := args[len(args)-1]
		if hangs(path) {
			t.Errorf("qemu-img %s was run on %s", args[0], path)
		}
		if args[0] != "info" {
			return nil, c.change("qemu-img " + args[0])
		}
		info := map[string]string{"format": "qcow2"}
		if b := below[path]; b != "" {
			info["full-backing-filename"], info["backing-filename"], info["backing-filename-format"] = b, b, "raw"
		}
		return json.Marshal(info)
	}
	return h, c
}

func onNFS(path string) bool { return path == "/nfs" || strings.HasPrefix(path, "/nfs/") }

// refused checks that the command ended with the error about dir and changed nothing.
func refused(t *testing.T, c *imageHost, err error, dir string) {
	t.Helper()
	if !errors.Is(err, errNoAnswer) || !strings.Contains(err.Error(), "about "+dir) || strings.Contains(err.Error(), "repair or delete") {
		t.Errorf("err = %v, want no answer about %s", err, dir)
	}
	if len(c.did) != 0 {
		t.Errorf("changed: %v", c.did)
	}
}

func TestCloneVMWithHungStorage(t *testing.T) {
	clone := func(h *Hypervisor, pool string) error {
		_, err := h.CloneVM(t.Context(), &agentv1.CloneVmCommand{SourceUuid: "vm-1", Name: "copy", Pool: pool})
		return err
	}
	local := fileDisk("vda", "qcow2", "/local/a.qcow2")
	t.Run("a disk on it", func(t *testing.T) {
		h, c := newImageHost(t, onNFS, nil, local+fileDisk("vdb", "raw", "/nfs/b.img"))
		refused(t, c, clone(h, ""), "/nfs")
	})
	t.Run("the copy goes to it", func(t *testing.T) {
		h, c := newImageHost(t, onNFS, nil, local)
		refused(t, c, clone(h, "nfs"), "/nfs")
	})
	t.Run("it hangs after the first copy", func(t *testing.T) {
		var c *imageHost
		hangs := func(p string) bool { return onNFS(p) && len(c.did) > 0 }
		h, host := newImageHost(t, hangs, nil, local+fileDisk("vdb", "qcow2", "/local/s.qcow2"))
		c = host
		err := clone(h, "nfs")
		if !errors.Is(err, errNoAnswer) || !strings.Contains(err.Error(), "could not be deleted: /nfs/") || len(c.did) != 1 {
			t.Errorf("err = %v, did %v", err, c.did)
		}
	})
	t.Run("the pool of the next disk hangs after the first copy", func(t *testing.T) {
		var c *imageHost
		hangs := func(p string) bool { return p == "/local" && c.has("copy a.qcow2") }
		h, host := newImageHost(t, hangs, nil, local+fileDisk("vdb", "qcow2", "/local/s.qcow2"))
		c = host
		err := clone(h, "")
		if !errors.Is(err, errNoAnswer) || !strings.Contains(err.Error(), "about /local in time") ||
			!slices.Equal(c.did, []string{"copy a.qcow2", "delete /local/copy-vda.qcow2"}) {
			t.Errorf("err = %v, did %v", err, c.did)
		}
	})

	// The variable store is in /nv; what hangs does so once did has the step after.
	const vars, copied = "/nv/vm_VARS.fd", "/nv/copy_VARS.fd"
	withNVRAM := func(t *testing.T, hung, after string) (*Hypervisor, *imageHost) {
		var c *imageHost
		hangs := func(p string) bool { return p == hung && c.has(after) }
		h, host := newImageHost(t, hangs, nil, local)
		c = host
		c.vms[0].cfg = strings.Replace(c.vms[0].cfg, "<devices>", "<os><nvram>"+vars+"</nvram></os><devices>", 1)
		h.SetStat(func(p string) (os.FileInfo, error) {
			if p == vars {
				return nil, nil
			}
			return nil, os.ErrNotExist
		})
		h.SetFileCopier(
			func(string, string) error { return c.change("copy nvram") },
			func(p string) error { c.opens("delete", p); return c.change("delete " + p) })
		return h, c
	}
	for _, hung := range []string{vars, "/nv"} {
		t.Run("before the variable store is copied: "+hung, func(t *testing.T) {
			h, c := withNVRAM(t, hung, "copy a.qcow2")
			err := clone(h, "")
			if !errors.Is(err, errNoAnswer) || slices.Contains(c.did, "copy nvram") {
				t.Errorf("err = %v, did %v", err, c.did)
			}
		})
	}
	t.Run("the copy of the variable store cannot be deleted", func(t *testing.T) {
		h, c := withNVRAM(t, copied, "copy nvram")
		c.defineErr = errors.New("define failed")
		err := clone(h, "")
		if !errors.Is(err, c.defineErr) || !strings.Contains(err.Error(), "could not be deleted: "+copied) {
			t.Errorf("err = %v, did %v", err, c.did)
		}
	})
	t.Run("nothing on it", func(t *testing.T) {
		h, c := newImageHost(t, onNFS, nil, local)
		if err := clone(h, ""); err != nil || !slices.Equal(c.did, []string{"copy a.qcow2", "define"}) {
			t.Errorf("err = %v, did %v", err, c.did)
		}
	})
}

func TestDeletingImagesWithHungStorage(t *testing.T) {
	local, nfs := fileDisk("vda", "qcow2", "/local/a.qcow2"), fileDisk("vdb", "raw", "/nfs/b.img")
	for name, tc := range map[string]struct {
		hangs func(string) bool
		below map[string]string
		vms   []string
		about string // "" when the image is deleted
	}{
		"only an unrelated pool hangs": {onNFS, nil, []string{local}, ""},
		"another disk of the VM":       {onNFS, nil, []string{local + nfs}, "/nfs/b.img"},
		"a disk of another VM":         {onNFS, nil, []string{local, nfs}, "/nfs/b.img"},
		"below an image of the pool":   {onNFS, map[string]string{"/local/s.qcow2": "/nfs/base.img"}, []string{local}, "/nfs/base.img"},
		// Its files still come from the cache, but what else is in the pool is not known.
		"the pool of the image": {func(p string) bool { return p == "/local" }, nil, []string{local}, "/local"},
	} {
		for command, run := range map[string]func(h *Hypervisor) error{
			"delete VM": func(h *Hypervisor) error {
				_, err := h.DeleteVM(t.Context(), "vm-1", true, nil, true)
				return err
			},
			"remove disk": func(h *Hypervisor) error {
				return h.ChangeDisk(t.Context(), &agentv1.ChangeDiskCommand{VmUuid: "vm-1", Op: agentv1.ChangeDiskCommand_OP_REMOVE, Target: "vda", DeleteImage: true})
			},
		} {
			t.Run(name+"/"+command, func(t *testing.T) {
				h, c := newImageHost(t, tc.hangs, tc.below, tc.vms...)
				err := run(h)
				if tc.about != "" {
					refused(t, c, err, tc.about)
				} else if err != nil || !slices.Contains(c.did, "delete /local/a.qcow2") {
					t.Errorf("err = %v, did %v", err, c.did)
				}
			})
		}
	}
	// Deleting a VM looks at the base too; removing one disk only takes the file of the disk.
	t.Run("below the disk", func(t *testing.T) {
		below := map[string]string{"/local/a.qcow2": "/nfs/base.img"}
		h, c := newImageHost(t, onNFS, below, local)
		_, err := h.DeleteVM(t.Context(), "vm-1", true, nil, false)
		refused(t, c, err, "/nfs/base.img")
		h, c = newImageHost(t, onNFS, below, local)
		err = h.ChangeDisk(t.Context(), &agentv1.ChangeDiskCommand{VmUuid: "vm-1", Op: agentv1.ChangeDiskCommand_OP_REMOVE, Target: "vda", DeleteImage: true})
		if err != nil || !slices.Equal(c.did, []string{"detach", "delete /local/a.qcow2"}) {
			t.Errorf("remove disk: err = %v, did %v", err, c.did)
		}
	})
	t.Run("the definition alone", func(t *testing.T) {
		h, c := newImageHost(t, onNFS, nil, nfs)
		if _, err := h.DeleteVM(t.Context(), "vm-1", false, nil, false); err != nil || !slices.Equal(c.did, []string{"undefine vm-1"}) {
			t.Errorf("err = %v, did %v", err, c.did)
		}
	})
}

// A command that is out of time does not take storage that answers for storage that hangs.
func TestDeletingTheVolumeOfABusyHost(t *testing.T) {
	h, c := newImageHost(t, onNFS, map[string]string{"/local/s.qcow2": "/nfs/base.img"})
	vols, _, _ := c.ListVolumes("local", 0)
	refused(t, c, h.checkUnused(t.Context(), c, "/local/a.qcow2", vols), "/nfs/base.img")

	h, c = newImageHost(t, onNFS, nil, fileDisk("vda", "qcow2", "/local/s.qcow2"))
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	if err := h.checkUnused(ctx, c, "/local/a.qcow2", vols); err != nil {
		t.Errorf("past the deadline: %v", err)
	}
}

func TestSnapshotsWithHungStorage(t *testing.T) {
	const external = `<domainsnapshot><name>s</name><memory snapshot="no"/><disks><disk name="vda" snapshot="external"><source file="/local/s.qcow2"/></disk></disks></domainsnapshot>`
	createOf := func(kind agentv1.CreateSnapshotCommand_Kind) func(*Hypervisor) error {
		return func(h *Hypervisor) error {
			_, err := h.CreateSnapshot(t.Context(), &agentv1.CreateSnapshotCommand{VmUuid: "vm-1", Name: "s", Kind: kind})
			return err
		}
	}
	create, createInternal := createOf(agentv1.CreateSnapshotCommand_KIND_EXTERNAL), createOf(agentv1.CreateSnapshotCommand_KIND_INTERNAL)
	revert := func(h *Hypervisor) error {
		return h.RevertSnapshot(t.Context(), &agentv1.RevertSnapshotCommand{VmUuid: "vm-1", Name: "s"})
	}
	revertAndStart := func(h *Hypervisor) error {
		return h.RevertSnapshot(t.Context(), &agentv1.RevertSnapshotCommand{VmUuid: "vm-1", Name: "s", Start: true})
	}
	remove := func(h *Hypervisor) error {
		return h.DeleteSnapshot(t.Context(), &agentv1.DeleteSnapshotCommand{VmUuid: "vm-1", Name: "s"})
	}
	const internal = `<domainsnapshot><name>s</name><state>shutoff</state></domainsnapshot>`
	const running = `<domainsnapshot><name>s</name><state>running</state></domainsnapshot>`
	const cdrom = `<disk type="file" device="cdrom"><driver name="qemu" type="raw"/><source file="/nfs/a.iso"/><target dev="sda"/><readonly/></disk>`
	top := fileDisk("vda", "qcow2", "/local/s.qcow2")
	optedOut := strings.Replace(fileDisk("vdb", "qcow2", "/nfs/n.qcow2"), `device="disk"`, `device="disk" snapshot="no"`, 1)
	local, other := fileDisk("vda", "qcow2", "/local/a.qcow2"), fileDisk("vda", "qcow2", "/local/o.qcow2")
	overOther := strings.ReplaceAll(external, "/local/s.qcow2", "/local/o.qcow2")
	onBase := map[string]string{"/local/s.qcow2": "/nfs/base.img", "/local/o.qcow2": "/local/a.qcow2"}
	for name, tc := range map[string]struct {
		run       func(*Hypervisor) error
		disk      string
		snapshots string
		about     string
	}{
		"revert, base on it":   {revert, top, external, "/nfs"},
		"delete, base on it":   {remove, top, external, "/nfs"},
		"create, disk on it":   {create, fileDisk("vda", "qcow2", "/nfs/s.qcow2"), "", "/nfs/s.qcow2"},
		"internal, disk on it": {revert, fileDisk("vda", "qcow2", "/nfs/s.qcow2"), internal, "/nfs/s.qcow2"},

		"internal create, base on it": {createInternal, top, "", "/nfs/base.img"},
		"internal revert, base on it": {revert, top, internal, "/nfs/base.img"},
		"internal delete, base on it": {remove, top, internal, "/nfs/base.img"},
		"external create, base on it": {create, top, "", "/nfs/base.img"},

		// A VM that starts opens its CD-ROM too.
		"internal revert and start, CD-ROM on it": {revertAndStart, local + cdrom, internal, "/nfs/a.iso"},
		"external revert and start, CD-ROM on it": {revertAndStart, other + cdrom, overOther, "/nfs/a.iso"},
		"revert to a running VM, CD-ROM on it":    {revert, local + cdrom, running, "/nfs/a.iso"},
		"revert to a definition with a disk on it": {revert, local,
			`<domainsnapshot><name>s</name><state>shutoff</state><domain type="kvm"><name>vm-1</name><devices>` + fileDisk("vda", "qcow2", "/nfs/old.qcow2") + `</devices></domain></domainsnapshot>`, "/nfs/old.qcow2"},
		"revert and start, snapshot=no disk on it": {revertAndStart, local + optedOut, internal, "/nfs/n.qcow2"},
	} {
		t.Run(name, func(t *testing.T) {
			h, c := newImageHost(t, onNFS, onBase, tc.disk)
			c.vms[0].snapshots = tc.snapshots
			refused(t, c, tc.run(h), tc.about)
		})
	}
	// A snapshot with memory stops the VM, which flushes the disks snapshots leave out too.
	t.Run("with memory, snapshot=no disk on it", func(t *testing.T) {
		h, c := newImageHost(t, onNFS, nil, local+optedOut)
		c.vms[0].running = true
		_, err := h.CreateSnapshot(t.Context(), &agentv1.CreateSnapshotCommand{VmUuid: "vm-1", Name: "s", Memory: true})
		refused(t, c, err, "/nfs/n.qcow2")
		h, c = newImageHost(t, onNFS, nil, local+optedOut)
		c.vms[0].running = true
		if err := create(h); err != nil || !slices.Equal(c.did, []string{"snapshot"}) {
			t.Errorf("external: err = %v, did %v", err, c.did)
		}
	})
	// An external revert does not start the VM unless asked to, whatever state the snapshot has.
	t.Run("external revert of a running VM, CD-ROM on it", func(t *testing.T) {
		h, c := newImageHost(t, onNFS, onBase, other+cdrom)
		c.vms[0].snapshots = strings.Replace(overOther, "<name>s</name>", "<name>s</name><state>running</state>", 1)
		// The fake goes no further than the plan, which is past the question about the storage.
		if err := revert(h); errors.Is(err, errNoAnswer) {
			t.Error(err)
		}
	})
	// The running VM and the saved definition can each have a disk the other has not.
	t.Run("one definition has a disk on it", func(t *testing.T) {
		hung := fileDisk("vdb", "qcow2", "/nfs/h.qcow2")
		def := func(disks string) string { return "<domain><name>vm-1</name><devices>" + disks + "</devices></domain>" }
		for name, tc := range map[string]struct {
			run       func(*Hypervisor) error
			snapshots string
		}{"create": {create, ""}, "revert": {revert, internal}, "delete": {remove, internal}} {
			for where, xml := range map[string][2]string{"running": {local, local + hung}, "saved": {local + hung, local}} {
				t.Run(name+"/"+where, func(t *testing.T) {
					h, c := newImageHost(t, onNFS, nil, xml[0])
					c.vms[0].live, c.vms[0].snapshots = def(xml[1]), tc.snapshots
					refused(t, c, tc.run(h), "/nfs/h.qcow2")
				})
			}
		}
	})
	// No driver type means raw: what is in the image is not read as a header.
	t.Run("a disk without a format", func(t *testing.T) {
		h, c := newImageHost(t, onNFS, map[string]string{"/local/a.qcow2": "/nfs/base.img"},
			strings.Replace(local, ` type="qcow2"`, "", 1))
		if err := create(h); err != nil || !slices.Equal(c.did, []string{"snapshot"}) {
			t.Errorf("err = %v, did %v", err, c.did)
		}
	})
	t.Run("only a snapshot=no disk on it", func(t *testing.T) {
		for want, tc := range map[string]struct {
			run       func(*Hypervisor) error
			snapshots string
		}{"snapshot": {create, ""}, "revert": {revert, internal}, "forget snapshot": {remove, internal}} {
			h, c := newImageHost(t, onNFS, nil, top+optedOut)
			c.vms[0].snapshots = tc.snapshots
			if err := tc.run(h); err != nil || !slices.Equal(c.did, []string{want}) {
				t.Errorf("%s: err = %v, did %v", want, err, c.did)
			}
		}
	})
	t.Run("only a CD-ROM on it", func(t *testing.T) {
		for want, tc := range map[string]struct {
			run       func(*Hypervisor) error
			snapshots string
		}{"snapshot": {create, ""}, "revert": {revert, internal}, "forget snapshot": {remove, internal}} {
			h, c := newImageHost(t, onNFS, nil, top+cdrom)
			c.vms[0].snapshots = tc.snapshots
			if err := tc.run(h); err != nil || !slices.Equal(c.did, []string{want}) {
				t.Errorf("%s: err = %v, did %v", want, err, c.did)
			}
		}
	})
}

func TestAVolumeIsFoundPastAHungPool(t *testing.T) {
	h, c := newImageHost(t, onNFS, nil)
	// Two pools of devices: either may hold any path below /dev.
	c.pools = []PoolInfo{
		{Name: "nfs", Active: true, XML: `<pool type="iscsi"><target><path>/nfs</path></target></pool>`},
		{Name: "local", Active: true, XML: `<pool type="logical"><target><path>/dev/vg</path></target></pool>`},
	}
	c.vols["local"] = []VolumeInfo{{Name: "a", Path: "/dev/vg/a"}}
	if pool, _, ok, err := h.volumeByPath(t.Context(), c, "/dev/vg/a"); pool != "local" || !ok || err != nil {
		t.Errorf("found in %q: %v, %v", pool, ok, err)
	}
	_, _, ok, err := h.volumeByPath(t.Context(), c, "/dev/vg/b")
	if ok {
		t.Error("found a volume that is not there")
	}
	refused(t, c, err, "/nfs")
	if errors.Is(err, hypervisor.ErrNotFound) {
		t.Errorf("not found: %v", err)
	}

	// A command with less time than a question may take: the hung pool does not use it all up.
	h, other := newImageHost(t, onNFS, nil)
	other.pools, other.vols = c.pools, c.vols
	infoTimeout = 10 * time.Second
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if pool, _, ok, err := h.volumeByPath(ctx, other, "/dev/vg/a"); pool != "local" || !ok || err != nil {
		t.Errorf("short of time: found in %q: %v, %v", pool, ok, err)
	}
}
