package domainxml

import (
	"encoding/xml"
	"fmt"
	"strings"

	"libvirt.org/go/libvirtxml"

	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

// metadataNS is the XML namespace of what SVMM records in a domain's metadata.
const metadataNS = "https://svmm.io/xmlns/vm/1"

// pcieRootPorts is how many root ports a new VM gets. libvirt puts the VM's own devices (about
// six: USB, disk, network, balloon, rng, video) on the first ones, so this many leaves several
// free for hot-plugging a disk or a network card.
const pcieRootPorts = 12

// Build returns the domain XML for spec on host. diskPath is the path of the
// disk image: the new volume's path, or the existing image's. It is empty when
// the VM has no disk.
//
// x86_64 (q35) and aarch64 (virt, for example a Raspberry Pi) guests are built,
// always for the host's own architecture. Other architectures are refused with a
// clear error rather than guessed. aarch64 guests always boot with UEFI.
func Build(spec *agentv1.VmSpec, host Host, diskPath string) (string, error) {
	if err := Validate(spec); err != nil {
		return "", err
	}
	if err := ValidateTuning(spec, host); err != nil {
		return "", err
	}
	arm := host.Arch == "aarch64"
	if host.Arch != "x86_64" && !arm {
		return "", fmt.Errorf("%w: creating VMs on %q hosts is not supported yet", ErrInvalidSpec, host.Arch)
	}
	machine := "q35"
	if arm {
		machine = "virt"
	}
	if HasDisk(spec) && diskPath == "" {
		return "", invalid("internal: the disk has no path")
	}

	uuid, err := NormalizeUUID(spec.GetUuid())
	if err != nil {
		return "", err
	}

	dom := &libvirtxml.Domain{
		Type:          "qemu",
		Name:          spec.GetName(),
		UUID:          uuid,
		Memory:        &libvirtxml.DomainMemory{Value: uint(spec.GetMemoryBytes() >> 10), Unit: "KiB"},
		CurrentMemory: &libvirtxml.DomainCurrentMemory{Value: uint(spec.GetMemoryBytes() >> 10), Unit: "KiB"},
		VCPU:          &libvirtxml.DomainVCPU{Value: uint(spec.GetVcpus())},
		OS: &libvirtxml.DomainOS{
			Type: &libvirtxml.DomainOSType{Arch: host.Arch, Machine: machine, Type: "hvm"},
		},
		Features: &libvirtxml.DomainFeatureList{
			ACPI: &libvirtxml.DomainFeature{},
			APIC: &libvirtxml.DomainFeatureAPIC{},
		},
		Clock:      &libvirtxml.DomainClock{Offset: "utc"},
		OnPoweroff: "destroy",
		OnReboot:   "restart",
		OnCrash:    "destroy",
		Devices:    &libvirtxml.DomainDeviceList{},
	}

	if host.KVM {
		dom.Type = "kvm"
		dom.CPU = &libvirtxml.DomainCPU{Mode: "host-passthrough", Check: "none", Migratable: "on"}
	}
	if arm {
		// The virt machine has no APIC and needs an interrupt controller. Under KVM
		// the host's own GIC version is used (a Raspberry Pi has v2 or v3).
		gic := "3"
		if host.KVM {
			gic = "host"
			dom.CPU.Migratable = ""
		} else {
			dom.CPU = &libvirtxml.DomainCPU{Mode: "custom", Model: &libvirtxml.DomainCPUModel{Value: "max"}}
		}
		dom.Features = &libvirtxml.DomainFeatureList{
			ACPI: &libvirtxml.DomainFeature{},
			GIC:  &libvirtxml.DomainFeatureGIC{Version: gic},
		}
	}
	// aarch64 guests have no BIOS: UEFI is the only way to boot them.
	if arm || spec.GetFirmware() == agentv1.VmSpec_FIRMWARE_UEFI {
		// libvirt picks the firmware image and the NVRAM template itself.
		dom.OS.Firmware = "efi"
	}
	// A VM SVMM builds says so, so that `virsh dumpxml` shows where it came from and the server
	// can tell it from a VM someone made outside SVMM, even after losing its own records.
	variant := ""
	if v := spec.GetOsVariant(); v != "" {
		variant = "<svmm:os>" + xmlEscape(v) + "</svmm:os>"
	}
	dom.Metadata = &libvirtxml.DomainMetadata{
		XML: fmt.Sprintf(`<svmm:vm xmlns:svmm=%q><svmm:origin>created</svmm:origin>%s</svmm:vm>`, metadataNS, variant),
	}

	devs := dom.Devices
	bootOrder := uint(0)
	nextBoot := func() *libvirtxml.DomainDeviceBoot {
		bootOrder++
		return &libvirtxml.DomainDeviceBoot{Order: bootOrder}
	}

	// Free PCIe root ports: a device can only be hot-plugged into one (libvirt makes just the ports
	// the defined devices need), so a running VM could not take a new disk or network card.
	// Listing any PCI controller makes libvirt expect the whole tree, so the root comes first.
	root := uint(0)
	devs.Controllers = append(devs.Controllers, libvirtxml.DomainController{Type: "pci", Model: "pcie-root", Index: &root})
	for i := 1; i <= pcieRootPorts; i++ {
		idx := uint(i)
		devs.Controllers = append(devs.Controllers, libvirtxml.DomainController{Type: "pci", Model: "pcie-root-port", Index: &idx})
	}

	src := spec.GetSource()
	// The virt machine has no SATA controller: the CD-ROM goes on virtio-scsi.
	cdromBus := "sata"
	if arm {
		cdromBus = "scsi"
		devs.Controllers = append(devs.Controllers, libvirtxml.DomainController{Type: "scsi", Model: "virtio-scsi"})
	}
	if src.GetKind() == agentv1.VmSpec_InstallSource_KIND_ISO {
		devs.Disks = append(devs.Disks, libvirtxml.DomainDisk{
			Device:   "cdrom",
			Driver:   &libvirtxml.DomainDiskDriver{Name: "qemu", Type: "raw"},
			Source:   &libvirtxml.DomainDiskSource{File: &libvirtxml.DomainDiskSourceFile{File: src.GetPath()}},
			Target:   &libvirtxml.DomainDiskTarget{Dev: "sda", Bus: cdromBus},
			ReadOnly: &libvirtxml.DomainDiskReadOnly{},
			Boot:     nextBoot(),
		})
	}
	if HasDisk(spec) {
		format := VolumeFormat(spec)
		if spec.GetDisk().GetKind() == agentv1.VmSpec_Disk_KIND_EXISTING {
			format = PathFormat(diskPath)
		}
		disk := libvirtxml.DomainDisk{
			Device: "disk",
			Driver: &libvirtxml.DomainDiskDriver{Name: "qemu", Type: format, Discard: "unmap"},
			Source: &libvirtxml.DomainDiskSource{File: &libvirtxml.DomainDiskSourceFile{File: diskPath}},
			Target: &libvirtxml.DomainDiskTarget{Dev: "vda", Bus: "virtio"},
		}
		// The disk is the boot device unless something else was asked for first;
		// a blank new disk is simply skipped by the firmware.
		disk.Boot = nextBoot()
		devs.Disks = append(devs.Disks, disk)
	}

	network := spec.GetNetwork()
	if network == "" {
		network = DefaultNetwork
	}
	iface := libvirtxml.DomainInterface{
		Source: &libvirtxml.DomainInterfaceSource{Network: &libvirtxml.DomainInterfaceSourceNetwork{Network: network}},
		Model:  &libvirtxml.DomainInterfaceModel{Type: "virtio"},
	}
	if host.Session && network == DefaultNetwork {
		iface.Source = &libvirtxml.DomainInterfaceSource{User: &libvirtxml.DomainInterfaceSourceUser{}}
	}
	if src.GetKind() == agentv1.VmSpec_InstallSource_KIND_PXE {
		iface.Boot = nextBoot()
	}
	devs.Interfaces = []libvirtxml.DomainInterface{iface}

	if spec.GetVnc() {
		devs.Graphics = []libvirtxml.DomainGraphic{{
			VNC: &libvirtxml.DomainGraphicVNC{
				AutoPort: "yes",
				// Local only: the web console relays it through the agent. See
				// libvirt.VNCEndpoint, which refuses anything else.
				Listeners: []libvirtxml.DomainGraphicListener{{
					Address: &libvirtxml.DomainGraphicListenerAddress{Address: "127.0.0.1"},
				}},
			},
		}}
		devs.Videos = []libvirtxml.DomainVideo{{Model: libvirtxml.DomainVideoModel{Type: "virtio", Heads: 1, Primary: "yes"}}}
		devs.Inputs = []libvirtxml.DomainInput{{Type: "tablet", Bus: "usb"}}
		if arm {
			// No PS/2 here: the guest needs an xhci controller and a USB keyboard.
			devs.Controllers = append(devs.Controllers, libvirtxml.DomainController{Type: "usb", Model: "qemu-xhci"})
			devs.Inputs = append(devs.Inputs, libvirtxml.DomainInput{Type: "keyboard", Bus: "usb"})
		}
	}
	if spec.GetSerial() {
		port := uint(0)
		pty := &libvirtxml.DomainChardevSource{Pty: &libvirtxml.DomainChardevSourcePty{}}
		serial := &libvirtxml.DomainSerialTarget{Type: "isa-serial", Port: &port}
		if arm {
			serial = &libvirtxml.DomainSerialTarget{
				Type: "system-serial", Port: &port,
				Model: &libvirtxml.DomainSerialTargetModel{Name: "pl011"},
			}
		}
		devs.Serials = []libvirtxml.DomainSerial{{Source: pty, Target: serial}}
		devs.Consoles = []libvirtxml.DomainConsole{{
			Source: pty,
			Target: &libvirtxml.DomainConsoleTarget{Type: "serial", Port: &port},
		}}
	}

	// Guest agent channel, balloon and a random number source: what a modern guest
	// expects, and cheap.
	devs.Channels = []libvirtxml.DomainChannel{{
		Source: &libvirtxml.DomainChardevSource{UNIX: &libvirtxml.DomainChardevSourceUNIX{}},
		Target: &libvirtxml.DomainChannelTarget{VirtIO: &libvirtxml.DomainChannelTargetVirtIO{Name: "org.qemu.guest_agent.0"}},
	}}
	devs.MemBalloon = &libvirtxml.DomainMemBalloon{Model: "virtio"}
	devs.RNGs = []libvirtxml.DomainRNG{{
		Model:   "virtio",
		Backend: &libvirtxml.DomainRNGBackend{Random: &libvirtxml.DomainRNGBackendRandom{Device: "/dev/urandom"}},
	}}

	applyTuning(dom, spec, host)
	return dom.Marshal()
}

// xmlEscape makes s safe as XML text.
func xmlEscape(s string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}
