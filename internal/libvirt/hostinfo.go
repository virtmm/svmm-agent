package libvirt

import (
	"encoding/xml"
	"runtime"
	"strings"

	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

// readFunc reads a file of the host (os.ReadFile; replaced in tests).
type readFunc func(path string) ([]byte, error)

// hostOS describes the operating system from /etc/os-release (or /usr/lib/os-release) and
// the kernel release. Every field is best effort: a file that cannot be read leaves its
// fields empty.
func hostOS(read readFunc) *agentv1.OperatingSystem {
	out := &agentv1.OperatingSystem{Name: runtime.GOOS}
	for _, path := range []string{"/etc/os-release", "/usr/lib/os-release"} {
		if b, err := read(path); err == nil {
			rel := parseOSRelease(string(b))
			out.Id, out.VersionId, out.Version = rel["ID"], rel["VERSION_ID"], rel["PRETTY_NAME"]
			break
		}
	}
	if b, err := read("/proc/sys/kernel/osrelease"); err == nil {
		out.Kernel = strings.TrimSpace(string(b))
	}
	return out
}

// parseOSRelease reads the KEY=value lines of an os-release file; values may be quoted.
func parseOSRelease(text string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		out[key] = strings.Trim(strings.TrimSpace(value), `"'`)
	}
	return out
}

// tunedProfile is the TuneD profile active on the host (the first line of
// /etc/tuned/active_profile; several profiles are space separated), or "" when TuneD is not
// installed or has no active profile.
func tunedProfile(read readFunc) string {
	b, err := read("/etc/tuned/active_profile")
	if err != nil {
		return ""
	}
	line, _, _ := strings.Cut(strings.TrimSpace(string(b)), "\n")
	return strings.TrimSpace(line)
}

// cpuGeneration is the host CPU model libvirt names in its capabilities, such as
// "Cascadelake-Server" or "EPYC-Rome": the generation that decides which hosts a VM can
// migrate between. "" when libvirt does not say.
func cpuGeneration(caps string) string {
	var doc struct {
		Model string `xml:"host>cpu>model"`
	}
	if xml.Unmarshal([]byte(caps), &doc) != nil {
		return ""
	}
	return strings.TrimSpace(doc.Model)
}
