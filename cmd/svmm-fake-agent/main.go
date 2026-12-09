// Command svmm-fake-agent is a development tool: it pretends to be a compute
// node (no libvirt needed) so the SVMM server and UI can be tried out.
//
//	svmm-fake-agent -insecure -host-uuid host-1 -hostname kvm1 -vms 5
//	svmm-fake-agent -insecure -host-uuid host-1 -hostname kvm1 -session -user alice -agent-id svma-host-1-alice
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"google.golang.org/grpc"

	"github.com/virtmm/svmm-agent/internal/agent"
	"github.com/virtmm/svmm-agent/internal/fake"
	"github.com/virtmm/svmm-agent/internal/transport"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "svmm-fake-agent:", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		server   = flag.String("server", "localhost:50051", "SVMM gRPC address")
		insec    = flag.Bool("insecure", false, "disable TLS (development only)")
		tlsCert  = flag.String("tls-cert", "", "agent certificate (PEM); its common name must be the agent id")
		tlsKey   = flag.String("tls-key", "", "agent private key (PEM)")
		tlsCA    = flag.String("tls-ca", "", "CA that signed the server certificate (PEM)")
		tlsName  = flag.String("tls-server-name", "", "name to check the server certificate against (default: the host of -server)")
		agentID  = flag.String("agent-id", "svma-fake-1", "agent ID")
		hostUUID = flag.String("host-uuid", "fake-host-1", "hardware UUID of the pretend machine")
		hostname = flag.String("hostname", "fake-kvm", "host name")
		session  = flag.Bool("session", false, "report a qemu:///session connection")
		user     = flag.String("user", "", "session user")
		vms      = flag.Int("vms", 3, "number of VMs to report")
		vncAddr  = flag.String("vnc-addr", "", "host:port of a local VNC server (for example a qemu -vnc :1 or a Xvnc) that every running fake VM relays its console to")
		interval = flag.Duration("heartbeat-interval", 30*time.Second, "heartbeat interval")
		copyTime = flag.Duration("copy-time", 0, "how long a pretend volume copy takes, to see the progress of a clone (for example 20s)")
	)
	flag.Parse()

	creds, err := transport.Credentials(transport.Files{Cert: *tlsCert, Key: *tlsKey, CA: *tlsCA, ServerName: *tlsName}, *agentID, *insec)
	if err != nil {
		return err
	}
	conn, err := grpc.NewClient(*server, grpc.WithTransportCredentials(creds))
	if err != nil {
		return err
	}
	defer conn.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// The same agent code as the real binary, with an in-memory hypervisor: it
	// reports the machine and VMs and executes ping, start_vm, stop_vm, reboot_vm, pause_vm, resume_vm and full_refresh.
	a := agent.New(agentv1.NewAgentServiceClient(conn), agent.Options{
		AgentID:           *agentID,
		HeartbeatInterval: *interval,
		UsageInterval:     agent.DefaultUsageInterval,
		ResourcesInterval: agent.DefaultResourcesInterval,
		AddressesInterval: agent.DefaultAddressesInterval,
		WatchInterval:     agent.DefaultWatchInterval,
		Hypervisor: fake.New(fake.Config{
			CopyTime: *copyTime,
			AgentID:  *agentID, HostUUID: *hostUUID, Hostname: *hostname, VNCAddr: *vncAddr,
			Session: *session, User: *user, VMs: *vms,
		}),
	})
	fmt.Printf("reporting %d VMs for host %s as %s (Ctrl-C to stop)\n", *vms, *hostUUID, *agentID)
	if err := a.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}
