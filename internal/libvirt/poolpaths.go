package libvirt

import (
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strings"
	"syscall"

	"github.com/virtmm/svmm-agent/internal/domainxml"
	"github.com/virtmm/svmm-agent/internal/imagecheck"
)

// VolumeRef is a pool volume found by path. Backing is the path of its backing file
// (qcow2 overlays), empty when it has none.
type VolumeRef struct{ Pool, Path, Backing string }

// maxBackingChain bounds how many backing files are followed, so a loop cannot hang the agent.
const maxBackingChain = 16

// checkPoolPath refuses a path that is not a volume of an active storage pool, that is a link out
// of its pool (see volumeInPool), or whose backing chain or qcow2 external data files leave the
// pools. Host files reach a VM only as pool volumes (#5). The chain is read from each image's
// header by qemu-img, as QEMU reads it: libvirt does not probe block volumes (LVM, disk, iSCSI
// pools) and its metadata can be stale. A backing file libvirt names is checked too.
// declared is the format the VM will open path as ("" when unknown): see checkFormat.
func (h *Hypervisor) checkPoolPath(c Conn, path, declared string) error {
	run, err := h.qemuImgRunner()
	if err != nil {
		return err
	}
	// member finds the volume at file; what says how it was reached.
	member := func(file, what string) (VolumeRef, error) {
		v, err := c.VolumeAt(file)
		if err != nil {
			return v, notInPool(c, err, file, what)
		}
		// libvirt lists a link as a volume, whatever it leads to.
		return v, volumeInPool(c, v.Pool, file)
	}
	open := map[string]bool{}    // the images read so far: true while the files below one are checked
	found := map[string]string{} // their formats
	var check func(file, what, declared string) error
	check = func(file, what, declared string) error {
		if above, seen := open[file]; above {
			return fmt.Errorf("%w: the backing chain of %s loops", domainxml.ErrInvalidSpec, path)
		} else if seen {
			return checkFormat(file, declared, found[file]) // two chains meet here
		}
		if len(open) >= maxBackingChain {
			return fmt.Errorf("%w: the backing chain of %s is longer than %d files", domainxml.ErrInvalidSpec, path, maxBackingChain)
		}
		open[file] = true
		defer func() { open[file] = false }()
		v, err := member(file, what)
		if err != nil {
			return err
		}
		img, err := imagecheck.ReadHeader(run, file)
		if errors.Is(err, imagecheck.ErrRefused) {
			return fmt.Errorf("%w: %w", domainxml.ErrInvalidSpec, err)
		}
		if err != nil {
			return fmt.Errorf("cannot check the backing and data files of %s: %w", file, err)
		}
		found[file] = img.Format
		if err := checkFormat(file, declared, img.Format); err != nil {
			return err
		}
		if img.DataFile != "" {
			// Opened as raw data, it links to nothing: its header is read only if it is a backing file too.
			if _, err := member(img.DataFile, ", the external data file of "+file+","); err != nil {
				return err
			}
		}
		what = ", the backing file of " + file + ","
		if img.Backing != "" {
			if err := check(img.Backing, what, img.BackingFormat); err != nil {
				return err
			}
		}
		if v.Backing == "" {
			return nil
		}
		below, err := imagecheck.Clean(v.Backing) // as img.Backing is
		if err != nil {
			return fmt.Errorf("%w: %w", domainxml.ErrInvalidSpec, err)
		}
		if below != img.Backing {
			return check(below, what, "")
		}
		return nil
	}
	return check(path, "", declared)
}

// checkFormat refuses a file declared as a format other than the one qemu-img finds: QEMU opens it
// as declared, so the header that was checked is not the one it reads. Raw leads to no other file,
// and libvirt lists raw volumes as "iso" or "none" too. A fixed VHD (vpc) is found as raw, because
// its header is at the end, and names no other file either.
func checkFormat(file, declared, found string) error {
	switch declared {
	case "", "none", "raw", "iso", found:
		return nil
	case "vpc":
		if found == "raw" {
			return nil
		}
	}
	return fmt.Errorf("%w: %s is declared as %s, but its content is %s", domainxml.ErrInvalidSpec, file, declared, found)
}

// notInPool is the refusal for a path that err says no active pool holds; what says how
// the path was reached (empty for the path given).
func notInPool(c Conn, err error, path, what string) error {
	if !isNoStorage(err) {
		return err
	}
	return fmt.Errorf("%w: %s%s is not a volume of a storage pool (%s): copy it into a pool (or refresh it) first",
		domainxml.ErrInvalidSpec, path, what, activePools(c))
}

// qemuImgRunner runs qemu-img, which reads the image headers libvirt does not show.
func (h *Hypervisor) qemuImgRunner() (imagecheck.Runner, error) {
	qemuImg, err := h.findTool("qemu-img")
	if err != nil {
		return nil, fmt.Errorf("qemu-img is needed to check the images a VM opens: %w", err)
	}
	return h.imageRunner(qemuImg), nil
}

// imageRunner runs the qemu-img at path for the image checks.
func (h *Hypervisor) imageRunner(path string) imagecheck.Runner {
	return func(as *syscall.Credential, args ...string) ([]byte, error) { return h.runToolAs(as, path, args...) }
}

// activePools names the active storage pools, for a refusal.
func activePools(c Conn) string {
	pools, err := c.ListStoragePools()
	if err != nil {
		return "the active pools are unknown"
	}
	var names []string
	for _, p := range pools {
		if p.Active {
			names = append(names, p.Name)
		}
	}
	if len(names) == 0 {
		return "no storage pool is active"
	}
	return "active pools: " + strings.Join(names, ", ")
}

// xmlStore is a <disk>, a <backingStore> inside one, or the <dataStore> of a <source>.
type xmlStore struct {
	XMLName xml.Name
	Type    string `xml:"type,attr"`
	Driver  struct {
		Type string `xml:"type,attr"`
	} `xml:"driver"` // the format of a <disk>
	Format struct {
		Type string `xml:"type,attr"`
	} `xml:"format"` // the format of the other two
	Source *struct {
		File   string    `xml:"file,attr"`
		Dev    string    `xml:"dev,attr"`
		Pool   string    `xml:"pool,attr"`
		Volume string    `xml:"volume,attr"`
		Data   *xmlStore `xml:"dataStore"`
	} `xml:"source"`
	Backing *xmlStore `xml:"backingStore"`
}

// checkDomainDisks checks the sources of every <disk> of a domain XML, and the backing
// and data stores written inside them: file and block sources must be pool volumes, a volume
// disk's image is checked like one, network disks pass, any other type is refused.
func (h *Hypervisor) checkDomainDisks(c Conn, domXML string) error {
	if err := strictDisks(domXML); err != nil {
		return err
	}
	var doc struct {
		Disks []xmlStore `xml:"devices>disk"`
	}
	if err := xml.Unmarshal([]byte(domXML), &doc); err != nil {
		return fmt.Errorf("%w: %v", domainxml.ErrInvalidSpec, err)
	}
	for i := range doc.Disks {
		depth := 0
		for s := &doc.Disks[i]; s != nil; s = s.Backing {
			if depth++; depth > maxBackingChain {
				return fmt.Errorf("%w: a disk has more than %d backing stores", domainxml.ErrInvalidSpec, maxBackingChain)
			}
			if err := h.checkStore(c, s, 0); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkStore checks one store and the data store of its source; depth bounds how deep
// data stores nest.
func (h *Hypervisor) checkStore(c Conn, s *xmlStore, depth int) error {
	if depth > maxBackingChain {
		return fmt.Errorf("%w: data stores nest more than %d deep", domainxml.ErrInvalidSpec, maxBackingChain)
	}
	path := ""
	switch s.Type {
	case "network":
	case "volume":
		// The volume is in a pool, but its header can still name a backing or data file
		// anywhere (a guest can write a qcow2 header into a raw LV): check its image too.
		if s.Source != nil && s.Source.Pool != "" {
			p, err := volumePath(c, s.Source.Pool, s.Source.Volume)
			if err != nil {
				return err
			}
			path = p
		}
	case "", "file":
		if s.Source != nil {
			path = s.Source.File
		}
	case "block":
		if s.Source != nil {
			path = s.Source.Dev
		}
	default:
		return fmt.Errorf("%w: a disk of type %q is not allowed: use a volume of a storage pool", domainxml.ErrInvalidSpec, s.Type)
	}
	if path != "" {
		format := s.Format.Type
		if s.XMLName.Local == "disk" {
			format = s.Driver.Type
		}
		if err := h.checkPoolPath(c, path, format); err != nil {
			return err
		}
	}
	// libvirt (10.10 and later) reads a qcow2 external data file from <source><dataStore>,
	// whatever the store's type.
	if s.Source != nil && s.Source.Data != nil {
		return h.checkStore(c, s.Source.Data, depth+1)
	}
	return nil
}

// strictDisks refuses disk XML that encoding/xml and libvirt would read differently: libvirt
// takes the first <source>, <driver>, <format> or <backingStore> and the first attribute of a name, ignoring
// namespaces, where encoding/xml keeps the last. So under domain>devices>disk, a <disk>,
// <backingStore>, <source>, <driver>, <format> or <dataStore> may not be namespaced, carry a namespaced or repeated
// attribute; a <disk>, <backingStore> or <dataStore> may hold at most one <source>, <driver>,
// <format> and <backingStore>, and a <source> at most one <dataStore>. libvirt also reads a tab or a line break
// written in an attribute as a space, which encoding/xml keeps: their attributes may hold none, not
// even as a character reference, which looks the same once decoded. A <slices> anywhere in a disk
// is refused too.
func strictDisks(domXML string) error {
	type frame struct {
		name     string
		children map[string]int
	}
	watched := func(n string) bool {
		return n == "disk" || n == "backingStore" || n == "source" || n == "driver" || n == "format" || n == "dataStore"
	}
	var stack []frame
	inDisk := func() bool { return len(stack) >= 3 && stack[1].name == "devices" && stack[2].name == "disk" }
	dec := xml.NewDecoder(strings.NewReader(domXML))
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("%w: %v", domainxml.ErrInvalidSpec, err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			stack = append(stack, frame{name: t.Name.Local, children: map[string]int{}})
			if inDisk() && t.Name.Local == "slices" {
				// The image starts at the slice's offset, and the header is read at the start of the file.
				return fmt.Errorf("%w: <slices> in a disk is not allowed: use the whole volume", domainxml.ErrInvalidSpec)
			}
			if !inDisk() || !watched(t.Name.Local) {
				continue
			}
			if t.Name.Space != "" {
				return fmt.Errorf("%w: a namespaced <%s> in a disk is not allowed", domainxml.ErrInvalidSpec, t.Name.Local)
			}
			seen := map[string]bool{}
			for _, a := range t.Attr {
				if a.Name.Space != "" || seen[a.Name.Local] {
					return fmt.Errorf("%w: <%s> in a disk has a namespaced or repeated attribute %q", domainxml.ErrInvalidSpec, t.Name.Local, a.Name.Local)
				}
				seen[a.Name.Local] = true
				if strings.ContainsAny(a.Value, "\t\r\n") {
					return fmt.Errorf("%w: the attribute %q of a <%s> in a disk has a tab or a line break", domainxml.ErrInvalidSpec, a.Name.Local, t.Name.Local)
				}
			}
			parent := stack[len(stack)-2]
			store := parent.name == "disk" || parent.name == "backingStore" || parent.name == "dataStore"
			if len(stack) > 3 && ((store && t.Name.Local != "disk") || (parent.name == "source" && t.Name.Local == "dataStore")) {
				if parent.children[t.Name.Local]++; parent.children[t.Name.Local] > 1 {
					return fmt.Errorf("%w: a <%s> has more than one <%s>", domainxml.ErrInvalidSpec, parent.name, t.Name.Local)
				}
			}
		case xml.EndElement:
			stack = stack[:len(stack)-1]
		}
	}
}

// volumePath is the path of the volume name of pool, for a <disk type="volume">.
func volumePath(c Conn, pool, name string) (string, error) {
	vols, _, err := c.ListVolumes(pool, 0)
	if err != nil {
		if isNoStorage(err) {
			return "", fmt.Errorf("%w: there is no storage pool %q", domainxml.ErrInvalidSpec, pool)
		}
		return "", err
	}
	for _, v := range vols {
		if v.Name == name {
			return v.Path, nil
		}
	}
	return "", fmt.Errorf("%w: the pool %s has no volume %q", domainxml.ErrInvalidSpec, pool, name)
}
