package libvirt

import (
	"os"
	"path/filepath"
	"testing"
)

const gpuXML = `<device><name>pci_0000_01_00_0</name><parent>pci_0000_00_01_0</parent>
<driver><name>vfio-pci</name></driver>
<capability type='pci'><class>0x030000</class><domain>0</domain><bus>1</bus><slot>0</slot><function>0</function>
<product id='0x2684'>AD102 [GeForce RTX 4090]</product><vendor id='0x10de'>NVIDIA Corporation</vendor>
<iommuGroup number='14'><address domain='0x0000' bus='0x01' slot='0x00' function='0x0'/></iommuGroup>
<numa node='1'/>
<capability type='virt_functions'/></capability></device>`

func TestNodeDeviceParsesAPCIDevice(t *testing.T) {
	d, ok := nodeDevice(gpuXML)
	if !ok {
		t.Fatal("not parsed")
	}
	if d.GetAddress() != "0000:01:00.0" || d.GetVendorId() != "10de" || d.GetProductId() != "2684" ||
		d.GetClass() != "0x030000" || d.GetIommuGroup() != 14 || d.GetNumaNode() != 1 || d.GetDriver() != "vfio-pci" ||
		d.GetProduct() != "AD102 [GeForce RTX 4090]" || d.GetVendor() != "NVIDIA Corporation" {
		t.Fatalf("got %v", d)
	}
}

func TestNodeDeviceWithoutIOMMUOrNUMAIsMinusOne(t *testing.T) {
	d, ok := nodeDevice(`<device><name>pci_0000_00_1f_3</name><capability type='pci'><class>0x040300</class><domain>0</domain><bus>0</bus><slot>31</slot><function>3</function></capability></device>`)
	if !ok || d.GetIommuGroup() != -1 || d.GetNumaNode() != -1 || d.GetAddress() != "0000:00:1f.3" || d.GetDriver() != "" {
		t.Fatalf("got %v ok=%v", d, ok)
	}
}

func TestNodeDeviceIgnoresOtherKindsAndGarbage(t *testing.T) {
	if _, ok := nodeDevice(`<device><name>usb_1</name><capability type='usb_device'/></device>`); ok {
		t.Fatal("a USB device is not PCI")
	}
	if _, ok := nodeDevice(`not xml`); ok {
		t.Fatal("garbage accepted")
	}
}

// sysfs builds a fake /sys/class/net.
func sysfs(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	w := func(path, content string) {
		p := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	link := func(path, target string) {
		p := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, p); err != nil {
			t.Fatal(err)
		}
	}
	w("lo/address", "00:00:00:00:00:00\n")
	// A physical card that is a port of br0, link up at 10 Gbit/s.
	w("eno1/address", "aa:bb:cc:00:00:01\n")
	w("eno1/mtu", "1500\n")
	w("eno1/operstate", "up\n")
	w("eno1/speed", "10000\n")
	if err := os.MkdirAll(filepath.Join(root, "eno1/device"), 0o755); err != nil {
		t.Fatal(err)
	}
	link("eno1/device/driver", "../../bus/pci/drivers/ixgbe")
	link("eno1/master", "../br0")
	// A physical card with no link: the kernel reports speed -1.
	w("eno2/address", "aa:bb:cc:00:00:02\n")
	w("eno2/operstate", "down\n")
	w("eno2/speed", "-1\n")
	w("eno2/mtu", "1500\n")
	if err := os.MkdirAll(filepath.Join(root, "eno2/device"), 0o755); err != nil {
		t.Fatal(err)
	}
	w("br0/address", "aa:bb:cc:00:00:01\n")
	w("br0/operstate", "up\n")
	w("br0/mtu", "1500\n")
	w("br0/bridge/stp_state", "0\n")
	w("bond0/address", "aa:bb:cc:00:00:09\n")
	w("bond0/bonding/mode", "802.3ad 4\n")
	w("eno1.100/address", "aa:bb:cc:00:00:01\n")
	w("eno1.100/uevent", "DEVTYPE=vlan\n")
	// A VM's tap is a port of a bridge: left out. A standalone virtual interface stays.
	w("vnet0/address", "fe:54:00:00:00:01\n")
	link("vnet0/master", "../br0")
	w("wg0/address", "\n")
	return root
}

func TestHostInterfacesKindsMastersAndSpeeds(t *testing.T) {
	got := hostInterfaces(sysfs(t), func(name string) []string {
		if name == "br0" {
			return []string{"10.0.0.2/24"}
		}
		return nil
	})
	byName := map[string]int{}
	for i, h := range got {
		byName[h.GetName()] = i
	}
	for _, skipped := range []string{"lo", "vnet0"} {
		if _, ok := byName[skipped]; ok {
			t.Fatalf("%s must be left out: %v", skipped, got)
		}
	}
	kinds := map[string]string{"eno1": "physical", "eno2": "physical", "br0": "bridge", "bond0": "bond", "eno1.100": "vlan", "wg0": "virtual"}
	for name, kind := range kinds {
		i, ok := byName[name]
		if !ok || got[i].GetKind() != kind {
			t.Fatalf("%s: want kind %s, got %v", name, kind, got)
		}
	}
	e1 := got[byName["eno1"]]
	if !e1.GetLinkUp() || e1.GetSpeedMbps() != 10000 || e1.GetMtu() != 1500 || e1.GetMaster() != "br0" || e1.GetDriver() != "ixgbe" || e1.GetMac() != "aa:bb:cc:00:00:01" {
		t.Fatalf("eno1 = %v", e1)
	}
	if e2 := got[byName["eno2"]]; e2.GetLinkUp() || e2.GetSpeedMbps() != 0 {
		t.Fatalf("eno2 = %v", e2)
	}
	if a := got[byName["br0"]].GetAddresses(); len(a) != 1 || a[0] != "10.0.0.2/24" {
		t.Fatalf("br0 addresses = %v", a)
	}
}

func TestHostInterfacesWithoutSysfsIsEmpty(t *testing.T) {
	if got := hostInterfaces(filepath.Join(t.TempDir(), "missing"), nil); got != nil {
		t.Fatalf("got %v", got)
	}
}
