package libvirt

import (
	"context"
	"fmt"
	"net"
	"strconv"

	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
	"libvirt.org/go/libvirtxml"
)

// NetworkInfo is what libvirt says about one virtual network.
type NetworkInfo struct {
	Name, UUID                    string
	Active, Persistent, Autostart bool
	// XML is the network's definition.
	XML string
}

// PoolInfo is what libvirt says about one storage pool.
type PoolInfo struct {
	Name, UUID                    string
	Active, Persistent, Autostart bool
	// Sizes in bytes; libvirt reports zeros for a pool that is not active.
	Capacity, Allocation, Available uint64
	// VolumeCount is only known for an active pool.
	VolumeCount uint32
	// XML is the pool's definition.
	XML string
}

// Resources lists the virtual networks and storage pools of the connection.
// Details that cannot be read (a definition that does not parse) are left empty
// rather than failing the whole report.
func (h *Hypervisor) Resources(context.Context) (*agentv1.HostResources, error) {
	c, err := h.connection()
	if err != nil {
		return nil, err
	}
	nets, err := c.ListNetworks()
	if err != nil {
		return nil, fmt.Errorf("list networks: %w", err)
	}
	pools, err := c.ListStoragePools()
	if err != nil {
		return nil, fmt.Errorf("list storage pools: %w", err)
	}
	out := &agentv1.HostResources{}
	for _, n := range nets {
		out.Networks = append(out.Networks, network(n))
	}
	for _, p := range pools {
		out.Pools = append(out.Pools, pool(p))
	}
	return out, nil
}

func network(n NetworkInfo) *agentv1.HostResources_Network {
	out := &agentv1.HostResources_Network{
		Name: n.Name, Uuid: n.UUID, Active: n.Active, Persistent: n.Persistent, Autostart: n.Autostart,
	}
	var def libvirtxml.Network
	if def.Unmarshal(n.XML) != nil {
		return out
	}
	if def.Bridge != nil {
		out.Bridge = def.Bridge.Name
	}
	if f := def.Forward; f != nil {
		out.ForwardMode = f.Mode
		if out.ForwardMode == "" {
			out.ForwardMode = "nat" // libvirt's default for a <forward/> without a mode
		}
	}
	for _, ip := range def.IPs {
		if ip.DHCP != nil {
			out.Dhcp = true
		}
		if out.Address == "" && ip.Address != "" {
			out.Address = cidr(ip)
		}
	}
	return out
}

// cidr writes a network address as address/prefix, from either of the two forms
// libvirt allows (prefix or netmask).
func cidr(ip libvirtxml.NetworkIP) string {
	prefix := int(ip.Prefix)
	if prefix == 0 && ip.Netmask != "" {
		if mask := net.ParseIP(ip.Netmask).To4(); mask != nil {
			prefix, _ = net.IPMask(mask).Size()
		}
	}
	if prefix == 0 {
		return ip.Address
	}
	return ip.Address + "/" + strconv.Itoa(prefix)
}

func pool(p PoolInfo) *agentv1.HostResources_StoragePool {
	out := &agentv1.HostResources_StoragePool{
		Name: p.Name, Uuid: p.UUID, Active: p.Active, Persistent: p.Persistent, Autostart: p.Autostart,
		CapacityBytes: p.Capacity, AllocationBytes: p.Allocation, AvailableBytes: p.Available,
		VolumeCount: p.VolumeCount,
	}
	var def libvirtxml.StoragePool
	if def.Unmarshal(p.XML) != nil {
		return out
	}
	out.Type = def.Type
	if def.Target != nil {
		out.Path = def.Target.Path
	}
	return out
}
