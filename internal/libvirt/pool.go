package libvirt

import (
	"cmp"
	"context"
	"encoding/xml"
	"fmt"

	"github.com/virtmm/svmm-agent/internal/domainxml"
	"github.com/virtmm/svmm-agent/internal/hypervisor"
	"github.com/virtmm/svmm-agent/internal/progress"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
	"google.golang.org/protobuf/proto"
)

// StoragePool is the part of a libvirt storage pool the agent uses. Free releases it.
type StoragePool interface {
	Active() (bool, error)
	Start() error
	// Stop deactivates the pool.
	Stop() error
	// Undefine removes the definition of an inactive pool; the volumes stay on disk.
	Undefine() error
	SetAutostart(on bool) error
	Refresh() error
	// DeleteVolumes deletes every volume of the (active) pool.
	DeleteVolumes() error
	// TargetPath is the directory the pool's volumes live in.
	TargetPath() (string, error)
	// Type is the libvirt pool type ("dir", "netfs", "logical", ...).
	Type() (string, error)
	// Build is libvirt's pool build: for a dir or netfs pool it creates the target directory
	// (the mount point of a netfs pool). Only valid while the pool is inactive.
	Build() error
	Free() error
}

// CreatePool defines a storage pool and starts it when asked. A pool defined but not
// started is kept, so a start failure (an unreachable NFS server, say) can be seen and
// fixed from the host page. Autostart is set after the definition.
func (h *Hypervisor) CreatePool(_ context.Context, cmd *agentv1.CreatePoolCommand) error {
	cmd, err := h.withPoolTarget(cmd)
	if err != nil {
		return err
	}
	pxml, err := domainxml.BuildPool(cmd)
	if err != nil {
		return err
	}
	c, err := h.connection()
	if err != nil {
		return err
	}
	if existing, err := c.LookupPool(cmd.GetName()); err == nil {
		_ = existing.Free()
		return fmt.Errorf("%w: a pool named %q exists", errInvalidPool, cmd.GetName())
	}
	p, err := c.DefinePool(pxml)
	if err != nil {
		return err
	}
	defer func() { _ = p.Free() }()
	if cmd.GetAutostart() {
		if err := p.SetAutostart(true); err != nil {
			_ = p.Undefine()
			return err
		}
	}
	if cmd.GetStart() {
		return startPool(p)
	}
	return nil
}

// startPool starts an inactive pool. A dir or netfs pool is built first, which creates its
// target directory: libvirt does not, and mounting an NFS share on a directory that does not
// exist fails ("mount point does not exist"). Build is idempotent for these types (an existing
// directory is kept). Other types are never built: building an fs, disk or logical pool can
// format or partition a device.
func startPool(p StoragePool) error {
	typ, err := p.Type()
	if err != nil {
		return err
	}
	if typ == "dir" || typ == "netfs" {
		if err := p.Build(); err != nil {
			return err
		}
	}
	return p.Start()
}

// withPoolTarget applies the host's pool roots: a directory or NFS pool lives at <root>/<name>.
// An empty target becomes that; any other must be exactly that, so a caller cannot put a pool on
// /etc and have libvirt list, delete and resize its files as root. The command is copied.
func (h *Hypervisor) withPoolTarget(cmd *agentv1.CreatePoolCommand) (*agentv1.CreatePoolCommand, error) {
	switch cmd.GetType() {
	case agentv1.CreatePoolCommand_TYPE_DIR, agentv1.CreatePoolCommand_TYPE_NETFS:
	default:
		return cmd, nil
	}
	target := cmd.GetTargetPath()
	if target == "" {
		t, err := h.pools.Target(cmd.GetName())
		if err != nil {
			return nil, refuse("%v", err)
		}
		target = t
	}
	if err := h.pools.CheckTarget(cmd.GetName(), target); err != nil {
		return nil, refuse("%v", err)
	}
	out := proto.Clone(cmd).(*agentv1.CreatePoolCommand)
	out.TargetPath = target
	return out, nil
}

// PoolAction starts, stops, refreshes or deletes a storage pool, or changes its autostart.
// Start, stop and autostart are idempotent. Delete stops an active pool first and is
// refused with ErrInvalidState while a VM has a disk in the pool; with deleteVolumes the
// volumes are deleted before the pool is removed.
func (h *Hypervisor) PoolAction(ctx context.Context, name string, action agentv1.PoolActionCommand_Action, deleteVolumes bool) error {
	c, err := h.connection()
	if err != nil {
		return err
	}
	p, err := c.LookupPool(name)
	if err != nil {
		if isNoStorage(err) {
			return hypervisor.ErrNotFound
		}
		return err
	}
	defer func() { _ = p.Free() }()

	active, err := p.Active()
	if err != nil {
		return err
	}
	switch action {
	case agentv1.PoolActionCommand_ACTION_START:
		if active {
			return nil
		}
		return startPool(p)
	case agentv1.PoolActionCommand_ACTION_STOP:
		if !active {
			return nil
		}
		if err := h.poolAnswers(ctx, c, name); err != nil {
			return err
		}
		return p.Stop()
	case agentv1.PoolActionCommand_ACTION_AUTOSTART_ON:
		return p.SetAutostart(true)
	case agentv1.PoolActionCommand_ACTION_AUTOSTART_OFF:
		return p.SetAutostart(false)
	case agentv1.PoolActionCommand_ACTION_REFRESH:
		if !active {
			return hypervisor.ErrInvalidState
		}
		if err := h.poolAnswers(ctx, c, name); err != nil {
			return err
		}
		return p.Refresh()
	case agentv1.PoolActionCommand_ACTION_DELETE:
		if err := h.poolAnswers(ctx, c, name); err != nil {
			return err
		}
		return deletePool(ctx, c, p, name, active, deleteVolumes)
	}
	return hypervisor.ErrUnsupported
}

func deletePool(ctx context.Context, c Conn, p StoragePool, name string, active, deleteVolumes bool) error {
	target, err := p.TargetPath()
	if err != nil {
		return err
	}
	vm, err := vmInPool(c, name, target)
	if err != nil {
		return fmt.Errorf("checking the VMs that use the pool: %w", err)
	}
	if vm != "" {
		return fmt.Errorf("%w: VM %q has a disk in the pool", hypervisor.ErrInUse, vm)
	}
	seq := progress.NewSequence(ctx, btoi(deleteVolumes && active)+btoi(active)+1)
	if deleteVolumes && active {
		seq.Next("volumes", "Deleting the volumes of the pool")
		if err := p.DeleteVolumes(); err != nil {
			return err
		}
	}
	if active {
		seq.Next("stop", "Stopping the pool")
		if err := p.Stop(); err != nil {
			return err
		}
	}
	seq.Next("undefine", "Removing the pool")
	return p.Undefine()
}

// vmInPool is the name of a VM with a disk or CD-ROM in the pool (a file under its
// directory, or a volume source naming the pool), or "". A domain it cannot read is an
// error: deleting a pool is refused when it cannot be shown to be unused.
func vmInPool(c Conn, pool, target string) (string, error) {
	doms, err := c.ListDomains()
	if err != nil {
		return "", err
	}
	found, firstErr := "", error(nil)
	for _, d := range doms {
		cfg, xerr := d.ConfigXML()
		name, _ := d.Name()
		_ = d.Free()
		if found != "" {
			continue
		}
		var doc struct {
			Disks []struct {
				Source struct {
					File string `xml:"file,attr"`
					Pool string `xml:"pool,attr"`
				} `xml:"source"`
			} `xml:"devices>disk"`
		}
		if xerr == nil {
			xerr = xml.Unmarshal([]byte(cfg), &doc)
		}
		if xerr != nil {
			firstErr = cmp.Or(firstErr, xerr)
			continue
		}
		for _, dk := range doc.Disks {
			if dk.Source.Pool == pool || domainxml.InPool(target, dk.Source.File) {
				found = name
				break
			}
		}
	}
	if found != "" {
		return found, nil
	}
	return "", firstErr
}
