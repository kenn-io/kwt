package lifecycle

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/pkg/models"
)

func TestFileCacheRoundTripsSnapshot(t *testing.T) {
	home := t.TempDir()
	cache, diagnostic, err := NewFileCache(home)
	require.NoError(t, err)
	assert.Nil(t, diagnostic)
	want := Result{ObservedAt: time.Unix(7, 0).UTC(), Snapshot: Snapshot{
		Entries: []Entry{{
			Path: "/repo", Branch: "main", TmuxAttachMode: models.TmuxAttachDirect,
		}},
		LaunchEntries: []Entry{{
			Path: "/repo", Branch: "main", TmuxAttachMode: models.TmuxAttachDirect,
		}},
	}}
	require.NoError(t, cache.Store(want))
	want.Snapshot.Entries[0].Branch = "updated"
	require.NoError(t, cache.Store(want))

	reloaded, diagnostic, err := NewFileCache(home)
	require.NoError(t, err)
	assert.Nil(t, diagnostic)
	got, ok := reloaded.Current()
	require.True(t, ok)
	assert.Equal(t, want.ObservedAt, got.ObservedAt)
	assert.Equal(t, want.Snapshot, got.Snapshot)
}

// Versions 3 and 4 saved remote addresses with their logins.
func TestFileCacheIgnoresOlderFormats(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, "cache")
	require.NoError(t, os.Mkdir(dir, 0o700))
	for _, version := range []string{"1", "3", "4"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "inventory-v"+version+".json"), []byte(`{
		"version": `+version+`,
		"observed_at": "1970-01-01T00:00:07Z",
		"snapshot": {"entries": [{"path": "/repo", "branch": "main", "repository": {"url": "https://user:secret@example.com/acme/widget.git"}}]}
	}`), 0o600))
	}

	cache, diagnostic, err := NewFileCache(home)
	require.NoError(t, err)
	assert.Nil(t, diagnostic)
	_, ok := cache.Current()
	assert.False(t, ok)
}

func TestFileCacheWrongVersionIsDisposable(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, "cache")
	require.NoError(t, os.Mkdir(dir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "inventory-v5.json"), []byte(`{"version":99}`), 0o600))

	cache, diagnostic, err := NewFileCache(home)
	require.NoError(t, err)
	assert.NotNil(t, diagnostic)
	_, ok := cache.Current()
	assert.False(t, ok)
}
