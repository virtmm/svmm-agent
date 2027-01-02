package libvirt

import (
	"context"
	"time"

	"github.com/virtmm/svmm-agent/internal/progress"
)

// CopyPollInterval is how often the size of a volume being copied is read to report how far
// the copy is. libvirt gives no progress for a volume copy, so it is estimated from the
// space the new volume takes (exported so tests need not wait).
var CopyPollInterval = 2 * time.Second

// watchCopy reports the growth of the volume name in pool while a blocking copy runs, as a
// share of total bytes. The result is an estimate: a converted image (raw to qcow2) takes
// less or more room than its source. Call the returned function when the copy is over.
func (h *Hypervisor) watchCopy(ctx context.Context, c Conn, pool, name string, total uint64) (stop func()) {
	asking, cancel := context.WithCancel(context.WithoutCancel(ctx)) // a copy may outlast the command
	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		t := time.NewTicker(CopyPollInterval)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				if h.poolAnswers(asking, c, pool) != nil {
					continue
				}
				list, _, err := c.ListVolumes(pool, 0)
				if err != nil {
					continue
				}
				for _, v := range list {
					if v.Name == name {
						progress.Bytes(ctx, "copying", "Copying to "+name, v.Allocation, total)
					}
				}
			}
		}
	}()
	return func() {
		cancel()
		close(done)
		<-finished
	}
}
