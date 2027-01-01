//go:build unix

package lifecycle

import (
	"io/fs"
	"syscall"
)

type inodeKey struct {
	dev uint64
	ino uint64
}

type inodeTracker struct {
	seen map[inodeKey]struct{}
}

func newInodeTracker() *inodeTracker {
	return &inodeTracker{seen: make(map[inodeKey]struct{})}
}

func (t *inodeTracker) alreadyCounted(info fs.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st.Nlink <= 1 {
		return false
	}
	key := inodeKey{dev: uint64(st.Dev), ino: uint64(st.Ino)}
	if _, exists := t.seen[key]; exists {
		return true
	}
	t.seen[key] = struct{}{}
	return false
}
