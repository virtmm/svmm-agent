package profile_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/virtmm/svmm-agent/internal/profile"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

type reporter struct {
	reg    *agentv1.Registration
	res    *agentv1.HostResources
	regErr error
	resErr error
}

func (r reporter) Registration(context.Context) (*agentv1.Registration, error) {
	return r.reg, r.regErr
}
func (r reporter) Resources(context.Context) (*agentv1.HostResources, error) { return r.res, r.resErr }

func sample() reporter {
	return reporter{
		reg: &agentv1.Registration{
			Host:         &agentv1.HostHardware{Uuid: "u", Hostname: "kvm1", CpuModel: "AMD EPYC", CpuVendor: "AMD", CpuCount: 8},
			Capabilities: &agentv1.HostCapabilities{HypervisorType: "QEMU", ImageFormats: []string{"qcow2"}},
		},
		res: &agentv1.HostResources{
			Networks: []*agentv1.HostResources_Network{{Name: "default", Dhcp: true}},
			Topology: &agentv1.HostResources_HostTopology{Sockets: 2},
		},
	}
}

func TestCaptureSaveLoadRoundTrip(t *testing.T) {
	p, err := profile.Capture(context.Background(), sample())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "p.json")
	if err := p.Save(path, nil); err != nil {
		t.Fatal(err)
	}
	got, err := profile.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.Registration.GetHost().GetCpuModel() != "AMD EPYC" || got.Registration.GetHost().GetCpuVendor() != "AMD" ||
		got.Registration.GetCapabilities().GetImageFormats()[0] != "qcow2" ||
		got.Resources.GetNetworks()[0].GetName() != "default" ||
		got.Resources.GetTopology().GetSockets() != 2 {
		t.Fatalf("lost data: %v", got)
	}
}

func TestSaveToStdout(t *testing.T) {
	p, _ := profile.Capture(context.Background(), sample())
	var out []byte
	if err := p.Save("-", func(b []byte) error { out = b; return nil }); err != nil {
		t.Fatal(err)
	}
	if len(out) == 0 || out[len(out)-1] != '\n' {
		t.Fatalf("output %q", out)
	}
	if _, err := profile.Parse(out); err != nil {
		t.Fatal(err)
	}
}

func TestCaptureErrors(t *testing.T) {
	r := sample()
	r.regErr = errors.New("down")
	if _, err := profile.Capture(context.Background(), r); err == nil {
		t.Fatal("registration error not returned")
	}
	r = sample()
	r.resErr = errors.New("down")
	if _, err := profile.Capture(context.Background(), r); err == nil {
		t.Fatal("resources error not returned")
	}
}

func TestParseRejects(t *testing.T) {
	for name, in := range map[string]string{
		"not json":         "x",
		"no registration":  `{"resources":{}}`,
		"no host":          `{"registration":{"libvirt_status":"LIBVIRT_STATUS_UNAVAILABLE"}}`,
		"bad registration": `{"registration":{"nope":1}}`,
		"bad resources":    `{"registration":{"host":{"uuid":"u"}},"resources":{"networks":3}}`,
	} {
		if name == "bad registration" {
			// Unknown fields are ignored on purpose (a newer proto), so this one is accepted
			// as a registration without a host.
			if _, err := profile.Parse([]byte(in)); err == nil {
				t.Errorf("%s: accepted", name)
			}
			continue
		}
		if _, err := profile.Parse([]byte(in)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := profile.Load(filepath.Join(t.TempDir(), "missing.json")); err == nil {
		t.Fatal("missing file accepted")
	}
}
