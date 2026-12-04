package domainxml

import (
	"net"
	"net/netip"
	"regexp"

	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
	"libvirt.org/go/libvirtxml"
)

// bridgePattern is what Linux accepts as an interface name (at most 15 characters).
var bridgePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,14}$`)

// The prefix lengths worth serving addresses on: shorter than /8 is a mistake and a /30
// has no room for a guest next to the host.
const (
	minPrefix = 8
	maxPrefix = 29
)

// BuildNetwork returns the libvirt XML of the virtual network a create_network command
// asks for. Failures wrap ErrInvalidSpec.
func BuildNetwork(cmd *agentv1.CreateNetworkCommand) (string, error) {
	if cmd == nil || !namePattern.MatchString(cmd.GetName()) {
		return "", invalid("network name must be 1-64 letters, digits, '.', '_' or '-', starting with a letter or digit")
	}
	if b := cmd.GetBridge(); b != "" && !bridgePattern.MatchString(b) {
		return "", invalid("bridge name must be 1-15 letters, digits, '.', '_' or '-'")
	}

	def := libvirtxml.Network{Name: cmd.GetName()}
	switch cmd.GetMode() {
	case agentv1.CreateNetworkCommand_MODE_BRIDGE:
		if cmd.GetBridge() == "" {
			return "", invalid("a bridged network needs the name of the host bridge")
		}
		if cmd.GetAddress() != "" || cmd.GetDhcp() {
			return "", invalid("a bridged network has no address or DHCP of its own")
		}
		def.Forward = &libvirtxml.NetworkForward{Mode: "bridge"}
		def.Bridge = &libvirtxml.NetworkBridge{Name: cmd.GetBridge()}
	case agentv1.CreateNetworkCommand_MODE_NAT, agentv1.CreateNetworkCommand_MODE_ISOLATED:
		ip, err := networkIP(cmd.GetAddress(), cmd.GetDhcp())
		if err != nil {
			return "", err
		}
		def.IPs = []libvirtxml.NetworkIP{ip}
		def.Bridge = &libvirtxml.NetworkBridge{Name: cmd.GetBridge(), STP: "on", Delay: "0"}
		if cmd.GetMode() == agentv1.CreateNetworkCommand_MODE_NAT {
			def.Forward = &libvirtxml.NetworkForward{Mode: "nat"}
		}
	default:
		return "", invalid("unknown network mode")
	}
	return def.Marshal()
}

// networkIP builds the host's address on the network and, when asked, a DHCP range
// over the rest of it. The host address must be the first or the last usable address,
// so that the range is one block that does not contain it.
func networkIP(cidr string, dhcp bool) (libvirtxml.NetworkIP, error) {
	prefix, err := netip.ParsePrefix(cidr)
	if err != nil || !prefix.Addr().Is4() {
		return libvirtxml.NetworkIP{}, invalid("address must be an IPv4 address with a prefix, such as 192.168.150.1/24")
	}
	if prefix.Bits() < minPrefix || prefix.Bits() > maxPrefix {
		return libvirtxml.NetworkIP{}, invalid("the prefix must be between /%d and /%d", minPrefix, maxPrefix)
	}
	host := prefix.Addr()
	base := prefix.Masked().Addr()
	first := base.Next()
	last := lastAddr(prefix).Prev()
	if host != first && host != last {
		return libvirtxml.NetworkIP{}, invalid("the host address must be the first or the last usable address of the network")
	}

	ip := libvirtxml.NetworkIP{
		Address: host.String(),
		Netmask: net.IP(net.CIDRMask(prefix.Bits(), 32)).String(),
	}
	if dhcp {
		start, end := first.Next(), last
		if host == last {
			start, end = first, last.Prev()
		}
		ip.DHCP = &libvirtxml.NetworkDHCP{
			Ranges: []libvirtxml.NetworkDHCPRange{{Start: start.String(), End: end.String()}},
		}
	}
	return ip, nil
}

// lastAddr is the broadcast address of an IPv4 prefix.
func lastAddr(p netip.Prefix) netip.Addr {
	a := p.Masked().Addr().As4()
	host := 32 - p.Bits()
	for i := 3; i >= 0 && host > 0; i-- {
		n := host
		if n > 8 {
			n = 8
		}
		a[i] |= byte(0xff >> (8 - n))
		host -= n
	}
	return netip.AddrFrom4(a)
}
