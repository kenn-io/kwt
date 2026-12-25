package inspect

import (
	"testing"

	"go.kenn.io/kwt"
	"go.kenn.io/kwt/internal/cmd/cmdtest"
	"go.kenn.io/kwt/pkg/models"
)

func TestCoreEndpointSurvivesPublicProjections(t *testing.T) {
	entry := kwt.Entry{Path: "/fixture/repo", Generation: cmdtest.CoreGeneration, SessionName: "repo-main", SessionLive: true,
		WorkspaceRuntime: models.WorkspaceBackendHerdrCore, WorkspaceAddress: "t91", WorkspaceCreatedMS: 123, TmuxAttachMode: models.TmuxAttachNone}
	listed := listedWorktree(entry)
	if listed.WorkspaceRuntime != models.WorkspaceBackendHerdrCore || listed.WorkspaceAddress != "t91" || listed.WorkspaceCreatedMS != 123 || listed.TmuxAttachMode != models.TmuxAttachNone {
		t.Fatalf("public worktree projection lost Core endpoint: %+v", listed)
	}
}
