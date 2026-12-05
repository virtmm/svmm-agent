package domainxml_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/virtmm/svmm-agent/internal/domainxml"
)

func TestBuildDisk(t *testing.T) {
	x, err := domainxml.BuildDisk(domainxml.Disk{Path: "/v/a.qcow2", Dev: "vdb", Bus: "virtio", Format: "qcow2",
		Cache: "none", Discard: "unmap", IO: "native", ReadOnly: true, Shareable: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{`type="file"`, `file="/v/a.qcow2"`, `dev="vdb"`, `bus="virtio"`, `cache="none"`, `discard="unmap"`, `io="native"`, `<readonly>`, `<shareable>`} {
		if !strings.Contains(x, w) {
			t.Errorf("missing %s in %s", w, x)
		}
	}
	x, err = domainxml.BuildDisk(domainxml.Disk{Path: "/dev/sdb", Block: true, Dev: "sda", Bus: "sata", Format: "raw"})
	if err != nil || !strings.Contains(x, `type="block"`) || !strings.Contains(x, `dev="/dev/sdb"`) || strings.Contains(x, "readonly") {
		t.Fatalf("%v %s", err, x)
	}
}

func TestBuildDiskRejects(t *testing.T) {
	ok := domainxml.Disk{Path: "/a", Dev: "vdb", Bus: "virtio", Format: "raw"}
	for name, mut := range map[string]func(*domainxml.Disk){
		"relative": func(d *domainxml.Disk) { d.Path = "a" },
		"dev":      func(d *domainxml.Disk) { d.Dev = "x1" },
		"bus":      func(d *domainxml.Disk) { d.Bus = "ide" },
		"format":   func(d *domainxml.Disk) { d.Format = "a b" },
		"cache":    func(d *domainxml.Disk) { d.Cache = "x" },
		"discard":  func(d *domainxml.Disk) { d.Discard = "x" },
		"io":       func(d *domainxml.Disk) { d.IO = "x" },
	} {
		d := ok
		mut(&d)
		if _, err := domainxml.BuildDisk(d); !errors.Is(err, domainxml.ErrInvalidSpec) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestBuildFilesystem(t *testing.T) {
	x, err := domainxml.BuildFilesystem(domainxml.FilesystemShare{Dir: "/srv/x", Tag: "data", ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{`type="virtiofs"`, `<source dir="/srv/x">`, `<target dir="data">`, `<readonly>`} {
		if !strings.Contains(x, w) {
			t.Errorf("missing %s in %s", w, x)
		}
	}
	for _, s := range []domainxml.FilesystemShare{{Dir: "x", Tag: "a"}, {Dir: "/x", Tag: "a b"}, {Dir: "/x", Tag: ""}} {
		if _, err := domainxml.BuildFilesystem(s); !errors.Is(err, domainxml.ErrInvalidSpec) {
			t.Errorf("%v: %v", s, err)
		}
	}
}
