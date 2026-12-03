package hypervisor_test

import (
	"context"
	"errors"
	"testing"

	"github.com/virtmm/svmm-agent/internal/hypervisor"
)

func TestUnsupportedRefusesEverything(t *testing.T) {
	var hv hypervisor.Hypervisor = hypervisor.Unsupported{}
	ctx := context.Background()

	if _, err := hv.Registration(ctx); !errors.Is(err, hypervisor.ErrUnsupported) {
		t.Errorf("Registration = %v", err)
	}
	if _, err := hv.ListVMs(ctx); !errors.Is(err, hypervisor.ErrUnsupported) {
		t.Errorf("ListVMs = %v", err)
	}
	if _, err := hv.GetVM(ctx, "x"); !errors.Is(err, hypervisor.ErrUnsupported) {
		t.Errorf("GetVM = %v", err)
	}
	if err := hv.StartVM(ctx, "x"); !errors.Is(err, hypervisor.ErrUnsupported) {
		t.Errorf("StartVM = %v", err)
	}
	if err := hv.StopVM(ctx, "x", true); !errors.Is(err, hypervisor.ErrUnsupported) {
		t.Errorf("StopVM = %v", err)
	}
}

func TestUnsupportedCannotCreate(t *testing.T) {
	var hv hypervisor.Hypervisor = hypervisor.Unsupported{}
	if _, err := hv.DefineVM(context.Background(), "<domain/>", false); !errors.Is(err, hypervisor.ErrUnsupported) {
		t.Errorf("DefineVM = %v", err)
	}
	if _, err := hv.CreateVM(context.Background(), nil, false); !errors.Is(err, hypervisor.ErrUnsupported) {
		t.Errorf("CreateVM = %v", err)
	}
}
