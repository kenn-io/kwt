package worktree

import (
	"context"
	"os"
	"strings"

	"go.kenn.io/kwt/internal/command"
)

// Executor is the minimal contract needed to run a setup command.
// command.NewStandardExecutor() satisfies it; tests supply fakes.
type Executor interface {
	ExecuteWithOptions(ctx context.Context, name string, args []string, opts *command.CommandOptions) error
}

// SetupResult is the outcome of running one setup command.
type SetupResult struct {
	Command string
	Err     error
}

// setupRun is where and how setup commands run. A nil env inherits kwt's.
type setupRun struct {
	dir string
	env []string
	// output receives stdout and stderr of every command; nil discards them.
	// It must be a file: commands then write to it directly, and kwt does not
	// wait for a background process that keeps it open.
	output *os.File
	// started is called just before each command runs, and failed as soon as one
	// fails.
	started func(command string)
	failed  func(command string, err error)
}

// RunSetupCommands runs each non-empty command string via `sh -c`. It returns
// one SetupResult per command actually executed (empty or whitespace-only
// commands are skipped silently).
func RunSetupCommands(ctx context.Context, executor Executor, run setupRun, commands []string) []SetupResult {
	opts := &command.CommandOptions{WorkingDir: run.dir, Environment: run.env}
	if run.output != nil {
		opts.Stdout, opts.Stderr = run.output, run.output
	}
	results := make([]SetupResult, 0, len(commands))
	for _, cmd := range commands {
		trimmed := strings.TrimSpace(cmd)
		if trimmed == "" {
			continue
		}
		run.started(trimmed)
		err := executor.ExecuteWithOptions(ctx, "sh", []string{"-c", trimmed}, opts)
		if err != nil {
			run.failed(trimmed, err)
		}
		results = append(results, SetupResult{Command: trimmed, Err: err})
	}
	return results
}
