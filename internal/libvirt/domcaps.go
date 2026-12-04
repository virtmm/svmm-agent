package libvirt

import (
	"encoding/xml"
	"fmt"
	"slices"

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
		if f := g.Features.DiskSnapshot; f != nil && f.Default == "yes" {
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
	dc, err := c.DomainCapabilities(arch)
	if err != nil {
		return nil, fmt.Sprintf("libvirt could not describe %s guests: %v", arch, err)
	}
	out, err := domainCapabilities(dc, caps, arch)
	if err != nil {
		return nil, fmt.Sprintf("libvirt's answer for %s guests could not be read: %v", arch, err)
	}
	return out, ""
}
