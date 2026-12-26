// Package imagecheck decides whether an image file may be used as a VM disk or CD-ROM. An image is
// untrusted input that the hypervisor parses and, for qcow2, follows to other files: a backing
// file or external data file can name any file of the host. So the format is never guessed from
// the file: it must be the one declared, and a qcow2 may point nowhere.
package imagecheck

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

// ErrRefused is wrapped by every reason an image is not accepted.
var ErrRefused = errors.New("image refused")

// Runner runs `qemu-img` with arguments and returns its output. It runs as the user as, or as the
// agent's own user when as is nil.
type Runner func(as *syscall.Credential, args ...string) ([]byte, error)

// geteuid is os.Geteuid, replaced in tests.
var geteuid = os.Geteuid

// runInfo runs qemu-img info on path. No -f: qemu-img says what the file is. An NFS export with
// root_squash keeps root out of an image only its owner may read, so a file the agent has no
// permission to open is read once more as its owner.
func runInfo(run Runner, path string) ([]byte, error) {
	args := []string{"info", "--output=json", "--force-share", "--", path}
	out, err := run(nil, args...)
	if err != nil {
		if owner := deniedOwner(path); owner != nil {
			return run(owner, args...)
		}
	}
	return out, err
}

// deniedOwner is the owner of the file at path when the agent is root and still may not open it;
// nil in any other case, or when the owner is root too.
func deniedOwner(path string) *syscall.Credential {
	if geteuid() != 0 {
		return nil
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err == nil {
		_ = f.Close()
	}
	if !errors.Is(err, fs.ErrPermission) {
		return nil
	}
	fi, err := os.Stat(path)
	if err != nil {
		return nil
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st.Uid == 0 {
		return nil
	}
	return &syscall.Credential{Uid: st.Uid, Gid: st.Gid}
}

// Formats are what may be uploaded or downloaded: "iso" is a raw file with an ISO 9660 header.
var Formats = []string{"qcow2", "raw", "iso"}

// Valid says whether format is one of Formats.
func Valid(format string) bool {
	for _, f := range Formats {
		if f == format {
			return true
		}
	}
	return false
}

// info is the part of `qemu-img info --output=json` the check reads.
type info struct {
	Format          string `json:"format"`
	VirtualSize     uint64 `json:"virtual-size"`
	BackingFilename string `json:"backing-filename"`
	FullBacking     string `json:"full-backing-filename"`
	BackingFormat   string `json:"backing-filename-format"`
	FormatSpecific  struct {
		Data struct {
			DataFile string `json:"data-file"`
			Extents  []struct {
				Filename string `json:"filename"`
			} `json:"extents"` // of a VMDK: the files with its data, itself when it is one file
		} `json:"data"`
	} `json:"format-specific"`
}

// Check looks at the file at path, which must be an image of the declared format. maxVirtual (0:
// no limit) caps the size the guest would see, so a small file cannot claim a huge disk.
func Check(run Runner, path, format string, maxVirtual uint64) error {
	if !Valid(format) {
		return fmt.Errorf("%w: the format %q is not accepted (use qcow2, raw or iso)", ErrRefused, format)
	}
	if format == "iso" {
		if err := checkISO(path); err != nil {
			return err
		}
	}
	// The format is probed, so a raw file that really is a qcow2 is seen.
	out, err := runInfo(run, path)
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && len(ee.Stderr) > 0 {
			return fmt.Errorf("%w: qemu-img cannot read it: %s", ErrRefused, strings.TrimSpace(string(ee.Stderr)))
		}
		return fmt.Errorf("%w: qemu-img failed: %v", ErrRefused, err)
	}
	var in info
	if err := json.Unmarshal(out, &in); err != nil {
		return fmt.Errorf("%w: qemu-img gave no usable answer: %v", ErrRefused, err)
	}
	want := format
	if format == "iso" {
		want = "raw"
	}
	switch {
	case in.Format != want:
		return fmt.Errorf("%w: it is declared %s but the content is %s", ErrRefused, format, in.Format)
	case in.BackingFilename != "" || in.FullBacking != "":
		return fmt.Errorf("%w: it has a backing file (%s), which would read a file of the host", ErrRefused, in.BackingFilename)
	case in.FormatSpecific.Data.DataFile != "":
		return fmt.Errorf("%w: it has an external data file (%s)", ErrRefused, in.FormatSpecific.Data.DataFile)
	case maxVirtual > 0 && in.VirtualSize > maxVirtual:
		return fmt.Errorf("%w: it claims a disk of %d bytes, the limit is %d", ErrRefused, in.VirtualSize, maxVirtual)
	}
	return nil
}

// isoMarkers are what sits 32769 bytes into an ISO 9660 image (and a UDF one).
var isoMarkers = []string{"CD001", "BEA01"}

func checkISO(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	buf := make([]byte, 5)
	if _, err := f.ReadAt(buf, 0x8001); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	for _, m := range isoMarkers {
		if string(buf) == m {
			return nil
		}
	}
	return fmt.Errorf("%w: it is declared iso but has no ISO 9660 header", ErrRefused)
}

// Links says which files QEMU opens with the image at path, read from its header by qemu-img:
// the backing file ("" when none) and, for a qcow2, the external data file ("" when none). A
// relative backing file is made absolute against the image's directory, as QEMU resolves it. A
// relative data file is refused, because QEMU opens it from its own working directory, and so is a
// VMDK with extents in other files.
func Links(run Runner, path string) (backing, dataFile string, err error) {
	h, err := ReadHeader(run, path)
	return h.Backing, h.DataFile, err
}

// Header is what qemu-img finds in an image: its format, the files Links names and the format
// recorded for the backing file ("" when none is).
type Header struct{ Format, Backing, BackingFormat, DataFile string }

// ReadHeader reads the header of the image at path, with the rules of Links.
func ReadHeader(run Runner, path string) (Header, error) {
	in, err := infoOf(run, path)
	if err != nil {
		return Header{}, err
	}
	for _, e := range in.FormatSpecific.Data.Extents {
		if e.Filename != path {
			return Header{}, fmt.Errorf("%w: %s is a VMDK with data in another file (%s)", ErrRefused, path, e.Filename)
		}
	}
	backing, dataFile := in.FullBacking, ""
	if backing == "" {
		backing = in.BackingFilename
	}
	if in.Format == "qcow2" {
		dataFile = in.FormatSpecific.Data.DataFile
	}
	if dataFile != "" && !filepath.IsAbs(dataFile) {
		return Header{}, fmt.Errorf("%w: the external data file of %s is a relative name (%s): use an absolute path", ErrRefused, path, dataFile)
	}
	if backing, err = near(path, backing); err != nil {
		return Header{}, err
	}
	if dataFile, err = near(path, dataFile); err != nil {
		return Header{}, err
	}
	return Header{Format: in.Format, Backing: backing, BackingFormat: in.BackingFormat, DataFile: dataFile}, nil
}

// near makes name absolute against the directory of the image at path, and clean (see Clean).
func near(path, name string) (string, error) {
	if name == "" {
		return "", nil
	}
	// QEMU reads what is before such a colon as a protocol.
	if first, _, _ := strings.Cut(name, "/"); strings.Contains(first, ":") {
		return "", fmt.Errorf("%w: %s names %s, which QEMU does not open as a file path", ErrRefused, path, name)
	}
	if !filepath.IsAbs(name) {
		dir, _ := filepath.Split(path) // not Dir or Join: they clean
		name = dir + name
	}
	return Clean(name)
}

// Clean is filepath.Clean for an absolute path that QEMU opens as it is written. Cleaning drops a
// ".." as text, but the kernel follows a link before it goes up: a path that would then lead to
// another file, or that cannot be compared, is refused.
func Clean(path string) (string, error) {
	clean := filepath.Clean(path)
	if !slices.Contains(strings.Split(path, "/"), "..") {
		return clean, nil
	}
	// The directories are compared, not the files: names in the image's own header start from there.
	dir, base := filepath.Split(path)
	opened, oerr := filepath.EvalSymlinks(dir)
	checked, cerr := filepath.EvalSymlinks(filepath.Dir(clean))
	if err := cmp.Or(oerr, cerr); err != nil {
		return "", fmt.Errorf("%w: cannot tell where the \"..\" in %s leads: %v", ErrRefused, path, err)
	}
	if opened != checked || base != filepath.Base(clean) {
		return "", fmt.Errorf("%w: %s goes up with \"..\" from a symbolic link, so it is not %s", ErrRefused, path, clean)
	}
	return clean, nil
}

// infoOf runs qemu-img info on path, letting it probe the format.
func infoOf(run Runner, path string) (info, error) {
	out, err := runInfo(run, path)
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && len(ee.Stderr) > 0 {
			return info{}, fmt.Errorf("qemu-img cannot read %s: %s", path, strings.TrimSpace(string(ee.Stderr)))
		}
		return info{}, fmt.Errorf("qemu-img failed on %s: %w", path, err)
	}
	var in info
	if err := json.Unmarshal(out, &in); err != nil {
		return info{}, fmt.Errorf("qemu-img gave no usable answer for %s: %w", path, err)
	}
	return in, nil
}

// Backing says which file the image at path is an overlay of ("" when it has no backing file) and
// the format qemu-img knows that file by. It is for the overlays of external snapshots, which are
// the host's own: it does not judge the image the way Check does.
func Backing(run Runner, path string) (file, format string, err error) {
	in, err := infoOf(run, path)
	if err != nil {
		return "", "", err
	}
	file = in.FullBacking
	if file == "" {
		file = in.BackingFilename
	}
	return file, in.BackingFormat, nil
}
