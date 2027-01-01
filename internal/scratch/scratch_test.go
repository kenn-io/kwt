package scratch

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestScratchDirEnsureInspectAndRemoveRefusesSymlinksAndNonDirs(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	const gen = "0123456789abcdef0123456789abcdef"

	dir, err := EnsureDir(home, gen)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(home, "scratch", gen), dir)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "cache.bin"), make([]byte, 1024), 0o600))

	// Simulate Go module cache's read-only 0555 directories inside scratch.
	roDir := filepath.Join(dir, "modcache", "pkg@v1.0.0")
	require.NoError(t, os.MkdirAll(roDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(roDir, "go.mod"), []byte("module x\n"), 0o444))
	if runtime.GOOS != "windows" {
		require.NoError(t, os.Chmod(roDir, 0o555))
		require.NoError(t, os.Chmod(filepath.Dir(roDir), 0o555))
	}

	gotDir, exists, size, err := InspectDir(t.Context(), home, gen)
	require.NoError(t, err)
	assert.Equal(t, dir, gotDir)
	assert.True(t, exists)
	assert.Equal(t, int64(1024+len("module x\n")), size)

	require.NoError(t, RemoveDir(home, gen))
	assert.NoDirExists(t, dir)

	// Invalid generation is rejected.
	_, err = Dir(home, "../escape")
	require.Error(t, err)

	// Regular file at scratch/<gen> MUST be refused instead of deleted.
	require.NoError(t, os.WriteFile(dir, []byte("not-a-dir"), 0o600))
	require.Error(t, RemoveDir(home, gen))
	assert.FileExists(t, dir)
	require.NoError(t, os.Remove(dir))

	// Symlink at scratch/<gen> MUST be refused instead of deleting target.
	if runtime.GOOS != "windows" {
		outside := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(outside, "keep.txt"), []byte("safe"), 0o600))
		require.NoError(t, os.Symlink(outside, dir))
		err = RemoveDir(home, gen)
		require.Error(t, err)
		assert.FileExists(t, filepath.Join(outside, "keep.txt"))
	}
}
