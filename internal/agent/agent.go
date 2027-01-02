// Package agent runs the SVMM agent: it keeps a gRPC stream to the server, reports
// the machine and its VMs, sends heartbeats and executes the server's commands.
package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"

	"github.com/virtmm/svmm-agent/internal/commands"
	"github.com/virtmm/svmm-agent/internal/hypervisor"
	"github.com/virtmm/svmm-agent/internal/progress"
	"github.com/virtmm/svmm-proto/events"
	cloudeventsv1 "github.com/virtmm/svmm-proto/gen/go/io/cloudevents/v1"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

// Version is the agent version reported in heartbeats. Overridden at build time:
//
//	go build -ldflags "-X github.com/virtmm/svmm-agent/internal/agent.Version=1.2.3"
var Version = "dev"

type stream = grpc.BidiStreamingClient[cloudeventsv1.CloudEvent, cloudeventsv1.CloudEvent]

// Options configure an Agent.
type Options struct {
	AgentID           string
	HeartbeatInterval time.Duration
	// UsageInterval is the time between usage reports (CPU and memory of the running
	// VMs). Zero disables them.
	UsageInterval time.Duration
	// ResourcesInterval is the time between reports of virtual networks and storage
	// pools. Zero disables them.
	ResourcesInterval time.Duration
	// AddressesInterval is the time between reports of the VMs' IP addresses. 0 turns them off.
	AddressesInterval time.Duration
	// WatchInterval is how often the VMs are compared with what the server was told, so a change made
	// outside SVMM (a guest shutting down, virsh, a crash) reaches it. 0 turns it off.
	WatchInterval time.Duration
	// ReconnectMin and ReconnectMax bound the exponential backoff between
	// connection attempts. Zero values use 1s and 30s.
	ReconnectMin time.Duration
	ReconnectMax time.Duration
	// Hypervisor is what the agent reports and controls. Nil means no hypervisor
	// access: only heartbeats and ping work, other commands answer "unsupported".
	Hypervisor hypervisor.Hypervisor
	// Goodbye says why the agent is stopping, called when it closes the stream on purpose (the
	// context given to Run ends). Nil: an agent restart. The goodbye is announced to the server
	// just before the stream is closed, so it can tell an announced absence from a crash.
	Goodbye func() *agentv1.Goodbye
	// CommandTimeout bounds one command. Zero uses commands.DefaultTimeout.
	CommandTimeout time.Duration
	// Insecure says the channel has no TLS: that is logged at every connection attempt.
	Insecure bool
	Logger   *zap.Logger
}

// Agent is a gRPC SVMM agent.
type Agent struct {
	client   agentv1.AgentServiceClient
	opts     Options
	handler  *commands.Handler
	hypervis hypervisor.Hypervisor
}

// New creates an agent that talks to the server through client.
func New(client agentv1.AgentServiceClient, opts Options) *Agent {
	if opts.ReconnectMin <= 0 {
		opts.ReconnectMin = time.Second
	}
	if opts.ReconnectMax <= 0 {
		opts.ReconnectMax = 30 * time.Second
	}
	if opts.Logger == nil {
		opts.Logger = zap.NewNop()
	}
	hv := opts.Hypervisor
	if hv == nil {
		hv = hypervisor.Unsupported{}
	}
	return &Agent{client: client, opts: opts, hypervis: hv, handler: commands.New(hv, opts.CommandTimeout)}
}

// Source is the CloudEvents source attribute of everything this agent sends.
func (a *Agent) Source() string { return "svmm-agent/" + a.opts.AgentID }

// Run connects and keeps the stream open until ctx is cancelled. A lost
// connection is retried with exponential backoff; Run never returns an error
// other than the context's.
func (a *Agent) Run(ctx context.Context) error {
	backoff := a.opts.ReconnectMin
	for {
		started := time.Now()
		if a.opts.Insecure {
			a.opts.Logger.Warn("connecting WITHOUT TLS (-insecure): development only, never in production")
		}
		err := a.session(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// A session that stayed up for a while resets the backoff.
		if time.Since(started) > a.opts.ReconnectMax {
			backoff = a.opts.ReconnectMin
		}
		a.opts.Logger.Warn("connection to server lost", zap.Error(err), zap.Duration("retry_in", backoff))
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, a.opts.ReconnectMax)
	}
}

// sender serialises sends: a gRPC stream must not be written from two goroutines,
// and both the heartbeat loop and the command handler write to it.
type sender struct {
	mu sync.Mutex
	s  stream
}

func (s *sender) send(ev *cloudeventsv1.CloudEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.s.Send(ev)
}

// closeSend ends the sending side. It takes the same lock as send: gRPC does not allow the two
// at once, and the receive loop, the change watcher and the console relays all send.
func (s *sender) closeSend() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.s.CloseSend()
}

// session runs one stream until it fails or ctx is cancelled.
func (a *Agent) session(parent context.Context) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()

	// The stream outlives ctx for a moment, so that a goodbye can still be sent when the agent is
	// stopped; it is cancelled when the session ends. Until the stream is open it follows ctx, so
	// a stop is not held up by a server that does not answer.
	streamCtx, cancelStream := context.WithCancel(context.WithoutCancel(parent))
	defer cancelStream()
	var open atomic.Bool
	stop := context.AfterFunc(ctx, func() {
		if !open.Load() {
			cancelStream()
		}
	})
	defer stop()

	st, err := a.client.Connect(streamCtx)
	if err != nil {
		return err
	}
	open.Store(true)
	out := &sender{s: st}
	a.opts.Logger.Info("connected to server", zap.String("source", a.Source()))

	// Report first, so the server knows the host before anything else.
	if err := a.announce(ctx, out); err != nil {
		return err
	}

	if a.opts.UsageInterval > 0 {
		go a.every(ctx, a.opts.UsageInterval, "usage", out, a.sendUsage)
		go a.every(ctx, a.opts.UsageInterval, "host usage", out, a.sendHostUsage)
	}
	if a.opts.ResourcesInterval > 0 {
		go a.every(ctx, a.opts.ResourcesInterval, "host resources", out, a.sendResources)
	}
	if a.opts.AddressesInterval > 0 {
		go a.every(ctx, a.opts.AddressesInterval, "vm addresses", out, a.sendAddresses)
	}
	if a.opts.WatchInterval > 0 {
		go a.watchVMs(ctx, out)
	}
	recvErr := make(chan error, 1)
	go func() { recvErr <- a.receive(ctx, st, out) }()

	// First heartbeat immediately, then on the interval.
	ticker := time.NewTicker(a.opts.HeartbeatInterval)
	defer ticker.Stop()
	for {
		if err := a.sendHeartbeat(out); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			if a.farewell(out) {
				_ = out.closeSend()
			}
			return ctx.Err()
		case err := <-recvErr:
			return err
		case <-ticker.C:
		}
	}
}

// DefaultUsageInterval is how often usage is reported unless configured otherwise.
const DefaultUsageInterval = 10 * time.Second

// DefaultWatchInterval is how often VM changes made outside SVMM are looked for.
const DefaultWatchInterval = 5 * time.Second

// DefaultAddressesInterval is how often the IP addresses of the VMs are reported.
const DefaultAddressesInterval = 30 * time.Second

// DefaultResourcesInterval is how often networks and storage pools are reported.
const DefaultResourcesInterval = time.Minute

// every runs send now and then every interval, until ctx ends or the stream fails.
// A hypervisor that cannot do it ends the loop at once; any other error (libvirt
// restarting, say) is retried on the next tick. It is logged as a warning when it first
// happens and each time the reason changes, not on every tick, and the recovery is logged
// too: without that, a host that never reports shows nothing, here or on the server.
func (a *Agent) every(ctx context.Context, interval time.Duration, what string, out *sender, send func(context.Context, *sender) error) {
	a.everyWake(ctx, interval, nil, what, out, send)
}

// everyWake is every, also running send when wake receives (changes are coalesced a little, so
// a burst of events is one comparison). A nil wake never fires.
func (a *Agent) everyWake(ctx context.Context, interval time.Duration, wake <-chan struct{}, what string, out *sender, send func(context.Context, *sender) error) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	failing := ""
	for {
		switch err := send(ctx, out); {
		case err == nil:
			if failing != "" {
				a.opts.Logger.Info(what + " collected again")
				failing = ""
			}
		case errors.Is(err, hypervisor.ErrUnsupported), errors.Is(err, errSend):
			return
		default:
			if err.Error() != failing {
				a.opts.Logger.Warn(what+" not collected, will retry", zap.Error(err))
				failing = err.Error()
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-wake:
			time.Sleep(wakeDelay)
		}
	}
}

// errSend marks a failure to write to the stream, which ends the session anyway.
var errSend = errors.New("send failed")

func (a *Agent) sendUsage(ctx context.Context, out *sender) error {
	samples, err := a.hypervis.Usage(ctx)
	if err != nil {
		return err
	}
	ev, err := events.NewVMUsage(a.Source(), samples, time.Now())
	if err != nil {
		return err
	}
	if err := out.send(ev); err != nil {
		return fmt.Errorf("%w: %v", errSend, err)
	}
	return nil
}

func (a *Agent) sendHostUsage(ctx context.Context, out *sender) error {
	usage, err := a.hypervis.HostUsage(ctx)
	if err != nil {
		return err
	}
	ev, err := events.NewHostUsage(a.Source(), usage, time.Now())
	if err != nil {
		return err
	}
	if err := out.send(ev); err != nil {
		return fmt.Errorf("%w: %v", errSend, err)
	}
	return nil
}

func (a *Agent) sendResources(ctx context.Context, out *sender) error {
	res, err := a.hypervis.Resources(ctx)
	if err != nil {
		return err
	}
	ev, err := events.NewHostResources(a.Source(), res, time.Now())
	if err != nil {
		return err
	}
	if err := out.send(ev); err != nil {
		return fmt.Errorf("%w: %v", errSend, err)
	}
	return nil
}

func (a *Agent) sendAddresses(ctx context.Context, out *sender) error {
	res, err := a.hypervis.Addresses(ctx)
	if err != nil {
		return err
	}
	ev, err := events.NewVMAddresses(a.Source(), res, time.Now())
	if err != nil {
		return err
	}
	if err := out.send(ev); err != nil {
		return fmt.Errorf("%w: %v", errSend, err)
	}
	return nil
}

func (a *Agent) sendHeartbeat(out *sender) error {
	ev, err := events.NewHeartbeat(a.Source(), Version, time.Now())
	if err != nil {
		return err
	}
	a.opts.Logger.Debug("sending heartbeat", zap.String("id", ev.GetId()))
	return out.send(ev)
}

// announce sends the registration, one event per VM and the sync marker. The
// registration is always sent: when libvirt does not work it carries status
// UNAVAILABLE and the reason, with no host and no VMs, so the server still knows
// this agent is connected.
func (a *Agent) announce(ctx context.Context, out *sender) error {
	now := time.Now()
	reg, err := a.hypervis.Registration(ctx)
	if err != nil {
		if errors.Is(err, hypervisor.ErrUnsupported) {
			a.opts.Logger.Debug("no hypervisor access")
		} else {
			// The server keeps the last topology it has for this connection.
			a.opts.Logger.Warn("cannot read the host", zap.Error(err))
		}
		reg = &agentv1.Registration{
			LibvirtStatus: agentv1.Registration_LIBVIRT_STATUS_UNAVAILABLE,
			LibvirtError:  err.Error(),
		}
	} else {
		reg.LibvirtStatus = agentv1.Registration_LIBVIRT_STATUS_OK
		reg.LibvirtError = ""
	}
	reg.AgentVersion = Version
	reg.ProtoVersion = events.ProtoVersion()
	reg.SupportedCommands = commands.Supported()

	ev, err := events.NewRegistration(a.Source(), reg, now)
	if err != nil {
		return err
	}
	if err := out.send(ev); err != nil {
		return err
	}
	if reg.GetLibvirtStatus() != agentv1.Registration_LIBVIRT_STATUS_OK {
		return nil
	}

	vms, err := a.hypervis.ListVMs(ctx)
	if err != nil {
		a.opts.Logger.Warn("cannot list VMs", zap.Error(err))
		return nil
	}
	uuids := make([]string, 0, len(vms))
	for _, vm := range vms {
		vm.Change = agentv1.Vm_CHANGE_ADDED
		ev, err := events.NewVM(a.Source(), vm, now)
		if err != nil {
			return err
		}
		if err := out.send(ev); err != nil {
			return err
		}
		uuids = append(uuids, vm.GetUuid())
	}
	done, err := events.NewVMSyncComplete(a.Source(), uuids, now)
	if err != nil {
		return err
	}
	if err := out.send(done); err != nil {
		return err
	}
	// Then the snapshots of the VMs that have some, once the server knows the VMs.
	for _, vm := range vms {
		if vm.GetSnapshotCount() == 0 {
			continue
		}
		if _, err := a.sendSnapshots(ctx, out, vm.GetUuid()); err != nil {
			return err
		}
	}
	return nil
}

// sendSnapshots sends the whole list of snapshots of one VM. A VM whose snapshots cannot be read
// is logged and reported as not done (false); only a lost stream is an error.
func (a *Agent) sendSnapshots(ctx context.Context, out *sender, uuid string) (bool, error) {
	lister, ok := a.hypervis.(hypervisor.SnapshotLister)
	if !ok {
		return false, nil
	}
	snaps, err := lister.VMSnapshots(ctx, uuid)
	if err != nil {
		a.opts.Logger.Warn("cannot read snapshots", zap.String("vm", uuid), zap.Error(err))
		return false, nil
	}
	ev, err := events.NewVMSnapshots(a.Source(), snaps, time.Now())
	if err != nil {
		return false, err
	}
	if err := out.send(ev); err != nil {
		return false, fmt.Errorf("%w: %v", errSend, err)
	}
	return true, nil
}

// receive reads events from the server. Commands are executed one at a time and
// answered; unknown types are logged and dropped so a newer server never breaks
// an older agent.
func (a *Agent) receive(ctx context.Context, st stream, out *sender) error {
	for {
		ev, err := st.Recv()
		if errors.Is(err, io.EOF) {
			return io.EOF
		}
		if err != nil {
			return err
		}
		if !commands.IsCommand(ev) {
			a.opts.Logger.Info("ignoring unsupported event", zap.String("type", ev.GetType()), zap.String("id", ev.GetId()))
			continue
		}
		if err := a.runCommand(ctx, ev, out); err != nil {
			return err
		}
	}
}

// runCommand executes one command, sends its result and then whatever it made
// worth reporting. A send error means the stream is gone.
func (a *Agent) runCommand(ctx context.Context, cmd *cloudeventsv1.CloudEvent, out *sender) error {
	// Long operations tell how far they are; a few reports a second at most, and a report that
	// cannot be sent is dropped (the result still comes).
	report := progress.Throttle(func(u progress.Update) { a.sendProgress(out, cmd.GetId(), u) }, progressInterval, time.Now)
	outcome := a.handler.Handle(progress.WithReporter(ctx, report), cmd)
	a.opts.Logger.Info("command handled",
		zap.String("type", cmd.GetType()), zap.String("id", outcome.CommandID),
		zap.String("status", outcome.Result.GetStatus().String()), zap.String("message", outcome.Result.GetMessage()))

	ev, err := events.NewCommandResult(a.Source(), outcome.CommandID, outcome.Result, time.Now())
	if err != nil {
		return err
	}
	if err := out.send(ev); err != nil {
		return err
	}

	if outcome.Console != nil {
		// The tunnel outlives this command: the receive loop must not wait for it.
		go a.runConsole(ctx, *outcome.Console)
	}

	switch {
	case outcome.Refresh:
		return a.announce(ctx, out)
	case outcome.Volumes != "":
		if outcome.Resources {
			if err := a.reportResources(ctx, out); err != nil {
				return err
			}
		}
		return a.reportVolumes(ctx, out, outcome.Volumes)
	case outcome.Resources:
		return a.reportResources(ctx, out)
	case outcome.RemovedVM != "":
		return a.reportRemoved(ctx, out, outcome.RemovedVM)
	case outcome.ChangedVM != "":
		if err := a.reportVM(ctx, out, outcome.ChangedVM); err != nil {
			return err
		}
		if outcome.Snapshots {
			_, err := a.sendSnapshots(ctx, out, outcome.ChangedVM)
			return err
		}
	}
	return nil
}

// reportRemoved tells the server a VM no longer exists. When the delete failed half way
// the VM may still be there, so it is looked up and reported as it is.
func (a *Agent) reportRemoved(ctx context.Context, out *sender, uuid string) error {
	if _, err := a.hypervis.GetVM(ctx, uuid); err == nil {
		return a.reportVM(ctx, out, uuid)
	}
	ev, err := events.NewVM(a.Source(), &agentv1.Vm{Uuid: uuid, Change: agentv1.Vm_CHANGE_REMOVED}, time.Now())
	if err != nil {
		return err
	}
	return out.send(ev)
}

// reportVM sends the current state of one VM (after a start or stop).

func (a *Agent) reportVM(ctx context.Context, out *sender, uuid string) error {
	vm, err := a.hypervis.GetVM(ctx, uuid)
	if err != nil {
		a.opts.Logger.Warn("cannot read VM after command", zap.String("vm", uuid), zap.Error(err))
		return nil
	}
	vm.Change = agentv1.Vm_CHANGE_MODIFIED
	ev, err := events.NewVM(a.Source(), vm, time.Now())
	if err != nil {
		return err
	}
	return out.send(ev)
}

// reportVolumes sends the volumes of one pool. A pool that cannot be read is logged; only a
// lost stream is an error.
func (a *Agent) reportVolumes(ctx context.Context, out *sender, pool string) error {
	vols, err := a.hypervis.Volumes(ctx, pool)
	if err != nil {
		a.opts.Logger.Warn("cannot read volumes", zap.String("pool", pool), zap.Error(err))
		return nil
	}
	ev, err := events.NewPoolVolumes(a.Source(), vols, time.Now())
	if err != nil {
		return err
	}
	return out.send(ev)
}

// reportResources sends the networks and pools again after a command changed them.
// Not being able to read them is logged; only a lost stream is an error.
func (a *Agent) reportResources(ctx context.Context, out *sender) error {
	err := a.sendResources(ctx, out)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, errSend):
		return err
	default:
		a.opts.Logger.Warn("cannot read resources after command", zap.Error(err))
		return nil
	}
}

// vmWatcher returns the function of one session that reports the VMs libvirt changed behind
// our back: the first call sends every VM, the next ones only what differs from what was
// sent (state, definition, name, size) and the VMs that have gone. libvirt events would be
// quicker, but a poll also sees what libvirt gives no event for (autostart, snapshots).
func (a *Agent) vmWatcher() func(context.Context, *sender) error {
	known := map[string][]byte{}
	snapshots := map[string]uint32{} // snapshot count the server was last given the list for
	marshal := proto.MarshalOptions{Deterministic: true}
	return func(ctx context.Context, out *sender) error {
		vms, err := a.hypervis.ListVMs(ctx)
		if err != nil {
			return err
		}
		now := time.Now()
		seen := make(map[string]bool, len(vms))
		for _, vm := range vms {
			seen[vm.GetUuid()] = true
			state, err := fingerprint(marshal, vm)
			if err != nil {
				return err
			}
			old, had := known[vm.GetUuid()]
			if had && bytes.Equal(old, state) {
				continue
			}
			vm.Change = agentv1.Vm_CHANGE_MODIFIED
			if !had {
				vm.Change = agentv1.Vm_CHANGE_ADDED
			}
			ev, err := events.NewVM(a.Source(), vm, now)
			if err != nil {
				return err
			}
			if err := out.send(ev); err != nil {
				return fmt.Errorf("%w: %v", errSend, err)
			}
			known[vm.GetUuid()] = state
			if vm.GetSnapshotCount() != snapshots[vm.GetUuid()] {
				done, err := a.sendSnapshots(ctx, out, vm.GetUuid())
				if err != nil {
					return err
				}
				if done {
					snapshots[vm.GetUuid()] = vm.GetSnapshotCount()
				}
			}
		}
		for uuid := range known {
			if seen[uuid] {
				continue
			}
			ev, err := events.NewVM(a.Source(), &agentv1.Vm{Uuid: uuid, Change: agentv1.Vm_CHANGE_REMOVED}, now)
			if err != nil {
				return err
			}
			if err := out.send(ev); err != nil {
				return fmt.Errorf("%w: %v", errSend, err)
			}
			delete(known, uuid)
			delete(snapshots, uuid)
		}
		return nil
	}
}

// fingerprint is what the watcher compares: the VM as it would be sent, without the time it was
// read (which differs on every pass) and without the kind of change.
func fingerprint(m proto.MarshalOptions, vm *agentv1.Vm) ([]byte, error) {
	c := proto.Clone(vm).(*agentv1.Vm)
	c.ObservedAt, c.Change = nil, agentv1.Vm_CHANGE_UNSPECIFIED
	return m.Marshal(c)
}

// wakeDelay lets a burst of libvirt events (a VM starting sends several) become one comparison.
const wakeDelay = 200 * time.Millisecond

// reconcileInterval is how often the VMs are compared when libvirt's events are used: they are
// the trigger, this only catches an event that was lost (libvirt restarting, say).
const reconcileInterval = time.Minute

// watchVMs reports the changes made behind SVMM: on libvirt's events when the hypervisor has
// them, with a slow comparison as a safety net, and on the short WatchInterval otherwise.
func (a *Agent) watchVMs(ctx context.Context, out *sender) {
	interval := a.opts.WatchInterval
	var wake <-chan struct{}
	if n, ok := a.hypervis.(hypervisor.ChangeNotifier); ok {
		ch, err := n.Changes(ctx)
		if err == nil {
			wake = ch
			interval = max(interval, reconcileInterval)
			a.opts.Logger.Info("watching VM changes through libvirt events")
		} else {
			a.opts.Logger.Warn("libvirt events not available, polling for VM changes", zap.Error(err))
		}
	}
	a.everyWake(ctx, interval, wake, "vm changes", out, a.vmWatcher())
}

// progressInterval is the least time between two progress reports of one step.
const progressInterval = 500 * time.Millisecond

// sendProgress tells the server how far the command commandID has got.
func (a *Agent) sendProgress(out *sender, commandID string, u progress.Update) {
	msg := &agentv1.CommandProgress{
		Step: u.Step, Message: u.Message,
		BytesDone: u.BytesDone, BytesTotal: u.BytesTotal,
		StepIndex: uint32(max(u.Index, 0)), StepCount: uint32(max(u.Count, 0)),
	}
	if u.Percent >= 0 {
		pct := uint32(min(u.Percent, 100))
		msg.Percent = &pct
	}
	ev, err := events.NewCommandProgress(a.Source(), commandID, msg, time.Now())
	if err == nil {
		err = out.send(ev)
	}
	if err != nil {
		a.opts.Logger.Debug("progress not sent", zap.String("command", commandID), zap.Error(err))
	}
}
