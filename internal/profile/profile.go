// Package profile captures what a real host reports about itself (its registration and its
// resources) so that a fake agent can pretend to be another host of the same kind.
//
// A profile is a JSON file made by `svmm-agent -dump-profile`: the registration (hardware, CPU,
// capabilities, NICs) and the host resources (networks, pools, devices, interfaces, topology),
// each in the protobuf JSON form. It holds no secrets, but it does name the host's hardware,
// MAC addresses and storage paths: look at it before sharing it.
package profile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"

	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
	"google.golang.org/protobuf/encoding/protojson"
)

// Reporter is what a profile is captured from: a hypervisor.
type Reporter interface {
	Registration(ctx context.Context) (*agentv1.Registration, error)
	Resources(ctx context.Context) (*agentv1.HostResources, error)
}

// Profile is the self-description of a host.
type Profile struct {
	Registration *agentv1.Registration
	Resources    *agentv1.HostResources
}

// file is the JSON form: each message in protobuf JSON, so unknown fields of a newer proto are
// kept out and the names are the proto's.
type file struct {
	Registration json.RawMessage `json:"registration"`
	Resources    json.RawMessage `json:"resources"`
}

// Capture asks r what the host is.
func Capture(ctx context.Context, r Reporter) (*Profile, error) {
	reg, err := r.Registration(ctx)
	if err != nil {
		return nil, fmt.Errorf("registration: %w", err)
	}
	res, err := r.Resources(ctx)
	if err != nil {
		return nil, fmt.Errorf("resources: %w", err)
	}
	return &Profile{Registration: reg, Resources: res}, nil
}

// Marshal renders the profile as indented JSON.
func (p *Profile) Marshal() ([]byte, error) {
	opts := protojson.MarshalOptions{Multiline: false, UseProtoNames: true}
	reg, err := opts.Marshal(p.Registration)
	if err != nil {
		return nil, err
	}
	res, err := opts.Marshal(p.Resources)
	if err != nil {
		return nil, err
	}
	return json.MarshalIndent(file{Registration: reg, Resources: res}, "", "  ")
}

// Parse reads the JSON form.
func Parse(data []byte) (*Profile, error) {
	var f file
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("profile: %w", err)
	}
	if len(f.Registration) == 0 {
		return nil, errors.New("profile: no registration")
	}
	opts := protojson.UnmarshalOptions{DiscardUnknown: true}
	p := &Profile{Registration: &agentv1.Registration{}, Resources: &agentv1.HostResources{}}
	if err := opts.Unmarshal(f.Registration, p.Registration); err != nil {
		return nil, fmt.Errorf("profile registration: %w", err)
	}
	if len(f.Resources) > 0 {
		if err := opts.Unmarshal(f.Resources, p.Resources); err != nil {
			return nil, fmt.Errorf("profile resources: %w", err)
		}
	}
	if p.Registration.GetHost() == nil {
		return nil, errors.New("profile: the registration has no host (libvirt was down when it was captured?)")
	}
	return p, nil
}

// Load reads a profile file.
func Load(path string) (*Profile, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(data)
}

// Save writes a profile file; "-" is standard output through w.
func (p *Profile) Save(path string, stdout func([]byte) error) error {
	data, err := p.Marshal()
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if path == "-" {
		return stdout(data)
	}
	return os.WriteFile(path, data, 0o644)
}
