# svmm-agent

The SVMM agent runs on a compute node and talks to the SVMM server over **gRPC**.
The wire contract (CloudEvents carried on one bidirectional stream) lives in
[svmm-proto](https://github.com/virtmm/svmm-proto).

**Status:** working agent for libvirt hosts. It registers the host (hardware, capabilities, topology, NUMA, devices, networks, pools), reports every VM and its changes (libvirt events, with a periodic comparison as the safety net), usage, addresses and snapshots, announces a deliberate stop (`goodbye`) and carries out the server's commands (VM lifecycle, create and define, disks, interfaces, CD-ROM, shared directories, volumes, pools, networks, snapshots, autostart, undefine, consoles). Most commands are tested with mocks and the fake agent; what was tried on a real libvirt host is listed in the server's `TODO.md`. See [Moving functionality](#moving-functionality) for what is left of the old bridge.

## Build and run

Requires the Go version in `go.mod` (1.26) and, for the real agent, the libvirt development headers (see *Building and CI*).

```
make build
./bin/svmm-agent -server localhost:1139 -insecure
```

The channel uses mutual TLS (see below). `-insecure` (or `SVMM_INSECURE=true`) turns it off and is
for development only: it is logged at every connection attempt, and the server must be started
with `GRPC_TLS=false` too.

## Trying the server without libvirt

`make build` also builds `bin/svmm-fake-agent`, a development tool that pretends to be a compute node and reports it with VMs (registration, one event per VM, sync-complete, then heartbeats). **By default it is a healthy KVM host** (a captured openSUSE Leap 16.1 machine, made anonymous and built in: libvirt 12.4, UEFI, virtiofs, every disk bus and image format, a default network and pool, vhostmd running), so any number of fake hosts agree and a cluster of them shows no errors. A host with a problem is only made on request, with `-odd`:

```
./bin/svmm-fake-agent -server localhost:1139 -insecure -host-uuid host-1 -hostname kvm1 -vms 5
# a second, session connection of the same machine:
./bin/svmm-fake-agent -server localhost:1139 -insecure -agent-id svma-host-1-alice \
  -host-uuid host-1 -hostname kvm1 -session -user alice -vms 2
# a host with a problem, on request (see -h): cpu, arch, libvirt, vhostmd; storage and network
# differences: net-missing, net-inactive, net-differs, pool-inactive, pool-full, pool-differs, pool-extra
./bin/svmm-fake-agent -server localhost:1139 -insecure -agent-id svma-odd -host-uuid odd -hostname odd -odd cpu
```

### Fake hosts that look like a real one

To try clusters (compatibility checks, adoption, scheduling) with several hosts, capture what a
real host reports and start fake hosts that copy that one instead of the built-in one:

```
# on the real host (needs libvirt): writes the registration and the resources as JSON
svmm-agent -dump-profile lab-host.json

# any number of fake hosts of that kind; each has its own UUID, name, agent id and MAC addresses
./bin/svmm-fake-agent -profile lab-host.json -agent-id svma-demo-1 -host-uuid demo-host-1 \
  -hostname demo-kvm1 -server localhost:1139 -insecure

# or a whole cluster with scripts/fake-cluster.sh (see its header): start N hosts (without -p they
# are copies of the built-in healthy host), make the cluster through the REST API; add -odd 3:cpu
# to make host 3 a different kind and see the refusal. -odd takes arch, libvirt and vhostmd too
scripts/fake-cluster.sh start -p lab-host.json -n 3 -prefix demo -server lab.local:1139 \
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
| `-server` | `SVMM_SERVER_ADDR` | `localhost:1139` | gRPC server, `host:port` (name or IP address); without a port, `1139` |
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
`command.result` carrying the command's id. Implemented: `ping`, `start_vm`, `stop_vm`, `reboot_vm`, `pause_vm`, `resume_vm`, `open_console`, `define_vm`, `create_vm`, `clone_vm` (full copy of a shut-off VM: disks, UEFI variable store, new UUID and MACs; `internal/libvirt/clone.go`), `delete_vm`, `undefine_vm`, `set_autostart`, `change_disk`, `change_interface`, `change_media`, `change_filesystem`, `list_volumes`, `change_volume` (create, resize, clone, and download from an https URL into a file pool: SHA-256 required, no private addresses, `qemu-img` check; `internal/imagefetch`, `internal/imagecheck`), `delete_volume`, `create_pool`, `pool_action`, `create_network`, `network_action`, `create_snapshot`, `revert_snapshot`, `delete_snapshot` and `full_refresh` (message definitions in `svmm-proto`).
`open_console` (VNC, system connections only) answers first, then opens a `ConsoleTunnel` stream
and relays to the VM's VNC unix socket or loopback port; the fake agent takes `-vnc-addr` for this.
A state the command does not allow (rebooting a VM that is shut off) fails with `INVALID_STATE`;
pausing a paused VM and resuming a running one succeed. After a VM command the agent
also reports the VM's new state, and after `full_refresh` it resends registration, every VM and
the sync marker.

`set_autostart` (not for a transient VM) and `undefine_vm` (with `require_shutoff` and the
NVRAM, snapshot metadata and managed save options; the disks stay) edit the VM's definition.
`change_vm_settings` edits the saved definition (name, memory, vCPUs, firmware, secure boot, boot order; only the fields that are set; refuses what the definition does not allow, with nothing changed; mocks only). `create_snapshot`, `revert_snapshot` and `delete_snapshot` manage its snapshots: an internal
snapshot needs qcow2 disks (otherwise `INVALID_STATE`), `memory` and `quiesce` need a running VM,
and an external snapshot is disk-only with new overlay files. Reverting to, or deleting, an
external snapshot works on a shut-off VM only (it discards or merges overlay files with `qemu-img`;
a memory snapshot is `UNSUPPORTED`; mocks only). `delete_vm` with `remove_snapshot_files` also
deletes the files the VM's snapshots left; `clone_vm` refuses a VM that has snapshots. These need the
optional `hypervisor.DefinitionManager` and `hypervisor.SnapshotManager` interfaces (libvirt and
the fake agent have them). After each, the agent resends the VM and, for snapshot commands, its
snapshot list.

The agent reaches the machine only through `internal/hypervisor.Hypervisor`
(`Registration`, `ListVMs`, `GetVM`, `StartVM`, `StopVM`; start and stop must be idempotent):

| Implementation | Used by | Notes |
|---|---|---|
| `internal/libvirt` (CGO) | `svmm-agent` | The real hypervisor, passed as `Options.Hypervisor` in `cmd/svmm-agent`. |
| `internal/fake` | `svmm-fake-agent`, tests | In-memory machine with VMs whose state changes on start/stop. |
| `hypervisor.Unsupported` | fallback, tests | Reports nothing; `ping` works, other commands answer `unsupported`. |

`internal/commands` runs one command (with a 60 s timeout) and maps hypervisor errors to result
codes; `internal/agent` wires it to the stream.

### Storage checks (0.10.0)

The agent checks on the host what the server cannot see. Every check refuses with a message that names the cause, and nothing is changed.

- **Paths:** a path given to `create_vm` (existing disk, ISO), `define_vm`, `change_disk` or `change_media` must be a volume of an *active* storage pool, and so must every backing file and external data file of its image (read from the image header with `qemu-img`, as QEMU reads it). A link out of its pool, an image whose content is not of the declared format, a VMDK in several files, header names that QEMU reads as a protocol, `<slices>` and disk types other than file, block, volume and network are refused. A file copied into a pool behind libvirt's back is found after a pool refresh.
- **Deletes:** deleting a volume, a VM with its storage, a disk with its image or a VM's snapshot files reads the saved and the running definition of every VM of the host and the images below each disk, and refuses while a VM or another image still needs the file (`IN_USE`, the message names it). Images are deleted from the top down, and the base of an image that stays is kept. When a check cannot run, the delete is refused.
- **Storage that hangs:** the storage is asked first, with the time limit of the command (30 seconds at most), and libvirt is called only when it answers; a path that no pool holds refreshes only the pools that may hold it. After 16 questions about one directory without an answer the next one fails at once. `qemu-img info` stops after 30 seconds.
- **NFS pools (`netfs`) and `root_squash`:** an NFS server does not let root write, by default. New volumes are made as the owner of the directory of the share, so give that directory to the user QEMU runs as. Creating and cloning volumes and starting VMs then work. Growing a volume, a volume built on another one and a copy from a local pool still run as root in libvirt and fail; they work when root is that user on the server too: `root_squash,anonuid=UID,anongid=GID`, with the numbers of `id qemu` (107 on openSUSE Leap 16; they must be the same on every host). A new raw volume on such a pool does not reserve its space.
- **Keepalive:** the agent asks the server for a sign of life every 30 seconds (gRPC keepalive), so a server that hangs or a cut network is noticed.

Tried on a real host (Raspberry Pi 5, Ubuntu 26.10, libvirt 12.6, run as root): a disk path outside the pools is refused, a path inside one is accepted, deleting a volume that a VM uses or that another volume is built on is refused, deleting the top volume and then the base works. The hang limits and the keepalive were tested with mocks only. A run as an ordinary user cannot read qemu's disks (clone fails): run the agent as root, as the package does.

### VM tuning (SAP and other pinned workloads)

`create_vm` accepts `VmSpec.Tuning` (proto v0.3.0, see `svmm-proto/docs/tuning.md`): vCPU topology, `vcpupin`, `emulatorpin`, I/O threads, guest NUMA cells (optionally bound strictly to a host node), huge pages, locked memory, no balloon, cache passthrough and the vhostmd channel. `internal/domainxml/tuning.go` validates it and `internal/libvirt/topology.go` (`tuningTopology`) gives it the host's CPUs, NUMA nodes and huge page sizes, so a request the host cannot honour is refused *before* the disk is created. A session connection refuses pinning, huge pages and locked memory. A spec without tuning builds the same XML as before. `change_vm_settings` (proto v0.10.0) replaces the tuning of an existing VM (`domainxml.ReplaceTuning`, checked the same way, saved for the next start). The host side of vhostmd and the operating systems that have it are in the wiki page *SAP workloads*.

### PCI passthrough

`create_vm` accepts `VmSpec.host_devices` (proto v0.11.0): PCI addresses given to the VM through VFIO. `internal/domainxml/hostdev.go` builds a managed `<hostdev mode='subsystem' type='pci' managed='yes'>` with the `vfio` driver for each, and `ValidateHostDevices` refuses, before the disk is created: a session connection, a malformed or repeated address, a device the host does not report, one not reported as assignable (or whose state is unknown), and an IOMMU group that is not complete (every other device of the group must be listed too, PCI bridges excepted). The devices come from the same report as `HostResources.devices` (`pciDevices`, with `markAssignable` from sysfs). The server picks the addresses (by address, or by vendor and product) and completes the groups; it only sends devices to agent 0.6.0 or later. Tested with mocks (fake libvirt connection, fake sysfs) and the fake agent, not on a real host.

`VmSpec.uuid` (proto v0.4.0) is written as the domain `<uuid>`; the agent refuses to define a VM when a domain with that UUID exists (`ALREADY_EXISTS`) and a malformed or nil UUID (`INVALID_PARAMS`). On a system connection the agent also reports the state of vhostmd with the host (`HostCapabilities.vhostmd`: installed, service active, virtio transport on in `/etc/vhostmd/vhostmd.conf`, `channel_path` and libvirt's channel directory; `internal/libvirt/vhostmd.go`). Tried on the lab (Leap 16.1) against the real package, service and configuration; no guest read the metrics yet.

## Moving functionality

1. Define the message in `svmm-proto` (see its `docs/adding-a-message.md`) and tag a release.
2. Bump the dependency here: `go get github.com/virtmm/svmm-proto@vX.Y.Z`.
3. Add the behaviour under `internal/` behind an interface (libvirt must be mockable) and
   handle the new event type in `internal/agent`.
4. Keep test coverage at or above 80%.

## Developing against a local svmm-proto

`go.mod` pins a release tag of `svmm-proto` (currently `v0.11.0`), never `main`. To work on the contract at the same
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
- **Host CPU vendor** (`cpu_vendor`, from libvirt's capabilities; `Intel` for the built-in healthy fake host).
- **Host resources**: NUMA topology (cells, CPUs, distances, memory), huge pages (host and per cell),
  per-device `assignable` with a reason (IOMMU, host-used devices, shared groups), and network
  detail (DHCP range, domain, static hosts, leases, IPv6).
- **Goodbye** (`io.svmm.agent.goodbye.v1`): sent on a clean shutdown with the reason (agent restart,
  reboot, poweroff) so the server can tell a planned stop from a failure.
