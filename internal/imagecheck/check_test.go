package imagecheck

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
)

func runner(out string, err error) Runner {
	return func(_ *syscall.Credential, args ...string) ([]byte, error) { return []byte(out), err }
}

func TestCheckAcceptsWhatItIsDeclaredToBe(t *testing.T) {
	for name, tc := range map[string]struct{ format, out string }{
		"qcow2": {"qcow2", `{"format":"qcow2","virtual-size":1073741824}`},
		"raw":   {"raw", `{"format":"raw","virtual-size":1024}`},
	} {
		if err := Check(runner(tc.out, nil), "/x", tc.format, 0); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestCheckRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		format, out, want string
		max               uint64
	}{
		"backing file":       {"qcow2", `{"format":"qcow2","backing-filename":"/etc/shadow"}`, "backing file", 0},
		"full backing":       {"qcow2", `{"format":"qcow2","full-backing-filename":"/etc/shadow"}`, "backing file", 0},
		"data file":          {"qcow2", `{"format":"qcow2","format-specific":{"type":"qcow2","data":{"data-file":"/dev/sda"}}}`, "external data file", 0},
		"raw that is qcow2":  {"raw", `{"format":"qcow2"}`, "declared raw but the content is qcow2", 0},
		"qcow2 that is raw":  {"qcow2", `{"format":"raw"}`, "declared qcow2", 0},
		"another format":     {"qcow2", `{"format":"vmdk"}`, "content is vmdk", 0},
		"too big":            {"raw", `{"format":"raw","virtual-size":2000}`, "limit", 1000},
		"garbage":            {"raw", `not json`, "no usable answer", 0},
		"format not offered": {"vmdk", `{}`, "not accepted", 0},
	} {
		err := Check(runner(tc.out, nil), "/x", tc.format, tc.max)
		if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestCheckPassesOnWhatQemuImgSaid(t *testing.T) {
	err := Check(runner("", errors.New("boom")), "/x", "raw", 0)
	if !errors.Is(err, ErrRefused) {
		t.Fatalf("a failing qemu-img must refuse: %v", err)
	}
}

func TestCheckISOLooksAtTheHeader(t *testing.T) {
	dir := t.TempDir()
	iso := filepath.Join(dir, "a.iso")
	data := make([]byte, 0x8001+5)
	copy(data[0x8001:], "CD001")
	if err := os.WriteFile(iso, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Check(runner(`{"format":"raw"}`, nil), iso, "iso", 0); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(dir, "b.iso")
	if err := os.WriteFile(bad, []byte("short"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Check(runner(`{"format":"raw"}`, nil), bad, "iso", 0); !errors.Is(err, ErrRefused) {
		t.Fatalf("not an ISO: %v", err)
	}
	if err := Check(runner(`{"format":"qcow2"}`, nil), iso, "iso", 0); !errors.Is(err, ErrRefused) {
		t.Fatalf("an ISO header on a qcow2: %v", err)
	}
	if err := Check(runner(`{}`, nil), filepath.Join(dir, "none"), "iso", 0); err == nil {
		t.Fatal("a missing file must fail")
	}
}

func TestBackingSaysWhatAnOverlayIsBasedOn(t *testing.T) {
	run := func(out string, err error) Runner {
		return func(_ *syscall.Credential, args ...string) ([]byte, error) { return []byte(out), err }
	}
	file, format, err := Backing(run(`{"format":"qcow2","full-backing-filename":"/p/base.qcow2","backing-filename":"base.qcow2","backing-filename-format":"raw"}`, nil), "/p/o.qcow2")
	if err != nil || file != "/p/base.qcow2" || format != "raw" {
		t.Fatalf("Backing = %q %q %v", file, format, err)
	}
	// Only the relative name: still reported.
	if file, _, _ := Backing(run(`{"format":"qcow2","backing-filename":"base.qcow2"}`, nil), "/p/o.qcow2"); file != "base.qcow2" {
		t.Fatalf("relative name = %q", file)
	}
	if file, _, err := Backing(run(`{"format":"qcow2"}`, nil), "/p/o.qcow2"); err != nil || file != "" {
		t.Fatalf("no backing file: %q %v", file, err)
	}
	if _, _, err := Backing(run(`not json`, nil), "/p/o.qcow2"); err == nil {
		t.Fatal("bad output accepted")
	}
	if _, _, err := Backing(run(``, errors.New("exit 1")), "/p/o.qcow2"); err == nil {
		t.Fatal("a qemu-img failure was swallowed")
	}
}

func TestLinksSaysWhatTheHeaderOpens(t *testing.T) {
	b, d, err := Links(runner(`{"format":"qcow2","format-specific":{"type":"qcow2","data":{"data-file":"/dev/sda"}}}`, nil), "/p/a.qcow2")
	if err != nil || b != "" || d != "/dev/sda" {
		t.Fatalf("data file: %q %q %v", b, d, err)
	}
	b, d, err = Links(runner(`{"format":"qcow2","full-backing-filename":"/dev/sda","backing-filename":"/dev/sda"}`, nil), "/p/a.qcow2")
	if err != nil || b != "/dev/sda" || d != "" {
		t.Fatalf("backing file: %q %q %v", b, d, err)
	}
	// A relative backing file is resolved against the image's directory.
	b, d, err = Links(runner(`{"format":"qcow2","backing-filename":"base.qcow2"}`, nil), "/p/a.qcow2")
	if err != nil || b != "/p/base.qcow2" || d != "" {
		t.Fatalf("relative: %q %q %v", b, d, err)
	}
	// QEMU opens a relative data file from its working directory, which is not known here.
	for _, name := range []string{"d.raw", "./d.raw", "sub/d.raw", "nbd:d.raw"} {
		_, _, err := Links(runner(`{"format":"qcow2","format-specific":{"data":{"data-file":"`+name+`"}}}`, nil), "/p/a.qcow2")
		if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "absolute path") {
			t.Errorf("data file %s: want a refusal that asks for an absolute path, got %v", name, err)
		}
	}
	// A colon before the first slash makes a protocol of the name; later it is part of a file name.
	for name, want := range map[string]string{
		"nbd:base": "", "file:base.qcow2": "", "nbd://host/base": "", "json:{}": "",
		"/p/x:y.qcow2": "/p/x:y.qcow2", "sub/x:y.qcow2": "/p/sub/x:y.qcow2", "./x:y.qcow2": "/p/x:y.qcow2",
	} {
		b, _, err := Links(runner(`{"format":"qcow2","full-backing-filename":"`+name+`"}`, nil), "/p/a.qcow2")
		if want == "" && !errors.Is(err, ErrRefused) || want != "" && (err != nil || b != want) {
			t.Errorf("backing file %s = %q, %v; want %q", name, b, err, want)
		}
	}
	if b, d, err := Links(runner(`{"format":"qcow2"}`, nil), "/p/a.qcow2"); err != nil || b != "" || d != "" {
		t.Fatalf("no links: %q %q %v", b, d, err)
	}
	// Only a qcow2 has a data file: a raw image is read as it is.
	if _, d, err := Links(runner(`{"format":"raw","format-specific":{"data":{"data-file":"/dev/sda"}}}`, nil), "/p/a.img"); err != nil || d != "" {
		t.Fatalf("raw: %q %v", d, err)
	}
	if _, _, err := Links(runner(``, errors.New("exit 1")), "/p/a.qcow2"); err == nil {
		t.Fatal("a qemu-img failure was swallowed")
	}
	if _, _, err := Links(runner(`not json`, nil), "/p/a.qcow2"); err == nil {
		t.Fatal("bad output accepted")
	}
}

// On an NFS export with root_squash root may not read an image that only its owner may.
func TestAnImageRootMayNotReadIsReadAsItsOwner(t *testing.T) {
	dir := t.TempDir()
	closed, open := filepath.Join(dir, "closed"), filepath.Join(dir, "open")
	for path, mode := range map[string]os.FileMode{closed: 0, open: 0o600} {
		if err := os.WriteFile(path, nil, mode); err != nil {
			t.Fatal(err)
		}
	}
	if os.Geteuid() == 0 {
		t.Skip("root may open any file here")
	}
	t.Cleanup(func() { geteuid = os.Geteuid })

	owner := &syscall.Credential{Uid: uint32(os.Getuid()), Gid: uint32(os.Getgid())}
	denied := errors.New("denied")
	for name, tc := range map[string]struct {
		path      string
		euid      int
		ownerErr  error
		wantCreds []*syscall.Credential
		wantErr   bool
	}{
		"read as its owner":        {closed, 0, nil, []*syscall.Credential{nil, owner}, false},
		"the owner fails too":      {closed, 0, denied, []*syscall.Credential{nil, owner}, true},
		"the agent is not root":    {closed, 1000, nil, []*syscall.Credential{nil}, true},
		"not a permission failure": {open, 0, nil, []*syscall.Credential{nil}, true},
		"a missing file":           {filepath.Join(dir, "none"), 0, nil, []*syscall.Credential{nil}, true},
		"a file that root owns":    {"/etc/shadow", 0, nil, []*syscall.Credential{nil}, true},
	} {
		geteuid = func() int { return tc.euid }
		var creds []*syscall.Credential
		var calls [][]string
		run := func(as *syscall.Credential, args ...string) ([]byte, error) {
			creds, calls = append(creds, as), append(calls, args)
			if as == nil {
				return nil, denied
			}
			return []byte(`{"format":"qcow2","full-backing-filename":"/p/base"}`), tc.ownerErr
		}
		backing, _, err := Links(run, tc.path)
		if (err != nil) != tc.wantErr || !reflect.DeepEqual(creds, tc.wantCreds) {
			t.Errorf("%s: %v, run as %v", name, err, creds)
		}
		if err == nil && backing != "/p/base" {
			t.Errorf("%s: the answer of the second run is lost: %q", name, backing)
		}
		if len(calls) == 2 && !reflect.DeepEqual(calls[0], calls[1]) {
			t.Errorf("%s: another command the second time: %v", name, calls)
		}
	}

	// What the owner reads is still judged.
	geteuid = func() int { return 0 }
	err := Check(func(as *syscall.Credential, _ ...string) ([]byte, error) {
		if as == nil {
			return nil, denied
		}
		return []byte(`{"format":"qcow2","backing-filename":"/etc/shadow"}`), nil
	}, closed, "qcow2", 0)
	if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "backing file") {
		t.Errorf("Check of an image read as its owner: %v", err)
	}
}

// The kernel follows a link before a "..", so a name is only cleaned when that leads to the same place.
func TestLinksRefusesADotDotThatALinkRedirects(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p := func(name string) string { return filepath.Join(dir, name) }
	for _, d := range []string{"pool/sub", "base", "other/deep"} {
		if err := os.MkdirAll(p(d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"base/img", "pool/img", "other/img"} {
		if err := os.WriteFile(p(f), []byte(f), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range map[string]string{
		"pool/link": p("other/deep"), "poollink": p("pool"), "pool/same": p("other/same"),
	} {
		if err := os.Symlink(target, p(link)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(p("other/same"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if real, err := filepath.EvalSymlinks(dir + "/pool/link/../img"); err != nil || real != p("other/img") {
		t.Fatalf("EvalSymlinks goes up before it follows the link: %q %v", real, err)
	}
	for _, tc := range []struct{ image, name, want string }{ // want "": refused
		{"pool/a", "../base/img", p("base/img")},
		{"pool/a", "sub/../img", p("pool/img")},
		{"pool/a", dir + "/pool/../base/img", p("base/img")},
		{"pool/a", "./img", p("pool/img")},
		{"poollink/a", "img", p("poollink/img")}, // the pool's own path stays as it is written
		{"poollink/a", "sub/../img", p("poollink/img")},
		{"pool/a", "link/../img", ""},
		{"pool/a", dir + "/pool/link/../img", ""},
		{"pool/a", "link/../same", ""}, // the same file, but in another directory
		{"poollink/a", "../base/img", p("base/img")},
		{"pool/link/a", "../img", ""},
		{"pool/a", "none/../img", ""},
		{"pool/a", "sub/..", ""},
	} {
		for field, out := range map[string]string{
			"backing": `{"format":"qcow2","full-backing-filename":"` + tc.name + `"}`,
			"data":    `{"format":"qcow2","format-specific":{"data":{"data-file":"` + tc.name + `"}}}`,
		} {
			if field == "data" && !filepath.IsAbs(tc.name) {
				continue // refused whatever it leads to
			}
			b, d, err := Links(runner(out, nil), p(tc.image))
			if tc.want == "" && !errors.Is(err, ErrRefused) || tc.want != "" && (err != nil || b+d != tc.want) {
				t.Errorf("%s file %s of %s = %q, %v; want %q", field, tc.name, tc.image, b+d, err, tc.want)
			}
		}
	}
}
