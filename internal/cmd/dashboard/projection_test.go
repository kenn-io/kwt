package dashboard

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt"
	"go.kenn.io/kwt/internal/cmd/cmdtest"
	"go.kenn.io/kwt/internal/discovery"
	"go.kenn.io/kwt/pkg/models"
)

func TestCoreEndpointSurvivesDashboardProjection(t *testing.T) {
	entry := kwt.Entry{Path: "/fixture/repo", Generation: cmdtest.CoreGeneration, SessionName: "repo-main", SessionLive: true,
		WorkspaceRuntime: models.WorkspaceBackendHerdrCore, WorkspaceAddress: "t91", WorkspaceCreatedMS: 123, TmuxAttachMode: models.TmuxAttachNone}
	endpoint := dashboardInventoryEntry(entry, "/fixture/core.sock").Endpoint
	if !endpoint.IsCore() || endpoint.Address != "t91" || endpoint.CreatedMS != 123 || endpoint.WorkspaceGeneration != cmdtest.CoreGeneration {
		t.Fatalf("dashboard lost Core endpoint: %+v", endpoint)
	}
}

func TestUnreadableFieldsPropagateThroughTUIBackend(t *testing.T) {
	entry := kwt.Entry{
		Path:             "/work/blocked",
		Branch:           "blocked",
		Unreadable:       true,
		UnreadableReason: "permission denied",
	}

	dash := dashboardInventoryEntry(entry, "")
	assert.True(t, dash.Unreadable)
	assert.Equal(t, "permission denied", dash.UnreadableReason)

	statuses, warnings, err := collectTUIStatuses(t.Context(), t.TempDir(), []*discovery.GlobalWorktreeEntry{dash}, nil)
	require.NoError(t, err)
	require.Contains(t, statuses, "/work/blocked")
	assert.Equal(t, models.WorktreeStatusUnknown, statuses["/work/blocked"].Status)
	require.NotEmpty(t, warnings)
	assert.Contains(t, warnings[0], "permission denied")
}
