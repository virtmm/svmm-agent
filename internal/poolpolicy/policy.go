// Package poolpolicy decides where a storage pool may live and whether a volume really is in its
// pool.
//
// libvirt lists every file of a pool's directory as a volume and deletes, resizes and copies them
// as root, so a pool on /etc would let anyone who can create one delete /etc/shadow. The agent is
// the one place that can say no, whatever the server or the caller asked for:
//
//   - A directory or NFS pool lives at <root>/<name>, where <root> is one of the roots the host's
//     administrator configured (SVMM_POOL_ROOTS) and <name> is the pool's name. The caller does
//     not choose a path, so there is nothing to walk upwards through.
//   - A root, and what it leads to, is never a place the system needs: /, /etc, /usr, the server's
//     data and the parents of those (a pool there would contain them).
//   - Before a volume is deleted, resized or copied, its real path (symbolic links followed) must
//     be inside the pool's real directory.
package poolpolicy

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// DefaultRoot is where pools live unless the administrator says otherwise. The agent package
// creates it (root:root, 0755: the QEMU user must be able to go through it to reach the images).
const DefaultRoot = "/var/lib/svmm-agent/pools"

// denied are the places no pool may be, be inside of, or contain. Linux paths: the agent only
// manages libvirt hosts.
var denied = []string{
	"/etc", "/usr", "/boot", "/root", "/proc", "/sys", "/dev", "/run", "/bin", "/sbin", "/lib", "/lib64",
	"/var/lib/svmm", "/var/lib/libvirt/qemu", "/var/lib/libvirt/secrets",
}

var nameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

// Policy is the set of roots pools may be made under.
type Policy struct {
	roots []string
	deny  []string
}

// New checks the roots and returns the policy. A root must be an absolute, clean path that is not
// denied; there must be at least one.
func New(roots []string) (*Policy, error) { return newPolicy(roots, denied) }

func newPolicy(roots, deny []string) (*Policy, error) {
	if len(roots) == 0 {
		return nil, errors.New("no pool root: set SVMM_POOL_ROOTS")
	}
	// A denied place may be a link itself (/bin to /usr/bin), and a root is compared by its real
	// path too: both the name and what it leads to are denied.
	all := append([]string(nil), deny...)
	for _, d := range deny {
		if real, err := filepath.EvalSymlinks(d); err == nil && real != d {
			all = append(all, real)
		}
	}
	p := &Policy{deny: all}
	for _, r := range roots {
		if !filepath.IsAbs(r) || path.Clean(r) != r {
			return nil, fmt.Errorf("pool root %q must be an absolute, clean path", r)
		}
		if p.forbidden(r) {
			return nil, fmt.Errorf("pool root %q is not allowed: it is, is inside or contains a place the system needs (%s)", r, strings.Join(deny, ", "))
		}
		p.roots = append(p.roots, r)
	}
	return p, nil
}

// Roots are the directories pools may be made in, in the order given.
func (p *Policy) Roots() []string { return append([]string(nil), p.roots...) }

// Outside says whether a pool directory is not directly under one of the roots, for example a
// pool defined with virsh. Such a pool keeps working; the answer is only there to be shown.
func (p *Policy) Outside(dir string) bool {
	if dir == "" {
		return false
	}
	return !slices.Contains(p.roots, path.Dir(path.Clean(dir)))
}

// Target is where the pool called name lives under the first root. The name is checked.
func (p *Policy) Target(name string) (string, error) {
	if err := validName(name); err != nil {
		return "", err
	}
	return path.Join(p.roots[0], name), nil
}

// CheckTarget says whether a directory or NFS pool called name may have target as its directory:
// target must be <root>/<name> for one of the roots, no link, and the root must not lead to a
// denied place.
func (p *Policy) CheckTarget(name, target string) error {
	if err := validName(name); err != nil {
		return err
	}
	if !filepath.IsAbs(target) || path.Clean(target) != target {
		return fmt.Errorf("the pool directory %q must be an absolute, clean path", target)
	}
	root := ""
	for _, r := range p.roots {
		if target == path.Join(r, name) {
			root = r
		}
	}
	if root == "" {
		return fmt.Errorf("the directory of pool %q must be %s: pools live under a root of this host (%s)",
			name, path.Join(p.roots[0], name), strings.Join(p.roots, ", "))
	}
	// A root that is a link, or has one on the way, must not lead somewhere denied.
	if real, err := filepath.EvalSymlinks(root); err == nil && p.forbidden(real) {
		return fmt.Errorf("pool root %q leads to %q, which is not allowed", root, real)
	}
	if fi, err := os.Lstat(target); err == nil && fi.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("%q is a symbolic link: a pool directory must be a directory", target)
	}
	return nil
}

// InPool says whether volume (a path) is strictly inside the directory of a pool, once every
// symbolic link is followed. A file that does not exist yet is judged by the directory it would
// be in.
func InPool(pool, volume string) error {
	if volume == "" || pool == "" {
		return errors.New("no path to check")
	}
	rp, err := resolve(pool)
	if err != nil {
		return err
	}
	rv, err := resolve(volume)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(rv, strings.TrimRight(rp, "/")+"/") {
		return fmt.Errorf("%q is not inside the pool directory %q", volume, pool)
	}
	return nil
}

// resolve is filepath.EvalSymlinks for a path that may not exist: the part that exists is
// resolved and the rest is appended. A link that points nowhere is an error. So is a ".." in a path
// that does not exist: cleaning drops it as text, but the kernel follows a link before it goes up.
func resolve(p string) (string, error) {
	r, err := filepath.EvalSymlinks(p)
	if err == nil {
		return r, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	if slices.Contains(strings.Split(p, "/"), "..") {
		return "", fmt.Errorf("cannot tell where the \"..\" in %q leads: %w", p, err)
	}
	p = filepath.Clean(p)
	if _, lerr := os.Lstat(p); lerr == nil {
		return "", fmt.Errorf("%q is a symbolic link that points nowhere", p)
	}
	parent := filepath.Dir(p)
	if parent == p {
		return p, nil
	}
	rp, err := resolve(parent)
	if err != nil {
		return "", err
	}
	return filepath.Join(rp, filepath.Base(p)), nil
}

func validName(name string) error {
	if !nameRE.MatchString(name) {
		return fmt.Errorf("pool name %q must be 1 to 64 letters, digits, '-' or '_', starting with a letter or digit", name)
	}
	return nil
}

// forbidden: p is, is inside, or contains a denied place.
func (p *Policy) forbidden(path string) bool {
	if path == "/" {
		return true
	}
	for _, d := range p.deny {
		if within(d, path) || within(path, d) {
			return true
		}
	}
	return false
}

// within: inner is outer or below it (whole path components).
func within(outer, inner string) bool {
	return inner == outer || strings.HasPrefix(inner, strings.TrimRight(outer, "/")+"/")
}
