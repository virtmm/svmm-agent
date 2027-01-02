package libvirt

import (
	"cmp"
	"context"
	"fmt"
	"regexp"
	"strings"

	"libvirt.org/go/libvirtxml"

	"github.com/virtmm/svmm-agent/internal/domainxml"
	"github.com/virtmm/svmm-agent/internal/hypervisor"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

var (
	diskBlockRE = regexp.MustCompile(`(?s)<disk\b[^>]*>.*?</disk>`)
	fsBlockRE   = regexp.MustCompile(`(?s)<filesystem\b[^>]*>.*?</filesystem>`)
)

// diskBlock is one <disk> of a domain definition: its text, so it can be replaced, and what it says.
type diskBlock struct {
	text string
	def  libvirtxml.DomainDisk
}

func (b diskBlock) dev() string {
	if b.def.Target == nil {
		return ""
	}
	return b.def.Target.Dev
}

// source is the image path, and whether it is a block device.
func (b diskBlock) source() (string, bool) {
	s := b.def.Source
	switch {
	case s == nil:
	case s.File != nil:
		return s.File.File, false
	case s.Block != nil:
		return s.Block.Dev, true
	}
	return "", false
}

func diskBlocks(domainXML string) []diskBlock {
	var out []diskBlock
	for _, text := range diskBlockRE.FindAllString(domainXML, -1) {
		var def libvirtxml.DomainDisk
		if def.Unmarshal(text) == nil {
			out = append(out, diskBlock{text: text, def: def})
		}
	}
	return out
}

func findDisk(list []diskBlock, dev string) (diskBlock, bool) {
	for _, b := range list {
		if b.dev() == dev {
			return b, true
		}
	}
	return diskBlock{}, false
}

// ChangeDisk adds, edits or removes a disk of a VM. ADD and REMOVE apply to the running VM
// too; EDIT only changes the saved definition. A CD-ROM is refused (see ChangeMedia).
func (h *Hypervisor) ChangeDisk(ctx context.Context, cmd *agentv1.ChangeDiskCommand) error {
	c, err := h.connection()
	if err != nil {
		return err
	}
	return h.withDomain(cmd.GetVmUuid(), func(d Domain) error {
		cfg, err := d.ConfigXML()
		if err != nil {
			return err
		}
		list := diskBlocks(cfg)
		switch cmd.GetOp() {
		case agentv1.ChangeDiskCommand_OP_ADD:
			// A disk that only the running VM has also keeps its name.
			live, err := d.XML()
			if err != nil {
				return err
			}
			return h.addDisk(ctx, c, d, cmd, append(list, diskBlocks(live)...))
		case agentv1.ChangeDiskCommand_OP_EDIT, agentv1.ChangeDiskCommand_OP_REMOVE:
			cur, ok := findDisk(list, cmd.GetTarget())
			if !ok {
				return fmt.Errorf("%w: the VM has no disk %q", hypervisor.ErrNotFound, cmd.GetTarget())
			}
			if cur.def.Device == "cdrom" || cur.def.Device == "floppy" {
				return fmt.Errorf("%w: %s is a CD-ROM or floppy drive; use change_media", errInvalidDisk, cmd.GetTarget())
			}
			if cmd.GetOp() == agentv1.ChangeDiskCommand_OP_EDIT {
				return editDisk(c, cfg, cur, cmd)
			}
			return h.removeDisk(ctx, c, d, cfg, cur, cmd)
		}
		return hypervisor.ErrUnsupported
	})
}

// nextDev is the first target device name of the bus's family that the VM does not use.
func nextDev(list []diskBlock, bus string) string {
	prefix := "sd"
	if bus == "virtio" {
		prefix = "vd"
	}
	used := map[string]bool{}
	for _, b := range list {
		used[b.dev()] = true
	}
	for i := 0; i < 26*27; i++ {
		name := string(rune('a' + i%26))
		if i >= 26 {
			name = string(rune('a'+i/26-1)) + name
		}
		if !used[prefix+name] {
			return prefix + name
		}
	}
	return ""
}

func (h *Hypervisor) addDisk(ctx context.Context, c Conn, d Domain, cmd *agentv1.ChangeDiskCommand, list []diskBlock) error {
	if err := domainxml.CheckDiskOptions(cmd.GetCache(), cmd.GetDiscard(), cmd.GetIo()); err != nil {
		return err
	}
	spec := domainxml.Disk{
		Bus: cmp.Or(cmd.GetBus(), "virtio"), Cache: cmd.GetCache(), Discard: cmd.GetDiscard(), IO: cmd.GetIo(),
		ReadOnly: cmd.GetReadonly(), Shareable: cmd.GetShareable(), Format: cmd.GetFormat(),
	}
	created := false
	pool, vol := cmd.GetPool(), cmd.GetVolume()
	switch {
	case cmd.GetPath() != "":
		if pool != "" || vol != "" || cmd.GetSizeBytes() != 0 {
			return fmt.Errorf("%w: give either a pool volume or a path, not both", errInvalidDisk)
		}
		spec.Path = cmd.GetPath()
		spec.Block = strings.HasPrefix(spec.Path, "/dev/")
		spec.Format = cmp.Or(spec.Format, domainxml.PathFormat(spec.Path))
		if err := h.checkPoolPath(ctx, c, spec.Path, spec.Format); err != nil {
			return err
		}
	case pool != "" && vol != "":
		if !domainxml.ValidVolumeName(vol) {
			return fmt.Errorf("%w: %q is not a valid volume name", errInvalidDisk, vol)
		}
		if err := h.poolAnswers(ctx, c, pool); err != nil {
			return err
		}
		vols, _, err := c.ListVolumes(pool, 0)
		if err != nil {
			if isNoStorage(err) {
				return hypervisor.ErrNotFound
			}
			return err
		}
		found := -1
		for i, v := range vols {
			if v.Name == vol {
				found = i
			}
		}
		if cmd.GetSizeBytes() > 0 {
			if found >= 0 {
				return fmt.Errorf("%w: the volume %s is in %s", hypervisor.ErrAlreadyExists, vol, pool)
			}
			spec.Format = cmp.Or(spec.Format, "qcow2")
			if !domainxml.ValidFormat(spec.Format) {
				return fmt.Errorf("%w: the image format %q is invalid", errInvalidDisk, spec.Format)
			}
			p, err := c.CreateVolume(pool, vol, spec.Format, cmd.GetSizeBytes())
			if err != nil {
				return err
			}
			spec.Path, created = p, true
		} else {
			if found < 0 {
				return fmt.Errorf("%w: the pool %s has no volume %s", hypervisor.ErrNotFound, pool, vol)
			}
			spec.Path = vols[found].Path
			spec.Format = cmp.Or(spec.Format, vols[found].Format, "raw")
			if err := h.checkPoolPath(ctx, c, spec.Path, spec.Format); err != nil {
				return err
			}
			spec.Block = strings.HasPrefix(spec.Path, "/dev/")
		}
	default:
		return fmt.Errorf("%w: a new disk needs a path, or a pool and a volume", errInvalidDisk)
	}
	if spec.Bus == "scsi" {
		if err := ensureSCSIController(d); err != nil {
			if created {
				_ = c.DeleteVolume(pool, vol)
			}
			return err
		}
	}
	spec.Dev = nextDev(list, spec.Bus)
	x, err := domainxml.BuildDisk(spec)
	if err == nil {
		err = d.AttachDevice(x, active(d))
	}
	if err != nil && created {
		_ = c.DeleteVolume(pool, vol)
	}
	return err
}

// editDisk rewrites the driver options and flags of the disk in the saved definition. The rest
// of the <disk> (address, boot order) stays as it was.
func editDisk(c Conn, cfg string, cur diskBlock, cmd *agentv1.ChangeDiskCommand) error {
	set := func(old, v string) string {
		switch v {
		case "":
			return old
		case "default":
			return ""
		}
		return v
	}
	cache, discard, io := cmd.GetCache(), cmd.GetDiscard(), cmd.GetIo()
	if err := domainxml.CheckDiskOptions(strings.ReplaceAll(cache, "default", ""), strings.ReplaceAll(discard, "default", ""), strings.ReplaceAll(io, "default", "")); err != nil {
		return err
	}
	def := cur.def
	if def.Driver == nil {
		def.Driver = &libvirtxml.DomainDiskDriver{Name: "qemu"}
	}
	def.Driver.Cache = set(def.Driver.Cache, cache)
	def.Driver.Discard = set(def.Driver.Discard, discard)
	def.Driver.IO = set(def.Driver.IO, io)
	if cmd.Readonly != nil {
		def.ReadOnly = nil
		if cmd.GetReadonly() {
			def.ReadOnly = &libvirtxml.DomainDiskReadOnly{}
		}
	}
	if cmd.Shareable != nil {
		def.Shareable = nil
		if cmd.GetShareable() {
			def.Shareable = &libvirtxml.DomainDiskShareable{}
		}
	}
	x, err := def.Marshal()
	if err != nil {
		return err
	}
	return redefine(c, strings.Replace(cfg, cur.text, x, 1))
}

func (h *Hypervisor) removeDisk(ctx context.Context, c Conn, d Domain, cfg string, cur diskBlock, cmd *agentv1.ChangeDiskCommand) error {
	src, block := cur.source()
	var shared imageUsers
	if cmd.GetDeleteImage() && src != "" && !block {
		if active(d) {
			return fmt.Errorf("%w: shut the VM off to delete the image of a disk", hypervisor.ErrInvalidState)
		}
		// Everything is checked before the disk goes, so a refusal changes nothing.
		mine, err := disks(cfg)
		if err != nil {
			return err
		}
		if err := h.disksAnswer(ctx, c, mine); err != nil {
			return err
		}
		ctx = context.WithoutCancel(ctx) // as in DeleteVM
		walk := h.chainWalker()
		if shared, err = h.usedByOthers(ctx, c, cmd.GetVmUuid(), walk); err != nil {
			return err
		}
		rest, err := disks(strings.Replace(cfg, cur.text, "", 1))
		if err != nil {
			return err
		}
		why, err := h.neededBy(ctx, c, rest, walk)
		if err != nil {
			return err
		}
		if reason := why(src); reason != "" && shared.user(src) == "" {
			return fmt.Errorf("%w: %s cannot be deleted (%s); remove the disk without deleting its image", hypervisor.ErrInUse, src, reason)
		}
		if shared.user(src) == "" {
			builtOn, err := h.imagesBuiltOn(ctx, c, []string{src}, walk)
			if err != nil {
				return err
			}
			if img := builtOn.user(src); img != "" {
				return fmt.Errorf("%w: %s cannot be deleted (the image %s is built on it); remove the disk without deleting its image", hypervisor.ErrInUse, src, img)
			}
		}
	}
	err := detach(d, cur.text, "the disk "+cur.dev(), func(domainXML string) (bool, error) {
		_, there := findDisk(diskBlocks(domainXML), cur.dev())
		return there, nil
	})
	if err != nil {
		return err
	}
	if shared == nil || shared.user(src) != "" {
		return nil
	}
	if err := c.DeleteVolumeByPath(src); err != nil {
		return fmt.Errorf("the disk was removed, but its image %s was not deleted: %w", src, err)
	}
	return nil
}

// detach takes a device out of the running VM and then out of the saved definition. The guest has
// to release it, and libvirt answers without an error when it does not: one that is paused, still
// booting or without an OS keeps it. Then nothing is saved, so the removal can be tried again.
func detach(d Domain, deviceXML, what string, in func(domainXML string) (bool, error)) error {
	if det, ok := d.(domainDetails); ok {
		persistent, err := det.Persistent()
		if err != nil {
			return err
		}
		if !persistent {
			return fmt.Errorf("%w: a transient VM has no saved definition to change", hypervisor.ErrInvalidState)
		}
	}
	// Not knowing whether the VM runs is not the same as knowing that it is off.
	info, err := d.Info()
	if err != nil {
		return err
	}
	if activeState(info.State) {
		there, err := inRunning(d, in)
		if err != nil {
			return err
		}
		if there {
			if err := d.DetachDevice(deviceXML, true); err != nil {
				return err
			}
			if there, err = inRunning(d, in); err != nil {
				return err
			}
			if there {
				return fmt.Errorf("%w: the guest has not released %s; try again when its system is running, or shut the VM off", hypervisor.ErrBusy, what)
			}
		}
	}
	return d.DetachDevice(deviceXML, false)
}

func inRunning(d Domain, in func(string) (bool, error)) (bool, error) {
	now, err := d.XML()
	if err != nil {
		return false, err
	}
	return in(now)
}

// redefine saves a changed domain definition. A running VM keeps its live settings.
func redefine(c Conn, domainXML string) error {
	d, err := c.DefineDomain(domainXML)
	if err != nil {
		return err
	}
	return d.Free()
}

// ensureSCSIController gives a VM that has none a virtio-scsi controller before a SCSI disk
// goes on it. Left alone, libvirt adds a legacy lsilogic controller, which has no slot on a q35
// machine (the "No more available PCI slots" error when hot-plugging).
func ensureSCSIController(d Domain) error {
	cfg, err := d.ConfigXML()
	if err != nil {
		return err
	}
	if scsiController.MatchString(cfg) {
		return nil
	}
	return d.AttachDevice(`<controller type="scsi" model="virtio-scsi"/>`, active(d))
}

var scsiController = regexp.MustCompile(`<controller[^>]*type=["']scsi["']`)
