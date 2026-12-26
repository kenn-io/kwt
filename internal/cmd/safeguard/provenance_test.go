package safeguard

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/cmd/cmdtest"
	"go.kenn.io/kwt/internal/pullrequest"
)

func TestProtectedAncestorCheckStopsWhenCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := importedAncestor(ctx, cmdtest.NewRepo(t), []pullrequest.Provenance{{Workspace: pullrequest.Workspace{
		Path: "/worktrees/elsewhere", Generation: "0123456789abcdef0123456789abcdef",
	}}})
	require.ErrorIs(t, err, context.Canceled)
}
