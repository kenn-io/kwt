//go:build unix

package worktree

import (
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/filesystem"
)

func TestCopyFilesWarnsForNamedPipe(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	writeCopyFixture(t, src, map[string]string{"cfg/local": "local"})
	require.NoError(t, syscall.Mkfifo(filepath.Join(src, "cfg", "pipe"), 0600))
	errs := CopyFilesWithGlob(filesystem.NewStandardFileSystem(), src, dst, []string{"cfg/pipe", "cfg"}, CopyProtection{})
	require.Len(t, errs, 1)
	require.ErrorContains(t, errs[0], filepath.Join("cfg", "pipe"))
	require.Equal(t, map[string]string{"cfg/local": "local"}, copiedFiles(t, dst))
}
