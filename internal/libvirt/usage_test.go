package libvirt_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/virtmm/svmm-agent/internal/libvirt"
)

const domcapsXML = `<domainCapabilities><path>/usr/bin/qemu-system-x86_64</path><domain>kvm</domain>
<machine>pc-q35-9.0</machine><arch>x86_64</arch><vcpu max='4096'/>
<os supported='yes'><enum name='firmware'><value>bios</value><value>efi</value></enum>
<loader supported='yes'><value>/usr/share/OVMF/OVMF_CODE.fd</value></loader></os>
<cpu><mode name='host-model' supported='yes'><model fallback='forbid'>Skylake-Client</model></mode>
<mode name='custom' supported='yes'><model usable='yes'>Skylake-Client</model><model usable='no'>Cascadelake</model><model usable='unknown'>Nehalem</model></mode></cpu>
<memoryBacking supported='yes'><enum name='sourceType'><value>file</value><value>anonymous</value><value>memfd</value></enum></memoryBacking>
<devices><disk supported='yes'><enum name='diskDevice'><value>disk</value><value>cdrom</value><value>lun</value></enum><enum name='bus'><value>virtio</value><value>sata</value></enum><enum name='model'><value>virtio</value><value>virtio-transitional</value></enum></disk>
<filesystem supported='yes'><enum name='driverType'><value>path</value><value>virtiofs</value></enum></filesystem>
<graphics supported='yes'><enum name='type'><value>vnc</value><value>spice</value></enum></graphics>
<tpm supported='yes'><enum name='model'><value>tpm-tis</value></enum></tpm>
<interface supported='yes'><enum name='backendType'><value>passt</value></enum></interface></devices></domainCapabilities>`

const capsWithSnapshots = `<capabilities><host><uuid>host-1</uuid></host>
<guest><os_type>hvm</os_type><arch name="x86_64"><domain type="kvm"/></arch>
<features><disksnapshot default='yes' toggle='no'/><externalSnapshot/></features></guest></capabilities>`

type capsConn struct {
	*fakeConn
	domcaps string
	stats   []libvirt.DomainStat
	err     error
}

func (c capsConn) GetCapabilities() (string, error)                  { return capsWithSnapshots, nil }
func (c capsConn) DomainCapabilities(string, string) (string, error) { return c.domcaps, c.err }
func (c capsConn) DomainStats() ([]libvirt.DomainStat, error)        { return c.stats, c.err }

func hvWith(c capsConn) *libvirt.Hypervisor {
	c.fakeConn = &fakeConn{}
	return libvirt.New("qemu:///system", func(string) (libvirt.Conn, error) { return c, nil })
}

func TestRegistrationReportsDomainCapabilities(t *testing.T) {
	reg, err := hvWith(capsConn{domcaps: domcapsXML}).Registration(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	d := reg.GetCapabilities().GetDomain()
	if d.GetArch() != "x86_64" || d.GetMachine() != "pc-q35-9.0" || d.GetMaxVcpus() != 4096 || !d.GetUefi() {
		t.Fatalf("domain = %v", d)
	}
	if got := d.GetFirmwareValues(); len(got) != 2 || got[1] != "efi" {
		t.Fatalf("firmware = %v", got)
	}
	// "usable=no" models are left out.
	if got := d.GetCpuModels(); len(got) != 2 || got[0] != "Skylake-Client" || got[1] != "Nehalem" || d.GetCpuHostModel() != "Skylake-Client" {
		t.Fatalf("cpu models = %v host=%s", got, d.GetCpuHostModel())
	}
	if len(d.GetDiskBusTypes()) != 2 || !d.GetSpice() || !d.GetVnc() || !d.GetTpm() {
		t.Fatalf("devices = %v", d)
	}
	if got := d.GetInterfaceBackends(); len(got) != 1 || got[0] != "passt" {
		t.Fatalf("backends = %v", got)
	}
	if !d.GetDiskSnapshot() || !d.GetExternalSnapshot() {
		t.Fatalf("snapshots = %v", d)
	}
}

func TestDomainCapabilitiesAreBestEffort(t *testing.T) {
	for name, tc := range map[string]struct {
		conn capsConn
		why  string
	}{
		"libvirt fails": {capsConn{err: errors.New("boom")}, "boom"},
		"bad xml":       {capsConn{domcaps: "<nope"}, "could not be read"},
	} {
		reg, err := hvWith(tc.conn).Registration(context.Background())
		caps := reg.GetCapabilities()
		if err != nil || caps.GetDomain() != nil {
			t.Errorf("%s: err=%v domain=%v", name, err, caps.GetDomain())
		}
		// The reason travels with the registration, in libvirt's words.
		if !strings.Contains(caps.GetDomainError(), tc.why) || !strings.Contains(caps.GetDomainError(), "x86_64") {
			t.Errorf("%s: domain error = %q", name, caps.GetDomainError())
		}
	}

	reg, err := hvWith(capsConn{domcaps: domcapsXML}).Registration(context.Background())
	if err != nil || reg.GetCapabilities().GetDomainError() != "" {
		t.Errorf("a host that answers has no domain error: %v %q", err, reg.GetCapabilities().GetDomainError())
	}
}

func TestUsageSamples(t *testing.T) {
	hv := hvWith(capsConn{stats: []libvirt.DomainStat{
		{UUID: "a", VcpuTimes: []uint64{100, 250}, BalloonCurrent: 1024, BalloonCurrentSet: true, BalloonUsable: 256, BalloonUsableSet: true},
		{UUID: "no-driver", VcpuTimes: []uint64{5}, BalloonCurrent: 2048, BalloonCurrentSet: true},
		{UUID: "weird", BalloonCurrent: 10, BalloonCurrentSet: true, BalloonUsable: 20, BalloonUsableSet: true},
		{UUID: "no-balloon"},
	}})
	got, err := hv.Usage(context.Background())
	if err != nil || len(got) != 4 {
		t.Fatalf("got %v, %v", got, err)
	}
	a := got[0]
	if a.GetVmUuid() != "a" || a.GetVcpus() != 2 || a.GetCpuTimeNs() != 350 || a.GetMemoryTotalBytes() != 1<<20 ||
		a.GetMemoryUsedBytes() != 768<<10 || !a.GetMemoryUsedKnown() || a.GetObservedAt() == nil {
		t.Fatalf("a = %v", a)
	}
	if s := got[1]; s.GetMemoryUsedKnown() || s.GetMemoryTotalBytes() != 2<<20 {
		t.Fatalf("no driver = %v", s)
	}
	if got[2].GetMemoryUsedKnown() {
		t.Fatal("usable above total must be unknown")
	}
	if s := got[3]; s.GetMemoryTotalBytes() != 0 || s.GetVcpus() != 0 {
		t.Fatalf("no balloon = %v", s)
	}
}

func TestUsageFailure(t *testing.T) {
	if _, err := hvWith(capsConn{err: errors.New("down")}).Usage(context.Background()); err == nil {
		t.Fatal("error swallowed")
	}
}

const capsManyGuests = `<capabilities><host><uuid>host-1</uuid></host>
<guest><os_type>hvm</os_type><arch name="x86_64"><domain type="kvm"/>
<machine>pc-i440fx-9.0</machine><machine canonical='pc-i440fx-9.0'>pc</machine>
<machine>pc-q35-9.0</machine><machine canonical='pc-q35-9.0'>q35</machine></arch></guest>
<guest><os_type>hvm</os_type><arch name="aarch64"><domain type="qemu"/>
<machine>virt-9.0</machine><machine canonical='virt-9.0'>virt</machine></arch></guest></capabilities>`

type guestsConn struct {
	*fakeConn
	asked [][2]string
}

func (c *guestsConn) GetCapabilities() (string, error) { return capsManyGuests, nil }
func (c *guestsConn) DomainCapabilities(arch, machine string) (string, error) {
	c.asked = append(c.asked, [2]string{arch, machine})
	if arch == "aarch64" && machine == "virt" {
		return "", errors.New("no emulator")
	}
	return strings.Replace(domcapsXML, "<arch>x86_64</arch>", "<arch>"+arch+"</arch>", 1), nil
}

func TestRegistrationReportsEveryGuestArchitectureAndMachine(t *testing.T) {
	c := &guestsConn{fakeConn: &fakeConn{}}
	hv := libvirt.New("qemu:///system", func(string) (libvirt.Conn, error) { return c, nil })
	reg, err := hv.Registration(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	caps := reg.GetCapabilities()
	gm := caps.GetGuestMachines()
	if len(gm) != 2 || gm[0].GetArch() != "aarch64" || gm[1].GetArch() != "x86_64" ||
		gm[1].GetDefaultMachine() != "pc-i440fx-9.0" || len(gm[1].GetMachines()) != 4 {
		t.Fatalf("guest machines = %v", gm)
	}
	// Versioned machines behind an alias are not asked about; an arch that fails is left out.
	asked := map[[2]string]bool{}
	for _, a := range c.asked {
		asked[a] = true
	}
	if asked[[2]string{"x86_64", "pc-q35-9.0"}] || !asked[[2]string{"x86_64", "q35"}] || !asked[[2]string{"aarch64", "virt"}] ||
		len(caps.GetGuests()) != 2 {
		t.Fatalf("guests = %v (asked %v)", caps.GetGuests(), c.asked)
	}
}

func TestDomainCapabilitiesDescribeDisksAndSharedDirectories(t *testing.T) {
	reg, err := hvWith(capsConn{domcaps: domcapsXML}).Registration(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	d := reg.GetCapabilities().GetDomain()
	if got := d.GetDiskDevices(); len(got) != 3 || got[2] != "lun" {
		t.Fatalf("disk devices = %v", got)
	}
	if got := d.GetDiskModels(); len(got) != 2 || got[0] != "virtio" {
		t.Fatalf("disk models = %v", got)
	}
	if d.Filesystem == nil || !d.GetFilesystem() {
		t.Fatalf("filesystem = %v", d.Filesystem)
	}
	if got := d.GetFilesystemDrivers(); len(got) != 2 || got[1] != "virtiofs" {
		t.Fatalf("drivers = %v", got)
	}
	if got := d.GetMemoryBackingSources(); len(got) != 3 || got[2] != "memfd" {
		t.Fatalf("memory backing = %v", got)
	}
}

func TestSharedDirectoriesAreUnsupportedOrUnknown(t *testing.T) {
	// libvirt says the hypervisor cannot share directories: reported as false, not absent.
	no := strings.Replace(domcapsXML, `<filesystem supported='yes'>`, `<filesystem supported='no'>`, 1)
	reg, err := hvWith(capsConn{domcaps: no}).Registration(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	d := reg.GetCapabilities().GetDomain()
	if d.Filesystem == nil || d.GetFilesystem() || len(d.GetFilesystemDrivers()) != 0 {
		t.Fatalf("unsupported: %v", d)
	}

	// An older libvirt has no <filesystem> element: the answer is absent, not "no".
	start := strings.Index(domcapsXML, "<filesystem")
	end := strings.Index(domcapsXML, "</filesystem>") + len("</filesystem>")
	reg, err = hvWith(capsConn{domcaps: domcapsXML[:start] + domcapsXML[end:]}).Registration(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if d := reg.GetCapabilities().GetDomain(); d.Filesystem != nil {
		t.Fatalf("an unsaid answer must stay absent: %v", d.Filesystem)
	}
}

func TestRegistrationReportsImageFormats(t *testing.T) {
	hv := hvWith(capsConn{domcaps: domcapsXML})
	hv.SetToolFinder(func(name string) (string, error) { return "/usr/bin/" + name, nil })
	hv.SetToolRunner(func(path string, args ...string) ([]byte, error) {
		if path != "/usr/bin/qemu-img" {
			t.Fatalf("ran %s", path)
		}
		return []byte("qemu-img version 9.1\nUsage: qemu-img ...\nSupported formats: blkdebug blkreplay vmdk qcow2 luks raw vpc vhdx file\n"), nil
	})
	reg, err := hv.Registration(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"raw", "qcow2", "vhdx", "vmdk", "vpc"}
	if got := reg.GetCapabilities().GetImageFormats(); !slices.Equal(got, want) {
		t.Fatalf("formats = %v, want %v", got, want)
	}

	// qemu-img 11 words the heading differently and wraps the list.
	hv = hvWith(capsConn{domcaps: domcapsXML})
	hv.SetToolFinder(func(name string) (string, error) { return "/usr/bin/" + name, nil })
	hv.SetToolRunner(func(string, ...string) ([]byte, error) {
		return []byte("Command syntax:\n  snapshot - List\n\nSupported image formats:\n\n  blkdebug bochs file iscsi luks nbd\n  qcow qcow2 qed raw rbd vdi vhdx vmdk\n  vpc vvfat\n\nSee <https://qemu.org>.\n"), nil
	})
	reg, _ = hv.Registration(context.Background())
	if got := reg.GetCapabilities().GetImageFormats(); !slices.Equal(got, []string{"raw", "qcow2", "qed", "vdi", "vhdx", "vmdk", "vpc"}) {
		t.Fatalf("qemu-img 11 formats = %v", got)
	}

	// No qemu-img, no formats.
	hv = hvWith(capsConn{domcaps: domcapsXML})
	hv.SetToolFinder(func(string) (string, error) { return "", errors.New("not found") })
	reg, _ = hv.Registration(context.Background())
	if got := reg.GetCapabilities().GetImageFormats(); len(got) != 0 {
		t.Fatalf("formats = %v", got)
	}
}
