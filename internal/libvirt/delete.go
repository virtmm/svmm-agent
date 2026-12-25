package libvirt

import (
	"cmp"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strings"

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
	walk := h.chainWalker()
	var shared imageUsers
	if removeStorage || len(paths) > 0 || snapshotFiles {
		if shared, err = usedByOthers(c, uuid, walk); err != nil {
			return out, err
		}
	}
	var owned []string
	if removeStorage || len(paths) > 0 {
		var kept []string
		owned, kept, err = chosenDisks(shared, cfg, paths)
		if err != nil {
			return out, err
		}
		if len(owned) > 0 {
			var needed []string
			if owned, needed, err = keepNeeded(c, cfg, owned, walk); err != nil {
				return out, err
			}
			kept = append(kept, needed...)
		}
		out.Kept = kept
	}

	// The files of the snapshots go with the VM when asked: the base images of the disks that are
	// deleted, the overlays the snapshots made and their memory files.
	if snapshotFiles {
		more, kept := snapshotOwned(c, shared, d, cfg, owned, walk)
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
	Type   string      `xml:"type,attr"`
	Device string      `xml:"device,attr"`
	Driver imageFormat `xml:"driver"`
	Source imageSource `xml:"source"`
	// Backing is the chain of images below the disk's own (the base images of external
	// snapshots), which libvirt lists in the definition.
	Backing *backing `xml:"backingStore"`
	// Mirror is where a block copy of the running VM writes.
	Mirror    *backing  `xml:"mirror"`
	ReadOnly  *struct{} `xml:"readonly"`
	Shareable *struct{} `xml:"shareable"`
}

// backing is one level of a disk's backing chain.
type backing struct {
	Format  imageFormat `xml:"format"`
	Source  imageSource `xml:"source"`
	Backing *backing    `xml:"backingStore"`
}

type imageFormat struct {
	Type string `xml:"type,attr"`
}

// imageSource is where an image is: a file, a block device or a volume of a pool.
type imageSource struct {
	File   string `xml:"file,attr"`
	Dev    string `xml:"dev,attr"`
	Pool   string `xml:"pool,attr"`
	Volume string `xml:"volume,attr"`
}

// path is the path of the image on this host, or "" when it has none (an empty drive, a network
// disk). pools keeps the volumes of the pools already listed.
func (s imageSource) path(c Conn, pools map[string]map[string]VolumeInfo) (string, error) {
	if s.Volume == "" {
		return cmp.Or(s.File, s.Dev), nil
	}
	if pools[s.Pool] == nil {
		vols, err := volumesOf(c, s.Pool)
		if err != nil {
			// Not wrapped: a missing pool here is not the "not found" of the command.
			return "", fmt.Errorf("listing the pool %s: %v", s.Pool, err)
		}
		pools[s.Pool] = vols
	}
	path := pools[s.Pool][s.Volume].Path
	if path == "" {
		return "", fmt.Errorf("the pool %s has no volume %s", s.Pool, s.Volume)
	}
	return path, nil
}

// images is every image the definition gives the disk: its own first, the chain below it, and the
// target of a block copy with its chain.
func (d disk) images() []*backing {
	var out []*backing
	for _, b := range []*backing{{Format: d.Driver, Source: d.Source, Backing: d.Backing}, d.Mirror} {
		for ; b != nil; b = b.Backing {
			out = append(out, b)
		}
	}
	return out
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
func chosenDisks(shared imageUsers, domainXML string, paths []string) (owned, kept []string, err error) {
	if len(paths) == 0 {
		return ownedDisks(shared, domainXML)
	}
	mine, err := disks(domainXML)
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
		case shared.user(path) != "":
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
func ownedDisks(shared imageUsers, domainXML string) (owned, kept []string, err error) {
	mine, err := disks(domainXML)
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
		case shared.user(path) != "":
			kept = append(kept, path+" (used by another VM)")
		default:
			owned = append(owned, path)
		}
		seen[path] = true
	}
	sort.Strings(owned)
	return owned, kept, nil
}

// imageUsers says which VM needs an image, by the path of the image. Paths are kept as written and
// with symbolic links resolved: an LVM volume, for one, has several names.
type imageUsers map[string]string

func (u imageUsers) add(path, vm string) {
	for _, p := range []string{path, realPath(path)} {
		u[p] = cmp.Or(u[p], vm)
	}
}

// user is the VM that needs the image at path, or "".
func (u imageUsers) user(path string) string {
	return cmp.Or(u[path], u[realPath(path)])
}

// realPath is path with symbolic links resolved, or path itself when it cannot be followed.
// Like any look at a file, it has no time limit and can wait for a hung NFS mount.
func realPath(path string) string {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		return real
	}
	return path
}

// usedImage is an image a VM's definition names.
type usedImage struct{ vm, path, format string }

// namedImages reads what the VMs of this host, except the one with the UUID skip, name as images:
// the disks, the chains below them and the targets of block copies, in the saved definition and
// in the running one (a paused VM can keep a disk the saved definition lost). It fails when a VM
// cannot be read, because then nobody can say what that VM needs.
func namedImages(c Conn, skip string) (imageUsers, []usedImage, error) {
	doms, err := c.ListDomains()
	if err != nil {
		return nil, nil, fmt.Errorf("listing the VMs that may use the image: %w", err)
	}
	defer func() {
		for _, d := range doms {
			_ = d.Free()
		}
	}()
	users := imageUsers{}
	var named []usedImage
	pools := map[string]map[string]VolumeInfo{}
	for _, d := range doms {
		uuid, err := d.UUID()
		if err == nil && uuid == skip {
			continue
		}
		name, _ := d.Name()
		vm := cmp.Or(name, uuid, "a VM without a name")
		var dks []disk
		if err == nil {
			dks, err = allDisks(d)
		}
		if isNoDomain(err) {
			continue // deleted since the list was made
		}
		if err != nil {
			return nil, nil, fmt.Errorf("cannot tell which images %s uses: %w", vm, err)
		}
		for _, dk := range dks {
			for _, img := range dk.images() {
				path, err := img.Source.path(c, pools)
				if err != nil {
					return nil, nil, imageUnread(vm, err)
				}
				if path != "" {
					users.add(path, vm)
					named = append(named, usedImage{vm, path, img.Format.Type})
				}
			}
		}
	}
	return users, named, nil
}

// allDisks are the disks of the saved definition and those of the running VM.
func allDisks(d Domain) ([]disk, error) {
	saved, err := d.ConfigXML()
	if err != nil {
		return nil, err
	}
	live, err := d.XML()
	if err != nil {
		return nil, err
	}
	out, err := disks(saved)
	if err != nil || live == saved {
		return out, err
	}
	more, err := disks(live)
	return append(out, more...), err
}

// imageUnread says that an image of the VM cannot be read, and the way out.
func imageUnread(vm string, err error) error {
	if errors.Is(err, hypervisor.ErrUnsupported) { // no qemu-img: not the VM's fault
		return fmt.Errorf("cannot tell which images %s uses: %w", vm, err)
	}
	return fmt.Errorf("cannot tell which images %s uses: %w; repair or delete that VM first (it can be deleted without its storage)", vm, err)
}

// addChains adds the images qemu-img finds below the ones the VMs name: libvirt does not always
// list them. Every named image is walked, not only the top one: a definition can list a chain that
// the headers of its images do not. An image that cannot be read is an error, like a VM that cannot.
func (u imageUsers) addChains(named []usedImage, walk chainWalk) error {
	for _, n := range named {
		below, data, err := walk(n.path, n.format)
		if err != nil {
			return imageUnread(n.vm, err)
		}
		for _, f := range append(below, data...) {
			u.add(f, n.vm)
		}
	}
	return nil
}

// usedByOthers is the images the other VMs of this host need.
func usedByOthers(c Conn, uuid string, walk chainWalk) (imageUsers, error) {
	users, named, err := namedImages(c, uuid)
	if err != nil {
		return nil, err
	}
	return users, users.addChains(named, walk)
}

// chainWalk answers the images below the image at path, nearest first, and the external data files
// of all of them. With an error the lists are what was found before it.
type chainWalk func(path, format string) (below, data []string, err error)

// chainWalker walks a chain as qemu-img reads it: the definition's own <backingStore> list is not
// always there. It reads each image once. A raw image has nothing below it and is not read: its
// content is the guest's, which could write the header of another format there. Only absolute
// paths are followed, never a URL or a json: description.
func (h *Hypervisor) chainWalker() chainWalk {
	qemuImg, toolErr := h.findTool("qemu-img")
	run := func(args ...string) ([]byte, error) { return h.runTool(qemuImg, args...) }
	type refs struct {
		file, format, data string
		err                error
	}
	read := map[string]refs{}
	return func(path, format string) (out, data []string, err error) {
		for cur := path; format != "raw"; {
			if toolErr != nil {
				return out, data, fmt.Errorf("%w: qemu-img is not installed, and reading %s needs it", hypervisor.ErrUnsupported, cur)
			}
			b, ok := read[cur]
			if !ok {
				b.file, b.format, b.data, b.err = imagecheck.References(run, cur)
				read[cur] = b
			}
			switch {
			case b.data == "":
			case filepath.IsAbs(b.data):
				data = append(data, b.data)
			case strings.Contains(b.data, ":"):
				return out, data, fmt.Errorf("the data file of %s is not a file path (%s)", cur, b.data)
			default:
				data = append(data, filepath.Join(filepath.Dir(cur), b.data))
			}
			if b.err != nil || b.file == "" {
				return out, data, b.err
			}
			if !filepath.IsAbs(b.file) || len(out) >= maxChain || b.file == path || slices.Contains(out, b.file) {
				return out, data, fmt.Errorf("the images below %s do not form a chain of files (%s)", path, b.file)
			}
			out = append(out, b.file)
			cur, format = b.file, b.format
		}
		return out, data, nil
	}
}

// neededBy answers why an image must be left for the disks that stay: one of them needs it (its image,
// its chain or their data files), or one cannot be read and nobody can say. "" when it may go.
func neededBy(c Conn, staying []disk, walk chainWalk) func(path string) string {
	needs := imageUsers{}
	unread := ""
	pools := map[string]map[string]VolumeInfo{}
	for _, dk := range staying {
		for _, img := range dk.images() {
			path, err := img.Source.path(c, pools)
			if err == nil && path == "" {
				continue
			}
			var below, data []string
			if err == nil {
				below, data, err = walk(path, img.Format.Type)
			}
			if err != nil {
				unread = cmp.Or(path, img.Source.Volume)
			}
			for _, f := range append(append(below, data...), path) {
				needs.add(f, path)
			}
		}
	}
	return func(path string) string {
		switch {
		case needs.user(path) != "":
			return "a disk that stays needs it"
		case unread != "":
			return "a disk that stays may need it: " + unread + " cannot be read"
		}
		return ""
	}
}

// keepNeeded takes out of owned the images that the disks of the VM that stay need. The second list
// says why.
func keepNeeded(c Conn, domainXML string, owned []string, walk chainWalk) (free, kept []string, err error) {
	mine, err := disks(domainXML)
	if err != nil {
		return nil, nil, err
	}
	why := neededBy(c, slices.DeleteFunc(mine, func(dk disk) bool {
		return dk.Type == "file" && slices.Contains(owned, dk.Source.File)
	}), walk)
	for _, path := range owned {
		if reason := why(path); reason != "" {
			kept = append(kept, path+" ("+reason+")")
		} else {
			free = append(free, path)
		}
	}
	return free, kept, nil
}

// snapshotOwned lists the files the snapshots of the VM left that go with it: the backing chain of
// every disk that is deleted, and the overlay and memory files the snapshots name. Never a file
// another VM uses, nor one a disk that stays needs (its image and its own chain); when the chain of
// a disk that stays cannot be read, no file at all. The second list says why a file was left.
func snapshotOwned(c Conn, shared imageUsers, d Domain, cfg string, owned []string, walk chainWalk) (files, kept []string) {
	mine, err := disks(cfg)
	if err != nil {
		return nil, nil
	}
	deleting := map[string]bool{}
	for _, p := range owned {
		deleting[p] = true
	}
	var staying []disk
	var candidates []string
	for _, dk := range mine {
		if top := dk.Source.File; dk.Type == "file" && deleting[top] {
			// The data files are not taken: only the images say they are the VM's.
			below, _, _ := walk(top, dk.Driver.Type)
			candidates = append(candidates, dk.chain()...)
			candidates = append(candidates, below...)
			continue
		}
		staying = append(staying, dk)
	}
	why := neededBy(c, staying, walk)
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
	seen := map[string]bool{}
	sort.Strings(candidates)
	for _, f := range candidates {
		switch {
		case seen[f] || deleting[f]:
			continue
		case why(f) != "":
			kept = append(kept, f+" ("+why(f)+")")
		case shared.user(f) != "":
			kept = append(kept, f+" (used by another VM)")
		default:
			files = append(files, f)
		}
		seen[f] = true
	}
	return files, kept
}
