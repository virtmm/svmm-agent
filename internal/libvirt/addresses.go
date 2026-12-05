package libvirt

import (
	"context"
	"net"
	"strings"
	"sync"

	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
	lv "libvirt.org/go/libvirt"
)

// Where an address was learned, from most to least trusted.
const (
	SourceAgent = "agent"
	SourceLease = "lease"
	SourceARP   = "arp"
)

var addressSources = []string{SourceAgent, SourceLease, SourceARP}

// addressWorkers bounds how many VMs are asked at once: the guest agent source can wait for
// an unresponsive guest, which must not hold up the others.
const addressWorkers = 8

// GuestAddress is an IP address of a VM interface.
type GuestAddress struct {
	IP     string
	Prefix uint32
	IPv6   bool
}

// GuestInterface is a VM interface with the addresses a source knows for it.
type GuestInterface struct {
	Name  string
	MAC   string
	Addrs []GuestAddress
}

// Addresses finds the IP addresses of the running VMs from the guest agent, DHCP leases
// and the ARP table. A source that does not work for a VM (no guest agent, no lease) is
// skipped; a VM with no address at all is left out. An address several sources agree on
// keeps the most trusted one.
func (h *Hypervisor) Addresses(context.Context) (*agentv1.VmAddresses, error) {
	c, err := h.connection()
	if err != nil {
		return nil, err
	}
	doms, err := c.ListDomains()
	if err != nil {
		return nil, err
	}

	var (
		mu  sync.Mutex
		wg  sync.WaitGroup
		out = &agentv1.VmAddresses{}
		sem = make(chan struct{}, addressWorkers)
	)
	for _, d := range doms {
		sem <- struct{}{}
		wg.Add(1)
		go func(d Domain) {
			defer func() { <-sem; wg.Done(); _ = d.Free() }()
			info, err := d.Info()
			if err != nil || info.State != lv.DOMAIN_RUNNING {
				return
			}
			uuid, err := d.UUID()
			if err != nil {
				return
			}
			if ifs := discover(d); len(ifs) > 0 {
				mu.Lock()
				out.Vms = append(out.Vms, &agentv1.VmAddresses_Vm{VmUuid: uuid, Interfaces: ifs})
				mu.Unlock()
			}
		}(d)
	}
	wg.Wait()
	return out, nil
}

// discover merges what each source knows about one VM, by MAC and then by address.
func discover(d Domain) []*agentv1.VmAddresses_Interface {
	byMAC := map[string]*agentv1.VmAddresses_Interface{}
	var order []string
	seen := map[string]bool{} // mac|ip
	for _, src := range addressSources {
		ifs, err := d.InterfaceAddresses(src)
		if err != nil {
			continue
		}
		for _, gi := range ifs {
			mac := strings.ToLower(gi.MAC)
			if mac == "" || mac == "00:00:00:00:00:00" {
				continue // the guest's loopback
			}
			for _, a := range gi.Addrs {
				ip := net.ParseIP(a.IP)
				if ip == nil || ip.IsLoopback() || seen[mac+"|"+a.IP] {
					continue
				}
				seen[mac+"|"+a.IP] = true
				ifc := byMAC[mac]
				if ifc == nil {
					ifc = &agentv1.VmAddresses_Interface{Mac: mac}
					byMAC[mac] = ifc
					order = append(order, mac)
				}
				if ifc.Name == "" {
					ifc.Name = gi.Name
				}
				family := "ipv4"
				if a.IPv6 {
					family = "ipv6"
				}
				ifc.Addresses = append(ifc.Addresses, &agentv1.VmAddresses_Address{
					Ip: a.IP, Prefix: a.Prefix, Family: family, Source: src,
				})
			}
		}
	}
	out := make([]*agentv1.VmAddresses_Interface, 0, len(order))
	for _, mac := range order {
		out = append(out, byMAC[mac])
	}
	return out
}
