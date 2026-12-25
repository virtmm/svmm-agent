package libvirt

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// toolPaths are where distributions put programs that are not on the PATH of most: virtiofsd in
// /usr/libexec (Fedora, SUSE, RHEL) or /usr/lib/qemu (Debian, Ubuntu); vhostmd in /usr/sbin, which
// an unprivileged PATH lacks.
var toolPaths = map[string][]string{
	"virtiofsd": {"/usr/libexec/virtiofsd", "/usr/lib/qemu/virtiofsd", "/usr/lib/virtiofsd"},
	"vhostmd":   {"/usr/sbin/vhostmd", "/sbin/vhostmd", "/usr/local/sbin/vhostmd"},
}

// lookTool finds a helper program: on the PATH, and for those in toolPaths also where they are installed.
func lookTool(name string) (string, error) {
	path, err := exec.LookPath(name)
	if err == nil {
		return path, err
	}
	for _, p := range toolPaths[name] {
		if st, serr := os.Stat(p); serr == nil && !st.IsDir() {
			return p, nil
		}
	}
	return "", err
}

// infoTimeout is how long `qemu-img info` may take. It only reads headers, so more than this means
// storage that does not answer (a hung NFS mount), which would stop the agent: commands run one at
// a time. The other tools have no limit, because a commit can take hours.
var infoTimeout = 30 * time.Second

var errNoAnswer = errors.New("the storage may be hanging")

// runTool runs a helper program and returns what it printed.
func runTool(path string, args ...string) ([]byte, error) {
	if len(args) == 0 || args[0] != "info" {
		return exec.Command(path, args...).Output()
	}
	ctx, cancel := context.WithTimeout(context.Background(), infoTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, args...).Output()
	if err != nil && ctx.Err() != nil {
		return nil, fmt.Errorf("no answer in %s: %w", infoTimeout, errNoAnswer)
	}
	return out, err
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
