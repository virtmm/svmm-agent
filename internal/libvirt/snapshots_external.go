package libvirt

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strconv"
	"strings"

	lv "libvirt.org/go/libvirt"
	"libvirt.org/go/libvirtxml"

	"github.com/virtmm/svmm-agent/internal/hypervisor"
	"github.com/virtmm/svmm-agent/internal/imagecheck"
	"github.com/virtmm/svmm-agent/internal/progress"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

// External snapshots: libvirt takes them but can neither revert to them nor delete them, so the
// agent does, on a VM that is shut off.
//
// A disk-only external snapshot S freezes the image the disk used (the base B) and makes an empty
// overlay O that the disk uses from then on: B holds the state at S, O what happened after.
//
//	revert to S: throw away O and every overlay made after it, make a new empty overlay on B
//	             under O's name, and forget the snapshots taken after S.
//	delete S:    merge O into B (qemu-img commit), point the disk at B, forget S, delete O.
//
// Nothing is deleted before the new state is in place and the VM's saved definition points at it,
// so a failure in the middle leaves a VM that still starts.

const maxChain = 64

// extDisk is one disk an external snapshot covers, as the saved definition has it now.
type extDisk struct {
	dev                 string
	overlay             string   // the file the snapshot made (O)
	chain               []string // the disk's images from the one in use now down to the last one
	idx                 int      // where overlay is in chain
	block               diskBlock
	base                string // the image below overlay (B)
	baseFmt             string
	pool                string
	basePool            string
	overlayVol, baseVol VolumeInfo
}

// above are the images newer than the snapshot's overlay.
func (e extDisk) above() []string { return e.chain[:e.idx] }

// planExternal works out, for each disk the snapshot covers, where its images are. It refuses what
// the agent cannot do before anything changes.
func (h *Hypervisor) planExternal(ctx context.Context, c Conn, d Domain, def libvirtxml.DomainSnapshot, name string) ([]*extDisk, string, error) {
	qemuImg, err := h.findTool("qemu-img")
	if err != nil {
		return nil, "", fmt.Errorf("%w: qemu-img is not installed, and external snapshots need it", hypervisor.ErrUnsupported)
	}
	run := h.imageRunner(context.Background(), qemuImg)
	if active(d) {
		return nil, "", fmt.Errorf("%w: the VM must be shut off to change an external snapshot", hypervisor.ErrInvalidState)
	}
	cfg, err := d.ConfigXML()
	if err != nil {
		return nil, "", err
	}
	blocks := diskBlocks(cfg)
	var plans []*extDisk
	if def.Disks == nil {
		return nil, qemuImg, nil
	}
	for _, sd := range def.Disks.Disks {
		if sd.Snapshot != "external" || sd.Source == nil || sd.Source.File == nil || sd.Source.File.File == "" {
			continue
		}
		blk, ok := findDisk(blocks, sd.Name)
		if !ok {
			return nil, "", fmt.Errorf("%w: the VM no longer has the disk %s that snapshot %q covers", hypervisor.ErrInvalidState, sd.Name, name)
		}
		top, _ := blk.source()
		e := &extDisk{dev: sd.Name, overlay: sd.Source.File.File, block: blk}
		// Walk the chain from the image in use down, with qemu-img: the definition's own
		// <backingStore> list is not always there.
		for cur := top; cur != ""; {
			if len(e.chain) >= maxChain || slices.Contains(e.chain, cur) {
				return nil, "", fmt.Errorf("%w: the images of disk %s do not form a chain", hypervisor.ErrInvalidState, sd.Name)
			}
			e.chain = append(e.chain, cur)
			if err := h.answers(ctx, cur); err != nil {
				return nil, "", err
			}
			next, format, err := imagecheck.Backing(run, cur)
			if err != nil {
				return nil, "", err
			}
			if cur == e.overlay {
				e.base, e.baseFmt = next, format
				break
			}
			cur = next
		}
		e.idx = slices.Index(e.chain, e.overlay)
		if e.idx < 0 {
			return nil, "", fmt.Errorf("%w: snapshot %q is not on the current chain of disk %s (it belongs to another branch)", hypervisor.ErrInvalidState, name, sd.Name)
		}
		if e.base == "" {
			return nil, "", fmt.Errorf("%w: the image %s has no base to go back to", hypervisor.ErrInvalidState, e.overlay)
		}
		plans = append(plans, e)
	}
	return plans, qemuImg, nil
}

// locate finds the pools and volumes of the images a plan touches. Every image must be a volume
// of a storage pool, because the agent deletes and makes images through libvirt only.
func (h *Hypervisor) locate(ctx context.Context, c Conn, e *extDisk, deleting bool) error {
	var ok bool
	var err error
	if e.pool, e.overlayVol, ok, err = h.volumeByPath(ctx, c, e.overlay); err != nil {
		return err
	} else if !ok {
		return fmt.Errorf("%w: %s is not a volume of a storage pool", hypervisor.ErrInvalidState, e.overlay)
	}
	if e.basePool, e.baseVol, ok, err = h.volumeByPath(ctx, c, e.base); err != nil {
		return err
	} else if !ok {
		return fmt.Errorf("%w: %s is not a volume of a storage pool", hypervisor.ErrInvalidState, e.base)
	}
	e.baseFmt = cmp.Or(e.baseFmt, e.baseVol.Format, "qcow2")
	if err := h.chainAnswers(e.base, e.baseFmt); err != nil {
		return err
	}
	if deleting {
		return nil
	}
	if e.pool != e.basePool {
		return fmt.Errorf("%w: %s and %s are in different pools (%s, %s): the new overlay must be next to its base", hypervisor.ErrInvalidState, e.overlay, e.base, e.pool, e.basePool)
	}
	for _, f := range e.chain[:e.idx] {
		if _, _, ok, err := h.volumeByPath(ctx, c, f); err != nil {
			return err
		} else if !ok {
			return fmt.Errorf("%w: %s is not a volume of a storage pool", hypervisor.ErrInvalidState, f)
		}
	}
	return nil
}

// repoint makes the saved definition use the image at path for the disk dev.
func repoint(c Conn, d Domain, dev, path, format string) error {
	cfg, err := d.ConfigXML()
	if err != nil {
		return err
	}
	blk, ok := findDisk(diskBlocks(cfg), dev)
	if !ok {
		return fmt.Errorf("%w: the VM has no disk %s", hypervisor.ErrNotFound, dev)
	}
	def := blk.def
	if def.Source == nil || def.Source.File == nil {
		return fmt.Errorf("%w: disk %s is not an image file", hypervisor.ErrInvalidState, dev)
	}
	def.Source.File.File = path
	def.BackingStore = nil
	if def.Driver == nil {
		def.Driver = &libvirtxml.DomainDiskDriver{Name: "qemu"}
	}
	def.Driver.Type = format
	x, err := def.Marshal()
	if err != nil {
		return err
	}
	return redefine(c, strings.Replace(cfg, blk.text, x, 1))
}

// snapshotTree lists the snapshots of the domain with their definitions, newest first.
type snapNode struct {
	name   string
	def    libvirtxml.DomainSnapshot
	parent string
	made   int64
}

func snapshotNodes(d Domain) []snapNode {
	det, ok := d.(domainDetails)
	if !ok {
		return nil
	}
	snaps, err := det.Snapshots()
	if err != nil {
		return nil
	}
	var out []snapNode
	for _, s := range snaps {
		var def libvirtxml.DomainSnapshot
		if def.Unmarshal(s.XML) != nil {
			continue
		}
		n := snapNode{name: cmp.Or(def.Name, s.Name), def: def}
		if def.Parent != nil {
			n.parent = def.Parent.Name
		}
		n.made, _ = strconv.ParseInt(def.CreationTime, 10, 64)
		out = append(out, n)
	}
	slices.SortStableFunc(out, func(a, b snapNode) int { return cmp.Compare(b.made, a.made) })
	return out
}

// descendants are the snapshots below name, newest first.
func descendants(nodes []snapNode, name string) []snapNode {
	below := map[string]bool{name: true}
	for changed := true; changed; {
		changed = false
		for _, n := range nodes {
			if !below[n.name] && below[n.parent] {
				below[n.name], changed = true, true
			}
		}
	}
	var out []snapNode
	for _, n := range nodes {
		if n.name != name && below[n.name] {
			out = append(out, n)
		}
	}
	return out
}

// revertExternal returns a shut-off VM to an external snapshot.
func (h *Hypervisor) revertExternal(ctx context.Context, c Conn, d Domain, sd snapshotDomain, def libvirtxml.DomainSnapshot, cmd *agentv1.RevertSnapshotCommand) error {
	if def.Memory != nil && def.Memory.Snapshot == "external" && def.Memory.File != "" {
		return fmt.Errorf("%w: snapshot %q has the guest's memory, which the agent cannot restore", hypervisor.ErrUnsupported, cmd.GetName())
	}
	plans, _, err := h.planExternal(ctx, c, d, def, cmd.GetName())
	if err != nil {
		return err
	}
	if len(plans) == 0 {
		return fmt.Errorf("%w: snapshot %q has no disk to go back to", hypervisor.ErrInvalidState, cmd.GetName())
	}
	for _, e := range plans {
		if err := h.locate(ctx, c, e, false); err != nil {
			return err
		}
		if vols, err := volumesOf(c, e.pool); err != nil {
			return err
		} else if _, taken := vols[e.overlayVol.Name+".revert"]; taken {
			return fmt.Errorf("%w: %s is in pool %s: a revert was interrupted, remove it first", hypervisor.ErrAlreadyExists, e.overlayVol.Name+".revert", e.pool)
		}
	}
	for _, e := range plans {
		step(ctx, "revert", "Reverting disk "+e.dev)
		tmpName := e.overlayVol.Name + ".revert"
		capacity := cmp.Or(e.baseVol.Capacity, e.overlayVol.Capacity)
		// 1. A new empty overlay under a temporary name, and the VM on it: from here the VM
		//    starts whatever happens next.
		tmp, err := c.CreateBackedVolume(e.pool, tmpName, "qcow2", capacity, e.baseVol.Name)
		if err != nil {
			return fmt.Errorf("making the new overlay: %w", err)
		}
		if err := repoint(c, d, e.dev, tmp, "qcow2"); err != nil {
			_ = c.DeleteVolumeByPath(tmp)
			return err
		}
		// 2. Throw away the overlay and the newer ones.
		for _, f := range e.chain[:e.idx+1] {
			if err := c.DeleteVolumeByPath(f); err != nil {
				return fmt.Errorf("deleting %s (the VM runs on %s): %w", f, tmp, err)
			}
		}
		// 3. The new overlay under the snapshot's own name, so the snapshot still describes it.
		fresh, err := c.CreateBackedVolume(e.pool, e.overlayVol.Name, "qcow2", capacity, e.baseVol.Name)
		if err != nil {
			return fmt.Errorf("making the overlay %s (the VM runs on %s): %w", e.overlay, tmp, err)
		}
		if err := repoint(c, d, e.dev, fresh, "qcow2"); err != nil {
			return err
		}
		_ = c.DeleteVolumeByPath(tmp)
		refreshPool(c, e.pool)
	}
	// The snapshots taken after this one describe images that are gone.
	for _, n := range descendants(snapshotNodes(d), cmd.GetName()) {
		if err := sd.DeleteSnapshot(n.name, lv.DOMAIN_SNAPSHOT_DELETE_METADATA_ONLY); err != nil {
			return fmt.Errorf("forgetting snapshot %q: %w", n.name, err)
		}
	}
	if cmd.GetStart() {
		step(ctx, "start", "Starting the VM")
		return d.Create()
	}
	return nil
}

// deleteExternal merges the external snapshot name (and, as asked, the ones below it) into the
// images under them, newest first.
func (h *Hypervisor) deleteExternal(ctx context.Context, c Conn, d Domain, sd snapshotDomain, def libvirtxml.DomainSnapshot, cmd *agentv1.DeleteSnapshotCommand) error {
	var targets []snapNode
	nodes := snapshotNodes(d)
	if cmd.GetWithChildren() || cmd.GetChildrenOnly() {
		targets = descendants(nodes, cmd.GetName())
	}
	if !cmd.GetChildrenOnly() {
		targets = append(targets, snapNode{name: cmd.GetName(), def: def})
	}
	// Plan every merge before the first one, so a refusal changes nothing.
	type job struct {
		node  snapNode
		qemu  string
		isExt bool
	}
	var jobs []job
	for _, t := range targets {
		if kind, _ := snapshotKind(t.def); kind != "external" {
			jobs = append(jobs, job{node: t})
			continue
		}
		plans, qemuImg, err := h.planExternal(ctx, c, d, t.def, t.name)
		if err != nil {
			return err
		}
		for _, e := range plans {
			// A merge is only possible for the newest image of the disk: the ones above it
			// must go first. The jobs run newest first, so each is on top when its turn comes.
			if e.idx != 0 && !h.newerAreMerged(targets, t.name, e) {
				return fmt.Errorf("%w: snapshot %q is not the newest on disk %s: delete the newer ones first, or with its children", hypervisor.ErrInvalidState, t.name, e.dev)
			}
			if err := h.locate(ctx, c, e, true); err != nil {
				return err
			}
		}
		if t.def.Memory != nil && t.def.Memory.File != "" {
			if err := h.answers(ctx, t.def.Memory.File); err != nil {
				return err
			}
		}
		jobs = append(jobs, job{node: t, qemu: qemuImg, isExt: true})
	}
	// A merge can take longer than the command may: the next one only has the time limit of each
	// question to the storage.
	ctx = context.WithoutCancel(ctx)
	for _, j := range jobs {
		if !j.isExt {
			if err := sd.DeleteSnapshot(j.node.name, 0); err != nil {
				return err
			}
			continue
		}
		if err := h.mergeExternal(ctx, c, d, sd, j.node, j.qemu); err != nil {
			return err
		}
	}
	return nil
}

// newerAreMerged says whether every image above the one this snapshot made belongs to a snapshot
// that is deleted in the same command (and, as the jobs run newest first, merged before it).
func (h *Hypervisor) newerAreMerged(targets []snapNode, name string, e *extDisk) bool {
	covered := map[string]bool{}
	for _, t := range targets {
		if t.name == name || t.def.Disks == nil {
			continue
		}
		for _, sd := range t.def.Disks.Disks {
			if sd.Source != nil && sd.Source.File != nil {
				covered[sd.Source.File.File] = true
			}
		}
	}
	for _, f := range e.above() {
		if !covered[f] {
			return false
		}
	}
	return true
}

// mergeExternal merges the overlay of one external snapshot into the image below it.
func (h *Hypervisor) mergeExternal(ctx context.Context, c Conn, d Domain, sd snapshotDomain, n snapNode, qemuImg string) error {
	// The plan is made again here: an earlier merge in the same command changed the chain.
	plans, _, err := h.planExternal(ctx, c, d, n.def, n.name)
	if err != nil {
		return err
	}
	if len(plans) == 0 {
		return fmt.Errorf("%w: snapshot %q has no disk image to merge", hypervisor.ErrInvalidState, n.name)
	}
	var gone []string
	for _, e := range plans {
		if e.idx != 0 {
			return fmt.Errorf("%w: snapshot %q is not the newest on disk %s", hypervisor.ErrInvalidState, n.name, e.dev)
		}
		if err := h.locate(ctx, c, e, true); err != nil {
			return err
		}
		step(ctx, "merge", "Merging "+e.overlayVol.Name+" into "+e.baseVol.Name)
		// -d: the overlay is deleted next, so it need not be emptied.
		if _, err := h.runTool(qemuImg, "commit", "-f", "qcow2", "-d", "--", e.overlay); err != nil {
			return fmt.Errorf("merging %s into %s: %w%s", e.overlay, e.base, err, toolStderr(err))
		}
		if err := repoint(c, d, e.dev, e.base, e.baseFmt); err != nil {
			return fmt.Errorf("pointing %s at %s after the merge: %w", e.dev, e.base, err)
		}
		gone = append(gone, e.overlay)
	}
	if err := sd.DeleteSnapshot(n.name, lv.DOMAIN_SNAPSHOT_DELETE_METADATA_ONLY); err != nil {
		return err
	}
	if n.def.Memory != nil && n.def.Memory.File != "" {
		gone = append(gone, n.def.Memory.File)
	}
	for _, f := range gone {
		err := h.answers(ctx, f)
		if err == nil {
			err = c.DeleteVolumeByPath(f)
		}
		if err != nil {
			return fmt.Errorf("the snapshot is merged, but %s could not be deleted: %w", f, err)
		}
	}
	return nil
}

// toolStderr is what a failed qemu-img said, for the error message.
func toolStderr(err error) string {
	var ee *exec.ExitError
	if errors.As(err, &ee) && len(ee.Stderr) > 0 {
		return ": " + strings.TrimSpace(string(ee.Stderr))
	}
	return ""
}

// step reports a step of a long operation whose length is not known beforehand.
func step(ctx context.Context, name, message string) {
	progress.Report(ctx, progress.Update{Step: name, Message: message, Percent: -1})
}
