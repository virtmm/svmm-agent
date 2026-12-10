package libvirt

import (
	"encoding/xml"
	"fmt"
	"slices"
	"sort"
	"strings"

	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
	"libvirt.org/go/libvirtxml"
)

// domainCapabilities turns libvirt's domain capabilities XML for one architecture
// into the message the server uses as feature gates, and adds the snapshot
// features that only the hypervisor capabilities XML (caps) knows.
func domainCapabilities(domcaps, caps, arch string) (*agentv1.DomainCapabilities, error) {
	var dc libvirtxml.DomainCaps
	if err := dc.Unmarshal(domcaps); err != nil {
		return nil, err
	}
	out := &agentv1.DomainCapabilities{Arch: dc.Arch, Machine: dc.Machine}
	if out.Arch == "" {
		out.Arch = arch
	}
	if dc.VCPU != nil {
		out.MaxVcpus = uint32(dc.VCPU.Max)
	}
	if os := dc.OS; os != nil {
		if os.Loader != nil && os.Loader.Supported == "yes" {
			out.Uefi = true
		}
		out.FirmwareValues = enumValues(os.Enums, "firmware")
	}
	if dc.CPU != nil {
		for _, m := range dc.CPU.Modes {
			switch m.Name {
			case "custom":
				for _, model := range m.Models {
					// Models the host cannot run are of no use to a user.
					if model.Usable != "no" {
						out.CpuModels = append(out.CpuModels, model.Name)
					}
				}
			case "host-model":
				if len(m.Models) > 0 {
					out.CpuHostModel = m.Models[0].Name
				}
			}
		}
	}
	if d := dc.Devices; d != nil {
		if d.Disk != nil {
			out.DiskBusTypes = enumValues(d.Disk.Enums, "bus")
			out.DiskDevices = enumValues(d.Disk.Enums, "diskDevice")
			out.DiskModels = enumValues(d.Disk.Enums, "model")
		}
		if d.FileSystem != nil {
			supported := d.FileSystem.Supported == "yes"
			out.Filesystem = &supported
			if supported {
				out.FilesystemDrivers = enumValues(d.FileSystem.Enums, "driverType")
			}
		}
		if d.Graphics != nil {
			types := enumValues(d.Graphics.Enums, "type")
			out.Spice = slices.Contains(types, "spice")
			out.Vnc = slices.Contains(types, "vnc")
		}
		if d.Channel != nil && slices.Contains(enumValues(d.Channel.Enums, "type"), "spicevmc") {
			out.Spice = true
		}
		if d.TPM != nil {
			out.Tpm = len(enumValues(d.TPM.Enums, "model")) > 0
		}
		if d.Interface != nil {
			out.InterfaceBackends = enumValues(d.Interface.Enums, "backendType")
		}
	}
	if mb := dc.MemoryBacking; mb != nil && mb.Supported == "yes" {
		out.MemoryBackingSources = enumValues(mb.Enums, "sourceType")
	}
	out.DiskSnapshot, out.ExternalSnapshot = snapshotFeatures(caps, out.Arch)
	return out, nil
}

func enumValues(enums []libvirtxml.DomainCapsEnum, name string) []string {
	for _, e := range enums {
		if e.Name == name {
			return e.Values
		}
	}
	return nil
}

// snapshotFeatures reads the hypervisor's snapshot support for guests of arch.
func snapshotFeatures(caps, arch string) (disk, external bool) {
	var doc struct {
		Guests []struct {
			Arch struct {
				Name string `xml:"name,attr"`
			} `xml:"arch"`
			Features struct {
				DiskSnapshot *struct {
					Default string `xml:"default,attr"`
				} `xml:"disksnapshot"`
				ExternalSnapshot *struct{} `xml:"externalSnapshot"`
			} `xml:"features"`
		} `xml:"guest"`
	}
	if err := xml.Unmarshal([]byte(caps), &doc); err != nil {
		return false, false
	}
	for _, g := range doc.Guests {
		if g.Arch.Name != arch {
			continue
		}
		if f := g.Features.DiskSnapshot; f != nil && (f.Default == "on" || f.Default == "yes") {
			disk = true
		}
		if g.Features.ExternalSnapshot != nil {
			external = true
		}
	}
	return disk, external
}

// guestCapabilities asks libvirt what a guest of the host's own architecture can use.
// When it cannot, the second result says why (libvirt's own words), so that the server
// can show the reason instead of guessing; exactly one of the two is set.
func guestCapabilities(c Conn, caps string) (*agentv1.DomainCapabilities, string) {
	arch := hostFor(caps).Arch
	if arch == "" {
		return nil, "the host architecture is not in libvirt's capabilities"
	}
	dc, err := c.DomainCapabilities(arch, "")
	if err != nil {
		return nil, fmt.Sprintf("libvirt could not describe %s guests: %v", arch, err)
	}
	out, err := domainCapabilities(dc, caps, arch)
	if err != nil {
		return nil, fmt.Sprintf("libvirt's answer for %s guests could not be read: %v", arch, err)
	}
	return out, ""
}

// guestMachines reads, for every guest architecture of the hypervisor capabilities, its
// machine types in the order libvirt lists them (the first is the default) and the names
// that are aliases (pc, q35, virt) of a versioned machine.
func guestMachines(caps string) []machineList {
	var doc struct {
		Guests []struct {
			Arch struct {
				Name     string `xml:"name,attr"`
				Machines []struct {
					Canonical string `xml:"canonical,attr"`
					Name      string `xml:",chardata"`
				} `xml:"machine"`
			} `xml:"arch"`
		} `xml:"guest"`
	}
	if err := xml.Unmarshal([]byte(caps), &doc); err != nil {
		return nil
	}
	byArch := map[string]*machineList{}
	var order []string
	for _, g := range doc.Guests {
		name := g.Arch.Name
		if name == "" {
			continue
		}
		ml := byArch[name]
		if ml == nil {
			ml = &machineList{Arch: name, targets: map[string]bool{}}
			byArch[name] = ml
			order = append(order, name)
		}
		for _, m := range g.Arch.Machines {
			n := strings.TrimSpace(m.Name)
			if n == "" || slices.Contains(ml.Machines, n) {
				continue
			}
			ml.Machines = append(ml.Machines, n)
			if m.Canonical != "" {
				ml.targets[m.Canonical] = true
			}
		}
	}
	sort.Strings(order)
	out := make([]machineList, 0, len(order))
	for _, name := range order {
		out = append(out, *byArch[name])
	}
	return out
}

// machineList is the machine types of one guest architecture.
type machineList struct {
	Arch     string
	Machines []string
	// targets are the versioned machines some alias points to; asking about them as well
	// would repeat what their alias says.
	targets map[string]bool
}

// allGuestCapabilities describes every guest architecture and machine type of the host, not
// only its own: the machine types of each architecture, and what a guest can use on each
// machine that is not the target of an alias. Best effort, like the rest of the
// capabilities: machines libvirt cannot describe (for example without an emulator
// installed) are left out.
func allGuestCapabilities(c Conn, caps string) ([]*agentv1.DomainCapabilities, []*agentv1.GuestMachines) {
	var guests []*agentv1.DomainCapabilities
	var machines []*agentv1.GuestMachines
	for _, ml := range guestMachines(caps) {
		gm := &agentv1.GuestMachines{Arch: ml.Arch, Machines: ml.Machines}
		if len(ml.Machines) > 0 {
			gm.DefaultMachine = ml.Machines[0]
		}
		machines = append(machines, gm)

		ask := []string{}
		for _, m := range ml.Machines {
			if !ml.targets[m] {
				ask = append(ask, m)
			}
		}
		if len(ask) == 0 {
			ask = []string{""}
		}
		for _, m := range ask {
			raw, err := c.DomainCapabilities(ml.Arch, m)
			if err != nil {
				continue
			}
			dc, err := domainCapabilities(raw, caps, ml.Arch)
			if err != nil {
				continue
			}
			if m != "" && dc.Machine == "" {
				dc.Machine = m
			}
			guests = append(guests, dc)
		}
	}
	return guests, machines
}
