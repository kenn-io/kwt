package cmd

import (
	"fmt"
	"io"
	"os"

	"go.kenn.io/kwt/internal/tmux"
	workspaceRuntime "go.kenn.io/kwt/internal/workspace"
	"go.kenn.io/kwt/pkg/models"
)

func tmuxDiagnosticReporter(writer io.Writer) func(error) {
	if writer == nil {
		writer = os.Stderr
	}
	return func(err error) {
		_, _ = fmt.Fprintf(writer, "warning: %v\n", err)
	}
}

// newConfiguredWorkspaceSessions runs workspaces on the configured backend.
func newConfiguredWorkspaceSessions(cfg *models.Config, names []string, stderr io.Writer) *workspaceRuntime.Sessions {
	return workspaceRuntime.New(cfg, tmux.WorkspaceSessionsOptions{StripNames: names, ReportDiagnostic: tmuxDiagnosticReporter(stderr)})
}
