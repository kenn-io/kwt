//go:build windows

package ssh

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolveExecutableIgnoresTheWorkingDirectory(t *testing.T) {
	checkout, installed := t.TempDir(), t.TempDir()
	for _, directory := range []string{checkout, installed} {
		require.NoError(t, os.WriteFile(filepath.Join(directory, "ssh.exe"), nil, 0o600))
	}
	for _, prefix := range []string{"", ".", `relative\bin`} {
		resolved, err := resolveExecutable("ssh", []string{"PATH=" + prefix + ";" + installed, "PATHEXT=.EXE"}, checkout)
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(installed, "ssh.EXE"), resolved)

		_, err = resolveExecutable("ssh", []string{"PATH=" + prefix + ";", "PATHEXT=.EXE"}, checkout)
		assert.ErrorIs(t, err, exec.ErrNotFound)
	}
}
