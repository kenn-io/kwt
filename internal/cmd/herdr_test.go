package cmd

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHerdrHelperBypassesConfiguration(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixture")
	}
	if os.Getenv("KWT_HELPER_TEST_CHILD") == "1" {
		args := []string{"herdr", "_run-command", "--", `printf ran > "$KWT_HELPER_MARKER"`}
		os.Args = append([]string{os.Args[0]}, args...)
		rootCmd.SetArgs(args)
		Execute()
		return
	}
	home := t.TempDir()
	marker := filepath.Join(home, "marker")
	t.Setenv("KWT_HOME", home)
	t.Setenv("KWT_HELPER_MARKER", marker)
	t.Setenv("KWT_HELPER_TEST_CHILD", "1")
	child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestHerdrHelperBypassesConfiguration$")
	output, err := child.CombinedOutput()
	require.NoError(t, err, "%s", output)
	data, err := os.ReadFile(marker)
	require.NoError(t, err)
	assert.Equal(t, "ran", string(data))
	_, err = os.Stat(filepath.Join(home, "config.toml"))
	assert.True(t, os.IsNotExist(err), "helper initialized config: %v", err)
}
