package libvirt

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	"github.com/virtmm/svmm-agent/internal/domainxml"
	"github.com/virtmm/svmm-agent/internal/hypervisor"
	"github.com/virtmm/svmm-agent/internal/poolpolicy"
	"github.com/virtmm/svmm-agent/internal/progress"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
	"libvirt.org/go/libvirtxml"
)

// ChangeVolume creates, grows, copies or downloads a volume. For CREATE, CLONE and DOWNLOAD it returns the path of
// the new volume.
func (h *Hypervisor) ChangeVolume(ctx context.Context, cmd *agentv1.ChangeVolumeCommand) (string, error) {
	if cmd.GetPool() == "" || !domainxml.ValidVolumeName(cmd.GetName()) {
		return "", fmt.Errorf("%w: a volume change needs a pool and a valid volume name", errInvalidVolume)
	}
	c, err := h.connection()
	if err != nil {
		return "", err
	}
	if err := h.poolAnswers(ctx, c, cmd.GetPool()); err != nil {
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
		return h.createVolume(c, cmd, vols)
	case agentv1.ChangeVolumeCommand_OP_RESIZE:
		if !exists {
			return "", hypervisor.ErrNotFound
		}
		if err := h.volumeReady(ctx, c, cmd.GetPool(), cur); err != nil {
			return "", err
		}
		return "", resizeVolume(c, cmd, cur)
	case agentv1.ChangeVolumeCommand_OP_CLONE:
		if !exists {
			return "", hypervisor.ErrNotFound
		}
		if err := h.volumeReady(ctx, c, cmd.GetPool(), cur); err != nil {
			return "", err
		}
		return h.cloneVolume(ctx, c, cmd, cur, vols)
	case agentv1.ChangeVolumeCommand_OP_DOWNLOAD:
		return h.downloadVolume(ctx, c, cmd, vols)
	}
	return "", hypervisor.ErrUnsupported
}

// volumeInPool refuses a volume of a directory pool that is not really inside the pool's directory
// (a symbolic link to /etc/shadow listed as a volume, for one): libvirt would follow it and delete,
// resize or copy the host's file as root. Pools of other kinds (LVM, iSCSI) list devices, not files.
func volumeInPool(c Conn, pool, volume string) error {
	pools, err := c.ListStoragePools()
	if err != nil {
		return err
	}
	for _, p := range pools {
		if p.Name != pool {
			continue
		}
		var def libvirtxml.StoragePool
		if def.Unmarshal(p.XML) != nil || !slices.Contains(filePoolTypes, def.Type) {
			return nil
		}
		if def.Target == nil || def.Target.Path == "" {
			return refuse("pool %s has no directory", pool)
		}
		if err := poolpolicy.InPool(def.Target.Path, volume); err != nil {
			return refuse("%v", err)
		}
		return nil
	}
	return hypervisor.ErrNotFound
}

// volumeReady checks a volume before libvirt opens it: its storage and that of the images below it
// answer, and it really is in the pool (see volumeInPool).
func (h *Hypervisor) volumeReady(ctx context.Context, c Conn, pool string, vol VolumeInfo) error {
	if err := h.answers(ctx, vol.Path); err != nil { // it can be a link to other storage
		return err
	}
	if err := volumeInPool(c, pool, vol.Path); err != nil {
		return err
	}
	return h.chainAnswers(vol.Path, vol.Format)
}

// volumesOf lists a pool's volumes by name; ask poolAnswers first. An unknown pool is ErrNotFound.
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

func (h *Hypervisor) createVolume(c Conn, cmd *agentv1.ChangeVolumeCommand, vols map[string]VolumeInfo) (string, error) {
	format := cmp.Or(cmd.GetFormat(), "qcow2")
	switch {
	case !domainxml.ValidFormat(format):
		return "", fmt.Errorf("%w: the image format %q is invalid", errInvalidVolume, format)
	case cmd.GetCapacityBytes() == 0:
		return "", fmt.Errorf("%w: a new volume needs a size", errInvalidVolume)
	}
	if cmd.GetBacking() == "" {
		return c.CreateVolume(cmd.GetPool(), cmd.GetName(), format, cmd.GetCapacityBytes())
	}
	if format != "qcow2" {
		return "", fmt.Errorf("%w: only qcow2 volumes can have a backing volume", errInvalidVolume)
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
	if err := h.chainAnswers(backing.Path, backing.Format); err != nil {
		return "", err
	}
	return c.CreateBackedVolume(cmd.GetPool(), cmd.GetName(), format, cmd.GetCapacityBytes(), backing.Name)
}

func resizeVolume(c Conn, cmd *agentv1.ChangeVolumeCommand, cur VolumeInfo) error {
	switch size := cmd.GetCapacityBytes(); {
	case size < cur.Capacity:
		return fmt.Errorf("%w: a volume cannot shrink (%d to %d bytes)", errInvalidVolume, cur.Capacity, size)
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

func (h *Hypervisor) cloneVolume(ctx context.Context, c Conn, cmd *agentv1.ChangeVolumeCommand, cur VolumeInfo, vols map[string]VolumeInfo) (string, error) {
	newPool := cmp.Or(cmd.GetNewPool(), cmd.GetPool())
	if !domainxml.ValidVolumeName(cmd.GetNewName()) {
		return "", fmt.Errorf("%w: %q is not a valid name for the copy", errInvalidVolume, cmd.GetNewName())
	}
	format := cmp.Or(cmd.GetFormat(), cur.Format, "raw")
	if !domainxml.ValidFormat(format) {
		return "", fmt.Errorf("%w: the image format %q is invalid", errInvalidVolume, format)
	}
	dest := vols
	if newPool != cmd.GetPool() {
		err := h.poolAnswers(ctx, c, newPool)
		if err != nil {
			return "", err
		}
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
	stop := h.watchCopy(ctx, c, newPool, cmd.GetNewName(), total)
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
