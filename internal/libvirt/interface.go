package libvirt

import (
	"cmp"
	"context"
	"encoding/xml"
	"fmt"

	"github.com/virtmm/svmm-agent/internal/domainxml"
	"github.com/virtmm/svmm-agent/internal/hypervisor"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

// nic is an <interface> of a domain as the agent reads it.
type nic struct {
	Type string `xml:"type,attr"`
	MAC  struct {
		Address string `xml:"address,attr"`
	} `xml:"mac"`
	Source struct {
		Network string `xml:"network,attr"`
		Bridge  string `xml:"bridge,attr"`
	} `xml:"source"`
	Model struct {
		Type string `xml:"type,attr"`
	} `xml:"model"`
	Link struct {
		State string `xml:"state,attr"`
	} `xml:"link"`
}

func (n nic) spec() domainxml.Interface {
	src := n.Source.Network
	if n.Type == "bridge" {
		src = n.Source.Bridge
	}
	model := cmp.Or(n.Model.Type, "virtio")
	return domainxml.Interface{Type: n.Type, Source: src, Model: model, MAC: n.MAC.Address, LinkDown: n.Link.State == "down"}
}

func domainNICs(domainXML string) ([]nic, error) {
	var doc struct {
		NICs []nic `xml:"devices>interface"`
	}
	if err := xml.Unmarshal([]byte(domainXML), &doc); err != nil {
		return nil, fmt.Errorf("reading domain XML: %w", err)
	}
	return doc.NICs, nil
}

func findNIC(list []nic, mac string) (nic, bool) {
	for _, n := range list {
		if n.MAC.Address == mac {
			return n, true
		}
	}
	return nic{}, false
}

// ChangeInterface adds, edits, removes or plugs/unplugs a NIC of a VM, in the running VM
// (when it is active) and in the saved definition, except for edit, which only changes the
// saved definition and takes effect at the next start. Changing the MAC needs a VM that is
// shut off. ErrNotFound for an unknown VM or NIC; a MAC the VM already uses is refused with
// ErrInvalidSpec.
func (h *Hypervisor) ChangeInterface(_ context.Context, cmd *agentv1.ChangeInterfaceCommand) error {
	return h.withDomain(cmd.GetVmUuid(), func(d Domain) error {
		cfg, err := d.ConfigXML()
		if err != nil {
			return err
		}
		list, err := domainNICs(cfg)
		if err != nil {
			return err
		}
		live := active(d)

		if cmd.GetOp() == agentv1.ChangeInterfaceCommand_OP_ADD {
			mac := cmd.GetMac()
			if mac == "" {
				mac = domainxml.RandomMAC()
			}
			spec := domainxml.Interface{Type: cmd.GetType(), Source: cmd.GetSource(), Model: cmp.Or(cmd.GetModel(), "virtio"), MAC: mac}
			x, err := domainxml.BuildInterface(spec)
			if err != nil {
				return err
			}
			norm, _ := domainxml.NormalizeMAC(mac)
			if _, dup := findNIC(list, norm); dup {
				return fmt.Errorf("%w: the VM already has a NIC with MAC %s", domainxml.ErrInvalidSpec, norm)
			}
			return d.AttachDevice(x, live)
		}

		mac, err := domainxml.NormalizeMAC(cmd.GetMac())
		if err != nil {
			return err
		}
		cur, ok := findNIC(list, mac)
		if !ok {
			return fmt.Errorf("%w: the VM has no NIC with MAC %s", hypervisor.ErrNotFound, mac)
		}
		spec := cur.spec()

		switch cmd.GetOp() {
		case agentv1.ChangeInterfaceCommand_OP_REMOVE:
			x, err := domainxml.BuildInterface(spec)
			if err != nil {
				return err
			}
			return detach(d, x, "the NIC "+mac, func(domainXML string) (bool, error) {
				now, err := domainNICs(domainXML)
				_, there := findNIC(now, mac)
				return there, err
			})
		case agentv1.ChangeInterfaceCommand_OP_SET_LINK:
			spec.LinkDown = !cmd.GetLinkUp()
			x, err := domainxml.BuildInterface(spec)
			if err != nil {
				return err
			}
			return d.UpdateDevice(x, live)
		case agentv1.ChangeInterfaceCommand_OP_EDIT:
			if cmd.GetType() != "" {
				spec.Type, spec.Source = cmd.GetType(), cmd.GetSource()
			}
			if cmd.GetModel() != "" {
				spec.Model = cmd.GetModel()
			}
			if nm := cmd.GetNewMac(); nm != "" {
				norm, err := domainxml.NormalizeMAC(nm)
				if err != nil {
					return err
				}
				if norm != mac {
					if live {
						return fmt.Errorf("%w: the MAC can only change while the VM is shut off", hypervisor.ErrInvalidState)
					}
					if _, dup := findNIC(list, norm); dup {
						return fmt.Errorf("%w: the VM already has a NIC with MAC %s", domainxml.ErrInvalidSpec, norm)
					}
				}
			}
			x, err := domainxml.BuildInterface(spec)
			if err != nil {
				return err
			}
			if nm := cmd.GetNewMac(); nm != "" && !live {
				// libvirt finds the NIC by its MAC, so a change goes as remove and add.
				old, _ := domainxml.BuildInterface(cur.spec())
				if err := d.DetachDevice(old, false); err != nil {
					return err
				}
				spec.MAC = nm
				x, err = domainxml.BuildInterface(spec)
				if err != nil {
					return err
				}
				return d.AttachDevice(x, false)
			}
			return d.UpdateDevice(x, false)
		}
		return hypervisor.ErrUnsupported
	})
}
