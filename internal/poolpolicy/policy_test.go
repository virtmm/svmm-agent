package poolpolicy

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNewRefusesBadRoots(t *testing.T) {
	good := []string{"/var/lib/svmm-agent/pools", "/var/lab", "/mnt/svmm", "/var/lib/libvirt/images", "/srv/pools"}
	for _, r := range good {
		if _, err := New([]string{r}); err != nil {
			t.Errorf("root %q refused: %v", r, err)
		}
	}
	bad := []string{
		"", "relative/pools", "/", "/etc", "/etc/pools", "/etc/svmm-agent", "/usr/local", "/boot", "/root",
		"/proc", "/sys", "/dev", "/run", "/bin", "/lib64",
		// a parent of something that must never be a pool: the pool would contain it
		"/var", "/var/lib", "/var/lib/libvirt",
		// the server's data
		"/var/lib/svmm", "/var/lib/svmm/pools",
		// not clean
		"/srv//pools", "/srv/../etc", "/srv/pools/", "/srv/./pools",
	}
	for _, r := range bad {
		if _, err := New([]string{r}); err == nil {
			t.Errorf("root %q was accepted", r)
		}
	}
	if _, err := New(nil); err == nil {
		t.Error("no roots was accepted")
	}
}

func TestTargetOfAPoolIsItsRootAndName(t *testing.T) {
	p, err := New([]string{"/srv/pools", "/var/lab"})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := p.Target("images"); got != "/srv/pools/images" {
		t.Fatalf("Target = %q", got)
	}
}

func TestCheckTarget(t *testing.T) {
	p, err := New([]string{"/srv/pools", "/var/lab"})
	if err != nil {
		t.Fatal(err)
	}
	ok := []struct{ name, target string }{
		{"images", "/srv/pools/images"},
		{"ISO", "/srv/pools/ISO"},
		{"nas-nfs_2", "/var/lab/nas-nfs_2"},
	}
	for _, c := range ok {
		if err := p.CheckTarget(c.name, c.target); err != nil {
			t.Errorf("%q at %q refused: %v", c.name, c.target, err)
		}
	}
	bad := []struct{ name, target, why string }{
		{"etc", "/etc", "outside the roots"},
		{"images", "/srv/pools", "the root itself"},
		{"images", "/srv/pools/images/sub", "below the pool directory"},
		{"images", "/srv/pools/other", "the directory is the pool's name"},
		{"images", "/srv/poolsx/images", "a root with a longer name"},
		{"images", "/srv/pools/../etc/images", "not clean"},
		{"images", "/srv/pools//images", "not clean"},
		{"images", "srv/pools/images", "relative"},
		{"", "/srv/pools/", "no name"},
		{"..", "/srv/pools/..", "dot dot"},
		{"a/b", "/srv/pools/a/b", "a slash in the name"},
		{".hidden", "/srv/pools/.hidden", "a leading dot"},
		{"-x", "/srv/pools/-x", "a leading dash"},
		{"a b", "/srv/pools/a b", "a space"},
		{strings.Repeat("a", 65), "/srv/pools/" + strings.Repeat("a", 65), "too long"},
	}
	for _, c := range bad {
		if err := p.CheckTarget(c.name, c.target); err == nil {
			t.Errorf("%q at %q was accepted (%s)", c.name, c.target, c.why)
		}
	}
}

func TestCheckTargetRefusesASymlinkAndARootThatLeadsToADeniedPlace(t *testing.T) {
	tmp := t.TempDir()
	secret := filepath.Join(tmp, "secret")
	root := filepath.Join(tmp, "pools")
	for _, d := range []string{secret, root} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	p, err := newPolicy([]string{root}, []string{secret})
	if err != nil {
		t.Fatal(err)
	}

	// the pool's directory is a link to a place outside
	if err := os.Symlink(secret, filepath.Join(root, "evil")); err != nil {
		t.Fatal(err)
	}
	if err := p.CheckTarget("evil", filepath.Join(root, "evil")); err == nil {
		t.Error("a symbolic link as the pool directory was accepted")
	}
	// a real directory, or none yet, is fine
	if err := os.Mkdir(filepath.Join(root, "real"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"real", "new"} {
		if err := p.CheckTarget(name, filepath.Join(root, name)); err != nil {
			t.Errorf("%s refused: %v", name, err)
		}
	}

	// a root that is a link to a denied place
	link := filepath.Join(tmp, "linkroot")
	if err := os.Symlink(secret, link); err != nil {
		t.Fatal(err)
	}
	p2, err := newPolicy([]string{link}, []string{secret})
	if err != nil {
		t.Fatal(err)
	}
	if err := p2.CheckTarget("x", filepath.Join(link, "x")); err == nil {
		t.Error("a root that leads to a denied directory was accepted")
	}
}

func TestInPool(t *testing.T) {
	tmp := t.TempDir()
	pool := filepath.Join(tmp, "pool")
	outside := filepath.Join(tmp, "outside")
	evil := filepath.Join(tmp, "pool-evil")
	for _, d := range []string{pool, outside, evil} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(path string) string {
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	inside := write(filepath.Join(pool, "disk.qcow2"))
	secret := write(filepath.Join(outside, "shadow"))
	sibling := write(filepath.Join(evil, "disk.qcow2"))
	mustLink := func(target, link string) string {
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		return link
	}
	toSecret := mustLink(secret, filepath.Join(pool, "innocent.qcow2"))
	toInside := mustLink(inside, filepath.Join(pool, "alias.qcow2"))
	viaDir := mustLink(outside, filepath.Join(pool, "dir"))

	ok := []string{inside, toInside, filepath.Join(pool, "not-yet.qcow2")}
	for _, v := range ok {
		if err := InPool(pool, v); err != nil {
			t.Errorf("%s refused: %v", v, err)
		}
	}
	bad := map[string]string{
		secret:                          "a file outside",
		toSecret:                        "a link to a file outside",
		filepath.Join(viaDir, "shadow"): "a file reached through a link to a directory",
		sibling:                         "a directory whose name starts like the pool's",
		pool:                            "the pool directory itself",
		filepath.Join(outside, "ghost"): "a file outside that does not exist",
		filepath.Join(viaDir, "ghost"):  "a file that does not exist yet, below a link to a directory outside",
		mustLink(filepath.Join(outside, "later"), filepath.Join(pool, "dangling.qcow2")): "a link to a file outside that does not exist",
		filepath.Join(pool, "..", "etc"):                                                 "a way up",
		"":                                                                               "an empty path",
	}
	for v, why := range bad {
		if err := InPool(pool, v); err == nil {
			t.Errorf("%q was accepted (%s)", v, why)
		}
	}
}

func TestOutsideSaysWhichPoolsAreNotUnderARoot(t *testing.T) {
	p, err := New([]string{"/srv/pools", "/data"})
	if err != nil {
		t.Fatal(err)
	}
	for dir, want := range map[string]bool{
		"/srv/pools/ISO": false, "/data/images": false, "/srv/pools/ISO/": false,
		"/mnt/svmm-nfs": true, "/srv/pools": true, "/srv/pools/a/b": true, "/var/lib/libvirt/images": true, "": false,
	} {
		if got := p.Outside(dir); got != want {
			t.Errorf("Outside(%q) = %v, want %v", dir, got, want)
		}
	}
}

// The kernel follows a link before a "..": the path is judged by the file it opens.
func TestInPoolFollowsLinksBeforeDotDot(t *testing.T) {
	tmp := t.TempDir()
	for _, d := range []string{"pool/sub", "outside/deep"} {
		if err := os.MkdirAll(filepath.Join(tmp, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"pool/disk", "outside/disk"} {
		if err := os.WriteFile(filepath.Join(tmp, f), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range map[string]string{"pool/link": "outside/deep", "poollink": "pool", "up": "pool/sub"} {
		if err := os.Symlink(filepath.Join(tmp, target), filepath.Join(tmp, link)); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		pool, volume string
		ok           bool
	}{
		{"/pool", "/pool/sub/../disk", true},
		{"/poollink", "/poollink/disk", true},
		{"/poollink", "/poollink/new", true},
		{"/up/..", "/up/../disk", true}, // a pool whose own path goes up from a link
		{"/pool", "/pool/link/../disk", false},
		{"/pool", "/pool/link/../new", false},
		{"/pool", "/pool/none/../disk", false},
	} {
		if err := InPool(tmp+tc.pool, tmp+tc.volume); (err == nil) != tc.ok {
			t.Errorf("InPool(%s, %s) = %v, want ok %v", tc.pool, tc.volume, err, tc.ok)
		}
	}
}
