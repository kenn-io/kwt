package maintain

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt"
	"go.kenn.io/kwt/internal/cmd/cmdtest"
	"go.kenn.io/kwt/internal/cmd/safeguard"
	"go.kenn.io/kwt/service"
)

func TestProjectGuardRequiresLiveIdentityAfterRemoteIsAdded(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KWT_HOME", home)
	path := cmdtest.NewRepo(t)
	project, err := resolveProjectForRegistration(path)
	require.NoError(t, err)
	_, err = safeguard.RegisterProjectIdentity(t.Context(), project)
	require.NoError(t, err)
	cmdtest.Git(t, path, "remote", "add", "origin", "https://github.com/acme/widget.git")
	expansion, err := kwt.CaptureExpansionContext()
	require.NoError(t, err)
	inventory, err := kwt.NewSource(kwt.SourceOptions{Home: home}).Load(t.Context(), kwt.Request{
		View: kwt.ViewProjects, Expansion: expansion, UntrustedConfig: kwt.IgnoreUntrustedConfig,
	})
	require.NoError(t, err)
	require.Len(t, inventory.Snapshot.Projects, 1)
	listed := inventory.Snapshot.Projects[0].Repository
	assert.Equal(t, project.Repository, listed)

	_, err = safeguard.ObserveRequiredProject(t.Context(), home, project.Path, expansion, "github.com/acme/widget")
	require.NoError(t, err)
	_, err = safeguard.ObserveRequiredProject(t.Context(), home, project.Path, expansion, listed)
	assert.True(t, service.IsCode(err, service.RegistrationChanged))
}
