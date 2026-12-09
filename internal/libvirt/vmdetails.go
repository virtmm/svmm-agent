package libvirt

import (
	"context"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
	lv "libvirt.org/go/libvirt"
	"libvirt.org/go/libvirtxml"
)

// SnapshotInfo is what libvirt says about one snapshot of a domain.
type SnapshotInfo struct {
	Name string
	// XML is the snapshot's definition; the parent, state and kind are read from it.
	XML string
	// Current is true for the snapshot the domain is based on now.
	Current bool
}

// domainDetails is what a Domain may offer beyond the basics: the facts the server shows next to
// the XML (autostart, whether it is transient, sizes libvirt knows, snapshots). A Domain that
// does not implement it is reported without them. Every call is best effort.
type domainDetails interface {
	// Autostart says whether the domain starts with the host; Persistent whether it has a saved
	// definition (false: transient).
	Autostart() (bool, error)
	Persistent() (bool, error)
	// MaxMemory is the largest memory of the domain in KiB.
	MaxMemory() (uint64, error)
	// Vcpus counts the virtual CPUs of the running domain (live) or of its saved definition,
	// at most (maximum) or now.
	Vcpus(live, maximum bool) (int, error)
	// SnapshotCount and Snapshots describe the snapshots of the domain.
	SnapshotCount() (int, error)
	Snapshots() ([]SnapshotInfo, error)
}

// activeState is true for a domain that has a live definition apart from the saved one.
func activeState(s lv.DomainState) bool {
	return s != lv.DOMAIN_SHUTOFF && s != lv.DOMAIN_NOSTATE
}

// fillDetails adds to vm what the domain says besides its XML. A call that fails leaves its
// field unset: a VM is still worth reporting without them.
func fillDetails(vm *agentv1.Vm, d Domain, info *lv.DomainInfo) {
	// Memory libvirt reports in KiB. MaxMem is the ceiling the balloon may grow to, Memory what
	// the guest has now.
	vm.CurrentMemoryBytes = info.Memory << 10
	vm.MaxMemoryBytes = info.MaxMem << 10
	vm.OnlineVcpus = uint32(info.NrVirtCpu)
	dd, ok := d.(domainDetails)
	if !ok {
		return
	}
	live := activeState(info.State)
	if v, err := dd.Autostart(); err == nil {
		vm.Autostart = &v
	}
	if v, err := dd.Persistent(); err == nil {
		vm.Persistent = &v
	}
	if n, err := dd.MaxMemory(); err == nil && n > 0 {
		vm.MaxMemoryBytes = n << 10
	}
	if n, err := dd.Vcpus(live, true); err == nil && n > 0 {
		vm.MaxVcpus = uint32(n)
	}
	if live {
		if n, err := dd.Vcpus(true, false); err == nil && n > 0 {
			vm.OnlineVcpus = uint32(n)
		}
	}
	if n, err := dd.SnapshotCount(); err == nil && n > 0 {
		vm.SnapshotCount = uint32(n)
	}
}

// VMSnapshots lists the snapshots of one VM.
func (h *Hypervisor) VMSnapshots(_ context.Context, uuid string) (*agentv1.VmSnapshots, error) {
	d, err := h.lookup(uuid)
	if err != nil {
		return nil, err
	}
	defer func() { _ = d.Free() }()
	out := &agentv1.VmSnapshots{VmUuid: uuid}
	dd, ok := d.(domainDetails)
	if !ok {
		return out, nil
	}
	snaps, err := dd.Snapshots()
	if err != nil {
		return nil, err
	}
	for _, s := range snaps {
		out.Snapshots = append(out.Snapshots, snapshot(s))
	}
	return out, nil
}

// snapshot reads one snapshot from its definition. A definition that does not parse is reported
// by name only.
func snapshot(s SnapshotInfo) *agentv1.VmSnapshots_Snapshot {
	out := &agentv1.VmSnapshots_Snapshot{Name: s.Name, Current: s.Current}
	var def libvirtxml.DomainSnapshot
	if def.Unmarshal(s.XML) != nil {
		return out
	}
	if def.Name != "" {
		out.Name = def.Name
	}
	out.Description = def.Description
	out.State = def.State
	if def.Parent != nil {
		out.Parent = def.Parent.Name
	}
	if secs, err := strconv.ParseInt(strings.TrimSpace(def.CreationTime), 10, 64); err == nil && secs > 0 {
		out.CreatedAt = timestamppb.New(time.Unix(secs, 0))
	}
	out.Kind, out.Memory = snapshotKind(def)
	return out
}

// snapshotKind says whether a snapshot is stored inside the images ("internal") or in overlay
// files ("external"), and whether it holds the guest's memory.
func snapshotKind(def libvirtxml.DomainSnapshot) (kind string, memory bool) {
	internal, external := false, false
	mark := func(how string) {
		switch how {
		case "internal":
			internal = true
		case "external":
			external = true
		}
	}
	if def.Memory != nil {
		mark(def.Memory.Snapshot)
		memory = def.Memory.Snapshot == "internal" || def.Memory.Snapshot == "external"
	}
	if def.Disks != nil {
		for _, d := range def.Disks.Disks {
			mark(d.Snapshot)
		}
	}
	switch {
	case external:
		return "external", memory
	case internal:
		return "internal", memory
	}
	return "", memory
}
