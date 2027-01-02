package libvirt

import (
	"strings"
	"testing"
)

func TestVolumeFormat(t *testing.T) {
	desc := `<volume type='file'><name>a.qcow2</name><target><path>/p/a.qcow2</path><format type='qcow2'/></target></volume>`
	if got := volumeFormat(desc); got != "qcow2" {
		t.Fatalf("format = %q", got)
	}
	if got := volumeFormat("<volume/>"); got != "" {
		t.Fatalf("format = %q", got)
	}
}

func TestNewVolumeOwner(t *testing.T) {
	pool := func(kind, owner string) string {
		return "<pool type='" + kind + "'><target><path>/p</path><permissions><mode>0755</mode>" + owner + "</permissions></target></pool>"
	}
	qemu := "<owner>107</owner><group>108</group>"
	for name, desc := range map[string]string{
		"a local directory": pool("dir", qemu), "a share of root": pool("netfs", "<owner>0</owner><group>0</group>"),
		"owner not known": pool("netfs", "<owner>-1</owner><group>-1</group>"), "no permissions": "<pool type='netfs'/>", "not XML": "<pool",
	} {
		if got := ownerOfPool(desc); got != nil {
			t.Errorf("%s: owner %+v, want none", name, *got)
		}
	}
	owner := ownerOfPool(pool("netfs", qemu))
	if owner == nil || *owner != (volumeOwner{Owner: 107, Group: 108}) {
		t.Fatalf("an NFS pool: owner %+v, want 107:108", owner)
	}

	const permissions = "<permissions><owner>107</owner><group>108</group></permissions>"
	if got := volumeXML("v", "raw", 1, owner); !strings.Contains(got, permissions) || !strings.Contains(got, "<allocation>0</allocation>") {
		t.Errorf("new volume: %s", got)
	}
	if got := backedVolumeXML("v", "qcow2", 1, "/p/b", "raw", owner); !strings.Contains(got, permissions) {
		t.Errorf("volume with a base: %s", got)
	}
	if got := volumeXML("v", "raw", 1, nil) + backedVolumeXML("v", "qcow2", 1, "/p/b", "raw", nil); strings.Contains(got, "permissions") || strings.Contains(got, "allocation") {
		t.Errorf("a volume without an owner says more than before: %s", got)
	}
}
