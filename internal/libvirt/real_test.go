package libvirt_test

import (
	"context"
	"os"
	"testing"

	"github.com/virtmm/svmm-agent/internal/libvirt"
)

// Runs against a real libvirt only when LIBVIRT_TEST_URI is set.
func TestRealLibvirt(t *testing.T) {
	uri := os.Getenv("LIBVIRT_TEST_URI")
	if uri == "" {
		t.Skip("LIBVIRT_TEST_URI not set")
	}
	hv := libvirt.New(uri, nil)
	defer hv.Close()
	reg, err := hv.Registration(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("host=%v", reg.GetHost())
	vms, err := hv.ListVMs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range vms {
		t.Logf("vm %s %s %v", v.GetName(), v.GetUuid(), v.GetState())
	}
}
