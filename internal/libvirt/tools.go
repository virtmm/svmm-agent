package libvirt

import (
	"os"
	"os/exec"
	"strings"
)

// virtiofsdPaths are where distributions put virtiofsd, which is not on the PATH of most:
// /usr/libexec (Fedora, SUSE, RHEL), /usr/lib/qemu (Debian, Ubuntu).
var virtiofsdPaths = []string{"/usr/libexec/virtiofsd", "/usr/lib/qemu/virtiofsd", "/usr/lib/virtiofsd"}

// lookTool finds a helper program: on the PATH, and for virtiofsd also where it is installed.
func lookTool(name string) (string, error) {
	path, err := exec.LookPath(name)
	if err == nil || name != "virtiofsd" {
		return path, err
	}
	for _, p := range virtiofsdPaths {
		if st, serr := os.Stat(p); serr == nil && !st.IsDir() {
			return p, nil
		}
	}
	return "", err
}

// runTool runs a helper program and returns what it printed.
func runTool(path string, args ...string) ([]byte, error) {
	return exec.Command(path, args...).Output()
}

// imageFormatsOfInterest are the disk image formats worth offering, in the order shown.
var imageFormatsOfInterest = []string{"raw", "qcow2", "qed", "vdi", "vhdx", "vmdk", "vpc"}

// imageFormats lists the disk image formats qemu-img supports, from the "Supported formats:"
// line of `qemu-img --help`. Empty when qemu-img is missing or its output is not understood.
func (h *Hypervisor) imageFormats() []string {
	path, err := h.findTool("qemu-img")
	if err != nil {
		return nil
	}
	out, err := h.runTool(path, "--help")
	if err != nil {
		return nil
	}
	return parseImageFormats(string(out))
}

func parseImageFormats(help string) []string {
	have := map[string]bool{}
	// "Supported formats: a b c" on one line (older qemu-img), or "Supported image formats:" followed
	// by indented lines of names after a blank line (qemu-img 11).
	listing, seen := false, false
	for _, line := range strings.Split(help, "\n") {
		trimmed := strings.TrimSpace(line)
		if listing {
			indented := strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t")
			switch {
			case trimmed == "" && seen:
				listing = false
			case trimmed != "" && !indented:
				listing = false
			default:
				for _, f := range strings.Fields(trimmed) {
					have[f], seen = true, true
				}
			}
			continue
		}
		for _, heading := range []string{"Supported formats:", "Supported image formats:"} {
			if rest, ok := strings.CutPrefix(trimmed, heading); ok {
				listing, seen = true, false
				for _, f := range strings.Fields(rest) {
					have[f], seen = true, true
				}
			}
		}
	}
	var out []string
	for _, f := range imageFormatsOfInterest {
		if have[f] {
			out = append(out, f)
		}
	}
	return out
}
