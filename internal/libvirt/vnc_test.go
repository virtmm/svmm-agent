package libvirt_test

import (
	"context"
	"errors"
	"testing"

	"github.com/virtmm/svmm-agent/internal/hypervisor"
	"github.com/virtmm/svmm-agent/internal/libvirt"
	lv "libvirt.org/go/libvirt"
)

func domainXML(graphics string) string {
	return `<domain type="kvm"><name>x</name><devices>` + graphics + `</devices></domain>`
}

func TestVNCEndpoint(t *testing.T) {
	good := map[string]struct {
		xml           string
		network, addr string
	}{
		"loopback port": {
			`<graphics type="vnc" port="5901" autoport="yes" listen="127.0.0.1"><listen type="address" address="127.0.0.1"/></graphics>`,
			"tcp", "127.0.0.1:5901"},
		"listen element only": {
			`<graphics type="vnc" port="5902"><listen type="address" address="::1"/></graphics>`,
			"tcp", "[::1]:5902"},
		"localhost": {
			`<graphics type="vnc" port="5903" listen="localhost"/>`,
			"tcp", "localhost:5903"},
		"socket attribute": {
			`<graphics type="vnc" socket="/var/lib/libvirt/qemu/domain-1-x/vnc.sock"><listen type="socket" socket="/var/lib/libvirt/qemu/domain-1-x/vnc.sock"/></graphics>`,
			"unix", "/var/lib/libvirt/qemu/domain-1-x/vnc.sock"},
		"socket in listen": {
			`<graphics type="vnc"><listen type="socket" socket="/run/vnc.sock"/></graphics>`,
			"unix", "/run/vnc.sock"},
		"vnc after spice": {
			`<graphics type="spice" port="5900" listen="127.0.0.1"/><graphics type="vnc" port="5905" listen="127.0.0.1"/>`,
			"tcp", "127.0.0.1:5905"},
	}
	for name, tc := range good {
		ep, err := libvirt.VNCEndpoint(domainXML(tc.xml))
		if err != nil || ep.Network != tc.network || ep.Address != tc.addr {
			t.Errorf("%s: got %+v, %v; want %s %s", name, ep, err, tc.network, tc.addr)
		}
	}

	refused := map[string]string{
		"all interfaces":  `<graphics type="vnc" port="5900" listen="0.0.0.0"/>`,
		"public address":  `<graphics type="vnc" port="5900"><listen type="address" address="192.0.2.5"/></graphics>`,
		"no listen":       `<graphics type="vnc" port="5900"/>`,
		"unallocated":     `<graphics type="vnc" port="-1" autoport="yes" listen="127.0.0.1"/>`,
		"relative socket": `<graphics type="vnc" socket="vnc.sock"/>`,
		"dotdot socket":   `<graphics type="vnc" socket="/run/../etc/x.sock"/>`,
		"spice only":      `<graphics type="spice" port="5900" listen="127.0.0.1"/>`,
		"no graphics":     ``,
	}
	for name, g := range refused {
		if _, err := libvirt.VNCEndpoint(domainXML(g)); !errors.Is(err, hypervisor.ErrNoConsole) {
			t.Errorf("%s: err = %v, want ErrNoConsole", name, err)
		}
	}

	if _, err := libvirt.VNCEndpoint("not xml"); err == nil {
		t.Error("garbage XML accepted")
	}
}

func TestHypervisorVNCEndpoint(t *testing.T) {
	ctx := context.Background()

	// fakeDomain reports "<domain/>": no graphics.
	hv, _ := newHV(lv.DOMAIN_RUNNING)
	if _, err := hv.VNCEndpoint(ctx, "vm-1"); !errors.Is(err, hypervisor.ErrNoConsole) {
		t.Fatalf("session connection: %v", err)
	}

	sys := newSystemHV(lv.DOMAIN_RUNNING)
	if _, err := sys.VNCEndpoint(ctx, "vm-1"); !errors.Is(err, hypervisor.ErrNoConsole) {
		t.Fatalf("no VNC display: %v", err)
	}
	if _, err := sys.VNCEndpoint(ctx, "missing"); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Fatalf("missing VM: %v", err)
	}
	off := newSystemHV(lv.DOMAIN_SHUTOFF)
	if _, err := off.VNCEndpoint(ctx, "vm-1"); !errors.Is(err, hypervisor.ErrInvalidState) {
		t.Fatalf("shut off VM: %v", err)
	}
}
