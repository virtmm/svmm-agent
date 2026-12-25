package libvirt

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestOnlyInfoHasATimeLimit(t *testing.T) {
	tool := filepath.Join(t.TempDir(), "qemu-img")
	if err := os.WriteFile(tool, []byte("#!/bin/sh\nexec sleep 0.5\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	defer func(d time.Duration) { infoTimeout = d }(infoTimeout)
	infoTimeout = 50 * time.Millisecond
	if _, err := runTool(tool, "info", "/x"); !errors.Is(err, errNoAnswer) {
		t.Fatalf("info: %v", err)
	}
	if _, err := runTool(tool, "commit", "/x"); err != nil {
		t.Fatalf("commit: %v", err)
	}
}
