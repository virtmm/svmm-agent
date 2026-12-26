package libvirt

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/virtmm/svmm-agent/internal/domainxml"
	"github.com/virtmm/svmm-agent/internal/hypervisor"
	"github.com/virtmm/svmm-agent/internal/progress"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

// maxDefineXML bounds the XML accepted by DefineVM.
const maxDefineXML = 1 << 20

// DefineVM defines a VM from raw XML. The XML is not parsed into a model and
// written back: libvirt gets exactly what the operator wrote. We check that it is
// well formed and a <domain>, and that every disk source is a storage pool volume.
func (h *Hypervisor) DefineVM(_ context.Context, domXML string, start bool) (hypervisor.VMRef, error) {
	if err := checkDomainXML(domXML); err != nil {
		return hypervisor.VMRef{}, err
	}
	c, err := h.connection()
	if err != nil {
		return hypervisor.VMRef{}, err
	}
	if err := h.checkDomainDisks(c, domXML); err != nil {
		return hypervisor.VMRef{}, err
	}
	return defineAndStart(nil, c, domXML, start)
}

// CreateVM builds the XML from spec, makes the disk volume and defines the VM.
func (h *Hypervisor) CreateVM(ctx context.Context, spec *agentv1.VmSpec, start bool) (hypervisor.VMRef, error) {
	if err := domainxml.Validate(spec); err != nil {
		return hypervisor.VMRef{}, err
	}
	c, err := h.connection()
	if err != nil {
		return hypervisor.VMRef{}, err
	}
	caps, err := c.GetCapabilities()
	if err != nil {
		return hypervisor.VMRef{}, err
	}
	host := hostFor(caps)
	host.Session = strings.Contains(h.uri, "/session")
	host.Topology = tuningTopology(caps)
	if err := domainxml.ValidateTuning(spec, host); err != nil {
		return hypervisor.VMRef{}, err
	}
	if len(spec.GetHostDevices()) > 0 {
		if host.Devices, err = h.pciDevices(c); err != nil {
			return hypervisor.VMRef{}, fmt.Errorf("%w: the host's PCI devices cannot be read: %v", domainxml.ErrInvalidSpec, err)
		}
	}
	if err := domainxml.ValidateHostDevices(spec, host); err != nil {
		return hypervisor.VMRef{}, err
	}
	// An existing disk and an ISO must be pool volumes, backing chain included.
	if domainxml.HasDisk(spec) && !domainxml.NewDisk(spec) {
		if err := h.checkPoolPath(c, spec.GetDisk().GetPath(), domainxml.PathFormat(spec.GetDisk().GetPath())); err != nil {
			return hypervisor.VMRef{}, err
		}
	}
	if src := spec.GetSource(); src.GetKind() == agentv1.VmSpec_InstallSource_KIND_ISO {
		if err := h.checkPoolPath(c, src.GetPath(), "raw"); err != nil {
			return hypervisor.VMRef{}, err
		}
	}

	// Refuse a name that is taken before creating anything.
	if d, err := c.LookupDomainByName(spec.GetName()); err == nil {
		_ = d.Free()
		return hypervisor.VMRef{}, fmt.Errorf("%w: a VM named %q", hypervisor.ErrAlreadyExists, spec.GetName())
	}

	// Never redefine a domain that has the UUID: libvirt would take a definition with the same name and
	// UUID as an edit.
	if id, _ := domainxml.NormalizeUUID(spec.GetUuid()); id != "" {
		if d, err := c.LookupDomain(id); err == nil {
			_ = d.Free()
			return hypervisor.VMRef{}, fmt.Errorf("%w: a VM with UUID %s", hypervisor.ErrAlreadyExists, id)
		}
	}

	steps := 1 + btoi(domainxml.NewDisk(spec)) + btoi(start)
	seq := progress.NewSequence(ctx, steps)
	diskPath, created, pool := "", false, domainxml.Pool(spec)
	switch {
	case domainxml.NewDisk(spec):
		seq.Next("disk", "Creating the disk in pool "+pool)
		diskPath, err = c.CreateVolume(pool, domainxml.VolumeName(spec), domainxml.VolumeFormat(spec), domainxml.VolumeSize(spec))
		if err != nil {
			return hypervisor.VMRef{}, fmt.Errorf("create disk in pool %q: %w", pool, err)
		}
		created = true
	case domainxml.HasDisk(spec):
		diskPath = spec.GetDisk().GetPath()
	}

	seq.Next("define", "Defining the VM")
	domXML, err := domainxml.Build(spec, host, diskPath)
	if err == nil {
		var ref hypervisor.VMRef
		ref, err = defineAndStart(seq, c, domXML, start)
		if ref.UUID != "" {
			return ref, err
		}
	}
	// Nothing was defined: do not leave an orphan volume behind.
	if created {
		_ = c.DeleteVolume(pool, domainxml.VolumeName(spec))
	}
	return hypervisor.VMRef{}, err
}

// btoi is 1 for true: the number of steps a choice adds.
func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// defineAndStart defines the domain, then starts it on request.
func defineAndStart(seq *progress.Sequence, c Conn, domXML string, start bool) (hypervisor.VMRef, error) {
	d, err := c.DefineDomain(domXML)
	if err != nil {
		return hypervisor.VMRef{}, err
	}
	defer func() { _ = d.Free() }()
	uuid, err := d.UUID()
	if err != nil {
		return hypervisor.VMRef{}, err
	}
	name, _ := d.Name()
	ref := hypervisor.VMRef{UUID: uuid, Name: name}
	if start {
		seq.Next("start", "Starting the VM")
		if err := d.Create(); err != nil {
			return ref, fmt.Errorf("defined, but could not start: %w", err)
		}
	}
	return ref, nil
}

// checkDomainXML verifies that s is well formed XML whose root is <domain>.
func checkDomainXML(s string) error {
	if strings.TrimSpace(s) == "" {
		return fmt.Errorf("%w: the XML is empty", domainxml.ErrInvalidSpec)
	}
	if len(s) > maxDefineXML {
		return fmt.Errorf("%w: the XML is larger than %d bytes", domainxml.ErrInvalidSpec, maxDefineXML)
	}
	dec := xml.NewDecoder(strings.NewReader(s))
	root := ""
	var stack []string
	for {
		tok, err := dec.Token()
		if err != nil {
			if errors.Is(err, io.EOF) && root != "" {
				break
			}
			return fmt.Errorf("%w: %v", domainxml.ErrInvalidSpec, err)
		}
		switch t := tok.(type) {
		case xml.Directive:
			// A DOCTYPE or an entity: a default attribute from a DTD is something this check never sees.
			return fmt.Errorf("%w: a DOCTYPE or an entity is not allowed in domain XML", domainxml.ErrInvalidSpec)
		case xml.StartElement:
			if root == "" {
				root = t.Name.Local
				if root != "domain" {
					return fmt.Errorf("%w: the root element is <%s>, not <domain>", domainxml.ErrInvalidSpec, root)
				}
			}
			if err := checkNamespaces(t, slices.Contains(stack, "metadata")); err != nil {
				return err
			}
			stack = append(stack, t.Name.Local)
		case xml.EndElement:
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
		}
	}
	return nil
}

// domainNamespaces are the XML namespaces the body of a domain may use: libosinfo only describes
// the guest. Anything else, above all libvirt's qemu namespace (<qemu:commandline> runs any QEMU
// argument, so reads and writes host files), is only accepted inside <metadata>, which libvirt keeps
// without acting on it.
var domainNamespaces = []string{"", "http://libosinfo.org/xmlns/libvirt/domain/1.0", "http://www.w3.org/XML/1998/namespace", "xmlns"}

func checkNamespaces(se xml.StartElement, inMetadata bool) error {
	if inMetadata {
		return nil
	}
	if !slices.Contains(domainNamespaces, se.Name.Space) {
		return fmt.Errorf("%w: <%s> uses the namespace %s, which a domain may only use inside <metadata>", domainxml.ErrInvalidSpec, se.Name.Local, se.Name.Space)
	}
	for _, a := range se.Attr {
		if !slices.Contains(domainNamespaces, a.Name.Space) {
			return fmt.Errorf("%w: the attribute %s of <%s> uses the namespace %s, which a domain may only use inside <metadata>", domainxml.ErrInvalidSpec, a.Name.Local, se.Name.Local, a.Name.Space)
		}
	}
	return nil
}

// hostFor picks the architecture and acceleration to build for: the host's own
// architecture when it offers guests of it (an aarch64 Raspberry Pi builds aarch64
// guests, with KVM when available), else x86_64, else its first guest architecture.
func hostFor(caps string) domainxml.Host {
	var doc struct {
		Host struct {
			CPU struct {
				Arch string `xml:"arch"`
			} `xml:"cpu"`
		} `xml:"host"`
		Guests []struct {
			Arch struct {
				Name    string `xml:"name,attr"`
				Domains []struct {
					Type string `xml:"type,attr"`
				} `xml:"domain"`
			} `xml:"arch"`
		} `xml:"guest"`
	}
	if err := xml.Unmarshal([]byte(caps), &doc); err != nil {
		return domainxml.Host{}
	}
	offered := map[string]bool{}
	first := ""
	for _, g := range doc.Guests {
		offered[g.Arch.Name] = true
		if first == "" {
			first = g.Arch.Name
		}
	}
	host := domainxml.Host{Arch: first}
	switch native := doc.Host.CPU.Arch; {
	case offered[native]:
		host.Arch = native
	case offered["x86_64"]:
		host.Arch = "x86_64"
	}
	for _, g := range doc.Guests {
		if g.Arch.Name != host.Arch {
			continue
		}
		for _, d := range g.Arch.Domains {
			if d.Type == "kvm" {
				host.KVM = true
			}
		}
	}
	return host
}
