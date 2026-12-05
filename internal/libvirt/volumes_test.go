package libvirt_test

import (
	"context"
	"errors"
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

	err := hv.DeleteVolume(context.Background(), "images", "used.qcow2")
	if !errors.Is(err, hypervisor.ErrInvalidState) || !strings.Contains(err.Error(), "web1") {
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
