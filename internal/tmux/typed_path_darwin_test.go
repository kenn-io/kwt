package tmux

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolverFindsDirectorySessionMarkedWithTypedPath(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.Mkdir(filepath.Join(root, "Work"), 0o700))
	typed := filepath.Join(root, "work")
	if _, err := os.Stat(typed); err != nil {
		t.Skip("the volume is case-sensitive")
	}
	// Earlier versions hashed the path without asking for its stored spelling.
	digest := sha256.Sum256([]byte(typed))
	identity := hex.EncodeToString(digest[:])
	require.NotEqual(t, WorkspacePathIdentity(typed), identity)
	request := WorkspaceEndpointRequest{SessionName: DirWorkspaceSessionName("work", typed), WorkspacePath: typed}
	canonical, defaultServer := newResolverTestCommands(typed, request.SessionName)
	canonical.sessions = []string{request.SessionName}
	canonical.options[workspaceIdentityOption] = identity
	resolver := newEndpointResolver(canonical, defaultServer, nil)

	got, err := resolver.resolve(t.Context(), request)

	require.NoError(t, err)
	assert.True(t, got.Live)

	// The same marker under a name made for another folder proves nothing.
	request.SessionName = DirWorkspaceSessionName("work", filepath.Join(root, "other"))
	canonical.sessions = []string{request.SessionName}
	_, err = resolver.resolve(t.Context(), request)
	require.ErrorContains(t, err, "different workspace identity")
}
