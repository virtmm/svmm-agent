package domainxml_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/virtmm/svmm-agent/internal/domainxml"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
	"libvirt.org/go/libvirtxml"
)

func spec() *agentv1.VmSpec {
	return &agentv1.VmSpec{
		Name: "web-1", MemoryBytes: 2 << 30, Vcpus: 2, OsVariant: "fedora40",
		Disk:   &agentv1.VmSpec_Disk{Kind: agentv1.VmSpec_Disk_KIND_NEW_QCOW2, SizeBytes: 10 << 30},
		Source: &agentv1.VmSpec_InstallSource{Kind: agentv1.VmSpec_InstallSource_KIND_ISO, Path: "/isos/f.iso"},
		Vnc:    true, Serial: true,
	}
}

func TestBuildRoundTrips(t *testing.T) {
	xml, err := domainxml.Build(spec(), domainxml.Host{Arch: "x86_64", KVM: true}, "/pool/web-1.qcow2")
	if err != nil {
		t.Fatal(err)
	}
	var d libvirtxml.Domain
	if err := d.Unmarshal(xml); err != nil {
		t.Fatalf("%v\n%s", err, xml)
	}
	if d.Type != "kvm" || d.Name != "web-1" || d.Memory.Value != 2<<20 || d.VCPU.Value != 2 {
		t.Fatalf("domain = %s", xml)
	}
	if d.CPU == nil || d.CPU.Mode != "host-passthrough" {
		t.Fatal("kvm host should use host-passthrough")
	}
	if len(d.Devices.Disks) != 2 || d.Devices.Disks[0].Device != "cdrom" || d.Devices.Disks[0].Boot.Order != 1 {
		t.Fatalf("disks = %+v", d.Devices.Disks)
	}
	if d.Devices.Disks[1].Source.File.File != "/pool/web-1.qcow2" || d.Devices.Disks[1].Driver.Type != "qcow2" {
		t.Fatalf("disk = %+v", d.Devices.Disks[1])
	}
	vnc := d.Devices.Graphics[0].VNC
	if vnc.Listeners[0].Address.Address != "127.0.0.1" {
		t.Fatalf("vnc = %+v", vnc)
	}
	if len(d.Devices.Serials) != 1 || len(d.Devices.Consoles) != 1 {
		t.Fatal("serial console missing")
	}
	if d.Devices.Interfaces[0].Source.Network.Network != "default" {
		t.Fatal("default network expected")
	}
	if !strings.Contains(xml, "fedora40") {
		t.Fatal("os variant not recorded")
	}
}

func TestBuildVariants(t *testing.T) {
	s := spec()
	s.Firmware = agentv1.VmSpec_FIRMWARE_UEFI
	s.Source = &agentv1.VmSpec_InstallSource{Kind: agentv1.VmSpec_InstallSource_KIND_PXE}
	s.Vnc, s.Serial, s.OsVariant, s.Network = false, false, "", "br0"
	xml, err := domainxml.Build(s, domainxml.Host{Arch: "x86_64"}, "/p/web-1.qcow2")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`type="qemu"`, `firmware="efi"`, `network="br0"`} {
		if !strings.Contains(xml, want) {
			t.Errorf("missing %s in\n%s", want, xml)
		}
	}
	var d libvirtxml.Domain
	_ = d.Unmarshal(xml)
	if d.Devices.Interfaces[0].Boot == nil || len(d.Devices.Graphics) != 0 || d.CPU != nil {
		t.Fatalf("unexpected: %s", xml)
	}

	s = spec()
	s.Disk = &agentv1.VmSpec_Disk{Kind: agentv1.VmSpec_Disk_KIND_NONE}
	xml, err = domainxml.Build(s, domainxml.Host{Arch: "x86_64"}, "")
	if err != nil || strings.Contains(xml, `device="disk"`) {
		t.Fatalf("no-disk build: %v\n%s", err, xml)
	}
}

func TestBuildRefusals(t *testing.T) {
	if _, err := domainxml.Build(spec(), domainxml.Host{Arch: "riscv64"}, "/p"); !errors.Is(err, domainxml.ErrInvalidSpec) {
		t.Fatalf("arch: %v", err)
	}
	if _, err := domainxml.Build(spec(), domainxml.Host{Arch: "x86_64"}, ""); err == nil {
		t.Fatal("a disk without a path must fail")
	}
}

func TestValidate(t *testing.T) {
	mut := func(f func(*agentv1.VmSpec)) *agentv1.VmSpec { s := spec(); f(s); return s }
	bad := map[string]*agentv1.VmSpec{
		"name":     mut(func(s *agentv1.VmSpec) { s.Name = "bad name!" }),
		"empty":    mut(func(s *agentv1.VmSpec) { s.Name = "" }),
		"memory":   mut(func(s *agentv1.VmSpec) { s.MemoryBytes = 1 << 20 }),
		"vcpus":    mut(func(s *agentv1.VmSpec) { s.Vcpus = 0 }),
		"too many": mut(func(s *agentv1.VmSpec) { s.Vcpus = 5000 }),
		"iso path": mut(func(s *agentv1.VmSpec) { s.Source.Path = "rel.iso" }),
		"iso dots": mut(func(s *agentv1.VmSpec) { s.Source.Path = "/a/../b.iso" }),
		"existing": mut(func(s *agentv1.VmSpec) {
			s.Disk = &agentv1.VmSpec_Disk{Kind: agentv1.VmSpec_Disk_KIND_EXISTING, Path: "x"}
		}),
		"pool":    mut(func(s *agentv1.VmSpec) { s.Disk.Pool = "a/b" }),
		"network": mut(func(s *agentv1.VmSpec) { s.Network = "a b" }),
		"no boot": mut(func(s *agentv1.VmSpec) {
			s.Disk = &agentv1.VmSpec_Disk{Kind: agentv1.VmSpec_Disk_KIND_NONE}
			s.Source = nil
		}),
		"disk size": mut(func(s *agentv1.VmSpec) { s.Disk.SizeBytes = 0; s.Disk.Kind = agentv1.VmSpec_Disk_KIND_NEW_RAW }),
	}
	for name, s := range bad {
		if err := domainxml.Validate(s); !errors.Is(err, domainxml.ErrInvalidSpec) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if err := domainxml.Validate(spec()); err != nil {
		t.Fatal(err)
	}
}

func TestHelpers(t *testing.T) {
	s := spec()
	if domainxml.VolumeName(s) != "web-1.qcow2" || domainxml.VolumeFormat(s) != "qcow2" || domainxml.Pool(s) != domainxml.DefaultPool {
		t.Fatal("qcow2 helpers")
	}
	s.Disk = &agentv1.VmSpec_Disk{Kind: agentv1.VmSpec_Disk_KIND_NEW_RAW}
	if domainxml.VolumeName(s) != "web-1.img" || domainxml.VolumeSize(s) != domainxml.DefaultDiskSize {
		t.Fatal("raw helpers")
	}
	if domainxml.NewDisk(s) != true || !domainxml.HasDisk(s) {
		t.Fatal("new disk")
	}
}

func TestBuildAarch64(t *testing.T) {
	for _, kvm := range []bool{true, false} {
		s := spec() // asks for BIOS by default: not possible on ARM
		xml, err := domainxml.Build(s, domainxml.Host{Arch: "aarch64", KVM: kvm}, "/p/web-1.qcow2")
		if err != nil {
			t.Fatal(err)
		}
		var d libvirtxml.Domain
		if err := d.Unmarshal(xml); err != nil {
			t.Fatalf("%v\n%s", err, xml)
		}
		if d.OS.Type.Machine != "virt" || d.OS.Type.Arch != "aarch64" || d.OS.Firmware != "efi" {
			t.Fatalf("os = %+v firmware=%q", d.OS.Type, d.OS.Firmware)
		}
		if d.Features.GIC == nil || d.Features.APIC != nil {
			t.Fatalf("features = %+v", d.Features)
		}
		wantGIC, wantCPU := "3", "custom"
		if kvm {
			wantGIC, wantCPU = "host", "host-passthrough"
		}
		if d.Features.GIC.Version != wantGIC || d.CPU.Mode != wantCPU {
			t.Fatalf("kvm=%v gic=%s cpu=%s", kvm, d.Features.GIC.Version, d.CPU.Mode)
		}
		if d.Devices.Disks[0].Target.Bus != "scsi" {
			t.Fatalf("cdrom bus = %s", d.Devices.Disks[0].Target.Bus)
		}
		kinds := map[string]bool{}
		for _, c := range d.Devices.Controllers {
			kinds[c.Type+"/"+c.Model] = true
		}
		if !kinds["scsi/virtio-scsi"] || !kinds["usb/qemu-xhci"] {
			t.Fatalf("controllers = %v", kinds)
		}
		if len(d.Devices.Inputs) != 2 {
			t.Fatalf("inputs = %+v", d.Devices.Inputs)
		}
		if st := d.Devices.Serials[0].Target; st.Type != "system-serial" || st.Model.Name != "pl011" {
			t.Fatalf("serial = %+v", st)
		}
	}
}

func TestBuildLeavesFreePCIePortsForHotplug(t *testing.T) {
	xml, err := domainxml.Build(spec(), domainxml.Host{Arch: "x86_64", KVM: true}, "/pool/web-1.qcow2")
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(xml, `model="pcie-root-port"`); n < 10 {
		t.Fatalf("%d free root ports, want at least 10:\n%s", n, xml)
	}
}

func TestBuildOnASessionConnectionUsesUserNetworking(t *testing.T) {
	xml, err := domainxml.Build(spec(), domainxml.Host{Arch: "x86_64", Session: true}, "/p/web-1.qcow2")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(xml, `<interface type="user">`) || strings.Contains(xml, `network="default"`) {
		t.Fatalf("expected user-mode networking:\n%s", xml)
	}
	// On a system connection the default network stays.
	xml, _ = domainxml.Build(spec(), domainxml.Host{Arch: "x86_64"}, "/p/web-1.qcow2")
	if !strings.Contains(xml, `<interface type="network">`) {
		t.Fatalf("system connection lost its network:\n%s", xml)
	}
}

func TestBuiltVMsCarryTheSVMMOriginMarker(t *testing.T) {
	s := spec()
	s.OsVariant = "fedora40"
	out, err := domainxml.Build(s, domainxml.Host{Arch: "x86_64"}, "/p/m.qcow2")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"https://svmm.io/xmlns/vm/1", "<svmm:origin>created</svmm:origin>", "<svmm:os>fedora40</svmm:os>"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
}

func TestSpecUUID(t *testing.T) {
	const id = "123E4567-e89b-12d3-a456-426614174000"
	s := spec()
	s.Uuid = id
	x, err := domainxml.Build(s, domainxml.Host{Arch: "x86_64", KVM: true}, "/p/d.qcow2")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(x, "<uuid>123e4567-e89b-12d3-a456-426614174000</uuid>") {
		t.Errorf("the UUID is not written in lowercase:\n%s", x)
	}

	// Empty: libvirt assigns one, so the XML has none.
	s.Uuid = ""
	x, err = domainxml.Build(s, domainxml.Host{Arch: "x86_64", KVM: true}, "/p/d.qcow2")
	if err != nil || strings.Contains(x, "<uuid>") {
		t.Errorf("err=%v, a UUID was written:\n%s", err, x)
	}

	for _, bad := range []string{"nope", "123e4567e89b12d3a456426614174000", "123e4567-e89b-12d3-a456-42661417400", "00000000-0000-0000-0000-000000000000", "g23e4567-e89b-12d3-a456-426614174000"} {
		s.Uuid = bad
		if err := domainxml.Validate(s); !errors.Is(err, domainxml.ErrInvalidSpec) {
			t.Errorf("Validate with uuid %q: %v", bad, err)
		}
	}
}

func TestBuildExistingDiskKeepsItsFormat(t *testing.T) {
	for _, tc := range []struct{ path, want string }{
		{"/var/lib/libvirt/images/base-overlay.qcow2", "qcow2"},
		{"/srv/images/IMPORTED.QCOW2", "qcow2"},
		{"/var/lib/libvirt/images/disk.img", "raw"},
		{"/dev/vg0/sap01", "raw"},
	} {
		s := spec()
		s.Disk = &agentv1.VmSpec_Disk{Kind: agentv1.VmSpec_Disk_KIND_EXISTING, Path: tc.path}
		out, err := domainxml.Build(s, domainxml.Host{Arch: "x86_64", KVM: true}, tc.path)
		if err != nil {
			t.Fatal(err)
		}
		var d libvirtxml.Domain
		if err := d.Unmarshal(out); err != nil {
			t.Fatal(err)
		}
		disk := d.Devices.Disks[len(d.Devices.Disks)-1]
		if disk.Driver.Type != tc.want {
			t.Errorf("%s: driver type %q, want %q", tc.path, disk.Driver.Type, tc.want)
		}
	}
}
