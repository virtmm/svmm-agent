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

func TestFakePools(t *testing.T) {
	ctx := context.Background()
	h := fake.New(fake.Config{HostUUID: "h1", VMs: 1})
	pool := func(name string) *agentv1.HostResources_StoragePool {
		res, _ := h.Resources(ctx)
		for _, p := range res.GetPools() {
			if p.GetName() == name {
				return p
			}
		}
		return nil
	}
	cmd := &agentv1.CreatePoolCommand{Name: "extra", Type: agentv1.CreatePoolCommand_TYPE_DIR, TargetPath: "/srv/x", Autostart: true}
	if err := h.CreatePool(ctx, cmd); err != nil {
		t.Fatal(err)
	}
	if p := pool("extra"); p == nil || p.GetActive() || !p.GetAutostart() || p.GetPath() != "/srv/x" {
		t.Fatalf("pool = %v", p)
	}
	if err := h.CreatePool(ctx, cmd); !errors.Is(err, domainxml.ErrInvalidSpec) {
		t.Fatalf("duplicate = %v", err)
	}
	if err := h.CreatePool(ctx, &agentv1.CreatePoolCommand{Name: "default", Type: cmd.Type, TargetPath: "/x"}); !errors.Is(err, domainxml.ErrInvalidSpec) {
		t.Fatalf("built-in name = %v", err)
	}
	if err := h.CreatePool(ctx, &agentv1.CreatePoolCommand{}); !errors.Is(err, domainxml.ErrInvalidSpec) {
		t.Fatalf("invalid = %v", err)
	}
	do := func(a agentv1.PoolActionCommand_Action) error { return h.PoolAction(ctx, "extra", a, false) }
	if err := do(agentv1.PoolActionCommand_ACTION_REFRESH); !errors.Is(err, hypervisor.ErrInvalidState) {
		t.Fatalf("refresh inactive = %v", err)
	}
	_ = do(agentv1.PoolActionCommand_ACTION_START)
	if err := do(agentv1.PoolActionCommand_ACTION_REFRESH); err != nil || !pool("extra").GetActive() {
		t.Fatalf("start/refresh: %v", err)
	}
	_ = do(agentv1.PoolActionCommand_ACTION_AUTOSTART_OFF)
	_ = do(agentv1.PoolActionCommand_ACTION_AUTOSTART_ON)
	_ = do(agentv1.PoolActionCommand_ACTION_STOP)
	if p := pool("extra"); p.GetActive() || !p.GetAutostart() {
		t.Fatalf("pool = %v", p)
	}
	if err := do(agentv1.PoolActionCommand_ACTION_UNSPECIFIED); !errors.Is(err, hypervisor.ErrUnsupported) {
		t.Fatalf("unknown = %v", err)
	}
	_ = do(agentv1.PoolActionCommand_ACTION_DELETE)
	if pool("extra") != nil {
		t.Fatal("pool not deleted")
	}
	if err := do(agentv1.PoolActionCommand_ACTION_START); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Fatalf("gone = %v", err)
	}
	if err := h.PoolAction(ctx, "default", agentv1.PoolActionCommand_ACTION_DELETE, false); !errors.Is(err, hypervisor.ErrInvalidState) {
		t.Fatalf("built-in delete = %v", err)
	}
	if err := h.PoolAction(ctx, "iso", agentv1.PoolActionCommand_ACTION_START, false); err != nil {
		t.Fatalf("built-in start = %v", err)
	}
}

func TestFakeChangeInterface(t *testing.T) {
	ctx := context.Background()
	h := fake.New(fake.Config{HostUUID: "h1", VMs: 1})
	vms, _ := h.ListVMs(ctx)
	uuid := vms[0].GetUuid()
	add := &agentv1.ChangeInterfaceCommand{VmUuid: uuid, Op: agentv1.ChangeInterfaceCommand_OP_ADD, Type: "network", Source: "default"}
	if err := h.ChangeInterface(ctx, add); err != nil {
		t.Fatal(err)
	}
	add.Type = "tap"
	if err := h.ChangeInterface(ctx, add); !errors.Is(err, domainxml.ErrInvalidSpec) {
		t.Fatalf("bad type = %v", err)
	}
	rm := &agentv1.ChangeInterfaceCommand{VmUuid: uuid, Op: agentv1.ChangeInterfaceCommand_OP_REMOVE}
	if err := h.ChangeInterface(ctx, rm); err != nil {
		t.Fatal(err)
	}
	rm.VmUuid = "nope"
	if err := h.ChangeInterface(ctx, rm); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Fatalf("unknown VM = %v", err)
	}
}
