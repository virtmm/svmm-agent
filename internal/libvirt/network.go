package libvirt

import (
	"context"
	"errors"
	"fmt"

	"github.com/virtmm/svmm-agent/internal/domainxml"
	"github.com/virtmm/svmm-agent/internal/hypervisor"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
	lv "libvirt.org/go/libvirt"
)

// Network is the part of a libvirt virtual network the agent uses. Free releases it.
type Network interface {
	Active() (bool, error)
	Start() error
	// Stop deactivates the network.
	Stop() error
	// Delete removes the definition of an inactive network.
	Delete() error
	SetAutostart(on bool) error
	Free() error
}

// IsNoNetwork reports whether err says that a virtual network does not exist.
func IsNoNetwork(err error) bool {
	var lerr lv.Error
	return errors.As(err, &lerr) && lerr.Code == lv.ERR_NO_NETWORK
}

// CreateNetwork defines a virtual network and starts it when asked. A network
// defined but not started is kept, so that a start failure (for example an address
// that clashes with a route of the host) can be seen and fixed from the host page.
func (h *Hypervisor) CreateNetwork(_ context.Context, cmd *agentv1.CreateNetworkCommand) error {
	xml, err := domainxml.BuildNetwork(cmd)
	if err != nil {
		return err
	}
	c, err := h.connection()
	if err != nil {
		return err
	}
	if existing, err := c.LookupNetwork(cmd.GetName()); err == nil {
		_ = existing.Free()
		return fmt.Errorf("%w: a network named %q exists", domainxml.ErrInvalidSpec, cmd.GetName())
	}
	n, err := c.DefineNetwork(xml)
	if err != nil {
		return err
	}
	defer func() { _ = n.Free() }()
	if cmd.GetAutostart() {
		if err := n.SetAutostart(true); err != nil {
			return err
		}
	}
	if cmd.GetStart() {
		return n.Start()
	}
	return nil
}

// NetworkAction starts, stops, deletes a virtual network or changes its autostart.
// Start, stop and autostart are idempotent. Deleting an active network is refused
// with ErrInvalidState.
func (h *Hypervisor) NetworkAction(_ context.Context, name string, action agentv1.NetworkActionCommand_Action) error {
	c, err := h.connection()
	if err != nil {
		return err
	}
	n, err := c.LookupNetwork(name)
	if err != nil {
		if IsNoNetwork(err) {
			return hypervisor.ErrNotFound
		}
		return err
	}
	defer func() { _ = n.Free() }()

	active, err := n.Active()
	if err != nil {
		return err
	}
	switch action {
	case agentv1.NetworkActionCommand_ACTION_START:
		if active {
			return nil
		}
		return n.Start()
	case agentv1.NetworkActionCommand_ACTION_STOP:
		if !active {
			return nil
		}
		return n.Stop()
	case agentv1.NetworkActionCommand_ACTION_DELETE:
		if active {
			return hypervisor.ErrInvalidState
		}
		return n.Delete()
	case agentv1.NetworkActionCommand_ACTION_AUTOSTART_ON:
		return n.SetAutostart(true)
	case agentv1.NetworkActionCommand_ACTION_AUTOSTART_OFF:
		return n.SetAutostart(false)
	}
	return hypervisor.ErrUnsupported
}
