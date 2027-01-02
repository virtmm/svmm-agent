package libvirt

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	lv "libvirt.org/go/libvirt"

	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

// twoPools has the pools "nfs" (at /nfs, hung) and "local" (at /local, fine). Libvirt must never be
// asked to open anything of the first.
type twoPools struct {
	Conn
	t *testing.T
}

type poolOf struct {
	StoragePool
	t    *testing.T
	name string
}

func (p poolOf) TargetPath() (string, error) { return "/" + p.name, nil }
func (p poolOf) Free() error                 { return nil }
func (p poolOf) Active() (bool, error)       { return true, nil }
func (p poolOf) touch(what string) error {
	if p.name == "nfs" {
		p.t.Errorf("libvirt was asked to %s the pool nfs", what)
		return errors.New("hung")
	}
	return nil
}
func (p poolOf) Refresh() error       { return p.touch("refresh") }
func (p poolOf) Stop() error          { return p.touch("stop") }
func (p poolOf) DeleteVolumes() error { return p.touch("empty") }
func (p poolOf) Undefine() error      { return p.touch("undefine") }

func (twoPools) IsAlive() (bool, error)           { return true, nil }
func (twoPools) GetCapabilities() (string, error) { return "<capabilities/>", nil }
func (twoPools) ListDomains() ([]Domain, error)   { return nil, nil }
func (c twoPools) LookupPool(name string) (StoragePool, error) {
	if name != "nfs" && name != "local" {
		return nil, lv.Error{Code: lv.ERR_NO_STORAGE_POOL}
	}
	return poolOf{t: c.t, name: name}, nil
}
func (twoPools) ListStoragePools() ([]PoolInfo, error) {
	xml := func(n string) string {
		return "<pool type='dir'><name>" + n + "</name><target><path>/" + n + "</path></target></pool>"
	}
	return []PoolInfo{{Name: "nfs", Active: true, XML: xml("nfs")}, {Name: "local", Active: true, XML: xml("local")}}, nil
}
func (c twoPools) ListVolumes(pool string, _ int) ([]VolumeInfo, bool, error) {
	if pool == "nfs" {
		c.t.Error("libvirt was asked for the volumes of nfs")
		return nil, false, errors.New("hung")
	}
	return []VolumeInfo{{Name: "a.qcow2", Path: "/local/a.qcow2", Format: "qcow2"}}, false, nil
}
func (c twoPools) DeleteVolume(pool, _ string) error {
	c.t.Errorf("libvirt was asked to delete a volume of %s", pool)
	return errors.New("hung")
}
func (c twoPools) CreateVolume(pool, _, _ string, _ uint64) (string, error) {
	c.t.Errorf("libvirt was asked for a new volume in %s", pool)
	return "", errors.New("hung")
}

func hungNFS(t *testing.T) (*Hypervisor, twoPools) {
	t.Helper()
	back := make(chan struct{})
	t.Cleanup(func() { close(back) })
	h := New("test:///", nil)
	h.findTool = func(string) (string, error) { return "/bin/false", nil }
	h.statfs = func(p string) error {
		if strings.HasPrefix(p, "/nfs") {
			<-back
		}
		return nil
	}
	c := twoPools{t: t}
	h.conn = c
	return h, c
}

func TestVolumeCommandsDoNotWaitForAHungPool(t *testing.T) {
	h, _ := hungNFS(t)
	change := func(cmd *agentv1.ChangeVolumeCommand) func(context.Context) error {
		cmd.Pool, cmd.Name = "nfs", "a.qcow2"
		return func(ctx context.Context) error { _, err := h.ChangeVolume(ctx, cmd); return err }
	}
	action := func(a agentv1.PoolActionCommand_Action, vols bool) func(context.Context) error {
		return func(ctx context.Context) error { return h.PoolAction(ctx, "nfs", a, vols) }
	}
	for name, run := range map[string]func(context.Context) error{
		"list":         func(ctx context.Context) error { _, err := h.Volumes(ctx, "nfs"); return err },
		"delete":       func(ctx context.Context) error { return h.DeleteVolume(ctx, "nfs", "a.qcow2") },
		"create":       change(&agentv1.ChangeVolumeCommand{Op: agentv1.ChangeVolumeCommand_OP_CREATE, CapacityBytes: 1 << 20}),
		"resize":       change(&agentv1.ChangeVolumeCommand{Op: agentv1.ChangeVolumeCommand_OP_RESIZE, CapacityBytes: 1 << 20}),
		"refresh":      action(agentv1.PoolActionCommand_ACTION_REFRESH, false),
		"stop":         action(agentv1.PoolActionCommand_ACTION_STOP, false),
		"delete pool":  action(agentv1.PoolActionCommand_ACTION_DELETE, false),
		"empty + pool": action(agentv1.PoolActionCommand_ACTION_DELETE, true),
	} {
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		start := time.Now()
		err := run(ctx)
		cancel()
		if !errors.Is(err, errNoAnswer) || !strings.Contains(err.Error(), "/nfs") {
			t.Errorf("%s: %v", name, err)
		}
		if took := time.Since(start); took > 5*time.Second {
			t.Errorf("%s took %s", name, took)
		}
	}
}

// Work in another pool goes on.
func TestAHungPoolDoesNotStopTheOthers(t *testing.T) {
	h, _ := hungNFS(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	vols, err := h.Volumes(ctx, "local")
	if err != nil || len(vols.GetVolumes()) != 1 {
		t.Errorf("volumes of local: %v, %v", vols, err)
	}
	if err := h.PoolAction(ctx, "local", agentv1.PoolActionCommand_ACTION_REFRESH, false); err != nil {
		t.Errorf("refresh of local: %v", err)
	}
}
