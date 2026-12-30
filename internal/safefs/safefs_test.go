package safefs

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func mode(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode().Perm()
}

func TestReadUnder(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "root")
	mustWrite(t, filepath.Join(root, "dir", "inside.txt"), "inside")
	mustWrite(t, filepath.Join(base, "secret.txt"), "secret")
	for link, target := range map[string]string{
		filepath.Join(root, "escape.txt"): filepath.Join(base, "secret.txt"),
		filepath.Join(root, "updir"):      base,
		filepath.Join(root, "alias.txt"):  filepath.Join(root, "dir", "inside.txt"),
		filepath.Join(base, "rootlink"):   root,
	} {
		if err := os.Symlink(target, link); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
	}

	for _, elem := range [][]string{{"dir", "inside.txt"}, {"alias.txt"}} {
		if got, err := ReadUnder(root, elem...); err != nil || string(got) != "inside" {
			t.Errorf("ReadUnder(%v) = %q, %v", elem, got, err)
		}
	}
	if got, err := ReadUnder(filepath.Join(base, "rootlink"), "dir", "inside.txt"); err != nil || string(got) != "inside" {
		t.Errorf("symlinked root = %q, %v", got, err)
	}
	for _, elem := range [][]string{
		{"..", "secret.txt"},
		{"dir", "..", "..", "secret.txt"},
		{filepath.Join(base, "secret.txt"), "..", "..", "..", "..", "..", "..", "..", "..", "..", "..", "x"},
		{"escape.txt"},
		{"updir", "secret.txt"},
	} {
		if got, err := ReadUnder(root, elem...); !errors.Is(err, ErrOutsideRoot) {
			t.Errorf("ReadUnder(%v) = %q, %v; want ErrOutsideRoot", elem, got, err)
		}
	}
	if _, err := ReadUnder(root, "missing.txt"); !os.IsNotExist(err) {
		t.Errorf("missing file error = %v, want os.IsNotExist", err)
	}
	if _, err := ReadUnder(filepath.Join(base, "no-root"), "x"); !os.IsNotExist(err) {
		t.Errorf("missing root error = %v, want os.IsNotExist", err)
	}
}

func TestReadUnderRelativeRoot(t *testing.T) {
	base := t.TempDir()
	mustWrite(t, filepath.Join(base, "root", "a.txt"), "a")
	previous, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(base); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(previous) }()
	if got, err := ReadUnder("root", "a.txt"); err != nil || string(got) != "a" {
		t.Fatalf("ReadUnder = %q, %v", got, err)
	}
}

func TestPrivateModes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permissions")
	}
	base := t.TempDir()
	dir := filepath.Join(base, "a", "b")
	if err := MkdirPrivate(dir); err != nil {
		t.Fatal(err)
	}
	if got := mode(t, dir); got != 0o700 {
		t.Errorf("MkdirPrivate mode = %o", got)
	}

	wide := filepath.Join(base, "wide")
	if err := os.Mkdir(wide, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := EnsurePrivateDir(wide); err != nil {
		t.Fatal(err)
	}
	if got := mode(t, wide); got != 0o700 {
		t.Errorf("EnsurePrivateDir mode = %o", got)
	}

	file := filepath.Join(base, "state.json")
	mustWrite(t, file, "old")
	reader, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if err := WritePrivate(file, []byte("new")); err != nil {
		t.Fatal(err)
	}
	if got := mode(t, file); got != 0o600 {
		t.Errorf("WritePrivate mode = %o", got)
	}
	if got, err := io.ReadAll(reader); err != nil || string(got) != "old" {
		t.Errorf("earlier reader saw %q, %v; want the old contents", got, err)
	}
	if entries, err := os.ReadDir(base); err != nil || len(entries) != 3 {
		t.Errorf("temporary file left behind: %v, %v", entries, err)
	}
}
