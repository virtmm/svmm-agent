package fake_test

import (
	"context"
	"errors"
	"testing"

	"github.com/virtmm/svmm-agent/internal/domainxml"
	"github.com/virtmm/svmm-agent/internal/fake"
	"github.com/virtmm/svmm-agent/internal/hypervisor"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

func TestFakeNetworks(t *testing.T) {
	ctx := context.Background()
	h := fake.New(fake.Config{HostUUID: "h1"})
	find := func(name string) *agentv1.HostResources_Network {
		res, err := h.Resources(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range res.GetNetworks() {
			if n.GetName() == name {
				return n
			}
		}
		return nil
	}

	cmd := &agentv1.CreateNetworkCommand{
		Name: "lab", Mode: agentv1.CreateNetworkCommand_MODE_NAT, Address: "192.168.150.1/24", Dhcp: true, Autostart: true,
	}
	if err := h.CreateNetwork(ctx, cmd); err != nil {
		t.Fatal(err)
	}
	n := find("lab")
	if n == nil || n.GetActive() || !n.GetAutostart() || n.GetForwardMode() != "nat" || n.GetBridge() == "" {
		t.Fatalf("lab = %v", n)
	}
	if err := h.CreateNetwork(ctx, cmd); !errors.Is(err, domainxml.ErrInvalidSpec) {
		t.Fatalf("duplicate: %v", err)
	}
	if err := h.CreateNetwork(ctx, &agentv1.CreateNetworkCommand{Name: "x"}); !errors.Is(err, domainxml.ErrInvalidSpec) {
		t.Fatalf("invalid: %v", err)
	}

	// A report is a copy: changing it does not change the machine.
	n.Active = true
	if find("lab").GetActive() {
		t.Fatal("the report shares memory with the fake")
	}

	do := func(a agentv1.NetworkActionCommand_Action) error { return h.NetworkAction(ctx, "lab", a) }
	if err := do(agentv1.NetworkActionCommand_ACTION_START); err != nil || !find("lab").GetActive() {
		t.Fatalf("start: %v", err)
	}
	if err := do(agentv1.NetworkActionCommand_ACTION_DELETE); !errors.Is(err, hypervisor.ErrInvalidState) {
		t.Fatalf("delete active: %v", err)
	}
	if err := do(agentv1.NetworkActionCommand_ACTION_AUTOSTART_OFF); err != nil || find("lab").GetAutostart() {
		t.Fatalf("autostart off: %v", err)
	}
	if err := do(agentv1.NetworkActionCommand_ACTION_AUTOSTART_ON); err != nil || !find("lab").GetAutostart() {
		t.Fatalf("autostart on: %v", err)
	}
	if err := do(agentv1.NetworkActionCommand_ACTION_STOP); err != nil || find("lab").GetActive() {
		t.Fatalf("stop: %v", err)
	}
	if err := do(agentv1.NetworkActionCommand_ACTION_UNSPECIFIED); !errors.Is(err, hypervisor.ErrUnsupported) {
		t.Fatalf("unspecified: %v", err)
	}
	if err := do(agentv1.NetworkActionCommand_ACTION_DELETE); err != nil || find("lab") != nil {
		t.Fatalf("delete: %v", err)
	}
	if err := do(agentv1.NetworkActionCommand_ACTION_START); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Fatalf("unknown: %v", err)
	}
}
