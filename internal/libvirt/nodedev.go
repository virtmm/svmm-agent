package libvirt

import (
	"encoding/xml"
	"fmt"
	"strings"

	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

// nodeDevice reads a PCI device from libvirt's node device XML. ok is false for a device that
// is not PCI or cannot be read.
func nodeDevice(descr string) (*agentv1.HostResources_NodeDevice, bool) {
	var doc struct {
		Name   string `xml:"name"`
		Driver string `xml:"driver>name"`
		Caps   []struct {
			Type     string `xml:"type,attr"`
			Class    string `xml:"class"`
			Domain   int    `xml:"domain"`
			Bus      int    `xml:"bus"`
			Slot     int    `xml:"slot"`
			Function int    `xml:"function"`
			Product  struct {
				ID   string `xml:"id,attr"`
				Name string `xml:",chardata"`
			} `xml:"product"`
			Vendor struct {
				ID   string `xml:"id,attr"`
				Name string `xml:",chardata"`
			} `xml:"vendor"`
			IOMMU *struct {
				Number int `xml:"number,attr"`
			} `xml:"iommuGroup"`
			NUMA *struct {
				Node int `xml:"node,attr"`
			} `xml:"numa"`
		} `xml:"capability"`
	}
	if xml.Unmarshal([]byte(descr), &doc) != nil {
		return nil, false
	}
	for _, c := range doc.Caps {
		if c.Type != "pci" {
			continue
		}
		d := &agentv1.HostResources_NodeDevice{
			Name:       doc.Name,
			Type:       "pci",
			Address:    fmt.Sprintf("%04x:%02x:%02x.%x", c.Domain, c.Bus, c.Slot, c.Function),
			VendorId:   strings.TrimPrefix(c.Vendor.ID, "0x"),
			ProductId:  strings.TrimPrefix(c.Product.ID, "0x"),
			Vendor:     strings.TrimSpace(c.Vendor.Name),
			Product:    strings.TrimSpace(c.Product.Name),
			Class:      strings.TrimSpace(c.Class),
			Driver:     doc.Driver,
			IommuGroup: -1,
			NumaNode:   -1,
		}
		if c.IOMMU != nil {
			d.IommuGroup = int32(c.IOMMU.Number)
		}
		if c.NUMA != nil {
			d.NumaNode = int32(c.NUMA.Node)
		}
		return d, true
	}
	return nil, false
}
