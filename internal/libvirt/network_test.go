package libvirt_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/virtmm/svmm-agent/internal/domainxml"
	"github.com/virtmm/svmm-agent/internal/hypervisor"
	"github.com/virtmm/svmm-agent/internal/libvirt"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
	lv "libvirt.org/go/libvirt"
)

type fakeNet struct {
	xml                    string
	active, autostart      bool
	started, stopped, gone int
	startErr               error
}

type netHandle struct {
	conn *fakeConn
	name string
	n    *fakeNet
}

func (h netHandle) Active() (bool, error) { return h.n.active, nil }
func (h netHandle) Start() error {
	if h.n.startErr != nil {
		return h.n.startErr
	}
	h.n.active = true
	h.n.started++
	return nil
}
func (h netHandle) Stop() error { h.n.active = false; h.n.stopped++; return nil }
func (h netHandle) Delete() error {
	delete(h.conn.nets, h.name)
	h.n.gone++
	return nil
}
func (h netHandle) SetAutostart(on bool) error { h.n.autostart = on; return nil }
func (h netHandle) Free() error                { return nil }

func (c *fakeConn) DefineNetwork(xml string) (libvirt.Network, error) {
	if c.nets == nil {
		c.nets = map[string]*fakeNet{}
	}
	start := strings.Index(xml, "<name>") + len("<name>")
	name := xml[start : start+strings.Index(xml[start:], "</name>")]
	n := &fakeNet{xml: xml}
	c.nets[name] = n
	return netHandle{c, name, n}, nil
}

func (c *fakeConn) LookupNetwork(name string) (libvirt.Network, error) {
	n, ok := c.nets[name]
	if !ok {
		return nil, lv.Error{Code: lv.ERR_NO_NETWORK}
	}
	return netHandle{c, name, n}, nil
}

func hvNet() (*libvirt.Hypervisor, *fakeConn) {
	conn := &fakeConn{}
	return libvirt.New("qemu:///system", func(string) (libvirt.Conn, error) { return conn, nil }), conn
}

var natCmd = &agentv1.CreateNetworkCommand{
	Name: "lab", Mode: agentv1.CreateNetworkCommand_MODE_NAT, Address: "192.168.150.1/24", Dhcp: true,
}

func TestCreateNetwork(t *testing.T) {
	hv, conn := hvNet()
	cmd := &agentv1.CreateNetworkCommand{
		Name: natCmd.Name, Mode: natCmd.Mode, Address: natCmd.Address, Dhcp: true, Autostart: true, Start: true,
	}
	if err := hv.CreateNetwork(context.Background(), cmd); err != nil {
		t.Fatal(err)
	}
	n := conn.nets["lab"]
	if n == nil || !n.active || !n.autostart || !strings.Contains(n.xml, "192.168.150.1") {
		t.Fatalf("network = %+v", n)
	}
}

func TestCreateNetworkWithoutStart(t *testing.T) {
	hv, conn := hvNet()
	if err := hv.CreateNetwork(context.Background(), natCmd); err != nil {
		t.Fatal(err)
	}
	if n := conn.nets["lab"]; n == nil || n.active || n.autostart {
		t.Fatalf("network = %+v", n)
	}
}

func TestCreateNetworkRefusals(t *testing.T) {
	hv, conn := hvNet()
	ctx := context.Background()

	bad := &agentv1.CreateNetworkCommand{Name: "x", Mode: agentv1.CreateNetworkCommand_MODE_NAT, Address: "nope"}
	if err := hv.CreateNetwork(ctx, bad); !errors.Is(err, domainxml.ErrInvalidSpec) {
		t.Fatalf("bad address: %v", err)
	}
	if len(conn.nets) != 0 {
		t.Fatal("an invalid network was defined")
	}

	if err := hv.CreateNetwork(ctx, natCmd); err != nil {
		t.Fatal(err)
	}
	if err := hv.CreateNetwork(ctx, natCmd); !errors.Is(err, domainxml.ErrInvalidSpec) {
		t.Fatalf("duplicate: %v", err)
	}
}

// A network that cannot start stays defined, so the operator can see and fix it.
func TestCreateNetworkStartFailureKeepsIt(t *testing.T) {
	conn := &fakeConn{}
	hv := libvirt.New("qemu:///system", func(string) (libvirt.Conn, error) { return &failStart{conn}, nil })
	cmd := &agentv1.CreateNetworkCommand{Name: "lab", Mode: natCmd.Mode, Address: natCmd.Address, Start: true}
	if err := hv.CreateNetwork(context.Background(), cmd); err == nil {
		t.Fatal("expected the start to fail")
	}
	if conn.nets["lab"] == nil {
		t.Fatal("the defined network was dropped")
	}
}

type failStart struct{ *fakeConn }

func (c *failStart) DefineNetwork(xml string) (libvirt.Network, error) {
	h, err := c.fakeConn.DefineNetwork(xml)
	if err == nil {
		h.(netHandle).n.startErr = errors.New("address in use")
	}
	return h, err
}

func TestNetworkAction(t *testing.T) {
	ctx := context.Background()
	hv, conn := hvNet()
	if err := hv.CreateNetwork(ctx, natCmd); err != nil {
		t.Fatal(err)
	}
	n := conn.nets["lab"]
	act := func(a agentv1.NetworkActionCommand_Action) error { return hv.NetworkAction(ctx, "lab", a) }

	if err := act(agentv1.NetworkActionCommand_ACTION_START); err != nil || !n.active {
		t.Fatalf("start: %v %+v", err, n)
	}
	// Idempotent.
	if err := act(agentv1.NetworkActionCommand_ACTION_START); err != nil || n.started != 1 {
		t.Fatalf("second start: %v started=%d", err, n.started)
	}
	if err := act(agentv1.NetworkActionCommand_ACTION_AUTOSTART_ON); err != nil || !n.autostart {
		t.Fatalf("autostart on: %v", err)
	}
	if err := act(agentv1.NetworkActionCommand_ACTION_AUTOSTART_OFF); err != nil || n.autostart {
		t.Fatalf("autostart off: %v", err)
	}
	// An active network is not deleted.
	if err := act(agentv1.NetworkActionCommand_ACTION_DELETE); !errors.Is(err, hypervisor.ErrInvalidState) {
		t.Fatalf("delete active: %v", err)
	}
	if err := act(agentv1.NetworkActionCommand_ACTION_STOP); err != nil || n.active {
		t.Fatalf("stop: %v", err)
	}
	if err := act(agentv1.NetworkActionCommand_ACTION_STOP); err != nil || n.stopped != 1 {
		t.Fatalf("second stop: %v stopped=%d", err, n.stopped)
	}
	if err := act(agentv1.NetworkActionCommand_ACTION_DELETE); err != nil || conn.nets["lab"] != nil {
		t.Fatalf("delete: %v", err)
	}
	if err := act(agentv1.NetworkActionCommand_ACTION_START); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Fatalf("unknown network: %v", err)
	}
}

func TestNetworkActionUnknownAction(t *testing.T) {
	hv, _ := hvNet()
	if err := hv.CreateNetwork(context.Background(), natCmd); err != nil {
		t.Fatal(err)
	}
	err := hv.NetworkAction(context.Background(), "lab", agentv1.NetworkActionCommand_ACTION_UNSPECIFIED)
	if !errors.Is(err, hypervisor.ErrUnsupported) {
		t.Fatalf("err = %v", err)
	}
}
