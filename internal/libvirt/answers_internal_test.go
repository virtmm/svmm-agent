package libvirt

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/virtmm/svmm-agent/internal/domainxml"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

// hungConn has the pool "nfs" at /nfs, and fails the test when libvirt is asked to open a file of it.
type hungConn struct {
	Conn
	t *testing.T
}

type hungPool struct{ StoragePool }

func (hungPool) TargetPath() (string, error) { return "/nfs", nil }
func (hungPool) Free() error                 { return nil }

func (hungConn) IsAlive() (bool, error)           { return true, nil }
func (hungConn) GetCapabilities() (string, error) { return "<capabilities/>", nil }
func (hungConn) LookupDomainByName(string) (Domain, error) {
	return nil, errors.New("no such VM")
}
func (c hungConn) CreateVolume(pool, _, _ string, _ uint64) (string, error) {
	c.t.Errorf("libvirt was asked for a new volume in %s", pool)
	return "", errors.New("hung")
}
func (hungConn) LookupPool(string) (StoragePool, error) { return hungPool{}, nil }
func (c hungConn) VolumeAt(path string) (VolumeRef, error) {
	c.t.Errorf("libvirt was asked about %s", path)
	return VolumeRef{}, errors.New("hung")
}
func (c hungConn) ListVolumes(pool string, _ int) ([]VolumeInfo, bool, error) {
	c.t.Errorf("libvirt was asked for the volumes of %s", pool)
	return nil, false, errors.New("hung")
}

func hungHypervisor(t *testing.T) (*Hypervisor, *atomic.Int32) {
	t.Helper()
	back, calls := make(chan struct{}), &atomic.Int32{}
	t.Cleanup(func() { close(back) })
	h := New("test:///", nil)
	h.findTool = func(string) (string, error) { return "/bin/false", nil }
	h.statfs = func(string) error { calls.Add(1); <-back; return nil }
	return h, calls
}

func TestHungStorageNeverReachesLibvirt(t *testing.T) {
	h, _ := hungHypervisor(t)
	c := hungConn{t: t}
	h.conn = c
	add := func(cmd *agentv1.ChangeDiskCommand) func(context.Context) error {
		return func(ctx context.Context) error { return h.addDisk(ctx, c, nil, cmd, nil) }
	}
	for name, run := range map[string]func(context.Context) error{
		"path":            add(&agentv1.ChangeDiskCommand{Path: "/nfs/a.qcow2"}),
		"pool and volume": add(&agentv1.ChangeDiskCommand{Pool: "nfs", Volume: "a.qcow2"}),
		"new volume":      add(&agentv1.ChangeDiskCommand{Pool: "nfs", Volume: "a.qcow2", SizeBytes: 1 << 20}),
		"new VM with a new disk": func(ctx context.Context) error {
			_, err := h.CreateVM(ctx, &agentv1.VmSpec{
				Name: "fresh", MemoryBytes: 1 << 30, Vcpus: 1,
				Disk:   &agentv1.VmSpec_Disk{Kind: agentv1.VmSpec_Disk_KIND_NEW_QCOW2, SizeBytes: 5 << 30, Pool: "nfs"},
				Source: &agentv1.VmSpec_InstallSource{Kind: agentv1.VmSpec_InstallSource_KIND_NONE},
			}, false)
			return err
		},
		"volume in a definition": func(ctx context.Context) error {
			return h.checkDomainDisks(ctx, c, `<domain><devices><disk type="volume"><source pool="nfs" volume="a.qcow2"/></disk></devices></domain>`)
		},
	} {
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		err := run(ctx)
		cancel()
		if !errors.Is(err, errNoAnswer) || errors.Is(err, domainxml.ErrInvalidSpec) || !strings.Contains(err.Error(), "/nfs") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestAskingAgainWaitsForTheSameCall(t *testing.T) {
	h, calls := hungHypervisor(t)
	defer func(d time.Duration) { infoTimeout = d }(infoTimeout)
	infoTimeout = 20 * time.Millisecond
	for range 3 {
		if err := h.answers(t.Context(), "/nfs/a"); !errors.Is(err, errNoAnswer) {
			t.Fatal(err)
		}
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("%d calls wait, want 1", n)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := h.answers(ctx, "/nfs/a"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: %v", err)
	}
}

func TestHungStorageHoldsAFewThreads(t *testing.T) {
	h, calls := hungHypervisor(t)
	hung := h.statfs
	h.statfs = func(p string) error {
		if strings.HasPrefix(p, "/nfs/") {
			return hung(p)
		}
		return nil
	}
	defer func(d time.Duration) { infoTimeout = d }(infoTimeout)
	infoTimeout = 5 * time.Millisecond
	for i := range maxLate + 5 {
		if err := h.answers(t.Context(), fmt.Sprintf("/nfs/%d", i)); !errors.Is(err, errNoAnswer) {
			t.Fatal(err)
		}
	}
	if n := calls.Load(); n != maxLate {
		t.Fatalf("%d calls wait, want %d", n, maxLate)
	}
	infoTimeout = 10 * time.Second
	if err := h.answers(t.Context(), "/srv/a"); err != nil {
		t.Fatalf("storage that works: %v", err)
	}
}

func TestAnAnswerAfterTheTimeIsNone(t *testing.T) {
	h := New("test:///", nil)
	answered := &question{done: make(chan struct{})}
	close(answered.done)
	h.asking["/srv/a"] = answered
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	for range 200 { // both channels are ready, and select takes either
		if err := h.answers(ctx, "/srv/a"); !errors.Is(err, errNoAnswer) {
			t.Fatal(err)
		}
	}
}

func TestAMissingFileAsksItsDirectory(t *testing.T) {
	h := New("test:///", nil)
	var asked []string
	h.statfs = func(p string) error { asked = append(asked, p); return fs.ErrNotExist }
	if err := h.answers(t.Context(), "/nfs/new"); err != nil {
		t.Fatal(err)
	}
	if strings.Join(asked, " ") != "/nfs/new /nfs" {
		t.Fatalf("asked %v", asked)
	}
	if len(h.asking) != 0 {
		t.Fatalf("left over: %v", h.asking)
	}
	h.statfs = statfs
	if err := h.answers(t.Context(), filepath.Join(t.TempDir(), "none")); err != nil {
		t.Fatal(err)
	}
}

func TestAPoolAsksItsLinksAndDirectories(t *testing.T) {
	dir := t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.WriteFile(filepath.Join(dir, "a.img"), nil, 0o600))
	must(os.Mkdir(filepath.Join(dir, "b"), 0o700))
	must(os.Symlink("/nowhere", filepath.Join(dir, "c-broken")))
	must(os.Symlink("/nfs/x.img", filepath.Join(dir, "d-hung")))
	must(os.Symlink("/nfs/y.img", filepath.Join(dir, "e-hung")))
	h, calls := hungHypervisor(t)
	hung := h.statfs
	var mu sync.Mutex
	var asked []string
	h.statfs = func(p string) error {
		mu.Lock()
		asked = append(asked, strings.TrimPrefix(p, dir))
		mu.Unlock()
		if strings.HasSuffix(p, "-hung") {
			return hung(p)
		}
		return statfs(p)
	}
	defer func(d time.Duration) { infoTimeout = d }(infoTimeout)
	infoTimeout = 50 * time.Millisecond
	pool := PoolInfo{XML: `<pool type="dir"><target><path>` + dir + `</path></target></pool>`}
	err := h.listedPoolAnswers(t.Context(), pool)
	if !errors.Is(err, errNoAnswer) || !strings.Contains(err.Error(), "d-hung") || calls.Load() != 1 {
		t.Errorf("err = %v, %d calls wait", err, calls.Load())
	}
	mu.Lock()
	// The broken link is no error; as its target is missing, its directory is asked too.
	if want := []string{"", "/b", "/c-broken", "", "/d-hung"}; !slices.Equal(asked, want) {
		t.Errorf("asked %q, want %q", asked, want)
	}
	asked = nil
	mu.Unlock()
	// A directory that gives no answer is not read.
	h.statfs = hung
	if err := h.dirAnswers(t.Context(), filepath.Join(dir, "b")); !errors.Is(err, errNoAnswer) {
		t.Error(err)
	}
}

func TestMayHold(t *testing.T) {
	dir := func(typ, target string) string {
		return `<pool type="` + typ + `"><target><path>` + target + `</path></target></pool>`
	}
	for _, c := range []struct {
		pool, path string
		want       bool
	}{
		{dir("dir", "/srv/a"), "/srv/a/x.img", true},
		{dir("dir", "/srv/a/"), "/srv/a/x.img", true},
		{dir("netfs", "/srv/b"), "/srv/a/x.img", false},
		{dir("dir", "/srv"), "/srv/a/x.img", false},
		{dir("vstorage", "/vstorage/a"), "/vstorage/a/x.img", true},
		{dir("logical", "/dev/vg"), "/dev/vg/lv", true},
		{dir("iscsi", "/dev/disk/by-path"), "/dev/sdb", true},
		{dir("logical", "/dev/vg"), "/srv/a/x.img", false},
	} {
		if got := mayHold(c.pool, c.path); got != c.want {
			t.Errorf("%s in %s: %v", c.path, c.pool, got)
		}
	}
}
