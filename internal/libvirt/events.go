package libvirt

import (
	"context"
	"sync"
	"time"

	"github.com/virtmm/svmm-agent/internal/hypervisor"
	lv "libvirt.org/go/libvirt"
)

var _ hypervisor.ChangeNotifier = (*Hypervisor)(nil)

// eventConn is a Conn that can say when a domain changed (the real one; the test fakes do not).
type eventConn interface {
	// WatchEvents calls notify when a domain is defined, undefined, started, stopped, changed or
	// gets a device added or removed. closed is closed when libvirt drops the connection; cancel
	// stops the notifications.
	WatchEvents(notify func()) (closed <-chan struct{}, cancel func(), err error)
}

// retryEvents is how long to wait before registering again after libvirt dropped the connection.
const retryEvents = 3 * time.Second

// Changes tells when a VM of the connection may have changed, from libvirt's own events, so a
// change made behind SVMM (virsh, a guest shutdown, a crash) is seen at once. It survives a
// libvirt restart by registering again. A connection that has no events is ErrUnsupported.
func (h *Hypervisor) Changes(ctx context.Context) (<-chan struct{}, error) {
	c, err := h.connection()
	if err != nil {
		return nil, err
	}
	if _, ok := c.(eventConn); !ok {
		return nil, hypervisor.ErrUnsupported
	}
	ch := make(chan struct{}, 1)
	go h.watchEvents(ctx, ch)
	return ch, nil
}

func (h *Hypervisor) watchEvents(ctx context.Context, ch chan<- struct{}) {
	notify := func() {
		select {
		case ch <- struct{}{}:
		default: // one pending wake-up is enough
		}
	}
	for ctx.Err() == nil {
		if closed, cancel, err := h.register(notify); err == nil {
			// Whatever happened while no one listened is found by the next comparison.
			notify()
			select {
			case <-ctx.Done():
				cancel()
				return
			case <-closed:
				cancel()
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(retryEvents):
		}
	}
}

func (h *Hypervisor) register(notify func()) (<-chan struct{}, func(), error) {
	c, err := h.connection()
	if err != nil {
		return nil, nil, err
	}
	ec, ok := c.(eventConn)
	if !ok {
		return nil, nil, hypervisor.ErrUnsupported
	}
	return ec.WatchEvents(notify)
}

var eventLoop sync.Once

// startEventLoop sets up libvirt's event loop, which has to exist before the first connection
// is opened, and runs it for the life of the process.
func startEventLoop() {
	eventLoop.Do(func() {
		if err := lv.EventRegisterDefaultImpl(); err != nil {
			return
		}
		go func() {
			for {
				_ = lv.EventRunDefaultImpl()
			}
		}()
	})
}

// WatchEvents implements eventConn.
func (c *realConn) WatchEvents(notify func()) (<-chan struct{}, func(), error) {
	var ids []int
	deregister := func() {
		for _, id := range ids {
			_ = c.Connect.DomainEventDeregister(id)
		}
	}
	add := func(id int, err error) error {
		if err == nil {
			ids = append(ids, id)
		}
		return err
	}
	if err := add(c.DomainEventLifecycleRegister(nil, func(*lv.Connect, *lv.Domain, *lv.DomainEventLifecycle) { notify() })); err != nil {
		return nil, nil, err
	}
	// Hot-plugging does not change a domain's lifecycle but does change its XML.
	if err := add(c.DomainEventDeviceAddedRegister(nil, func(*lv.Connect, *lv.Domain, *lv.DomainEventDeviceAdded) { notify() })); err != nil {
		deregister()
		return nil, nil, err
	}
	if err := add(c.DomainEventDeviceRemovedRegister(nil, func(*lv.Connect, *lv.Domain, *lv.DomainEventDeviceRemoved) { notify() })); err != nil {
		deregister()
		return nil, nil, err
	}
	// A description or other metadata edit is announced by this event alone.
	if err := add(c.DomainEventMetadataChangeRegister(nil, func(*lv.Connect, *lv.Domain, *lv.DomainEventMetadataChange) { notify() })); err != nil {
		deregister()
		return nil, nil, err
	}
	closed := make(chan struct{})
	var once sync.Once
	if err := c.RegisterCloseCallback(func(*lv.Connect, lv.ConnectCloseReason) { once.Do(func() { close(closed) }) }); err != nil {
		deregister()
		return nil, nil, err
	}
	return closed, func() {
		deregister()
		_ = c.UnregisterCloseCallback()
	}, nil
}
