// Package hypervisor is the agent's view of the machine it runs on. The command
// handler and the reporting code depend only on this interface, so libvirt can be
// mocked in tests and replaced by an in-memory fake for development.
package hypervisor

import (
	"context"
	"errors"

	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

var (
	// ErrNotFound means the VM does not exist.
	ErrNotFound = errors.New("vm not found")
	// ErrUnsupported means this agent has no hypervisor access for the operation.
	ErrUnsupported = errors.New("operation not supported")
	// ErrInvalidState means the VM's current state does not allow the operation,
	// for example rebooting a VM that is shut off.
	ErrInvalidState = errors.New("operation not allowed in the vm's current state")
)

// Hypervisor reads and controls the VMs of one libvirt connection.
//
// StartVM, StopVM, PauseVM and ResumeVM must be idempotent: starting a running
// VM, stopping a stopped one, pausing a paused one or resuming a running one
// returns nil, because a command may be re-sent after a failover.
type Hypervisor interface {
	// Registration describes the connection and the physical machine. The agent
	// fills in its own version.
	Registration(ctx context.Context) (*agentv1.Registration, error)
	// ListVMs returns every VM of the connection, with its raw XML.
	ListVMs(ctx context.Context) ([]*agentv1.Vm, error)
	// GetVM returns one VM, or ErrNotFound.
	GetVM(ctx context.Context, uuid string) (*agentv1.Vm, error)
	StartVM(ctx context.Context, uuid string) error
	// StopVM shuts the VM down, or destroys it when force is set.
	StopVM(ctx context.Context, uuid string, force bool) error
	// RebootVM asks a running VM to reboot. ErrInvalidState when it is not running.
	RebootVM(ctx context.Context, uuid string) error
	// PauseVM suspends a running VM in memory. ErrInvalidState when it is not
	// running or paused.
	PauseVM(ctx context.Context, uuid string) error
	// ResumeVM resumes a paused VM. ErrInvalidState when it is shut off.
	ResumeVM(ctx context.Context, uuid string) error
}

// Unsupported is the hypervisor of an agent with no libvirt access yet: every
// operation fails with ErrUnsupported.
type Unsupported struct{}

var _ Hypervisor = Unsupported{}

func (Unsupported) Registration(context.Context) (*agentv1.Registration, error) {
	return nil, ErrUnsupported
}
func (Unsupported) ListVMs(context.Context) ([]*agentv1.Vm, error)     { return nil, ErrUnsupported }
func (Unsupported) GetVM(context.Context, string) (*agentv1.Vm, error) { return nil, ErrUnsupported }
func (Unsupported) StartVM(context.Context, string) error              { return ErrUnsupported }
func (Unsupported) StopVM(context.Context, string, bool) error         { return ErrUnsupported }
func (Unsupported) RebootVM(context.Context, string) error             { return ErrUnsupported }
func (Unsupported) PauseVM(context.Context, string) error              { return ErrUnsupported }
func (Unsupported) ResumeVM(context.Context, string) error             { return ErrUnsupported }
