package libvirt

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strings"

	"libvirt.org/go/libvirtxml"

	"github.com/virtmm/svmm-agent/internal/domainxml"
	"github.com/virtmm/svmm-agent/internal/hypervisor"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

var (
	memBackingRE   = regexp.MustCompile(`(?s)<memoryBacking\b[^>]*?(/>|>.*?</memoryBacking>)`)
	sharedAccessRE = regexp.MustCompile(`<access\s+mode=['"]shared['"]`)
	emptyBackingRE = regexp.MustCompile(`^<memoryBacking\s*/>$`)
	sharedBacking  = `<memoryBacking><source type="memfd"/><access mode="shared"/></memoryBacking>`
)

// ChangeFilesystem adds or removes a virtiofs share in the saved definition of a VM. Adding the
// first one gives the VM shared memory backing; a VM whose memory backing is not shared is
// refused with ErrInvalidState.
func (h *Hypervisor) ChangeFilesystem(_ context.Context, cmd *agentv1.ChangeFilesystemCommand) error {
	if !domainxml.ValidTag(cmd.GetTarget()) {
		return fmt.Errorf("%w: the mount tag %q must be 1 to 36 letters, digits, _ or -", domainxml.ErrInvalidSpec, cmd.GetTarget())
	}
	c, err := h.connection()
	if err != nil {
		return err
	}
	return h.withDomain(cmd.GetVmUuid(), func(d Domain) error {
		cfg, err := d.ConfigXML()
		if err != nil {
			return err
		}
		var out string
		switch cmd.GetOp() {
		case agentv1.ChangeFilesystemCommand_OP_ADD:
			out, err = addShare(cfg, cmd)
		case agentv1.ChangeFilesystemCommand_OP_REMOVE:
			out, err = removeShare(cfg, cmd.GetTarget())
		default:
			err = hypervisor.ErrUnsupported
		}
		if err != nil {
			return err
		}
		return redefine(c, out)
	})
}

// shares maps each virtiofs-style share of the definition (by mount tag) to its text.
func shares(domainXML string) map[string]string {
	out := map[string]string{}
	for _, text := range fsBlockRE.FindAllString(domainXML, -1) {
		var def libvirtxml.DomainFilesystem
		if def.Unmarshal(text) == nil && def.Target != nil {
			out[def.Target.Dir] = text
		}
	}
	return out
}

func addShare(cfg string, cmd *agentv1.ChangeFilesystemCommand) (string, error) {
	x, err := domainxml.BuildFilesystem(domainxml.FilesystemShare{Dir: cmd.GetSourceDir(), Tag: cmd.GetTarget(), ReadOnly: cmd.GetReadonly()})
	if err != nil {
		return "", err
	}
	if st, err := os.Stat(cmd.GetSourceDir()); err != nil || !st.IsDir() {
		return "", fmt.Errorf("%w: %s is not a directory on this host", domainxml.ErrInvalidSpec, cmd.GetSourceDir())
	}
	if _, dup := shares(cfg)[cmd.GetTarget()]; dup {
		return "", fmt.Errorf("%w: the VM already shares a directory with the tag %s", domainxml.ErrInvalidSpec, cmd.GetTarget())
	}
	i := strings.LastIndex(cfg, "</devices>")
	if i < 0 {
		return "", fmt.Errorf("%w: the domain XML has no devices", domainxml.ErrInvalidSpec)
	}
	cfg = cfg[:i] + x + cfg[i:]

	switch backing := memBackingRE.FindString(cfg); {
	case backing == "":
		j := strings.Index(cfg, "<devices")
		if j < 0 {
			return "", fmt.Errorf("%w: the domain XML has no devices", domainxml.ErrInvalidSpec)
		}
		cfg = cfg[:j] + sharedBacking + cfg[j:]
	case emptyBackingRE.MatchString(backing):
		cfg = strings.Replace(cfg, backing, sharedBacking, 1)
	case !sharedAccessRE.MatchString(backing):
		return "", fmt.Errorf("%w: the VM has a memory backing without shared access, which virtiofs needs", hypervisor.ErrInvalidState)
	}
	return cfg, nil
}

func removeShare(cfg, tag string) (string, error) {
	text, ok := shares(cfg)[tag]
	if !ok {
		return "", fmt.Errorf("%w: the VM shares no directory with the tag %s", hypervisor.ErrNotFound, tag)
	}
	return strings.Replace(cfg, text, "", 1), nil
}
