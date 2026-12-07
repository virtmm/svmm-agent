package libvirt

import "testing"

func TestVolumeFormat(t *testing.T) {
	desc := `<volume type='file'><name>a.qcow2</name><target><path>/p/a.qcow2</path><format type='qcow2'/></target></volume>`
	if got := volumeFormat(desc); got != "qcow2" {
		t.Fatalf("format = %q", got)
	}
	if got := volumeFormat("<volume/>"); got != "" {
		t.Fatalf("format = %q", got)
	}
}
