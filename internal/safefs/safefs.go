// Package safefs holds the file-permission and path-containment rules shared by
// the relayfile binaries, so each rule is stated and reviewed in one place.
//
// Files fall into two groups. Private files are relayfile's own state:
// credentials, queues, caches, server storage. Only the owner can reach them.
// Shared files are the contents of a mount, including its .relay directory,
// which the mount contract requires to be 0755: agents and other local tools
// read them, sometimes under a different user than the mount daemon.
package safefs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

const privateDirMode os.FileMode = 0o700

// ErrOutsideRoot reports a path that resolves outside the directory it was
// required to stay in, either lexically or through a symlink.
var ErrOutsideRoot = errors.New("path resolves outside its root directory")

// MkdirPrivate creates path and any missing parents for the owner only.
// Directories that already exist keep their mode.
func MkdirPrivate(path string) error {
	return os.MkdirAll(path, privateDirMode)
}

// EnsurePrivateDir creates path like MkdirPrivate and also tightens it if it
// already existed with a wider mode.
func EnsurePrivateDir(path string) error {
	if err := MkdirPrivate(path); err != nil {
		return err
	}
	return os.Chmod(path, privateDirMode) // #nosec G302 -- 0700 on a directory; the rule expects file modes, and a directory needs the execute bit
}

// MkdirShared creates a directory that belongs to a mount, or that the user
// asked for by name, with the usual 0755 filtered by the umask.
func MkdirShared(path string) error {
	return os.MkdirAll(path, 0o755) // #nosec G301 -- the mount contract requires 0755 so agents running as another user can traverse the workspace
}

// WritePrivate atomically replaces path with data, readable by the owner only.
// It never writes into an existing file, so a reader that opened an older,
// wider version does not see the new contents.
func WritePrivate(path string, data []byte) error {
	// os.CreateTemp makes files with mode 0600.
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(tmp.Name())
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	committed = true
	return nil
}

// ReadUnder reads root/elem..., refusing anything that resolves outside root.
//
// Use it for names that come from the server, or that live in a directory an
// agent can write to and could therefore swap for a symlink. A missing file
// satisfies os.IsNotExist. The check resolves symlinks first and then opens
// the resolved path; it does not defend against a process that swaps a
// directory between those two steps.
func ReadUnder(root string, elem ...string) ([]byte, error) {
	path, err := resolveUnder(root, elem...)
	if err != nil {
		return nil, err
	}
	return os.ReadFile(path) // #nosec G304 -- resolveUnder verified that the path stays inside root
}

// CheckUnder reports whether an existing root/elem... stays inside root. Call
// it on a directory before writing into it. It has the same limits as
// ReadUnder.
func CheckUnder(root string, elem ...string) error {
	_, err := resolveUnder(root, elem...)
	return err
}

func resolveUnder(root string, elem ...string) (string, error) {
	name := filepath.Join(elem...)
	if !filepath.IsLocal(name) {
		return "", fmt.Errorf("%s: %w", name, ErrOutsideRoot)
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return "", err
	}
	realPath, err := filepath.EvalSymlinks(filepath.Join(realRoot, name))
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(realRoot, realPath)
	if err != nil || !filepath.IsLocal(rel) {
		return "", fmt.Errorf("%s: %w", name, ErrOutsideRoot)
	}
	return realPath, nil
}
