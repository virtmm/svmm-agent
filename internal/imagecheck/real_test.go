package imagecheck

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
)

// These tests run the real qemu-img, so they see what the parser does with hostile files. They are
// skipped where qemu-img is not installed.
func realRunner(t *testing.T) Runner {
	t.Helper()
	path, err := exec.LookPath("qemu-img")
	if err != nil {
		t.Skip("qemu-img is not installed")
	}
	return func(_ *syscall.Credential, args ...string) ([]byte, error) {
		return exec.Command(path, args...).Output()
	}
}

func qemu(t *testing.T, args ...string) {
	t.Helper()
	path, _ := exec.LookPath("qemu-img")
	if out, err := exec.Command(path, args...).CombinedOutput(); err != nil {
		t.Fatalf("qemu-img %v: %v\n%s", args, err, out)
	}
}

func TestRealQemuImg(t *testing.T) {
	run := realRunner(t)
	dir := t.TempDir()
	p := func(name string) string { return filepath.Join(dir, name) }

	qemu(t, "create", "-f", "qcow2", p("plain.qcow2"), "10M")
	qemu(t, "create", "-f", "raw", p("plain.raw"), "10M")
	if err := os.WriteFile(p("host-file"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A qcow2 that reads a file of the host through its backing file, and one with an external data file.
	qemu(t, "create", "-f", "qcow2", "-b", p("host-file"), "-F", "raw", p("backed.qcow2"), "10M")
	qemu(t, "create", "-f", "qcow2", "-o", "data_file="+p("data.raw")+",data_file_raw=on", p("datafile.qcow2"), "10M")
	// A raw upload that is really a qcow2.
	data, err := os.ReadFile(p("backed.qcow2"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p("sneaky.raw"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	iso := make([]byte, 0x8001+64)
	copy(iso[0x8001:], "CD001")
	if err := os.WriteFile(p("a.iso"), iso, 0o600); err != nil {
		t.Fatal(err)
	}

	for name, tc := range map[string]struct {
		file, format string
		ok           bool
	}{
		"plain qcow2":       {"plain.qcow2", "qcow2", true},
		"plain raw":         {"plain.raw", "raw", true},
		"iso":               {"a.iso", "iso", true},
		"backing file":      {"backed.qcow2", "qcow2", false},
		"external data":     {"datafile.qcow2", "qcow2", false},
		"qcow2 as raw":      {"sneaky.raw", "raw", false},
		"qcow2 as iso":      {"backed.qcow2", "iso", false},
		"raw as qcow2":      {"plain.raw", "qcow2", false},
		"a file that isn't": {"host-file", "qcow2", false},
	} {
		err := Check(run, p(tc.file), tc.format, 0)
		if tc.ok && err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if !tc.ok && !errors.Is(err, ErrRefused) {
			t.Errorf("%s: accepted (%v)", name, err)
		}
	}
	if err := Check(run, p("plain.qcow2"), "qcow2", 1<<20); !errors.Is(err, ErrRefused) {
		t.Errorf("a 10 MiB disk over a 1 MiB limit: %v", err)
	}
	if b, d, err := Links(run, p("datafile.qcow2")); err != nil || b != "" || d != p("data.raw") {
		t.Errorf("Links of a qcow2 with a data file = %q %q %v", b, d, err)
	}
	if b, d, err := Links(run, p("backed.qcow2")); err != nil || b != p("host-file") || d != "" {
		t.Errorf("Links of a backed qcow2 = %q %q %v", b, d, err)
	}
	if b, d, err := Links(run, p("plain.qcow2")); err != nil || b != "" || d != "" {
		t.Errorf("Links of a plain qcow2 = %q %q %v", b, d, err)
	}
	// A VMDK in one file lists itself as its extent; a flat one names another file.
	qemu(t, "create", "-f", "vmdk", p("one.vmdk"), "10M")
	qemu(t, "create", "-f", "vmdk", "-o", "subformat=monolithicFlat", p("flat.vmdk"), "10M")
	if _, _, err := Links(run, p("one.vmdk")); err != nil {
		t.Errorf("Links of a VMDK in one file: %v", err)
	}
	if _, _, err := Links(run, p("flat.vmdk")); !errors.Is(err, ErrRefused) {
		t.Errorf("Links of a VMDK with its data in another file: %v", err)
	}
}
