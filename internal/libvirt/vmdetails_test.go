package libvirt_test

import (
	"context"
	"errors"
	"testing"

	"github.com/virtmm/svmm-agent/internal/hypervisor"
	"github.com/virtmm/svmm-agent/internal/libvirt"
	lv "libvirt.org/go/libvirt"
)

// detailDomain is a fakeDomain that also answers the questions of libvirt.domainDetails.
type detailDomain struct {
	fakeDomain
	autostart, persistent bool
	maxMemKiB             uint64
	liveVcpus, maxVcpus   int
	snaps                 []libvirt.SnapshotInfo
	failAll               bool
}

func (d detailDomain) Autostart() (bool, error) {
	return d.autostart, d.err()
}
func (d detailDomain) Persistent() (bool, error)  { return d.persistent, d.err() }
func (d detailDomain) MaxMemory() (uint64, error) { return d.maxMemKiB, d.err() }
func (d detailDomain) Vcpus(live, maximum bool) (int, error) {
	if maximum {
		return d.maxVcpus, d.err()
	}
	return d.liveVcpus, d.err()
}
func (d detailDomain) SnapshotCount() (int, error) { return len(d.snaps), d.err() }
func (d detailDomain) Snapshots() ([]libvirt.SnapshotInfo, error) {
	return d.snaps, d.err()
}
func (d detailDomain) err() error {
	if d.failAll {
		return errors.New("libvirt said no")
	}
	return nil
}

// detailConn lists a detailDomain.
type detailConn struct {
	*fakeConn
	dom detailDomain
}

func (c detailConn) ListDomains() ([]libvirt.Domain, error) { return []libvirt.Domain{c.dom}, nil }
func (c detailConn) LookupDomain(uuid string) (libvirt.Domain, error) {
	if uuid != c.dom.uuid {
		return nil, lv.Error{Code: lv.ERR_NO_DOMAIN}
	}
	return c.dom, nil
}

func detailHV(d detailDomain) *libvirt.Hypervisor {
	c := detailConn{fakeConn: &fakeConn{}, dom: d}
	return libvirt.New("qemu:///system", func(string) (libvirt.Conn, error) { return c, nil })
}

func TestVMReportsAutostartPersistenceSizesAndSnapshotCount(t *testing.T) {
	base := fakeDomain{uuid: "vm-1", name: "a", state: lv.DOMAIN_RUNNING}
	hv := detailHV(detailDomain{
		fakeDomain: base, autostart: true, persistent: false, maxMemKiB: 4096, liveVcpus: 3, maxVcpus: 8,
		snaps: []libvirt.SnapshotInfo{{Name: "a"}, {Name: "b"}},
	})
	vms, err := hv.ListVMs(context.Background())
	if err != nil || len(vms) != 1 {
		t.Fatalf("%v %v", vms, err)
	}
	vm := vms[0]
	if vm.Autostart == nil || !vm.GetAutostart() || vm.Persistent == nil || vm.GetPersistent() {
		t.Fatalf("autostart/persistent: %v", vm)
	}
	// fakeDomain.Info says 2 vCPUs and MaxMem 1024 KiB; libvirt's own answers win.
	if vm.GetMaxMemoryBytes() != 4096<<10 || vm.GetCurrentMemoryBytes() != 0 || vm.GetOnlineVcpus() != 3 || vm.GetMaxVcpus() != 8 || vm.GetSnapshotCount() != 2 {
		t.Fatalf("settings: %v", vm)
	}
}

func TestVMWithoutDetailsOrWhenTheyFailIsStillReported(t *testing.T) {
	// A Domain that has no details at all.
	hv, _ := newHV(lv.DOMAIN_SHUTOFF)
	vm, err := hv.GetVM(context.Background(), "vm-1")
	if err != nil || vm.Autostart != nil || vm.Persistent != nil || vm.GetMaxMemoryBytes() != 1024<<10 || vm.GetOnlineVcpus() != 2 {
		t.Fatalf("no details: %v %v", vm, err)
	}
	// Every detail call fails: the fields stay unset, the VM is reported.
	hv = detailHV(detailDomain{fakeDomain: fakeDomain{uuid: "vm-1", name: "a", state: lv.DOMAIN_SHUTOFF}, failAll: true})
	vm, err = hv.GetVM(context.Background(), "vm-1")
	if err != nil || vm.Autostart != nil || vm.Persistent != nil || vm.GetSnapshotCount() != 0 || vm.GetMaxVcpus() != 0 {
		t.Fatalf("failing details: %v %v", vm, err)
	}
}

const snapInternal = `<domainsnapshot><name>before-upgrade</name><description>safe point</description><state>running</state>
<creationTime>1700000000</creationTime><memory snapshot='internal'/>
<disks><disk name='vda' snapshot='internal'/></disks></domainsnapshot>`

const snapExternal = `<domainsnapshot><name>disk-only</name><state>shutoff</state><creationTime>1700000100</creationTime>
<parent><name>before-upgrade</name></parent><memory snapshot='no'/>
<disks><disk name='vda' snapshot='external'><source file='/img/a.snap'/></disk></disks></domainsnapshot>`

func TestVMSnapshotsAreListedWithTheirDetails(t *testing.T) {
	hv := detailHV(detailDomain{
		fakeDomain: fakeDomain{uuid: "vm-1", name: "a", state: lv.DOMAIN_SHUTOFF},
		snaps: []libvirt.SnapshotInfo{
			{Name: "before-upgrade", XML: snapInternal},
			{Name: "disk-only", XML: snapExternal, Current: true},
			{Name: "odd", XML: "<nope"},
		},
	})
	got, err := hv.VMSnapshots(context.Background(), "vm-1")
	if err != nil || got.GetVmUuid() != "vm-1" || len(got.GetSnapshots()) != 3 {
		t.Fatalf("%v %v", got, err)
	}
	a, b, c := got.GetSnapshots()[0], got.GetSnapshots()[1], got.GetSnapshots()[2]
	if a.GetName() != "before-upgrade" || a.GetDescription() != "safe point" || a.GetState() != "running" ||
		a.GetKind() != "internal" || !a.GetMemory() || a.GetParent() != "" || a.GetCurrent() ||
		a.GetCreatedAt().AsTime().Unix() != 1700000000 {
		t.Fatalf("internal: %v", a)
	}
	if b.GetKind() != "external" || b.GetMemory() || b.GetParent() != "before-upgrade" || !b.GetCurrent() || b.GetState() != "shutoff" {
		t.Fatalf("external: %v", b)
	}
	if c.GetName() != "odd" || c.GetKind() != "" || c.GetCreatedAt() != nil {
		t.Fatalf("unparsable: %v", c)
	}
}

func TestVMSnapshotsErrors(t *testing.T) {
	hv := detailHV(detailDomain{fakeDomain: fakeDomain{uuid: "vm-1", state: lv.DOMAIN_SHUTOFF}})
	if _, err := hv.VMSnapshots(context.Background(), "nope"); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Fatalf("unknown VM: %v", err)
	}
	hv = detailHV(detailDomain{fakeDomain: fakeDomain{uuid: "vm-1", state: lv.DOMAIN_SHUTOFF}, failAll: true})
	if _, err := hv.VMSnapshots(context.Background(), "vm-1"); err == nil {
		t.Fatal("a failing listing is an error")
	}
	// A domain that cannot list snapshots has none.
	plain, _ := newHV(lv.DOMAIN_SHUTOFF)
	if s, err := plain.VMSnapshots(context.Background(), "vm-1"); err != nil || len(s.GetSnapshots()) != 0 {
		t.Fatalf("plain: %v %v", s, err)
	}
}
