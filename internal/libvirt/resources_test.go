package libvirt_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/virtmm/svmm-agent/internal/libvirt"
)

const netXML = `<network><name>default</name><forward mode='nat'/><bridge name='virbr0'/>
<ip address='192.168.122.1' netmask='255.255.255.0'><dhcp><range start='192.168.122.2' end='192.168.122.254'/></dhcp></ip></network>`

type resConn struct {
	capsConn
	nets     []libvirt.NetworkInfo
	pools    []libvirt.PoolInfo
	failNet  bool
	failPool bool
}

func (c resConn) ListNetworks() ([]libvirt.NetworkInfo, error) {
	if c.failNet {
		return nil, errors.New("no network driver")
	}
	return c.nets, nil
}

func (c resConn) ListStoragePools() ([]libvirt.PoolInfo, error) {
	if c.failPool {
		return nil, errors.New("no storage driver")
	}
	return c.pools, nil
}

func hvRes(c resConn) *libvirt.Hypervisor {
	c.capsConn.fakeConn = &fakeConn{}
	return libvirt.New("qemu:///system", func(string) (libvirt.Conn, error) { return c, nil })
}

func TestResourcesNetworksAndPools(t *testing.T) {
	hv := hvRes(resConn{
		nets: []libvirt.NetworkInfo{
			{Name: "default", UUID: "n1", Active: true, Persistent: true, Autostart: true, XML: netXML},
			{Name: "iso", XML: `<network><name>iso</name><bridge name='virbr9'/><ip address='10.0.0.1' prefix='24'/></network>`},
			{Name: "routed", XML: `<network><forward/><ip family='ipv6' address='fd00::1' prefix='64'/></network>`},
			{Name: "broken", XML: "<nope"},
		},
		pools: []libvirt.PoolInfo{
			{
				Name: "images", UUID: "p1", Active: true, Persistent: true, Autostart: true,
				Capacity: 100, Allocation: 40, Available: 60, VolumeCount: 7,
				XML: `<pool type='dir'><name>images</name><target><path>/var/lib/libvirt/images</path></target></pool>`,
			},
			{Name: "off", XML: "<pool type='logical'><name>off</name></pool>"},
			{Name: "nfs", XML: `<pool type="netfs"><name>nfs</name><source><host name="nas"/><dir path="/export"/></source><target><path>/mnt/n</path></target></pool>`},
			{Name: "iscsi", XML: `<pool type="iscsi"><name>iscsi</name><source><host name="san"/><device path="iqn.x"/></source></pool>`},
			{Name: "lvm", XML: `<pool type="logical"><name>lvm</name><source><name>vg0</name></source></pool>`},
			{Name: "bind", XML: `<pool type="dir"><name>bind</name><source><dir path="/x"/></source></pool>`},
			{Name: "hostonly", XML: `<pool type="gluster"><name>h</name><source><host name="g"/></source></pool>`},
			{Name: "broken", XML: "<nope"},
		},
	})

	res, err := hv.Resources(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	n := res.GetNetworks()
	if len(n) != 4 {
		t.Fatalf("networks = %v", n)
	}
	if d := n[0]; d.GetName() != "default" || !d.GetActive() || !d.GetAutostart() || d.GetBridge() != "virbr0" ||
		d.GetForwardMode() != "nat" || d.GetAddress() != "192.168.122.1/24" || !d.GetDhcp() || d.GetUuid() != "n1" {
		t.Fatalf("default = %v", d)
	}
	if d := n[1]; d.GetForwardMode() != "" || d.GetAddress() != "10.0.0.1/24" || d.GetDhcp() || d.GetBridge() != "virbr9" {
		t.Fatalf("isolated = %v", d)
	}
	if d := n[2]; d.GetForwardMode() != "nat" || d.GetAddress() != "fd00::1/64" {
		t.Fatalf("empty forward / ipv6 = %v", d)
	}
	if d := n[3]; d.GetName() != "broken" || d.GetBridge() != "" {
		t.Fatalf("unparsable definition = %v", d)
	}

	p := res.GetPools()
	if d := p[0]; d.GetType() != "dir" || d.GetPath() != "/var/lib/libvirt/images" || d.GetCapacityBytes() != 100 ||
		d.GetAllocationBytes() != 40 || d.GetAvailableBytes() != 60 || d.GetVolumeCount() != 7 || !d.GetActive() {
		t.Fatalf("pool = %v", d)
	}
	if d := p[1]; d.GetType() != "logical" || d.GetPath() != "" {
		t.Fatalf("pool without target = %v", d)
	}
	for i, want := range []string{"nas:/export", "san/iqn.x", "vg0", "/x", "g"} {
		if got := p[i+2].GetSource(); got != want {
			t.Errorf("source of %s = %q, want %q", p[i+2].GetName(), got, want)
		}
	}
	if d := p[0]; d.GetSource() != "" {
		t.Fatalf("plain directory has a source: %v", d)
	}
	if d := p[7]; d.GetType() != "" || d.GetName() != "broken" {
		t.Fatalf("unparsable pool = %v", d)
	}
}

func TestResourcesFailures(t *testing.T) {
	// One list that cannot be read does not hide the other.
	nets := []libvirt.NetworkInfo{{Name: "default", Active: true, XML: netXML}}
	pools := []libvirt.PoolInfo{{Name: "images", Active: true}}

	res, err := hvRes(resConn{failPool: true, nets: nets, pools: pools}).Resources(context.Background())
	if err != nil || len(res.GetNetworks()) != 1 || len(res.GetPools()) != 0 {
		t.Fatalf("no storage driver: %v %v", res, err)
	}
	res, err = hvRes(resConn{failNet: true, nets: nets, pools: pools}).Resources(context.Background())
	if err != nil || len(res.GetNetworks()) != 0 || len(res.GetPools()) != 1 {
		t.Fatalf("no network driver: %v %v", res, err)
	}

	// Both unreadable is an error, and it says why for each.
	_, err = hvRes(resConn{failNet: true, failPool: true}).Resources(context.Background())
	if err == nil || !strings.Contains(err.Error(), "no network driver") || !strings.Contains(err.Error(), "no storage driver") {
		t.Fatalf("both failing: %v", err)
	}
}

func TestResourcesNetworkDetail(t *testing.T) {
	const xmlNet = `<network><name>lab</name><forward mode='nat'/><bridge name='virbr1'/><domain name='lab.test'/>
<ip address='10.1.0.1' prefix='24'><dhcp><range start='10.1.0.10' end='10.1.0.99'/>
<host mac='52:54:00:aa:bb:cc' name='db' ip='10.1.0.5'/><host mac='52:54:00:aa:bb:dd' ip='10.1.0.6'/></dhcp></ip>
<ip family='ipv6' address='fd00:1::1' prefix='64'><dhcp><range start='fd00:1::10' end='fd00:1::ff'/></dhcp></ip></network>`
	hv := hvRes(resConn{nets: []libvirt.NetworkInfo{{
		Name: "lab", Active: true, XML: xmlNet,
		Leases: []libvirt.LeaseInfo{
			{MAC: "52:54:00:11:22:33", IP: "10.1.0.20", Hostname: "web", Expires: time.Unix(1700000000, 0)},
			{MAC: "52:54:00:11:22:44", IP: "10.1.0.21"},
		},
	}}})
	res, err := hv.Resources(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	n := res.GetNetworks()[0]
	if n.GetDhcpStart() != "10.1.0.10" || n.GetDhcpEnd() != "10.1.0.99" || n.GetDomain() != "lab.test" ||
		n.GetAddress() != "10.1.0.1/24" || n.GetIpv6Address() != "fd00:1::1/64" {
		t.Fatalf("network = %v", n)
	}
	if h := n.GetStaticHosts(); len(h) != 2 || h[0].GetMac() != "52:54:00:aa:bb:cc" || h[0].GetName() != "db" || h[0].GetIp() != "10.1.0.5" {
		t.Fatalf("static hosts = %v", h)
	}
	l := n.GetLeases()
	if len(l) != 2 || l[0].GetIp() != "10.1.0.20" || l[0].GetHostname() != "web" || l[0].GetExpiresAt() != 1700000000 || l[1].GetExpiresAt() != 0 {
		t.Fatalf("leases = %v", l)
	}
}
