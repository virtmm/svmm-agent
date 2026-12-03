package libvirt

import (
	"encoding/xml"
	"fmt"
	"net"
	"path/filepath"
	"strconv"

	"github.com/virtmm/svmm-agent/internal/hypervisor"
)

// VNCEndpoint reads the VNC server of a running domain from its live XML.
//
// Only an absolute unix socket path or a loopback address with a port is
// accepted. A VNC server on any other address is reachable from the network
// without the tunnel's checks, so it is refused with hypervisor.ErrNoConsole
// rather than relayed.
func VNCEndpoint(domainXML string) (hypervisor.Endpoint, error) {
	var doc struct {
		Graphics []struct {
			Type    string `xml:"type,attr"`
			Port    string `xml:"port,attr"`
			Socket  string `xml:"socket,attr"`
			Address string `xml:"listen,attr"`
			Listen  []struct {
				Type    string `xml:"type,attr"`
				Address string `xml:"address,attr"`
				Socket  string `xml:"socket,attr"`
			} `xml:"listen"`
		} `xml:"devices>graphics"`
	}
	if err := xml.Unmarshal([]byte(domainXML), &doc); err != nil {
		return hypervisor.Endpoint{}, fmt.Errorf("reading domain XML: %w", err)
	}

	for _, g := range doc.Graphics {
		if g.Type != "vnc" {
			continue
		}
		socket, address := g.Socket, g.Address
		for _, l := range g.Listen {
			switch l.Type {
			case "socket":
				if socket == "" {
					socket = l.Socket
				}
			case "address":
				if address == "" {
					address = l.Address
				}
			}
		}

		if socket != "" {
			if !filepath.IsAbs(socket) || filepath.Clean(socket) != socket {
				return hypervisor.Endpoint{}, fmt.Errorf("%w: unsafe VNC socket path", hypervisor.ErrNoConsole)
			}
			return hypervisor.Endpoint{Network: "unix", Address: socket}, nil
		}

		if !loopback(address) {
			return hypervisor.Endpoint{}, fmt.Errorf(
				"%w: VNC listens on %q; set listen to 127.0.0.1 or a unix socket", hypervisor.ErrNoConsole, address)
		}
		port, err := strconv.Atoi(g.Port)
		if err != nil || port <= 0 || port > 65535 {
			// -1 means libvirt has not allocated the port (the VM is not running).
			return hypervisor.Endpoint{}, fmt.Errorf("%w: VNC has no port yet", hypervisor.ErrNoConsole)
		}
		return hypervisor.Endpoint{Network: "tcp", Address: net.JoinHostPort(address, strconv.Itoa(port))}, nil
	}
	return hypervisor.Endpoint{}, fmt.Errorf("%w: the VM has no VNC display", hypervisor.ErrNoConsole)
}

func loopback(address string) bool {
	if address == "localhost" {
		return true
	}
	ip := net.ParseIP(address)
	return ip != nil && ip.IsLoopback()
}
