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
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/user"
	"runtime"
	"sort"
	"sync"
	"syscall"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/virtmm/svmm-agent/internal/hypervisor"
	"github.com/virtmm/svmm-agent/internal/poolpolicy"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
	lv "libvirt.org/go/libvirt"
)

// Conn is the part of a libvirt connection the agent uses.
type Conn interface {
	GetHostname() (string, error)
	GetNodeInfo() (*lv.NodeInfo, error)
	GetCapabilities() (string, error)
	GetLibVersion() (uint32, error)
	GetVersion() (uint32, error)
	GetType() (string, error)
	GetMaxVcpus(typeAttr string) (int, error)
	ListDomains() ([]Domain, error)
	LookupDomain(uuid string) (Domain, error)
	LookupDomainByName(name string) (Domain, error)
	// DomainCapabilities returns libvirt's domain capabilities XML for an architecture and
	// machine type (empty: the default machine).
	DomainCapabilities(arch, machine string) (string, error)
	// DomainStats samples the running domains.
	DomainStats() ([]DomainStat, error)
	// ListNetworks and ListStoragePools describe the virtual networks and storage pools.
	ListNetworks() ([]NetworkInfo, error)
	ListStoragePools() ([]PoolInfo, error)
	// ListNodeDevices gives the XML description of every PCI device of the host.
	ListNodeDevices() ([]string, error)
	// DefineNetwork defines a persistent virtual network from XML.
	DefineNetwork(xml string) (Network, error)
	// LookupNetwork finds a virtual network by name. A missing one gives an error
	// for which IsNoNetwork is true.
	LookupNetwork(name string) (Network, error)
	// DefinePool defines a persistent storage pool from XML; LookupPool finds one by name (a
	// missing one gives an error for which isNoStorage is true).
	DefinePool(xml string) (StoragePool, error)
	LookupPool(name string) (StoragePool, error)
	// DefineDomain defines a persistent domain from XML.
	DefineDomain(xml string) (Domain, error)
	// CreateVolume makes a volume in a storage pool and returns its path.
	CreateVolume(pool, name, format string, capacity uint64) (string, error)
	// ListVolumes lists the volumes of a pool by name; with limit > 0 at most that many, and
	// truncated says there were more. An unknown pool gives an error libvirt marks as such.
	ListVolumes(pool string, limit int) (vols []VolumeInfo, truncated bool, err error)
	// DeleteVolumeByPath removes the volume of a storage pool that is the file at path. A path
	// no pool knows is an error.
	DeleteVolumeByPath(path string) error
	// DeleteVolume removes a volume made by CreateVolume.
	DeleteVolume(pool, name string) error
	// CreateBackedVolume makes a qcow2 volume that is a copy-on-write overlay of the volume
	// backing of the same pool, and returns its path.
	CreateBackedVolume(pool, name, format string, capacity uint64, backing string) (string, error)
	// ResizeVolume grows a volume to capacity bytes.
	ResizeVolume(pool, name string, capacity uint64) error
	// CloneVolume copies a volume to newName in newPool as format, and returns the path of the copy.
	CloneVolume(pool, name, newPool, newName, format string) (string, error)
	// VolumeAt describes the storage pool volume that is the file or block device at path.
	// A path no active pool holds gives an error for which isNoStorage is true.
	VolumeAt(path string) (VolumeRef, error)
	IsAlive() (bool, error)
	Close() error
}

// Domain is the part of a libvirt domain the agent uses. Free releases it.
type Domain interface {
	UUID() (string, error)
	Name() (string, error)
	Info() (*lv.DomainInfo, error)
	// XML is the live description (ports allocated, devices hot-plugged); ConfigXML is the
	// persistent definition, which is what an edit changes and what the next start uses.
	XML() (string, error)
	ConfigXML() (string, error)
	Create() error
	Shutdown() error
	Destroy() error
	// UpdateDevice changes a device of the saved definition and, when live is set, of the
	// running VM too.
	UpdateDevice(xml string, live bool) error
	// AttachDevice and DetachDevice add or remove a device in the saved definition and, when
	// live is set, in the running VM too.
	AttachDevice(xml string, live bool) error
	DetachDevice(xml string, live bool) error
	// BlockResize grows the disk with the image at path, in the running VM, to size bytes.
	BlockResize(path string, size uint64) error
	// Undefine removes the definition with its NVRAM, snapshot metadata and managed save.
	Undefine() error
	Reboot() error
	Suspend() error
	Resume() error
	// InterfaceAddresses asks one source ("agent", "lease" or "arp") for the addresses of the VM's
	// interfaces. A source that cannot answer (no guest agent, no lease) is an error.
	InterfaceAddresses(source string) ([]GuestInterface, error)
	// OpenConsole opens the first pty console as a byte stream.
	OpenConsole() (io.ReadWriteCloser, error)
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

	// findTool locates a helper program on the host (exec.LookPath).
	findTool func(string) (string, error)

	// runToolAs runs a helper program, as another user when one is given, and returns its output.
	runToolAs func(as *syscall.Credential, path string, args ...string) ([]byte, error)

	// readFile reads host files such as /etc/os-release (os.ReadFile).
	readFile readFunc

	// statFile looks at a path of the host (os.Stat).
	statFile func(string) (os.FileInfo, error)

	// copyFile and removeFile copy and delete host files (the UEFI variable store of a clone).
	copyFile   func(src, dst string) error
	removeFile func(string) error

	// httpClient fetches downloads; nil is the default one that refuses private addresses.
	httpClient *http.Client

	// pools says where a directory or NFS pool may live (see package poolpolicy).
	pools *poolpolicy.Policy

	// sysRoot is where sysfs is mounted (/sys); tests point it at a directory they built.
	sysRoot string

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
	// The default root is a valid one; a host that wants others calls SetPoolPolicy.
	pools, _ := poolpolicy.New([]string{poolpolicy.DefaultRoot})
	return &Hypervisor{uri: uri, dial: dial, findTool: lookTool, runToolAs: runToolAs, readFile: os.ReadFile, statFile: os.Stat, copyFile: copyFileOS, removeFile: os.Remove, sysRoot: "/sys", pools: pools}
}

// SetPoolPolicy sets where directory and NFS pools may be made (the administrator's pool roots).
func (h *Hypervisor) SetPoolPolicy(p *poolpolicy.Policy) { h.pools = p }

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

// Registration describes the connection and the machine. The host UUID is derived
// from the machine id (see hostIdentity), so the system and session agents of one machine share it.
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
	uuid = hostIdentity(h.readFile, uuid)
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
			Uuid:          uuid,
			Hostname:      hostname,
			Os:            hostOS(h.readFile),
			CpuModel:      info.Model,
			CpuCount:      uint32(info.Cpus),
			MemoryBytes:   info.Memory << 10, // libvirt reports KiB
			Nics:          nics(),
			CpuGeneration: cpuGeneration(caps),
			CpuVendor:     cpuVendor(caps),
		},
		Capabilities: h.capabilities(c, caps),
	}
	if reg.ConnectionType == agentv1.Registration_CONNECTION_TYPE_SESSION {
		if u, err := user.Current(); err == nil {
			reg.User = u.Username
		}
	}
	return reg, nil
}

// SetToolFinder replaces how helper tools are looked up on the host (default
// exec.LookPath). For tests.
// SetToolRunner replaces how helper programs are run (default exec.Command). For tests.
func (h *Hypervisor) SetToolRunner(run func(path string, args ...string) ([]byte, error)) {
	h.runToolAs = func(_ *syscall.Credential, path string, args ...string) ([]byte, error) { return run(path, args...) }
}

// SetHTTPClient replaces the client downloads use (default: public addresses only). For tests.
func (h *Hypervisor) SetHTTPClient(c *http.Client) { h.httpClient = c }

// SetSysRoot replaces where sysfs is read from (default /sys). For tests.
func (h *Hypervisor) SetSysRoot(root string) { h.sysRoot = root }

// SetFileReader replaces how host files are read (default os.ReadFile). For tests.
func (h *Hypervisor) SetFileReader(read func(string) ([]byte, error)) { h.readFile = read }

// SetFileCopier replaces the file copy and delete the clone uses for the UEFI variable store.
func (h *Hypervisor) SetFileCopier(cp func(src, dst string) error, rm func(string) error) {
	h.copyFile, h.removeFile = cp, rm
}

// SetStat replaces how paths of the host are looked at (default os.Stat). For tests.
func (h *Hypervisor) SetStat(stat func(string) (os.FileInfo, error)) { h.statFile = stat }

func (h *Hypervisor) SetToolFinder(find func(string) (string, error)) { h.findTool = find }

// tools are the helper programs some features depend on; those found on the host
// are reported as capabilities.
var tools = []string{"qemu-img", "swtpm", "virtiofsd", "genisoimage", "xorriso", "virt-xml-validate"}

// capabilities collects what the hypervisor offers. Every part is best effort: a
// call that fails leaves its field empty, since a host that cannot say a version
// is still usable.
func (h *Hypervisor) capabilities(c Conn, caps string) *agentv1.HostCapabilities {
	out := &agentv1.HostCapabilities{}
	if v, err := c.GetLibVersion(); err == nil {
		out.LibvirtVersion = formatVersion(v)
	}
	if v, err := c.GetVersion(); err == nil {
		out.HypervisorVersion = formatVersion(v)
	}
	if t, err := c.GetType(); err == nil {
		out.HypervisorType = t
	}
	if n, err := c.GetMaxVcpus(""); err == nil && n > 0 {
		out.MaxVcpus = uint32(n)
	}
	out.HardwareVirtualization, out.GuestArchitectures = guests(caps)
	out.Domain, out.DomainError = guestCapabilities(c, caps)
	out.Guests, out.GuestMachines = allGuestCapabilities(c, caps)
	out.TunedProfile = tunedProfile(h.readFile)
	out.Vhostmd = h.vhostmd()
	out.ImageFormats = h.imageFormats()
	for _, tool := range tools {
		if _, err := h.findTool(tool); err == nil {
			out.AvailableTools = append(out.AvailableTools, tool)
		}
	}
	return out
}

// formatVersion turns libvirt's major*1000000 + minor*1000 + release into "M.m.r".
func formatVersion(v uint32) string {
	return fmt.Sprintf("%d.%d.%d", v/1000000, v/1000%1000, v%1000)
}

// guests reads the guest architectures from the capabilities XML and whether any
// of them can run with hardware acceleration (kvm, or hvf on macOS).
func guests(caps string) (hardware bool, archs []string) {
	var doc struct {
		Guests []struct {
			Arch struct {
				Name    string `xml:"name,attr"`
				Domains []struct {
					Type string `xml:"type,attr"`
				} `xml:"domain"`
			} `xml:"arch"`
		} `xml:"guest"`
	}
	if err := xml.Unmarshal([]byte(caps), &doc); err != nil {
		return false, nil
	}
	seen := map[string]bool{}
	for _, g := range doc.Guests {
		if n := g.Arch.Name; n != "" && !seen[n] {
			seen[n] = true
			archs = append(archs, n)
		}
		for _, d := range g.Arch.Domains {
			if d.Type == "kvm" || d.Type == "hvf" {
				hardware = true
			}
		}
	}
	sort.Strings(archs)
	return hardware, archs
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

// RebootVM asks a running VM to reboot.
func (h *Hypervisor) RebootVM(_ context.Context, uuid string) error {
	return h.withDomain(uuid, func(d Domain) error {
		if !running(d) {
			return hypervisor.ErrInvalidState
		}
		return d.Reboot()
	})
}

// PauseVM suspends a running VM; pausing a paused VM is not an error.
func (h *Hypervisor) PauseVM(_ context.Context, uuid string) error {
	return h.withDomain(uuid, func(d Domain) error {
		switch domainState(d) {
		case lv.DOMAIN_PAUSED:
			return nil
		case lv.DOMAIN_RUNNING, lv.DOMAIN_BLOCKED:
			return d.Suspend()
		}
		return hypervisor.ErrInvalidState
	})
}

// ResumeVM resumes a paused VM; resuming a running VM is not an error.
func (h *Hypervisor) ResumeVM(_ context.Context, uuid string) error {
	return h.withDomain(uuid, func(d Domain) error {
		switch domainState(d) {
		case lv.DOMAIN_RUNNING, lv.DOMAIN_BLOCKED:
			return nil
		case lv.DOMAIN_PAUSED:
			return d.Resume()
		}
		return hypervisor.ErrInvalidState
	})
}

// VNCEndpoint finds where the running VM's VNC server listens. Consoles are only
// offered on system connections.
func (h *Hypervisor) VNCEndpoint(_ context.Context, uuid string) (hypervisor.Endpoint, error) {
	if connectionType(h.uri) != agentv1.Registration_CONNECTION_TYPE_SYSTEM {
		return hypervisor.Endpoint{}, fmt.Errorf("%w: consoles need a system connection", hypervisor.ErrNoConsole)
	}
	var ep hypervisor.Endpoint
	err := h.withDomain(uuid, func(d Domain) error {
		if !running(d) {
			return hypervisor.ErrInvalidState
		}
		xmlDesc, err := d.XML()
		if err != nil {
			return err
		}
		ep, err = VNCEndpoint(xmlDesc)
		return err
	})
	return ep, err
}

// SerialConsole opens the running VM's serial console. libvirt allows one client
// per console; a second one fails with libvirt's own "in use" error.
func (h *Hypervisor) SerialConsole(_ context.Context, uuid string) (io.ReadWriteCloser, error) {
	var console io.ReadWriteCloser
	err := h.withDomain(uuid, func(d Domain) error {
		if !running(d) {
			return hypervisor.ErrInvalidState
		}
		xmlDesc, err := d.XML()
		if err != nil {
			return err
		}
		if !HasSerialConsole(xmlDesc) {
			return fmt.Errorf("%w: the VM has no serial console (add a console of type pty)", hypervisor.ErrNoConsole)
		}
		console, err = d.OpenConsole()
		return err
	})
	return console, err
}

func (h *Hypervisor) withDomain(uuid string, fn func(Domain) error) error {
	d, err := h.lookup(uuid)
	if err != nil {
		return err
	}
	defer func() { _ = d.Free() }()
	return fn(d)
}

func domainState(d Domain) lv.DomainState {
	info, err := d.Info()
	if err != nil {
		return lv.DOMAIN_NOSTATE
	}
	return info.State
}

func running(d Domain) bool {
	s := domainState(d)
	return s == lv.DOMAIN_RUNNING || s == lv.DOMAIN_BLOCKED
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
	// The definition as it is now (ports allocated, devices hot-plugged). For a domain that is
	// running or paused the saved definition, which is what an operator edits and what the next
	// start uses, goes in InactiveXml; for one that is off the two are the same.
	xmlDesc, err := d.XML()
	if err != nil {
		return nil, err
	}
	vm := &agentv1.Vm{
		Uuid:        uuid,
		Name:        name,
		State:       state(info.State),
		Vcpus:       uint32(info.NrVirtCpu),
		MemoryBytes: info.MaxMem << 10, // libvirt reports KiB
		Xml:         xmlDesc,
		ObservedAt:  timestamppb.New(now),
	}
	if activeState(info.State) {
		if saved, err := d.ConfigXML(); err == nil && saved != xmlDesc {
			vm.InactiveXml = saved
		}
	}
	fillDetails(vm, d, info)
	return vm, nil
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
