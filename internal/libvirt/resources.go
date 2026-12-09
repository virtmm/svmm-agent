package libvirt

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"time"

	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
	lv "libvirt.org/go/libvirt"
	"libvirt.org/go/libvirtxml"
)

// NetworkInfo is what libvirt says about one virtual network.
type NetworkInfo struct {
	Name, UUID                    string
	Active, Persistent, Autostart bool
	// XML is the network's definition.
	XML string
	// Leases are the DHCP leases of an active network; empty when it has none or libvirt could not say.
	Leases []LeaseInfo
}

// LeaseInfo is one DHCP lease of a virtual network.
type LeaseInfo struct {
	MAC, IP, Hostname string
	// Expires is the end of the lease; the zero time when it does not end.
	Expires time.Time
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
	out.Topology = h.hostTopology(c, h.capsXML(c), h.nodeInfo(c))
	// Best effort: a host without the node device driver still reports the rest.
	if descrs, err := c.ListNodeDevices(); err == nil {
		for _, x := range descrs {
			if d, ok := nodeDevice(x); ok {
				out.Devices = append(out.Devices, d)
			}
		}
	}
	markAssignable(out.Devices, h.sysRoot, interfaceAddrs)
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
	for _, l := range n.Leases {
		lease := &agentv1.HostResources_Lease{Mac: l.MAC, Ip: l.IP, Hostname: l.Hostname}
		if !l.Expires.IsZero() {
			lease.ExpiresAt = l.Expires.Unix()
		}
		out.Leases = append(out.Leases, lease)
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
	if def.Domain != nil {
		out.Domain = def.Domain.Name
	}
	for _, ip := range def.IPs {
		v6 := ip.Family == "ipv6"
		if ip.DHCP != nil {
			out.Dhcp = true
			if !v6 && out.DhcpStart == "" && len(ip.DHCP.Ranges) > 0 {
				out.DhcpStart, out.DhcpEnd = ip.DHCP.Ranges[0].Start, ip.DHCP.Ranges[0].End
			}
			for _, h := range ip.DHCP.Hosts {
				out.StaticHosts = append(out.StaticHosts, &agentv1.HostResources_HostEntry{Mac: h.MAC, Name: h.Name, Ip: h.IP})
			}
		}
		switch {
		case v6 && out.Ipv6Address == "":
			out.Ipv6Address = cidr(ip)
		case !v6 && out.Address == "" && ip.Address != "":
			out.Address = cidr(ip)
		}
	}
	// A network with no IPv4 address shows its IPv6 one as its address, as before.
	if out.Address == "" {
		out.Address = out.Ipv6Address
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

// capsXML and nodeInfo are the best-effort reads the topology needs: a connection that cannot
// answer leaves the topology out.
func (h *Hypervisor) capsXML(c Conn) string {
	caps, _ := c.GetCapabilities()
	return caps
}

func (h *Hypervisor) nodeInfo(c Conn) *lv.NodeInfo {
	info, err := c.GetNodeInfo()
	if err != nil {
		return nil
	}
	return info
}
