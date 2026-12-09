package libvirt

import (
	"os"
	"path/filepath"
	"testing"

	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

// fakeSys builds the parts of /sys that markAssignable reads.
type fakeSys struct {
	t    *testing.T
	root string
}

func newFakeSys(t *testing.T) fakeSys {
	t.Helper()
	s := fakeSys{t: t, root: t.TempDir()}
	s.mkdir("class/net")
	return s
}

func (s fakeSys) mkdir(rel string) string {
	p := filepath.Join(s.root, rel)
	if err := os.MkdirAll(p, 0o755); err != nil {
		s.t.Fatal(err)
	}
	return p
}

func (s fakeSys) write(rel, content string) {
	s.mkdir(filepath.Dir(rel))
	if err := os.WriteFile(filepath.Join(s.root, rel), []byte(content), 0o644); err != nil {
		s.t.Fatal(err)
	}
}

// device creates a PCI device directory behind a bridge and returns it.
func (s fakeSys) device(addr string) string {
	return s.mkdir("devices/pci0000:00/0000:00:01.0/" + addr)
}

func (s fakeSys) link(rel, target string) {
	s.mkdir(filepath.Dir(rel))
	if err := os.Symlink(target, filepath.Join(s.root, rel)); err != nil {
		s.t.Fatal(err)
	}
}

func dev(addr string, group int32, driver string) *agentv1.HostResources_NodeDevice {
	return &agentv1.HostResources_NodeDevice{Address: addr, IommuGroup: group, Driver: driver, NumaNode: -1}
}

func assignState(d *agentv1.HostResources_NodeDevice) string {
	if d.Assignable == nil {
		return "unknown"
	}
	if d.GetAssignable() {
		return "yes"
	}
	return "no: " + d.GetAssignableReason()
}

func TestMarkAssignableFollowsWhatTheHostUses(t *testing.T) {
	s := newFakeSys(t)
	s.mkdir("kernel/iommu_groups/1")

	// eth0 is up and is on 03:00.0; eth1 is down, unconfigured, on 04:00.0.
	s.link("class/net/eth0/device", s.device("0000:03:00.0"))
	s.write("class/net/eth0/operstate", "up\n")
	s.link("class/net/eth1/device", s.device("0000:04:00.0"))
	s.write("class/net/eth1/operstate", "down\n")
	// The system disk is behind the controller 00:1f.2.
	ctl := s.device("0000:00:1f.2")
	s.mkdir("devices/pci0000:00/0000:00:01.0/0000:00:1f.2/ata1/host0")
	s.link("block/sda/device", filepath.Join(ctl, "ata1/host0"))
	// The firmware booted on the card at 01:00.0.
	s.write("bus/pci/devices/0000:01:00.0/boot_vga", "1\n")
	s.write("bus/pci/devices/0000:05:00.0/boot_vga", "0\n")

	devs := []*agentv1.HostResources_NodeDevice{
		dev("0000:03:00.0", 3, "e1000e"),  // the host's network card
		dev("0000:04:00.0", 4, "ixgbe"),   // an idle card
		dev("0000:00:1f.2", 5, "ahci"),    // the disk controller
		dev("0000:01:00.0", 6, "nvidia"),  // the boot display
		dev("0000:01:00.1", 6, "snd_hda"), // its audio function, in the same group
		dev("0000:05:00.0", 7, "vfio-pci"),
		dev("0000:06:00.0", -1, ""),
	}
	markAssignable(devs, s.root, func(string) []string { return nil })

	want := []string{
		"no: used by the host (eth0)",
		"yes",
		"no: used by the host (sda)",
		"no: the host's display (boot VGA)",
		"no: iommu group shared with 0000:01:00.0",
		"yes",
		"no: no iommu group",
	}
	for i, d := range devs {
		if got := assignState(d); got != want[i] {
			t.Errorf("%s = %s, want %s", d.GetAddress(), got, want[i])
		}
	}
}

func TestMarkAssignableIsOffWithoutIOMMUAndUnknownWithoutSysfs(t *testing.T) {
	s := newFakeSys(t) // no kernel/iommu_groups
	devs := []*agentv1.HostResources_NodeDevice{dev("0000:03:00.0", -1, "")}
	markAssignable(devs, s.root, nil)
	if got := assignState(devs[0]); got != "no: iommu disabled" {
		t.Fatalf("got %s", got)
	}

	// Not a Linux sysfs (no class/net): nothing is said.
	devs = []*agentv1.HostResources_NodeDevice{dev("0000:03:00.0", 1, "")}
	markAssignable(devs, t.TempDir(), nil)
	if got := assignState(devs[0]); got != "unknown" {
		t.Fatalf("got %s", got)
	}

	markAssignable(nil, s.root, nil) // nothing to do, nothing to fail
}

func TestAnInterfaceThatIsAPortOrHasAnAddressIsInUse(t *testing.T) {
	s := newFakeSys(t)
	s.mkdir("kernel/iommu_groups/1")
	s.link("class/net/eth0/device", s.device("0000:03:00.0"))
	s.write("class/net/eth0/operstate", "down\n")
	s.link("class/net/eth0/master", "../br0")
	s.link("class/net/eth1/device", s.device("0000:04:00.0"))
	s.write("class/net/eth1/operstate", "down\n")
	devs := []*agentv1.HostResources_NodeDevice{dev("0000:03:00.0", 1, ""), dev("0000:04:00.0", 2, "")}
	markAssignable(devs, s.root, func(name string) []string {
		if name == "eth1" {
			return []string{"10.0.0.2/24"}
		}
		return nil
	})
	if assignState(devs[0]) != "no: used by the host (eth0)" || assignState(devs[1]) != "no: used by the host (eth1)" {
		t.Fatalf("%s / %s", assignState(devs[0]), assignState(devs[1]))
	}
}
