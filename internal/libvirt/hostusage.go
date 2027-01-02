package libvirt

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/virtmm/svmm-agent/internal/hypervisor"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

// tickNs is the unit of /proc/stat: USER_HZ, which is 100 on every architecture QEMU has KVM for.
const tickNs = 10_000_000

// HostUsage reads what the whole host uses from /proc. It does not ask libvirt, which knows only
// the VMs of this connection.
func (h *Hypervisor) HostUsage(context.Context) (*agentv1.HostUsage, error) {
	stat, err := h.readFile("/proc/stat")
	if errors.Is(err, fs.ErrNotExist) {
		return nil, hypervisor.ErrUnsupported // not Linux
	}
	if err != nil {
		return nil, err
	}
	out := &agentv1.HostUsage{ObservedAt: timestamppb.New(time.Now())}
	if out.CpuTotalNs, out.CpuIdleNs, err = cpuTimes(string(stat)); err != nil {
		return nil, err
	}
	info, err := h.readFile("/proc/meminfo")
	if err != nil {
		return nil, err
	}
	out.MemoryTotalBytes, out.MemoryAvailableBytes, err = memory(string(info))
	return out, err
}

// cpuTimes reads the first line of /proc/stat: cpu user nice system idle iowait irq softirq steal
// guest guest_nice. The last two are left out, because user and nice have them already.
func cpuTimes(stat string) (total, idle uint64, err error) {
	line, _, _ := strings.Cut(stat, "\n")
	f := strings.Fields(line)
	if len(f) < 9 || f[0] != "cpu" {
		return 0, 0, fmt.Errorf("unexpected /proc/stat: %q", line)
	}
	for i, s := range f[1:9] {
		n, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			return 0, 0, fmt.Errorf("unexpected /proc/stat: %q", line)
		}
		total += n * tickNs
		if i == 3 || i == 4 {
			idle += n * tickNs
		}
	}
	return total, idle, nil
}

// memory reads MemTotal and MemAvailable of /proc/meminfo, in bytes.
func memory(info string) (total, available uint64, err error) {
	values := map[string]uint64{}
	for line := range strings.Lines(info) {
		if f := strings.Fields(line); len(f) == 3 && f[2] == "kB" {
			if n, err := strconv.ParseUint(f[1], 10, 64); err == nil {
				values[f[0]] = n << 10
			}
		}
	}
	total, available = values["MemTotal:"], values["MemAvailable:"]
	if _, ok := values["MemAvailable:"]; !ok || total == 0 {
		return 0, 0, errors.New("no MemTotal or MemAvailable in /proc/meminfo")
	}
	return total, available, nil
}
