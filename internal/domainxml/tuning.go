package domainxml

import (
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	"libvirt.org/go/libvirtxml"

	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

// VhostmdChannel is the name of the virtio-serial channel through which a guest reads the host
// metrics vhostmd publishes (SAP requires them). libvirt makes the UNIX socket on its own.
const VhostmdChannel = "org.github.vhostmd.1"

// Huge page sizes a guest can be backed with, in KiB. These are the x86_64 and aarch64 (4 KiB
// granule) ones.
var hugePageSizes = []uint32{2048, 1048576}

// maxIothreads bounds the I/O threads of a VM; libvirt has no limit of its own, a typo should
// not create thousands.
const maxIothreads = 64

// HostTopology is what the host has: the CPUs and NUMA nodes tuning can name and the huge page
// sizes it offers. A nil topology in Host means "not known": CPU numbers are then only checked
// for being well formed.
type HostTopology struct {
	CPUs        []int
	Nodes       []int
	HugePageKiB []uint32
}

// ParseCPUSet reads a libvirt cpuset such as "0-3,8,10-11" into sorted, unique CPU numbers. The
// exclusion syntax ("^3") is refused: a pin should say what it wants.
func ParseCPUSet(s string) ([]int, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, fmt.Errorf("empty CPU list")
	}
	seen := map[int]bool{}
	for _, part := range strings.Split(s, ",") {
		lo, hi, isRange := strings.Cut(strings.TrimSpace(part), "-")
		from, err := strconv.Atoi(lo)
		if err != nil || from < 0 {
			return nil, fmt.Errorf("%q is not a CPU list like 0-3,8", s)
		}
		to := from
		if isRange {
			if to, err = strconv.Atoi(hi); err != nil || to < from {
				return nil, fmt.Errorf("%q is not a CPU list like 0-3,8", s)
			}
		}
		if to-from > 4096 {
			return nil, fmt.Errorf("%q is too large a range", s)
		}
		for c := from; c <= to; c++ {
			seen[c] = true
		}
	}
	out := make([]int, 0, len(seen))
	for c := range seen {
		out = append(out, c)
	}
	sort.Ints(out)
	return out, nil
}

// ValidateTuning checks the tuning of a spec against the spec itself (vCPU count, memory) and,
// when the host's topology is known, against the host. Tuning that pins or reserves host
// resources is refused on a session connection, which cannot do it.
func ValidateTuning(s *agentv1.VmSpec, host Host) error {
	t := s.GetTuning()
	if t == nil {
		return nil
	}
	vcpus, mem := s.GetVcpus(), s.GetMemoryBytes()

	if sk, co, th := t.GetSockets(), t.GetCores(), t.GetThreads(); sk|co|th != 0 {
		if sk == 0 || co == 0 || th == 0 {
			return invalid("the vCPU topology needs sockets, cores and threads, all at least 1")
		}
		if uint64(sk)*uint64(co)*uint64(th) != uint64(vcpus) {
			return invalid("sockets x cores x threads (%d) must equal the %d vCPUs", uint64(sk)*uint64(co)*uint64(th), vcpus)
		}
	}

	pinned := map[uint32]bool{}
	for _, p := range t.GetVcpuPins() {
		if p.GetVcpu() >= vcpus {
			return invalid("vCPU %d does not exist (the VM has %d)", p.GetVcpu(), vcpus)
		}
		if pinned[p.GetVcpu()] {
			return invalid("vCPU %d is pinned twice", p.GetVcpu())
		}
		pinned[p.GetVcpu()] = true
		if err := hostCPUs(host, "vCPU "+strconv.Itoa(int(p.GetVcpu())), p.GetHostCpus()); err != nil {
			return err
		}
	}
	if e := t.GetEmulatorCpus(); e != "" {
		if err := hostCPUs(host, "the emulator", e); err != nil {
			return err
		}
	}
	if t.GetIothreads() > maxIothreads {
		return invalid("at most %d I/O threads", maxIothreads)
	}
	seenIO := map[uint32]bool{}
	for _, p := range t.GetIothreadPins() {
		if p.GetIothread() < 1 || p.GetIothread() > t.GetIothreads() {
			return invalid("I/O thread %d does not exist (the VM has %d)", p.GetIothread(), t.GetIothreads())
		}
		if seenIO[p.GetIothread()] {
			return invalid("I/O thread %d is pinned twice", p.GetIothread())
		}
		seenIO[p.GetIothread()] = true
		if err := hostCPUs(host, "I/O thread "+strconv.Itoa(int(p.GetIothread())), p.GetHostCpus()); err != nil {
			return err
		}
	}

	if err := validateNuma(t, vcpus, mem, host); err != nil {
		return err
	}

	if hp := t.GetHugepageKib(); hp != 0 {
		if !slices.Contains(hugePageSizes, hp) {
			return invalid("huge pages are 2048 or 1048576 KiB, not %d", hp)
		}
		if mem%(uint64(hp)<<10) != 0 {
			return invalid("memory must be a whole number of %d KiB huge pages", hp)
		}
		if host.Topology != nil && len(host.Topology.HugePageKiB) > 0 && !slices.Contains(host.Topology.HugePageKiB, hp) {
			return invalid("the host offers no %d KiB huge pages", hp)
		}
	}
	if t.GetCpuCachePassthrough() && !host.KVM {
		return invalid("cache passthrough needs hardware virtualization (the CPU is the host's)")
	}

	// A user session cannot pin to host CPUs, take huge pages or lock memory.
	if host.Session && (len(t.GetVcpuPins()) > 0 || t.GetEmulatorCpus() != "" || len(t.GetIothreadPins()) > 0 ||
		t.GetHugepageKib() != 0 || t.GetLockedMemory() || numaBound(t)) {
		return invalid("pinning, huge pages and locked memory need a system connection, not a session")
	}
	return nil
}

func numaBound(t *agentv1.VmSpec_Tuning) bool {
	for _, c := range t.GetNumaCells() {
		if c.HostNode != nil {
			return true
		}
	}
	return false
}

// hostCPUs checks a pin's CPU list, and that the host has those CPUs when it is known.
func hostCPUs(host Host, what, list string) error {
	cpus, err := ParseCPUSet(list)
	if err != nil {
		return invalid("%s: %v", what, err)
	}
	if host.Topology != nil && len(host.Topology.CPUs) > 0 {
		for _, c := range cpus {
			if !slices.Contains(host.Topology.CPUs, c) {
				return invalid("%s: the host has no CPU %d", what, c)
			}
		}
	}
	return nil
}

// validateNuma checks the guest's NUMA cells: numbered from 0 without gaps, every vCPU in exactly
// one cell, the memory adding up to the VM's, and a bound cell naming a host node that exists.
func validateNuma(t *agentv1.VmSpec_Tuning, vcpus uint32, mem uint64, host Host) error {
	cells := t.GetNumaCells()
	if len(cells) == 0 {
		return nil
	}
	var total uint64
	owner := map[int]uint32{}
	for i, c := range cells {
		if c.GetId() != uint32(i) {
			return invalid("NUMA cells are numbered 0, 1, 2... in order; cell %d is numbered %d", i, c.GetId())
		}
		cpus, err := ParseCPUSet(c.GetVcpus())
		if err != nil {
			return invalid("NUMA cell %d: %v", c.GetId(), err)
		}
		for _, v := range cpus {
			if v >= int(vcpus) {
				return invalid("NUMA cell %d: vCPU %d does not exist (the VM has %d)", c.GetId(), v, vcpus)
			}
			if prev, dup := owner[v]; dup {
				return invalid("vCPU %d is in NUMA cells %d and %d", v, prev, c.GetId())
			}
			owner[v] = c.GetId()
		}
		if c.GetMemoryBytes() == 0 || c.GetMemoryBytes()%(1<<20) != 0 {
			return invalid("NUMA cell %d needs memory in whole MiB", c.GetId())
		}
		total += c.GetMemoryBytes()
		if c.HostNode != nil && host.Topology != nil && len(host.Topology.Nodes) > 0 &&
			!slices.Contains(host.Topology.Nodes, int(c.GetHostNode())) {
			return invalid("NUMA cell %d: the host has no NUMA node %d", c.GetId(), c.GetHostNode())
		}
	}
	if len(owner) != int(vcpus) {
		return invalid("the NUMA cells must hold every vCPU once; %d of %d are placed", len(owner), vcpus)
	}
	if total != mem {
		return invalid("the NUMA cells' memory (%d MiB) must equal the VM's (%d MiB)", total>>20, mem>>20)
	}
	return nil
}

// applyTuning adds what spec.Tuning asks for to dom. The spec has been validated.
func applyTuning(dom *libvirtxml.Domain, s *agentv1.VmSpec, host Host) {
	t := s.GetTuning()
	if t == nil {
		return
	}
	if dom.CPU == nil {
		dom.CPU = &libvirtxml.DomainCPU{}
	}
	if t.GetSockets() > 0 {
		dom.CPU.Topology = &libvirtxml.DomainCPUTopology{
			Sockets: int(t.GetSockets()), Cores: int(t.GetCores()), Threads: int(t.GetThreads()),
		}
	}
	if t.GetCpuCachePassthrough() {
		dom.CPU.Cache = &libvirtxml.DomainCPUCache{Mode: "passthrough"}
	}

	if tune := cpuTune(t); tune != nil {
		dom.CPUTune = tune
	}
	dom.IOThreads = uint(t.GetIothreads())

	if cells := t.GetNumaCells(); len(cells) > 0 {
		dom.CPU.Numa = &libvirtxml.DomainNuma{}
		for _, c := range cells {
			id := uint(c.GetId())
			dom.CPU.Numa.Cell = append(dom.CPU.Numa.Cell, libvirtxml.DomainCell{
				ID: &id, CPUs: c.GetVcpus(), Memory: uint(c.GetMemoryBytes() >> 10), Unit: "KiB",
			})
		}
		dom.NUMATune = numaTune(cells)
	}

	backing := &libvirtxml.DomainMemoryBacking{}
	if hp := t.GetHugepageKib(); hp != 0 {
		backing.MemoryHugePages = &libvirtxml.DomainMemoryHugepages{
			Hugepages: []libvirtxml.DomainMemoryHugepage{{Size: uint(hp), Unit: "KiB"}},
		}
		// The guest's memory comes from the huge page pool: never share or swap it.
		backing.MemoryNosharepages = &libvirtxml.DomainMemoryNosharepages{}
	}
	if t.GetLockedMemory() {
		backing.MemoryLocked = &libvirtxml.DomainMemoryLocked{}
		// libvirt wants a hard limit with locked memory: the guest plus room for QEMU itself.
		limit := (s.GetMemoryBytes() >> 10) + lockedHeadroomKiB
		dom.MemoryTune = &libvirtxml.DomainMemoryTune{
			HardLimit: &libvirtxml.DomainMemoryTuneLimit{Value: limit, Unit: "KiB"},
		}
	}
	if backing.MemoryHugePages != nil || backing.MemoryLocked != nil {
		dom.MemoryBacking = backing
	}

	devs := dom.Devices
	if t.GetNoBalloon() {
		devs.MemBalloon = &libvirtxml.DomainMemBalloon{Model: "none"}
	}
	if t.GetVhostmd() {
		devs.Channels = append(devs.Channels, libvirtxml.DomainChannel{
			Source: &libvirtxml.DomainChardevSource{UNIX: &libvirtxml.DomainChardevSourceUNIX{}},
			Target: &libvirtxml.DomainChannelTarget{VirtIO: &libvirtxml.DomainChannelTargetVirtIO{Name: VhostmdChannel}},
		})
	}
}

// lockedHeadroomKiB is what a locked guest may use beyond its own memory: QEMU's own allocations,
// video memory and the like (1 GiB).
const lockedHeadroomKiB = 1 << 20

func cpuTune(t *agentv1.VmSpec_Tuning) *libvirtxml.DomainCPUTune {
	tune := &libvirtxml.DomainCPUTune{}
	for _, p := range t.GetVcpuPins() {
		tune.VCPUPin = append(tune.VCPUPin, libvirtxml.DomainCPUTuneVCPUPin{VCPU: uint(p.GetVcpu()), CPUSet: p.GetHostCpus()})
	}
	slices.SortFunc(tune.VCPUPin, func(a, b libvirtxml.DomainCPUTuneVCPUPin) int { return int(a.VCPU) - int(b.VCPU) })
	if e := t.GetEmulatorCpus(); e != "" {
		tune.EmulatorPin = &libvirtxml.DomainCPUTuneEmulatorPin{CPUSet: e}
	}
	for _, p := range t.GetIothreadPins() {
		tune.IOThreadPin = append(tune.IOThreadPin, libvirtxml.DomainCPUTuneIOThreadPin{IOThread: uint(p.GetIothread()), CPUSet: p.GetHostCpus()})
	}
	slices.SortFunc(tune.IOThreadPin, func(a, b libvirtxml.DomainCPUTuneIOThreadPin) int { return int(a.IOThread) - int(b.IOThread) })
	if len(tune.VCPUPin) == 0 && tune.EmulatorPin == nil && len(tune.IOThreadPin) == 0 {
		return nil
	}
	return tune
}

// numaTune binds the guest cells that name a host node to it, strictly, and the VM's memory to
// the set of those nodes. nil when no cell is bound.
func numaTune(cells []*agentv1.VmSpec_NumaCell) *libvirtxml.DomainNUMATune {
	var nodes []int
	var mem []libvirtxml.DomainNUMATuneMemNode
	for _, c := range cells {
		if c.HostNode == nil {
			continue
		}
		node := int(c.GetHostNode())
		if !slices.Contains(nodes, node) {
			nodes = append(nodes, node)
		}
		mem = append(mem, libvirtxml.DomainNUMATuneMemNode{CellID: uint(c.GetId()), Mode: "strict", Nodeset: strconv.Itoa(node)})
	}
	if len(mem) == 0 {
		return nil
	}
	sort.Ints(nodes)
	set := make([]string, len(nodes))
	for i, n := range nodes {
		set[i] = strconv.Itoa(n)
	}
	return &libvirtxml.DomainNUMATune{
		Memory:   &libvirtxml.DomainNUMATuneMemory{Mode: "strict", Nodeset: strings.Join(set, ",")},
		MemNodes: mem,
	}
}

// HasVhostmd reports whether a domain's XML has the vhostmd channel (the metrics SAP requires).
func HasVhostmd(domainXML string) bool {
	var dom libvirtxml.Domain
	if err := dom.Unmarshal(domainXML); err != nil || dom.Devices == nil {
		return false
	}
	for _, ch := range dom.Devices.Channels {
		if ch.Target != nil && ch.Target.VirtIO != nil && ch.Target.VirtIO.Name == VhostmdChannel {
			return true
		}
	}
	return false
}
