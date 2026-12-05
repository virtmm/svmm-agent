package libvirt_test

import (
	"context"
	"errors"
	"testing"

	lv "libvirt.org/go/libvirt"
)

// cpuConn reports a host CPU model in the capabilities.
type cpuConn struct{ *fakeConn }

func (cpuConn) GetCapabilities() (string, error) {
	return `<capabilities><host><uuid>h</uuid><cpu><arch>x86_64</arch><model>Cascadelake-Server</model></cpu></host></capabilities>`, nil
}

func files(m map[string]string) func(string) ([]byte, error) {
	return func(p string) ([]byte, error) {
		if s, ok := m[p]; ok {
			return []byte(s), nil
		}
		return nil, errors.New("no such file")
	}
}

func TestRegistrationReportsOSTunedAndCPUGeneration(t *testing.T) {
	hv, c := newHV(lv.DOMAIN_RUNNING)
	hv.SetFileReader(files(map[string]string{
		"/etc/os-release":            "# comment\nNAME=\"SLES\"\nID=\"sles\"\nVERSION_ID=\"15.6\"\nPRETTY_NAME=\"SUSE Linux Enterprise Server 15 SP6\"\n",
		"/proc/sys/kernel/osrelease": "6.4.0-150600.23-default\n",
		"/etc/tuned/active_profile":  "sap-hana\nsecond line\n",
	}))
	hv2, _ := newHVWith(cpuConn{c})
	hv2.SetFileReader(files(map[string]string{
		"/usr/lib/os-release": "ID=fedora\nVERSION_ID=42\n",
	}))

	reg, err := hv.Registration(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	os := reg.GetHost().GetOs()
	if os.GetId() != "sles" || os.GetVersionId() != "15.6" || os.GetVersion() != "SUSE Linux Enterprise Server 15 SP6" || os.GetKernel() != "6.4.0-150600.23-default" {
		t.Fatalf("os = %v", os)
	}
	if got := reg.GetCapabilities().GetTunedProfile(); got != "sap-hana" {
		t.Fatalf("tuned = %q", got)
	}
	if got := reg.GetHost().GetCpuGeneration(); got != "" {
		t.Fatalf("no host CPU in the capabilities, got %q", got)
	}

	reg, err = hv2.Registration(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := reg.GetHost().GetCpuGeneration(); got != "Cascadelake-Server" {
		t.Fatalf("cpu generation = %q", got)
	}
	if os := reg.GetHost().GetOs(); os.GetId() != "fedora" || os.GetVersionId() != "42" {
		t.Fatalf("fallback os-release: %v", os)
	}
	if reg.GetCapabilities().GetTunedProfile() != "" {
		t.Fatal("TuneD is not installed, the profile must be empty")
	}
}
