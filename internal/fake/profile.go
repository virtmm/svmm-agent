package fake

import (
	"fmt"
	"hash/fnv"
	"strings"

	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
	"google.golang.org/protobuf/proto"
)

// applyProfile makes the networks of the fake those of the profile, with identifiers of its own.
// Everything else of the profile is read when it is reported.
func (h *Hypervisor) applyProfile() {
	p := h.cfg.Profile
	if p == nil || len(p.Resources.GetNetworks()) == 0 {
		return
	}
	h.nets = nil
	for _, n := range p.Resources.GetNetworks() {
		n = proto.Clone(n).(*agentv1.HostResources_Network)
		n.Uuid = h.cfg.HostUUID + "-net-" + n.GetName()
		h.nets = append(h.nets, n)
	}
}

// profileRegistration is the registration of the profiled machine as this fake host.
func (h *Hypervisor) profileRegistration() *agentv1.Registration {
	reg := proto.Clone(h.cfg.Profile.Registration).(*agentv1.Registration)
	reg.ConnectionType = agentv1.Registration_CONNECTION_TYPE_SYSTEM
	if h.cfg.Session {
		reg.ConnectionType = agentv1.Registration_CONNECTION_TYPE_SESSION
	}
	reg.User = h.cfg.User
	reg.LibvirtStatus = agentv1.Registration_LIBVIRT_STATUS_OK
	reg.Host.Uuid = h.cfg.HostUUID
	reg.Host.Hostname = h.cfg.Hostname
	for _, n := range reg.Host.Nics {
		n.Mac = h.ownMAC(n.GetMac(), n.GetName())
	}
	return reg
}

// profileResources is what the profiled machine reports, as this fake host: its own network
// ids, pool ids and MAC addresses. The networks and pools made since start are included.
func (h *Hypervisor) profileResources(res *agentv1.HostResources) *agentv1.HostResources {
	out := proto.Clone(h.cfg.Profile.Resources).(*agentv1.HostResources)
	out.Networks = res.Networks
	out.Pools = nil
	for _, p := range h.cfg.Profile.Resources.GetPools() {
		p = proto.Clone(p).(*agentv1.HostResources_StoragePool)
		p.Uuid = h.cfg.HostUUID + "-pool-" + p.GetName()
		out.Pools = append(out.Pools, p)
	}
	if len(out.Pools) == 0 {
		out.Pools = res.Pools
	} else {
		for _, p := range h.extraPools {
			out.Pools = append(out.Pools, proto.Clone(p).(*agentv1.HostResources_StoragePool))
		}
	}
	for _, i := range out.Interfaces {
		i.Mac = h.ownMAC(i.GetMac(), i.GetName())
	}
	return out
}

// ownMAC keeps the vendor part (the first three octets) of a MAC address of the profile and
// makes the rest depend on this host and on what the address belongs to, so two fake hosts of
// one profile never share an address. The empty address stays empty.
func (h *Hypervisor) ownMAC(mac, what string) string {
	parts := strings.Split(strings.ToLower(mac), ":")
	if len(parts) != 6 {
		return mac
	}
	sum := fnv.New32a()
	_, _ = sum.Write([]byte(h.cfg.HostUUID + "/" + what + "/" + mac))
	s := sum.Sum32()
	return fmt.Sprintf("%s:%s:%s:%02x:%02x:%02x", parts[0], parts[1], parts[2], byte(s>>16), byte(s>>8), byte(s))
}
