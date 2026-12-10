package domainxml_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/virtmm/svmm-agent/internal/domainxml"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
	"google.golang.org/protobuf/proto"
	"libvirt.org/go/libvirtxml"
)

func TestParseCPUSet(t *testing.T) {
	good := map[string][]int{
		"3":           {3},
		"0-3":         {0, 1, 2, 3},
		"8,2-3,2":     {2, 3, 8},
		" 4 , 6-7 ":   {4, 6, 7},
		"10-11,0":     {0, 10, 11},
		"1,1,1":       {1},
		"0-0":         {0},
		"15,14,13-13": {13, 14, 15},
	}
	for in, want := range good {
		got, err := domainxml.ParseCPUSet(in)
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("ParseCPUSet(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"", " ", "a", "1-", "-1", "3-1", "^2", "0-1,^1", "1,,2", "0-99999"} {
		if _, err := domainxml.ParseCPUSet(in); err == nil {
			t.Errorf("ParseCPUSet(%q) should fail", in)
		}
	}
}

// sap is the kind of VM SAP HANA needs: 8 vCPUs on one host NUMA node, memory from 1 GiB pages,
// the emulator and I/O thread kept off the vCPUs, no balloon, and vhostmd.
func sap() *agentv1.VmSpec {
	s := spec()
	s.MemoryBytes, s.Vcpus = 16<<30, 8
	node := uint32(1)
	s.Tuning = &agentv1.VmSpec_Tuning{
		Sockets: 1, Cores: 4, Threads: 2,
		VcpuPins:     pins(8, 16), // vCPU i on host CPU 16+i
		EmulatorCpus: "0-1",
		Iothreads:    1,
		IothreadPins: []*agentv1.VmSpec_IothreadPin{{Iothread: 1, HostCpus: "2"}},
		NumaCells: []*agentv1.VmSpec_NumaCell{
			{Id: 0, Vcpus: "0-7", MemoryBytes: 16 << 30, HostNode: &node},
		},
		HugepageKib: 1048576, LockedMemory: true, NoBalloon: true,
		CpuCachePassthrough: true, Vhostmd: true,
	}
	return s
}

func pins(n, first int) []*agentv1.VmSpec_VcpuPin {
	var out []*agentv1.VmSpec_VcpuPin
	for i := 0; i < n; i++ {
		out = append(out, &agentv1.VmSpec_VcpuPin{Vcpu: uint32(i), HostCpus: itoa(first + i)})
	}
	return out
}

func itoa(i int) string {
	const digits = "0123456789"
	if i < 10 {
		return string(digits[i])
	}
	return itoa(i/10) + string(digits[i%10])
}

// host2 is a two node host: CPUs 0-15 on node 0 and 16-31 on node 1.
func host2() domainxml.Host {
	top := &domainxml.HostTopology{Nodes: []int{0, 1}, HugePageKiB: []uint32{2048, 1048576}}
	for c := 0; c < 32; c++ {
		top.CPUs = append(top.CPUs, c)
	}
	return domainxml.Host{Arch: "x86_64", KVM: true, Topology: top}
}

func TestBuildSAPTuning(t *testing.T) {
	xml, err := domainxml.Build(sap(), host2(), "/pool/hana.raw")
	if err != nil {
		t.Fatal(err)
	}
	var d libvirtxml.Domain
	if err := d.Unmarshal(xml); err != nil {
		t.Fatalf("%v\n%s", err, xml)
	}

	if d.CPU.Mode != "host-passthrough" || d.CPU.Cache == nil || d.CPU.Cache.Mode != "passthrough" {
		t.Errorf("cpu = %+v", d.CPU)
	}
	if tp := d.CPU.Topology; tp == nil || tp.Sockets != 1 || tp.Cores != 4 || tp.Threads != 2 {
		t.Errorf("topology = %+v", d.CPU.Topology)
	}
	if d.CPU.Numa == nil || len(d.CPU.Numa.Cell) != 1 || d.CPU.Numa.Cell[0].CPUs != "0-7" || d.CPU.Numa.Cell[0].Memory != 16<<20 {
		t.Errorf("numa = %+v", d.CPU.Numa)
	}

	if d.CPUTune == nil || len(d.CPUTune.VCPUPin) != 8 || d.CPUTune.VCPUPin[3].VCPU != 3 || d.CPUTune.VCPUPin[3].CPUSet != "19" {
		t.Errorf("cputune = %+v", d.CPUTune)
	}
	if d.CPUTune.EmulatorPin == nil || d.CPUTune.EmulatorPin.CPUSet != "0-1" {
		t.Errorf("emulatorpin = %+v", d.CPUTune.EmulatorPin)
	}
	if d.IOThreads != 1 || len(d.CPUTune.IOThreadPin) != 1 || d.CPUTune.IOThreadPin[0].CPUSet != "2" {
		t.Errorf("iothreads = %d %+v", d.IOThreads, d.CPUTune.IOThreadPin)
	}

	// Memory comes strictly from the node the cell is bound to.
	nt := d.NUMATune
	if nt == nil || nt.Memory.Mode != "strict" || nt.Memory.Nodeset != "1" ||
		len(nt.MemNodes) != 1 || nt.MemNodes[0].CellID != 0 || nt.MemNodes[0].Nodeset != "1" {
		t.Errorf("numatune = %+v", nt)
	}

	mb := d.MemoryBacking
	if mb == nil || mb.MemoryHugePages == nil || mb.MemoryHugePages.Hugepages[0].Size != 1048576 ||
		mb.MemoryHugePages.Hugepages[0].Unit != "KiB" || mb.MemoryLocked == nil {
		t.Errorf("memoryBacking = %+v", mb)
	}
	// Locked memory needs a hard limit: the guest and a GiB for QEMU.
	if d.MemoryTune == nil || d.MemoryTune.HardLimit.Value != 16<<20+1<<20 {
		t.Errorf("memtune = %+v", d.MemoryTune)
	}

	if d.Devices.MemBalloon == nil || d.Devices.MemBalloon.Model != "none" {
		t.Errorf("balloon = %+v", d.Devices.MemBalloon)
	}
	if !domainxml.HasVhostmd(xml) {
		t.Errorf("no vhostmd channel in\n%s", xml)
	}
	// The guest agent channel is still there next to it.
	if len(d.Devices.Channels) != 2 {
		t.Errorf("channels = %d", len(d.Devices.Channels))
	}
}

func TestNoTuningChangesNothing(t *testing.T) {
	plain, err := domainxml.Build(spec(), host2(), "/p/d.qcow2")
	if err != nil {
		t.Fatal(err)
	}
	s := spec()
	s.Tuning = &agentv1.VmSpec_Tuning{} // present, but asks for nothing
	empty, err := domainxml.Build(s, host2(), "/p/d.qcow2")
	if err != nil {
		t.Fatal(err)
	}
	var a, b libvirtxml.Domain
	_ = a.Unmarshal(plain)
	_ = b.Unmarshal(empty)
	if b.CPUTune != nil || b.NUMATune != nil || b.MemoryBacking != nil || b.IOThreads != 0 || b.MemoryTune != nil {
		t.Errorf("an empty tuning added settings:\n%s", empty)
	}
	if a.Devices.MemBalloon.Model != "virtio" || b.Devices.MemBalloon.Model != "virtio" || domainxml.HasVhostmd(empty) {
		t.Error("an empty tuning changed the devices")
	}
	if a.CPU.Topology != nil || b.CPU.Topology != nil {
		t.Error("an empty tuning set a topology")
	}
}

func TestVhostmdAloneNeedsNothingElse(t *testing.T) {
	s := spec()
	s.Tuning = &agentv1.VmSpec_Tuning{Vhostmd: true}
	xml, err := domainxml.Build(s, domainxml.Host{Arch: "x86_64"}, "/p/d.qcow2")
	if err != nil {
		t.Fatal(err)
	}
	if !domainxml.HasVhostmd(xml) {
		t.Fatal("channel missing")
	}
	if domainxml.HasVhostmd("<domain/>") || domainxml.HasVhostmd("not xml") {
		t.Error("HasVhostmd is true for a domain without the channel")
	}
}

func TestTuningRefusals(t *testing.T) {
	node := func(n uint32) *uint32 { return &n }
	cell := func(id uint32, vcpus string, mem uint64, host *uint32) *agentv1.VmSpec_NumaCell {
		return &agentv1.VmSpec_NumaCell{Id: id, Vcpus: vcpus, MemoryBytes: mem, HostNode: host}
	}
	cases := map[string]struct {
		edit func(s *agentv1.VmSpec)
		host func() domainxml.Host
		want string
	}{
		"topology product": {func(s *agentv1.VmSpec) { s.Tuning.Sockets, s.Tuning.Cores, s.Tuning.Threads = 1, 3, 2 }, nil, "must equal"},
		"topology partial": {func(s *agentv1.VmSpec) { s.Tuning.Sockets, s.Tuning.Cores, s.Tuning.Threads = 1, 8, 0 }, nil, "all at least 1"},
		"pin unknown vcpu": {func(s *agentv1.VmSpec) { s.Tuning.VcpuPins[0].Vcpu = 8 }, nil, "does not exist"},
		"pin twice":        {func(s *agentv1.VmSpec) { s.Tuning.VcpuPins[1].Vcpu = 0 }, nil, "pinned twice"},
		"pin bad list":     {func(s *agentv1.VmSpec) { s.Tuning.VcpuPins[0].HostCpus = "x" }, nil, "CPU list"},
		"pin no such cpu":  {func(s *agentv1.VmSpec) { s.Tuning.VcpuPins[0].HostCpus = "99" }, nil, "no CPU 99"},
		"emulator bad":     {func(s *agentv1.VmSpec) { s.Tuning.EmulatorCpus = "^1" }, nil, "emulator"},
		"emulator no cpu":  {func(s *agentv1.VmSpec) { s.Tuning.EmulatorCpus = "40" }, nil, "no CPU 40"},
		"too many threads": {func(s *agentv1.VmSpec) { s.Tuning.Iothreads = 65 }, nil, "at most"},
		"iothread unknown": {func(s *agentv1.VmSpec) { s.Tuning.IothreadPins[0].Iothread = 2 }, nil, "does not exist"},
		"iothread twice": {func(s *agentv1.VmSpec) {
			s.Tuning.Iothreads = 2
			s.Tuning.IothreadPins = append(s.Tuning.IothreadPins, &agentv1.VmSpec_IothreadPin{Iothread: 1, HostCpus: "3"})
		}, nil, "pinned twice"},
		"iothread bad cpus": {func(s *agentv1.VmSpec) { s.Tuning.IothreadPins[0].HostCpus = "77" }, nil, "no CPU 77"},
		"cell numbering":    {func(s *agentv1.VmSpec) { s.Tuning.NumaCells[0].Id = 1 }, nil, "numbered"},
		"cell bad vcpus":    {func(s *agentv1.VmSpec) { s.Tuning.NumaCells[0].Vcpus = "z" }, nil, "NUMA cell 0"},
		"cell unknown vcpu": {func(s *agentv1.VmSpec) { s.Tuning.NumaCells[0].Vcpus = "0-8" }, nil, "does not exist"},
		"cell memory unit":  {func(s *agentv1.VmSpec) { s.Tuning.NumaCells[0].MemoryBytes = 1000 }, nil, "whole MiB"},
		"cell memory sum":   {func(s *agentv1.VmSpec) { s.Tuning.NumaCells[0].MemoryBytes = 8 << 30 }, nil, "must equal"},
		"cell vcpu missing": {func(s *agentv1.VmSpec) { s.Tuning.NumaCells[0].Vcpus = "0-6" }, nil, "every vCPU"},
		"vcpu in two cells": {func(s *agentv1.VmSpec) {
			s.Tuning.NumaCells = []*agentv1.VmSpec_NumaCell{cell(0, "0-4", 8<<30, nil), cell(1, "4-7", 8<<30, nil)}
		}, nil, "in NUMA cells 0 and 1"},
		"cell host node": {func(s *agentv1.VmSpec) { s.Tuning.NumaCells[0].HostNode = node(5) }, nil, "no NUMA node 5"},
		"hugepage size":  {func(s *agentv1.VmSpec) { s.Tuning.HugepageKib = 4096 }, nil, "2048 or 1048576"},
		"hugepage whole": {func(s *agentv1.VmSpec) { s.MemoryBytes, s.Tuning.NumaCells = 1<<30+2<<20, nil }, nil, "whole number"},
		"hugepage host": {func(s *agentv1.VmSpec) { s.Tuning.HugepageKib = 2048 }, func() domainxml.Host {
			h := host2()
			h.Topology.HugePageKiB = []uint32{1048576}
			return h
		}, "no 2048 KiB"},
		"cache needs kvm": {func(s *agentv1.VmSpec) {}, func() domainxml.Host {
			h := host2()
			h.KVM = false
			return h
		}, "hardware virtualization"},
		"session pins": {func(s *agentv1.VmSpec) {}, func() domainxml.Host {
			h := host2()
			h.Session = true
			return h
		}, "system connection"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			s := sap()
			tc.edit(s)
			host := host2()
			if tc.host != nil {
				host = tc.host()
			}
			_, err := domainxml.Build(s, host, "/pool/hana.raw")
			if !errors.Is(err, domainxml.ErrInvalidSpec) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want an invalid spec that says %q", err, tc.want)
			}
		})
	}
}

func TestTuningWithUnknownHostChecksOnlyTheShape(t *testing.T) {
	// No topology (a host that did not say): a CPU number is only checked for being well formed.
	if _, err := domainxml.Build(sap(), domainxml.Host{Arch: "x86_64", KVM: true}, "/pool/d.raw"); err != nil {
		t.Fatal(err)
	}
}

func TestTuningUnboundNumaAndSession(t *testing.T) {
	// A cell with no host node is not bound: no numatune, and a session may have it.
	s := sap()
	s.Tuning = &agentv1.VmSpec_Tuning{NumaCells: []*agentv1.VmSpec_NumaCell{{Id: 0, Vcpus: "0-7", MemoryBytes: 16 << 30}}}
	host := host2()
	host.Session = true
	xml, err := domainxml.Build(s, host, "/pool/d.raw")
	if err != nil {
		t.Fatal(err)
	}
	var d libvirtxml.Domain
	_ = d.Unmarshal(xml)
	if d.NUMATune != nil || d.CPU.Numa == nil {
		t.Errorf("numatune %+v numa %+v", d.NUMATune, d.CPU.Numa)
	}

	// Two cells on two nodes bind the memory to both.
	s = sap()
	n0, n1 := uint32(0), uint32(1)
	s.Tuning = &agentv1.VmSpec_Tuning{NumaCells: []*agentv1.VmSpec_NumaCell{
		{Id: 0, Vcpus: "0-3", MemoryBytes: 8 << 30, HostNode: &n1},
		{Id: 1, Vcpus: "4-7", MemoryBytes: 8 << 30, HostNode: &n0},
	}}
	xml, err = domainxml.Build(s, host2(), "/pool/d.raw")
	if err != nil {
		t.Fatal(err)
	}
	d = libvirtxml.Domain{}
	_ = d.Unmarshal(xml)
	if d.NUMATune.Memory.Nodeset != "0,1" || len(d.NUMATune.MemNodes) != 2 || d.NUMATune.MemNodes[1].Nodeset != "0" {
		t.Errorf("numatune = %+v", d.NUMATune)
	}
}

func TestTuningRoundTripsThroughProto(t *testing.T) {
	// What the server sends is what the agent reads: the optional host node survives.
	raw, err := proto.Marshal(sap())
	if err != nil {
		t.Fatal(err)
	}
	var back agentv1.VmSpec
	if err := proto.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if back.Tuning.NumaCells[0].HostNode == nil || *back.Tuning.NumaCells[0].HostNode != 1 {
		t.Error("host node lost")
	}
	cell := &agentv1.VmSpec_NumaCell{Id: 3}
	raw, _ = proto.Marshal(cell)
	var c2 agentv1.VmSpec_NumaCell
	_ = proto.Unmarshal(raw, &c2)
	if c2.HostNode != nil {
		t.Error("an unset host node came back set")
	}
}
