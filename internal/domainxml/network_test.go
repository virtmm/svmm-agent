package domainxml_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/virtmm/svmm-agent/internal/domainxml"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

func TestBuildNetwork(t *testing.T) {
	nat := agentv1.CreateNetworkCommand_MODE_NAT
	iso := agentv1.CreateNetworkCommand_MODE_ISOLATED
	bridge := agentv1.CreateNetworkCommand_MODE_BRIDGE

	good := []struct {
		name string
		cmd  *agentv1.CreateNetworkCommand
		want []string
		not  []string
	}{
		{"nat with dhcp", &agentv1.CreateNetworkCommand{Name: "lab", Mode: nat, Address: "192.168.150.1/24", Dhcp: true},
			[]string{"<forward mode=\"nat\">", "address=\"192.168.150.1\"", "netmask=\"255.255.255.0\"",
				"start=\"192.168.150.2\"", "end=\"192.168.150.254\"", "<name>lab</name>"}, nil},
		{"isolated without dhcp", &agentv1.CreateNetworkCommand{Name: "iso", Mode: iso, Address: "10.9.0.1/16"},
			[]string{"netmask=\"255.255.0.0\""}, []string{"forward", "dhcp"}},
		{"host at the end of the network", &agentv1.CreateNetworkCommand{Name: "n", Mode: iso, Address: "10.1.2.254/24", Dhcp: true},
			[]string{"start=\"10.1.2.1\"", "end=\"10.1.2.253\""}, nil},
		{"named bridge", &agentv1.CreateNetworkCommand{Name: "n", Mode: nat, Bridge: "virbr9", Address: "10.0.0.1/24"},
			[]string{"name=\"virbr9\""}, nil},
		{"host bridge", &agentv1.CreateNetworkCommand{Name: "lan", Mode: bridge, Bridge: "br0"},
			[]string{"<forward mode=\"bridge\">", "name=\"br0\""}, []string{"<ip", "dhcp"}},
	}
	for _, tc := range good {
		t.Run(tc.name, func(t *testing.T) {
			xml, err := domainxml.BuildNetwork(tc.cmd)
			if err != nil {
				t.Fatal(err)
			}
			for _, w := range tc.want {
				if !strings.Contains(xml, w) {
					t.Errorf("missing %q in\n%s", w, xml)
				}
			}
			for _, n := range tc.not {
				if strings.Contains(xml, n) {
					t.Errorf("unexpected %q in\n%s", n, xml)
				}
			}
		})
	}

	bad := map[string]*agentv1.CreateNetworkCommand{
		"nil":                nil,
		"no name":            {Mode: nat, Address: "10.0.0.1/24"},
		"bad name":           {Name: "a b", Mode: nat, Address: "10.0.0.1/24"},
		"no mode":            {Name: "n", Address: "10.0.0.1/24"},
		"no address":         {Name: "n", Mode: nat},
		"ipv6":               {Name: "n", Mode: nat, Address: "fd00::1/64"},
		"not an address":     {Name: "n", Mode: nat, Address: "banana"},
		"prefix too small":   {Name: "n", Mode: nat, Address: "10.0.0.1/4"},
		"prefix too large":   {Name: "n", Mode: nat, Address: "10.0.0.1/30"},
		"host in the middle": {Name: "n", Mode: nat, Address: "10.0.0.7/24"},
		"long bridge name":   {Name: "n", Mode: nat, Bridge: "a-very-long-bridge-name", Address: "10.0.0.1/24"},
		"bridge without it":  {Name: "n", Mode: bridge},
		"bridge with dhcp":   {Name: "n", Mode: bridge, Bridge: "br0", Dhcp: true},
		"bridge address":     {Name: "n", Mode: bridge, Bridge: "br0", Address: "10.0.0.1/24"},
	}
	for name, cmd := range bad {
		t.Run("rejects "+name, func(t *testing.T) {
			if _, err := domainxml.BuildNetwork(cmd); !errors.Is(err, domainxml.ErrInvalidSpec) {
				t.Fatalf("err = %v", err)
			}
		})
	}
}
