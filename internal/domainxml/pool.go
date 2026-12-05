package domainxml

import (
	"regexp"
	"strings"

	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
	"libvirt.org/go/libvirtxml"
)

// hostPattern is a host name or an IP address as the NFS server of a pool.
var hostPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.:-]{0,252}$`)

// BuildPool returns the libvirt XML of the storage pool a create_pool command asks for:
// a directory, or an NFS export mounted at the target path. Failures wrap ErrInvalidSpec.
func BuildPool(cmd *agentv1.CreatePoolCommand) (string, error) {
	if cmd == nil || !namePattern.MatchString(cmd.GetName()) {
		return "", invalid("pool name must be 1-64 letters, digits, '.', '_' or '-', starting with a letter or digit")
	}
	if err := absolutePath("target path", cmd.GetTargetPath()); err != nil {
		return "", err
	}
	def := libvirtxml.StoragePool{
		Name:   cmd.GetName(),
		Target: &libvirtxml.StoragePoolTarget{Path: cmd.GetTargetPath()},
	}
	switch cmd.GetType() {
	case agentv1.CreatePoolCommand_TYPE_DIR:
		if cmd.GetSourceHost() != "" || cmd.GetSourceDir() != "" {
			return "", invalid("a directory pool has no remote source")
		}
		def.Type = "dir"
	case agentv1.CreatePoolCommand_TYPE_NETFS:
		if !hostPattern.MatchString(cmd.GetSourceHost()) {
			return "", invalid("an NFS pool needs the host name or address of the server")
		}
		if err := absolutePath("source directory", cmd.GetSourceDir()); err != nil {
			return "", err
		}
		def.Type = "netfs"
		def.Source = &libvirtxml.StoragePoolSource{
			Host:   []libvirtxml.StoragePoolSourceHost{{Name: cmd.GetSourceHost()}},
			Dir:    &libvirtxml.StoragePoolSourceDir{Path: cmd.GetSourceDir()},
			Format: &libvirtxml.StoragePoolSourceFormat{Type: "nfs"},
		}
	default:
		return "", invalid("unknown pool type")
	}
	return def.Marshal()
}

// InPool reports whether path lies inside the pool directory target.
func InPool(target, path string) bool {
	target = strings.TrimRight(target, "/")
	return target != "" && strings.HasPrefix(path, target+"/")
}
