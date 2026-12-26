package libvirt_test

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	lv "libvirt.org/go/libvirt"

	"github.com/virtmm/svmm-agent/internal/domainxml"
	"github.com/virtmm/svmm-agent/internal/libvirt"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

// onlyOK knows one pool volume, /pool/ok.img; any other path is in no pool.
type onlyOK struct{ *fakeConn }

var okPools = []libvirt.PoolInfo{dirPoolInfo("default", "/pool")}

func (onlyOK) VolumeAt(path string) (libvirt.VolumeRef, error) {
	if path == "/pool/ok.img" {
		return libvirt.VolumeRef{Pool: "default", Path: path}, nil
	}
	return libvirt.VolumeRef{}, lv.Error{Code: lv.ERR_NO_STORAGE_VOL, Message: "no storage vol " + path}
}

// TestDefineVMReadsDisksLikeLibvirt refuses XML where encoding/xml (last element or attribute
// wins, namespaces ignored) would check another path than the one libvirt (first wins) uses.
func TestDefineVMReadsDisksLikeLibvirt(t *testing.T) {
	c := &fakeConn{dom: fakeDomain{uuid: "vm-1", name: "x"}, poolInfos: okPools}
	hv, _ := newHVWith(onlyOK{c})
	dom := func(ns, disk string) string {
		return `<domain type="kvm"` + ns + `><name>x</name><memory>1048576</memory><devices>` + disk + `</devices></domain>`
	}
	const ns = ` xmlns:x="urn:x"`
	ok := dom("", `<disk type="file" device="disk"><source file="/pool/ok.img"/><target dev="vda"/></disk>`)
	if _, err := hv.DefineVM(context.Background(), ok, false); err != nil {
		t.Fatalf("a pool volume: %v", err)
	}
	bad := map[string]string{
		"two sources":        dom("", `<disk type="file"><source file="/etc/shadow"/><source file="/pool/ok.img"/><target dev="vda"/></disk>`),
		"namespaced file":    dom(ns, `<disk type="file"><source file="/etc/shadow" x:file="/pool/ok.img"/><target dev="vda"/></disk>`),
		"namespaced type":    dom(ns, `<disk type="file" x:type="volume"><source file="/etc/shadow"/><target dev="vda"/></disk>`),
		"two backing stores": dom("", `<disk type="file"><source file="/pool/ok.img"/><backingStore type="file"><source file="/etc/shadow"/></backingStore><backingStore/><target dev="vda"/></disk>`),
		"namespaced source":  dom(ns, `<disk type="file"><source file="/etc/shadow"/><x:source file="/pool/ok.img"/><target dev="vda"/></disk>`),
	}
	for name, x := range bad {
		if _, err := hv.DefineVM(context.Background(), x, false); !errors.Is(err, domainxml.ErrInvalidSpec) {
			t.Errorf("%s: want ErrInvalidSpec, got %v", name, err)
		}
	}
	if len(c.defined) != 1 {
		t.Fatalf("a refused define reached libvirt: %d", len(c.defined))
	}
}

// TestDefineVMChecksDataStores: libvirt (10.10 and later) opens <source><dataStore> as the
// qcow2 external data file, so it is held to the same rules as a source.
func TestDefineVMChecksDataStores(t *testing.T) {
	c := &fakeConn{dom: fakeDomain{uuid: "vm-1", name: "x"}, poolInfos: okPools}
	hv, _ := newHVWith(onlyOK{c})
	hv.SetToolRunner(func(string, ...string) ([]byte, error) { return []byte(`{"format":"qcow2"}`), nil })
	dom := func(ns, src string) string {
		return `<domain type="kvm"` + ns + `><name>x</name><memory>1048576</memory><devices>` +
			`<disk type="file" device="disk"><driver name="qemu" type="qcow2"/>` + src + `<target dev="vda"/></disk></devices></domain>`
	}
	ok := dom("", `<source file="/pool/ok.img"><dataStore type="file"><format type="raw"/><source file="/pool/ok.img"/></dataStore></source>`)
	if _, err := hv.DefineVM(context.Background(), ok, false); err != nil {
		t.Fatalf("a data store in a pool: %v", err)
	}
	_, err := hv.DefineVM(context.Background(), dom("", `<source file="/pool/ok.img"><dataStore type="block"><format type="raw"/><source dev="/dev/sda"/></dataStore></source>`), false)
	if !errors.Is(err, domainxml.ErrInvalidSpec) || !strings.Contains(err.Error(), "/dev/sda") || !strings.Contains(err.Error(), "pool") {
		t.Fatalf("a data store on /dev/sda: %v", err)
	}
	const ns = ` xmlns:x="urn:x"`
	bad := map[string]string{
		"dir data store": dom("", `<source file="/pool/ok.img"><dataStore type="dir"><source dir="/"/></dataStore></source>`),
		"two data stores": dom("", `<source file="/pool/ok.img"><dataStore type="file"><source file="/etc/shadow"/></dataStore>`+
			`<dataStore type="file"><source file="/pool/ok.img"/></dataStore></source>`),
		"two sources in a data store": dom("", `<source file="/pool/ok.img"><dataStore type="file"><source file="/etc/shadow"/><source file="/pool/ok.img"/></dataStore></source>`),
		"namespaced data store":       dom(ns, `<source file="/pool/ok.img"><dataStore type="file"><source file="/etc/shadow"/></dataStore><x:dataStore type="file"><source file="/pool/ok.img"/></x:dataStore></source>`),
		"in a backing store":          dom("", `<source file="/pool/ok.img"/><backingStore type="file"><source file="/pool/ok.img"><dataStore type="file"><source file="/etc/shadow"/></dataStore></source></backingStore>`),
	}
	for name, x := range bad {
		if _, err := hv.DefineVM(context.Background(), x, false); !errors.Is(err, domainxml.ErrInvalidSpec) {
			t.Errorf("%s: want ErrInvalidSpec, got %v", name, err)
		}
	}
	if len(c.defined) != 1 {
		t.Fatalf("a refused define reached libvirt: %d", len(c.defined))
	}
}

// TestPoolVolumeDataFileMustBeAPoolVolume: libvirt's volume XML does not show a qcow2
// external data file, so qemu-img is asked about every image of the chain.
func TestPoolVolumeDataFileMustBeAPoolVolume(t *testing.T) {
	c := &fakeConn{dom: fakeDomain{uuid: "vm-1", name: "x"}, poolInfos: okPools}
	hv, _ := newHVWith(onlyOK{c})
	var asked []string
	dataFile := map[string]string{}
	hv.SetToolRunner(func(_ string, args ...string) ([]byte, error) {
		p := args[len(args)-1]
		asked = append(asked, p)
		if f, ok := dataFile[p]; ok {
			return []byte(`{"format":"qcow2","format-specific":{"type":"qcow2","data":{"data-file":"` + f + `"}}}`), nil
		}
		return []byte(`{"format":"qcow2"}`), nil
	})
	define := func() error {
		_, err := hv.DefineVM(context.Background(), `<domain type="kvm"><name>x</name><memory>1048576</memory><devices>`+
			`<disk type="file" device="disk"><source file="/pool/ok.img"/><target dev="vda"/></disk></devices></domain>`, false)
		return err
	}
	if err := define(); err != nil || len(asked) != 1 || asked[0] != "/pool/ok.img" {
		t.Fatalf("no data file: %v asked=%v", err, asked)
	}
	dataFile["/pool/ok.img"] = "/pool/ok.img"
	if err := define(); err != nil {
		t.Fatalf("a data file in a pool: %v", err)
	}
	dataFile["/pool/ok.img"] = "ok.img"
	if err := define(); !errors.Is(err, domainxml.ErrInvalidSpec) || !strings.Contains(err.Error(), "absolute path") {
		t.Fatalf("a relative data file: %v", err)
	}
	dataFile["/pool/ok.img"] = "/dev/sda"
	err := define()
	if !errors.Is(err, domainxml.ErrInvalidSpec) || !strings.Contains(err.Error(), "/dev/sda") || !strings.Contains(err.Error(), "pool") {
		t.Fatalf("a data file on /dev/sda: %v", err)
	}
	err = hv.ChangeMedia(context.Background(), "vm-1", "sda", "/pool/ok.img")
	if !errors.Is(err, domainxml.ErrInvalidSpec) {
		t.Fatalf("change media with a data file outside: %v", err)
	}
	// qemu-img cannot read it: refused, not passed.
	hv.SetToolRunner(func(string, ...string) ([]byte, error) { return nil, errors.New("exit 1") })
	if err := define(); err == nil {
		t.Fatal("an image qemu-img cannot read was accepted")
	}
	if len(c.defined) != 2 {
		t.Fatalf("a refused define reached libvirt: %d", len(c.defined))
	}
}

// TestBackingChainIsReadFromTheHeader: libvirt does not probe block volumes (LVM, disk,
// iSCSI pools), so VolumeAt reports no backing file for a qcow2 header written into an LV.
// QEMU still follows the header: the chain is read from it with qemu-img.
func TestBackingChainIsReadFromTheHeader(t *testing.T) {
	c := &fakeConn{dom: fakeDomain{uuid: "vm-1", name: "x"}, poolInfos: okPools}
	hv, _ := newHVWith(onlyOK{c})
	backing := "/dev/sda"
	hv.SetToolRunner(func(_ string, args ...string) ([]byte, error) {
		if args[len(args)-1] == "/pool/ok.img" && backing != "" {
			return []byte(`{"format":"qcow2","backing-filename":"` + backing + `","full-backing-filename":"` + backing + `","backing-filename-format":"raw"}`), nil
		}
		return []byte(`{"format":"qcow2"}`), nil
	})
	define := func() error {
		_, err := hv.DefineVM(context.Background(), `<domain type="kvm"><name>x</name><memory>1048576</memory><devices>`+
			`<disk type="block" device="disk"><driver name="qemu" type="qcow2"/><source dev="/pool/ok.img"/><target dev="vda"/></disk></devices></domain>`, false)
		return err
	}
	err := define()
	if !errors.Is(err, domainxml.ErrInvalidSpec) || !strings.Contains(err.Error(), "/dev/sda") || !strings.Contains(err.Error(), "backing file") {
		t.Fatalf("a header backing file on /dev/sda: %v", err)
	}
	backing = "/pool/ok.img"
	if err := define(); !errors.Is(err, domainxml.ErrInvalidSpec) || !strings.Contains(err.Error(), "loops") {
		t.Fatalf("a header backing loop: %v", err)
	}
	backing = ""
	if err := define(); err != nil {
		t.Fatalf("no backing file: %v", err)
	}
	if len(c.defined) != 1 {
		t.Fatalf("a refused define reached libvirt: %d", len(c.defined))
	}
}

// A <disk type="volume"> names a pool volume, but its header can still point anywhere: a guest
// can write a qcow2 header into a raw LV. Its image is checked like a path.
func TestVolumeDiskHeaderIsChecked(t *testing.T) {
	c := &fakeConn{dom: fakeDomain{uuid: "vm-1", name: "x"}, poolInfos: okPools,
		poolVols: map[string][]libvirt.VolumeInfo{"vg": {{Name: "lv", Path: "/pool/ok.img"}}}}
	hv, _ := newHVWith(onlyOK{c})
	backing := "/dev/sda"
	hv.SetToolRunner(func(_ string, args ...string) ([]byte, error) {
		if args[len(args)-1] == "/pool/ok.img" && backing != "" {
			return []byte(`{"format":"qcow2","full-backing-filename":"` + backing + `"}`), nil
		}
		return []byte(`{"format":"qcow2"}`), nil
	})
	define := func(pool, vol string) error {
		_, err := hv.DefineVM(context.Background(), `<domain type="kvm"><name>x</name><memory>1048576</memory><devices>`+
			`<disk type="volume" device="disk"><driver name="qemu" type="qcow2"/><source pool="`+pool+`" volume="`+vol+`"/><target dev="vda"/></disk></devices></domain>`, false)
		return err
	}
	if err := define("vg", "lv"); !errors.Is(err, domainxml.ErrInvalidSpec) || !strings.Contains(err.Error(), "/dev/sda") {
		t.Fatalf("a volume disk whose header names /dev/sda: %v", err)
	}
	if err := define("vg", "nope"); !errors.Is(err, domainxml.ErrInvalidSpec) {
		t.Fatalf("an unknown volume: %v", err)
	}
	backing = ""
	if err := define("vg", "lv"); err != nil || len(c.defined) != 1 {
		t.Fatalf("a clean volume disk: %v defined=%d", err, len(c.defined))
	}
}

// defineChain defines a VM on the pool volume /pool/a, where qemu-img answers info[path] for an
// image (a plain qcow2 when absent). The volumes in vols are the only ones the pool has.
func defineChain(info map[string]string, vols ...libvirt.VolumeRef) error {
	return defineDisk(`<source file="/pool/a"/>`, info, vols...)
}

// defineDisk is defineChain with the inside of the <disk> given.
func defineDisk(inside string, info map[string]string, vols ...libvirt.VolumeRef) error {
	m := map[string]libvirt.VolumeRef{}
	for _, v := range vols {
		v.Pool = "default"
		m[v.Path] = v
	}
	hv, _ := newHVWith(poolConn{&fakeConn{dom: fakeDomain{uuid: "vm-1", name: "x"}, poolInfos: okPools}, m})
	hv.SetToolRunner(func(_ string, args ...string) ([]byte, error) {
		if out, ok := info[args[len(args)-1]]; ok {
			return []byte(out), nil
		}
		return []byte(`{"format":"qcow2"}`), nil
	})
	_, err := hv.DefineVM(context.Background(), poXML(`<disk type="file" device="disk">`+inside+`<target dev="vda"/></disk>`), false)
	return err
}

// A file that is both the data file and the backing file of an image is opened as an image too, so
// its own header is read.
func TestADataFileThatIsAlsoABackingFileIsRead(t *testing.T) {
	err := defineChain(map[string]string{
		"/pool/a": `{"format":"qcow2","full-backing-filename":"/pool/b","format-specific":{"data":{"data-file":"/pool/b"}}}`,
		"/pool/b": `{"format":"qcow2","full-backing-filename":"/etc/shadow"}`,
	}, libvirt.VolumeRef{Path: "/pool/a"}, libvirt.VolumeRef{Path: "/pool/b"})
	poRefused(t, "the backing file of b", err, "/etc/shadow")
}

// The header of a and libvirt's older record of it name two images, and one leads to the other:
// the chains meet, they do not loop.
func TestBackingChainsThatMeetAreNotALoop(t *testing.T) {
	vols := []libvirt.VolumeRef{{Path: "/pool/a", Backing: "/pool/b"}, {Path: "/pool/b"}, {Path: "/pool/c"}}
	info := map[string]string{
		"/pool/a": `{"format":"qcow2","full-backing-filename":"/pool/c"}`,
		"/pool/b": `{"format":"qcow2","full-backing-filename":"/pool/c"}`,
	}
	if err := defineChain(info, vols...); err != nil {
		t.Fatalf("chains that meet: %v", err)
	}
	info["/pool/c"] = `{"format":"qcow2","full-backing-filename":"/pool/b"}`
	if err := defineChain(info, vols...); !errors.Is(err, domainxml.ErrInvalidSpec) || !strings.Contains(err.Error(), "loops") {
		t.Fatalf("b and c back each other: %v", err)
	}
}

// A VMDK can be a list of extents, other files that QEMU opens with it.
func TestAVMDKWithExtentsInOtherFilesIsRefused(t *testing.T) {
	vmdk := func(extent string) map[string]string {
		return map[string]string{"/pool/a": `{"format":"vmdk","format-specific":{"type":"vmdk","data":{"extents":[{"filename":"/pool/a"},{"filename":"` + extent + `"}]}}}`}
	}
	if err := defineChain(vmdk("/pool/a"), libvirt.VolumeRef{Path: "/pool/a"}); err != nil {
		t.Fatalf("a VMDK in one file: %v", err)
	}
	if err := defineChain(vmdk("/dev/sda"), libvirt.VolumeRef{Path: "/pool/a"}); !errors.Is(err, domainxml.ErrInvalidSpec) || !strings.Contains(err.Error(), "/dev/sda") {
		t.Fatalf("a VMDK with an extent on /dev/sda: %v", err)
	}
}

// libvirt reads a tab or a newline written in an attribute as a space and encoding/xml keeps it, so
// the path checked would not be the path opened: refused even when the pool holds the path checked.
func TestControlCharactersInADiskAreRefused(t *testing.T) {
	for _, ch := range []string{"\t", "\n", "\r", "\r\n"} {
		read := "/pool" + strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(ch) + "/a" // as encoding/xml gives it
		hv, c := poHV(lv.DOMAIN_SHUTOFF, libvirt.VolumeRef{Pool: "default", Path: read})
		c.poolInfos = []libvirt.PoolInfo{dirPoolInfo("default", filepath.Dir(read))}
		_, err := hv.DefineVM(context.Background(), poXML(`<disk type="file" device="disk"><source file="/pool`+ch+`/a"/><target dev="vda"/></disk>`), false)
		if !errors.Is(err, domainxml.ErrInvalidSpec) || len(c.defined) != 0 {
			t.Errorf("%q in a path: %v", ch, err)
		}
	}
}

// QEMU opens a disk as the format declared for it, whatever qemu-img finds in the file.
func TestADiskMustHoldItsDeclaredFormat(t *testing.T) {
	a := libvirt.VolumeRef{Path: "/pool/a"}
	const src = `<source file="/pool/a"/>`
	for _, tc := range []struct {
		declared, found string
		ok              bool
	}{
		{"qcow2", "qcow2", true}, {"raw", "raw", true}, {"raw", "qcow2", true}, {"vpc", "vpc", true},
		{"vpc", "raw", true}, // a fixed VHD has no header to find
		{"vmdk", "raw", false}, {"qcow2", "raw", false},
	} {
		err := defineDisk(`<driver name="qemu" type="`+tc.declared+`"/>`+src, map[string]string{"/pool/a": `{"format":"` + tc.found + `"}`}, a)
		if tc.ok && err != nil {
			t.Errorf("%s declared, %s found: %v", tc.declared, tc.found, err)
		}
		if !tc.ok && (!errors.Is(err, domainxml.ErrInvalidSpec) || !strings.Contains(err.Error(), tc.declared) || !strings.Contains(err.Error(), tc.found)) {
			t.Errorf("%s declared, %s found: want a refusal naming both, got %v", tc.declared, tc.found, err)
		}
	}
	raw := map[string]string{"/pool/a": `{"format":"raw"}`}
	for name, inside := range map[string]string{
		"two drivers":     `<driver name="qemu" type="vmdk"/><driver name="qemu" type="raw"/>` + src,
		"a backing store": src + `<backingStore type="file"><format type="vmdk"/>` + src + `</backingStore>`,
		"a data store":    `<source file="/pool/a"><dataStore type="file"><format type="vmdk"/>` + src + `</dataStore></source>`,
	} {
		if err := defineDisk(inside, raw, a); !errors.Is(err, domainxml.ErrInvalidSpec) {
			t.Errorf("%s: want ErrInvalidSpec, got %v", name, err)
		}
	}
	// The same rule for a volume attached by its name.
	hv, c := poHV(lv.DOMAIN_SHUTOFF, poDisk)
	c.dom.configXML = poDrive
	hv.SetToolRunner(func(string, ...string) ([]byte, error) { return []byte(`{"format":"raw"}`), nil })
	for format, ok := range map[string]bool{"vmdk": false, "raw": true, "iso": true, "": true} {
		c.poolVols = map[string][]libvirt.VolumeInfo{"default": {{Name: "a", Path: poDisk.Path, Format: format}}}
		err := hv.ChangeDisk(context.Background(), &agentv1.ChangeDiskCommand{VmUuid: "vm-1", Op: agentv1.ChangeDiskCommand_OP_ADD, Pool: "default", Volume: "a"})
		if ok && err != nil || !ok && !errors.Is(err, domainxml.ErrInvalidSpec) {
			t.Errorf("a volume listed as %q: %v", format, err)
		}
	}
}

// QEMU opens a backing file as the format its overlay records.
func TestABackingFileMustHoldItsRecordedFormat(t *testing.T) {
	vols := []libvirt.VolumeRef{{Path: "/pool/a", Backing: "/pool/b"}, {Path: "/pool/b"}, {Path: "/pool/c"}}
	over := func(backing, format string) string {
		return `{"format":"qcow2","full-backing-filename":"` + backing + `","backing-filename-format":"` + format + `"}`
	}
	for format, ok := range map[string]bool{"vmdk": false, "raw": true, "": true} {
		err := defineChain(map[string]string{"/pool/a": over("/pool/b", format), "/pool/b": `{"format":"raw"}`}, vols...)
		if ok && err != nil || !ok && (!errors.Is(err, domainxml.ErrInvalidSpec) || !strings.Contains(err.Error(), "vmdk") || !strings.Contains(err.Error(), "raw")) {
			t.Errorf("recorded as %q: %v", format, err)
		}
	}
	// Read once as raw, then reached again under another format.
	err := defineChain(map[string]string{"/pool/a": over("/pool/c", "raw"), "/pool/b": over("/pool/c", "vmdk"), "/pool/c": `{"format":"raw"}`}, vols...)
	if !errors.Is(err, domainxml.ErrInvalidSpec) {
		t.Errorf("a second chain with another format: %v", err)
	}
}

// With <slices> the image starts at an offset, and its header is only read at the start of the file.
func TestSlicesInADiskAreRefused(t *testing.T) {
	const src = `<source file="/pool/a"/>`
	const sliced = `<source file="/pool/a"><slices><slice type="storage" offset="65536" size="1048576"/></slices></source>`
	for name, in := range map[string]string{
		"the disk":        sliced,
		"a backing store": src + `<backingStore type="file"><format type="qcow2"/>` + sliced + `</backingStore>`,
		"a data store":    `<source file="/pool/a"><dataStore type="file"><format type="raw"/>` + sliced + `</dataStore></source>`,
	} {
		err := defineDisk(in, nil, libvirt.VolumeRef{Path: "/pool/a"})
		if !errors.Is(err, domainxml.ErrInvalidSpec) || !strings.Contains(err.Error(), "<slices>") {
			t.Errorf("slices in %s: want ErrInvalidSpec naming <slices>, got %v", name, err)
		}
	}
}
