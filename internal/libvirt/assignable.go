package libvirt

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"

	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

// pciAddr is a PCI address as sysfs writes it (0000:01:00.0).
var pciAddr = regexp.MustCompile(`^[0-9a-f]{4,8}:[0-9a-f]{2}:[0-9a-f]{2}\.[0-7]$`)

// markAssignable says for each PCI device whether it can be given to a VM now, from sysfs
// (root is where /sys is mounted). A device is not assignable when
//
//   - the IOMMU is off (no IOMMU groups), or it has no group;
//   - the host uses it: it is the display the host booted on, the controller of a disk the host
//     has, or the card of a network interface that is up, has an address or is part of a bridge;
//     unless it is already bound to vfio-pci;
//   - its IOMMU group holds another device the host uses, since a group goes to a VM whole.
//
// When sysfs cannot be read (not Linux) the devices are left alone: unset means unknown.
func markAssignable(devs []*agentv1.HostResources_NodeDevice, root string, addrs func(string) []string) {
	if len(devs) == 0 {
		return
	}
	groups, err := os.ReadDir(filepath.Join(root, "kernel/iommu_groups"))
	if _, derr := os.Stat(filepath.Join(root, "class/net")); derr != nil {
		return // not a Linux sysfs: nothing can be said
	}
	iommuOn := err == nil && len(groups) > 0
	used := hostUsedPCI(root, addrs)

	// Who uses what, by IOMMU group, for the "group shared with" reason.
	inGroup := map[int32][]*agentv1.HostResources_NodeDevice{}
	for _, d := range devs {
		if d.GetIommuGroup() >= 0 {
			inGroup[d.GetIommuGroup()] = append(inGroup[d.GetIommuGroup()], d)
		}
	}
	usedByHost := func(d *agentv1.HostResources_NodeDevice) (string, bool) {
		if d.GetDriver() == "vfio-pci" {
			return "", false
		}
		why, ok := used[d.GetAddress()]
		return why, ok
	}

	for _, d := range devs {
		ok, reason := true, ""
		switch {
		case !iommuOn:
			ok, reason = false, "iommu disabled"
		case d.GetIommuGroup() < 0:
			ok, reason = false, "no iommu group"
		default:
			if why, yes := usedByHost(d); yes {
				ok, reason = false, why
				break
			}
			for _, other := range inGroup[d.GetIommuGroup()] {
				if other == d {
					continue
				}
				if _, yes := usedByHost(other); yes {
					ok, reason = false, "iommu group shared with "+other.GetAddress()
					break
				}
			}
		}
		d.Assignable = &ok
		d.AssignableReason = reason
	}
}

// hostUsedPCI lists the PCI devices the host itself uses, address to the reason in a few words.
func hostUsedPCI(root string, addrs func(string) []string) map[string]string {
	used := map[string]string{}
	// The display the firmware booted on.
	if entries, err := os.ReadDir(filepath.Join(root, "bus/pci/devices")); err == nil {
		for _, e := range entries {
			if readTrim(filepath.Join(root, "bus/pci/devices", e.Name(), "boot_vga")) == "1" {
				used[e.Name()] = "the host's display (boot VGA)"
			}
		}
	}
	// The card of every network interface that is in use.
	if entries, err := os.ReadDir(filepath.Join(root, "class/net")); err == nil {
		for _, e := range entries {
			dir := filepath.Join(root, "class/net", e.Name())
			addr, ok := pciOf(dir)
			if !ok || !interfaceInUse(dir, addrs) {
				continue
			}
			used[addr] = "used by the host (" + e.Name() + ")"
		}
	}
	// The controller of every disk.
	if entries, err := os.ReadDir(filepath.Join(root, "block")); err == nil {
		for _, e := range entries {
			if addr, ok := pciOf(filepath.Join(root, "block", e.Name())); ok {
				if _, taken := used[addr]; !taken {
					used[addr] = "used by the host (" + e.Name() + ")"
				}
			}
		}
	}
	return used
}

// pciOf is the PCI device a sysfs object hangs off: the last PCI address in the path its
// "device" link points to (a disk sits behind its controller, and the controller may sit behind
// bridges, which come first in the path).
func pciOf(dir string) (string, bool) {
	target, err := filepath.EvalSymlinks(filepath.Join(dir, "device"))
	if err != nil {
		return "", false
	}
	addr := ""
	for _, part := range strings.Split(target, string(filepath.Separator)) {
		if pciAddr.MatchString(part) {
			addr = part
		}
	}
	return addr, addr != ""
}

// interfaceInUse says whether the host uses a network interface: it is up, has an address, or is
// a port of a bridge or bond.
func interfaceInUse(dir string, addrs func(string) []string) bool {
	if readTrim(filepath.Join(dir, "operstate")) == "up" || exists(filepath.Join(dir, "master")) {
		return true
	}
	name := filepath.Base(dir)
	return addrs != nil && len(addrs(name)) > 0
}
