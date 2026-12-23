package utils

import (
	"os"
	"path/filepath"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
	"golang.org/x/text/unicode/norm"
)

// StoredPath returns an absolute path as the volume spells it. macOS usually
// opens a directory whatever its letter case or Unicode form, so callers and
// Git can name one directory differently. The file system decides, because a
// volume can be case-sensitive. The nearest existing directory is resolved,
// including symlinks; the components below it keep their letter case.
func StoredPath(path string) string {
	if !filepath.IsAbs(path) {
		return path
	}
	dir, rest := path, ""
	for {
		if stored, ok := storedDirectory(dir); ok {
			return filepath.Join(stored, norm.NFC.String(rest))
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return path
		}
		dir, rest = parent, filepath.Join(filepath.Base(dir), rest)
	}
}

func storedDirectory(path string) (string, bool) {
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		return "", false
	}
	stored, ok := fullPath(path)
	if !ok {
		stored = path
	}
	// Prefer the composed form, which Git reports on macOS, but only where the
	// volume treats it as the same directory.
	for _, candidate := range []string{norm.NFC.String(stored), stored} {
		if other, err := os.Stat(candidate); err == nil && os.SameFile(info, other) {
			return candidate, true
		}
	}
	return path, true
}

// fullPath reads the path attribute without opening the directory: opening can
// need read permission or wait for a macOS privacy prompt.
func fullPath(path string) (string, bool) {
	name, err := unix.BytePtrFromString(path)
	if err != nil {
		return "", false
	}
	request := unix.Attrlist{
		Bitmapcount: unix.ATTR_BIT_MAP_COUNT,
		Commonattr:  unix.ATTR_CMN_FULLPATH,
	}
	// One requested attribute always yields this layout; see getattrlist(2).
	var reply struct {
		size   uint32
		offset int32
		length uint32
		path   [unix.PathMax]byte
	}
	_, _, errno := syscall.Syscall6(
		syscall.SYS_GETATTRLIST,
		uintptr(unsafe.Pointer(name)),
		uintptr(unsafe.Pointer(&request)),
		uintptr(unsafe.Pointer(&reply)),
		unsafe.Sizeof(reply),
		0, 0,
	)
	stored := unix.ByteSliceToString(reply.path[:])
	return stored, errno == 0 && filepath.IsAbs(stored)
}
