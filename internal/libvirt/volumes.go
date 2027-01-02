package libvirt

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"strings"

	lv "libvirt.org/go/libvirt"

	"github.com/virtmm/svmm-agent/internal/hypervisor"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

// VolumeInfo describes one volume of a storage pool.
type VolumeInfo struct {
	Name, Path, Format   string
	Capacity, Allocation uint64
}

// MaxVolumes is how many volumes of one pool are reported; the report says when there were more.
const MaxVolumes = 500

// isNoStorage tells a pool or volume that does not exist from any other failure.
func isNoStorage(err error) bool {
	var lerr lv.Error
	return errors.As(err, &lerr) && (lerr.Code == lv.ERR_NO_STORAGE_POOL || lerr.Code == lv.ERR_NO_STORAGE_VOL)
}

// Volumes lists the volumes of a pool, at most MaxVolumes, ordered by name.
func (h *Hypervisor) Volumes(ctx context.Context, pool string) (*agentv1.PoolVolumes, error) {
	c, err := h.connection()
	if err != nil {
		return nil, err
	}
	if err := h.poolAnswers(ctx, c, pool); err != nil {
		return nil, err
	}
	vols, truncated, err := c.ListVolumes(pool, MaxVolumes)
	if err != nil {
		if isNoStorage(err) {
			return nil, hypervisor.ErrNotFound
		}
		return nil, err
	}
	out := &agentv1.PoolVolumes{Pool: pool, Truncated: truncated}
	for _, v := range vols {
		out.Volumes = append(out.Volumes, &agentv1.PoolVolumes_Volume{
			Name: v.Name, Path: v.Path, Format: v.Format,
			CapacityBytes: v.Capacity, AllocationBytes: v.Allocation,
		})
	}
	return out, nil
}

// DeleteVolume deletes a volume that no VM of this host and no image of its pool needs. A volume in
// use gives ErrInUse, naming the VM or the image.
func (h *Hypervisor) DeleteVolume(ctx context.Context, pool, name string) error {
	c, err := h.connection()
	if err != nil {
		return err
	}
	pools, err := c.ListStoragePools()
	if err != nil {
		return err
	}
	for _, p := range pools {
		if p.Name != pool {
			continue
		}
		if err := h.listedPoolAnswers(ctx, p); err != nil {
			return err
		}
	}
	refreshPool(c, pool) // an overlay that libvirt has not seen yet counts too
	vols, _, err := c.ListVolumes(pool, 0)
	if err != nil {
		if isNoStorage(err) {
			return hypervisor.ErrNotFound
		}
		return err
	}
	var path string
	found := false
	for _, v := range vols {
		if v.Name == name {
			path, found = v.Path, true
		}
	}
	if !found {
		return hypervisor.ErrNotFound
	}
	if err := h.answers(ctx, path); err != nil { // it can be a link to other storage
		return err
	}
	if err := volumeInPool(c, pool, path); err != nil {
		return err
	}
	if err := h.checkUnused(ctx, c, path, vols); err != nil {
		return err
	}
	if err := c.DeleteVolume(pool, name); err != nil {
		if isNoStorage(err) {
			return hypervisor.ErrNotFound
		}
		return err
	}
	return nil
}

// checkUnused refuses a volume of the pool that a VM of this host needs, as a disk or below one, or
// that another image of the pool is built on. It also refuses when a VM, or the image of one, cannot
// be read. An image that no VM uses and cannot be read does not count, unless its storage gives no
// answer.
func (h *Hypervisor) checkUnused(ctx context.Context, c Conn, path string, vols []VolumeInfo) error {
	ctx = context.WithoutCancel(ctx) // as in DeleteVM
	users, named, err := h.namedImages(ctx, c, "")
	if err != nil {
		return err
	}
	walk := h.chainWalker()
	// What the definitions say is enough most times, and needs no image read.
	if users.user(path) == "" {
		if err := users.addChains(named, walk); err != nil {
			return err
		}
	}
	if vm := users.user(path); vm != "" {
		return fmt.Errorf("%w: the volume is a disk of %s, or is below one", hypervisor.ErrInUse, vm)
	}
	target := realPath(path)
	images := imageUsers{}
	// The images of the VMs were read above, as the format the VM gives them.
	err = images.addVolumes(vols, func(p string) bool { return realPath(p) == target || users.user(p) != "" }, walk)
	if img := images.user(path); img != "" {
		return fmt.Errorf("%w: the image %s is built on the volume", hypervisor.ErrInUse, img)
	}
	return err
}

// ChangeMedia inserts the image at path in the CD-ROM drive target of a VM, or ejects it when
// path is empty. It applies to the running VM and to the saved definition.
func (h *Hypervisor) ChangeMedia(ctx context.Context, uuid, target, path string) error {
	if path != "" && (!strings.HasPrefix(path, "/") || strings.ContainsAny(path, "\x00\n")) {
		return fmt.Errorf("%w: the image needs an absolute path", hypervisor.ErrInvalidState)
	}
	if path != "" {
		c, err := h.connection()
		if err != nil {
			return err
		}
		if err := h.checkPoolPath(ctx, c, path, "raw"); err != nil {
			return err
		}
	}
	return h.withDomain(uuid, func(d Domain) error {
		cfg, err := d.ConfigXML()
		if err != nil {
			return err
		}
		dk, ok := cdrom(cfg, target)
		if !ok {
			return fmt.Errorf("%w: the VM has no CD-ROM drive %q", hypervisor.ErrNotFound, target)
		}
		return d.UpdateDevice(mediaXML(dk, path), active(d))
	})
}

// cdromDisk is the part of a CD-ROM <disk> the new description keeps.
type cdromDisk struct {
	Bus string
	Dev string
}

func cdrom(domainXML, target string) (cdromDisk, bool) {
	var doc struct {
		Disks []struct {
			Device string `xml:"device,attr"`
			Target struct {
				Dev string `xml:"dev,attr"`
				Bus string `xml:"bus,attr"`
			} `xml:"target"`
		} `xml:"devices>disk"`
	}
	if err := xml.Unmarshal([]byte(domainXML), &doc); err != nil {
		return cdromDisk{}, false
	}
	for _, d := range doc.Disks {
		if d.Device == "cdrom" && d.Target.Dev == target {
			return cdromDisk{Bus: d.Target.Bus, Dev: d.Target.Dev}, true
		}
	}
	return cdromDisk{}, false
}

// mediaXML describes the drive with the image (or without one, to eject).
func mediaXML(dk cdromDisk, path string) string {
	type source struct {
		File string `xml:"file,attr"`
	}
	type driver struct {
		Name string `xml:"name,attr"`
		Type string `xml:"type,attr"`
	}
	type target struct {
		Dev string `xml:"dev,attr"`
		Bus string `xml:"bus,attr,omitempty"`
	}
	disk := struct {
		XMLName  xml.Name `xml:"disk"`
		Type     string   `xml:"type,attr"`
		Device   string   `xml:"device,attr"`
		Driver   driver   `xml:"driver"`
		Source   *source  `xml:"source,omitempty"`
		Target   target   `xml:"target"`
		ReadOnly struct{} `xml:"readonly"`
	}{Type: "file", Device: "cdrom", Driver: driver{Name: "qemu", Type: "raw"}, Target: target{Dev: dk.Dev, Bus: dk.Bus}}
	if path != "" {
		disk.Source = &source{File: path}
	}
	out, _ := xml.Marshal(disk)
	return string(out)
}
