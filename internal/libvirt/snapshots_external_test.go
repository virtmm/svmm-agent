package libvirt_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	lv "libvirt.org/go/libvirt"

	"github.com/virtmm/svmm-agent/internal/hypervisor"
	"github.com/virtmm/svmm-agent/internal/libvirt"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

// extWorld is a shut-off VM whose disk vda is a chain base <- s1 <- s2 (s2 in use), with an
// external snapshot for s1 and for s2, all in the pool "default".
type extWorld struct {
	hv        *libvirt.Hypervisor
	st        *snapState
	c         *fakeConn
	backing   map[string]string // image -> its backing file, as qemu-img says
	ran       [][]string        // qemu-img commit calls
	commitErr error
	started   int
}

func diskCfg(source string) string {
	return `<domain><name>a</name><devices>
<disk type="file" device="disk"><driver name="qemu" type="qcow2"/><source file="` + source + `"/><target dev="vda" bus="virtio"/></disk>
<disk type="file" device="cdrom"><driver name="qemu" type="raw"/><source file="/iso/a.iso"/><target dev="sda"/><readonly/></disk>
</devices></domain>`
}

func extSnap(name, parent, created, overlay string) string {
	p := ""
	if parent != "" {
		p = "<parent><name>" + parent + "</name></parent>"
	}
	return `<domainsnapshot><name>` + name + `</name><creationTime>` + created + `</creationTime>` + p +
		`<memory snapshot="no"/><disks><disk name="vda" snapshot="external"><driver type="qcow2"/><source file="` + overlay + `"/></disk></disks></domainsnapshot>`
}

func newExtWorld(t *testing.T, state lv.DomainState) *extWorld {
	t.Helper()
	w := &extWorld{backing: map[string]string{
		"/pool/s2.qcow2": "/pool/s1.qcow2",
		"/pool/s1.qcow2": "/pool/base.qcow2",
	}}
	st := &snapState{snapXML: map[string]string{
		"s1": extSnap("s1", "", "100", "/pool/s1.qcow2"),
		"s2": extSnap("s2", "s1", "200", "/pool/s2.qcow2"),
	}, cfg: diskCfg("/pool/s2.qcow2")}
	d := snapDomain{
		detailDomain: detailDomain{fakeDomain: fakeDomain{uuid: "vm-1", name: "a", state: state, created: &w.started}, persistent: true, snaps: snapInfos(st)},
		st:           st,
	}
	c := &fakeConn{}
	c.poolInfos = []libvirt.PoolInfo{{Name: "default", Active: true, Available: 1 << 40, XML: `<pool type="dir"><name>default</name><target><path>/pool</path></target></pool>`}}
	c.poolVols = map[string][]libvirt.VolumeInfo{"default": {
		{Name: "base.qcow2", Path: "/pool/base.qcow2", Format: "qcow2", Capacity: 10 << 30},
		{Name: "s1.qcow2", Path: "/pool/s1.qcow2", Format: "qcow2", Capacity: 10 << 30},
		{Name: "s2.qcow2", Path: "/pool/s2.qcow2", Format: "qcow2", Capacity: 10 << 30},
	}}
	dc := detailConn{fakeConn: c, dom: d.detailDomain}
	hv := libvirt.New("qemu:///system", func(string) (libvirt.Conn, error) { return snapConn{dc, d}, nil })
	w.tools(hv)
	w.hv, w.st, w.c = hv, st, c
	return w
}

// tools gives hv a qemu-img that answers `info` from w.backing and records `commit`.
func (w *extWorld) tools(hv *libvirt.Hypervisor) {
	hv.SetToolFinder(func(name string) (string, error) { return "/usr/bin/" + name, nil })
	hv.SetToolRunner(func(_ string, args ...string) ([]byte, error) {
		switch args[0] {
		case "info":
			path := args[len(args)-1]
			info := map[string]string{"format": "qcow2"}
			if b, ok := w.backing[path]; ok {
				info["full-backing-filename"], info["backing-filename-format"] = b, "qcow2"
			}
			return json.Marshal(info)
		case "commit":
			w.ran = append(w.ran, args)
			return nil, w.commitErr
		}
		return nil, fmt.Errorf("unexpected qemu-img %v", args)
	})
}

func (w *extWorld) top(t *testing.T) string {
	t.Helper()
	i := strings.Index(w.st.cfg, `<source file="`)
	rest := w.st.cfg[i+len(`<source file="`):]
	return rest[:strings.Index(rest, `"`)]
}

func TestDeleteExternalSnapshotMergesTheNewestIntoItsBase(t *testing.T) {
	w := newExtWorld(t, lv.DOMAIN_SHUTOFF)
	// Only s2 is on the disk: make s1 the newest by forgetting s2 first.
	w.backing = map[string]string{"/pool/s1.qcow2": "/pool/base.qcow2"}
	w.st.cfg = diskCfg("/pool/s1.qcow2")
	w.st.snapXML["s1"] = extSnap("s1", "", "100", "/pool/s1.qcow2")
	delete(w.st.snapXML, "s2")
	w.hv = rebuildSnaps(w)

	hv := w.hv
	if err := hv.DeleteSnapshot(context.Background(), &agentv1.DeleteSnapshotCommand{VmUuid: "vm-1", Name: "s1"}); err != nil {
		t.Fatal(err)
	}
	if want := [][]string{{"commit", "-f", "qcow2", "-d", "--", "/pool/s1.qcow2"}}; !reflect.DeepEqual(w.ran, want) {
		t.Fatalf("qemu-img = %v", w.ran)
	}
	if got := w.top(t); got != "/pool/base.qcow2" {
		t.Fatalf("the disk uses %s, want the base", got)
	}
	if !reflect.DeepEqual(w.c.removedByPath, []string{"/pool/s1.qcow2"}) {
		t.Fatalf("deleted files = %v", w.c.removedByPath)
	}
	if !reflect.DeepEqual(w.st.deletedAll, []string{"s1"}) || w.st.deleteFlags != lv.DOMAIN_SNAPSHOT_DELETE_METADATA_ONLY {
		t.Fatalf("snapshot deletes = %v %v", w.st.deletedAll, w.st.deleteFlags)
	}
}

func TestDeleteExternalSnapshotNeedsAShutOffVMAndTheNewestSnapshot(t *testing.T) {
	ctx := context.Background()
	run := newExtWorld(t, lv.DOMAIN_RUNNING)
	if err := run.hv.DeleteSnapshot(ctx, &agentv1.DeleteSnapshotCommand{VmUuid: "vm-1", Name: "s2"}); !errors.Is(err, hypervisor.ErrInvalidState) || len(run.ran) != 0 {
		t.Fatalf("running VM: %v %v", err, run.ran)
	}

	w := newExtWorld(t, lv.DOMAIN_SHUTOFF)
	// s1 has a child: libvirt's own rule.
	if err := w.hv.DeleteSnapshot(ctx, &agentv1.DeleteSnapshotCommand{VmUuid: "vm-1", Name: "s1"}); !errors.Is(err, hypervisor.ErrInvalidState) || !strings.Contains(err.Error(), "has children") {
		t.Fatalf("with a child: %v", err)
	}
	if len(w.ran) != 0 || len(w.c.removedByPath) != 0 || len(w.st.deletedAll) != 0 {
		t.Fatal("something changed on a refusal")
	}
}

func TestDeleteExternalSnapshotWithChildrenMergesNewestFirst(t *testing.T) {
	w := newExtWorld(t, lv.DOMAIN_SHUTOFF)
	if err := w.hv.DeleteSnapshot(context.Background(), &agentv1.DeleteSnapshotCommand{VmUuid: "vm-1", Name: "s1", WithChildren: true}); err != nil {
		t.Fatal(err)
	}
	if len(w.ran) != 2 || w.ran[0][5] != "/pool/s2.qcow2" || w.ran[1][5] != "/pool/s1.qcow2" {
		t.Fatalf("merge order = %v", w.ran)
	}
	if got := w.top(t); got != "/pool/base.qcow2" {
		t.Fatalf("the disk uses %s", got)
	}
	if !reflect.DeepEqual(w.c.removedByPath, []string{"/pool/s2.qcow2", "/pool/s1.qcow2"}) || !reflect.DeepEqual(w.st.deletedAll, []string{"s2", "s1"}) {
		t.Fatalf("deleted %v, forgot %v", w.c.removedByPath, w.st.deletedAll)
	}
}

func TestDeleteExternalChildrenOnlyKeepsTheSnapshot(t *testing.T) {
	w := newExtWorld(t, lv.DOMAIN_SHUTOFF)
	if err := w.hv.DeleteSnapshot(context.Background(), &agentv1.DeleteSnapshotCommand{VmUuid: "vm-1", Name: "s1", ChildrenOnly: true}); err != nil {
		t.Fatal(err)
	}
	if len(w.ran) != 1 || w.ran[0][5] != "/pool/s2.qcow2" || w.top(t) != "/pool/s1.qcow2" {
		t.Fatalf("ran %v, disk %s", w.ran, w.top(t))
	}
	if !reflect.DeepEqual(w.st.deletedAll, []string{"s2"}) {
		t.Fatalf("forgot %v", w.st.deletedAll)
	}
}

func TestDeleteExternalFailedMergeChangesNothingElse(t *testing.T) {
	w := newExtWorld(t, lv.DOMAIN_SHUTOFF)
	w.commitErr = errors.New("qemu-img: disk full")
	err := w.hv.DeleteSnapshot(context.Background(), &agentv1.DeleteSnapshotCommand{VmUuid: "vm-1", Name: "s2"})
	if err == nil || !strings.Contains(err.Error(), "merging /pool/s2.qcow2") {
		t.Fatalf("err = %v", err)
	}
	if w.top(t) != "/pool/s2.qcow2" || len(w.c.removedByPath) != 0 || len(w.st.deletedAll) != 0 {
		t.Fatalf("after a failed merge: disk %s, deleted %v, forgot %v", w.top(t), w.c.removedByPath, w.st.deletedAll)
	}
}

func TestRevertExternalSnapshotMakesAFreshOverlayAndForgetsTheNewerOnes(t *testing.T) {
	w := newExtWorld(t, lv.DOMAIN_SHUTOFF)
	if err := w.hv.RevertSnapshot(context.Background(), &agentv1.RevertSnapshotCommand{VmUuid: "vm-1", Name: "s1"}); err != nil {
		t.Fatal(err)
	}
	// New overlays on the base: a temporary one, then s1 again.
	if want := []string{"default/s1.qcow2.revert<-base.qcow2", "default/s1.qcow2<-base.qcow2"}; !reflect.DeepEqual(w.c.backed, want) {
		t.Fatalf("new overlays = %v", w.c.backed)
	}
	// The old overlays and the temporary one are deleted.
	if want := []string{"/pool/s2.qcow2", "/pool/s1.qcow2", "/pool/s1.qcow2.revert"}; !reflect.DeepEqual(w.c.removedByPath, want) {
		t.Fatalf("deleted = %v", w.c.removedByPath)
	}
	if got := w.top(t); got != "/pool/s1.qcow2" {
		t.Fatalf("the disk uses %s, want s1's own overlay", got)
	}
	if !reflect.DeepEqual(w.st.deletedAll, []string{"s2"}) || w.st.deleteFlags != lv.DOMAIN_SNAPSHOT_DELETE_METADATA_ONLY {
		t.Fatalf("forgot %v %v", w.st.deletedAll, w.st.deleteFlags)
	}
	if len(w.c.defined) != 2 || !strings.Contains(w.c.defined[0], "/pool/s1.qcow2.revert") || strings.Contains(w.c.defined[1], ".revert") {
		t.Fatalf("definitions = %v", w.c.defined)
	}
	if w.started != 0 {
		t.Fatal("the VM was started without being asked")
	}
}

func TestRevertExternalSnapshotCanStartTheVM(t *testing.T) {
	w := newExtWorld(t, lv.DOMAIN_SHUTOFF)
	if err := w.hv.RevertSnapshot(context.Background(), &agentv1.RevertSnapshotCommand{VmUuid: "vm-1", Name: "s2", Start: true}); err != nil {
		t.Fatal(err)
	}
	if w.started != 1 || len(w.st.deletedAll) != 0 {
		t.Fatalf("started %d, forgot %v", w.started, w.st.deletedAll)
	}
	if want := []string{"/pool/s2.qcow2", "/pool/s2.qcow2.revert"}; !reflect.DeepEqual(w.c.removedByPath, want) {
		t.Fatalf("deleted = %v", w.c.removedByPath)
	}
}

func TestRevertExternalSnapshotRefusesBeforeChangingAnything(t *testing.T) {
	ctx := context.Background()
	cmd := &agentv1.RevertSnapshotCommand{VmUuid: "vm-1", Name: "s1"}
	untouched := func(t *testing.T, w *extWorld) {
		t.Helper()
		if len(w.c.backed) != 0 || len(w.c.removedByPath) != 0 || len(w.c.defined) != 0 || len(w.st.deletedAll) != 0 {
			t.Fatalf("something changed: %v %v %v %v", w.c.backed, w.c.removedByPath, w.c.defined, w.st.deletedAll)
		}
	}
	t.Run("running", func(t *testing.T) {
		w := newExtWorld(t, lv.DOMAIN_RUNNING)
		if err := w.hv.RevertSnapshot(ctx, cmd); !errors.Is(err, hypervisor.ErrInvalidState) {
			t.Fatalf("err = %v", err)
		}
		untouched(t, w)
	})
	t.Run("with memory", func(t *testing.T) {
		w := newExtWorld(t, lv.DOMAIN_SHUTOFF)
		w.st.snapXML["s1"] = strings.Replace(w.st.snapXML["s1"], `<memory snapshot="no"/>`, `<memory snapshot="external" file="/pool/s1.save"/>`, 1)
		if err := w.hv.RevertSnapshot(ctx, cmd); !errors.Is(err, hypervisor.ErrUnsupported) {
			t.Fatalf("err = %v", err)
		}
		untouched(t, w)
	})
	t.Run("another branch", func(t *testing.T) {
		w := newExtWorld(t, lv.DOMAIN_SHUTOFF)
		w.st.snapXML["s1"] = extSnap("s1", "", "100", "/pool/elsewhere.qcow2")
		if err := w.hv.RevertSnapshot(ctx, cmd); !errors.Is(err, hypervisor.ErrInvalidState) || !strings.Contains(err.Error(), "another branch") {
			t.Fatalf("err = %v", err)
		}
		untouched(t, w)
	})
	t.Run("image outside the pools", func(t *testing.T) {
		w := newExtWorld(t, lv.DOMAIN_SHUTOFF)
		w.c.poolVols["default"] = w.c.poolVols["default"][:2] // s2 is not a volume any more
		if err := w.hv.RevertSnapshot(ctx, cmd); !errors.Is(err, hypervisor.ErrInvalidState) || !strings.Contains(err.Error(), "not a volume of a storage pool") {
			t.Fatalf("err = %v", err)
		}
		untouched(t, w)
	})
	t.Run("an interrupted revert left a temporary overlay", func(t *testing.T) {
		w := newExtWorld(t, lv.DOMAIN_SHUTOFF)
		w.c.poolVols["default"] = append(w.c.poolVols["default"], libvirt.VolumeInfo{Name: "s1.qcow2.revert", Path: "/pool/s1.qcow2.revert"})
		if err := w.hv.RevertSnapshot(ctx, cmd); !errors.Is(err, hypervisor.ErrAlreadyExists) {
			t.Fatalf("err = %v", err)
		}
		untouched(t, w)
	})
}

func TestRevertExternalLeavesAWorkingVMWhenADeleteFails(t *testing.T) {
	w := newExtWorld(t, lv.DOMAIN_SHUTOFF)
	w.c.removeByPathOf = map[string]error{"/pool/s2.qcow2": errors.New("device busy")}
	err := w.hv.RevertSnapshot(context.Background(), &agentv1.RevertSnapshotCommand{VmUuid: "vm-1", Name: "s1"})
	if err == nil || !strings.Contains(err.Error(), "the VM runs on /pool/s1.qcow2.revert") {
		t.Fatalf("err = %v", err)
	}
	// The VM points at the temporary overlay, which sits on the base: it still starts.
	if got := w.top(t); got != "/pool/s1.qcow2.revert" || len(w.st.deletedAll) != 0 {
		t.Fatalf("disk %s, forgot %v", got, w.st.deletedAll)
	}
}

func TestCloneRefusesAVMWithSnapshots(t *testing.T) {
	w := newExtWorld(t, lv.DOMAIN_SHUTOFF)
	_, err := w.hv.CloneVM(context.Background(), &agentv1.CloneVmCommand{SourceUuid: "vm-1", Name: "copy"})
	if !errors.Is(err, hypervisor.ErrInvalidState) || !strings.Contains(err.Error(), "2 snapshot") || len(w.c.cloned) != 0 {
		t.Fatalf("err = %v, cloned %v", err, w.c.cloned)
	}
}

func TestDeleteVMWithSnapshotFilesRemovesTheChainAndTheMemoryFiles(t *testing.T) {
	w := newExtWorld(t, lv.DOMAIN_SHUTOFF)
	w.st.cfg = `<domain><devices>
<disk type="file" device="disk"><driver name="qemu" type="qcow2"/><source file="/pool/s2.qcow2"/>
<backingStore type="file"><format type="qcow2"/><source file="/pool/s1.qcow2"/><backingStore type="file"><format type="qcow2"/><source file="/pool/base.qcow2"/><backingStore/></backingStore></backingStore>
<target dev="vda"/></disk>
<disk type="file" device="cdrom"><source file="/iso/a.iso"/><target dev="sda"/><readonly/></disk></devices></domain>`
	w.st.snapXML["s1"] = strings.Replace(w.st.snapXML["s1"], `<memory snapshot="no"/>`, `<memory snapshot="external" file="/pool/s1.save"/>`, 1)
	w.hv = rebuildSnaps(w)

	got, err := w.hv.DeleteVM(context.Background(), "vm-1", false, []string{"/pool/s2.qcow2"}, true)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"/pool/s2.qcow2", "/pool/base.qcow2", "/pool/s1.qcow2", "/pool/s1.save"}
	if !sameSet(got.Removed, want) {
		t.Fatalf("removed = %v, want %v", got.Removed, want)
	}
	for _, f := range got.Removed {
		if strings.Contains(f, "a.iso") {
			t.Fatal("a CD-ROM image was deleted")
		}
	}
}

// libvirt leaves <backingStore> out of the saved definition of a VM that was off when the snapshots
// were taken: the chain is then read from the images with qemu-img.
func TestDeleteVMReadsTheChainFromTheImagesWhenTheDefinitionHasNone(t *testing.T) {
	w := newExtWorld(t, lv.DOMAIN_SHUTOFF)
	w.st.cfg = diskCfg("/pool/s2.qcow2")
	w.hv = rebuildSnaps(w)

	got, err := w.hv.DeleteVM(context.Background(), "vm-1", false, []string{"/pool/s2.qcow2"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"/pool/s2.qcow2", "/pool/s1.qcow2", "/pool/base.qcow2"}; !sameSet(got.Removed, want) {
		t.Fatalf("removed = %v, want %v", got.Removed, want)
	}
}

func TestDeleteVMKeepsTheChainWhenTheDiskStaysOrAnotherVMUsesIt(t *testing.T) {
	w := newExtWorld(t, lv.DOMAIN_SHUTOFF)
	w.st.cfg = `<domain><devices>
<disk type="file" device="disk"><driver name="qemu" type="qcow2"/><source file="/pool/s2.qcow2"/>
<backingStore type="file"><source file="/pool/s1.qcow2"/><backingStore type="file"><source file="/pool/base.qcow2"/></backingStore></backingStore><target dev="vda"/></disk>
</devices></domain>`
	w.hv = rebuildSnaps(w)

	// The disk stays (no paths chosen): nothing of its chain may go.
	got, err := w.hv.DeleteVM(context.Background(), "vm-1", false, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Removed) != 0 || len(w.c.removedByPath) != 0 {
		t.Fatalf("removed %v although the disk stays", got.Removed)
	}
	if !strings.Contains(strings.Join(got.Kept, "|"), "a disk that stays needs it") {
		t.Fatalf("kept = %v", got.Kept)
	}

	// Another VM uses the base image.
	w.c.others = []fakeDomain{{uuid: "vm-2", configXML: domainWith(diskXML("disk", "/pool/base.qcow2", ""))}}
	got, err = w.hv.DeleteVM(context.Background(), "vm-1", false, []string{"/pool/s2.qcow2"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if sameSet(got.Removed, []string{"/pool/base.qcow2"}) || strings.Join(got.Removed, ",") == "" || !strings.Contains(strings.Join(got.Kept, "|"), "/pool/base.qcow2 (used by another VM)") {
		t.Fatalf("removed %v, kept %v", got.Removed, got.Kept)
	}
}

func TestDeleteVMKeepsTheSnapshotFilesWhenADiskThatStaysCannotBeRead(t *testing.T) {
	w := newExtWorld(t, lv.DOMAIN_SHUTOFF)
	w.st.cfg = `<domain><devices>
<disk type="file" device="disk"><driver name="qemu" type="qcow2"/><source file="/pool/s2.qcow2"/><target dev="vda"/></disk>
<disk type="file" device="disk"><driver name="qemu" type="qcow2"/><source file="/pool/stays.qcow2"/><target dev="vdb"/></disk>
</devices></domain>`
	w.hv = rebuildSnaps(w)
	w.hv.SetToolRunner(func(_ string, args ...string) ([]byte, error) {
		img := args[len(args)-1]
		if img == "/pool/stays.qcow2" {
			return nil, errors.New("exit status 1")
		}
		return json.Marshal(map[string]string{"format": "qcow2", "full-backing-filename": w.backing[img]})
	})
	got, err := w.hv.DeleteVM(context.Background(), "vm-1", false, []string{"/pool/s2.qcow2"}, true)
	if err != nil {
		t.Fatal(err)
	}
	// Not even the chosen disk goes: the one that stays may be built on it.
	kept := strings.Join(got.Kept, "|")
	if len(got.Removed) != 0 || !strings.Contains(kept, "/pool/stays.qcow2 cannot be read") || !strings.Contains(kept, "/pool/s1.qcow2") {
		t.Fatalf("removed %v, kept %v", got.Removed, got.Kept)
	}
}

func TestDeleteVMWithoutTheOptionLeavesSnapshotFiles(t *testing.T) {
	w := newExtWorld(t, lv.DOMAIN_SHUTOFF)
	got, err := w.hv.DeleteVM(context.Background(), "vm-1", true, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range got.Removed {
		if strings.Contains(f, "base.qcow2") || strings.Contains(f, "s1.qcow2") {
			t.Fatalf("snapshot file %s deleted without the option", f)
		}
	}
}

// rebuildSnaps makes the Hypervisor of w see the snapshots of w.st (after a test edited them).
func rebuildSnaps(w *extWorld) *libvirt.Hypervisor {
	d := snapDomain{
		detailDomain: detailDomain{fakeDomain: fakeDomain{uuid: "vm-1", name: "a", state: lv.DOMAIN_SHUTOFF, created: &w.started}, persistent: true, snaps: snapInfos(w.st)},
		st:           w.st,
	}
	dc := detailConn{fakeConn: w.c, dom: d.detailDomain}
	hv := libvirt.New("qemu:///system", func(string) (libvirt.Conn, error) { return snapConn{dc, d}, nil })
	w.tools(hv)
	return hv
}

// snapInfos lists the snapshots st has, s1 then s2.
func snapInfos(st *snapState) []libvirt.SnapshotInfo {
	var out []libvirt.SnapshotInfo
	for _, n := range []string{"s1", "s2"} {
		if x, ok := st.snapXML[n]; ok {
			out = append(out, libvirt.SnapshotInfo{Name: n, XML: x, Current: n == "s2"})
		}
	}
	return out
}

func sameSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	m := map[string]int{}
	for _, x := range a {
		m[x]++
	}
	for _, x := range b {
		m[x]--
	}
	for _, n := range m {
		if n != 0 {
			return false
		}
	}
	return true
}
