package workspace

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"go.kenn.io/kwt/internal/tmux"
	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/pkg/models"
	"go.kenn.io/kwt/service"
)

// OpenWithoutDirectory returns the running session of a directory workspace
// whose folder is gone, or nil when the folder is there. live returns the
// verified session, or nil when none runs. The caller must attach to the
// result without establishing it, because that could start a new session,
// which has no folder to run in.
func OpenWithoutDirectory(
	path string,
	live func() (*Endpoint, error),
) (*Endpoint, error) {
	info, err := os.Stat(path)
	if err == nil && info.IsDir() {
		return nil, nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("inspect directory workspace folder: %w", err)
	}
	endpoint, liveErr := live()
	if endpoint != nil || liveErr != nil {
		return endpoint, liveErr
	}
	return nil, service.NewError(service.NotFound,
		fmt.Sprintf("directory workspace folder %s is missing", path), false, nil, err)
}

type Runner interface {
	EstablishWithGeneration(context.Context, string, string, string, models.Layout) (Endpoint, error)
	EstablishExpectedWithGeneration(context.Context, string, string, string, string, models.Layout) (Endpoint, error)
	EstablishDirectory(context.Context, string, string, string, string, models.Layout) (Endpoint, error)
	Attach(context.Context, Endpoint) error
}

func DiagnosticReporter(writer io.Writer) func(error) {
	if writer == nil {
		writer = os.Stderr
	}
	return func(err error) {
		_, _ = fmt.Fprintf(writer, "warning: %v\n", err)
	}
}

// NewConfigured runs workspaces on the configured backend.
func NewConfigured(cfg *models.Config, names []string, stderr io.Writer) *Sessions {
	return New(cfg, tmux.WorkspaceSessionsOptions{
		StripNames:       names,
		ReportDiagnostic: DiagnosticReporter(stderr),
		ScratchHome:      utils.KWTHome(),
	})
}
