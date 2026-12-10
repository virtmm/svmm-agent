package libvirt_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/virtmm/svmm-agent/internal/domainxml"
	"github.com/virtmm/svmm-agent/internal/hypervisor"
	"github.com/virtmm/svmm-agent/internal/libvirt"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
	lv "libvirt.org/go/libvirt"
)

func (c *fakeConn) LookupDomainByName(name string) (libvirt.Domain, error) {
	if name != c.dom.name {
		return nil, lv.Error{Code: lv.ERR_NO_DOMAIN}
	}
	return c.domain(), nil
}

func (c *fakeConn) DefineDomain(xml string) (libvirt.Domain, error) {
	if c.defineErr != nil {
		return nil, c.defineErr
	}
	c.defined = append(c.defined, xml)
	d := c.domain()
	d.uuid, d.name, d.createErr = "new-uuid", "new-vm", c.createErr
	return d, nil
}

func (c *fakeConn) CreateVolume(pool, name, format string, capacity uint64) (string, error) {
	if c.volumeErr != nil {
		return "", c.volumeErr
	}
	c.volumes = append(c.volumes, pool+"/"+name+":"+format)
	return "/pool/" + name, nil
}

func (c *fakeConn) DeleteVolume(pool, name string) error {
	c.deleted = append(c.deleted, pool+"/"+name)
	return nil
}

func newSpec() *agentv1.VmSpec {
	return &agentv1.VmSpec{
		Name: "fresh", MemoryBytes: 1 << 30, Vcpus: 1,
		Disk:   &agentv1.VmSpec_Disk{Kind: agentv1.VmSpec_Disk_KIND_NEW_QCOW2, SizeBytes: 5 << 30},
		Source: &agentv1.VmSpec_InstallSource{Kind: agentv1.VmSpec_InstallSource_KIND_ISO, Path: "/i.iso"},
	}
}

func TestDefineVMPassesXMLThrough(t *testing.T) {
	hv, c := newHV(lv.DOMAIN_SHUTOFF)
	xml := `<domain type="kvm"><name>x</name><!-- keep me --></domain>`
	ref, err := hv.DefineVM(context.Background(), xml, true)
	if err != nil || ref.UUID != "new-uuid" || ref.Name != "new-vm" {
		t.Fatalf("ref=%+v err=%v", ref, err)
	}
	if len(c.defined) != 1 || c.defined[0] != xml {
		t.Fatalf("xml was changed: %v", c.defined)
	}
	if c.created != 1 {
		t.Fatal("not started")
	}
}

func TestDefineVMRejectsBadXML(t *testing.T) {
	hv, c := newHV(lv.DOMAIN_SHUTOFF)
	for name, xml := range map[string]string{
		"empty": "", "broken": "<domain><name>", "root": "<network/>", "huge": "<domain>" + strings.Repeat("a", 1<<20) + "</domain>",
	} {
		if _, err := hv.DefineVM(context.Background(), xml, false); !errors.Is(err, domainxml.ErrInvalidSpec) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if len(c.defined) != 0 {
		t.Fatal("bad xml reached libvirt")
	}
}

func TestDefineVMStartFailureStillReturnsTheVM(t *testing.T) {
	hv, c := newHV(lv.DOMAIN_SHUTOFF)
	c.createErr = errors.New("no kvm")
	ref, err := hv.DefineVM(context.Background(), "<domain/>", true)
	if err == nil || ref.UUID != "new-uuid" {
		t.Fatalf("ref=%+v err=%v", ref, err)
	}
	c.defineErr = errors.New("duplicate")
	if ref, err := hv.DefineVM(context.Background(), "<domain/>", false); err == nil || ref.UUID != "" {
		t.Fatalf("ref=%+v err=%v", ref, err)
	}
}

func TestCreateVMMakesVolumeThenDefines(t *testing.T) {
	hv, c := newHV(lv.DOMAIN_SHUTOFF)
	ref, err := hv.CreateVM(context.Background(), newSpec(), true)
	if err != nil || ref.UUID != "new-uuid" {
		t.Fatalf("ref=%+v err=%v", ref, err)
	}
	if len(c.volumes) != 1 || c.volumes[0] != "default/fresh.qcow2:qcow2" {
		t.Fatalf("volumes = %v", c.volumes)
	}
	if len(c.defined) != 1 || !strings.Contains(c.defined[0], "/pool/fresh.qcow2") || !strings.Contains(c.defined[0], `type="kvm"`) {
		t.Fatalf("xml = %v", c.defined)
	}
	if len(c.deleted) != 0 {
		t.Fatal("volume deleted on success")
	}
}

func TestCreateVMFailures(t *testing.T) {
	ctx := context.Background()

	hv, c := newHV(lv.DOMAIN_SHUTOFF)
	bad := newSpec()
	bad.Vcpus = 0
	if _, err := hv.CreateVM(ctx, bad, false); !errors.Is(err, domainxml.ErrInvalidSpec) {
		t.Fatalf("invalid: %v", err)
	}

	taken := newSpec()
	taken.Name = "linux-vm"
	if _, err := hv.CreateVM(ctx, taken, false); !errors.Is(err, hypervisor.ErrAlreadyExists) || len(c.volumes) != 0 {
		t.Fatalf("name taken: %v volumes=%v", err, c.volumes)
	}

	c.volumeErr = errors.New("pool full")
	if _, err := hv.CreateVM(ctx, newSpec(), false); err == nil || !strings.Contains(err.Error(), "pool full") {
		t.Fatalf("volume: %v", err)
	}
	c.volumeErr = nil

	// Defining fails: the volume made for it is removed.
	c.defineErr = errors.New("bad xml")
	if _, err := hv.CreateVM(ctx, newSpec(), false); err == nil || len(c.deleted) != 1 || c.deleted[0] != "default/fresh.qcow2" {
		t.Fatalf("define: %v deleted=%v", err, c.deleted)
	}
	c.defineErr = nil

	// Defined but not started: the volume stays, the VM is reported.
	c.createErr = errors.New("no kvm")
	c.deleted = nil
	ref, err := hv.CreateVM(ctx, newSpec(), true)
	if err == nil || ref.UUID == "" || len(c.deleted) != 0 {
		t.Fatalf("start: ref=%+v err=%v deleted=%v", ref, err, c.deleted)
	}
}

func TestCreateVMExistingDiskAndUnsupportedArch(t *testing.T) {
	hv, c := newHV(lv.DOMAIN_SHUTOFF)
	s := newSpec()
	s.Disk = &agentv1.VmSpec_Disk{Kind: agentv1.VmSpec_Disk_KIND_EXISTING, Path: "/images/a.img"}
	if _, err := hv.CreateVM(context.Background(), s, false); err != nil {
		t.Fatal(err)
	}
	if len(c.volumes) != 0 || !strings.Contains(c.defined[0], "/images/a.img") {
		t.Fatalf("volumes=%v xml=%v", c.volumes, c.defined)
	}

	arm := &fakeConn{dom: fakeDomain{uuid: "x", name: "y"}}
	hv = libvirt.New("qemu:///system", func(string) (libvirt.Conn, error) { return riscConn{arm}, nil })
	if _, err := hv.CreateVM(context.Background(), newSpec(), false); !errors.Is(err, domainxml.ErrInvalidSpec) || len(arm.volumes) != 0 && len(arm.deleted) == 0 {
		t.Fatalf("arch: %v volumes=%v deleted=%v", err, arm.volumes, arm.deleted)
	}
}

type riscConn struct{ *fakeConn }

func (riscConn) GetCapabilities() (string, error) {
	return `<capabilities><host><uuid>h</uuid></host><guest><arch name="riscv64"><domain type="qemu"/></arch></guest></capabilities>`, nil
}

// A Raspberry Pi: aarch64 with KVM, and x86_64 only through emulation. The VM is
// built for the host's own architecture.
type piConn struct{ *fakeConn }

func (piConn) GetCapabilities() (string, error) {
	return `<capabilities><host><uuid>pi</uuid><cpu><arch>aarch64</arch></cpu></host>
<guest><arch name="x86_64"><domain type="qemu"/></arch></guest>
<guest><arch name="aarch64"><domain type="qemu"/><domain type="kvm"/></arch></guest></capabilities>`, nil
}

func TestCreateVMOnARMHostBuildsAarch64(t *testing.T) {
	pi := &fakeConn{dom: fakeDomain{uuid: "x", name: "y"}}
	hv := libvirt.New("qemu:///system", func(string) (libvirt.Conn, error) { return piConn{pi}, nil })
	if _, err := hv.CreateVM(context.Background(), newSpec(), false); err != nil {
		t.Fatal(err)
	}
	x := pi.defined[0]
	for _, want := range []string{`arch="aarch64"`, `machine="virt"`, `type="kvm"`, `version="host"`} {
		if !strings.Contains(x, want) {
			t.Errorf("missing %s in\n%s", want, x)
		}
	}
}

func (c *fakeConn) DeleteVolumeByPath(path string) error {
	if err := c.removeByPathOf[path]; err != nil {
		return err
	}
	c.removedByPath = append(c.removedByPath, path)
	return nil
}

func (c *fakeConn) ListVolumes(pool string, limit int) ([]libvirt.VolumeInfo, bool, error) {
	if c.volumeErr2 != nil {
		return nil, false, c.volumeErr2
	}
	vols, ok := c.poolVols[pool]
	if !ok {
		return nil, false, lv.Error{Code: lv.ERR_NO_STORAGE_POOL}
	}
	if limit > 0 && len(vols) > limit {
		return vols[:limit], true, nil
	}
	return vols, false, nil
}

// tuned is a system connection to a host with the NUMA layout of numaCaps: CPUs 0-2 on nodes 0
// and 1, 2 MiB pages and 1 GiB pages on node 0.
func tuned() (*libvirt.Hypervisor, *fakeConn) {
	c := &fakeConn{dom: fakeDomain{uuid: "x", name: "y"}}
	hv := libvirt.New("qemu:///system", func(string) (libvirt.Conn, error) { return topoConn{fakeConn: c, caps: numaCaps}, nil })
	return hv, c
}

func TestCreateVMTuningIsCheckedAgainstTheHostBeforeAnythingIsMade(t *testing.T) {
	hv, c := tuned()
	s := newSpec()
	s.Vcpus = 2
	s.Tuning = &agentv1.VmSpec_Tuning{VcpuPins: []*agentv1.VmSpec_VcpuPin{{Vcpu: 0, HostCpus: "7"}}}

	_, err := hv.CreateVM(context.Background(), s, false)
	if !errors.Is(err, domainxml.ErrInvalidSpec) || !strings.Contains(err.Error(), "no CPU 7") {
		t.Fatalf("got %v", err)
	}
	// Refused before the disk was made, so nothing needs cleaning up.
	if len(c.volumes) != 0 || len(c.defined) != 0 || len(c.deleted) != 0 {
		t.Fatalf("volumes=%v defined=%v deleted=%v", c.volumes, c.defined, c.deleted)
	}

	// A CPU the host has, pinned on node 1, with 1 GiB pages the host offers, goes through.
	node := uint32(1)
	s.Tuning = &agentv1.VmSpec_Tuning{
		VcpuPins:    []*agentv1.VmSpec_VcpuPin{{Vcpu: 0, HostCpus: "2"}, {Vcpu: 1, HostCpus: "2"}},
		NumaCells:   []*agentv1.VmSpec_NumaCell{{Id: 0, Vcpus: "0-1", MemoryBytes: s.MemoryBytes, HostNode: &node}},
		HugepageKib: 1048576,
	}
	if _, err := hv.CreateVM(context.Background(), s, false); err != nil {
		t.Fatal(err)
	}
	x := c.defined[0]
	for _, want := range []string{`<vcpupin vcpu="1" cpuset="2">`, `nodeset="1"`, `<page size="1048576" unit="KiB">`} {
		if !strings.Contains(x, want) {
			t.Errorf("missing %s in\n%s", want, x)
		}
	}
}

func TestCreateVMTuningOnAHostWithoutNUMAInfoOnlyChecksTheShape(t *testing.T) {
	c := &fakeConn{dom: fakeDomain{uuid: "x", name: "y"}} // the plain fake reports no NUMA cells
	hv := libvirt.New("qemu:///system", func(string) (libvirt.Conn, error) { return c, nil })
	s := newSpec()
	s.Tuning = &agentv1.VmSpec_Tuning{EmulatorCpus: "40-41"}
	if _, err := hv.CreateVM(context.Background(), s, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(c.defined[0], `<emulatorpin cpuset="40-41">`) {
		t.Fatalf("xml = %s", c.defined[0])
	}
}

func TestCreateVMTuningIsRefusedOnASessionConnection(t *testing.T) {
	hv, c := newHV(lv.DOMAIN_SHUTOFF) // a user session
	s := newSpec()
	s.Tuning = &agentv1.VmSpec_Tuning{HugepageKib: 2048}
	if _, err := hv.CreateVM(context.Background(), s, false); !errors.Is(err, domainxml.ErrInvalidSpec) || len(c.volumes) != 0 {
		t.Fatalf("got %v volumes=%v", err, c.volumes)
	}
	// The settings that need no privilege still work there.
	s.Tuning = &agentv1.VmSpec_Tuning{Vhostmd: true, NoBalloon: true}
	if _, err := hv.CreateVM(context.Background(), s, false); err != nil {
		t.Fatal(err)
	}
}
