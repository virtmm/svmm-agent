package libvirt

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	lv "libvirt.org/go/libvirt"

	"github.com/virtmm/svmm-agent/internal/progress"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

// downloadHost has the dir pool "default" at dir.
type downloadHost struct {
	Conn
	dir string
}

func (c downloadHost) ListStoragePools() ([]PoolInfo, error) {
	return []PoolInfo{{Name: "default", Active: true, Available: 1 << 30,
		XML: `<pool type="dir"><name>default</name><target><path>` + c.dir + `</path></target></pool>`}}, nil
}
func (downloadHost) LookupPool(string) (StoragePool, error) {
	return nil, lv.Error{Code: lv.ERR_NO_STORAGE_POOL}
}

// slowBody gives "ab", then "cd" once it is let go. It does not heed the request's context, like a
// write that hangs.
type slowBody struct {
	started, release chan struct{}
	reads            int
}

func (b *slowBody) Read(p []byte) (int, error) {
	b.reads++
	switch b.reads {
	case 1:
		return copy(p, "ab"), nil
	case 2:
		close(b.started)
		<-b.release
		return copy(p, "cd"), nil
	}
	return 0, io.EOF
}
func (b *slowBody) Close() error { return nil }

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestDownloadAndHungStorage(t *testing.T) {
	defer func(a, b time.Duration) { infoTimeout, downloadPoll = a, b }(infoTimeout, downloadPoll)
	infoTimeout, downloadPoll = 50*time.Millisecond, 10*time.Millisecond
	sum := sha256.Sum256([]byte("abcd"))
	for _, hang := range []bool{true, false} {
		dir := t.TempDir()
		var hung atomic.Bool
		back := make(chan struct{})
		h := New("test:///", nil)
		h.statfs = func(string) error {
			if hung.Load() {
				<-back
			}
			return nil
		}
		h.findTool = func(string) (string, error) { return "qemu-img", nil }
		h.SetToolRunner(func(string, ...string) ([]byte, error) { return []byte(`{"format":"raw"}`), nil })
		body := &slowBody{started: make(chan struct{}), release: make(chan struct{})}
		h.httpClient = &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: body, ContentLength: 4}, nil
		})}
		var reports atomic.Int32
		ctx := progress.WithReporter(t.Context(), func(progress.Update) { reports.Add(1) })
		done := make(chan error, 1)
		go func() {
			_, err := h.downloadVolume(ctx, downloadHost{dir: dir}, &agentv1.ChangeVolumeCommand{
				Pool: "default", Name: "x", Format: "raw", Url: "https://example.org/x", Sha256: hex.EncodeToString(sum[:]),
			}, nil)
			done <- err
		}()
		<-body.started
		files := func() int {
			e, _ := os.ReadDir(dir)
			return len(e)
		}
		if !hang {
			// A slow server is waited for.
			time.Sleep(10 * downloadPoll)
			close(body.release)
			if err := <-done; err != nil {
				t.Errorf("slow server: %v", err)
			}
			if _, err := os.Stat(filepath.Join(dir, "x")); err != nil || files() != 1 {
				t.Errorf("slow server: %v, %d files", err, files())
			}
			close(back)
			continue
		}
		hung.Store(true)
		select {
		case err := <-done:
			if !errors.Is(err, errNoAnswer) {
				t.Errorf("err = %v", err)
			}
		case <-time.After(5 * time.Second):
			close(body.release)
			close(back)
			t.Fatal("the command waits for the download")
		}
		if files() != 1 {
			t.Errorf("%d files while the download still writes, want 1", files())
		}
		before := reports.Load()
		hung.Store(false)
		close(back)
		close(body.release)
		for end := time.Now().Add(5 * time.Second); files() != 0 && time.Now().Before(end); {
			time.Sleep(time.Millisecond)
		}
		if files() != 0 || reports.Load() != before {
			t.Errorf("%d files left, %d reports after the command returned", files(), reports.Load()-before)
		}
	}
}
