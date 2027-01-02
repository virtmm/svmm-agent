package libvirt

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/virtmm/svmm-agent/internal/domainxml"
	"github.com/virtmm/svmm-agent/internal/hypervisor"
	"github.com/virtmm/svmm-agent/internal/imagecheck"
	"github.com/virtmm/svmm-agent/internal/imagefetch"
	"github.com/virtmm/svmm-agent/internal/progress"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
	"libvirt.org/go/libvirtxml"
)

// maxDownload is the largest image the agent fetches, whatever the server asks for.
const maxDownload = 64 << 30

// filePoolTypes are the pools that keep a volume as a file in a directory, the only ones a file
// can be put into.
var filePoolTypes = []string{"dir", "fs", "netfs"}

// downloadPoll is how often the pool is asked for an answer while a download writes to it.
var downloadPoll = 2 * time.Second

// downloadVolume fetches the image at the command's URL into the pool and answers the path of the
// volume. The file is written under a hidden temporary name, checked (checksum, then
// imagecheck: declared format, no backing or data file) and only then given its name, so a
// half-written or refused image is never a volume.
func (h *Hypervisor) downloadVolume(ctx context.Context, c Conn, cmd *agentv1.ChangeVolumeCommand, vols map[string]VolumeInfo) (string, error) {
	format := cmd.GetFormat()
	switch {
	case !imagecheck.Valid(format):
		return "", refuse("the image format must be qcow2, raw or iso, not %q", format)
	case cmd.GetUrl() == "":
		return "", refuse("a download needs a URL")
	}
	if _, taken := vols[cmd.GetName()]; taken {
		return "", fmt.Errorf("%w: the volume %s is in %s", hypervisor.ErrAlreadyExists, cmd.GetName(), cmd.GetPool())
	}
	qemuImg, err := h.findTool("qemu-img")
	if err != nil {
		return "", fmt.Errorf("%w: qemu-img is not installed, so the image cannot be checked", hypervisor.ErrUnsupported)
	}
	dir, available, err := filePool(c, cmd.GetPool())
	if err != nil {
		return "", err
	}

	limit := int64(maxDownload)
	if m := cmd.GetMaxBytes(); m > 0 && m < maxDownload {
		limit = int64(m)
	}
	if available > 0 && available < uint64(limit) {
		limit = int64(available)
	}

	tmp, err := os.CreateTemp(dir, ".svmm-download-*")
	if err != nil {
		return "", classifyFile(err)
	}
	abandoned := false // the file is left to the goroutine that still writes it
	defer func() {
		// Storage that hangs keeps the file: removing it would wait too.
		if !abandoned && h.answers(context.WithoutCancel(ctx), dir) == nil {
			_ = os.Remove(tmp.Name())
		}
	}()

	abandoned, err = h.fetch(ctx, dir, tmp, imagefetch.Options{
		URL: cmd.GetUrl(), SHA256: cmd.GetSha256(), MaxBytes: limit, Client: h.httpClient,
		Progress: func(done, total int64) {
			progress.Bytes(ctx, "downloading", "Downloading "+cmd.GetName(), uint64(done), uint64(total))
		},
	})
	if abandoned {
		return "", err
	}
	if err != nil {
		return "", classifyDownload(err, limit, available)
	}

	// The storage can have stopped answering during a long download.
	if err := h.answers(context.WithoutCancel(ctx), dir); err != nil {
		return "", err
	}
	// No cap on the virtual size: a qcow2 is sparse, and its size is only a claim.
	run := h.imageRunner(context.Background(), qemuImg)
	if err := imagecheck.Check(run, tmp.Name(), format, 0); err != nil {
		return "", refuse("%v", err)
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		return "", classifyFile(err)
	}
	// A hard link fails when the name exists: no overwriting a volume that appeared meanwhile.
	final := filepath.Join(dir, cmd.GetName())
	if err := os.Link(tmp.Name(), final); err != nil {
		if errors.Is(err, os.ErrExist) {
			return "", fmt.Errorf("%w: the volume %s is in %s", hypervisor.ErrAlreadyExists, cmd.GetName(), cmd.GetPool())
		}
		return "", classifyFile(err)
	}
	_ = os.Remove(tmp.Name()) // before the refresh, which would list it as a volume
	refreshPool(c, cmd.GetPool())
	return final, nil
}

// fetch downloads into tmp, a file in dir, and closes it. A write to storage that stops answering
// has no time limit, so the download runs aside while dir is asked again and again. Without an
// answer the command gives up (abandoned): the download is cancelled, and removes the file itself
// once the storage lets it go.
func (h *Hypervisor) fetch(ctx context.Context, dir string, tmp *os.File, o imagefetch.Options) (abandoned bool, err error) {
	fetching, cancel := context.WithCancel(ctx)
	defer cancel()
	var mu sync.Mutex // for gone, and so that no progress is reported once the command has returned
	gone := false
	report := o.Progress
	o.Progress = func(done, total int64) {
		mu.Lock()
		defer mu.Unlock()
		if !gone {
			report(done, total)
		}
	}
	result := make(chan error, 1)
	go func() {
		_, err := imagefetch.Fetch(fetching, o, tmp)
		if cerr := tmp.Close(); err == nil {
			err = cerr
		}
		mu.Lock()
		defer mu.Unlock()
		if gone {
			_ = os.Remove(tmp.Name())
		}
		result <- err
	}()
	tick := time.NewTicker(downloadPoll)
	defer tick.Stop()
	for {
		select {
		case err := <-result:
			return false, err
		case <-tick.C:
		}
		// Not ctx: its deadline passing is not the storage's fault.
		silent := h.answers(context.WithoutCancel(ctx), dir)
		if silent == nil {
			continue
		}
		mu.Lock()
		defer mu.Unlock()
		select {
		case err := <-result: // it ended while we asked
			return false, err
		default:
		}
		gone = true
		return true, silent
	}
}

// filePool answers the directory of a pool that keeps files, and the room left in it. Other
// pools (LVM, iSCSI, rbd) cannot take a file.
func filePool(c Conn, name string) (dir string, available uint64, err error) {
	pools, err := c.ListStoragePools()
	if err != nil {
		return "", 0, err
	}
	for _, p := range pools {
		if p.Name != name {
			continue
		}
		var def libvirtxml.StoragePool
		if def.Unmarshal(p.XML) != nil || !slices.Contains(filePoolTypes, def.Type) || def.Target == nil || def.Target.Path == "" {
			return "", 0, refuse("pool %s does not keep files in a directory", name)
		}
		if !p.Active {
			return "", 0, fmt.Errorf("%w: storage pool %q is not active", hypervisor.ErrInvalidState, name)
		}
		return def.Target.Path, p.Available, nil
	}
	return "", 0, hypervisor.ErrNotFound
}

// refreshPool makes libvirt list the new file. Failing is not an error: the file is there and the
// next refresh of the pool finds it.
func refreshPool(c Conn, name string) {
	if p, err := c.LookupPool(name); err == nil {
		_ = p.Refresh()
		_ = p.Free()
	}
}

func classifyDownload(err error, limit int64, available uint64) error {
	switch {
	case errors.Is(err, imagefetch.ErrTooLarge) && available > 0 && uint64(limit) == available:
		return fmt.Errorf("%w: the pool has %d bytes free and the file is larger: %v", hypervisor.ErrNoSpace, available, err)
	case errors.Is(err, imagefetch.ErrTooLarge), errors.Is(err, imagefetch.ErrRefused), errors.Is(err, imagefetch.ErrChecksum):
		return refuse("%v", err)
	}
	return classifyFile(err)
}

func classifyFile(err error) error {
	switch {
	case errors.Is(err, os.ErrPermission):
		return fmt.Errorf("%w: %v", hypervisor.ErrPermissionDenied, err)
	case errors.Is(err, os.ErrExist):
		return fmt.Errorf("%w: %v", hypervisor.ErrAlreadyExists, err)
	}
	return err
}

// refusal is a request the agent will not carry out. It is an invalid-spec error for the caller
// (INVALID_PARAMS) but says only what is wrong: "invalid VM spec" would be wrong for a download.
type refusal struct{ msg string }

func (r refusal) Error() string        { return r.msg }
func (r refusal) Is(target error) bool { return target == domainxml.ErrInvalidSpec }

func refuse(format string, args ...any) error { return refusal{fmt.Sprintf(format, args...)} }
