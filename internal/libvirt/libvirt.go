// Package libvirt is the hypervisor.Hypervisor backed by a real libvirt daemon.
//
// It needs the libvirt development headers to build (CGO). The libvirt calls the
// agent uses are behind the small Conn and Domain interfaces so tests can mock
// them; see adapter.go for the real implementations.
package libvirt

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os/user"
	"runtime"
	"sync"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/virtmm/svmm-agent/internal/hypervisor"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
	lv "libvirt.org/go/libvirt"
)

// Conn is the part of a libvirt connection the agent uses.
type Conn interface {
	GetHostname() (string, error)
	GetNodeInfo() (*lv.NodeInfo, error)
	GetCapabilities() (string, error)
	ListDomains() ([]Domain, error)
	LookupDomain(uuid string) (Domain, error)
	IsAlive() (bool, error)
	Close() error
}

// Domain is the part of a libvirt domain the agent uses. Free releases it.
type Domain interface {
	UUID() (string, error)
	Name() (string, error)
	Info() (*lv.DomainInfo, error)
	XML() (string, error)
	Create() error
	Shutdown() error
	Destroy() error
	Free() error
}

// Dialer opens a connection to a libvirt URI.
type Dialer func(uri string) (Conn, error)

// Hypervisor talks to one libvirt URI. It connects on first use and reconnects
// after a failure, so a libvirt that starts after the agent is picked up on the
// next report. It is safe for concurrent use.
type Hypervisor struct {
	uri  string
	dial Dialer

	mu   sync.Mutex
	conn Conn
}

var _ hypervisor.Hypervisor = (*Hypervisor)(nil)

// New returns a hypervisor for uri (for example "qemu:///system"). It does not
// connect yet. A nil dial uses the real libvirt.
func New(uri string, dial Dialer) *Hypervisor {
	if dial == nil {
		dial = Dial
	}
	return &Hypervisor{uri: uri, dial: dial}
}

// DefaultURI is the libvirt URI used when none is configured: the per-user
// session on macOS (there is no system daemon there), the system daemon elsewhere.
func DefaultURI() string {
	if runtime.GOOS == "darwin" {
		return "qemu:///session"
	}
	return "qemu:///system"
}

// connection returns a live connection, opening one when needed.
func (h *Hypervisor) connection() (Conn, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.conn != nil {
		if alive, err := h.conn.IsAlive(); err == nil && alive {
			return h.conn, nil
		}
		_ = h.conn.Close()
		h.conn = nil
	}
	c, err := h.dial(h.uri)
	if err != nil {
		return nil, fmt.Errorf("libvirt %s: %w", h.uri, err)
	}
	// A connection that opens but cannot answer is as good as none.
	if _, err := c.GetCapabilities(); err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("libvirt %s: %w", h.uri, err)
	}
	h.conn = c
	return c, nil
}

// Close releases the libvirt connection.
func (h *Hypervisor) Close() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.conn == nil {
		return nil
	}
	err := h.conn.Close()
	h.conn = nil
	return err
}

// Registration describes the connection and the machine. The host UUID is the
// one libvirt reports, so the system and session agents of one machine share it.
func (h *Hypervisor) Registration(context.Context) (*agentv1.Registration, error) {
	c, err := h.connection()
	if err != nil {
		return nil, err
	}
	caps, err := c.GetCapabilities()
	if err != nil {
		return nil, err
	}
	uuid, err := hostUUID(caps)
	if err != nil {
		return nil, err
	}
	hostname, err := c.GetHostname()
	if err != nil {
		return nil, err
	}
	info, err := c.GetNodeInfo()
	if err != nil {
		return nil, err
	}

	reg := &agentv1.Registration{
		ConnectionType: connectionType(h.uri),
		Host: &agentv1.HostHardware{
			Uuid:        uuid,
			Hostname:    hostname,
			Os:          &agentv1.OperatingSystem{Name: runtime.GOOS},
			CpuModel:    info.Model,
			CpuCount:    uint32(info.Cpus),
			MemoryBytes: info.Memory << 10, // libvirt reports KiB
			Nics:        nics(),
		},
	}
	if reg.ConnectionType == agentv1.Registration_CONNECTION_TYPE_SESSION {
		if u, err := user.Current(); err == nil {
			reg.User = u.Username
		}
	}
	return reg, nil
}

// ListVMs returns every defined domain with its raw XML.
func (h *Hypervisor) ListVMs(context.Context) ([]*agentv1.Vm, error) {
	c, err := h.connection()
	if err != nil {
		return nil, err
	}
	doms, err := c.ListDomains()
	if err != nil {
		return nil, err
	}
	now := time.Now()
	out := make([]*agentv1.Vm, 0, len(doms))
	for _, d := range doms {
		vm, err := toVM(d, now)
		_ = d.Free()
		if err != nil {
			return nil, err
		}
		out = append(out, vm)
	}
	return out, nil
}

// GetVM returns one VM, or hypervisor.ErrNotFound.
func (h *Hypervisor) GetVM(_ context.Context, uuid string) (*agentv1.Vm, error) {
	d, err := h.lookup(uuid)
	if err != nil {
		return nil, err
	}
	defer func() { _ = d.Free() }()
	return toVM(d, time.Now())
}

// StartVM starts the VM; starting a running VM is not an error.
func (h *Hypervisor) StartVM(_ context.Context, uuid string) error {
	d, err := h.lookup(uuid)
	if err != nil {
		return err
	}
	defer func() { _ = d.Free() }()
	if active(d) {
		return nil
	}
	return d.Create()
}

// StopVM shuts the VM down, or destroys it when force is set; stopping a stopped
// VM is not an error.
func (h *Hypervisor) StopVM(_ context.Context, uuid string, force bool) error {
	d, err := h.lookup(uuid)
	if err != nil {
		return err
	}
	defer func() { _ = d.Free() }()
	if !active(d) {
		return nil
	}
	if force {
		return d.Destroy()
	}
	return d.Shutdown()
}

func (h *Hypervisor) lookup(uuid string) (Domain, error) {
	c, err := h.connection()
	if err != nil {
		return nil, err
	}
	d, err := c.LookupDomain(uuid)
	if err != nil {
		var lerr lv.Error
		if errors.As(err, &lerr) && lerr.Code == lv.ERR_NO_DOMAIN {
			return nil, hypervisor.ErrNotFound
		}
		return nil, err
	}
	return d, nil
}

func active(d Domain) bool {
	info, err := d.Info()
	if err != nil {
		return false
	}
	return info.State != lv.DOMAIN_SHUTOFF && info.State != lv.DOMAIN_NOSTATE
}

func toVM(d Domain, now time.Time) (*agentv1.Vm, error) {
	uuid, err := d.UUID()
	if err != nil {
		return nil, err
	}
	name, err := d.Name()
	if err != nil {
		return nil, err
	}
	info, err := d.Info()
	if err != nil {
		return nil, err
	}
	xmlDesc, err := d.XML()
	if err != nil {
		return nil, err
	}
	return &agentv1.Vm{
		Uuid:        uuid,
		Name:        name,
		State:       state(info.State),
		Vcpus:       uint32(info.NrVirtCpu),
		MemoryBytes: info.MaxMem << 10, // libvirt reports KiB
		Xml:         xmlDesc,
		ObservedAt:  timestamppb.New(now),
	}, nil
}

func state(s lv.DomainState) agentv1.Vm_State {
	switch s {
	case lv.DOMAIN_RUNNING:
		return agentv1.Vm_STATE_RUNNING
	case lv.DOMAIN_BLOCKED:
		return agentv1.Vm_STATE_BLOCKED
	case lv.DOMAIN_PAUSED:
		return agentv1.Vm_STATE_PAUSED
	case lv.DOMAIN_SHUTDOWN:
		return agentv1.Vm_STATE_SHUTDOWN
	case lv.DOMAIN_SHUTOFF:
		return agentv1.Vm_STATE_SHUTOFF
	case lv.DOMAIN_CRASHED:
		return agentv1.Vm_STATE_CRASHED
	case lv.DOMAIN_PMSUSPENDED:
		return agentv1.Vm_STATE_PMSUSPENDED
	}
	return agentv1.Vm_STATE_UNSPECIFIED
}

func connectionType(uri string) agentv1.Registration_ConnectionType {
	u, err := url.Parse(uri)
	if err != nil {
		return agentv1.Registration_CONNECTION_TYPE_UNSPECIFIED
	}
	switch u.Path {
	case "/system":
		return agentv1.Registration_CONNECTION_TYPE_SYSTEM
	case "/session":
		return agentv1.Registration_CONNECTION_TYPE_SESSION
	}
	return agentv1.Registration_CONNECTION_TYPE_UNSPECIFIED
}

// hostUUID extracts <capabilities><host><uuid> from libvirt's capabilities XML.
func hostUUID(caps string) (string, error) {
	var doc struct {
		UUID string `xml:"host>uuid"`
	}
	if err := xml.Unmarshal([]byte(caps), &doc); err != nil {
		return "", fmt.Errorf("reading libvirt capabilities: %w", err)
	}
	if doc.UUID == "" {
		return "", errors.New("libvirt reports no host UUID")
	}
	return doc.UUID, nil
}

// nics lists the physical-looking network interfaces (not loopback, not down
// without a hardware address).
func nics() []*agentv1.NetworkInterface {
	ifs, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []*agentv1.NetworkInterface
	for _, i := range ifs {
		if i.Flags&net.FlagLoopback != 0 || len(i.HardwareAddr) == 0 {
			continue
		}
		n := &agentv1.NetworkInterface{
			Name:   i.Name,
			Mac:    i.HardwareAddr.String(),
			LinkUp: i.Flags&net.FlagUp != 0,
		}
		if addrs, err := i.Addrs(); err == nil {
			for _, a := range addrs {
				n.Addresses = append(n.Addresses, a.String())
			}
		}
		out = append(out, n)
	}
	return out
}
