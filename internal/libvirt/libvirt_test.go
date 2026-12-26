package libvirt_test

import (
	"context"
	"errors"
	"io"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/virtmm/svmm-agent/internal/domainxml"
	"github.com/virtmm/svmm-agent/internal/hypervisor"
	"github.com/virtmm/svmm-agent/internal/libvirt"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
	lv "libvirt.org/go/libvirt"
)

type fakeDomain struct {
	uuid, name string
	xml        string
	configXML  string
	undefined  *int
	conn       *fakeConn
	state      lv.DomainState
	// guestAddrs is what each address source (agent, lease, arp) answers; a source without an
	// entry fails, like a VM with no guest agent.
	guestAddrs map[string][]libvirt.GuestInterface
	created    *int
	shutdown   *int
	destroyed  *int

	rebooted, suspended, resumed *int
	createErr                    error
}

func (d fakeDomain) UUID() (string, error) { return d.uuid, nil }
func (d fakeDomain) Name() (string, error) { return d.name, nil }
func (d fakeDomain) Info() (*lv.DomainInfo, error) {
	return &lv.DomainInfo{State: d.state, NrVirtCpu: 2, MaxMem: 1024}, nil
}
func (d fakeDomain) XML() (string, error) {
	if d.xml != "" {
		return d.xml, nil
	}
	return "<domain/>", nil
}
func (d fakeDomain) ConfigXML() (string, error) {
	if d.configXML != "" {
		return d.configXML, nil
	}
	return d.XML()
}
func (d fakeDomain) Rename(name string) error {
	if d.conn == nil {
		return nil
	}
	d.conn.renamedTo = name
	return d.conn.renameErr
}
func (d fakeDomain) OpenConsole() (io.ReadWriteCloser, error) {
	c, _ := net.Pipe()
	return c, nil
}
func (d fakeDomain) UpdateDevice(xml string, live bool) error {
	if d.conn != nil {
		d.conn.updates = append(d.conn.updates, xml)
		d.conn.updateLive = append(d.conn.updateLive, live)
	}
	return nil
}
func (d fakeDomain) AttachDevice(xml string, live bool) error {
	if d.conn != nil {
		d.conn.attached = append(d.conn.attached, xml)
		d.conn.devLive = append(d.conn.devLive, live)
	}
	return nil
}
func (d fakeDomain) DetachDevice(xml string, live bool) error {
	if d.conn != nil {
		d.conn.detached = append(d.conn.detached, xml)
		d.conn.devLive = append(d.conn.devLive, live)
	}
	return nil
}
func (d fakeDomain) Undefine() error {
	if d.undefined != nil {
		*d.undefined++
	}
	return nil
}
func (d fakeDomain) Create() error   { *d.created++; return d.createErr }
func (d fakeDomain) Shutdown() error { *d.shutdown++; return nil }
func (d fakeDomain) Destroy() error  { *d.destroyed++; return nil }
func (d fakeDomain) Reboot() error   { *d.rebooted++; return nil }
func (d fakeDomain) Suspend() error  { *d.suspended++; return nil }
func (d fakeDomain) Resume() error   { *d.resumed++; return nil }
func (d fakeDomain) Free() error     { return nil }

func (d fakeDomain) InterfaceAddresses(source string) ([]libvirt.GuestInterface, error) {
	if a, ok := d.guestAddrs[source]; ok {
		return a, nil
	}
	return nil, errors.New("source " + source + " unavailable")
}

type fakeConn struct {
	// renamedTo is the name a domain was renamed to; renameErr makes the rename fail.
	renamedTo string
	renameErr error
	// lateVols appear in a pool's listing once the pool is refreshed (files made behind its back).
	lateVols                 map[string][]libvirt.VolumeInfo
	dom                      fakeDomain
	nodeDevs                 []string
	created, shutdown, destr int
	rebooted, suspended      int
	resumed                  int

	defined, volumes, deleted []string
	defineErr, volumeErr      error
	createErr                 error

	nets map[string]*fakeNet

	undefined      int
	poolVols       map[string][]libvirt.VolumeInfo
	volumeErr2     error
	pools          map[string]*fakePool
	attached       []string
	detached       []string
	devLive        []bool
	updates        []string
	updateLive     []bool
	others         []fakeDomain
	removedByPath  []string
	removeByPathOf map[string]error
	// resized, cloned, grown and backed record the volume and block-resize calls.
	resized, cloned, grown, backed []string
	resizeErr                      error
	// poolInfos is what ListStoragePools answers.
	poolInfos []libvirt.PoolInfo
	// anyPool is set once VolumeAt has answered with a volume of the pool "any".
	anyPool bool
}

const caps = `<capabilities><host><uuid>host-1</uuid></host>
<guest><os_type>hvm</os_type><arch name="x86_64"><domain type="qemu"/><domain type="kvm"/></arch></guest>
<guest><os_type>hvm</os_type><arch name="aarch64"><domain type="qemu"/></arch></guest></capabilities>`

func (c *fakeConn) GetHostname() (string, error) { return "kvm1", nil }
func (c *fakeConn) GetNodeInfo() (*lv.NodeInfo, error) {
	return &lv.NodeInfo{Model: "M1", Cpus: 8, Memory: 1024}, nil
}
func (c *fakeConn) GetCapabilities() (string, error) { return caps, nil }
func (c *fakeConn) DomainCapabilities(string, string) (string, error) {
	return "", errors.New("no domain capabilities")
}
func (c *fakeConn) DomainStats() ([]libvirt.DomainStat, error)   { return nil, nil }
func (c *fakeConn) ListNodeDevices() ([]string, error)           { return c.nodeDevs, nil }
func (c *fakeConn) ListNetworks() ([]libvirt.NetworkInfo, error) { return nil, nil }

// VolumeAt answers for any path: a volume with no backing file, of the pool that lists it or else of
// an LVM pool the host then has too. The pool-only contract wraps fakeConn to know exactly which
// paths are volumes.
func (c *fakeConn) VolumeAt(path string) (libvirt.VolumeRef, error) {
	for pool, vols := range c.poolVols {
		for _, v := range vols {
			if v.Path == path {
				return libvirt.VolumeRef{Pool: pool, Path: path}, nil
			}
		}
	}
	c.anyPool = true
	return libvirt.VolumeRef{Pool: "any", Path: path}, nil
}

func (c *fakeConn) ListStoragePools() ([]libvirt.PoolInfo, error) {
	if c.anyPool {
		return append(slices.Clone(c.poolInfos), libvirt.PoolInfo{Name: "any", XML: `<pool type="logical"><name>any</name></pool>`}), nil
	}
	return c.poolInfos, nil
}
func (c *fakeConn) GetLibVersion() (uint32, error)  { return 10010002, nil }
func (c *fakeConn) GetVersion() (uint32, error)     { return 9001000, nil }
func (c *fakeConn) GetType() (string, error)        { return "QEMU", nil }
func (c *fakeConn) GetMaxVcpus(string) (int, error) { return 512, nil }
func (c *fakeConn) IsAlive() (bool, error)          { return true, nil }
func (c *fakeConn) Close() error                    { return nil }
func (c *fakeConn) ListDomains() ([]libvirt.Domain, error) {
	doms := []libvirt.Domain{c.domain()}
	for _, o := range c.others {
		doms = append(doms, o)
	}
	return doms, nil
}
func (c *fakeConn) LookupDomain(uuid string) (libvirt.Domain, error) {
	if uuid != c.dom.uuid {
		return nil, lv.Error{Code: lv.ERR_NO_DOMAIN}
	}
	return c.domain(), nil
}
func (c *fakeConn) domain() fakeDomain {
	d := c.dom
	d.created, d.shutdown, d.destroyed = &c.created, &c.shutdown, &c.destr
	d.rebooted, d.suspended, d.resumed = &c.rebooted, &c.suspended, &c.resumed
	d.undefined = &c.undefined
	d.conn = c
	return d
}

func newHV(state lv.DomainState) (*libvirt.Hypervisor, *fakeConn) {
	c := &fakeConn{dom: fakeDomain{uuid: "vm-1", name: "linux-vm", state: state}}
	hv, _ := newHVWith(c)
	return hv, c
}

// newHVWith is a Hypervisor over any Conn.
func newHVWith(c libvirt.Conn) (*libvirt.Hypervisor, libvirt.Conn) {
	hv := libvirt.New("qemu:///session", func(string) (libvirt.Conn, error) { return c, nil })
	return plainImages(hv), c
}

// plainImages gives the host qemu-img and swtpm only, and makes qemu-img info find a plain
// image of the format its name says at every path, so the pool path check passes for the fake's volumes. Other helper
// programs fail.
func plainImages(hv *libvirt.Hypervisor) *libvirt.Hypervisor {
	hv.SetToolFinder(func(name string) (string, error) {
		if name == "qemu-img" || name == "swtpm" {
			return "/usr/bin/" + name, nil
		}
		return "", errors.New("not found")
	})
	hv.SetToolRunner(func(_ string, args ...string) ([]byte, error) {
		if len(args) > 0 && args[0] == "info" {
			return []byte(`{"format":"` + domainxml.PathFormat(args[len(args)-1]) + `"}`), nil
		}
		return nil, errors.New("no helper programs in tests")
	})
	return hv
}

func TestRegistrationReportsHostFromLibvirt(t *testing.T) {
	hv, _ := newHV(lv.DOMAIN_RUNNING)
	hv.SetFileReader(files(nil)) // no machine id: libvirt's UUID is used
	reg, err := hv.Registration(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	h := reg.GetHost()
	if h.GetUuid() != "host-1" || h.GetHostname() != "kvm1" || h.GetCpuCount() != 8 || h.GetMemoryBytes() != 1<<20 {
		t.Fatalf("host = %v", h)
	}
	if reg.GetConnectionType() != agentv1.Registration_CONNECTION_TYPE_SESSION {
		t.Fatalf("type = %v", reg.GetConnectionType())
	}
}

func TestConnectionFailureIsAnError(t *testing.T) {
	hv := libvirt.New("qemu:///system", func(string) (libvirt.Conn, error) { return nil, errors.New("no socket") })
	_, err := hv.Registration(context.Background())
	if err == nil || errors.Is(err, hypervisor.ErrUnsupported) {
		t.Fatalf("err = %v", err)
	}
}

func TestListAndGetVM(t *testing.T) {
	hv, _ := newHV(lv.DOMAIN_SHUTOFF)
	vms, err := hv.ListVMs(context.Background())
	if err != nil || len(vms) != 1 {
		t.Fatalf("vms = %v, %v", vms, err)
	}
	if vm := vms[0]; vm.GetState() != agentv1.Vm_STATE_SHUTOFF || vm.GetVcpus() != 2 || vm.GetMemoryBytes() != 1<<20 || vm.GetXml() != "<domain/>" {
		t.Fatalf("vm = %v", vm)
	}
	if _, err := hv.GetVM(context.Background(), "nope"); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
}

func TestStartAndStopAreIdempotent(t *testing.T) {
	ctx := context.Background()

	hv, c := newHV(lv.DOMAIN_RUNNING)
	_ = hv.StartVM(ctx, "vm-1")
	if c.created != 0 {
		t.Fatal("started a running VM")
	}
	_ = hv.StopVM(ctx, "vm-1", false)
	_ = hv.StopVM(ctx, "vm-1", true)
	if c.shutdown != 1 || c.destr != 1 {
		t.Fatalf("shutdown=%d destroy=%d", c.shutdown, c.destr)
	}

	hv, c = newHV(lv.DOMAIN_SHUTOFF)
	_ = hv.StopVM(ctx, "vm-1", true)
	if c.destr != 0 {
		t.Fatal("stopped a stopped VM")
	}
	_ = hv.StartVM(ctx, "vm-1")
	if c.created != 1 {
		t.Fatal("did not start")
	}
}

func TestRegistrationReportsCapabilities(t *testing.T) {
	hv, _ := newHV(lv.DOMAIN_RUNNING)
	reg, err := hv.Registration(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	c := reg.GetCapabilities()
	if c.GetLibvirtVersion() != "10.10.2" || c.GetHypervisorVersion() != "9.1.0" ||
		c.GetHypervisorType() != "QEMU" || c.GetMaxVcpus() != 512 || !c.GetHardwareVirtualization() {
		t.Fatalf("capabilities = %v", c)
	}
	if got := strings.Join(c.GetGuestArchitectures(), ","); got != "aarch64,x86_64" {
		t.Fatalf("architectures = %s", got)
	}
	if got := strings.Join(c.GetAvailableTools(), ","); got != "qemu-img,swtpm" {
		t.Fatalf("tools = %s", got)
	}
}

func TestTCGOnlyHostHasNoHardwareVirtualization(t *testing.T) {
	tcg := &fakeConn{dom: fakeDomain{uuid: "vm-1"}}
	hv := libvirt.New("qemu:///system", func(string) (libvirt.Conn, error) { return tcgConn{tcg}, nil })
	reg, err := hv.Registration(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if reg.GetCapabilities().GetHardwareVirtualization() {
		t.Fatal("hardware virtualization reported for a qemu-only host")
	}
}

type tcgConn struct{ *fakeConn }

func (tcgConn) GetCapabilities() (string, error) {
	return `<capabilities><host><uuid>h</uuid></host><guest><arch name="x86_64"><domain type="qemu"/></arch></guest></capabilities>`, nil
}

func TestRebootPauseResume(t *testing.T) {
	ctx := context.Background()

	hv, c := newHV(lv.DOMAIN_RUNNING)
	if err := hv.RebootVM(ctx, "vm-1"); err != nil || c.rebooted != 1 {
		t.Fatalf("reboot err=%v rebooted=%d", err, c.rebooted)
	}
	if err := hv.PauseVM(ctx, "vm-1"); err != nil || c.suspended != 1 {
		t.Fatalf("pause err=%v suspended=%d", err, c.suspended)
	}
	if err := hv.ResumeVM(ctx, "vm-1"); err != nil || c.resumed != 0 {
		t.Fatalf("resuming a running VM must do nothing: err=%v resumed=%d", err, c.resumed)
	}

	hv, c = newHV(lv.DOMAIN_PAUSED)
	if err := hv.PauseVM(ctx, "vm-1"); err != nil || c.suspended != 0 {
		t.Fatalf("pausing a paused VM must do nothing: err=%v suspended=%d", err, c.suspended)
	}
	if err := hv.ResumeVM(ctx, "vm-1"); err != nil || c.resumed != 1 {
		t.Fatalf("resume err=%v resumed=%d", err, c.resumed)
	}
	if err := hv.RebootVM(ctx, "vm-1"); !errors.Is(err, hypervisor.ErrInvalidState) {
		t.Fatalf("reboot of a paused VM: %v", err)
	}

	hv, _ = newHV(lv.DOMAIN_SHUTOFF)
	for name, fn := range map[string]func(context.Context, string) error{
		"reboot": hv.RebootVM, "pause": hv.PauseVM, "resume": hv.ResumeVM,
	} {
		if err := fn(ctx, "vm-1"); !errors.Is(err, hypervisor.ErrInvalidState) {
			t.Errorf("%s of a shut off VM: %v", name, err)
		}
		if err := fn(ctx, "missing"); !errors.Is(err, hypervisor.ErrNotFound) {
			t.Errorf("%s of a missing VM: %v", name, err)
		}
	}
}

// newSystemHV is like newHV but connected through qemu:///system.
func newSystemHV(state lv.DomainState) *libvirt.Hypervisor {
	c := &fakeConn{dom: fakeDomain{uuid: "vm-1", name: "linux-vm", state: state}}
	return libvirt.New("qemu:///system", func(string) (libvirt.Conn, error) { return c, nil })
}

// A running VM is reported with its live XML, and its saved definition (what an edit changes and
// the next start uses) in inactive_xml; for a VM that is off the two are one.
func TestVMIsReportedWithLiveAndSavedXML(t *testing.T) {
	c := &fakeConn{dom: fakeDomain{
		uuid: "vm-1", name: "linux-vm", state: lv.DOMAIN_RUNNING,
		xml: "<domain>live</domain>", configXML: "<domain>config</domain>",
	}}
	hv := libvirt.New("qemu:///system", func(string) (libvirt.Conn, error) { return c, nil })
	vm, err := hv.GetVM(context.Background(), "vm-1")
	if err != nil {
		t.Fatal(err)
	}
	if vm.GetXml() != "<domain>live</domain>" || vm.GetInactiveXml() != "<domain>config</domain>" {
		t.Fatalf("xml = %q, inactive = %q", vm.GetXml(), vm.GetInactiveXml())
	}

	// Off: libvirt describes the saved definition either way, so there is nothing pending.
	c.dom.state = lv.DOMAIN_SHUTOFF
	c.dom.xml = "<domain>config</domain>"
	if vm, err = hv.GetVM(context.Background(), "vm-1"); err != nil || vm.GetInactiveXml() != "" || vm.GetXml() != "<domain>config</domain>" {
		t.Fatalf("off: %v %v", vm, err)
	}

	// Running with the same XML on both sides: nothing pending.
	c.dom.state = lv.DOMAIN_RUNNING
	if vm, err = hv.GetVM(context.Background(), "vm-1"); err != nil || vm.GetInactiveXml() != "" {
		t.Fatalf("same: %v %v", vm, err)
	}
}

// eventedConn is a connection with events that the test fires by hand.
type eventedConn struct {
	*fakeConn
	notify  func()
	closed  chan struct{}
	cancels int
}

func (e *eventedConn) WatchEvents(notify func()) (<-chan struct{}, func(), error) {
	e.notify = notify
	e.closed = make(chan struct{})
	return e.closed, func() { e.cancels++ }, nil
}

func TestChangesFollowLibvirtEvents(t *testing.T) {
	ec := &eventedConn{fakeConn: &fakeConn{dom: fakeDomain{uuid: "vm-1"}}}
	hv := libvirt.New("qemu:///system", func(string) (libvirt.Conn, error) { return ec, nil })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ch, err := hv.Changes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	wait := func() {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(2 * time.Second):
			t.Fatal("no wake-up")
		}
	}
	wait() // registering looks again, in case something changed while nobody listened
	ec.notify()
	ec.notify() // coalesced
	wait()
	select {
	case <-ch:
		t.Fatal("events were not coalesced")
	case <-time.After(50 * time.Millisecond):
	}
}

func TestChangesWithoutEventsAreUnsupported(t *testing.T) {
	hv, _ := newHV(lv.DOMAIN_RUNNING)
	if _, err := hv.Changes(context.Background()); !errors.Is(err, hypervisor.ErrUnsupported) {
		t.Fatalf("err = %v", err)
	}
}
