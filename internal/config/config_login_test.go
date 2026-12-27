package config

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Older kwt versions saved the address of origin as it was, with its login.
func TestSettingsForDisplayHideSavedLogins(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KWT_HOME", home)
	viper.Reset()
	t.Cleanup(viper.Reset)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(
		"[[projects]]\nrepository = 'https://user:secret@example.com/acme/widget.git'\nname = 'widget'\npath = '/src/widget'\n",
	), 0o600))
	require.NoError(t, Init())

	for _, shown := range []string{fmt.Sprint(AllSettings()), fmt.Sprint(GetValue("projects")), fmt.Sprint(GetValue("Projects"))} {
		assert.Contains(t, shown, "example.com/acme/widget")
		assert.NotContains(t, shown, "secret")
	}
	assert.Contains(t, fmt.Sprint(viper.Get("projects")), "secret", "kwt still finds the project by its saved address")
}
