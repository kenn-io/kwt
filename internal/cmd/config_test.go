package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/cmd/cmdtest"
	"go.kenn.io/kwt/internal/config"
)

func TestConfigTrustRecordsTrustWithYes(t *testing.T) {
	t.Setenv("KWT_HOME", t.TempDir())
	oldYes := configTrustYes
	t.Cleanup(func() { configTrustYes = oldYes })
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".kwt.toml"), []byte("[naming]\n"), 0o600))

	configTrustYes = false
	err := runConfigTrust(&cobra.Command{}, []string{dir})
	require.ErrorContains(t, err, "--yes")
	assert.Equal(t, config.ConfigUntrusted, config.TargetConfigTrust(config.DefaultTrustStorePath(), dir))

	configTrustYes = true
	cmd, stdout, _ := cmdtest.NewCommand()
	require.NoError(t, runConfigTrust(cmd, []string{dir}))
	assert.Contains(t, stdout.String(), "trusted")
	assert.Equal(t, config.ConfigTrusted, config.TargetConfigTrust(config.DefaultTrustStorePath(), dir))
}
