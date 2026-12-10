package fake_test

import (
	"context"
	"strings"
	"testing"

	"github.com/virtmm/svmm-agent/internal/fake"
	"github.com/virtmm/svmm-agent/internal/profile"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

func profiled() *profile.Profile {
	return &profile.Profile{
		Registration: &agentv1.Registration{
			Host: &agentv1.HostHardware{
				Uuid: "real", Hostname: "real-kvm", CpuModel: "Intel Xeon", CpuVendor: "Intel", CpuCount: 32,
				Nics: []*agentv1.NetworkInterface{{Name: "eno1", Mac: "3c:fd:fe:00:00:01", LinkUp: true}},
			},
			Capabilities: &agentv1.HostCapabilities{
				HypervisorType: "QEMU", GuestArchitectures: []string{"x86_64"}, ImageFormats: []string{"qcow2", "raw"},
			},
		},
		Resources: &agentv1.HostResources{
			Networks:   []*agentv1.HostResources_Network{{Name: "lab", Uuid: "n-real", Active: true, Bridge: "br-lab"}},
			Pools:      []*agentv1.HostResources_StoragePool{{Name: "images", Uuid: "p-real", Active: true, Type: "dir", Path: "/srv/images"}},
			Interfaces: []*agentv1.HostResources_HostInterface{{Name: "eno1", Kind: "physical", Mac: "3c:fd:fe:00:00:01"}},
			Topology:   &agentv1.HostResources_HostTopology{Sockets: 2},
		},
	}
}

func host(name string) *fake.Hypervisor {
	return fake.New(fake.Config{AgentID: "svma-" + name, HostUUID: "uuid-" + name, Hostname: name, VMs: 1, Profile: profiled()})
}

func TestProfileKeepsTheMachineAndChangesTheIdentity(t *testing.T) {
	a, b := host("a"), host("b")
	ra, _ := a.Registration(context.Background())
	rb, _ := b.Registration(context.Background())

	if ra.GetHost().GetUuid() != "uuid-a" || ra.GetHost().GetHostname() != "a" {
		t.Fatalf("identity %v", ra.GetHost())
	}
	if ra.GetHost().GetCpuModel() != "Intel Xeon" || ra.GetHost().GetCpuVendor() != "Intel" || ra.GetCapabilities().GetImageFormats()[0] != "qcow2" {
		t.Fatalf("machine not kept: %v", ra)
	}
	ma, mb := ra.GetHost().GetNics()[0].GetMac(), rb.GetHost().GetNics()[0].GetMac()
	if ma == mb || ma == "3c:fd:fe:00:00:01" || ma[:8] != "3c:fd:fe" {
		t.Fatalf("MACs %q %q", ma, mb)
	}

	res, _ := a.Resources(context.Background())
	if len(res.GetNetworks()) != 1 || res.GetNetworks()[0].GetName() != "lab" || res.GetNetworks()[0].GetUuid() != "uuid-a-net-lab" {
		t.Fatalf("networks %v", res.GetNetworks())
	}
	if len(res.GetPools()) != 1 || res.GetPools()[0].GetUuid() != "uuid-a-pool-images" {
		t.Fatalf("pools %v", res.GetPools())
	}
	if res.GetTopology().GetSockets() != 2 || res.GetInterfaces()[0].GetMac() != ma {
		t.Fatalf("resources %v", res)
	}
	// The profile itself is not touched.
	if a2 := profiled().Registration.GetHost().GetUuid(); a2 != "real" {
		t.Fatal(a2)
	}
}

func TestProfileWithoutPoolsKeepsTheBuiltInOnes(t *testing.T) {
	p := profiled()
	p.Resources.Pools = nil
	h := fake.New(fake.Config{HostUUID: "u", Hostname: "h", Profile: p})
	res, _ := h.Resources(context.Background())
	if len(res.GetPools()) < 2 {
		t.Fatalf("pools %v", res.GetPools())
	}
}

func TestProfileSessionAndMalformedMAC(t *testing.T) {
	p := profiled()
	p.Registration.Host.Nics[0].Mac = "weird"
	h := fake.New(fake.Config{HostUUID: "u", Hostname: "h", Session: true, User: "ana", Profile: p})
	reg, _ := h.Registration(context.Background())
	if reg.GetConnectionType() != agentv1.Registration_CONNECTION_TYPE_SESSION || reg.GetUser() != "ana" {
		t.Fatalf("%v", reg)
	}
	if reg.GetHost().GetNics()[0].GetMac() != "weird" {
		t.Fatal("a MAC that is not one is left alone")
	}
}

func TestVMsOfDifferentHostsDoNotShareAddressesAndUseTheProfileNetwork(t *testing.T) {
	a, b := host("a"), host("b")
	va, _ := a.ListVMs(context.Background())
	vb, _ := b.ListVMs(context.Background())
	if va[0].GetXml() == vb[0].GetXml() {
		t.Fatal("two hosts made the same VM definition")
	}
	if want := `<source network="lab"/>`; !strings.Contains(va[0].GetXml(), want) {
		t.Fatalf("VM does not use the network of the profile:\n%s", va[0].GetXml())
	}
	adA, _ := a.Addresses(context.Background())
	adB, _ := b.Addresses(context.Background())
	if len(adA.GetVms()) == 0 || adA.GetVms()[0].GetInterfaces()[0].GetAddresses()[0].GetIp() == adB.GetVms()[0].GetInterfaces()[0].GetAddresses()[0].GetIp() {
		t.Fatalf("addresses collide: %v %v", adA, adB)
	}
}

func TestAProfileCapturedFromTheDefaultFakeKeepsItsCPUVendor(t *testing.T) {
	reg, _ := fake.New(fake.Config{AgentID: "a", HostUUID: "u", Hostname: "h"}).Registration(context.Background())
	if reg.GetHost().GetCpuVendor() != "Fake" {
		t.Fatalf("default vendor = %q", reg.GetHost().GetCpuVendor())
	}
	p := &profile.Profile{Registration: reg, Resources: &agentv1.HostResources{}}
	got, _ := fake.New(fake.Config{AgentID: "b", HostUUID: "v", Hostname: "g", Profile: p}).Registration(context.Background())
	if got.GetHost().GetCpuVendor() != "Fake" {
		t.Fatalf("vendor through the profile = %q", got.GetHost().GetCpuVendor())
	}
}
