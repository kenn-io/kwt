//go:build unix

package ssh

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A cleaner can remove the folder from /tmp while the daemon runs, and another
// account can then create one with the same name.
func TestCheckManagerDirectory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kwt-ssh-1")

	require.NoError(t, checkManagerDirectory(path), "a removed folder is created again")
	info, err := os.Lstat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())
	require.NoError(t, checkManagerDirectory(path))

	require.NoError(t, os.Chmod(path, 0o777)) //nolint:gosec // The test needs a folder that others can write.
	require.Error(t, checkManagerDirectory(path))

	require.NoError(t, os.Remove(path))
	require.NoError(t, os.Symlink(t.TempDir(), path))
	require.Error(t, checkManagerDirectory(path))
}
