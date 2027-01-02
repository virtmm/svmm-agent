package libvirt

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

	"libvirt.org/go/libvirtxml"
)

// statfs asks the file system that holds path about itself. An NFS client passes the question on
// to the server each time, where a stat or an open can be answered from its cache.
func statfs(path string) error {
	var st syscall.Statfs_t
	return syscall.Statfs(path, &st)
}

// question is a call to statfs with no reply yet.
type question struct {
	done chan struct{}
	late bool // somebody gave up waiting for it
}

// maxLate is how many late questions about paths in one directory may wait, each with a thread of
// its own. It is counted per directory, so that storage that hangs does not block the rest.
const maxLate = 16

// answers fails when the storage that holds path gives no answer in time (a hung NFS mount). Ask
// before libvirt opens a file there: that call has no time limit, and while it waits libvirt keeps
// the pool locked, so calls about other pools wait too. Any other problem with path is left for
// the calls that follow.
//
// The system call cannot be stopped, so it keeps its thread until the storage is back. Asking
// again about the same path waits for the same call.
func (h *Hypervisor) answers(ctx context.Context, path string) error {
	h.askMu.Lock()
	q, asked := h.asking[path]
	if !asked {
		late := 0
		for other, o := range h.asking {
			if o.late && filepath.Dir(other) == filepath.Dir(path) {
				late++
			}
		}
		if late >= maxLate {
			h.askMu.Unlock()
			return fmt.Errorf("%s was not asked, %d files next to it give no answer: %w", path, late, errNoAnswer)
		}
		q = &question{done: make(chan struct{})}
		h.asking[path] = q
		go func() {
			if errors.Is(h.statfs(path), fs.ErrNotExist) {
				_ = h.statfs(filepath.Dir(path)) // that a file is missing can come from the cache
			}
			h.askMu.Lock()
			delete(h.asking, path)
			h.askMu.Unlock()
			close(q.done)
		}()
	}
	h.askMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, infoTimeout)
	defer cancel()
	select {
	case <-q.done:
	case <-ctx.Done():
		h.askMu.Lock()
		q.late = true
		h.askMu.Unlock()
	}
	// Also after an answer: the time can be up by now, and the libvirt calls that follow have no limit.
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("no answer about %s in time: %w", path, errNoAnswer)
	}
	return ctx.Err()
}

// poolAnswers is answers for the directory of a pool. An unknown pool is left for the calls that
// follow.
func (h *Hypervisor) poolAnswers(ctx context.Context, c Conn, pool string) error {
	p, err := c.LookupPool(pool)
	if err != nil {
		return nil
	}
	defer func() { _ = p.Free() }()
	dir, err := p.TargetPath()
	if err != nil || dir == "" {
		return nil
	}
	return h.dirAnswers(ctx, dir)
}

// listedPoolAnswers is poolAnswers for a pool that ListStoragePools gave, whose directory is known.
func (h *Hypervisor) listedPoolAnswers(ctx context.Context, p PoolInfo) error {
	var def libvirtxml.StoragePool
	if def.Unmarshal(p.XML) != nil || def.Target == nil || def.Target.Path == "" {
		return nil
	}
	return h.dirAnswers(ctx, def.Target.Path)
}

// dirAnswers is answers for the directory of a pool and for the entries that can lead to other
// storage, links and directories: libvirt opens each entry when it lists or refreshes the pool.
// Plain files are not asked. The first entry that gives no answer ends it, so a pool with several
// costs the time and the thread of one.
func (h *Hypervisor) dirAnswers(ctx context.Context, dir string) error {
	if err := h.answers(ctx, dir); err != nil {
		return err
	}
	// The links of a pool of devices are many and point at device nodes, which cannot hang.
	if strings.HasPrefix(filepath.Clean(dir)+"/", "/dev/") {
		return nil
	}
	entries, err := os.ReadDir(dir) // does not stat the entries
	if err != nil {
		return nil // libvirt says what is wrong with it
	}
	for _, e := range entries {
		if e.Type()&(fs.ModeSymlink|fs.ModeDir) != 0 {
			if err := h.answers(ctx, filepath.Join(dir, e.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

// askPools is listedPoolAnswers for several pools, with the errors in the same order. They are asked
// at once, so that several that hang cost the time of one.
func (h *Hypervisor) askPools(ctx context.Context, pools []PoolInfo) []error {
	errs := make([]error, len(pools))
	var wg sync.WaitGroup
	for i, p := range pools {
		wg.Go(func() { errs[i] = h.listedPoolAnswers(ctx, p) })
	}
	wg.Wait()
	return errs
}

// disksAnswer is answers for every image the definition gives the disks.
func (h *Hypervisor) disksAnswer(ctx context.Context, c Conn, list []disk) error {
	for _, dk := range list {
		for _, img := range dk.images() {
			var err error
			if path := cmp.Or(img.Source.File, img.Source.Dev); path != "" {
				err = h.answers(ctx, path)
			} else if img.Source.Pool != "" {
				err = h.poolAnswers(ctx, c, img.Source.Pool)
			}
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// chainAnswers fails when an image below the one at path is on storage that gives no answer:
// qemu-img opens them all when it copies, grows or merges the image. Any other problem is left for
// the calls that follow.
func (h *Hypervisor) chainAnswers(path, format string) error {
	if _, _, err := h.chainWalker()(path, format); errors.Is(err, errNoAnswer) {
		return err
	}
	return nil
}
