package pullrequest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	gitcmd "go.kenn.io/kit/git/cmd"
)

// fetchStallLimit is how long an import's fetch may go without reporting
// progress. It limits silence rather than duration, so a large fetch over a
// slow link can finish. Git is quiet while it negotiates, waits for a
// credential helper, and checks connectivity, so the limit leaves room for
// those steps.
const fetchStallLimit = 2 * time.Minute

var errStalled = errors.New("operation stalled")

// stopWhenStalled cancels operation once limit passes without a call to
// progress, and then returns an error matching errStalled.
func stopWhenStalled(
	ctx context.Context,
	limit time.Duration,
	operation func(ctx context.Context, progress func()) error,
) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	timer := time.AfterFunc(limit, func() { cancel(errStalled) })
	defer timer.Stop()
	err := operation(ctx, func() { timer.Reset(limit) })
	if err != nil && errors.Is(context.Cause(ctx), errStalled) {
		return errors.Join(errStalled, err)
	}
	return err
}

// runImportGit runs Kit's Git commands for an import. A fetch that stalls or
// asks for a missing branch returns a typed error without its output: Kit
// treats a recognized failure to fetch the fork's branch as optional, but an
// import cannot configure a safe push without that branch.
func runImportGit(ctx context.Context, runner gitcmd.Runner, dir string, args ...string) ([]byte, error) {
	if len(args) == 0 || args[0] != "fetch" {
		stdout, stderr, err := runner.Run(ctx, dir, nil, args...)
		if err != nil {
			return append(stdout, stderr...), err
		}
		return stdout, nil
	}
	args = slices.Insert(slices.Clone(args), 1, "--progress")
	// Git unpacks small packs without reporting progress, even when one object
	// is huge. Keeping every pack makes it report the bytes it receives.
	runner = runner.WithConfig("fetch.unpackLimit", "1")
	var output []byte
	err := stopWhenStalled(ctx, fetchStallLimit, func(ctx context.Context, progress func()) error {
		captured := progressBuffer{progress: progress}
		command := runner.Command(ctx, dir, args...)
		command.Stdout, command.Stderr = &captured, &captured
		runErr := command.Run()
		output = withoutProgress(captured.buffer.Bytes())
		return runErr
	})
	switch {
	case err == nil:
		return output, nil
	case errors.Is(err, errStalled):
		return nil, NewError(CodeNetwork,
			fmt.Sprintf("Git fetch stopped after %s without progress", fetchStallLimit), true, err)
	case bytes.Contains(bytes.ToLower(output), []byte("couldn't find remote ref")):
		return nil, NewError(CodeInaccessibleHead,
			"pull-request source branch is unavailable: "+strings.TrimSpace(string(output)), false, err)
	default:
		return output, err
	}
}

type progressBuffer struct {
	buffer   bytes.Buffer
	progress func()
}

func (b *progressBuffer) Write(p []byte) (int, error) {
	b.progress()
	return b.buffer.Write(p)
}

// withoutProgress drops the text that carriage returns overwrite in each line,
// leaving Git's messages without intermediate progress reports.
func withoutProgress(output []byte) []byte {
	lines := bytes.Split(output, []byte("\n"))
	for i, line := range lines {
		line = bytes.TrimRight(line, "\r")
		lines[i] = line[bytes.LastIndexByte(line, '\r')+1:]
	}
	return bytes.Join(lines, []byte("\n"))
}
