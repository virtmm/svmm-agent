package libvirt_test

import (
	"context"
	"errors"
	"testing"

	"github.com/virtmm/svmm-agent/internal/hypervisor"
	"github.com/virtmm/svmm-agent/internal/libvirt"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
	lv "libvirt.org/go/libvirt"
)

type fakeDomain struct {
	uuid, name string
	state      lv.DomainState
	created    *int
	shutdown   *int
	destroyed  *int
}

func (d fakeDomain) UUID() (string, error) { return d.uuid, nil }
func (d fakeDomain) Name() (string, error) { return d.name, nil }
func (d fakeDomain) Info() (*lv.DomainInfo, error) {
	return &lv.DomainInfo{State: d.state, NrVirtCpu: 2, MaxMem: 1024}, nil
}
func (d fakeDomain) XML() (string, error) { return "<domain/>", nil }
func (d fakeDomain) Create() error        { *d.created++; return nil }
func (d fakeDomain) Shutdown() error      { *d.shutdown++; return nil }
func (d fakeDomain) Destroy() error       { *d.destroyed++; return nil }
func (d fakeDomain) Free() error          { return nil }

type fakeConn struct {
	dom                      fakeDomain
	created, shutdown, destr int
}

const caps = `<capabilities><host><uuid>host-1</uuid></host></capabilities>`

func (c *fakeConn) GetHostname() (string, error) { return "kvm1", nil }
func (c *fakeConn) GetNodeInfo() (*lv.NodeInfo, error) {
	return &lv.NodeInfo{Model: "M1", Cpus: 8, Memory: 1024}, nil
}
func (c *fakeConn) GetCapabilities() (string, error) { return caps, nil }
func (c *fakeConn) IsAlive() (bool, error)           { return true, nil }
func (c *fakeConn) Close() error                     { return nil }
func (c *fakeConn) ListDomains() ([]libvirt.Domain, error) {
	return []libvirt.Domain{c.domain()}, nil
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
	return d
}

func newHV(state lv.DomainState) (*libvirt.Hypervisor, *fakeConn) {
	c := &fakeConn{dom: fakeDomain{uuid: "vm-1", name: "linux-vm", state: state}}
	return libvirt.New("qemu:///session", func(string) (libvirt.Conn, error) { return c, nil }), c
}

func TestRegistrationReportsHostFromLibvirt(t *testing.T) {
	hv, _ := newHV(lv.DOMAIN_RUNNING)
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
