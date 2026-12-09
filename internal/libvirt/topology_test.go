package libvirt_test

import (
	"context"
	"testing"

	"github.com/virtmm/svmm-agent/internal/libvirt"
	lv "libvirt.org/go/libvirt"
)

const numaCaps = `<capabilities><host><uuid>host-1</uuid><topology><cells num='2'>
<cell id='0'><memory unit='KiB'>8388608</memory>
<pages unit='KiB' size='4'>2000000</pages><pages unit='KiB' size='2048'>512</pages><pages unit='KiB' size='1048576'>2</pages>
<distances><sibling id='1' value='21'/><sibling id='0' value='10'/></distances>
<cpus num='2'><cpu id='0'/><cpu id='1'/></cpus></cell>
<cell id='1'><memory unit='KiB'>4194304</memory>
<pages unit='KiB' size='4'>1000000</pages><pages unit='KiB' size='2048'>0</pages>
<distances><sibling id='0' value='21'/><sibling id='1' value='10'/></distances>
<cpus num='1'><cpu id='2'/></cpus></cell></cells></topology></host>
<guest><os_type>hvm</os_type><arch name="x86_64"><domain type="kvm"/></arch></guest></capabilities>`

type topoConn struct {
	*fakeConn
	caps    string
	freeErr bool
}

func (c topoConn) GetCapabilities() (string, error) { return c.caps, nil }
func (c topoConn) GetNodeInfo() (*lv.NodeInfo, error) {
	return &lv.NodeInfo{Model: "EPYC", Memory: 12582912, Cpus: 6, MHz: 2800, Nodes: 2, Sockets: 2, Cores: 3, Threads: 1}, nil
}
func (c topoConn) CellsFreeMemory(start, max int) ([]uint64, error) {
	if c.freeErr {
		return nil, context.DeadlineExceeded
	}
	return []uint64{6 << 30, 1 << 30}[start:max], nil
}

func topoHV(t *testing.T, caps string, free bool, sys map[string]string) *libvirt.Hypervisor {
	t.Helper()
	c := topoConn{fakeConn: &fakeConn{}, caps: caps, freeErr: !free}
	hv := libvirt.New("qemu:///system", func(string) (libvirt.Conn, error) { return c, nil })
	hv.SetSysRoot(t.TempDir()) // no sysfs here: assignability stays unknown
	hv.SetFileReader(files(sys))
	return hv
}

func TestResourcesReportTheHostTopology(t *testing.T) {
	hv := topoHV(t, numaCaps, true, map[string]string{
		"/sys/devices/system/node/node0/hugepages/hugepages-2048kB/nr_hugepages":    "512\n",
		"/sys/devices/system/node/node0/hugepages/hugepages-2048kB/free_hugepages":  "500\n",
		"/sys/devices/system/node/node0/hugepages/hugepages-1048576kB/nr_hugepages": "2\n",
		"/sys/devices/system/node/node1/hugepages/hugepages-2048kB/nr_hugepages":    "0\n",
		"/sys/kernel/mm/hugepages/hugepages-2048kB/nr_hugepages":                    "512\n",
		"/sys/kernel/mm/hugepages/hugepages-2048kB/free_hugepages":                  "500\n",
		"/sys/kernel/mm/hugepages/hugepages-1048576kB/nr_hugepages":                 "2\n",
		"/sys/kernel/mm/hugepages/hugepages-1048576kB/free_hugepages":               "1\n",
	})
	hv.SetSysRoot("/sys") // the readers above answer for /sys; Resources only reads sysfs through them
	res, err := hv.Resources(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	top := res.GetTopology()
	if top.GetSockets() != 2 || top.GetCoresPerSocket() != 3 || top.GetThreadsPerCore() != 1 || top.GetCpuMhz() != 2800 ||
		top.GetMemoryBytes() != 12582912<<10 {
		t.Fatalf("topology = %v", top)
	}
	if len(top.GetNumaCells()) != 2 {
		t.Fatalf("cells = %v", top.GetNumaCells())
	}
	c0, c1 := top.GetNumaCells()[0], top.GetNumaCells()[1]
	if c0.GetId() != 0 || c0.GetMemoryBytes() != 8388608<<10 || c0.GetFreeBytes() != 6<<30 ||
		len(c0.GetCpus()) != 2 || c0.GetDistances()[0] != 10 || c0.GetDistances()[1] != 21 {
		t.Fatalf("cell 0 = %v", c0)
	}
	if len(c0.GetHugepages()) != 2 || c0.GetHugepages()[0].GetSizeKib() != 2048 || c0.GetHugepages()[0].GetFree() != 500 ||
		c0.GetHugepages()[1].GetSizeKib() != 1048576 || c0.GetHugepages()[1].GetFree() != 0 {
		t.Fatalf("cell 0 huge pages = %v", c0.GetHugepages())
	}
	if c1.GetFreeBytes() != 1<<30 || len(c1.GetHugepages()) != 1 {
		t.Fatalf("cell 1 = %v", c1)
	}
	if hp := top.GetHugepages(); len(hp) != 2 || hp[0].GetSizeKib() != 2048 || hp[1].GetTotal() != 2 || hp[1].GetFree() != 1 {
		t.Fatalf("host huge pages = %v", hp)
	}
}

func TestTopologyWithoutNUMAOrFreeMemory(t *testing.T) {
	// No cells in the capabilities, and no free memory call: the CPU layout and the default huge
	// page sizes are still there; a size the kernel does not have is left out.
	hv := topoHV(t, numaCaps[:0]+`<capabilities><host/></capabilities>`, false, map[string]string{
		"/sys/kernel/mm/hugepages/hugepages-2048kB/nr_hugepages": "10",
	})
	hv.SetSysRoot("/sys")
	res, err := hv.Resources(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	top := res.GetTopology()
	if top.GetSockets() != 2 || len(top.GetNumaCells()) != 0 || len(top.GetHugepages()) != 1 || top.GetHugepages()[0].GetTotal() != 10 {
		t.Fatalf("topology = %v", top)
	}

	// Cells but libvirt cannot say what is free: the free size stays 0.
	hv = topoHV(t, numaCaps, false, nil)
	res, _ = hv.Resources(context.Background())
	if c := res.GetTopology().GetNumaCells(); len(c) != 2 || c[0].GetFreeBytes() != 0 || len(c[0].GetHugepages()) != 0 {
		t.Fatalf("cells = %v", c)
	}
}
