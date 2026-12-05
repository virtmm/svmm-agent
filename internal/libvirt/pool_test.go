package libvirt_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	lv "libvirt.org/go/libvirt"

	"github.com/virtmm/svmm-agent/internal/domainxml"
	"github.com/virtmm/svmm-agent/internal/hypervisor"
	"github.com/virtmm/svmm-agent/internal/libvirt"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

type fakePool struct {
	xml                       string
	target                    string
	active, autostart         bool
	started, stopped, gone    int
	refreshed, volumesDeleted int
	startErr                  error
}

type poolHandle struct {
	conn *fakeConn
	name string
	p    *fakePool
}

func (h poolHandle) Active() (bool, error) { return h.p.active, nil }
func (h poolHandle) Start() error {
	if h.p.startErr != nil {
		return h.p.startErr
	}
	h.p.active = true
	h.p.started++
	return nil
}
func (h poolHandle) Stop() error { h.p.active = false; h.p.stopped++; return nil }
func (h poolHandle) Undefine() error {
	delete(h.conn.pools, h.name)
	h.p.gone++
	return nil
}
func (h poolHandle) SetAutostart(on bool) error  { h.p.autostart = on; return nil }
func (h poolHandle) Refresh() error              { h.p.refreshed++; return nil }
func (h poolHandle) DeleteVolumes() error        { h.p.volumesDeleted++; return nil }
func (h poolHandle) TargetPath() (string, error) { return h.p.target, nil }
func (h poolHandle) Free() error                 { return nil }

func (c *fakeConn) DefinePool(xml string) (libvirt.StoragePool, error) {
	if c.pools == nil {
		c.pools = map[string]*fakePool{}
	}
	start := strings.Index(xml, "<name>") + len("<name>")
	name := xml[start : start+strings.Index(xml[start:], "</name>")]
	tp := strings.Index(xml, "<path>") + len("<path>")
	p := &fakePool{xml: xml, target: xml[tp : tp+strings.Index(xml[tp:], "</path>")]}
	c.pools[name] = p
	return poolHandle{c, name, p}, nil
}

func (c *fakeConn) LookupPool(name string) (libvirt.StoragePool, error) {
	p, ok := c.pools[name]
	if !ok {
		return nil, lv.Error{Code: lv.ERR_NO_STORAGE_POOL}
	}
	return poolHandle{c, name, p}, nil
}

var dirPool = &agentv1.CreatePoolCommand{Name: "images", Type: agentv1.CreatePoolCommand_TYPE_DIR, TargetPath: "/srv/images"}

func TestCreatePool(t *testing.T) {
	hv, conn := hvNet()
	cmd := &agentv1.CreatePoolCommand{Name: "images", Type: dirPool.Type, TargetPath: "/srv/images", Autostart: true, Start: true}
	if err := hv.CreatePool(context.Background(), cmd); err != nil {
		t.Fatal(err)
	}
	p := conn.pools["images"]
	if p == nil || !p.active || !p.autostart || !strings.Contains(p.xml, `type="dir"`) {
		t.Fatalf("pool = %+v", p)
	}
	if err := hv.CreatePool(context.Background(), cmd); !errors.Is(err, domainxml.ErrInvalidSpec) {
		t.Fatalf("duplicate = %v", err)
	}
}

func TestCreatePoolNetfsAndRefusals(t *testing.T) {
	hv, conn := hvNet()
	nfs := &agentv1.CreatePoolCommand{
		Name: "share", Type: agentv1.CreatePoolCommand_TYPE_NETFS, TargetPath: "/mnt/share",
		SourceHost: "nas.lan", SourceDir: "/export/vm",
	}
	if err := hv.CreatePool(context.Background(), nfs); err != nil {
		t.Fatal(err)
	}
	if x := conn.pools["share"].xml; !strings.Contains(x, "nas.lan") || !strings.Contains(x, "/export/vm") || !strings.Contains(x, "nfs") {
		t.Fatalf("xml = %s", x)
	}
	bad := []*agentv1.CreatePoolCommand{
		{Name: "", Type: dirPool.Type, TargetPath: "/x"},
		{Name: "a", Type: dirPool.Type, TargetPath: "relative"},
		{Name: "a", Type: dirPool.Type, TargetPath: "/x", SourceHost: "h"},
		{Name: "a", Type: agentv1.CreatePoolCommand_TYPE_NETFS, TargetPath: "/x", SourceDir: "/e"},
		{Name: "a", Type: agentv1.CreatePoolCommand_TYPE_NETFS, TargetPath: "/x", SourceHost: "h", SourceDir: "e"},
		{Name: "a", TargetPath: "/x"},
	}
	for i, cmd := range bad {
		if err := hv.CreatePool(context.Background(), cmd); !errors.Is(err, domainxml.ErrInvalidSpec) {
			t.Errorf("case %d = %v", i, err)
		}
	}
}

func TestPoolActions(t *testing.T) {
	hv, conn := hvNet()
	ctx := context.Background()
	_ = hv.CreatePool(ctx, dirPool)
	p := conn.pools["images"]
	do := func(a agentv1.PoolActionCommand_Action, del bool) error { return hv.PoolAction(ctx, "images", a, del) }

	if err := do(agentv1.PoolActionCommand_ACTION_REFRESH, false); !errors.Is(err, hypervisor.ErrInvalidState) {
		t.Fatalf("refresh inactive = %v", err)
	}
	_ = do(agentv1.PoolActionCommand_ACTION_START, false)
	_ = do(agentv1.PoolActionCommand_ACTION_START, false)
	if !p.active || p.started != 1 {
		t.Fatalf("start not idempotent: %+v", p)
	}
	_ = do(agentv1.PoolActionCommand_ACTION_AUTOSTART_ON, false)
	if err := do(agentv1.PoolActionCommand_ACTION_REFRESH, false); err != nil || p.refreshed != 1 || !p.autostart {
		t.Fatalf("refresh/autostart: %v %+v", err, p)
	}
	_ = do(agentv1.PoolActionCommand_ACTION_AUTOSTART_OFF, false)
	_ = do(agentv1.PoolActionCommand_ACTION_STOP, false)
	_ = do(agentv1.PoolActionCommand_ACTION_STOP, false)
	if p.active || p.stopped != 1 || p.autostart {
		t.Fatalf("stop: %+v", p)
	}
	if err := do(agentv1.PoolActionCommand_ACTION_UNSPECIFIED, false); !errors.Is(err, hypervisor.ErrUnsupported) {
		t.Fatalf("unknown action = %v", err)
	}
	if err := hv.PoolAction(ctx, "nope", agentv1.PoolActionCommand_ACTION_START, false); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Fatalf("unknown pool = %v", err)
	}
}

func TestDeletePoolStopsDeletesVolumesAndRefusesAUsedPool(t *testing.T) {
	hv, conn := hvNet()
	ctx := context.Background()
	_ = hv.CreatePool(ctx, &agentv1.CreatePoolCommand{Name: "images", Type: dirPool.Type, TargetPath: "/srv/images", Start: true})
	conn.dom = fakeDomain{uuid: "vm-1", name: "web", configXML: domainWith(diskXML("disk", "/srv/images/web.qcow2", ""))}

	err := hv.PoolAction(ctx, "images", agentv1.PoolActionCommand_ACTION_DELETE, true)
	if !errors.Is(err, hypervisor.ErrInvalidState) || !strings.Contains(err.Error(), "web") || conn.pools["images"] == nil {
		t.Fatalf("used pool deleted: %v", err)
	}

	conn.dom = fakeDomain{uuid: "vm-1", name: "web", configXML: domainWith(diskXML("disk", "/srv/imagesX/web.qcow2", ""))}
	p := conn.pools["images"]
	if err := hv.PoolAction(ctx, "images", agentv1.PoolActionCommand_ACTION_DELETE, true); err != nil {
		t.Fatal(err)
	}
	if p.stopped != 1 || p.volumesDeleted != 1 || p.gone != 1 || conn.pools["images"] != nil {
		t.Fatalf("pool = %+v", p)
	}
}

func TestDeletePoolWithoutVolumesKeepsThem(t *testing.T) {
	hv, conn := hvNet()
	ctx := context.Background()
	_ = hv.CreatePool(ctx, dirPool)
	p := conn.pools["images"]
	if err := hv.PoolAction(ctx, "images", agentv1.PoolActionCommand_ACTION_DELETE, true); err != nil {
		t.Fatal(err)
	}
	// An inactive pool has nothing to enumerate; it is just undefined.
	if p.volumesDeleted != 0 || p.gone != 1 {
		t.Fatalf("pool = %+v", p)
	}
}
