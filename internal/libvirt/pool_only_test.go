package libvirt_test

// A VM gets no host file that is not a volume of an active storage pool (#5).

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	lv "libvirt.org/go/libvirt"

	"github.com/virtmm/svmm-agent/internal/domainxml"
	"github.com/virtmm/svmm-agent/internal/libvirt"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

// poolConn knows exactly the volumes in vols; any other path is in no pool.
type poolConn struct {
	*fakeConn
	vols map[string]libvirt.VolumeRef
}

func (p poolConn) VolumeAt(path string) (libvirt.VolumeRef, error) {
	if v, ok := p.vols[path]; ok {
		return v, nil
	}
	return libvirt.VolumeRef{}, lv.Error{Code: lv.ERR_NO_STORAGE_VOL, Message: "no storage vol with matching path " + path}
}

func poHV(state lv.DomainState, vols ...libvirt.VolumeRef) (*libvirt.Hypervisor, *fakeConn) {
	c := &fakeConn{dom: fakeDomain{uuid: "vm-1", name: "linux-vm", state: state}}
	m := map[string]libvirt.VolumeRef{}
	for _, v := range vols {
		m[v.Path] = v
	}
	c.poolInfos = []libvirt.PoolInfo{dirPoolInfo("default", "/var/lib/libvirt/images"), dirPoolInfo("isos", "/srv/isos")}
	hv, _ := newHVWith(poolConn{c, m})
	return hv, c
}

var (
	poDisk  = libvirt.VolumeRef{Pool: "default", Path: "/var/lib/libvirt/images/a.qcow2"}
	poISO   = libvirt.VolumeRef{Pool: "isos", Path: "/srv/isos/install.iso"}
	poBase  = libvirt.VolumeRef{Pool: "default", Path: "/var/lib/libvirt/images/base.qcow2"}
	poOver  = libvirt.VolumeRef{Pool: "default", Path: "/var/lib/libvirt/images/over.qcow2", Backing: "/var/lib/libvirt/images/base.qcow2"}
	poEvil  = libvirt.VolumeRef{Pool: "default", Path: "/var/lib/libvirt/images/evil.qcow2", Backing: "/etc/shadow"}
	poCycle = libvirt.VolumeRef{Pool: "default", Path: "/var/lib/libvirt/images/loop.qcow2", Backing: "/var/lib/libvirt/images/loop.qcow2"}
)

func poRefused(t *testing.T, what string, err error, path string) {
	t.Helper()
	if !errors.Is(err, domainxml.ErrInvalidSpec) || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "pool") {
		t.Fatalf("%s: want a refusal naming %s and pools, got %v", what, path, err)
	}
}

func poSpec(disk, iso string) *agentv1.VmSpec {
	return &agentv1.VmSpec{
		Name: "fresh", MemoryBytes: 1 << 30, Vcpus: 1,
		Disk:   &agentv1.VmSpec_Disk{Kind: agentv1.VmSpec_Disk_KIND_EXISTING, Path: disk},
		Source: &agentv1.VmSpec_InstallSource{Kind: agentv1.VmSpec_InstallSource_KIND_ISO, Path: iso},
	}
}

func TestCreateVMTakesOnlyPoolVolumes(t *testing.T) {
	ctx := context.Background()
	hv, c := poHV(lv.DOMAIN_SHUTOFF, poDisk, poISO, poBase, poOver, poEvil, poCycle)
	if _, err := hv.CreateVM(ctx, poSpec(poDisk.Path, poISO.Path), false); err != nil || len(c.defined) != 1 {
		t.Fatalf("pool volumes: %v defined=%d", err, len(c.defined))
	}
	if _, err := hv.CreateVM(ctx, poSpec(poOver.Path, poISO.Path), false); err != nil || len(c.defined) != 2 {
		t.Fatalf("backing chain inside the pools: %v defined=%d", err, len(c.defined))
	}
	cases := map[string]*agentv1.VmSpec{
		"/root/secret.qcow2": poSpec("/root/secret.qcow2", poISO.Path),
		"/etc/shadow":        poSpec(poDisk.Path, "/etc/shadow"),
		"/dev/sda":           poSpec("/dev/sda", poISO.Path),
	}
	for path, s := range cases {
		_, err := hv.CreateVM(ctx, s, false)
		poRefused(t, "create "+path, err, path)
	}
	_, err := hv.CreateVM(ctx, poSpec(poEvil.Path, poISO.Path), false)
	poRefused(t, "backing outside the pools", err, "/etc/shadow")
	if _, err := hv.CreateVM(ctx, poSpec(poCycle.Path, poISO.Path), false); err == nil {
		t.Fatal("a backing loop was accepted")
	}
	if len(c.defined) != 2 {
		t.Fatalf("a refused create defined a VM: %d", len(c.defined))
	}
}

func poXML(devices string) string {
	return `<domain type="kvm"><name>x</name><memory>1048576</memory><devices>` + devices + `</devices></domain>`
}

func TestDefineVMChecksEveryDiskSource(t *testing.T) {
	ctx := context.Background()
	hv, c := poHV(lv.DOMAIN_SHUTOFF, poDisk, poISO, poEvil)
	// A pool/volume disk is resolved to its file, whose image is checked like a path.
	c.poolVols = map[string][]libvirt.VolumeInfo{"default": {{Name: "b.qcow2", Path: poDisk.Path}}}
	ok := poXML(`<disk type="file" device="disk"><source file="` + poDisk.Path + `"/><target dev="vda" bus="virtio"/></disk>` +
		`<disk type="file" device="cdrom"><source file="` + poISO.Path + `"/><target dev="sda" bus="sata"/></disk>` +
		`<disk type="file" device="cdrom"><target dev="sdb" bus="sata"/></disk>` +
		`<disk type="volume" device="disk"><source pool="default" volume="b.qcow2"/><target dev="vdb" bus="virtio"/></disk>`)
	if _, err := hv.DefineVM(ctx, ok, false); err != nil || len(c.defined) != 1 {
		t.Fatalf("pool volumes, an empty drive and a pool/volume disk: %v defined=%d", err, len(c.defined))
	}
	bad := map[string]string{
		"/etc/shadow": `<disk type="file" device="cdrom"><source file="/etc/shadow"/><target dev="sda" bus="sata"/></disk>`,
		"/dev/sda":    `<disk type="block" device="disk"><source dev="/dev/sda"/><target dev="vda" bus="virtio"/></disk>`,
		"/root/x":     `<disk type="file" device="disk"><source file="` + poDisk.Path + `"/><backingStore type="file"><source file="/root/x"/></backingStore><target dev="vda" bus="virtio"/></disk>`,
	}
	for path, dev := range bad {
		_, err := hv.DefineVM(ctx, poXML(dev), false)
		poRefused(t, "define "+path, err, path)
	}
	_, err := hv.DefineVM(ctx, poXML(`<disk type="file" device="disk"><source file="`+poEvil.Path+`"/><target dev="vda" bus="virtio"/></disk>`), false)
	poRefused(t, "define with a backing outside", err, "/etc/shadow")
	if _, err := hv.DefineVM(ctx, poXML(`<disk type="dir" device="disk"><source dir="/"/><target dev="vda" bus="virtio"/></disk>`), false); !errors.Is(err, domainxml.ErrInvalidSpec) {
		t.Fatalf("a dir disk: %v", err)
	}
	if len(c.defined) != 1 {
		t.Fatalf("a refused define reached libvirt: %d", len(c.defined))
	}
}

const poDrive = `<domain><devices>
<disk type="file" device="disk"><source file="/var/lib/libvirt/images/a.qcow2"/><target dev="vda" bus="virtio"/></disk>
<disk type="file" device="cdrom"><driver name="qemu" type="raw"/><target dev="sda" bus="sata"/><readonly/></disk>
</devices></domain>`

func TestChangeDiskAndMediaTakeOnlyPoolVolumes(t *testing.T) {
	ctx := context.Background()
	hv, c := poHV(lv.DOMAIN_RUNNING, poDisk, poISO, poBase)
	c.dom.configXML = poDrive
	c.dom.xml = poDrive

	err := hv.ChangeDisk(ctx, &agentv1.ChangeDiskCommand{VmUuid: "vm-1", Op: agentv1.ChangeDiskCommand_OP_ADD, Path: "/dev/sda"})
	poRefused(t, "add /dev/sda", err, "/dev/sda")
	err = hv.ChangeDisk(ctx, &agentv1.ChangeDiskCommand{VmUuid: "vm-1", Op: agentv1.ChangeDiskCommand_OP_ADD, Path: "/home/u/x.qcow2"})
	poRefused(t, "add a home file", err, "/home/u/x.qcow2")
	if len(c.attached) != 0 {
		t.Fatalf("a refused disk was attached: %v", c.attached)
	}
	if err := hv.ChangeDisk(ctx, &agentv1.ChangeDiskCommand{VmUuid: "vm-1", Op: agentv1.ChangeDiskCommand_OP_ADD, Path: poBase.Path}); err != nil || len(c.attached) != 1 {
		t.Fatalf("a pool volume by path: %v attached=%v", err, c.attached)
	}

	err = hv.ChangeMedia(ctx, "vm-1", "sda", "/etc/shadow")
	poRefused(t, "media /etc/shadow", err, "/etc/shadow")
	if len(c.updates) != 0 {
		t.Fatalf("a refused ISO reached libvirt: %v", c.updates)
	}
	if err := hv.ChangeMedia(ctx, "vm-1", "sda", poISO.Path); err != nil || len(c.updates) != 1 {
		t.Fatalf("a pool ISO: %v updates=%v", err, c.updates)
	}
	if err := hv.ChangeMedia(ctx, "vm-1", "sda", ""); err != nil || len(c.updates) != 2 {
		t.Fatalf("eject: %v", err)
	}
}

// A link in a pool's directory is a volume to libvirt, but the file is wherever the link leads.
func TestAVolumeThatLinksOutOfItsPoolIsRefusedByPath(t *testing.T) {
	ctx := context.Background()
	hv, c, pool, _ := escapeHV(t)
	c.dom.configXML = poDrive
	link, ok := filepath.Join(pool, "link.qcow2"), filepath.Join(pool, "ok.qcow2")
	backing := ""
	hv.SetToolRunner(func(_ string, args ...string) ([]byte, error) {
		if args[len(args)-1] == ok && backing != "" {
			return []byte(`{"format":"qcow2","full-backing-filename":"` + backing + `"}`), nil
		}
		return []byte(`{"format":"qcow2"}`), nil
	})
	ops := func(path string) map[string]error {
		_, create := hv.CreateVM(ctx, poSpec(ok, path), false)
		_, define := hv.DefineVM(ctx, poXML(`<disk type="file" device="disk"><source file="`+path+`"/><target dev="vda" bus="virtio"/></disk>`), false)
		return map[string]error{
			"create": create,
			"define": define,
			"disk":   hv.ChangeDisk(ctx, &agentv1.ChangeDiskCommand{VmUuid: "vm-1", Op: agentv1.ChangeDiskCommand_OP_ADD, Path: path}),
			"media":  hv.ChangeMedia(ctx, "vm-1", "sda", path),
		}
	}
	for name, err := range ops(link) {
		poRefused(t, name, err, link)
	}
	backing = link
	for name, err := range ops(ok) {
		poRefused(t, name+" with the link as backing file", err, link)
	}
	if len(c.defined)+len(c.attached)+len(c.updates) != 0 {
		t.Fatalf("reached libvirt: %v %v %v", c.defined, c.attached, c.updates)
	}
	backing = ""
	for name, err := range ops(ok) {
		if err != nil {
			t.Errorf("%s with a file of the pool: %v", name, err)
		}
	}
}

// Attaching a volume by its name reads its backing chain, as a path does.
func TestTheBackingChainOfANamedVolumeIsChecked(t *testing.T) {
	ctx := context.Background()
	hv, c := poHV(lv.DOMAIN_SHUTOFF, poEvil, poOver, poBase)
	c.dom.configXML = poDrive
	c.poolVols = map[string][]libvirt.VolumeInfo{"default": {
		{Name: "evil", Path: poEvil.Path, Format: "qcow2"}, {Name: "over", Path: poOver.Path, Format: "qcow2"},
	}}
	attach := func(vol string) error {
		return hv.ChangeDisk(ctx, &agentv1.ChangeDiskCommand{VmUuid: "vm-1", Op: agentv1.ChangeDiskCommand_OP_ADD, Pool: "default", Volume: vol})
	}
	poRefused(t, "attach", attach("evil"), "/etc/shadow")
	if len(c.attached) != 0 {
		t.Fatalf("reached libvirt: %v", c.attached)
	}
	if err := attach("over"); err != nil {
		t.Errorf("attach with the backing file in a pool: %v", err)
	}
}

// A ".." after a link leads elsewhere than the cleaned path says; without a link it is a plain name.
func TestADotDotIsCheckedAsTheKernelFollowsIt(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"pool/sub", "outside/deep"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"pool/a", "pool/b", "outside/b"} {
		if err := os.WriteFile(filepath.Join(dir, f), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range map[string]string{"pool/link": "outside/deep", "poollink": "pool"} {
		if err := os.Symlink(filepath.Join(dir, target), filepath.Join(dir, link)); err != nil {
			t.Fatal(err)
		}
	}
	pool := dir + "/poollink" // libvirt knows the volumes by this path
	define := func(path, header, recorded string) error {
		hv, c := poHV(lv.DOMAIN_SHUTOFF, libvirt.VolumeRef{Pool: "p", Path: path, Backing: recorded}, libvirt.VolumeRef{Pool: "p", Path: pool + "/b"})
		c.poolInfos = []libvirt.PoolInfo{dirPoolInfo("p", pool)}
		hv.SetToolRunner(func(_ string, args ...string) ([]byte, error) {
			if args[len(args)-1] == path {
				return []byte(`{"format":"qcow2","full-backing-filename":"` + header + `"}`), nil
			}
			return []byte(`{"format":"qcow2"}`), nil
		})
		_, err := hv.DefineVM(context.Background(), poXML(`<disk type="file" device="disk"><source file="`+path+`"/><target dev="vda"/></disk>`), false)
		return err
	}
	plain, linked := pool+"/sub/../b", pool+"/link/../b"
	if err := define(pool+"/a", plain, plain); err != nil {
		t.Errorf("a plain ..: %v", err)
	}
	for name, err := range map[string]error{
		"the path given":            define(linked, "", ""),
		"the header's backing file": define(pool+"/a", linked, ""),
		"libvirt's backing file":    define(pool+"/a", "", linked),
	} {
		if !errors.Is(err, domainxml.ErrInvalidSpec) {
			t.Errorf("%s goes up from a link: want ErrInvalidSpec, got %v", name, err)
		}
	}
}
