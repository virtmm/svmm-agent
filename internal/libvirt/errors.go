package libvirt

import (
	"context"
	"errors"
	"strings"

	lv "libvirt.org/go/libvirt"

	"github.com/virtmm/svmm-agent/internal/domainxml"
	"github.com/virtmm/svmm-agent/internal/hypervisor"
)

// ClassifyError marks a libvirt error with the sentinel of the hypervisor package that fits,
// so the server gets an error code it can act on instead of a general hypervisor error. The
// text is not changed. Errors that are not libvirt's, or that it does not know, come back as
// they were (a text such as "No space left on device" is still recognised: it comes from
// the host's file system, through libvirt or QEMU).
func (h *Hypervisor) ClassifyError(err error) error { return classify(err) }

func classify(err error) error {
	if err == nil {
		return nil
	}
	var lerr lv.Error
	if errors.As(err, &lerr) {
		if kind := byCode(lerr.Code); kind != nil {
			return hypervisor.Mark(kind, err)
		}
	}
	// libvirt reports many causes as a general failure: the text is all there is.
	if kind := byText(err.Error()); kind != nil {
		return hypervisor.Mark(kind, err)
	}
	return err
}

func byCode(code lv.ErrorNumber) error {
	switch code {
	case lv.ERR_NO_DOMAIN, lv.ERR_NO_NETWORK, lv.ERR_NO_STORAGE_POOL, lv.ERR_NO_STORAGE_VOL,
		lv.ERR_NO_NODE_DEVICE, lv.ERR_NO_INTERFACE:
		return hypervisor.ErrNotFound
	case lv.ERR_NO_DOMAIN_SNAPSHOT:
		return hypervisor.ErrNotFound
	case lv.ERR_OPERATION_INVALID, lv.ERR_SNAPSHOT_REVERT_RISKY, lv.ERR_AGENT_UNRESPONSIVE, lv.ERR_AGENT_UNSYNCED:
		return hypervisor.ErrInvalidState
	case lv.ERR_DOM_EXIST:
		return hypervisor.ErrAlreadyExists
	case lv.ERR_RESOURCE_BUSY:
		return hypervisor.ErrBusy
	case lv.ERR_AUTH_FAILED, lv.ERR_AUTH_UNAVAILABLE, lv.ERR_ACCESS_DENIED, lv.ERR_OPERATION_DENIED:
		return hypervisor.ErrPermissionDenied
	case lv.ERR_OPERATION_UNSUPPORTED, lv.ERR_NO_SUPPORT, lv.ERR_CONFIG_UNSUPPORTED:
		return hypervisor.ErrUnsupported
	case lv.ERR_OPERATION_TIMEOUT:
		return context.DeadlineExceeded
	case lv.ERR_OPERATION_ABORTED:
		return context.Canceled
	case lv.ERR_INVALID_ARG:
		return domainxml.ErrInvalidSpec
	}
	return nil
}

func byText(msg string) error {
	m := strings.ToLower(msg)
	switch {
	case strings.Contains(m, "no space left"), strings.Contains(m, "not enough free space"),
		strings.Contains(m, "cannot allocate memory"):
		return hypervisor.ErrNoSpace
	case strings.Contains(m, "already exists"), strings.Contains(m, "exists already"),
		strings.Contains(m, "is already defined"):
		return hypervisor.ErrAlreadyExists
	case strings.Contains(m, "guest agent"):
		// A quiesced snapshot with no agent in the guest, or one that does not answer.
		return hypervisor.ErrInvalidState
	case strings.Contains(m, "permission denied"), strings.Contains(m, "operation not permitted"):
		return hypervisor.ErrPermissionDenied
	case strings.Contains(m, "is in use"), strings.Contains(m, "still in use"),
		strings.Contains(m, "device or resource busy"):
		return hypervisor.ErrInUse
	}
	return nil
}
