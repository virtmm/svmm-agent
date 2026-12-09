package libvirt

import (
	"context"
	"encoding/xml"
	"fmt"
	"sort"

	"github.com/virtmm/svmm-agent/internal/hypervisor"
	"github.com/virtmm/svmm-agent/internal/progress"
)

// DeleteVM destroys the VM when it runs and removes its definition. With removeStorage it also
// deletes the file disks the VM owns. A disk is left alone when it is a CD-ROM, read-only or
// shareable, is not a plain file, is used by another VM of this host, or is not a volume of a
// storage pool libvirt knows (the agent only deletes through libvirt). Each disk left is
// reported with its reason.
func (h *Hypervisor) DeleteVM(ctx context.Context, uuid string, removeStorage bool, paths []string) (hypervisor.Deleted, error) {
	var out hypervisor.Deleted
	c, err := h.connection()
	if err != nil {
		return out, err
	}
	d, err := h.lookup(uuid)
	if err != nil {
		return out, err
	}
	defer func() { _ = d.Free() }()

	cfg, err := d.ConfigXML()
	if err != nil {
		return out, err
	}
	var owned []string
	if removeStorage || len(paths) > 0 {
		var kept []string
		owned, kept, err = chosenDisks(c, uuid, cfg, removeStorage, paths)
		if err != nil {
			return out, err
		}
		out.Kept = kept
	}

	seq := progress.NewSequence(ctx, btoi(active(d))+1+len(owned))
	if active(d) {
		seq.Next("stop", "Stopping the VM")
		if err := d.Destroy(); err != nil {
			return out, fmt.Errorf("stopping the VM: %w", err)
		}
	}
	seq.Next("undefine", "Removing the VM")
	if err := d.Undefine(); err != nil {
		return out, fmt.Errorf("removing the VM definition: %w", err)
	}

	for _, path := range owned {
		seq.Next("storage", "Removing "+path)
		if err := c.DeleteVolumeByPath(path); err != nil {
			out.Kept = append(out.Kept, path+" ("+err.Error()+")")
			continue
		}
		out.Removed = append(out.Removed, path)
	}
	return out, nil
}

// disk is what the agent needs of a <disk> element to decide whether it can be deleted.
type disk struct {
	Type   string `xml:"type,attr"`
	Device string `xml:"device,attr"`
	Source struct {
		File string `xml:"file,attr"`
	} `xml:"source"`
	ReadOnly  *struct{} `xml:"readonly"`
	Shareable *struct{} `xml:"shareable"`
}

func disks(domainXML string) ([]disk, error) {
	var doc struct {
		Disks []disk `xml:"devices>disk"`
	}
	if err := xml.Unmarshal([]byte(domainXML), &doc); err != nil {
		return nil, fmt.Errorf("reading domain XML: %w", err)
	}
	return doc.Disks, nil
}

// chosenDisks says which images to delete: the ones named in paths, or, without any, the
// ones the VM owns. A named path must be a file disk of this VM that no other VM uses.
func chosenDisks(c Conn, uuid, domainXML string, removeStorage bool, paths []string) (owned, kept []string, err error) {
	if len(paths) == 0 {
		return ownedDisks(c, uuid, domainXML)
	}
	mine, err := disks(domainXML)
	if err != nil {
		return nil, nil, err
	}
	shared, err := usedByOthers(c, uuid)
	if err != nil {
		return nil, nil, err
	}
	isMine := map[string]bool{}
	for _, dk := range mine {
		if dk.Type == "file" && dk.Source.File != "" {
			isMine[dk.Source.File] = true
		}
	}
	seen := map[string]bool{}
	for _, path := range paths {
		switch {
		case seen[path]:
			continue
		case !isMine[path]:
			kept = append(kept, path+" (not a disk of this VM)")
		case shared[path]:
			kept = append(kept, path+" (used by another VM)")
		default:
			owned = append(owned, path)
		}
		seen[path] = true
	}
	return owned, kept, nil
}

// ownedDisks splits the disks of the VM into the images it owns and those it must not take
// with it (the second list says why).
func ownedDisks(c Conn, uuid, domainXML string) (owned, kept []string, err error) {
	mine, err := disks(domainXML)
	if err != nil {
		return nil, nil, err
	}
	shared, err := usedByOthers(c, uuid)
	if err != nil {
		return nil, nil, err
	}
	seen := map[string]bool{}
	for _, dk := range mine {
		path := dk.Source.File
		switch {
		case path == "" || dk.Device != "disk" || dk.Type != "file":
			continue
		case seen[path]:
			continue
		case dk.ReadOnly != nil || dk.Shareable != nil:
			kept = append(kept, path+" (read-only or shared)")
		case shared[path]:
			kept = append(kept, path+" (used by another VM)")
		default:
			owned = append(owned, path)
		}
		seen[path] = true
	}
	sort.Strings(owned)
	return owned, kept, nil
}

// usedByOthers is the set of image paths the other VMs of this host use.
func usedByOthers(c Conn, uuid string) (map[string]bool, error) {
	doms, err := c.ListDomains()
	if err != nil {
		return nil, err
	}
	used := map[string]bool{}
	for _, d := range doms {
		other, uerr := d.UUID()
		cfg, xerr := d.ConfigXML()
		_ = d.Free()
		if uerr != nil || xerr != nil || other == uuid {
			continue
		}
		dks, err := disks(cfg)
		if err != nil {
			continue
		}
		for _, dk := range dks {
			if dk.Source.File != "" {
				used[dk.Source.File] = true
			}
		}
	}
	return used, nil
}
