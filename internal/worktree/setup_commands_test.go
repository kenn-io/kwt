package worktree

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"

	"go.kenn.io/kwt/internal/command"
)

// capturedCall records one invocation of the fake Executor.
type capturedCall struct {
	dir  string
	name string
	args []string
}

// fakeExecutor implements the Executor interface. Tests use it to assert the
// exact name/args passed through from RunSetupCommands.
type fakeExecutor struct {
	calls []capturedCall
	errs  []error
}

var _ Executor = (*fakeExecutor)(nil)

func (f *fakeExecutor) ExecuteWithOptions(_ context.Context, name string, args []string, opts *command.CommandOptions) error {
	f.calls = append(f.calls, capturedCall{dir: opts.WorkingDir, name: name, args: append([]string(nil), args...)})

	var err error
	if len(f.errs) > 0 {
		err = f.errs[0]
		f.errs = f.errs[1:]
	}
	return err
}

func setupRunIn(dir string) setupRun {
	return setupRun{dir: dir, started: func(string) {}, failed: func(string, error) {}}
}

func TestRunSetupCommands_ShellInvocation(t *testing.T) {
	exec := &fakeExecutor{
		errs: []error{nil, errors.New("fail")},
	}
	dir := t.TempDir()
	ctx := t.Context()
	cmds := []string{
		"echo \"hello world\"",
		"ln -s ~/foo bar && touch baz",
	}

	results := RunSetupCommands(ctx, exec, setupRunIn(dir), cmds)

	if len(results) != 2 {
		t.Fatalf("expected 2 results, got %d", len(results))
	}

	for i, want := range cmds {
		call := exec.calls[i]
		if call.dir != dir {
			t.Errorf("index %d: dir = %q; want %q", i, call.dir, dir)
		}
		if call.name != "sh" {
			t.Errorf("index %d: name = %q; want \"sh\"", i, call.name)
		}
		wantArgs := []string{"-c", want}
		if !reflect.DeepEqual(call.args, wantArgs) {
			t.Errorf("index %d: args = %v; want %v", i, call.args, wantArgs)
		}
	}

	if results[0].Err != nil {
		t.Errorf("results[0].Err = %v; want nil", results[0].Err)
	}
	if results[0].Command != cmds[0] {
		t.Errorf("results[0].Command = %q; want %q", results[0].Command, cmds[0])
	}
	if results[1].Err == nil {
		t.Errorf("results[1].Err = nil; want non-nil")
	}
}

func TestRunSetupCommands_SkipEmpty(t *testing.T) {
	exec := &fakeExecutor{}
	dir := t.TempDir()
	ctx := t.Context()

	results := RunSetupCommands(ctx, exec, setupRunIn(dir), []string{"", "   ", "echo hi", "\t\n"})

	if len(results) != 1 {
		t.Fatalf("expected 1 result after skipping empties, got %d", len(results))
	}
	if results[0].Command != "echo hi" {
		t.Errorf("results[0].Command = %q; want \"echo hi\"", results[0].Command)
	}
	if len(exec.calls) != 1 {
		t.Errorf("expected 1 executor call, got %d", len(exec.calls))
	}
}

func TestRunSetupCommands_IndexAlignment(t *testing.T) {
	// Each command keeps its own outcome, even when earlier ones succeeded.
	exec := &fakeExecutor{
		errs: []error{nil, errors.New("boom"), nil},
	}
	ctx := t.Context()
	results := RunSetupCommands(ctx, exec, setupRunIn("/dir"), []string{"a", "b", "c"})

	if len(results) != 3 {
		t.Fatalf("expected 3 results, got %d", len(results))
	}
	if results[0].Err != nil || results[0].Command != "a" {
		t.Errorf("result 0 = %+v; want {Command: a, Err: nil}", results[0])
	}
	if results[1].Err == nil || results[1].Command != "b" {
		t.Errorf("result 1 = %+v; want {Command: b, Err: non-nil}", results[1])
	}
	if results[2].Err != nil || results[2].Command != "c" {
		t.Errorf("result 2 = %+v; want {Command: c, Err: nil}", results[2])
	}
}

func TestRunSetupCommands_LeavesBackgroundProcessRunning(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("setup commands use a POSIX shell")
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	run := setupRunIn(t.TempDir())
	run.output = writer

	// The background process keeps the output open until the gate is written,
	// which happens only after RunSetupCommands returns.
	results := RunSetupCommands(t.Context(), command.NewStandardExecutor(), run,
		[]string{"mkfifo gate; { read line < gate; echo $line; } &"})

	if len(results) != 1 || results[0].Err != nil {
		t.Fatalf("results = %+v", results)
	}
	_ = writer.Close()
	if err := os.WriteFile(filepath.Join(run.dir, "gate"), []byte("still running\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if output, err := io.ReadAll(reader); err != nil || string(output) != "still running\n" {
		t.Fatalf("background output = %q, %v", output, err)
	}
}
