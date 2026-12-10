package agent_test

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	"github.com/virtmm/svmm-agent/internal/agent"
	"github.com/virtmm/svmm-agent/internal/fake"
	"github.com/virtmm/svmm-agent/internal/hypervisor"
	"github.com/virtmm/svmm-proto/events"
	cloudeventsv1 "github.com/virtmm/svmm-proto/gen/go/io/cloudevents/v1"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

// cmdServer plays the SVMM server: it records what the agent sends and pushes the
// commands the test queues.
type cmdServer struct {
	agentv1.UnimplementedAgentServiceServer
	got  chan *cloudeventsv1.CloudEvent
	cmds chan *cloudeventsv1.CloudEvent
}

func newCmdServer() *cmdServer {
	return &cmdServer{
		got:  make(chan *cloudeventsv1.CloudEvent, 64),
		cmds: make(chan *cloudeventsv1.CloudEvent, 8),
	}
}

func (s *cmdServer) Connect(stream grpc.BidiStreamingServer[cloudeventsv1.CloudEvent, cloudeventsv1.CloudEvent]) error {
	go func() {
		for {
			ev, err := stream.Recv()
			if err != nil {
				return
			}
			s.got <- ev
		}
	}()
	for {
		select {
		case c := <-s.cmds:
			if err := stream.Send(c); err != nil {
				return err
			}
		case <-stream.Context().Done():
			return nil
		}
	}
}

func dial(t *testing.T, srv agentv1.AgentServiceServer) agentv1.AgentServiceClient {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	gs := grpc.NewServer()
	agentv1.RegisterAgentServiceServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)

	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return agentv1.NewAgentServiceClient(conn)
}

func runAgent(t *testing.T, srv *cmdServer, hv agent.Options) {
	t.Helper()
	hv.AgentID = "a1"
	hv.HeartbeatInterval = time.Hour // only the first heartbeat matters here
	a := agent.New(dial(t, srv), hv)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = a.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
}

func nextEvent(t *testing.T, ch <-chan *cloudeventsv1.CloudEvent) *cloudeventsv1.CloudEvent {
	t.Helper()
	select {
	case ev := <-ch:
		return ev
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for an event from the agent")
		return nil
	}
}

// expectReport consumes registration, n VM events and the sync marker.
func expectReport(t *testing.T, ch <-chan *cloudeventsv1.CloudEvent, n int) {
	t.Helper()
	if _, err := events.ParseRegistration(nextEvent(t, ch)); err != nil {
		t.Fatalf("expected registration: %v", err)
	}
	withSnapshots := 0
	for i := 0; i < n; i++ {
		vm, err := events.ParseVM(nextEvent(t, ch))
		if err != nil || vm.GetChange() != agentv1.Vm_CHANGE_ADDED {
			t.Fatalf("expected an added VM: %v %v", vm, err)
		}
		if vm.GetSnapshotCount() > 0 {
			withSnapshots++
		}
	}
	sync, err := events.ParseVMSyncComplete(nextEvent(t, ch))
	if err != nil || len(sync.GetVmUuids()) != n {
		t.Fatalf("expected a sync marker listing %d VMs: %v %v", n, sync, err)
	}
	for i := 0; i < withSnapshots; i++ {
		if _, err := events.ParseVMSnapshots(nextEvent(t, ch)); err != nil {
			t.Fatalf("expected a snapshot list: %v", err)
		}
	}
}

// nextResult waits for the result of command id, skipping nothing: results come in order.
func nextResult(t *testing.T, ch <-chan *cloudeventsv1.CloudEvent, id string) *agentv1.CommandResult {
	t.Helper()
	ev := nextEvent(t, ch)
	res, err := events.ParseCommandResult(ev)
	if err != nil {
		t.Fatalf("expected a command result, got %s: %v", ev.GetType(), err)
	}
	if got := events.CorrelationID(ev); got != id {
		t.Fatalf("result answers %q, want %q", got, id)
	}
	return res
}

func TestReportsOnConnectThenHeartbeats(t *testing.T) {
	srv := newCmdServer()
	hv := fake.New(fake.Config{AgentID: "a1", HostUUID: "h1", Hostname: "kvm1", VMs: 2})
	runAgent(t, srv, agent.Options{Hypervisor: hv})

	expectReport(t, srv.got, 2)
	if _, err := events.ParseHeartbeat(nextEvent(t, srv.got)); err != nil {
		t.Fatalf("expected a heartbeat after the report: %v", err)
	}
}

func TestPingIsAnsweredWithTheCommandID(t *testing.T) {
	srv := newCmdServer()
	runAgent(t, srv, agent.Options{Hypervisor: fake.New(fake.Config{HostUUID: "h1", Hostname: "k"})})
	expectReport(t, srv.got, 0)
	nextEvent(t, srv.got) // heartbeat

	ping, _ := events.NewPing("are you there", time.Now())
	srv.cmds <- ping

	res := nextResult(t, srv.got, ping.GetId())
	if res.GetStatus() != agentv1.CommandResult_STATUS_OK || res.GetData()["echo"] != "are you there" {
		t.Fatalf("result = %v", res)
	}
}

func TestStartVMChangesStateAndReportsIt(t *testing.T) {
	srv := newCmdServer()
	hv := fake.New(fake.Config{AgentID: "a1", HostUUID: "h1", Hostname: "kvm1", VMs: 3})
	runAgent(t, srv, agent.Options{Hypervisor: hv})
	expectReport(t, srv.got, 3)
	nextEvent(t, srv.got) // heartbeat

	stopped := "h1-a1-vm-2"
	start, _ := events.NewStartVM(stopped, time.Now())
	srv.cmds <- start

	if res := nextResult(t, srv.got, start.GetId()); res.GetStatus() != agentv1.CommandResult_STATUS_OK {
		t.Fatalf("result = %v", res)
	}
	vm, err := events.ParseVM(nextEvent(t, srv.got))
	if err != nil || vm.GetUuid() != stopped || vm.GetState() != agentv1.Vm_STATE_RUNNING || vm.GetChange() != agentv1.Vm_CHANGE_MODIFIED {
		t.Fatalf("expected the VM reported as running/modified: %v %v", vm, err)
	}

	stop, _ := events.NewStopVM(stopped, false, time.Now())
	srv.cmds <- stop
	nextResult(t, srv.got, stop.GetId())
	vm, _ = events.ParseVM(nextEvent(t, srv.got))
	if vm.GetState() != agentv1.Vm_STATE_SHUTOFF {
		t.Fatalf("state after stop = %v", vm.GetState())
	}
}

func TestUnknownVMIsNotFoundAndNothingIsReported(t *testing.T) {
	srv := newCmdServer()
	runAgent(t, srv, agent.Options{Hypervisor: fake.New(fake.Config{HostUUID: "h1", Hostname: "k"})})
	expectReport(t, srv.got, 0)
	nextEvent(t, srv.got) // heartbeat

	start, _ := events.NewStartVM("ghost", time.Now())
	srv.cmds <- start
	res := nextResult(t, srv.got, start.GetId())
	if res.GetErrorCode() != agentv1.CommandResult_ERROR_CODE_NOT_FOUND {
		t.Fatalf("result = %v", res)
	}

	// The agent is still alive: the next command works, and no VM event came in between.
	ping, _ := events.NewPing("x", time.Now())
	srv.cmds <- ping
	nextResult(t, srv.got, ping.GetId())
}

func TestFullRefreshAnswersThenReportsAgain(t *testing.T) {
	srv := newCmdServer()
	runAgent(t, srv, agent.Options{Hypervisor: fake.New(fake.Config{AgentID: "a1", HostUUID: "h1", Hostname: "k", VMs: 2})})
	expectReport(t, srv.got, 2)
	nextEvent(t, srv.got) // heartbeat

	refresh, _ := events.NewFullRefresh(time.Now())
	srv.cmds <- refresh

	if res := nextResult(t, srv.got, refresh.GetId()); res.GetStatus() != agentv1.CommandResult_STATUS_OK {
		t.Fatalf("result = %v", res)
	}
	expectReport(t, srv.got, 2)
}

func TestWithoutHypervisorOnlyPingWorks(t *testing.T) {
	srv := newCmdServer()
	runAgent(t, srv, agent.Options{})

	// No libvirt: the agent registers as unavailable, without a host, then heartbeats.
	reg, err := events.ParseRegistration(nextEvent(t, srv.got))
	if err != nil {
		t.Fatalf("expected a registration first: %v", err)
	}
	if reg.GetLibvirtStatus() != agentv1.Registration_LIBVIRT_STATUS_UNAVAILABLE || reg.GetHost() != nil || reg.GetLibvirtError() == "" {
		t.Fatalf("registration = %v", reg)
	}
	if _, err := events.ParseHeartbeat(nextEvent(t, srv.got)); err != nil {
		t.Fatalf("expected a heartbeat first: %v", err)
	}

	ping, _ := events.NewPing("hi", time.Now())
	start, _ := events.NewStartVM("vm-1", time.Now())
	refresh, _ := events.NewFullRefresh(time.Now())
	srv.cmds <- ping
	srv.cmds <- start
	srv.cmds <- refresh

	if res := nextResult(t, srv.got, ping.GetId()); res.GetStatus() != agentv1.CommandResult_STATUS_OK {
		t.Fatalf("ping = %v", res)
	}
	for _, id := range []string{start.GetId(), refresh.GetId()} {
		if res := nextResult(t, srv.got, id); res.GetErrorCode() != agentv1.CommandResult_ERROR_CODE_UNSUPPORTED {
			t.Fatalf("%s = %v", id, res)
		}
	}
}

func TestUnknownServerEventsAreIgnored(t *testing.T) {
	srv := newCmdServer()
	runAgent(t, srv, agent.Options{})
	nextEvent(t, srv.got) // registration
	nextEvent(t, srv.got) // heartbeat

	srv.cmds <- &cloudeventsv1.CloudEvent{Id: "x", Source: "svmm-server", SpecVersion: "1.0", Type: "io.svmm.something.new.v9"}
	ping, _ := events.NewPing("still here", time.Now())
	srv.cmds <- ping
	nextResult(t, srv.got, ping.GetId())
}

// brokenHypervisor is libvirt that is installed but not answering.
type brokenHypervisor struct{ hypervisor.Unsupported }

func (brokenHypervisor) Registration(context.Context) (*agentv1.Registration, error) {
	return nil, errors.New("failed to connect to the hypervisor")
}

func TestLibvirtErrorIsReportedWithItsReason(t *testing.T) {
	srv := newCmdServer()
	runAgent(t, srv, agent.Options{Hypervisor: brokenHypervisor{}})

	reg, err := events.ParseRegistration(nextEvent(t, srv.got))
	if err != nil {
		t.Fatal(err)
	}
	if reg.GetLibvirtStatus() != agentv1.Registration_LIBVIRT_STATUS_UNAVAILABLE ||
		reg.GetLibvirtError() != "failed to connect to the hypervisor" || reg.GetHost() != nil {
		t.Fatalf("registration = %v", reg)
	}
}

func TestWorkingLibvirtIsReportedOKWithHost(t *testing.T) {
	srv := newCmdServer()
	runAgent(t, srv, agent.Options{Hypervisor: fake.New(fake.Config{AgentID: "a1", HostUUID: "h1", Hostname: "k"})})

	reg, err := events.ParseRegistration(nextEvent(t, srv.got))
	if err != nil {
		t.Fatal(err)
	}
	if reg.GetLibvirtStatus() != agentv1.Registration_LIBVIRT_STATUS_OK || reg.GetHost().GetUuid() != "h1" {
		t.Fatalf("registration = %v", reg)
	}
}

// consoleServer is a cmdServer that also accepts console tunnels and echoes
// every data frame back, prefixed with "echo:".
type consoleServer struct {
	*cmdServer
	keys   chan string
	frames chan []byte
}

func (s *consoleServer) ConsoleTunnel(stream grpc.BidiStreamingServer[agentv1.ConsoleFrame, agentv1.ConsoleFrame]) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	s.keys <- first.GetSessionKey()
	for {
		f, err := stream.Recv()
		if err != nil {
			return nil
		}
		s.frames <- f.GetData()
		if err := stream.Send(&agentv1.ConsoleFrame{Data: append([]byte("from-server:"), f.GetData()...)}); err != nil {
			return err
		}
	}
}

func TestOpenConsoleRelaysBytesBothWays(t *testing.T) {
	// The "VNC server": prints a banner, then records what it is sent.
	vnc, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = vnc.Close() })
	received := make(chan string, 1)
	go func() {
		c, err := vnc.Accept()
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		_, _ = c.Write([]byte("RFB 003.008\n"))
		buf := make([]byte, 64)
		for {
			n, err := c.Read(buf)
			if n > 0 {
				received <- string(buf[:n])
			}
			if err != nil {
				return
			}
		}
	}()

	srv := &consoleServer{newCmdServer(), make(chan string, 1), make(chan []byte, 4)}
	lis := bufconn.Listen(1 << 20)
	gs := grpc.NewServer()
	agentv1.RegisterAgentServiceServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	hv := fake.New(fake.Config{AgentID: "a1", HostUUID: "h1", Hostname: "k", VMs: 1, VNCAddr: vnc.Addr().String()})
	vms, _ := hv.ListVMs(context.Background())
	a := agent.New(agentv1.NewAgentServiceClient(conn), agent.Options{
		AgentID: "a1", HeartbeatInterval: time.Hour, Hypervisor: hv,
	})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = a.Run(ctx) }()

	cmd, _ := events.NewOpenConsole(vms[0].GetUuid(), agentv1.OpenConsoleCommand_KIND_VNC, "secret-key", time.Now())
	srv.cmds <- cmd

	select {
	case key := <-srv.keys:
		if key != "secret-key" {
			t.Fatalf("tunnel opened with key %q", key)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the agent did not open the tunnel")
	}

	// VM -> server: the banner arrives as data frames.
	select {
	case got := <-srv.frames:
		if string(got) != "RFB 003.008\n"[:len(got)] {
			t.Fatalf("server got %q", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("banner did not reach the server")
	}
	// server -> VM: the echo the test server sent for the banner reaches the VNC side.
	select {
	case got := <-received:
		if !strings.HasPrefix(got, "from-server:") {
			t.Fatalf("VNC side got %q", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("bytes did not reach the VM")
	}
}

func TestOpenConsoleIsRefusedWithoutAVNCAddress(t *testing.T) {
	srv := newCmdServer()
	hv := fake.New(fake.Config{AgentID: "a1", HostUUID: "h1", Hostname: "k", VMs: 1})
	vms, _ := hv.ListVMs(context.Background())
	runAgent(t, srv, agent.Options{Hypervisor: hv})
	expectReport(t, srv.got, 1)
	nextEvent(t, srv.got) // heartbeat

	cmd, _ := events.NewOpenConsole(vms[0].GetUuid(), agentv1.OpenConsoleCommand_KIND_VNC, "k", time.Now())
	srv.cmds <- cmd
	res := nextResult(t, srv.got, cmd.GetId())
	if res.GetErrorCode() != agentv1.CommandResult_ERROR_CODE_UNSUPPORTED {
		t.Fatalf("result = %v", res)
	}
}

func TestOpenSerialConsoleRelaysThroughTheTunnel(t *testing.T) {
	srv := &consoleServer{newCmdServer(), make(chan string, 1), make(chan []byte, 8)}
	lis := bufconn.Listen(1 << 20)
	gs := grpc.NewServer()
	agentv1.RegisterAgentServiceServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	hv := fake.New(fake.Config{AgentID: "a1", HostUUID: "h1", Hostname: "k", VMs: 1})
	vms, _ := hv.ListVMs(context.Background())
	a := agent.New(agentv1.NewAgentServiceClient(conn), agent.Options{
		AgentID: "a1", HeartbeatInterval: time.Hour, Hypervisor: hv,
	})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = a.Run(ctx) }()

	cmd, _ := events.NewOpenConsole(vms[0].GetUuid(), agentv1.OpenConsoleCommand_KIND_SERIAL, "serial-key", time.Now())
	srv.cmds <- cmd

	select {
	case key := <-srv.keys:
		if key != "serial-key" {
			t.Fatalf("tunnel opened with key %q", key)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the agent did not open the tunnel")
	}

	// The pretend guest prints its login prompt: guest -> server.
	var got strings.Builder
	deadline := time.After(3 * time.Second)
	for !strings.Contains(got.String(), "login: ") {
		select {
		case f := <-srv.frames:
			got.Write(f)
		case <-deadline:
			t.Fatalf("no prompt, got %q", got.String())
		}
	}
	if !strings.Contains(got.String(), "fake serial console") {
		t.Fatalf("banner = %q", got.String())
	}
}

func TestNetworkCommandsReportTheResourcesAgain(t *testing.T) {
	srv := newCmdServer()
	hv := fake.New(fake.Config{AgentID: "a1", HostUUID: "h1", Hostname: "kvm1", VMs: 1})
	runAgent(t, srv, agent.Options{Hypervisor: hv})
	expectReport(t, srv.got, 1)
	nextEvent(t, srv.got) // heartbeat

	names := func() map[string]*agentv1.HostResources_Network {
		res, err := events.ParseHostResources(nextEvent(t, srv.got))
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]*agentv1.HostResources_Network{}
		for _, n := range res.GetNetworks() {
			out[n.GetName()] = n
		}
		return out
	}

	create, _ := events.NewCreateNetwork(&agentv1.CreateNetworkCommand{
		Name: "lab", Mode: agentv1.CreateNetworkCommand_MODE_NAT, Address: "192.168.150.1/24", Dhcp: true, Start: true,
	}, time.Now())
	srv.cmds <- create
	if res := nextResult(t, srv.got, create.GetId()); res.GetStatus() != agentv1.CommandResult_STATUS_OK {
		t.Fatalf("create = %v", res)
	}
	if n := names()["lab"]; n == nil || !n.GetActive() || !n.GetDhcp() {
		t.Fatalf("lab = %v", n)
	}

	// An active network is not deleted, and nothing is reported for the refusal.
	del, _ := events.NewNetworkAction("lab", agentv1.NetworkActionCommand_ACTION_DELETE, time.Now())
	srv.cmds <- del
	if res := nextResult(t, srv.got, del.GetId()); res.GetErrorCode() != agentv1.CommandResult_ERROR_CODE_INVALID_STATE {
		t.Fatalf("delete active = %v", res)
	}

	stop, _ := events.NewNetworkAction("lab", agentv1.NetworkActionCommand_ACTION_STOP, time.Now())
	srv.cmds <- stop
	nextResult(t, srv.got, stop.GetId())
	if n := names()["lab"]; n == nil || n.GetActive() {
		t.Fatalf("lab after stop = %v", n)
	}

	del2, _ := events.NewNetworkAction("lab", agentv1.NetworkActionCommand_ACTION_DELETE, time.Now())
	srv.cmds <- del2
	nextResult(t, srv.got, del2.GetId())
	if _, ok := names()["lab"]; ok {
		t.Fatal("lab still listed after delete")
	}
}

func TestDeleteVMTellsTheServerTheVMIsGone(t *testing.T) {
	srv := newCmdServer()
	hv := fake.New(fake.Config{AgentID: "a1", HostUUID: "h1", Hostname: "kvm1", VMs: 2})
	runAgent(t, srv, agent.Options{Hypervisor: hv})
	expectReport(t, srv.got, 2)
	nextEvent(t, srv.got) // heartbeat

	vm := "h1-a1-vm-1"
	del, _ := events.NewDeleteVM(vm, true, nil, time.Now())
	srv.cmds <- del
	if res := nextResult(t, srv.got, del.GetId()); res.GetStatus() != agentv1.CommandResult_STATUS_OK {
		t.Fatalf("result = %v", res)
	}
	gone, err := events.ParseVM(nextEvent(t, srv.got))
	if err != nil || gone.GetUuid() != vm || gone.GetChange() != agentv1.Vm_CHANGE_REMOVED {
		t.Fatalf("expected the VM reported as removed: %v %v", gone, err)
	}
	if _, err := hv.GetVM(context.Background(), vm); err == nil {
		t.Fatal("the VM is still there")
	}
}

func TestListVolumesAnswersThenReportsThePool(t *testing.T) {
	srv := newCmdServer()
	runAgent(t, srv, agent.Options{Hypervisor: fake.New(fake.Config{AgentID: "a1", HostUUID: "h1", Hostname: "kvm1"})})
	expectReport(t, srv.got, 0)
	nextEvent(t, srv.got) // heartbeat

	list, _ := events.NewListVolumes("iso", time.Now())
	srv.cmds <- list
	if res := nextResult(t, srv.got, list.GetId()); res.GetStatus() != agentv1.CommandResult_STATUS_OK {
		t.Fatalf("result = %v", res)
	}
	vols, err := events.ParsePoolVolumes(nextEvent(t, srv.got))
	if err != nil || vols.GetPool() != "iso" || len(vols.GetVolumes()) != 2 {
		t.Fatalf("volumes = %v, %v", vols, err)
	}

	del, _ := events.NewDeleteVolume("iso", "debian.iso", time.Now())
	srv.cmds <- del
	nextResult(t, srv.got, del.GetId())
	nextEvent(t, srv.got) // the resources report that follows a change
	vols, err = events.ParsePoolVolumes(nextEvent(t, srv.got))
	if err != nil || len(vols.GetVolumes()) != 1 || vols.GetVolumes()[0].GetName() != "fedora.iso" {
		t.Fatalf("after delete = %v, %v", vols, err)
	}
}

func TestALongCommandSendsProgressBeforeItsResult(t *testing.T) {
	srv := newCmdServer()
	hv := fake.New(fake.Config{AgentID: "a1", HostUUID: "h1", Hostname: "kvm1", VMs: 1, CopyTime: 50 * time.Millisecond})
	if _, err := hv.ChangeVolume(context.Background(), &agentv1.ChangeVolumeCommand{
		Op: agentv1.ChangeVolumeCommand_OP_CREATE, Pool: "default", Name: "big.qcow2", Format: "qcow2", CapacityBytes: 10 << 30,
	}); err != nil {
		t.Fatal(err)
	}
	runAgent(t, srv, agent.Options{Hypervisor: hv})
	expectReport(t, srv.got, 1)
	nextEvent(t, srv.got) // heartbeat

	clone, _ := events.NewChangeVolume(&agentv1.ChangeVolumeCommand{
		Op: agentv1.ChangeVolumeCommand_OP_CLONE, Pool: "default", Name: "big.qcow2", NewName: "copy.qcow2",
	}, time.Now())
	srv.cmds <- clone

	var progressed []*agentv1.CommandProgress
	for {
		ev := nextEvent(t, srv.got)
		if ev.GetType() == events.TypeCommandProgress {
			if events.CorrelationID(ev) != clone.GetId() {
				t.Fatalf("progress belongs to %q, not the command", events.CorrelationID(ev))
			}
			p, err := events.ParseCommandProgress(ev)
			if err != nil {
				t.Fatal(err)
			}
			progressed = append(progressed, p)
			continue
		}
		res, err := events.ParseCommandResult(ev)
		if err != nil || res.GetStatus() != agentv1.CommandResult_STATUS_OK {
			t.Fatalf("result = %v %v", res, err)
		}
		break
	}
	if len(progressed) == 0 {
		t.Fatal("no progress came before the result")
	}
	p := progressed[0]
	if p.GetStep() != "copying" || p.GetBytesTotal() != 10<<30 || p.Percent == nil {
		t.Fatalf("progress = %v", p)
	}
}

func TestACommandThatFailsKeepsItsErrorCode(t *testing.T) {
	srv := newCmdServer()
	hv := fake.New(fake.Config{AgentID: "a1", HostUUID: "h1", Hostname: "kvm1", VMs: 1})
	runAgent(t, srv, agent.Options{Hypervisor: hv})
	expectReport(t, srv.got, 1)
	nextEvent(t, srv.got) // heartbeat

	create := &agentv1.ChangeVolumeCommand{Op: agentv1.ChangeVolumeCommand_OP_CREATE, Pool: "default", Name: "dup.qcow2", Format: "qcow2", CapacityBytes: 1 << 30}
	for i := 0; i < 2; i++ {
		cmd, _ := events.NewChangeVolume(create, time.Now())
		srv.cmds <- cmd
		var res *agentv1.CommandResult
		for res == nil {
			ev := nextEvent(t, srv.got)
			if r, err := events.ParseCommandResult(ev); err == nil {
				res = r
			}
		}
		if i == 0 && res.GetStatus() != agentv1.CommandResult_STATUS_OK {
			t.Fatalf("first create = %v", res)
		}
		if i == 1 && res.GetErrorCode() != agentv1.CommandResult_ERROR_CODE_ALREADY_EXISTS {
			t.Fatalf("second create = %v", res)
		}
	}
}

// resultSkippingProgress reads events until the result of command id (progress comes first) and returns
// it.
func resultSkippingProgress(t *testing.T, ch <-chan *cloudeventsv1.CloudEvent, id string) (*agentv1.CommandResult, []string) {
	t.Helper()
	var steps []string
	for {
		ev := nextEvent(t, ch)
		if ev.GetType() == events.TypeCommandProgress {
			p, err := events.ParseCommandProgress(ev)
			if err != nil {
				t.Fatal(err)
			}
			steps = append(steps, p.GetStep())
			continue
		}
		res, err := events.ParseCommandResult(ev)
		if err != nil || events.CorrelationID(ev) != id {
			t.Fatalf("expected the result of %s: %s %v", id, ev.GetType(), err)
		}
		return res, steps
	}
}

func TestSnapshotCommandsReportTheVMAndItsSnapshotsAgain(t *testing.T) {
	srv := newCmdServer()
	hv := fake.New(fake.Config{AgentID: "a1", HostUUID: "h1", Hostname: "kvm1", VMs: 1})
	runAgent(t, srv, agent.Options{Hypervisor: hv})
	expectReport(t, srv.got, 1) // VM 0 has two snapshots, listed after the sync marker
	nextEvent(t, srv.got)       // heartbeat
	vm := "h1-a1-vm-0"

	// The VM, then its list, after the result.
	reemit := func(wantCount, wantSnaps int) *agentv1.Vm {
		t.Helper()
		got, err := events.ParseVM(nextEvent(t, srv.got))
		if err != nil || got.GetUuid() != vm || got.GetChange() != agentv1.Vm_CHANGE_MODIFIED || int(got.GetSnapshotCount()) != wantCount {
			t.Fatalf("expected the VM with %d snapshots: %v %v", wantCount, got, err)
		}
		list, err := events.ParseVMSnapshots(nextEvent(t, srv.got))
		if err != nil || list.GetVmUuid() != vm || len(list.GetSnapshots()) != wantSnaps {
			t.Fatalf("expected %d snapshots: %v %v", wantSnaps, list, err)
		}
		return got
	}

	create, _ := events.NewCreateSnapshot(&agentv1.CreateSnapshotCommand{VmUuid: vm, Name: "live", Memory: true}, time.Now())
	srv.cmds <- create
	res, steps := resultSkippingProgress(t, srv.got, create.GetId())
	if res.GetStatus() != agentv1.CommandResult_STATUS_OK || res.GetData()["name"] != "live" {
		t.Fatalf("result = %v", res)
	}
	if len(steps) < 2 || steps[0] != "snapshot" || steps[len(steps)-1] != "done" {
		t.Fatalf("progress = %v", steps)
	}
	reemit(3, 3)

	del, _ := events.NewDeleteSnapshot(&agentv1.DeleteSnapshotCommand{VmUuid: vm, Name: "live"}, time.Now())
	srv.cmds <- del
	if res := nextResult(t, srv.got, del.GetId()); res.GetStatus() != agentv1.CommandResult_STATUS_OK {
		t.Fatalf("delete = %v", res)
	}
	reemit(2, 2)

	revert, _ := events.NewRevertSnapshot(&agentv1.RevertSnapshotCommand{VmUuid: vm, Name: "snap-1"}, time.Now())
	srv.cmds <- revert
	if res := nextResult(t, srv.got, revert.GetId()); res.GetStatus() != agentv1.CommandResult_STATUS_OK {
		t.Fatalf("revert = %v", res)
	}
	reemit(2, 2)

	// A refused one reports nothing: the next event is the answer to the following command.
	dup, _ := events.NewCreateSnapshot(&agentv1.CreateSnapshotCommand{VmUuid: vm, Name: "snap-1"}, time.Now()) // the revert left the VM shut off
	srv.cmds <- dup
	if res := nextResult(t, srv.got, dup.GetId()); res.GetErrorCode() != agentv1.CommandResult_ERROR_CODE_ALREADY_EXISTS {
		t.Fatalf("duplicate = %v", res)
	}
	ping, _ := events.NewPing("x", time.Now())
	srv.cmds <- ping
	nextResult(t, srv.got, ping.GetId())
}

func TestSetAutostartReportsTheVMAndUndefineTellsItIsGone(t *testing.T) {
	srv := newCmdServer()
	hv := fake.New(fake.Config{AgentID: "a1", HostUUID: "h1", Hostname: "kvm1", VMs: 3})
	runAgent(t, srv, agent.Options{Hypervisor: hv})
	expectReport(t, srv.got, 3)
	nextEvent(t, srv.got) // heartbeat

	auto, _ := events.NewSetAutostart(&agentv1.SetAutostartCommand{VmUuid: "h1-a1-vm-1", Autostart: true}, time.Now())
	srv.cmds <- auto
	if res := nextResult(t, srv.got, auto.GetId()); res.GetStatus() != agentv1.CommandResult_STATUS_OK {
		t.Fatalf("result = %v", res)
	}
	vm, err := events.ParseVM(nextEvent(t, srv.got))
	if err != nil || vm.GetUuid() != "h1-a1-vm-1" || !vm.GetAutostart() {
		t.Fatalf("expected the VM with autostart: %v %v", vm, err)
	}

	undef, _ := events.NewUndefineVM(&agentv1.UndefineVmCommand{VmUuid: "h1-a1-vm-2", RequireShutoff: true}, time.Now())
	srv.cmds <- undef
	if res := nextResult(t, srv.got, undef.GetId()); res.GetStatus() != agentv1.CommandResult_STATUS_OK {
		t.Fatalf("result = %v", res)
	}
	gone, err := events.ParseVM(nextEvent(t, srv.got))
	if err != nil || gone.GetUuid() != "h1-a1-vm-2" || gone.GetChange() != agentv1.Vm_CHANGE_REMOVED {
		t.Fatalf("expected the VM reported as removed: %v %v", gone, err)
	}
}
