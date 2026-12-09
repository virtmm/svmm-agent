package libvirt_test

import (
	"context"
	"sync"
	"testing"
	"time"

	lv "libvirt.org/go/libvirt"

	"github.com/virtmm/svmm-agent/internal/libvirt"
	"github.com/virtmm/svmm-agent/internal/progress"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

// reporting returns a context that collects the progress of an operation.
func reporting() (context.Context, func() []progress.Update) {
	var (
		mu  sync.Mutex
		got []progress.Update
	)
	ctx := progress.WithReporter(context.Background(), func(u progress.Update) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, u)
	})
	return ctx, func() []progress.Update {
		mu.Lock()
		defer mu.Unlock()
		return append([]progress.Update(nil), got...)
	}
}

func steps(us []progress.Update) []string {
	var out []string
	for _, u := range us {
		out = append(out, u.Step)
	}
	return out
}

func TestCreateVMReportsItsSteps(t *testing.T) {
	hv, _ := newHV(lv.DOMAIN_SHUTOFF)
	ctx, updates := reporting()
	if _, err := hv.CreateVM(ctx, newSpec(), true); err != nil {
		t.Fatal(err)
	}
	got := updates()
	if want := []string{"disk", "define", "start"}; len(got) != 3 || got[0].Step != want[0] || got[1].Step != want[1] || got[2].Step != want[2] {
		t.Fatalf("steps = %v", steps(got))
	}
	if got[2].Index != 3 || got[2].Count != 3 {
		t.Fatalf("position = %d of %d", got[2].Index, got[2].Count)
	}

	// Without a disk to make and without starting: only defining is left.
	spec := newSpec()
	spec.Name = "bare"
	spec.Disk = &agentv1.VmSpec_Disk{Kind: agentv1.VmSpec_Disk_KIND_NONE}
	ctx, updates = reporting()
	hv2, _ := newHV(lv.DOMAIN_SHUTOFF)
	if _, err := hv2.CreateVM(ctx, spec, false); err != nil {
		t.Fatal(err)
	}
	if got := updates(); len(got) != 1 || got[0].Step != "define" || got[0].Count != 1 {
		t.Fatalf("steps = %v", steps(got))
	}
}

func TestDeleteVMReportsStopImagesAndRemoval(t *testing.T) {
	hv, c := newHV(lv.DOMAIN_RUNNING)
	c.dom.configXML = domainWith(diskXML("disk", "/images/a.qcow2", ""), diskXML("disk", "/images/b.qcow2", ""))
	ctx, updates := reporting()
	if _, err := hv.DeleteVM(ctx, "vm-1", true, nil); err != nil {
		t.Fatal(err)
	}
	got := updates()
	if len(got) != 4 || got[0].Step != "stop" || got[1].Step != "undefine" || got[3].Step != "storage" || got[3].Count != 4 {
		t.Fatalf("steps = %v %+v", steps(got), got)
	}
}

// copyingConn is a connection whose clone takes a while and whose target grows meanwhile.
type copyingConn struct {
	*fakeConn
	mu      sync.Mutex
	alloc   uint64
	started chan struct{}
	release chan struct{}
}

func (c *copyingConn) ListVolumes(pool string, _ int) ([]libvirt.VolumeInfo, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	vols := []libvirt.VolumeInfo{{Name: "a.qcow2", Path: "/pool/a.qcow2", Format: "qcow2", Capacity: 1000, Allocation: 800}}
	if c.alloc > 0 {
		vols = append(vols, libvirt.VolumeInfo{Name: "copy", Path: "/pool/copy", Capacity: 1000, Allocation: c.alloc})
	}
	return vols, false, nil
}

func (c *copyingConn) CloneVolume(_, _, _, _, _ string) (string, error) {
	c.mu.Lock()
	c.alloc = 200
	c.mu.Unlock()
	close(c.started)
	<-c.release
	return "/pool/copy", nil
}

func TestCloneReportsHowMuchHasBeenCopied(t *testing.T) {
	old := libvirt.CopyPollInterval
	libvirt.CopyPollInterval = 5 * time.Millisecond
	t.Cleanup(func() { libvirt.CopyPollInterval = old })

	conn := &copyingConn{fakeConn: &fakeConn{dom: fakeDomain{uuid: "vm-1", name: "linux-vm", state: lv.DOMAIN_SHUTOFF}}, started: make(chan struct{}), release: make(chan struct{})}
	hv, _ := newHVWith(conn)
	ctx, updates := reporting()

	done := make(chan error, 1)
	go func() {
		_, err := hv.ChangeVolume(ctx, &agentv1.ChangeVolumeCommand{Op: agentv1.ChangeVolumeCommand_OP_CLONE, Pool: "default", Name: "a.qcow2", NewName: "copy"})
		done <- err
	}()
	<-conn.started

	var seen progress.Update
	deadline := time.After(2 * time.Second)
	for seen.BytesDone == 0 {
		select {
		case <-deadline:
			t.Fatalf("no progress while copying: %+v", updates())
		case <-time.After(5 * time.Millisecond):
			for _, u := range updates() {
				if u.BytesDone > 0 {
					seen = u
				}
			}
		}
	}
	close(conn.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	// 200 of the source's 800 allocated bytes.
	if seen.Step != "copying" || seen.BytesDone != 200 || seen.BytesTotal != 800 || seen.Percent != 25 {
		t.Fatalf("progress = %+v", seen)
	}
}
