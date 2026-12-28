package registry

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCreationLockHoldsAfterPathAppearsInOtherSpelling(t *testing.T) {
	r := &Registry{path: filepath.Join(t.TempDir(), "registry.json")}
	base := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(base, "worktrees"), 0o755))
	path := filepath.Join(base, "Worktrees", "topic")
	if _, err := os.Stat(filepath.Dir(path)); os.IsNotExist(err) {
		t.Skip("volume is case-sensitive")
	}
	release, acquired, err := r.AcquireCreation(path)
	require.NoError(t, err)
	require.True(t, acquired)
	require.NoError(t, os.Mkdir(path, 0o755))

	_, acquired, err = r.AcquireCreation(path)
	require.NoError(t, err)
	require.False(t, acquired)
	require.NoError(t, release())
}
