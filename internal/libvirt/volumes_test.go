package libvirt_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	lv "libvirt.org/go/libvirt"

	"github.com/virtmm/svmm-agent/internal/hypervisor"
	"github.com/virtmm/svmm-agent/internal/libvirt"
)

func TestVolumesOfAPool(t *testing.T) {
	hv, c := newHV(lv.DOMAIN_SHUTOFF)
	c.poolVols = map[string][]libvirt.VolumeInfo{"images": {{Name: "a.qcow2", Path: "/i/a.qcow2", Format: "qcow2", Capacity: 10, Allocation: 2}}}

	got, err := hv.Volumes(context.Background(), "images")
	if err != nil || got.GetPool() != "images" || len(got.GetVolumes()) != 1 || got.GetVolumes()[0].GetCapacityBytes() != 10 || got.GetTruncated() {
		t.Fatalf("got %v, %v", got, err)
	}
	if _, err := hv.Volumes(context.Background(), "nope"); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Fatalf("unknown pool: %v", err)
	}
}

func TestDeleteVolumeRefusesADiskInUse(t *testing.T) {
	hv, c := newHV(lv.DOMAIN_SHUTOFF)
	c.dom.name = "web1"
	c.dom.configXML = domainWith(diskXML("disk", "/i/used.qcow2", ""))
	c.poolVols = map[string][]libvirt.VolumeInfo{"images": {
		{Name: "used.qcow2", Path: "/i/used.qcow2"}, {Name: "free.qcow2", Path: "/i/free.qcow2"},
	}}
	c.poolInfos = []libvirt.PoolInfo{dirPoolInfo("images", "/i")}

	err := hv.DeleteVolume(context.Background(), "images", "used.qcow2")
	if !errors.Is(err, hypervisor.ErrInUse) || !strings.Contains(err.Error(), "web1") {
		t.Fatalf("err = %v", err)
	}
	if len(c.deleted) != 0 {
		t.Fatalf("deleted %v", c.deleted)
	}

	if err := hv.DeleteVolume(context.Background(), "images", "free.qcow2"); err != nil {
		t.Fatal(err)
	}
	if len(c.deleted) != 1 || c.deleted[0] != "images/free.qcow2" {
		t.Fatalf("deleted %v", c.deleted)
	}
	if err := hv.DeleteVolume(context.Background(), "images", "ghost"); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Fatalf("unknown volume: %v", err)
	}
}

// qemuDisk is a <disk> with its format declared.
func qemuDisk(kind, format, source, extra string) string {
	return `<disk type="` + kind + `" device="disk"><driver name="qemu" type="` + format + `"/><source ` + source + `/>` + extra + `</disk>`
}

// deleteBase deletes the volume path (its name is base.qcow2) from a pool with the images others,
// on a host set up by set. backing says what is below an image; "broken" is one qemu-img cannot
// read, and "data:x" one with the external data file x. It returns the images qemu-img read, and checks that a refused volume is not deleted.
func deleteBase(t *testing.T, path string, others []string, backing map[string]string, set func(*libvirt.Hypervisor, *fakeConn)) ([]string, error) {
	t.Helper()
	hv, c := newHV(lv.DOMAIN_SHUTOFF)
	c.dom.name = "web1"
	vols := []libvirt.VolumeInfo{{Name: "base.qcow2", Path: path, Format: "qcow2"}}
	for _, o := range others {
		vols = append(vols, libvirt.VolumeInfo{Name: filepath.Base(o), Path: o, Format: "qcow2"})
	}
	c.poolVols = map[string][]libvirt.VolumeInfo{"images": vols}
	c.poolInfos = []libvirt.PoolInfo{{Name: "images", Active: true, XML: `<pool type="logical"><name>images</name></pool>`}}
	var read []string
	hv.SetToolRunner(func(_ string, args ...string) ([]byte, error) {
		img := args[len(args)-1]
		read = append(read, img)
		if data, ok := strings.CutPrefix(backing[img], "data:"); ok {
			return []byte(`{"format":"qcow2","format-specific":{"type":"qcow2","data":{"data-file":"` + data + `"}}}`), nil
		}
		if backing[img] == "broken" {
			return nil, errors.New("exit status 1")
		}
		return json.Marshal(map[string]string{"format": "qcow2", "full-backing-filename": backing[img], "backing-filename-format": "qcow2"})
	})
	set(hv, c)
	err := hv.DeleteVolume(context.Background(), "images", "base.qcow2")
	if (err == nil) != (len(c.deleted) == 1) {
		t.Fatalf("err = %v, deleted = %v", err, c.deleted)
	}
	return read, err
}

func TestDeleteVolumeRefusesWhatAVMStillNeeds(t *testing.T) {
	dir := t.TempDir()
	real, link := filepath.Join(dir, "real.qcow2"), filepath.Join(dir, "link.qcow2")
	if err := os.WriteFile(real, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	const base = "/i/base.qcow2"
	top := qemuDisk("file", "qcow2", `file="/i/top.qcow2"`, "")
	for name, tc := range map[string]struct {
		path, live, saved string
		backing           map[string]string
	}{
		"only in the running VM": {path: base, saved: domainWith(), live: domainWith(qemuDisk("file", "qcow2", `file="/i/base.qcow2"`, ""))},
		"block device":           {path: "/dev/vg0/data", saved: domainWith(qemuDisk("block", "raw", `dev="/dev/vg0/data"`, ""))},
		"pool volume":            {path: base, saved: domainWith(qemuDisk("volume", "qcow2", `pool="images" volume="base.qcow2"`, ""))},
		"backingStore": {path: base, saved: domainWith(qemuDisk("file", "qcow2", `file="/i/top.qcow2"`,
			`<backingStore type="file"><format type="qcow2"/><source file="/i/mid.qcow2"/><backingStore type="block"><source dev="/i/base.qcow2"/></backingStore></backingStore>`))},
		"mirror": {path: base, saved: domainWith(top), live: domainWith(qemuDisk("file", "qcow2", `file="/i/top.qcow2"`,
			`<mirror type="file" job="copy"><format type="qcow2"/><source file="/i/base.qcow2"/></mirror>`))},
		"found by qemu-img": {path: base, saved: domainWith(top), backing: map[string]string{"/i/top.qcow2": "/i/mid.qcow2", "/i/mid.qcow2": base}},
		// top's own header does not name mid: only the definition does.
		"below an image only the definition lists": {path: base, saved: domainWith(qemuDisk("file", "qcow2", `file="/i/top.qcow2"`,
			`<backingStore type="file"><format type="qcow2"/><source file="/i/mid.qcow2"/></backingStore>`)), backing: map[string]string{"/i/mid.qcow2": base}},
		"data file":                           {path: base, saved: domainWith(top), backing: map[string]string{"/i/top.qcow2": "data:" + base}},
		"data file, relative":                 {path: base, saved: domainWith(top), backing: map[string]string{"/i/top.qcow2": "data:base.qcow2"}},
		"data file of a base":                 {path: base, saved: domainWith(top), backing: map[string]string{"/i/top.qcow2": "/i/mid.qcow2", "/i/mid.qcow2": "data:base.qcow2"}},
		"disk is a symlink":                   {path: real, saved: domainWith(qemuDisk("file", "qcow2", `file="`+link+`"`, ""))},
		"volume is a symlink, base of a disk": {path: link, saved: domainWith(top), backing: map[string]string{"/i/top.qcow2": real}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := deleteBase(t, tc.path, nil, tc.backing, func(_ *libvirt.Hypervisor, c *fakeConn) {
				c.dom.configXML, c.dom.xml = tc.saved, tc.live
			})
			if !errors.Is(err, hypervisor.ErrInUse) || !strings.Contains(err.Error(), "web1") {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestDeleteVolumeRefusesTheBaseOfAnotherImage(t *testing.T) {
	_, err := deleteBase(t, "/i/base.qcow2", []string{"/i/broken.qcow2", "/i/top.qcow2"},
		map[string]string{"/i/broken.qcow2": "broken", "/i/top.qcow2": "/i/base.qcow2"}, func(*libvirt.Hypervisor, *fakeConn) {})
	if !errors.Is(err, hypervisor.ErrInUse) || !strings.Contains(err.Error(), "top.qcow2") {
		t.Fatalf("err = %v", err)
	}
}

func TestDeleteVolumeRefusesWhenItCannotTell(t *testing.T) {
	top := domainWith(qemuDisk("file", "qcow2", `file="/i/top.qcow2"`, ""))
	loop := map[string]string{"/i/top.qcow2": "/i/mid.qcow2", "/i/mid.qcow2": "/i/top.qcow2"}
	for name, tc := range map[string]struct {
		backing map[string]string
		set     func(*libvirt.Hypervisor, *fakeConn)
	}{
		"VMs not listed":     {nil, func(_ *libvirt.Hypervisor, c *fakeConn) { c.listErr = errors.New("boom") }},
		"VM not readable":    {nil, func(_ *libvirt.Hypervisor, c *fakeConn) { c.dom.xmlErr = errors.New("boom") }},
		"definition broken":  {nil, func(_ *libvirt.Hypervisor, c *fakeConn) { c.dom.configXML = "<domain>" }},
		"disk not readable":  {map[string]string{"/i/top.qcow2": "broken"}, func(_ *libvirt.Hypervisor, c *fakeConn) { c.dom.configXML = top }},
		"chain with a loop":  {loop, func(_ *libvirt.Hypervisor, c *fakeConn) { c.dom.configXML = top }},
		"data file is a URL": {map[string]string{"/i/top.qcow2": "data:nbd://10.0.0.1/x"}, func(_ *libvirt.Hypervisor, c *fakeConn) { c.dom.configXML = top }},
		"base is a URL":      {map[string]string{"/i/top.qcow2": "nbd://10.0.0.1/x"}, func(_ *libvirt.Hypervisor, c *fakeConn) { c.dom.configXML = top }},
		"unknown pool": {nil, func(_ *libvirt.Hypervisor, c *fakeConn) {
			c.dom.configXML = domainWith(qemuDisk("volume", "qcow2", `pool="gone" volume="a"`, ""))
		}},
		"no qemu-img": {nil, func(hv *libvirt.Hypervisor, c *fakeConn) {
			c.dom.configXML = top
			hv.SetToolFinder(func(string) (string, error) { return "", errors.New("not found") })
		}},
	} {
		t.Run(name, func(t *testing.T) {
			read, err := deleteBase(t, "/i/base.qcow2", nil, tc.backing, tc.set)
			if err == nil || errors.Is(err, hypervisor.ErrInUse) || errors.Is(err, hypervisor.ErrNotFound) {
				t.Fatalf("err = %v", err)
			}
			if name == "disk not readable" && !strings.Contains(err.Error(), "repair or delete that VM") {
				t.Fatalf("no way out in %v", err)
			}
			if slices.Contains(read, "nbd://10.0.0.1/x") {
				t.Fatal("qemu-img was pointed at a URL an image names")
			}
		})
	}
}

func TestDeleteVolumeIsNotBlockedByWhatDoesNotMatter(t *testing.T) {
	broken := map[string]string{"/i/base.qcow2": "broken", "/i/other.qcow2": "broken"}
	read, err := deleteBase(t, "/i/base.qcow2", []string{"/i/other.qcow2", "/i/top.qcow2", "/i/raw.img"}, broken, func(_ *libvirt.Hypervisor, c *fakeConn) {
		// A raw disk is not read: what looks like an image header there is the guest's.
		c.dom.configXML = domainWith(qemuDisk("file", "qcow2", `file="/i/top.qcow2"`, ""), qemuDisk("file", "raw", `file="/i/raw.img"`, ""))
		c.others = []fakeDomain{{uuid: "vm-2", name: "gone", xmlErr: lv.Error{Code: lv.ERR_NO_DOMAIN}}}
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"/i/top.qcow2", "/i/other.qcow2"}; !slices.Equal(read, want) {
		t.Fatalf("qemu-img read %v, want each image once: %v", read, want)
	}
}

const drive = `<domain><devices>
<disk type="file" device="disk"><source file="/i/a.qcow2"/><target dev="vda" bus="virtio"/></disk>
<disk type="file" device="cdrom"><driver name="qemu" type="raw"/><target dev="sda" bus="sata"/><readonly/></disk>
</devices></domain>`

func TestChangeMediaInsertsAndEjects(t *testing.T) {
	hv, c := newHV(lv.DOMAIN_RUNNING)
	c.dom.configXML = drive
	ctx := context.Background()

	if err := hv.ChangeMedia(ctx, "vm-1", "sda", "/isos/a&b.iso"); err != nil {
		t.Fatal(err)
	}
	if len(c.updates) != 1 || !strings.Contains(c.updates[0], `file="/isos/a&amp;b.iso"`) ||
		!strings.Contains(c.updates[0], `dev="sda"`) || !strings.Contains(c.updates[0], `bus="sata"`) || !c.updateLive[0] {
		t.Fatalf("updates = %v live = %v", c.updates, c.updateLive)
	}

	if err := hv.ChangeMedia(ctx, "vm-1", "sda", ""); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(c.updates[1], "<source") {
		t.Fatalf("eject kept a source: %s", c.updates[1])
	}
}

func TestChangeMediaIsLiveOnlyForARunningVM(t *testing.T) {
	hv, c := newHV(lv.DOMAIN_SHUTOFF)
	c.dom.configXML = drive
	if err := hv.ChangeMedia(context.Background(), "vm-1", "sda", "/isos/a.iso"); err != nil {
		t.Fatal(err)
	}
	if c.updateLive[0] {
		t.Fatal("a stopped VM was changed live")
	}
}

func TestChangeMediaRefusals(t *testing.T) {
	hv, c := newHV(lv.DOMAIN_RUNNING)
	c.dom.configXML = drive
	ctx := context.Background()

	if err := hv.ChangeMedia(ctx, "vm-1", "vda", "/isos/a.iso"); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Fatalf("a hard disk is not a drive: %v", err)
	}
	if err := hv.ChangeMedia(ctx, "vm-1", "sdz", ""); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Fatalf("unknown drive: %v", err)
	}
	if err := hv.ChangeMedia(ctx, "vm-1", "sda", "relative.iso"); !errors.Is(err, hypervisor.ErrInvalidState) {
		t.Fatalf("relative path: %v", err)
	}
	if err := hv.ChangeMedia(ctx, "nope", "sda", ""); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Fatalf("unknown VM: %v", err)
	}
	if len(c.updates) != 0 {
		t.Fatalf("updates = %v", c.updates)
	}
}
