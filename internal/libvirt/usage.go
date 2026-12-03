package libvirt

import (
	"context"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

// DomainStat is what libvirt reports about one running domain, in libvirt's units.
type DomainStat struct {
	UUID string
	// VcpuTimes is the CPU time of each online vCPU in nanoseconds, since boot.
	VcpuTimes []uint64
	// Balloon sizes in KiB. Usable is what the guest could still use without
	// swapping; it needs the balloon driver in the guest and a stats period.
	BalloonCurrent, BalloonUsable       uint64
	BalloonCurrentSet, BalloonUsableSet bool
}

// Usage samples every running VM of the connection. A VM that is not running has
// no sample.
func (h *Hypervisor) Usage(context.Context) ([]*agentv1.VmUsage_Sample, error) {
	c, err := h.connection()
	if err != nil {
		return nil, err
	}
	stats, err := c.DomainStats()
	if err != nil {
		return nil, err
	}
	return samples(stats, time.Now()), nil
}

func samples(stats []DomainStat, now time.Time) []*agentv1.VmUsage_Sample {
	out := make([]*agentv1.VmUsage_Sample, 0, len(stats))
	for _, st := range stats {
		s := &agentv1.VmUsage_Sample{
			VmUuid:     st.UUID,
			ObservedAt: timestamppb.New(now),
			Vcpus:      uint32(len(st.VcpuTimes)),
		}
		for _, t := range st.VcpuTimes {
			s.CpuTimeNs += t
		}
		if st.BalloonCurrentSet {
			s.MemoryTotalBytes = st.BalloonCurrent << 10
			// Both counters must be there, and usable cannot exceed the total; a
			// guest that has not reported yet leaves it unknown.
			if st.BalloonUsableSet && st.BalloonUsable > 0 && st.BalloonUsable <= st.BalloonCurrent {
				s.MemoryUsedBytes = (st.BalloonCurrent - st.BalloonUsable) << 10
				s.MemoryUsedKnown = true
			}
		}
		out = append(out, s)
	}
	return out
}
