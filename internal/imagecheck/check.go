// Package imagecheck decides whether an image file may be used as a VM disk or CD-ROM. An image is
// untrusted input that the hypervisor parses and, for qcow2, follows to other files: a backing
// file or external data file can name any file of the host. So the format is never guessed from
// the file: it must be the one declared, and a qcow2 may point nowhere.
package imagecheck

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
)

// ErrRefused is wrapped by every reason an image is not accepted.
var ErrRefused = errors.New("image refused")

// Runner runs `qemu-img` with arguments and returns its output.
type Runner func(args ...string) ([]byte, error)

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
	// No -f: let qemu-img say what the file is, so a raw file that really is a qcow2 is seen.
	out, err := run("info", "--output=json", "--force-share", "--", path)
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

// Backing says which file the image at path is an overlay of ("" when it has no backing file) and
// the format qemu-img knows that file by. It is for the overlays of external snapshots, which are
// the host's own: it does not judge the image the way Check does.
func Backing(run Runner, path string) (file, format string, err error) {
	file, format, _, err = References(run, path)
	return file, format, err
}

// References is Backing that also says which external data file the image has ("" when it has none),
// as the image names it: it can be a relative path.
func References(run Runner, path string) (file, format, dataFile string, err error) {
	out, err := run("info", "--output=json", "--force-share", "--", path)
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && len(ee.Stderr) > 0 {
			return "", "", "", fmt.Errorf("qemu-img cannot read %s: %s", path, strings.TrimSpace(string(ee.Stderr)))
		}
		return "", "", "", fmt.Errorf("qemu-img failed on %s: %w", path, err)
	}
	var in info
	if err := json.Unmarshal(out, &in); err != nil {
		return "", "", "", fmt.Errorf("qemu-img gave no usable answer for %s: %w", path, err)
	}
	file = in.FullBacking
	if file == "" {
		file = in.BackingFilename
	}
	return file, in.BackingFormat, in.FormatSpecific.Data.DataFile, nil
}
