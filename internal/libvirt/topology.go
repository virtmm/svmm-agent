package libvirt

import (
	"encoding/xml"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/virtmm/svmm-agent/internal/domainxml"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
	lv "libvirt.org/go/libvirt"
)

// cellsConn is a Conn that can say how much memory each NUMA cell has free (the real one).
type cellsConn interface {
	// CellsFreeMemory returns the free memory in bytes of up to max cells from start.
	CellsFreeMemory(start, max int) ([]uint64, error)
}

// sysfs locations of the huge page counters, relative to the root of /sys.
const (
	hostHugepagesDir = "kernel/mm/hugepages"
	nodeHugepagesDir = "devices/system/node/node%d/hugepages"
)

// minHugePageKiB is the smallest page size reported as a huge page: the 4 KiB, 16 KiB and
// 64 KiB pages of the CPU architectures are the base page, not a reservation.
const minHugePageKiB = 1024

// defaultHugePageKiB are tried when the capabilities do not list page sizes (a host without NUMA
// information): the sizes of x86_64.
var defaultHugePageKiB = []uint64{2048, 1048576}

// hostTopology describes the CPU and memory layout of the host: sockets, cores and threads from
// the node info, NUMA cells (CPUs, memory, distances, huge pages) from the capabilities XML, the
// free memory of each cell from libvirt and the huge page counters from sysfs. Every part is
// best effort; nil when there is nothing to say.
func (h *Hypervisor) hostTopology(c Conn, caps string, info *lv.NodeInfo) *agentv1.HostResources_HostTopology {
	if info == nil {
		return nil
	}
	out := &agentv1.HostResources_HostTopology{
		Sockets:        uint32(info.Sockets),
		CoresPerSocket: uint32(info.Cores),
		ThreadsPerCore: uint32(info.Threads),
		CpuMhz:         uint32(info.MHz),
		MemoryBytes:    info.Memory << 10, // libvirt reports KiB
	}
	cells := capsCells(caps)
	var free []uint64
	if cc, ok := c.(cellsConn); ok && len(cells) > 0 {
		free, _ = cc.CellsFreeMemory(0, len(cells))
	}
	sizes := map[uint64]bool{}
	for i, cell := range cells {
		nc := &agentv1.HostResources_NumaCell{
			Id:          uint32(cell.id),
			MemoryBytes: cell.memoryKiB << 10,
			Cpus:        cell.cpus,
			Distances:   cell.distances,
		}
		if i < len(free) {
			nc.FreeBytes = free[i]
		}
		for _, size := range cell.pageSizes {
			if size < minHugePageKiB {
				continue
			}
			sizes[size] = true
			if hp := h.hugePages(fmt.Sprintf(nodeHugepagesDir, cell.id), size); hp != nil {
				nc.Hugepages = append(nc.Hugepages, hp)
			}
		}
		out.NumaCells = append(out.NumaCells, nc)
	}
	if len(sizes) == 0 {
		for _, size := range defaultHugePageKiB {
			sizes[size] = true
		}
	}
	for _, size := range sortedSizes(sizes) {
		if hp := h.hugePages(hostHugepagesDir, size); hp != nil {
			out.Hugepages = append(out.Hugepages, hp)
		}
	}
	return out
}

// hugePages reads the counters of one page size under dir (relative to /sys): nil when the
// kernel has no such size.
func (h *Hypervisor) hugePages(dir string, sizeKiB uint64) *agentv1.HostResources_HugePages {
	base := filepath.Join(h.sysRoot, dir, fmt.Sprintf("hugepages-%dkB", sizeKiB))
	total, ok := h.sysNumber(filepath.Join(base, "nr_hugepages"))
	if !ok {
		return nil
	}
	free, _ := h.sysNumber(filepath.Join(base, "free_hugepages"))
	return &agentv1.HostResources_HugePages{SizeKib: sizeKiB, Total: total, Free: free}
}

func (h *Hypervisor) sysNumber(path string) (uint64, bool) {
	b, err := h.readFile(path)
	if err != nil {
		return 0, false
	}
	n, err := strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64)
	return n, err == nil
}

func sortedSizes(m map[uint64]bool) []uint64 {
	out := make([]uint64, 0, len(m))
	for s := range m {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

type capsCell struct {
	id        int
	memoryKiB uint64
	cpus      []uint32
	distances []uint32
	pageSizes []uint64
}

// capsCells reads the NUMA cells of the capabilities XML.
func capsCells(caps string) []capsCell {
	var doc struct {
		Cells []struct {
			ID     int `xml:"id,attr"`
			Memory struct {
				Unit  string `xml:"unit,attr"`
				Value string `xml:",chardata"`
			} `xml:"memory"`
			Pages []struct {
				Unit string `xml:"unit,attr"`
				Size uint64 `xml:"size,attr"`
			} `xml:"pages"`
			Distances struct {
				Siblings []struct {
					ID    int    `xml:"id,attr"`
					Value uint32 `xml:"value,attr"`
				} `xml:"sibling"`
			} `xml:"distances"`
			CPUs struct {
				CPU []struct {
					ID uint32 `xml:"id,attr"`
				} `xml:"cpu"`
			} `xml:"cpus"`
		} `xml:"host>topology>cells>cell"`
	}
	if xml.Unmarshal([]byte(caps), &doc) != nil {
		return nil
	}
	var out []capsCell
	for _, c := range doc.Cells {
		cell := capsCell{id: c.ID}
		if n, err := strconv.ParseUint(strings.TrimSpace(c.Memory.Value), 10, 64); err == nil {
			cell.memoryKiB = n
		}
		for _, p := range c.Pages {
			if p.Unit == "" || p.Unit == "KiB" {
				cell.pageSizes = append(cell.pageSizes, p.Size)
			}
		}
		// Siblings come in the order of the cells; sort by id to be sure of it.
		sort.Slice(c.Distances.Siblings, func(i, j int) bool { return c.Distances.Siblings[i].ID < c.Distances.Siblings[j].ID })
		for _, s := range c.Distances.Siblings {
			cell.distances = append(cell.distances, s.Value)
		}
		for _, cpu := range c.CPUs.CPU {
			cell.cpus = append(cell.cpus, cpu.ID)
		}
		out = append(out, cell)
	}
	return out
}

// tuningTopology is the part of the host's layout a VM's tuning is checked against: the CPUs and
// NUMA nodes the capabilities list and the huge page sizes the cells offer. nil when the
// capabilities say nothing, so that an unknown host is not refused.
func tuningTopology(caps string) *domainxml.HostTopology {
	cells := capsCells(caps)
	if len(cells) == 0 {
		return nil
	}
	top := &domainxml.HostTopology{}
	sizes := map[uint64]bool{}
	for _, cell := range cells {
		top.Nodes = append(top.Nodes, cell.id)
		for _, cpu := range cell.cpus {
			top.CPUs = append(top.CPUs, int(cpu))
		}
		for _, size := range cell.pageSizes {
			if size >= minHugePageKiB {
				sizes[size] = true
			}
		}
	}
	slices.Sort(top.CPUs)
	for _, size := range sortedSizes(sizes) {
		top.HugePageKiB = append(top.HugePageKiB, uint32(size))
	}
	return top
}
