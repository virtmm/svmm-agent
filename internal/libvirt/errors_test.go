package libvirt_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	lv "libvirt.org/go/libvirt"

	"github.com/virtmm/svmm-agent/internal/domainxml"
	"github.com/virtmm/svmm-agent/internal/hypervisor"
	"github.com/virtmm/svmm-agent/internal/libvirt"
)

func TestClassifyErrorMarksWhatTheServerCanActOn(t *testing.T) {
	hv := libvirt.New("qemu:///system", nil)
	var c hypervisor.Classifier = hv // the handler finds it through this interface

	cases := []struct {
		name string
		err  error
		want error
	}{
		{"no such domain", lv.Error{Code: lv.ERR_NO_DOMAIN, Message: "Domain not found"}, hypervisor.ErrNotFound},
		{"no such pool", lv.Error{Code: lv.ERR_NO_STORAGE_POOL, Message: "pool"}, hypervisor.ErrNotFound},
		{"wrong state", lv.Error{Code: lv.ERR_OPERATION_INVALID, Message: "domain is not running"}, hypervisor.ErrInvalidState},
		{"domain exists", lv.Error{Code: lv.ERR_DOM_EXIST, Message: "domain 'x' already exists"}, hypervisor.ErrAlreadyExists},
		{"busy", lv.Error{Code: lv.ERR_RESOURCE_BUSY, Message: "busy"}, hypervisor.ErrBusy},
		{"access denied", lv.Error{Code: lv.ERR_ACCESS_DENIED, Message: "access denied"}, hypervisor.ErrPermissionDenied},
		{"auth failed", lv.Error{Code: lv.ERR_AUTH_FAILED, Message: "auth"}, hypervisor.ErrPermissionDenied},
		{"unsupported", lv.Error{Code: lv.ERR_NO_SUPPORT, Message: "no"}, hypervisor.ErrUnsupported},
		{"timeout", lv.Error{Code: lv.ERR_OPERATION_TIMEOUT, Message: "slow"}, context.DeadlineExceeded},
		{"aborted", lv.Error{Code: lv.ERR_OPERATION_ABORTED, Message: "stopped"}, context.Canceled},
		{"invalid argument", lv.Error{Code: lv.ERR_INVALID_ARG, Message: "bad"}, domainxml.ErrInvalidSpec},
		// A general failure is read from its text.
		{"network exists", lv.Error{Code: lv.ERR_OPERATION_FAILED, Message: "network 'x' already exists with uuid 1"}, hypervisor.ErrAlreadyExists},
		{"disk full", lv.Error{Code: lv.ERR_OPERATION_FAILED, Message: "cannot create image: No space left on device"}, hypervisor.ErrNoSpace},
		{"in use", lv.Error{Code: lv.ERR_OPERATION_FAILED, Message: "storage volume is in use"}, hypervisor.ErrInUse},
		{"file permission", fmt.Errorf("opening disk: Permission denied"), hypervisor.ErrPermissionDenied},
		// Wrapped errors are still found.
		{"wrapped", fmt.Errorf("create disk: %w", lv.Error{Code: lv.ERR_NO_STORAGE_VOL, Message: "vol"}), hypervisor.ErrNotFound},
	}
	for _, tc := range cases {
		got := c.ClassifyError(tc.err)
		if !errors.Is(got, tc.want) {
			t.Errorf("%s: %v is not %v", tc.name, got, tc.want)
		}
		if got.Error() != tc.err.Error() {
			t.Errorf("%s: the text changed to %q", tc.name, got.Error())
		}
	}
}

func TestClassifyErrorLeavesTheRestAlone(t *testing.T) {
	hv := libvirt.New("qemu:///system", nil)
	other := lv.Error{Code: lv.ERR_INTERNAL_ERROR, Message: "boom"}
	if got := hv.ClassifyError(other); got != error(other) {
		t.Fatalf("changed: %v", got)
	}
	if hv.ClassifyError(nil) != nil {
		t.Fatal("nil became an error")
	}
	plain := errors.New("something odd")
	if hv.ClassifyError(plain) != plain {
		t.Fatal("an unknown error was changed")
	}
}
