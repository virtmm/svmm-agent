package domainxml

import (
	"encoding/xml"
	"path"
	"regexp"
	"strings"
)

// Disk is a data disk of a VM as the agent writes it.
type Disk struct {
	// Path is the image file, or the block device when Block is set.
	Path  string
	Block bool
	// Dev is the target device name ("vdb", "sda") and Bus the disk bus ("virtio", "sata", "scsi", "usb").
	Dev, Bus string
	// Format is the driver type ("qcow2", "raw", ...).
	Format string
	// Cache, Discard and IO are the driver options; empty leaves libvirt's default.
	Cache, Discard, IO string
	ReadOnly           bool
	Shareable          bool
}

var (
	devPattern    = regexp.MustCompile(`^(vd|sd|hd|xvd)[a-z]{1,2}$`)
	formatPattern = regexp.MustCompile(`^[a-z0-9_-]{1,16}$`)

	diskBuses    = map[string]bool{"virtio": true, "sata": true, "scsi": true, "usb": true}
	diskCaches   = map[string]bool{"": true, "none": true, "writeback": true, "writethrough": true, "directsync": true, "unsafe": true}
	diskDiscards = map[string]bool{"": true, "unmap": true, "ignore": true}
	diskIOs      = map[string]bool{"": true, "native": true, "threads": true, "io_uring": true}
)

// ValidDev reports whether dev is a usable target device name.
func ValidDev(dev string) bool { return devPattern.MatchString(dev) }

// CheckDiskOptions validates the driver options of a disk change; empty values pass.
func CheckDiskOptions(cache, discard, io string) error {
	switch {
	case !diskCaches[cache]:
		return invalid("the cache mode %q is not one of none, writeback, writethrough, directsync, unsafe", cache)
	case !diskDiscards[discard]:
		return invalid("discard must be unmap or ignore, not %q", discard)
	case !diskIOs[io]:
		return invalid("the io mode %q is not one of native, threads, io_uring", io)
	}
	return nil
}

// BuildDisk returns the <disk> XML of d. Failures wrap ErrInvalidSpec.
func BuildDisk(d Disk) (string, error) {
	switch {
	case !strings.HasPrefix(d.Path, "/") || strings.ContainsAny(d.Path, "\x00\n"):
		return "", invalid("a disk image needs an absolute path")
	case !ValidDev(d.Dev):
		return "", invalid("%q is not a valid target device name (like vdb or sda)", d.Dev)
	case !diskBuses[d.Bus]:
		return "", invalid("the disk bus %q is not one of virtio, sata, scsi, usb", d.Bus)
	case !formatPattern.MatchString(d.Format):
		return "", invalid("the image format %q is invalid", d.Format)
	}
	if err := CheckDiskOptions(d.Cache, d.Discard, d.IO); err != nil {
		return "", err
	}
	type source struct {
		File string `xml:"file,attr,omitempty"`
		Dev  string `xml:"dev,attr,omitempty"`
	}
	type driver struct {
		Name    string `xml:"name,attr"`
		Type    string `xml:"type,attr"`
		Cache   string `xml:"cache,attr,omitempty"`
		IO      string `xml:"io,attr,omitempty"`
		Discard string `xml:"discard,attr,omitempty"`
	}
	type target struct {
		Dev string `xml:"dev,attr"`
		Bus string `xml:"bus,attr"`
	}
	disk := struct {
		XMLName   xml.Name  `xml:"disk"`
		Type      string    `xml:"type,attr"`
		Device    string    `xml:"device,attr"`
		Driver    driver    `xml:"driver"`
		Source    source    `xml:"source"`
		Target    target    `xml:"target"`
		ReadOnly  *struct{} `xml:"readonly"`
		Shareable *struct{} `xml:"shareable"`
	}{Type: "file", Device: "disk",
		Driver: driver{Name: "qemu", Type: d.Format, Cache: d.Cache, IO: d.IO, Discard: d.Discard},
		Source: source{File: d.Path}, Target: target{Dev: d.Dev, Bus: d.Bus}}
	if d.Block {
		disk.Type, disk.Source = "block", source{Dev: d.Path}
	}
	if d.ReadOnly {
		disk.ReadOnly = &struct{}{}
	}
	if d.Shareable {
		disk.Shareable = &struct{}{}
	}
	out, _ := xml.Marshal(disk)
	return string(out), nil
}

// FilesystemShare is a host directory shared with a VM through virtiofs.
type FilesystemShare struct {
	Dir      string
	Tag      string
	ReadOnly bool
}

var tagPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,36}$`)

// ValidTag reports whether tag is a usable virtiofs mount tag.
func ValidTag(tag string) bool { return tagPattern.MatchString(tag) }

// BuildFilesystem returns the <filesystem> XML of s. Failures wrap ErrInvalidSpec.
func BuildFilesystem(s FilesystemShare) (string, error) {
	switch {
	case !strings.HasPrefix(s.Dir, "/") || strings.ContainsAny(s.Dir, "\x00\n"):
		return "", invalid("the shared directory needs an absolute path")
	case !ValidTag(s.Tag):
		return "", invalid("the mount tag %q must be 1 to 36 letters, digits, _ or -", s.Tag)
	}
	type dir struct {
		Dir string `xml:"dir,attr"`
	}
	type drv struct {
		Type string `xml:"type,attr"`
	}
	fs := struct {
		XMLName  xml.Name  `xml:"filesystem"`
		Type     string    `xml:"type,attr"`
		Access   string    `xml:"accessmode,attr"`
		Driver   drv       `xml:"driver"`
		Source   dir       `xml:"source"`
		Target   dir       `xml:"target"`
		ReadOnly *struct{} `xml:"readonly"`
	}{Type: "mount", Access: "passthrough", Driver: drv{"virtiofs"}, Source: dir{s.Dir}, Target: dir{s.Tag}}
	if s.ReadOnly {
		fs.ReadOnly = &struct{}{}
	}
	out, _ := xml.Marshal(fs)
	return string(out), nil
}

// PathFormat is the image format of a file given by path, from its extension: qcow2 for
// ".qcow2" (in any case), raw for anything else, block devices included. The agent never
// probes the content: a guest can write a qcow2 header into a raw disk.
func PathFormat(p string) string {
	if strings.EqualFold(path.Ext(p), ".qcow2") {
		return "qcow2"
	}
	return "raw"
}

// ValidVolumeName reports whether name is a usable volume name.
func ValidVolumeName(name string) bool { return namePattern.MatchString(name) }

// ValidFormat reports whether format is a plausible image format name.
func ValidFormat(format string) bool { return formatPattern.MatchString(format) }
