package digest

import (
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"

	"github.com/agentworkforce/relayfile/internal/safefs"
)

// digestsDir is the mount-relative directory of the published digests.
const digestsDir = "digests"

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

// makeDigestDir creates a mount-relative directory and refuses one that a
// symlink has redirected outside the mount.
func makeDigestDir(mountRoot, relDir string) (string, error) {
	root, name := filepath.Clean(mountRoot), filepath.FromSlash(relDir)
	dir := filepath.Join(root, name)
	if err := safefs.MkdirShared(dir); err != nil {
		return "", err
	}
	return dir, safefs.CheckUnder(root, name)
}

// publishDigestFile atomically replaces the mount-relative relPath with
// content, staging it in relTmpDir so observers see either the old file or the
// new one. Missing directories are created.
func publishDigestFile(mountRoot, relPath, relTmpDir, tmpPattern string, content []byte) error {
	dir, err := makeDigestDir(mountRoot, path.Dir(relPath))
	if err != nil {
		return err
	}
	localPath := filepath.Join(dir, path.Base(relPath))
	tmpDir, err := makeDigestDir(mountRoot, relTmpDir)
	if err != nil {
		return err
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
