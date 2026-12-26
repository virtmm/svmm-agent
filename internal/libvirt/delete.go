package libvirt

import (
	"context"
	"encoding/xml"
	"fmt"
	"slices"
	"sort"

	"libvirt.org/go/libvirtxml"

	"github.com/virtmm/svmm-agent/internal/hypervisor"
	"github.com/virtmm/svmm-agent/internal/imagecheck"
	"github.com/virtmm/svmm-agent/internal/progress"
)

// DeleteVM destroys the VM when it runs and removes its definition. With removeStorage it also
// deletes the file disks the VM owns. A disk is left alone when it is a CD-ROM, read-only or
// shareable, is not a plain file, is used by another VM of this host, or is not a volume of a
// storage pool libvirt knows (the agent only deletes through libvirt). Each disk left is
// reported with its reason.
func (h *Hypervisor) DeleteVM(ctx context.Context, uuid string, removeStorage bool, paths []string, snapshotFiles bool) (hypervisor.Deleted, error) {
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

	// The files of the snapshots go with the VM when asked: the base images of the disks that are
	// deleted, the overlays the snapshots made and their memory files.
	if snapshotFiles {
		more, kept := snapshotOwned(c, d, uuid, cfg, owned, h.chainWalker())
		owned = append(owned, more...)
		out.Kept = append(out.Kept, kept...)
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
		if err := deleteByPath(c, path); err != nil {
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
	// Backing is the chain of images below the disk's own (the base images of external
	// snapshots), which libvirt lists in the definition.
	Backing   *backing  `xml:"backingStore"`
	ReadOnly  *struct{} `xml:"readonly"`
	Shareable *struct{} `xml:"shareable"`
}

// backing is one level of a disk's backing chain.
type backing struct {
	Source struct {
		File string `xml:"file,attr"`
	} `xml:"source"`
	Backing *backing `xml:"backingStore"`
}

// chain is the files below the disk's own image, nearest first.
func (d disk) chain() []string {
	var out []string
	for b := d.Backing; b != nil; b = b.Backing {
		if b.Source.File != "" {
			out = append(out, b.Source.File)
		}
	}
	return out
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
			for _, f := range dk.chain() {
				used[f] = true
			}
		}
	}
	return used, nil
}

// chainWalker answers the images below an image, nearest first, as qemu-img reads them: the
// definition's own <backingStore> list is not always there. Without qemu-img it answers nothing.
func (h *Hypervisor) chainWalker() func(string) []string {
	qemuImg, err := h.findTool("qemu-img")
	if err != nil {
		return func(string) []string { return nil }
	}
	run := h.imageRunner(qemuImg)
	return func(top string) []string {
		var out []string
		for cur := top; len(out) < maxChain; {
			next, _, err := imagecheck.Backing(run, cur)
			if err != nil || next == "" || slices.Contains(out, next) {
				break
			}
			out = append(out, next)
			cur = next
		}
		return out
	}
}

// snapshotOwned lists the files the snapshots of the VM left that go with it: the backing chain of
// every disk that is deleted, and the overlay and memory files the snapshots name. Never a file
// another VM uses, nor one a disk that stays needs (its image and its own chain). The second list
// says why a file was left.
func snapshotOwned(c Conn, d Domain, uuid, cfg string, owned []string, walk func(string) []string) (files, kept []string) {
	mine, err := disks(cfg)
	if err != nil {
		return nil, nil
	}
	deleting := map[string]bool{}
	for _, p := range owned {
		deleting[p] = true
	}
	stays := map[string]bool{}
	var candidates []string
	for _, dk := range mine {
		top := dk.Source.File
		if top == "" || dk.Type != "file" {
			continue
		}
		if deleting[top] {
			candidates = append(candidates, dk.chain()...)
			candidates = append(candidates, walk(top)...)
			continue
		}
		stays[top] = true
		for _, f := range append(dk.chain(), walk(top)...) {
			stays[f] = true
		}
	}
	if det, ok := d.(domainDetails); ok {
		if snaps, err := det.Snapshots(); err == nil {
			for _, s := range snaps {
				var def libvirtxml.DomainSnapshot
				if def.Unmarshal(s.XML) != nil {
					continue
				}
				if def.Memory != nil && def.Memory.File != "" {
					candidates = append(candidates, def.Memory.File)
				}
				if def.Disks != nil {
					for _, sd := range def.Disks.Disks {
						if sd.Snapshot == "external" && sd.Source != nil && sd.Source.File != nil && sd.Source.File.File != "" {
							candidates = append(candidates, sd.Source.File.File)
						}
					}
				}
			}
		}
	}
	shared, err := usedByOthers(c, uuid)
	if err != nil {
		return nil, nil
	}
	seen := map[string]bool{}
	sort.Strings(candidates)
	for _, f := range candidates {
		switch {
		case seen[f] || deleting[f]:
			continue
		case stays[f]:
			kept = append(kept, f+" (a disk that stays needs it)")
		case shared[f]:
			kept = append(kept, f+" (used by another VM)")
		default:
			files = append(files, f)
		}
		seen[f] = true
	}
	return files, kept
}
