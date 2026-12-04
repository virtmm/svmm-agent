package libvirt_test

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	lv "libvirt.org/go/libvirt"

	"github.com/virtmm/svmm-agent/internal/hypervisor"
)

func diskXML(device, path, extra string) string {
	return `<disk type="file" device="` + device + `"><source file="` + path + `"/>` + extra + `</disk>`
}

func domainWith(disks ...string) string {
	return "<domain><devices>" + strings.Join(disks, "") + "</devices></domain>"
}

func TestDeleteVMRemovesTheDefinitionAndStopsARunningVM(t *testing.T) {
	hv, c := newHV(lv.DOMAIN_RUNNING)
	c.dom.configXML = domainWith(diskXML("disk", "/images/a.qcow2", ""))

	got, err := hv.DeleteVM(context.Background(), "vm-1", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.destr != 1 || c.undefined != 1 {
		t.Fatalf("destroyed %d, undefined %d", c.destr, c.undefined)
	}
	if len(got.Removed) != 0 || len(c.removedByPath) != 0 {
		t.Fatalf("storage touched without being asked: %v %v", got, c.removedByPath)
	}
}

func TestDeleteVMLeavesAStoppedVMAlone(t *testing.T) {
	hv, c := newHV(lv.DOMAIN_SHUTOFF)
	if _, err := hv.DeleteVM(context.Background(), "vm-1", false, nil); err != nil {
		t.Fatal(err)
	}
	if c.destr != 0 || c.undefined != 1 {
		t.Fatalf("destroyed %d, undefined %d", c.destr, c.undefined)
	}
}

func TestDeleteVMRemovesOnlyTheDisksItOwns(t *testing.T) {
	hv, c := newHV(lv.DOMAIN_SHUTOFF)
	c.dom.configXML = domainWith(
		diskXML("disk", "/images/own.qcow2", ""),
		diskXML("disk", "/images/shared-with-other.qcow2", ""),
		diskXML("disk", "/images/base.qcow2", "<readonly/>"),
		diskXML("disk", "/images/data.raw", "<shareable/>"),
		diskXML("cdrom", "/isos/install.iso", ""),
	)
	c.others = []fakeDomain{{uuid: "vm-2", configXML: domainWith(diskXML("disk", "/images/shared-with-other.qcow2", ""))}}

	got, err := hv.DeleteVM(context.Background(), "vm-1", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"/images/own.qcow2"}; !reflect.DeepEqual(got.Removed, want) || !reflect.DeepEqual(c.removedByPath, want) {
		t.Fatalf("removed = %v, %v", got.Removed, c.removedByPath)
	}
	if len(got.Kept) != 3 {
		t.Fatalf("kept = %v", got.Kept)
	}
	for _, k := range got.Kept {
		if strings.Contains(k, "install.iso") {
			t.Fatalf("a CD-ROM is neither removed nor reported: %v", got.Kept)
		}
	}
}

func TestDeleteVMReportsADiskItCouldNotRemove(t *testing.T) {
	hv, c := newHV(lv.DOMAIN_SHUTOFF)
	c.dom.configXML = domainWith(diskXML("disk", "/outside/pools/x.img", ""))
	c.removeByPathOf = map[string]error{"/outside/pools/x.img": errors.New("not in a storage pool")}

	got, err := hv.DeleteVM(context.Background(), "vm-1", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.undefined != 1 || len(got.Removed) != 0 || len(got.Kept) != 1 || !strings.Contains(got.Kept[0], "not in a storage pool") {
		t.Fatalf("got %v, undefined %d", got, c.undefined)
	}
}

func TestDeleteVMOfAnUnknownVM(t *testing.T) {
	hv, _ := newHV(lv.DOMAIN_SHUTOFF)
	if _, err := hv.DeleteVM(context.Background(), "nope", true, nil); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
}

func TestDeleteVMRemovesExactlyTheChosenDisks(t *testing.T) {
	hv, c := newHV(lv.DOMAIN_SHUTOFF)
	c.dom.configXML = domainWith(
		diskXML("disk", "/images/own.qcow2", ""),
		diskXML("disk", "/images/also-own.qcow2", ""),
		diskXML("cdrom", "/isos/install.iso", ""),
		diskXML("disk", "/images/shared.qcow2", ""),
	)
	c.others = []fakeDomain{{uuid: "vm-2", configXML: domainWith(diskXML("disk", "/images/shared.qcow2", ""))}}

	got, err := hv.DeleteVM(context.Background(), "vm-1", false, []string{
		"/images/own.qcow2", "/isos/install.iso", "/images/shared.qcow2", "/etc/passwd",
	})
	if err != nil {
		t.Fatal(err)
	}
	// The ISO was picked by the operator, so it goes; the other VM's image and a path that is
	// not a disk of this VM do not.
	if want := []string{"/images/own.qcow2", "/isos/install.iso"}; !reflect.DeepEqual(got.Removed, want) {
		t.Fatalf("removed = %v", got.Removed)
	}
	if len(got.Kept) != 2 {
		t.Fatalf("kept = %v", got.Kept)
	}
	if len(c.removedByPath) != 2 {
		t.Fatalf("deleted through libvirt: %v", c.removedByPath)
	}
}
