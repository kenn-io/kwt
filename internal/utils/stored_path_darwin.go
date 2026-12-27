package utils

import (
	"os"
	"path/filepath"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
	"golang.org/x/text/unicode/norm"
)

// StoredPath returns the path of an existing file or directory with its
// directories as the volume spells them. macOS usually opens a directory
// whatever its letter case or Unicode form, so callers and Git can name one
// directory differently. The file system decides, because a volume can be
// case-sensitive. A path that does not exist is returned unchanged.
func StoredPath(path string) string {
	info, err := os.Stat(path)
	if err != nil || !filepath.IsAbs(path) {
		return path
	}
	if !info.IsDir() {
		return filepath.Join(StoredPath(filepath.Dir(path)), filepath.Base(path))
	}
	stored, ok := fullPath(path)
	if !ok {
		stored = path
	}
	// Prefer the composed form, which Git reports on macOS, but only where the
	// volume treats it as the same directory.
	for _, candidate := range []string{norm.NFC.String(stored), stored} {
		if candidate == path {
			return path
		}
		if other, err := os.Stat(candidate); err == nil && os.SameFile(info, other) {
			return candidate
		}
	}
	return path
}

// DiskPath returns the path of an existing directory in the exact bytes that
// getcwd reports there, from which Git builds absolute paths. Unlike StoredPath,
// it keeps a decomposed accent, so use it only where Git's own text must match.
// A path that cannot be read is returned unchanged.
func DiskPath(path string) string {
	if stored, ok := fullPath(path); ok {
		return stored
	}
	return path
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
