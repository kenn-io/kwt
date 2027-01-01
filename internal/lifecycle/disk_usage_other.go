//go:build !unix

package lifecycle

import "io/fs"

type inodeTracker struct{}

func newInodeTracker() *inodeTracker { return &inodeTracker{} }

func (*inodeTracker) alreadyCounted(fs.FileInfo) bool { return false }
