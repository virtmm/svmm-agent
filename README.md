# svmm-agent

The SVMM agent runs on a compute node and talks to the SVMM server over **gRPC**.
The wire contract (CloudEvents carried on one bidirectional stream) lives in
[svmm-proto](https://github.com/virtmm/svmm-proto).

**Status:** working agent for libvirt hosts. It registers the host (hardware, capabilities, topology, NUMA, devices, networks, pools), reports every VM and its changes (libvirt events, with a periodic comparison as the safety net), usage, addresses and snapshots, announces a deliberate stop (`goodbye`) and carries out the server's commands (VM lifecycle, create and define, disks, interfaces, CD-ROM, shared directories, volumes, pools, networks, snapshots, autostart, undefine, consoles). Most commands are tested with mocks and the fake agent; what was tried on a real libvirt host is listed in the server's `TODO.md`. See [Moving functionality](#moving-functionality) for what is left of the old bridge.

## Build and run

Requires the Go version in `go.mod` (1.26) and, for the real agent, the libvirt development headers (see *Building and CI*).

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

### Fake hosts that look like a real one

To try clusters (compatibility checks, adoption, scheduling) with several hosts, capture what a
real host reports and start fake hosts that copy it:

```
# on the real host (needs libvirt): writes the registration and the resources as JSON
svmm-agent -dump-profile lab-host.json

# any number of fake hosts of that kind; each has its own UUID, name, agent id and MAC addresses
./bin/svmm-fake-agent -profile lab-host.json -agent-id svma-demo-1 -host-uuid demo-host-1 \
  -hostname demo-kvm1 -server localhost:50051 -insecure

# or a whole cluster with scripts/fake-cluster.sh (see its header): start N hosts, make the
# cluster through the REST API, add -odd 3:cpu to make host 3 a different kind and see the refusal
scripts/fake-cluster.sh start -p lab-host.json -n 3 -prefix demo -server lab.local:50051 \
  -pki ~/svmm-pki -tls-server-name lab.local
scripts/fake-cluster.sh cluster -api http://lab.local:4000 -token svmm_... -name demo -n 3 -prefix demo
scripts/fake-cluster.sh stop
```

`svmm-fake-agent -dump-profile FILE` writes the profile of a fake machine (with `-profile`
applied), for trying this without libvirt. A profile names the host's hardware, MAC addresses and
storage paths: look at it before sharing it.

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
| `-goodbye-reason` | `SVMM_GOODBYE_REASON` | detected | why the agent stops: `agent_restart`, `reboot`, `poweroff`. Empty: read from `systemctl list-jobs` |
| — | `SVMM_GOODBYE_EXPECTED_SECONDS` | `0` | how long the server should expect the agent to be away |

## TLS

The server checks the agent by its certificate and knows it by the certificate's common name, so
the agent id must be that name (the agent refuses to start otherwise). TLS 1.3 is the minimum and
only the given CA is trusted. Make certificates by hand with `SVMM/scripts/dev-pki.sh`; see the wiki
Installation guide.

## Building and CI

The libvirt bindings are cgo, so building needs the libvirt development headers and `pkg-config` (`libvirt-devel` on SUSE and RHEL, `libvirt-dev` on Debian and Ubuntu); the CI workflow installs `libvirt-dev`. `make lint` fails when `gofmt -l` lists a file or `go vet` complains; `make test` is `go test -race -cover ./...` (keep 80% or more; the `libvirt` package is lower because of the real cgo adapter, everything else is tested with mocks).

## Layout

```
cmd/svmm-agent/        main: wiring only
internal/config/       flags and environment
internal/agent/        stream session, heartbeats, reconnect
internal/transport/    TLS credentials (mutual TLS, CA pinning)
```

## Commands

The server sends commands on the same stream; the agent answers each with exactly one
`command.result` carrying the command's id. Implemented: `ping`, `start_vm`, `stop_vm`, `reboot_vm`, `pause_vm`, `resume_vm`, `open_console`, `define_vm`, `create_vm`, `delete_vm`, `undefine_vm`, `set_autostart`, `change_disk`, `change_interface`, `change_media`, `change_filesystem`, `list_volumes`, `change_volume`, `delete_volume`, `create_pool`, `pool_action`, `create_network`, `network_action`, `create_snapshot`, `revert_snapshot`, `delete_snapshot` and `full_refresh` (message definitions in `svmm-proto`).
`open_console` (VNC, system connections only) answers first, then opens a `ConsoleTunnel` stream
and relays to the VM's VNC unix socket or loopback port; the fake agent takes `-vnc-addr` for this.
A state the command does not allow (rebooting a VM that is shut off) fails with `INVALID_STATE`;
pausing a paused VM and resuming a running one succeed. After a VM command the agent
also reports the VM's new state, and after `full_refresh` it resends registration, every VM and
the sync marker.

`set_autostart` (not for a transient VM) and `undefine_vm` (with `require_shutoff` and the
NVRAM, snapshot metadata and managed save options; the disks stay) edit the VM's definition.
`create_snapshot`, `revert_snapshot` and `delete_snapshot` manage its snapshots: an internal
snapshot needs qcow2 disks (otherwise `INVALID_STATE`), `memory` and `quiesce` need a running VM,
and an external snapshot is disk-only with new overlay files. Reverting to, or deleting, an
external snapshot is `UNSUPPORTED` for now (deleting only its metadata works). These need the
optional `hypervisor.DefinitionManager` and `hypervisor.SnapshotManager` interfaces (libvirt and
the fake agent have them). After each, the agent resends the VM and, for snapshot commands, its
snapshot list.

The agent reaches the machine only through `internal/hypervisor.Hypervisor`
(`Registration`, `ListVMs`, `GetVM`, `StartVM`, `StopVM`; start and stop must be idempotent):

| Implementation | Used by | Notes |
|---|---|---|
| `hypervisor.Unsupported` | `svmm-agent` today | Reports nothing; `ping` works, other commands answer `unsupported`. |
| `internal/fake` | `svmm-fake-agent`, tests | In-memory machine with VMs whose state changes on start/stop. |
| libvirt (CGO) | not yet | The next step: implement the interface and pass it as `Options.Hypervisor` in `cmd/svmm-agent`. |

`internal/commands` runs one command (with a 60 s timeout) and maps hypervisor errors to result
codes; `internal/agent` wires it to the stream.

### VM tuning (SAP and other pinned workloads)

`create_vm` accepts `VmSpec.Tuning` (proto v0.3.0, see `svmm-proto/docs/tuning.md`): vCPU topology, `vcpupin`, `emulatorpin`, I/O threads, guest NUMA cells (optionally bound strictly to a host node), huge pages, locked memory, no balloon, cache passthrough and the vhostmd channel. `internal/domainxml/tuning.go` validates it and `internal/libvirt/topology.go` (`tuningTopology`) gives it the host's CPUs, NUMA nodes and huge page sizes, so a request the host cannot honour is refused *before* the disk is created. A session connection refuses pinning, huge pages and locked memory. A spec without tuning builds the same XML as before. The host side of vhostmd and the operating systems that have it are in the wiki page *SAP workloads*.

## Moving functionality

1. Define the message in `svmm-proto` (see its `docs/adding-a-message.md`) and tag a release.
2. Bump the dependency here: `go get github.com/virtmm/svmm-proto@vX.Y.Z`.
3. Add the behaviour under `internal/` behind an interface (libvirt must be mockable) and
   handle the new event type in `internal/agent`.
4. Keep test coverage at or above 80%.

## Developing against a local svmm-proto

`go.mod` pins a release tag of `svmm-proto` (`v0.3.0`), never `main`. To work on the contract at the same
time, use a `go.work` file outside version control (`go work init . ../svmm-proto`) instead of a
`replace`; after tagging a new proto release, `go get github.com/virtmm/svmm-proto@vX.Y.Z`.

A `go.work` in the folder *above* the repositories (`use ./svmm-agent`, `use ./svmm-proto`) keeps it out of every repository. Test the pin itself with `GOWORK=off go test ./...`, so a workspace cannot hide a wrong tag. Commit the agent after the proto tag exists, or CI fails on messages the old tag lacks.

## License

Apache-2.0

## What is reported

Beyond registration, VM events and usage, the agent reports:

- **Per VM**: `autostart`, `persistent`, maximum and current memory, online and maximum vCPUs,
  snapshot count. `xml` is the **live** definition; for a running or paused VM whose saved
  definition differs, `inactive_xml` holds the saved one (a pending change). Without
  `inactive_xml` the two are the same.
- **Snapshots** (`io.svmm.agent.vm_snapshots.v1`): the whole list of a VM after the sync,
  whenever its snapshot count changes and after a snapshot command.
- **Host CPU vendor** (`cpu_vendor`, from libvirt's capabilities; `Fake` for the fake agent).
- **Host resources**: NUMA topology (cells, CPUs, distances, memory), huge pages (host and per cell),
  per-device `assignable` with a reason (IOMMU, host-used devices, shared groups), and network
  detail (DHCP range, domain, static hosts, leases, IPv6).
- **Goodbye** (`io.svmm.agent.goodbye.v1`): sent on a clean shutdown with the reason (agent restart,
  reboot, poweroff) so the server can tell a planned stop from a failure.
