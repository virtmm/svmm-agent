// Package domainxml builds libvirt domain XML from a VmSpec. It is pure: no
// libvirt connection, no files. The libvirt hypervisor resolves the host facts and
// the disk path first and passes them in, so the same code serves the real agent,
// the fake agent and the tests.
package domainxml

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"

	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

const (
	// MinMemory is the smallest guest memory the agent will define.
	MinMemory = 64 << 20
	// MaxVCPUs bounds the vCPU count; libvirt applies the host's own limit.
	MaxVCPUs = 1024
	// DefaultPool and DefaultNetwork are used when a spec leaves them empty.
	DefaultPool    = "default"
	DefaultNetwork = "default"

	// DefaultDiskSize is the size of a new volume when the spec leaves it unset.
	DefaultDiskSize = 10 << 30
)

var (
	namePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	// poolPattern and networkPattern keep names to what libvirt objects are
	// normally called, since they end up in XML and in paths.
	poolPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	osPattern   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,63}$`)
)

// Host is what the builder needs to know about the machine.
type Host struct {
	// Arch is the host architecture as libvirt names it, for example "x86_64".
	Arch string
	// KVM is true when guests can use hardware virtualization.
	KVM bool
	// Session is true for a user (qemu:///session) connection: it has no virtual networks, so a new
	// VM gets user-mode networking.
	Session bool
	// Topology is the host's CPUs, NUMA nodes and huge page sizes, when known; tuning is checked
	// against it.
	Topology *HostTopology
}

// ErrInvalidSpec wraps every validation failure.
var ErrInvalidSpec = errors.New("invalid VM spec")

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidSpec, fmt.Sprintf(format, args...))
}

// Validate checks a spec without needing the host. It returns the first problem.
func Validate(s *agentv1.VmSpec) error {
	if s == nil {
		return invalid("no spec")
	}
	if !namePattern.MatchString(s.GetName()) {
		return invalid("name must be 1-64 letters, digits, '.', '_' or '-', starting with a letter or digit")
	}
	if s.GetMemoryBytes() < MinMemory {
		return invalid("memory must be at least %d MiB", MinMemory>>20)
	}
	if s.GetVcpus() < 1 || s.GetVcpus() > MaxVCPUs {
		return invalid("vcpus must be between 1 and %d", MaxVCPUs)
	}
	if v := s.GetOsVariant(); v != "" && !osPattern.MatchString(v) {
		return invalid("os_variant %q is not a short id like fedora40", v)
	}
	if n := s.GetNetwork(); n != "" && !poolPattern.MatchString(n) {
		return invalid("network name %q is not valid", n)
	}

	d := s.GetDisk()
	switch d.GetKind() {
	case agentv1.VmSpec_Disk_KIND_NONE:
	case agentv1.VmSpec_Disk_KIND_UNSPECIFIED, agentv1.VmSpec_Disk_KIND_NEW_QCOW2, agentv1.VmSpec_Disk_KIND_NEW_RAW:
		if d.GetKind() != agentv1.VmSpec_Disk_KIND_UNSPECIFIED && d.GetSizeBytes() == 0 {
			return invalid("a new disk needs a size")
		}
		if p := d.GetPool(); p != "" && !poolPattern.MatchString(p) {
			return invalid("storage pool name %q is not valid", p)
		}
	case agentv1.VmSpec_Disk_KIND_EXISTING:
		if err := absolutePath("disk path", d.GetPath()); err != nil {
			return err
		}
	default:
		return invalid("unknown disk kind")
	}

	src := s.GetSource()
	switch src.GetKind() {
	case agentv1.VmSpec_InstallSource_KIND_UNSPECIFIED, agentv1.VmSpec_InstallSource_KIND_NONE:
	case agentv1.VmSpec_InstallSource_KIND_ISO:
		if err := absolutePath("ISO path", src.GetPath()); err != nil {
			return err
		}
	case agentv1.VmSpec_InstallSource_KIND_PXE:
	default:
		return invalid("unknown install source")
	}

	if !HasDisk(s) && src.GetKind() != agentv1.VmSpec_InstallSource_KIND_ISO &&
		src.GetKind() != agentv1.VmSpec_InstallSource_KIND_PXE {
		return invalid("nothing to boot: choose a disk, an ISO or network boot")
	}
	return nil
}

// NewDisk reports whether the spec asks for a volume to be created.
func NewDisk(s *agentv1.VmSpec) bool {
	switch s.GetDisk().GetKind() {
	case agentv1.VmSpec_Disk_KIND_UNSPECIFIED, agentv1.VmSpec_Disk_KIND_NEW_QCOW2, agentv1.VmSpec_Disk_KIND_NEW_RAW:
		// An unset disk is a new qcow2 volume of the default size.
		return true
	}
	return false
}

// HasDisk reports whether the VM will have a disk at all.
func HasDisk(s *agentv1.VmSpec) bool {
	return NewDisk(s) || s.GetDisk().GetKind() == agentv1.VmSpec_Disk_KIND_EXISTING
}

// VolumeSize is the capacity of the new volume.
func VolumeSize(s *agentv1.VmSpec) uint64 {
	if n := s.GetDisk().GetSizeBytes(); n > 0 {
		return n
	}
	return DefaultDiskSize
}

// VolumeFormat is "qcow2" or "raw" for a new disk.
func VolumeFormat(s *agentv1.VmSpec) string {
	if s.GetDisk().GetKind() == agentv1.VmSpec_Disk_KIND_NEW_RAW {
		return "raw"
	}
	return "qcow2"
}

// VolumeName is the file name of the new volume: the VM name and the format.
func VolumeName(s *agentv1.VmSpec) string {
	ext := "qcow2"
	if VolumeFormat(s) == "raw" {
		ext = "img"
	}
	return s.GetName() + "." + ext
}

// Pool is the storage pool of a new volume.
func Pool(s *agentv1.VmSpec) string {
	if p := s.GetDisk().GetPool(); p != "" {
		return p
	}
	return DefaultPool
}

func absolutePath(what, p string) error {
	if p == "" {
		return invalid("%s must not be empty", what)
	}
	if !strings.HasPrefix(p, "/") || path.Clean(p) != p {
		return invalid("%s must be an absolute path without '..' or '//'", what)
	}
	return nil
}
