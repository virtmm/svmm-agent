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
//
// Each list is independent: a connection without a storage driver still reports its
// networks, and the other way round, so one missing driver does not hide everything.
// It fails only when neither list can be read, with both reasons in the error. Details
// that cannot be read (a definition that does not parse) are left empty.
func (h *Hypervisor) Resources(context.Context) (*agentv1.HostResources, error) {
	c, err := h.connection()
	if err != nil {
		return nil, err
	}
	nets, netErr := c.ListNetworks()
	pools, poolErr := c.ListStoragePools()
	if netErr != nil && poolErr != nil {
		return nil, fmt.Errorf("list networks: %v; list storage pools: %v", netErr, poolErr)
	}
	out := &agentv1.HostResources{}
	out.Interfaces = hostInterfaces(sysClassNet, interfaceAddrs)
	// Best effort: a host without the node device driver still reports the rest.
	if descrs, err := c.ListNodeDevices(); err == nil {
		for _, x := range descrs {
			if d, ok := nodeDevice(x); ok {
				out.Devices = append(out.Devices, d)
			}
		}
	}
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
	out.Source = poolSource(def)
	if def.Target != nil {
		out.Path = def.Target.Path
	}
	return out
}

// poolSource is where the data of a pool comes from: host:/dir for NFS, host/iqn for iSCSI, the
// volume group for LVM; empty for a plain directory.
func poolSource(def libvirtxml.StoragePool) string {
	s := def.Source
	if s == nil {
		return ""
	}
	host := ""
	if len(s.Host) > 0 {
		host = s.Host[0].Name
	}
	switch {
	case host != "" && s.Dir != nil:
		return host + ":" + s.Dir.Path
	case host != "" && len(s.Device) > 0:
		return host + "/" + s.Device[0].Path
	case host != "":
		return host
	case s.Name != "":
		return s.Name
	case s.Dir != nil:
		return s.Dir.Path
	}
	return ""
}
