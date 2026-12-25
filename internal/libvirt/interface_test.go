package libvirt_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	lv "libvirt.org/go/libvirt"

	"github.com/virtmm/svmm-agent/internal/domainxml"
	"github.com/virtmm/svmm-agent/internal/hypervisor"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

const nicsXML = `<domain><devices>
<interface type="network"><mac address="52:54:00:00:00:01"/><source network="default"/><model type="virtio"/></interface>
<interface type="bridge"><mac address="52:54:00:00:00:02"/><source bridge="br0"/><model type="e1000"/></interface>
</devices></domain>`

func nicCmd(op agentv1.ChangeInterfaceCommand_Op, mac string) *agentv1.ChangeInterfaceCommand {
	return &agentv1.ChangeInterfaceCommand{VmUuid: "vm-1", Op: op, Mac: mac}
}

func TestAddInterfaceAppliesLiveWhenRunning(t *testing.T) {
	for state, live := range map[lv.DomainState]bool{lv.DOMAIN_RUNNING: true, lv.DOMAIN_SHUTOFF: false} {
		hv, c := newHV(state)
		c.dom.configXML = nicsXML
		cmd := nicCmd(agentv1.ChangeInterfaceCommand_OP_ADD, "")
		cmd.Type, cmd.Source = "network", "lab"
		if err := hv.ChangeInterface(context.Background(), cmd); err != nil {
			t.Fatal(err)
		}
		if len(c.attached) != 1 || c.devLive[0] != live || !strings.Contains(c.attached[0], `network="lab"`) ||
			!strings.Contains(c.attached[0], "52:54:00:") || !strings.Contains(c.attached[0], "virtio") {
			t.Fatalf("state %v: attached %v live %v", state, c.attached, c.devLive)
		}
	}
}

func TestAddInterfaceRefusals(t *testing.T) {
	hv, c := newHV(lv.DOMAIN_SHUTOFF)
	c.dom.configXML = nicsXML
	add := func(mac, typ, src string) error {
		cmd := nicCmd(agentv1.ChangeInterfaceCommand_OP_ADD, mac)
		cmd.Type, cmd.Source = typ, src
		return hv.ChangeInterface(context.Background(), cmd)
	}
	for name, err := range map[string]error{
		"duplicate mac":  add("52:54:00:00:00:01", "network", "lab"),
		"upper-case dup": add("52:54:00:00:00:02", "network", "lab"),
		"bad mac":        add("nope", "network", "lab"),
		"multicast":      add("53:54:00:00:00:09", "network", "lab"),
		"no source":      add("", "network", ""),
		"bad bridge":     add("", "bridge", "a b"),
		"user source":    add("", "user", "x"),
		"bad type":       add("", "tap", "x"),
	} {
		if !errors.Is(err, domainxml.ErrInvalidSpec) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if len(c.attached) != 0 {
		t.Fatalf("attached despite refusals: %v", c.attached)
	}
	if err := add("", "user", ""); err != nil || len(c.attached) != 1 {
		t.Fatalf("user NIC: %v %v", err, c.attached)
	}
}

func TestRemoveAndUnplugInterface(t *testing.T) {
	hv, c := newHV(lv.DOMAIN_RUNNING)
	c.dom.xml, c.dom.configXML = nicsXML, nicsXML
	ctx := context.Background()
	if err := hv.ChangeInterface(ctx, nicCmd(agentv1.ChangeInterfaceCommand_OP_REMOVE, "52:54:00:00:00:02")); err != nil {
		t.Fatal(err)
	}
	if len(c.detached) != 2 || !strings.Contains(c.detached[0], "br0") || !c.devLive[0] || c.devLive[1] {
		t.Fatalf("detached %v", c.detached)
	}
	down := nicCmd(agentv1.ChangeInterfaceCommand_OP_SET_LINK, "52:54:00:00:00:01")
	if err := hv.ChangeInterface(ctx, down); err != nil {
		t.Fatal(err)
	}
	if len(c.updates) != 1 || !strings.Contains(c.updates[0], `state="down"`) || !c.updateLive[0] {
		t.Fatalf("unplug %v", c.updates)
	}
	up := nicCmd(agentv1.ChangeInterfaceCommand_OP_SET_LINK, "52:54:00:00:00:01")
	up.LinkUp = true
	_ = hv.ChangeInterface(ctx, up)
	if strings.Contains(c.updates[1], "<link") {
		t.Fatalf("plug kept the link down: %v", c.updates[1])
	}
	err := hv.ChangeInterface(ctx, nicCmd(agentv1.ChangeInterfaceCommand_OP_REMOVE, "52:54:00:99:99:99"))
	if !errors.Is(err, hypervisor.ErrNotFound) {
		t.Fatalf("unknown NIC = %v", err)
	}
}

func TestEditInterface(t *testing.T) {
	hv, c := newHV(lv.DOMAIN_RUNNING)
	c.dom.configXML = nicsXML
	ctx := context.Background()
	edit := nicCmd(agentv1.ChangeInterfaceCommand_OP_EDIT, "52:54:00:00:00:01")
	edit.Type, edit.Source, edit.Model = "bridge", "br1", "e1000"
	if err := hv.ChangeInterface(ctx, edit); err != nil {
		t.Fatal(err)
	}
	// Config only: the running VM is not touched.
	if len(c.updates) != 1 || c.updateLive[0] || !strings.Contains(c.updates[0], `bridge="br1"`) || !strings.Contains(c.updates[0], "e1000") {
		t.Fatalf("edit = %v live %v", c.updates, c.updateLive)
	}

	edit.NewMac = "52:54:00:aa:bb:cc"
	if err := hv.ChangeInterface(ctx, edit); !errors.Is(err, hypervisor.ErrInvalidState) {
		t.Fatalf("mac change while running = %v", err)
	}
}

func TestEditInterfaceMACWhileShutOff(t *testing.T) {
	hv, c := newHV(lv.DOMAIN_SHUTOFF)
	c.dom.configXML = nicsXML
	ctx := context.Background()
	edit := nicCmd(agentv1.ChangeInterfaceCommand_OP_EDIT, "52:54:00:00:00:01")
	edit.NewMac = "52:54:00:AA:BB:CC"
	if err := hv.ChangeInterface(ctx, edit); err != nil {
		t.Fatal(err)
	}
	if len(c.detached) != 1 || len(c.attached) != 1 || !strings.Contains(c.attached[0], "52:54:00:aa:bb:cc") {
		t.Fatalf("detached %v attached %v", c.detached, c.attached)
	}
	edit.NewMac = "52:54:00:00:00:02"
	if err := hv.ChangeInterface(ctx, edit); !errors.Is(err, domainxml.ErrInvalidSpec) {
		t.Fatalf("clashing mac = %v", err)
	}
	edit.NewMac = "bad"
	if err := hv.ChangeInterface(ctx, edit); !errors.Is(err, domainxml.ErrInvalidSpec) {
		t.Fatalf("bad mac = %v", err)
	}
	if err := hv.ChangeInterface(ctx, nicCmd(agentv1.ChangeInterfaceCommand_OP_UNSPECIFIED, "52:54:00:00:00:01")); !errors.Is(err, hypervisor.ErrUnsupported) {
		t.Fatalf("no op = %v", err)
	}
	missing := &agentv1.ChangeInterfaceCommand{VmUuid: "other", Op: agentv1.ChangeInterfaceCommand_OP_REMOVE, Mac: "52:54:00:00:00:01"}
	if err := hv.ChangeInterface(ctx, missing); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Fatalf("unknown VM = %v", err)
	}
}
