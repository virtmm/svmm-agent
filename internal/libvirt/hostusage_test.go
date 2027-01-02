package libvirt_test

import (
	"errors"
	"io/fs"
	"os"
	"testing"

	"github.com/virtmm/svmm-agent/internal/hypervisor"
	"github.com/virtmm/svmm-agent/internal/libvirt"
)

func TestHostUsage(t *testing.T) {
	const stat = "cpu  100 20 30 700 50 5 5 10 60 7\ncpu0 1 2 3 4 5 6 7 8 9 10\n"
	const mem = "MemTotal:       1000 kB\nMemFree:         100 kB\nMemAvailable:    400 kB\nHugePages_Total:       0\n"
	files := map[string]string{"/proc/stat": stat, "/proc/meminfo": mem}
	h := libvirt.New("test:///", nil)
	h.SetFileReader(func(p string) ([]byte, error) {
		if s, ok := files[p]; ok {
			return []byte(s), nil
		}
		return nil, fs.ErrNotExist
	})
	u, err := h.HostUsage(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// Guest time (60 and 7) is part of user and nice: it must not count twice.
	if u.GetCpuTotalNs() != 920*10_000_000 || u.GetCpuIdleNs() != 750*10_000_000 {
		t.Errorf("cpu: %v", u)
	}
	if u.GetMemoryTotalBytes() != 1000<<10 || u.GetMemoryAvailableBytes() != 400<<10 {
		t.Errorf("memory: %v", u)
	}
	for path, bad := range map[string]string{"/proc/stat": "cpu 1 2 x 4 5 6 7 8\n", "/proc/meminfo": "MemTotal: 1000 kB\n"} {
		good := files[path]
		files[path] = bad
		if _, err := h.HostUsage(t.Context()); err == nil {
			t.Errorf("%s: %q must be an error", path, bad)
		}
		files[path] = good
	}
	files["/proc/meminfo"] = "MemTotal: 1000 kB\nMemAvailable: 0 kB\n"
	if u, err := h.HostUsage(t.Context()); err != nil || u.GetMemoryTotalBytes() != 1000<<10 {
		t.Errorf("a full host: %v, %v", u, err)
	}
	delete(files, "/proc/stat")
	if _, err := h.HostUsage(t.Context()); !errors.Is(err, hypervisor.ErrUnsupported) {
		t.Errorf("no /proc: %v", err)
	}
}

func TestHostUsageOfThisHost(t *testing.T) {
	if _, err := os.Stat("/proc/stat"); err != nil {
		t.Skip("no /proc on this system")
	}
	u, err := libvirt.New("test:///", nil).HostUsage(t.Context())
	if err != nil || u.GetCpuIdleNs() == 0 || u.GetCpuIdleNs() >= u.GetCpuTotalNs() || u.GetMemoryAvailableBytes() >= u.GetMemoryTotalBytes() {
		t.Fatalf("%v, %v", u, err)
	}
}
