package domainxml

import (
	"crypto/rand"
	"fmt"
	"net"
	"strings"

	"libvirt.org/go/libvirtxml"
)

// Interface is the part of a VM network interface the agent changes.
type Interface struct {
	// Type is "network", "bridge" or "user".
	Type string
	// Source is the network or bridge name; empty for "user".
	Source string
	// Model is the NIC model, such as virtio or e1000.
	Model string
	MAC   string
	// LinkDown unplugs the cable.
	LinkDown bool
}

// NormalizeMAC returns mac in lower case with colons, or an ErrInvalidSpec error. Multicast
// addresses are refused.
func NormalizeMAC(mac string) (string, error) {
	hw, err := net.ParseMAC(strings.TrimSpace(mac))
	if err != nil || len(hw) != 6 || hw[0]&1 == 1 {
		return "", invalid("%q is not a valid unicast MAC address", mac)
	}
	return hw.String(), nil
}

// RandomMAC is a new address in the 52:54:00 range libvirt uses.
func RandomMAC() string {
	b := make([]byte, 3)
	_, _ = rand.Read(b)
	return fmt.Sprintf("52:54:00:%02x:%02x:%02x", b[0], b[1], b[2])
}

// BuildInterface returns the <interface> XML of nic. Failures wrap ErrInvalidSpec.
func BuildInterface(nic Interface) (string, error) {
	mac, err := NormalizeMAC(nic.MAC)
	if err != nil {
		return "", err
	}
	if !namePattern.MatchString(nic.Model) {
		return "", invalid("the NIC model is invalid")
	}
	def := libvirtxml.DomainInterface{
		MAC:   &libvirtxml.DomainInterfaceMAC{Address: mac},
		Model: &libvirtxml.DomainInterfaceModel{Type: nic.Model},
	}
	switch nic.Type {
	case "network":
		if !namePattern.MatchString(nic.Source) {
			return "", invalid("a network NIC needs the name of a virtual network")
		}
		def.Source = &libvirtxml.DomainInterfaceSource{Network: &libvirtxml.DomainInterfaceSourceNetwork{Network: nic.Source}}
	case "bridge":
		if !bridgePattern.MatchString(nic.Source) {
			return "", invalid("a bridge NIC needs the name of a host bridge")
		}
		def.Source = &libvirtxml.DomainInterfaceSource{Bridge: &libvirtxml.DomainInterfaceSourceBridge{Bridge: nic.Source}}
	case "user":
		if nic.Source != "" {
			return "", invalid("a user-mode NIC has no source")
		}
		def.Source = &libvirtxml.DomainInterfaceSource{User: &libvirtxml.DomainInterfaceSourceUser{}}
	default:
		return "", invalid("NIC type must be network, bridge or user")
	}
	if nic.LinkDown {
		def.Link = &libvirtxml.DomainInterfaceLink{State: "down"}
	}
	return def.Marshal()
}
