package libvirt_test

import (
	"context"
	"testing"

	"github.com/virtmm/svmm-agent/internal/libvirt"
	lv "libvirt.org/go/libvirt"
)

func gi(name, mac string, addrs ...libvirt.GuestAddress) libvirt.GuestInterface {
	return libvirt.GuestInterface{Name: name, MAC: mac, Addrs: addrs}
}

func TestAddressesMergeSourcesByTrust(t *testing.T) {
	hv, c := newHV(lv.DOMAIN_RUNNING)
	c.dom.guestAddrs = map[string][]libvirt.GuestInterface{
		libvirt.SourceAgent: {
			gi("lo", "00:00:00:00:00:00", libvirt.GuestAddress{IP: "127.0.0.1", Prefix: 8}),
			gi("eth0", "52:54:00:AA:00:01", libvirt.GuestAddress{IP: "192.168.122.5", Prefix: 24}, libvirt.GuestAddress{IP: "fe80::1", Prefix: 64, IPv6: true}),
		},
		libvirt.SourceLease: {gi("", "52:54:00:aa:00:01", libvirt.GuestAddress{IP: "192.168.122.5", Prefix: 24})},
		libvirt.SourceARP: {
			gi("", "52:54:00:aa:00:01", libvirt.GuestAddress{IP: "192.168.122.5"}, libvirt.GuestAddress{IP: "192.168.122.99"}),
		},
	}
	got, err := hv.Addresses(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got.GetVms()) != 1 || got.GetVms()[0].GetVmUuid() != "vm-1" || len(got.GetVms()[0].GetInterfaces()) != 1 {
		t.Fatalf("got %v", got)
	}
	ifc := got.GetVms()[0].GetInterfaces()[0]
	if ifc.GetMac() != "52:54:00:aa:00:01" || ifc.GetName() != "eth0" {
		t.Fatalf("interface = %v", ifc)
	}
	want := map[string]string{"192.168.122.5": "agent", "fe80::1": "agent", "192.168.122.99": "arp"}
	if len(ifc.GetAddresses()) != len(want) {
		t.Fatalf("addresses = %v", ifc.GetAddresses())
	}
	for _, a := range ifc.GetAddresses() {
		if want[a.GetIp()] != a.GetSource() {
			t.Fatalf("%s from %s, want %s", a.GetIp(), a.GetSource(), want[a.GetIp()])
		}
		if a.GetIp() == "fe80::1" && a.GetFamily() != "ipv6" {
			t.Fatalf("family = %s", a.GetFamily())
		}
	}
}

func TestAddressesSkipsStoppedVMsAndVMsWithoutAnAddress(t *testing.T) {
	hv, c := newHV(lv.DOMAIN_SHUTOFF)
	c.dom.guestAddrs = map[string][]libvirt.GuestInterface{
		libvirt.SourceLease: {gi("", "52:54:00:aa:00:01", libvirt.GuestAddress{IP: "192.168.122.5"})},
	}
	got, err := hv.Addresses(context.Background())
	if err != nil || len(got.GetVms()) != 0 {
		t.Fatalf("a stopped VM has no address: %v err=%v", got, err)
	}

	hv, _ = newHV(lv.DOMAIN_RUNNING) // every source fails
	got, err = hv.Addresses(context.Background())
	if err != nil || len(got.GetVms()) != 0 {
		t.Fatalf("no source answers: %v err=%v", got, err)
	}
}
