package libvirt_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/virtmm/svmm-agent/internal/hypervisor"
	"github.com/virtmm/svmm-agent/internal/libvirt"
	"github.com/virtmm/svmm-agent/internal/progress"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
	lv "libvirt.org/go/libvirt"
)

const (
	qcowDisks = `<domain><devices>
<disk type="file" device="disk"><driver name="qemu" type="qcow2"/><source file="/i/a.qcow2"/><target dev="vda"/></disk>
<disk type="file" device="cdrom"><driver name="qemu" type="raw"/><source file="/i/a.iso"/><target dev="sda"/><readonly/></disk>
</devices></domain>`
	rawDisk = `<domain><devices>
<disk type="file" device="disk"><driver name="qemu" type="qcow2"/><source file="/i/a.qcow2"/><target dev="vda"/></disk>
<disk type="file" device="disk"><source file="/i/b.img"/><target dev="vdb"/></disk>
</devices></domain>`

	internalSnap = `<domainsnapshot><name>%s</name><parent><name>%s</name></parent><memory snapshot="no"/></domainsnapshot>`
)

// snapState records what the snapshot-capable fake domain was asked.
type snapState struct {
	autostart                 *bool
	undefine                  *lv.DomainUndefineFlagsValues
	snapXML                   map[string]string
	createdXML                []string
	createFlags               lv.DomainSnapshotCreateFlags
	reverted                  string
	revertFlags               lv.DomainSnapshotRevertFlags
	deleted                   string
	deleteFlags               lv.DomainSnapshotDeleteFlags
	createErr, lookupErr, err error
}

// snapDomain is a detailDomain that can also edit its definition and manage snapshots.
type snapDomain struct {
	detailDomain
	st *snapState
}

func (d snapDomain) SetAutostart(on bool) error {
	d.st.autostart = &on
	return d.st.err
}
func (d snapDomain) UndefineFlags(f lv.DomainUndefineFlagsValues) error {
	d.st.undefine = &f
	return d.st.err
}
func (d snapDomain) CreateSnapshot(xml string, f lv.DomainSnapshotCreateFlags) error {
	d.st.createdXML = append(d.st.createdXML, xml)
	d.st.createFlags = f
	return d.st.createErr
}
func (d snapDomain) SnapshotXML(name string) (string, error) {
	if d.st.lookupErr != nil {
		return "", d.st.lookupErr
	}
	if x, ok := d.st.snapXML[name]; ok {
		return x, nil
	}
	return "", lv.Error{Code: lv.ERR_NO_DOMAIN_SNAPSHOT, Message: "no snapshot"}
}
func (d snapDomain) RevertSnapshot(name string, f lv.DomainSnapshotRevertFlags) error {
	d.st.reverted, d.st.revertFlags = name, f
	return d.st.err
}
func (d snapDomain) DeleteSnapshot(name string, f lv.DomainSnapshotDeleteFlags) error {
	d.st.deleted, d.st.deleteFlags = name, f
	return d.st.err
}

func snapHV(state lv.DomainState, domXML string, persistent bool) (*libvirt.Hypervisor, *snapState) {
	st := &snapState{snapXML: map[string]string{}}
	d := snapDomain{
		detailDomain: detailDomain{fakeDomain: fakeDomain{uuid: "vm-1", name: "a", state: state, configXML: domXML}, persistent: persistent},
		st:           st,
	}
	c := detailConn{fakeConn: &fakeConn{}, dom: d.detailDomain}
	return libvirt.New("qemu:///system", func(string) (libvirt.Conn, error) { return snapConn{c, d}, nil }), st
}

// snapConn hands out the snapDomain instead of the plain detailDomain.
type snapConn struct {
	detailConn
	d snapDomain
}

func (c snapConn) ListDomains() ([]libvirt.Domain, error) { return []libvirt.Domain{c.d}, nil }
func (c snapConn) LookupDomain(uuid string) (libvirt.Domain, error) {
	if uuid != c.d.uuid {
		return nil, lv.Error{Code: lv.ERR_NO_DOMAIN}
	}
	return c.d, nil
}

func TestSetAutostart(t *testing.T) {
	ctx := context.Background()
	hv, st := snapHV(lv.DOMAIN_SHUTOFF, qcowDisks, true)
	if err := hv.SetAutostart(ctx, "vm-1", true); err != nil || st.autostart == nil || !*st.autostart {
		t.Fatalf("err = %v, autostart = %v", err, st.autostart)
	}
	if err := hv.SetAutostart(ctx, "nope", true); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Fatalf("unknown VM: %v", err)
	}
	st.err = errors.New("boom")
	if err := hv.SetAutostart(ctx, "vm-1", false); err == nil {
		t.Fatal("a libvirt failure was swallowed")
	}

	hv, st = snapHV(lv.DOMAIN_RUNNING, qcowDisks, false)
	if err := hv.SetAutostart(ctx, "vm-1", true); !errors.Is(err, hypervisor.ErrInvalidState) || st.autostart != nil {
		t.Fatalf("transient VM: %v", err)
	}

	// A domain that cannot edit its definition.
	hv, _ = newHV(lv.DOMAIN_RUNNING)
	if err := hv.SetAutostart(ctx, "vm-1", true); !errors.Is(err, hypervisor.ErrUnsupported) {
		t.Fatalf("plain domain: %v", err)
	}
}

func TestUndefineVMFlagsFollowTheCommand(t *testing.T) {
	ctx := context.Background()
	hv, st := snapHV(lv.DOMAIN_SHUTOFF, qcowDisks, true)
	cmd := &agentv1.UndefineVmCommand{VmUuid: "vm-1", RequireShutoff: true, RemoveNvram: true, RemoveSnapshotMetadata: true, RemoveManagedSave: true}
	if err := hv.UndefineVM(ctx, cmd); err != nil {
		t.Fatal(err)
	}
	all := lv.DOMAIN_UNDEFINE_NVRAM | lv.DOMAIN_UNDEFINE_SNAPSHOTS_METADATA | lv.DOMAIN_UNDEFINE_MANAGED_SAVE
	if st.undefine == nil || *st.undefine != all {
		t.Fatalf("flags = %v", st.undefine)
	}
	if err := hv.UndefineVM(ctx, &agentv1.UndefineVmCommand{VmUuid: "vm-1"}); err != nil || *st.undefine != 0 {
		t.Fatalf("no flags: %v %v", err, *st.undefine)
	}
	if err := hv.UndefineVM(ctx, &agentv1.UndefineVmCommand{VmUuid: "nope"}); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Fatalf("unknown VM: %v", err)
	}

	hv, st = snapHV(lv.DOMAIN_RUNNING, qcowDisks, true)
	err := hv.UndefineVM(ctx, &agentv1.UndefineVmCommand{VmUuid: "vm-1", RequireShutoff: true})
	if !errors.Is(err, hypervisor.ErrInvalidState) || st.undefine != nil {
		t.Fatalf("running VM with require_shutoff: %v", err)
	}
	if err := hv.UndefineVM(ctx, &agentv1.UndefineVmCommand{VmUuid: "vm-1"}); err != nil || st.undefine == nil {
		t.Fatalf("running VM without it: %v", err)
	}

	// libvirt's own refusal (snapshots in the way) is an invalid state, with its message.
	st.err = lv.Error{Code: lv.ERR_OPERATION_INVALID, Message: "cannot delete inactive domain with 2 snapshots"}
	err = hv.UndefineVM(ctx, &agentv1.UndefineVmCommand{VmUuid: "vm-1"})
	if got := hv.ClassifyError(err); !errors.Is(got, hypervisor.ErrInvalidState) || !strings.Contains(got.Error(), "2 snapshots") {
		t.Fatalf("refusal: %v", got)
	}

	hv, _ = newHV(lv.DOMAIN_SHUTOFF)
	if err := hv.UndefineVM(ctx, &agentv1.UndefineVmCommand{VmUuid: "vm-1"}); !errors.Is(err, hypervisor.ErrUnsupported) {
		t.Fatalf("plain domain: %v", err)
	}
}

func TestCreateInternalSnapshot(t *testing.T) {
	var steps []string
	ctx := progress.WithReporter(context.Background(), func(u progress.Update) {
		if u.Percent != -1 {
			t.Errorf("progress %v has a percentage", u)
		}
		steps = append(steps, u.Message)
	})
	hv, st := snapHV(lv.DOMAIN_SHUTOFF, qcowDisks, true)
	name, err := hv.CreateSnapshot(ctx, &agentv1.CreateSnapshotCommand{VmUuid: "vm-1", Name: "before", Description: "pre-upgrade"})
	if err != nil || name != "before" {
		t.Fatalf("name = %q err = %v", name, err)
	}
	if st.createFlags != 0 || len(st.createdXML) != 1 ||
		!strings.Contains(st.createdXML[0], "<name>before</name>") || !strings.Contains(st.createdXML[0], "pre-upgrade") ||
		strings.Contains(st.createdXML[0], `snapshot="external"`) {
		t.Fatalf("flags = %v xml = %v", st.createFlags, st.createdXML)
	}
	if strings.Join(steps, ",") != "Taking snapshot,Done" {
		t.Fatalf("steps = %v", steps)
	}

	// Running with memory: the memory goes inside the image; quiesce freezes first.
	steps = nil
	hv, st = snapHV(lv.DOMAIN_RUNNING, qcowDisks, true)
	_, err = hv.CreateSnapshot(ctx, &agentv1.CreateSnapshotCommand{VmUuid: "vm-1", Name: "live", Memory: true, Quiesce: true})
	if err != nil || !strings.Contains(st.createdXML[0], `<memory snapshot="internal"`) {
		t.Fatalf("err = %v xml = %v", err, st.createdXML)
	}
	if st.createFlags != lv.DOMAIN_SNAPSHOT_CREATE_QUIESCE || strings.Join(steps, ",") != "Freezing,Taking snapshot,Done" {
		t.Fatalf("flags = %v steps = %v", st.createFlags, steps)
	}

	// Without a name the agent picks one.
	hv, _ = snapHV(lv.DOMAIN_SHUTOFF, qcowDisks, true)
	name, err = hv.CreateSnapshot(context.Background(), &agentv1.CreateSnapshotCommand{VmUuid: "vm-1"})
	if err != nil || !strings.HasPrefix(name, "snap-") {
		t.Fatalf("generated name = %q err = %v", name, err)
	}
}

func TestCreateSnapshotRefusals(t *testing.T) {
	ctx := context.Background()
	ext := agentv1.CreateSnapshotCommand_KIND_EXTERNAL
	cases := []struct {
		name   string
		state  lv.DomainState
		xml    string
		cmd    *agentv1.CreateSnapshotCommand
		want   error
		inText string
	}{
		{"memory of a stopped VM", lv.DOMAIN_SHUTOFF, qcowDisks, &agentv1.CreateSnapshotCommand{Name: "s", Memory: true}, hypervisor.ErrInvalidState, "running VM"},
		{"quiesce of a stopped VM", lv.DOMAIN_SHUTOFF, qcowDisks, &agentv1.CreateSnapshotCommand{Name: "s", Quiesce: true}, hypervisor.ErrInvalidState, "running VM"},
		{"internal of a running VM without memory", lv.DOMAIN_RUNNING, qcowDisks, &agentv1.CreateSnapshotCommand{Name: "s"}, hypervisor.ErrInvalidState, "memory"},
		{"external with memory", lv.DOMAIN_RUNNING, qcowDisks, &agentv1.CreateSnapshotCommand{Name: "s", Kind: ext, Memory: true}, hypervisor.ErrUnsupported, "memory"},
		{"internal on a raw disk", lv.DOMAIN_SHUTOFF, rawDisk, &agentv1.CreateSnapshotCommand{Name: "s"}, hypervisor.ErrInvalidState, "qcow2 disks, but disk vdb is raw"},
		{"broken definition", lv.DOMAIN_SHUTOFF, "<not xml", &agentv1.CreateSnapshotCommand{Name: "s"}, nil, "definition"},
	}
	for _, tc := range cases {
		hv, st := snapHV(tc.state, tc.xml, true)
		tc.cmd.VmUuid = "vm-1"
		_, err := hv.CreateSnapshot(ctx, tc.cmd)
		if err == nil || (tc.want != nil && !errors.Is(err, tc.want)) || !strings.Contains(err.Error(), tc.inText) || len(st.createdXML) != 0 {
			t.Errorf("%s: err = %v, created %v", tc.name, err, st.createdXML)
		}
	}

	// A taken name.
	hv, st := snapHV(lv.DOMAIN_SHUTOFF, qcowDisks, true)
	st.snapXML["taken"] = "<domainsnapshot/>"
	if _, err := hv.CreateSnapshot(ctx, &agentv1.CreateSnapshotCommand{VmUuid: "vm-1", Name: "taken"}); !errors.Is(err, hypervisor.ErrAlreadyExists) {
		t.Fatalf("duplicate: %v", err)
	}
	// A lookup that fails for another reason is not taken for "free".
	st.lookupErr = errors.New("libvirt down")
	if _, err := hv.CreateSnapshot(ctx, &agentv1.CreateSnapshotCommand{VmUuid: "vm-1", Name: "x"}); err == nil || len(st.createdXML) != 0 {
		t.Fatalf("lookup failure: %v", err)
	}
	if _, err := hv.CreateSnapshot(ctx, &agentv1.CreateSnapshotCommand{VmUuid: "nope", Name: "x"}); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Fatalf("unknown VM: %v", err)
	}

	// A guest agent that does not answer, from the code and from the text.
	for _, e := range []error{
		lv.Error{Code: lv.ERR_AGENT_UNRESPONSIVE, Message: "Guest agent is not responding"},
		lv.Error{Code: lv.ERR_INTERNAL_ERROR, Message: "argument unsupported: QEMU guest agent is not configured"},
	} {
		hv, st = snapHV(lv.DOMAIN_RUNNING, qcowDisks, true)
		st.createErr = e
		_, err := hv.CreateSnapshot(ctx, &agentv1.CreateSnapshotCommand{VmUuid: "vm-1", Name: "q", Memory: true, Quiesce: true})
		if got := hv.ClassifyError(err); !errors.Is(got, hypervisor.ErrInvalidState) || !strings.Contains(got.Error(), "uest agent") {
			t.Errorf("guest agent %v -> %v", e, got)
		}
	}

	hv, _ = newHV(lv.DOMAIN_SHUTOFF)
	if _, err := hv.CreateSnapshot(ctx, &agentv1.CreateSnapshotCommand{VmUuid: "vm-1", Name: "x"}); !errors.Is(err, hypervisor.ErrUnsupported) {
		t.Fatalf("plain domain: %v", err)
	}
}

func TestCreateExternalSnapshotIsDiskOnlyAtomicWithOverlays(t *testing.T) {
	var steps []string
	ctx := progress.WithReporter(context.Background(), func(u progress.Update) { steps = append(steps, u.Step) })
	hv, st := snapHV(lv.DOMAIN_RUNNING, rawDisk, true)
	_, err := hv.CreateSnapshot(ctx, &agentv1.CreateSnapshotCommand{
		VmUuid: "vm-1", Name: "ext", Kind: agentv1.CreateSnapshotCommand_KIND_EXTERNAL, Quiesce: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	want := lv.DOMAIN_SNAPSHOT_CREATE_DISK_ONLY | lv.DOMAIN_SNAPSHOT_CREATE_ATOMIC | lv.DOMAIN_SNAPSHOT_CREATE_QUIESCE
	if st.createFlags != want {
		t.Fatalf("flags = %v, want %v", st.createFlags, want)
	}
	body := st.createdXML[0]
	for _, part := range []string{`<memory snapshot="no"`, `name="vda"`, `name="vdb"`, `snapshot="external"`} {
		if !strings.Contains(body, part) {
			t.Errorf("snapshot XML lacks %s: %s", part, body)
		}
	}
	if strings.Contains(body, "sda") {
		t.Errorf("the CD-ROM is in the snapshot: %s", body)
	}
	if strings.Join(steps, ",") != "freezing,snapshot,done" {
		t.Fatalf("steps = %v", steps)
	}

	// Stopped VM: no quiesce, still an overlay.
	hv, st = snapHV(lv.DOMAIN_SHUTOFF, qcowDisks, true)
	if _, err := hv.CreateSnapshot(context.Background(), &agentv1.CreateSnapshotCommand{VmUuid: "vm-1", Name: "e2", Kind: agentv1.CreateSnapshotCommand_KIND_EXTERNAL}); err != nil ||
		st.createFlags != lv.DOMAIN_SNAPSHOT_CREATE_DISK_ONLY|lv.DOMAIN_SNAPSHOT_CREATE_ATOMIC {
		t.Fatalf("stopped: %v %v", err, st.createFlags)
	}
}

func TestRevertSnapshot(t *testing.T) {
	ctx := context.Background()
	hv, st := snapHV(lv.DOMAIN_SHUTOFF, qcowDisks, true)
	st.snapXML["a"] = `<domainsnapshot><name>a</name><memory snapshot="internal"/></domainsnapshot>`
	st.snapXML["ext"] = `<domainsnapshot><name>ext</name><disks><disk name="vda" snapshot="external"/></disks></domainsnapshot>`

	if err := hv.RevertSnapshot(ctx, &agentv1.RevertSnapshotCommand{VmUuid: "vm-1", Name: "a"}); err != nil || st.reverted != "a" || st.revertFlags != 0 {
		t.Fatalf("plain: %v %v %v", err, st.reverted, st.revertFlags)
	}
	if err := hv.RevertSnapshot(ctx, &agentv1.RevertSnapshotCommand{VmUuid: "vm-1", Name: "a", Start: true, Force: true}); err != nil ||
		st.revertFlags != lv.DOMAIN_SNAPSHOT_REVERT_RUNNING|lv.DOMAIN_SNAPSHOT_REVERT_FORCE {
		t.Fatalf("start+force: %v %v", err, st.revertFlags)
	}
	st.reverted = ""
	err := hv.RevertSnapshot(ctx, &agentv1.RevertSnapshotCommand{VmUuid: "vm-1", Name: "ext"})
	if !errors.Is(err, hypervisor.ErrUnsupported) || !strings.Contains(err.Error(), "revert of external snapshots is not supported yet") || st.reverted != "" {
		t.Fatalf("external: %v", err)
	}
	if err := hv.RevertSnapshot(ctx, &agentv1.RevertSnapshotCommand{VmUuid: "vm-1", Name: "gone"}); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Fatalf("unknown snapshot: %v", err)
	}
	if err := hv.RevertSnapshot(ctx, &agentv1.RevertSnapshotCommand{VmUuid: "nope", Name: "a"}); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Fatalf("unknown VM: %v", err)
	}
	st.lookupErr = errors.New("libvirt down")
	if err := hv.RevertSnapshot(ctx, &agentv1.RevertSnapshotCommand{VmUuid: "vm-1", Name: "a"}); err == nil || errors.Is(err, hypervisor.ErrNotFound) {
		t.Fatalf("lookup failure: %v", err)
	}
	st.lookupErr = nil
	st.snapXML["bad"] = "<domainsnapshot"
	if err := hv.RevertSnapshot(ctx, &agentv1.RevertSnapshotCommand{VmUuid: "vm-1", Name: "bad"}); err == nil {
		t.Fatal("an unreadable snapshot definition was accepted")
	}

	// libvirt's warning about a risky revert is an invalid state the operator can force.
	got := hv.ClassifyError(lv.Error{Code: lv.ERR_SNAPSHOT_REVERT_RISKY, Message: "revert requires force"})
	if !errors.Is(got, hypervisor.ErrInvalidState) {
		t.Fatalf("risky revert: %v", got)
	}

	hv, _ = newHV(lv.DOMAIN_SHUTOFF)
	if err := hv.RevertSnapshot(ctx, &agentv1.RevertSnapshotCommand{VmUuid: "vm-1", Name: "a"}); !errors.Is(err, hypervisor.ErrUnsupported) {
		t.Fatalf("plain domain: %v", err)
	}
}

func TestDeleteSnapshot(t *testing.T) {
	ctx := context.Background()
	_, st := snapHV(lv.DOMAIN_SHUTOFF, qcowDisks, true)
	st.snapXML["root"] = `<domainsnapshot><name>root</name></domainsnapshot>`
	st.snapXML["leaf"] = `<domainsnapshot><name>leaf</name><parent><name>root</name></parent></domainsnapshot>`
	st.snapXML["ext"] = `<domainsnapshot><name>ext</name><disks><disk name="vda" snapshot="external"/></disks></domainsnapshot>`
	hv := withSnapshots(st, "root", "leaf")

	if err := hv.DeleteSnapshot(ctx, &agentv1.DeleteSnapshotCommand{VmUuid: "vm-1", Name: "leaf"}); err != nil || st.deleted != "leaf" || st.deleteFlags != 0 {
		t.Fatalf("leaf: %v %v %v", err, st.deleted, st.deleteFlags)
	}
	st.deleted = ""
	err := hv.DeleteSnapshot(ctx, &agentv1.DeleteSnapshotCommand{VmUuid: "vm-1", Name: "root"})
	if !errors.Is(err, hypervisor.ErrInvalidState) || !strings.Contains(err.Error(), "children") || st.deleted != "" {
		t.Fatalf("children without flags: %v", err)
	}
	for flag, want := range map[string]lv.DomainSnapshotDeleteFlags{
		"with_children": lv.DOMAIN_SNAPSHOT_DELETE_CHILDREN,
		"children_only": lv.DOMAIN_SNAPSHOT_DELETE_CHILDREN_ONLY,
		"metadata_only": lv.DOMAIN_SNAPSHOT_DELETE_METADATA_ONLY,
	} {
		cmd := &agentv1.DeleteSnapshotCommand{VmUuid: "vm-1", Name: "root"}
		switch flag {
		case "with_children":
			cmd.WithChildren = true
		case "children_only":
			cmd.ChildrenOnly = true
		default:
			cmd.MetadataOnly = true
		}
		if err := hv.DeleteSnapshot(ctx, cmd); err != nil || st.deleteFlags != want {
			t.Errorf("%s: %v flags %v want %v", flag, err, st.deleteFlags, want)
		}
	}

	st.deleted = ""
	err = hv.DeleteSnapshot(ctx, &agentv1.DeleteSnapshotCommand{VmUuid: "vm-1", Name: "ext"})
	if !errors.Is(err, hypervisor.ErrUnsupported) || !strings.Contains(err.Error(), "deleting an external snapshot needs a merge that is not supported yet") || st.deleted != "" {
		t.Fatalf("external: %v", err)
	}
	if err := hv.DeleteSnapshot(ctx, &agentv1.DeleteSnapshotCommand{VmUuid: "vm-1", Name: "ext", MetadataOnly: true}); err != nil || st.deleted != "ext" {
		t.Fatalf("external metadata only: %v", err)
	}
	if err := hv.DeleteSnapshot(ctx, &agentv1.DeleteSnapshotCommand{VmUuid: "vm-1", Name: "gone"}); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Fatalf("unknown snapshot: %v", err)
	}
	if err := hv.DeleteSnapshot(ctx, &agentv1.DeleteSnapshotCommand{VmUuid: "nope", Name: "root"}); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Fatalf("unknown VM: %v", err)
	}

	hv, _ = newHV(lv.DOMAIN_SHUTOFF)
	if err := hv.DeleteSnapshot(ctx, &agentv1.DeleteSnapshotCommand{VmUuid: "vm-1", Name: "a"}); !errors.Is(err, hypervisor.ErrUnsupported) {
		t.Fatalf("plain domain: %v", err)
	}
}

// withSnapshots makes the domain list the named snapshots from st.snapXML for the children check.
func withSnapshots(st *snapState, names ...string) *libvirt.Hypervisor {
	var infos []libvirt.SnapshotInfo
	for _, n := range names {
		infos = append(infos, libvirt.SnapshotInfo{Name: n, XML: st.snapXML[n]})
	}
	d := snapDomain{
		detailDomain: detailDomain{fakeDomain: fakeDomain{uuid: "vm-1", name: "a", state: lv.DOMAIN_SHUTOFF, configXML: qcowDisks}, persistent: true, snaps: infos},
		st:           st,
	}
	c := detailConn{fakeConn: &fakeConn{}, dom: d.detailDomain}
	return libvirt.New("qemu:///system", func(string) (libvirt.Conn, error) { return snapConn{c, d}, nil })
}

func TestSnapshotErrorsAreClassified(t *testing.T) {
	hv, _ := newHV(lv.DOMAIN_RUNNING)
	cases := map[error]error{
		lv.Error{Code: lv.ERR_NO_DOMAIN_SNAPSHOT, Message: "no snapshot"}:               hypervisor.ErrNotFound,
		lv.Error{Code: lv.ERR_AGENT_UNSYNCED, Message: "agent out of sync"}:             hypervisor.ErrInvalidState,
		lv.Error{Code: lv.ERR_OPERATION_FAILED, Message: "snapshot 'x' already exists"}: hypervisor.ErrAlreadyExists,
		lv.Error{Code: lv.ERR_OPERATION_FAILED, Message: "No space left on device"}:     hypervisor.ErrNoSpace,
		lv.Error{Code: lv.ERR_OPERATION_INVALID, Message: "domain is not running"}:      hypervisor.ErrInvalidState,
		lv.Error{Code: lv.ERR_OPERATION_UNSUPPORTED, Message: "not supported"}:          hypervisor.ErrUnsupported,
	}
	for in, want := range cases {
		if got := hv.ClassifyError(in); !errors.Is(got, want) {
			t.Errorf("%v -> %v, want %v", in, got, want)
		}
	}
}
