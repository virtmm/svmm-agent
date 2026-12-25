package libvirt_test

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	lv "libvirt.org/go/libvirt"

	"github.com/virtmm/svmm-agent/internal/hypervisor"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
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

	got, err := hv.DeleteVM(context.Background(), "vm-1", false, nil, false)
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
	if _, err := hv.DeleteVM(context.Background(), "vm-1", false, nil, false); err != nil {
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

	got, err := hv.DeleteVM(context.Background(), "vm-1", true, nil, false)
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

	got, err := hv.DeleteVM(context.Background(), "vm-1", true, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if c.undefined != 1 || len(got.Removed) != 0 || len(got.Kept) != 1 || !strings.Contains(got.Kept[0], "not in a storage pool") {
		t.Fatalf("got %v, undefined %d", got, c.undefined)
	}
}

func TestDeleteVMOfAnUnknownVM(t *testing.T) {
	hv, _ := newHV(lv.DOMAIN_SHUTOFF)
	if _, err := hv.DeleteVM(context.Background(), "nope", true, nil, false); !errors.Is(err, hypervisor.ErrNotFound) {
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
	}, false)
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

// What another VM needs is looked for as for a volume: in the running VM too, and below its disks.
func TestDeletingADiskKeepsWhatAnotherVMNeeds(t *testing.T) {
	ctx := context.Background()
	const own = "/images/own.qcow2"
	top := domainWith(qemuDisk("file", "qcow2", `file="/images/top.qcow2"`, ""))
	for name, tc := range map[string]struct {
		other   fakeDomain
		refused bool
	}{
		"only in the running VM": {other: fakeDomain{uuid: "vm-2", configXML: domainWith(), xml: domainWith(diskXML("disk", own, ""))}},
		"found by qemu-img":      {other: fakeDomain{uuid: "vm-2", configXML: top}},
		"VM not readable":        {other: fakeDomain{uuid: "vm-2", xmlErr: errors.New("boom")}, refused: true},
	} {
		t.Run(name, func(t *testing.T) {
			hv, c := newHV(lv.DOMAIN_SHUTOFF)
			c.dom.configXML = `<domain><devices><disk type="file" device="disk"><source file="` + own + `"/><target dev="vda"/></disk></devices></domain>`
			c.others = []fakeDomain{tc.other}
			before := c.dom.configXML
			hv.SetToolRunner(func(_ string, args ...string) ([]byte, error) {
				if args[len(args)-1] == "/images/top.qcow2" {
					return []byte(`{"format":"qcow2","full-backing-filename":"` + own + `"}`), nil
				}
				return []byte(`{"format":"qcow2"}`), nil
			})
			err := hv.ChangeDisk(ctx, &agentv1.ChangeDiskCommand{VmUuid: "vm-1", Op: agentv1.ChangeDiskCommand_OP_REMOVE, Target: "vda", DeleteImage: true})
			if (err != nil) != tc.refused || (len(c.detached) == 0) != tc.refused || len(c.removedByPath) != 0 {
				t.Fatalf("remove disk: err = %v, detached %v, removed %v", err, c.detached, c.removedByPath)
			}
			c.dom.configXML = before
			got, err := hv.DeleteVM(ctx, "vm-1", true, nil, false)
			if (err != nil) != tc.refused || (c.undefined == 0) != tc.refused || len(c.removedByPath) != 0 {
				t.Fatalf("delete VM: err = %v, undefined %d, removed %v", err, c.undefined, c.removedByPath)
			}
			if !tc.refused && !reflect.DeepEqual(got.Kept, []string{own + " (used by another VM)"}) {
				t.Fatalf("kept = %v", got.Kept)
			}
		})
	}
}

// vda is built on base.qcow2, which is also the disk vdb: what is taken with vdb must not break vda.
func TestTheBaseOfADiskThatStaysIsKept(t *testing.T) {
	ctx := context.Background()
	const base = "/images/base.qcow2"
	for name, tc := range map[string]struct {
		top, reason string
	}{
		"base":      {`{"format":"qcow2","full-backing-filename":"` + base + `"}`, "a disk that stays needs it"},
		"data file": {`{"format":"qcow2","format-specific":{"data":{"data-file":"base.qcow2"}}}`, "a disk that stays needs it"},
		"unread":    {"", "/images/top.qcow2 cannot be read"},
	} {
		t.Run(name, func(t *testing.T) {
			hv, c := newHV(lv.DOMAIN_SHUTOFF)
			c.dom.configXML = domainWith(
				qemuDisk("file", "qcow2", `file="/images/top.qcow2"`, `<target dev="vda"/>`),
				qemuDisk("file", "qcow2", `file="`+base+`"`, `<target dev="vdb"/>`))
			hv.SetToolRunner(func(_ string, args ...string) ([]byte, error) {
				switch {
				case args[len(args)-1] != "/images/top.qcow2":
					return []byte(`{"format":"qcow2"}`), nil
				case tc.top == "":
					return nil, errors.New("exit status 1")
				}
				return []byte(tc.top), nil
			})
			err := hv.ChangeDisk(ctx, &agentv1.ChangeDiskCommand{VmUuid: "vm-1", Op: agentv1.ChangeDiskCommand_OP_REMOVE, Target: "vdb", DeleteImage: true})
			if !errors.Is(err, hypervisor.ErrInUse) || !strings.Contains(err.Error(), tc.reason) || len(c.detached) != 0 || len(c.removedByPath) != 0 {
				t.Fatalf("remove disk: err = %v, detached %v, removed %v", err, c.detached, c.removedByPath)
			}
			for _, snapshotFiles := range []bool{false, true} {
				got, err := hv.DeleteVM(ctx, "vm-1", false, []string{base}, snapshotFiles)
				if err != nil || len(c.removedByPath) != 0 || len(got.Kept) != 1 || !strings.Contains(got.Kept[0], base+" (") || !strings.Contains(got.Kept[0], tc.reason) {
					t.Fatalf("delete VM (snapshot files %v): err = %v, removed %v, kept %v", snapshotFiles, err, c.removedByPath, got.Kept)
				}
			}
			// Without named paths a read-only disk stays too, and with it what it needs.
			all := c.dom.configXML
			c.dom.configXML = strings.Replace(all, `<target dev="vda"/>`, `<target dev="vda"/><readonly/>`, 1)
			if got, err := hv.DeleteVM(ctx, "vm-1", true, nil, false); err != nil || len(c.removedByPath) != 0 || len(got.Kept) != 2 {
				t.Fatalf("read-only top: err = %v, removed %v, kept %v", err, c.removedByPath, got.Kept)
			}
			c.dom.configXML = all
			// With both chosen nothing stays, so both go.
			if got, err := hv.DeleteVM(ctx, "vm-1", false, []string{"/images/top.qcow2", base}, false); err != nil || len(got.Removed) != 2 {
				t.Fatalf("both chosen: err = %v, got %v", err, got)
			}
		})
	}
}
