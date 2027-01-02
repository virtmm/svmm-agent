package libvirt

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	lv "libvirt.org/go/libvirt"
	"libvirt.org/go/libvirtxml"

	"github.com/virtmm/svmm-agent/internal/domainxml"
	"github.com/virtmm/svmm-agent/internal/hypervisor"
	"github.com/virtmm/svmm-agent/internal/imagecheck"
	"github.com/virtmm/svmm-agent/internal/progress"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

// metadataRE finds the <metadata> element, with its attributes: libvirt declares the namespaces of
// libosinfo, Cockpit and others there, and libvirtxml loses those declarations when it writes the
// definition back, which leaves the XML invalid.
var metadataRE = regexp.MustCompile(`(?s)<metadata\b[^>]*>.*?</metadata>`)

// keepMetadata puts the <metadata> element of the source, as it was, in place of the one
// libvirtxml wrote.
func keepMetadata(source, built string) string {
	orig := metadataRE.FindString(source)
	if orig == "" {
		return built
	}
	if !metadataRE.MatchString(built) {
		return built
	}
	return metadataRE.ReplaceAllLiteralString(built, orig)
}

// cloneDisk is one file disk of the source and where its copy goes.
type cloneDisk struct {
	disk    *libvirtxml.DomainDisk
	pool    string
	vol     VolumeInfo
	format  string
	newName string
}

// CloneVM makes a full copy of a shut-off VM: see CloneVmCommand for the rules. Everything that
// can be refused is refused before the first byte is copied; if a later step fails, the volumes
// and the variable store made so far are deleted again.
func (h *Hypervisor) CloneVM(ctx context.Context, cmd *agentv1.CloneVmCommand) (hypervisor.Cloned, error) {
	var out hypervisor.Cloned
	if !domainxml.ValidName(cmd.GetName()) {
		return out, fmt.Errorf("%w: the name of the clone must be 1-64 letters, digits, '.', '_' or '-'", domainxml.ErrInvalidSpec)
	}
	newUUID, err := domainxml.NormalizeUUID(cmd.GetUuid())
	if err != nil {
		return out, err
	}
	if newUUID == "" {
		newUUID = randomUUID()
	}
	c, err := h.connection()
	if err != nil {
		return out, err
	}
	src, err := h.lookup(cmd.GetSourceUuid())
	if err != nil {
		return out, err
	}
	defer func() { _ = src.Free() }()
	if info, err := src.Info(); err != nil {
		return out, err
	} else if info.State != lv.DOMAIN_SHUTOFF {
		return out, fmt.Errorf("%w: the VM must be shut off to be cloned", hypervisor.ErrInvalidState)
	}
	// A snapshot does not travel with a copy: libvirt's records of it stay with the source, and the
	// images may carry internal snapshots or depend on a backing chain that the copy would break.
	if det, ok := src.(domainDetails); ok {
		if n, err := det.SnapshotCount(); err == nil && n > 0 {
			return out, fmt.Errorf("%w: the VM has %d snapshot(s); delete them first, then clone it", hypervisor.ErrInvalidState, n)
		}
	}
	if d, err := c.LookupDomainByName(cmd.GetName()); err == nil {
		_ = d.Free()
		return out, fmt.Errorf("%w: a VM named %q", hypervisor.ErrAlreadyExists, cmd.GetName())
	}
	if d, err := c.LookupDomain(newUUID); err == nil {
		_ = d.Free()
		return out, fmt.Errorf("%w: a VM with UUID %s", hypervisor.ErrAlreadyExists, newUUID)
	}

	cfg, err := src.ConfigXML()
	if err != nil {
		return out, err
	}
	var dom libvirtxml.Domain
	if err := dom.Unmarshal(cfg); err != nil {
		return out, fmt.Errorf("reading the definition of the VM: %w", err)
	}
	oldUUID := dom.UUID

	disks, err := h.cloneDisks(ctx, c, &dom, cmd)
	if err != nil {
		return out, err
	}
	nvramSrc, nvramDst, err := h.planNVRAM(ctx, &dom, cmd.GetName())
	if err != nil {
		return out, err
	}
	out.Notes = rewriteDomain(&dom, cmd.GetName(), newUUID, oldUUID)

	// Copy. From here on a failure cleans up. A copy can take longer than the command may: what
	// follows it only has the time limit of each question to the storage.
	ctx = context.WithoutCancel(ctx)
	seq := progress.NewSequence(ctx, len(disks)+btoi(nvramSrc != "")+1)
	var madeVolumes []string
	var madeNVRAM string
	// cleanup gives back err, with the copies that stay because their storage does not answer.
	cleanup := func(err error) error {
		var left []string
		for _, p := range madeVolumes {
			if h.answers(ctx, p) != nil {
				left = append(left, p)
				continue
			}
			_ = c.DeleteVolumeByPath(p)
		}
		if madeNVRAM != "" {
			if h.answers(ctx, madeNVRAM) != nil {
				left = append(left, madeNVRAM)
			} else {
				_ = h.removeFile(madeNVRAM)
			}
		}
		if len(left) > 0 {
			return fmt.Errorf("%w; these copies could not be deleted: %s", err, strings.Join(left, ", "))
		}
		return err
	}
	for _, d := range disks {
		seq.Next("copy", "Copying "+filepath.Base(d.vol.Path))
		var vols map[string]VolumeInfo
		var path string
		err := h.answers(ctx, d.vol.Path) // again: the copy before this one can have taken long
		if err == nil {
			err = h.poolAnswers(ctx, c, d.pool) // listing it reads the other images too
		}
		if err == nil {
			vols, err = volumesOf(c, d.pool)
		}
		if err == nil {
			path, err = h.cloneVolume(ctx, c, &agentv1.ChangeVolumeCommand{
				Pool: d.pool, Name: d.vol.Name, NewName: d.newName, NewPool: cmp.Or(cmd.GetPool(), d.pool), Format: d.format,
			}, d.vol, vols)
		}
		if err != nil {
			return hypervisor.Cloned{}, cleanup(fmt.Errorf("copying %s: %w", d.vol.Path, err))
		}
		madeVolumes = append(madeVolumes, path)
		d.disk.Source.File.File = path
	}
	if nvramSrc != "" {
		seq.Next("nvram", "Copying the UEFI variable store")
		// Again, as the disk copies can have taken long. This only narrows the gap: the storage can
		// still stop while the file is copied.
		err := h.answers(ctx, nvramSrc)
		if err == nil {
			err = h.answers(ctx, filepath.Dir(nvramDst))
		}
		if err == nil {
			err = h.copyFile(nvramSrc, nvramDst)
		}
		if err != nil {
			return hypervisor.Cloned{}, cleanup(fmt.Errorf("copying the UEFI variable store: %w", classifyFile(err)))
		}
		madeNVRAM = nvramDst
		dom.OS.NVRam.NVRam = nvramDst
	}

	seq.Next("define", "Defining the clone")
	domXML, err := dom.Marshal()
	domXML = keepMetadata(cfg, domXML)
	if err != nil {
		return hypervisor.Cloned{}, cleanup(fmt.Errorf("building the definition of the clone: %w", err))
	}
	ref, err := defineAndStart(nil, c, domXML, false)
	if err != nil {
		return hypervisor.Cloned{}, cleanup(err)
	}
	out.VMRef, out.Volumes = ref, madeVolumes
	return out, nil
}

// cloneDisks decides what to do with every disk of the definition and refuses what cannot be
// copied. CD-ROMs stay as they are. Each file disk must be a volume of a pool libvirt knows, as
// qcow2 or raw, and a qcow2 must pass the image check (no backing or data file).
func (h *Hypervisor) cloneDisks(ctx context.Context, c Conn, dom *libvirtxml.Domain, cmd *agentv1.CloneVmCommand) ([]cloneDisk, error) {
	if dom.Devices == nil {
		return nil, nil
	}
	if len(dom.Devices.Hostdevs) > 0 {
		return nil, refuseSpec("the VM has a host device (passthrough); a device cannot belong to two VMs")
	}
	var plan []cloneDisk
	var total uint64
	for i := range dom.Devices.Disks {
		d := &dom.Devices.Disks[i]
		dev := ""
		if d.Target != nil {
			dev = d.Target.Dev
		}
		switch d.Device {
		case "cdrom", "floppy":
			continue
		case "", "disk":
		default:
			return nil, refuseSpec("disk %s is a %s device, which cannot be cloned", dev, d.Device)
		}
		switch {
		case d.Shareable != nil:
			return nil, refuseSpec("disk %s is shareable, so another VM may be using it; it is not copied", dev)
		case d.Source == nil || d.Source.File == nil || d.Source.File.File == "":
			return nil, refuseSpec("disk %s is not a plain image file (a block, network or pool disk); only file disks are cloned", dev)
		}
		pool, vol, ok, err := h.volumeByPath(ctx, c, d.Source.File.File)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, refuseSpec("disk %s (%s) is not a volume of a storage pool, so it cannot be copied through libvirt", dev, d.Source.File.File)
		}
		format := ""
		if d.Driver != nil {
			format = d.Driver.Type
		}
		format = cmp.Or(format, vol.Format)
		if format != "qcow2" && format != "raw" {
			return nil, refuseSpec("disk %s has the format %q; only qcow2 and raw are cloned", dev, format)
		}
		plan = append(plan, cloneDisk{disk: d, pool: pool, vol: vol, format: format, newName: cloneVolumeName(cmd.GetName(), dev, i, format)})
		total += cmp.Or(vol.Allocation, vol.Capacity)
	}
	if len(plan) == 0 {
		return nil, nil
	}
	if cmd.GetPool() != "" {
		if err := h.poolAnswers(ctx, c, cmd.GetPool()); err != nil {
			return nil, err
		}
		_, available, err := filePool(c, cmd.GetPool())
		if err != nil {
			return nil, err
		}
		if available < total {
			return nil, fmt.Errorf("%w: pool %s has %d bytes free, the copy needs about %d", hypervisor.ErrNoSpace, cmd.GetPool(), available, total)
		}
	}
	// The gate: the image is untrusted input, and a qcow2 may point at any file of the host.
	for _, d := range plan {
		if d.format != "qcow2" {
			continue
		}
		qemuImg, err := h.findTool("qemu-img")
		if err != nil {
			return nil, fmt.Errorf("%w: qemu-img is not installed, so the images cannot be checked", hypervisor.ErrUnsupported)
		}
		run := h.imageRunner(context.Background(), qemuImg)
		if err := imagecheck.Check(run, d.vol.Path, "qcow2", 0); err != nil {
			return nil, refuseSpec("disk %s: %v", filepath.Base(d.vol.Path), err)
		}
	}
	return plan, nil
}

// planNVRAM says which UEFI variable store to copy and where the copy goes: the same directory,
// named after the clone like libvirt does. A VM that never started has no file yet; the clone then
// gets none either and libvirt makes it from the template when it first starts.
func (h *Hypervisor) planNVRAM(ctx context.Context, dom *libvirtxml.Domain, name string) (src, dst string, err error) {
	if dom.OS == nil || dom.OS.NVRam == nil || dom.OS.NVRam.NVRam == "" {
		return "", "", nil
	}
	src = dom.OS.NVRam.NVRam
	if err := h.answers(ctx, src); err != nil {
		return "", "", err
	}
	if _, err := h.statFile(src); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			dom.OS.NVRam.NVRam = ""
			return "", "", nil
		}
		return "", "", classifyFile(err)
	}
	dst = filepath.Join(filepath.Dir(src), name+"_VARS"+filepath.Ext(src))
	if _, err := h.statFile(dst); err == nil {
		return "", "", fmt.Errorf("%w: %s exists", hypervisor.ErrAlreadyExists, dst)
	}
	return src, dst, nil
}

// rewriteDomain gives the definition the identity of the clone and drops what cannot be shared
// with the source. It returns a note for each thing it changed that the operator should know.
func rewriteDomain(dom *libvirtxml.Domain, name, uuid, oldUUID string) []string {
	var notes []string
	dom.Name, dom.UUID, dom.ID = name, uuid, nil
	if dom.GenID != nil {
		dom.GenID = &libvirtxml.DomainGenID{} // empty: libvirt makes a new one
		notes = append(notes, "The clone has a new generation ID.")
	}
	for i := range dom.SysInfo {
		if sm := dom.SysInfo[i].SMBIOS; sm != nil && sm.System != nil {
			for j, e := range sm.System.Entry {
				if e.Name == "uuid" && strings.EqualFold(e.Value, oldUUID) {
					sm.System.Entry[j].Value = uuid
				}
			}
		}
	}
	if dom.CPUTune != nil && len(dom.CPUTune.VCPUPin) > 0 {
		notes = append(notes, "The CPU pinning is copied: the clone and the source use the same host CPUs, so do not run both.")
	}
	if dom.Devices == nil {
		return notes
	}
	dev := dom.Devices
	for i := range dev.Interfaces {
		dev.Interfaces[i].MAC = nil // libvirt makes a new address
		dev.Interfaces[i].Alias = nil
	}
	if len(dev.Interfaces) > 0 {
		notes = append(notes, "The network interfaces have new MAC addresses.")
	}
	for i := range dev.Disks {
		dev.Disks[i].BackingStore = nil
	}
	if n := len(dev.Filesystems); n > 0 {
		dev.Filesystems = nil
		notes = append(notes, fmt.Sprintf("%d shared director%s left out.", n, plural(n, "y was", "ies were")))
	}
	for i := range dev.Channels {
		if u := dev.Channels[i].Source; u != nil && u.UNIX != nil && dev.Channels[i].Target != nil && dev.Channels[i].Target.VirtIO != nil {
			u.UNIX.Path = "" // libvirt chooses a socket for each VM
		}
	}
	for i := range dev.Graphics {
		g := dev.Graphics[i]
		switch {
		case g.VNC != nil && g.VNC.Port > 0 && g.VNC.AutoPort != "yes":
			g.VNC.Port, g.VNC.AutoPort = -1, "yes"
			notes = append(notes, "The VNC port was fixed; the clone picks its own.")
		case g.Spice != nil && g.Spice.Port > 0 && g.Spice.AutoPort != "yes":
			g.Spice.Port, g.Spice.AutoPort = -1, "yes"
			notes = append(notes, "The SPICE port was fixed; the clone picks its own.")
		}
	}
	if dev.VSock != nil && dev.VSock.CID != nil && dev.VSock.CID.Auto != "yes" {
		dev.VSock.CID = &libvirtxml.DomainVSockCID{Auto: "yes"}
		notes = append(notes, "The vsock address was fixed; the clone gets its own.")
	}
	if len(dev.TPMs) > 0 {
		notes = append(notes, "The TPM state is not copied: the clone starts with an empty TPM.")
	}
	return notes
}

// volumeByPath finds the volume of a storage pool that is the file at path. libvirt does not
// notice files made behind a pool's back (the overlay of an external snapshot), so on a miss the
// pools are refreshed once and searched again. Only the active pools that may hold the path are
// touched, and asked at once. One that gives no answer is skipped; err is about it when no other
// pool has the path.
func (h *Hypervisor) volumeByPath(ctx context.Context, c Conn, path string) (pool string, vol VolumeInfo, ok bool, err error) {
	pools, lerr := c.ListStoragePools()
	if lerr != nil {
		return "", VolumeInfo{}, false, nil
	}
	pools = slices.DeleteFunc(slices.Clone(pools), func(p PoolInfo) bool { return !p.Active || !mayHold(p.XML, path) })
	var names []string
	for i, aerr := range h.askPools(ctx, pools) {
		if aerr != nil {
			err = cmp.Or(err, aerr)
			continue
		}
		names = append(names, pools[i].Name)
	}
	if pool, vol, ok = findVolume(c, names, path); ok {
		return pool, vol, true, nil
	}
	for _, name := range names {
		refreshPool(c, name)
	}
	if pool, vol, ok = findVolume(c, names, path); ok {
		return pool, vol, true, nil
	}
	return "", VolumeInfo{}, false, err
}

// findVolume looks for the volume at path in the pools, which must have answered.
func findVolume(c Conn, pools []string, path string) (pool string, vol VolumeInfo, ok bool) {
	for _, name := range pools {
		vols, _, err := c.ListVolumes(name, 0)
		if err != nil {
			continue
		}
		for _, v := range vols {
			if v.Path == path {
				return name, v, true
			}
		}
	}
	return "", VolumeInfo{}, false
}

// cloneVolumeName is the file name of a disk copy: the clone's name, the disk's target and a
// suffix for the format.
func cloneVolumeName(vm, dev string, index int, format string) string {
	if dev == "" {
		dev = fmt.Sprintf("disk%d", index)
	}
	ext := format
	if format == "raw" {
		ext = "img"
	}
	return vm + "-" + dev + "." + ext
}

func refuseSpec(format string, args ...any) error {
	return fmt.Errorf("%w: %s", domainxml.ErrInvalidSpec, fmt.Sprintf(format, args...))
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// randomUUID makes a version 4 UUID.
func randomUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// copyFileOS copies a file, refusing to overwrite and keeping its mode.
func copyFileOS(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	st, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, st.Mode().Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(dst)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(dst)
		return err
	}
	return nil
}

// deleteByPath deletes the pool volume that is the file at path. A file libvirt has not heard of
// (an overlay a snapshot made) is found after the pools are refreshed.
func (h *Hypervisor) deleteByPath(ctx context.Context, c Conn, path string) error {
	if err := h.answers(ctx, path); err != nil {
		return err
	}
	err := c.DeleteVolumeByPath(path)
	if err == nil {
		return nil
	}
	if _, _, ok, aerr := h.volumeByPath(ctx, c, path); !ok {
		return cmp.Or(aerr, err)
	}
	return c.DeleteVolumeByPath(path)
}
