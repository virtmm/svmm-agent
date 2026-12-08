# svmm-agent

The SVMM agent runs on a compute node and talks to the SVMM server over **gRPC**.
The wire contract (CloudEvents carried on one bidirectional stream) lives in
[svmm-proto](https://github.com/virtmm/svmm-proto).

**Status:** skeleton. The agent connects, sends a heartbeat on an interval and reconnects
with exponential backoff. Libvirt functionality is being moved over piece by piece from
the retired `amqp-libvirt-bridge` agent (VM and network status, commands, storage). See
[Moving functionality](#moving-functionality).

## Build and run

Requires Go 1.24+.

```
make build
./bin/svmm-agent -server localhost:50051 -insecure
```

The channel uses mutual TLS (see below). `-insecure` (or `SVMM_INSECURE=true`) turns it off and is
for development only: it is logged at every connection attempt, and the server must be started
with `GRPC_TLS=false` too.

## Trying the server without libvirt

`make build` also builds `bin/svmm-fake-agent`, a development tool that reports a made-up
machine and VMs (registration, one event per VM, sync-complete, then heartbeats):

```
./bin/svmm-fake-agent -server localhost:50051 -insecure -host-uuid host-1 -hostname kvm1 -vms 5
# a second, session connection of the same machine:
./bin/svmm-fake-agent -server localhost:50051 -insecure -agent-id svma-host-1-alice \
  -host-uuid host-1 -hostname kvm1 -session -user alice -vms 2
```

## Configuration

Priority: flags > environment > defaults.

| Flag | Environment | Default | |
|---|---|---|---|
| `-server` | `SVMM_SERVER_ADDR` | `localhost:50051` | gRPC server |
| `-agent-id` | `AGENT_ID` | `svma-<hostname>` | agent identity; sent as the CloudEvent `source` |
| `-heartbeat-interval` | `HEARTBEAT_INTERVAL` | `30s` | |
| `-usage-interval` | `USAGE_INTERVAL` | `10s` | CPU and memory usage reports of running VMs; `0` disables |
| `-tls-cert` | `SVMM_TLS_CERT` | `/etc/svmm-agent/pki/agent.crt` | agent certificate; its common name must equal the agent id |
| `-tls-key` | `SVMM_TLS_KEY` | `/etc/svmm-agent/pki/agent.key` | its private key |
| `-tls-ca` | `SVMM_TLS_CA` | `/etc/svmm-agent/pki/ca.crt` | CA that signed the server certificate; the only CA trusted |
| `-tls-server-name` | `SVMM_TLS_SERVER_NAME` | host of `-server` | Name the server certificate is checked against, when it is not the host you connect to (an IP address, a tunnel) |
| `-insecure` | `SVMM_INSECURE` | `false` | disable TLS (development only) |

## TLS

The server checks the agent by its certificate and knows it by the certificate's common name, so
the agent id must be that name (the agent refuses to start otherwise). TLS 1.3 is the minimum and
only the given CA is trusted. Make certificates by hand with `SVMM/scripts/dev-pki.sh`; see the wiki
Installation guide.

## Layout

```
cmd/svmm-agent/        main: wiring only
internal/config/       flags and environment
internal/agent/        stream session, heartbeats, reconnect
internal/transport/    TLS credentials (mutual TLS, CA pinning)
```

## Commands

The server sends commands on the same stream; the agent answers each with exactly one
`command.result` carrying the command's id. Implemented: `ping`, `start_vm`, `stop_vm`,
`reboot_vm`, `pause_vm`, `resume_vm`, `open_console`, `define_vm`, `create_vm`, `create_network`, `network_action` and `full_refresh` (message definitions in `svmm-proto`).
`open_console` (VNC, system connections only) answers first, then opens a `ConsoleTunnel` stream
and relays to the VM's VNC unix socket or loopback port; the fake agent takes `-vnc-addr` for this.
A state the command does not allow (rebooting a VM that is shut off) fails with `INVALID_STATE`;
pausing a paused VM and resuming a running one succeed. After a VM command the agent
also reports the VM's new state, and after `full_refresh` it resends registration, every VM and
the sync marker.

The agent reaches the machine only through `internal/hypervisor.Hypervisor`
(`Registration`, `ListVMs`, `GetVM`, `StartVM`, `StopVM`; start and stop must be idempotent):

| Implementation | Used by | Notes |
|---|---|---|
| `hypervisor.Unsupported` | `svmm-agent` today | Reports nothing; `ping` works, other commands answer `unsupported`. |
| `internal/fake` | `svmm-fake-agent`, tests | In-memory machine with VMs whose state changes on start/stop. |
| libvirt (CGO) | not yet | The next step: implement the interface and pass it as `Options.Hypervisor` in `cmd/svmm-agent`. |

`internal/commands` runs one command (with a 60 s timeout) and maps hypervisor errors to result
codes; `internal/agent` wires it to the stream.

## Moving functionality

1. Define the message in `svmm-proto` (see its `docs/adding-a-message.md`) and tag a release.
2. Bump the dependency here: `go get github.com/virtmm/svmm-proto@vX.Y.Z`.
3. Add the behaviour under `internal/` behind an interface (libvirt must be mockable) and
   handle the new event type in `internal/agent`.
4. Keep test coverage at or above 80%.

## Developing against a local svmm-proto

`go.mod` has a `replace` pointing at `../svmm-proto`. Remove it and pin a release tag
before publishing.

## License

Apache-2.0
