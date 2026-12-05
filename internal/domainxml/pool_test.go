package domainxml_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/virtmm/svmm-agent/internal/domainxml"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

func TestBuildPool(t *testing.T) {
	x, err := domainxml.BuildPool(&agentv1.CreatePoolCommand{Name: "p", Type: agentv1.CreatePoolCommand_TYPE_DIR, TargetPath: "/srv/p"})
	if err != nil || !strings.Contains(x, `type="dir"`) {
		t.Fatalf("dir = %q %v", x, err)
	}
	if _, err := domainxml.BuildPool(nil); !errors.Is(err, domainxml.ErrInvalidSpec) {
		t.Fatalf("nil = %v", err)
	}
}

func TestInPool(t *testing.T) {
	for path, want := range map[string]bool{"/srv/p/a.img": true, "/srv/p": false, "/srv/pp/a.img": false, "": false} {
		if got := domainxml.InPool("/srv/p/", path); got != want {
			t.Errorf("%q = %v", path, got)
		}
	}
	if domainxml.InPool("", "/a") {
		t.Fatal("empty target matches")
	}
}

func TestInterfaceHelpers(t *testing.T) {
	if m, err := domainxml.NormalizeMAC(" 52:54:00:AA:BB:CC "); err != nil || m != "52:54:00:aa:bb:cc" {
		t.Fatalf("normalize = %q %v", m, err)
	}
	for _, bad := range []string{"", "x", "01:00:5e:00:00:01", "52:54:00:aa:bb"} {
		if _, err := domainxml.NormalizeMAC(bad); !errors.Is(err, domainxml.ErrInvalidSpec) {
			t.Errorf("%q = %v", bad, err)
		}
	}
	mac := domainxml.RandomMAC()
	if _, err := domainxml.NormalizeMAC(mac); err != nil || !strings.HasPrefix(mac, "52:54:00:") {
		t.Fatalf("random = %q %v", mac, err)
	}
	if _, err := domainxml.BuildInterface(domainxml.Interface{Type: "user", MAC: mac, Model: "bad model"}); !errors.Is(err, domainxml.ErrInvalidSpec) {
		t.Fatalf("model = %v", err)
	}
}
