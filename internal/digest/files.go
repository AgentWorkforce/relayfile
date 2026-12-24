package digest

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/agentworkforce/relayfile/internal/safefs"
)

// readDigestFile reads a mount-relative file. A path that resolves outside the
// mount is reported as missing, so the writers replace a planted symlink with
// a real file instead of reading through it.
func readDigestFile(mountRoot, relPath string) ([]byte, error) {
	data, err := safefs.ReadUnder(filepath.Clean(mountRoot), filepath.FromSlash(relPath))
	if errors.Is(err, safefs.ErrOutsideRoot) {
		return nil, fs.ErrNotExist
	}
	return data, err
}

// publishDigestFile atomically replaces localPath with content, staging it in
// tmpDir so observers see either the old file or the new one. Both directories
// are created when missing and must be on the same filesystem.
func publishDigestFile(localPath, tmpDir, tmpPattern string, content []byte) error {
	for _, dir := range []string{filepath.Dir(localPath), tmpDir} {
		if err := safefs.MkdirShared(dir); err != nil {
			return err
		}
	}
	tmp, err := os.CreateTemp(tmpDir, tmpPattern)
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(tmp.Name())
		}
	}()
	if _, err := tmp.Write(content); err != nil {
		_ = tmp.Close()
		return err
	}
	// os.CreateTemp makes 0600 files.
	if err := tmp.Chmod(0o644); err != nil { // #nosec G302 -- digests are mount contents that agents read, possibly as a different user than the mount daemon
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), localPath); err != nil {
		return err
	}
	committed = true
	return nil
}
