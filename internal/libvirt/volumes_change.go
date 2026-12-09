package libvirt

import (
	"cmp"
	"context"
	"fmt"

	"github.com/virtmm/svmm-agent/internal/domainxml"
	"github.com/virtmm/svmm-agent/internal/hypervisor"
	"github.com/virtmm/svmm-agent/internal/progress"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

// ChangeVolume creates, grows or copies a volume. For CREATE and CLONE it returns the path of
// the new volume.
func (h *Hypervisor) ChangeVolume(ctx context.Context, cmd *agentv1.ChangeVolumeCommand) (string, error) {
	if cmd.GetPool() == "" || !domainxml.ValidVolumeName(cmd.GetName()) {
		return "", fmt.Errorf("%w: a volume change needs a pool and a valid volume name", domainxml.ErrInvalidSpec)
	}
	c, err := h.connection()
	if err != nil {
		return "", err
	}
	vols, err := volumesOf(c, cmd.GetPool())
	if err != nil {
		return "", err
	}
	cur, exists := vols[cmd.GetName()]
	switch cmd.GetOp() {
	case agentv1.ChangeVolumeCommand_OP_CREATE:
		if exists {
			return "", fmt.Errorf("%w: the volume %s is in %s", hypervisor.ErrAlreadyExists, cmd.GetName(), cmd.GetPool())
		}
		return createVolume(c, cmd, vols)
	case agentv1.ChangeVolumeCommand_OP_RESIZE:
		if !exists {
			return "", hypervisor.ErrNotFound
		}
		return "", resizeVolume(c, cmd, cur)
	case agentv1.ChangeVolumeCommand_OP_CLONE:
		if !exists {
			return "", hypervisor.ErrNotFound
		}
		return cloneVolume(ctx, c, cmd, cur, vols)
	}
	return "", hypervisor.ErrUnsupported
}

// volumesOf lists a pool's volumes by name. An unknown pool is ErrNotFound.
func volumesOf(c Conn, pool string) (map[string]VolumeInfo, error) {
	list, _, err := c.ListVolumes(pool, 0)
	if err != nil {
		if isNoStorage(err) {
			return nil, hypervisor.ErrNotFound
		}
		return nil, err
	}
	out := make(map[string]VolumeInfo, len(list))
	for _, v := range list {
		out[v.Name] = v
	}
	return out, nil
}

func createVolume(c Conn, cmd *agentv1.ChangeVolumeCommand, vols map[string]VolumeInfo) (string, error) {
	format := cmp.Or(cmd.GetFormat(), "qcow2")
	switch {
	case !domainxml.ValidFormat(format):
		return "", fmt.Errorf("%w: the image format %q is invalid", domainxml.ErrInvalidSpec, format)
	case cmd.GetCapacityBytes() == 0:
		return "", fmt.Errorf("%w: a new volume needs a size", domainxml.ErrInvalidSpec)
	}
	if cmd.GetBacking() == "" {
		return c.CreateVolume(cmd.GetPool(), cmd.GetName(), format, cmd.GetCapacityBytes())
	}
	if format != "qcow2" {
		return "", fmt.Errorf("%w: only qcow2 volumes can have a backing volume", domainxml.ErrInvalidSpec)
	}
	// The backing volume is named by its name in the pool or by its path.
	backing, ok := vols[cmd.GetBacking()]
	if !ok {
		for _, v := range vols {
			if v.Path == cmd.GetBacking() {
				backing, ok = v, true
			}
		}
	}
	if !ok {
		return "", fmt.Errorf("%w: the pool has no backing volume %s", hypervisor.ErrNotFound, cmd.GetBacking())
	}
	return c.CreateBackedVolume(cmd.GetPool(), cmd.GetName(), format, cmd.GetCapacityBytes(), backing.Name)
}

func resizeVolume(c Conn, cmd *agentv1.ChangeVolumeCommand, cur VolumeInfo) error {
	switch size := cmd.GetCapacityBytes(); {
	case size < cur.Capacity:
		return fmt.Errorf("%w: a volume cannot shrink (%d to %d bytes)", domainxml.ErrInvalidSpec, cur.Capacity, size)
	case size == cur.Capacity:
		return nil
	}
	// A volume a running VM has open is grown through that VM, so the guest sees it at once.
	if d := runningUser(c, cur.Path, false); d != nil {
		defer func() { _ = d.Free() }()
		return d.BlockResize(cur.Path, cmd.GetCapacityBytes())
	}
	return c.ResizeVolume(cmd.GetPool(), cmd.GetName(), cmd.GetCapacityBytes())
}

func cloneVolume(ctx context.Context, c Conn, cmd *agentv1.ChangeVolumeCommand, cur VolumeInfo, vols map[string]VolumeInfo) (string, error) {
	newPool := cmp.Or(cmd.GetNewPool(), cmd.GetPool())
	if !domainxml.ValidVolumeName(cmd.GetNewName()) {
		return "", fmt.Errorf("%w: %q is not a valid name for the copy", domainxml.ErrInvalidSpec, cmd.GetNewName())
	}
	format := cmp.Or(cmd.GetFormat(), cur.Format, "raw")
	if !domainxml.ValidFormat(format) {
		return "", fmt.Errorf("%w: the image format %q is invalid", domainxml.ErrInvalidSpec, format)
	}
	dest := vols
	if newPool != cmd.GetPool() {
		var err error
		if dest, err = volumesOf(c, newPool); err != nil {
			return "", err
		}
	}
	if _, taken := dest[cmd.GetNewName()]; taken {
		return "", fmt.Errorf("%w: the volume %s is in %s", hypervisor.ErrAlreadyExists, cmd.GetNewName(), newPool)
	}
	if d := runningUser(c, cur.Path, true); d != nil {
		name, _ := d.Name()
		_ = d.Free()
		return "", fmt.Errorf("%w: %s is running and writes the volume; stop it first", hypervisor.ErrInUse, name)
	}
	total := cmp.Or(cur.Allocation, cur.Capacity)
	progress.Bytes(ctx, "copying", "Copying "+cmd.GetName(), 0, total)
	stop := watchCopy(ctx, c, newPool, cmd.GetNewName(), total)
	defer stop()
	return c.CloneVolume(cmd.GetPool(), cmd.GetName(), newPool, cmd.GetNewName(), format)
}

// runningUser is a running VM that has the image at path as a disk, or nil; the caller frees it.
// With writable set, VMs that have it read-only do not count.
func runningUser(c Conn, path string, writable bool) Domain {
	doms, err := c.ListDomains()
	if err != nil {
		return nil
	}
	var found Domain
	for _, d := range doms {
		if found == nil && active(d) {
			if cfg, err := d.XML(); err == nil && usesDisk(cfg, path, writable) {
				found = d
				continue
			}
		}
		_ = d.Free()
	}
	return found
}

func usesDisk(domainXML, path string, writable bool) bool {
	for _, b := range diskBlocks(domainXML) {
		if src, _ := b.source(); src == path && !(writable && b.def.ReadOnly != nil) {
			return true
		}
	}
	return false
}
