package fake_test

import (
	"context"
	"errors"
	"testing"

	"github.com/propedeutica/svmm-agent/internal/fake"
	"github.com/propedeutica/svmm-agent/internal/hypervisor"
	agentv1 "github.com/propedeutica/svmm-proto/gen/go/svmm/agent/v1"
)

func newHV(vms int) *fake.Hypervisor {
	return fake.New(fake.Config{AgentID: "a1", HostUUID: "h1", Hostname: "kvm1", VMs: vms})
}

func TestRegistrationSystemAndSession(t *testing.T) {
	reg, err := newHV(0).Registration(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if reg.GetConnectionType() != agentv1.Registration_CONNECTION_TYPE_SYSTEM || reg.GetHost().GetUuid() != "h1" {
		t.Fatalf("registration = %v", reg)
	}

	ses := fake.New(fake.Config{HostUUID: "h1", Hostname: "k", Session: true, User: "alice"})
	reg, _ = ses.Registration(context.Background())
	if reg.GetConnectionType() != agentv1.Registration_CONNECTION_TYPE_SESSION || reg.GetUser() != "alice" {
		t.Fatalf("session registration = %v", reg)
	}
}

func TestListVMsIsStableAndDefensive(t *testing.T) {
	h := newHV(3)
	vms, _ := h.ListVMs(context.Background())
	if len(vms) != 3 || vms[0].GetXml() == "" {
		t.Fatalf("vms = %v", vms)
	}
	if vms[0].GetState() != agentv1.Vm_STATE_RUNNING || vms[2].GetState() != agentv1.Vm_STATE_SHUTOFF {
		t.Fatalf("states = %v, %v", vms[0].GetState(), vms[2].GetState())
	}

	// Mutating a returned VM must not change the fake.
	vms[0].State = agentv1.Vm_STATE_CRASHED
	again, _ := h.ListVMs(context.Background())
	if again[0].GetState() != agentv1.Vm_STATE_RUNNING || again[0].GetUuid() != vms[0].GetUuid() {
		t.Fatal("ListVMs must return copies in a stable order")
	}
}

func TestStartAndStopAreIdempotent(t *testing.T) {
	h := newHV(3)
	ctx := context.Background()
	stopped := "h1-a1-vm-2" // every third VM starts shut off

	for i := 0; i < 2; i++ {
		if err := h.StartVM(ctx, stopped); err != nil {
			t.Fatal(err)
		}
	}
	if vm, _ := h.GetVM(ctx, stopped); vm.GetState() != agentv1.Vm_STATE_RUNNING {
		t.Fatalf("state = %v", vm.GetState())
	}

	for i := 0; i < 2; i++ {
		if err := h.StopVM(ctx, stopped, false); err != nil {
			t.Fatal(err)
		}
	}
	if vm, _ := h.GetVM(ctx, stopped); vm.GetState() != agentv1.Vm_STATE_SHUTOFF {
		t.Fatalf("state = %v", vm.GetState())
	}
}

func TestUnknownVMIsNotFound(t *testing.T) {
	h := newHV(1)
	ctx := context.Background()
	if _, err := h.GetVM(ctx, "nope"); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Errorf("GetVM = %v", err)
	}
	if err := h.StartVM(ctx, "nope"); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Errorf("StartVM = %v", err)
	}
	if err := h.StopVM(ctx, "nope", true); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Errorf("StopVM = %v", err)
	}
}
