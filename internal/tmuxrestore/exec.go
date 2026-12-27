package tmuxrestore

import (
	"cmp"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// ExecTarget is the program a restored pane runs in place of its handoff.
type ExecTarget struct {
	// Path is the program file Argv[0] names.
	Path string
	Argv []string
	Dir  string
}

// safePath matches the kwt paths restore will type into a shell inside single
// quotes. Every listed character is literal there in sh, bash, zsh, and fish;
// letters, marks, and digits from any script are allowed, so a home directory
// in the user's language works.
var safePath = regexp.MustCompile(`^/[\p{L}\p{M}\p{N} /._+,:@=~-]+$`)

func safeKwtPath(path string) bool { return safePath.MatchString(path) }

// Claim gives a waiting launch to the pane it was typed into and marks it
// started, so it runs once. tmuxPane and serverPID come from the pane's own
// environment: a line copied into any other pane, or run again, is refused.
// A program that cannot be found is marked failed instead, so the restore
// never reports it started.
func Claim(ctx context.Context, store Store, sock Socket, entryID string, launch int, tmuxPane, serverPID string) (ExecTarget, error) {
	var target ExecTarget
	var lookupErr error
	err := store.WithLock(ctx, sock, func(f *Files) error {
		entry := f.Entry(entryID)
		if entry == nil || entry.State != StateLaunching {
			return errors.New("no restore is starting programs with this ID")
		}
		if launch < 0 || launch >= len(entry.Launches) {
			return errors.New("no such launch in this restore")
		}
		l := &entry.Launches[launch]
		if l.PaneID != tmuxPane || entry.LiveServer.PID != serverPID {
			return errors.New("this is not the restored pane")
		}
		switch {
		case l.Status == LaunchStarted:
			return errors.New("this pane's program already started")
		case l.Status != LaunchWaiting || len(l.Argv) == 0:
			return errors.New("this pane has nothing to start")
		}
		path, err := programPath(l.Argv[0], l.Dir)
		if err != nil {
			l.Status, l.Note = LaunchFailed, notStarted(err)
			lookupErr = err
			return nil
		}
		l.Status = LaunchStarted
		target = ExecTarget{Path: path, Argv: l.Argv, Dir: l.Dir}
		return nil
	})
	return target, cmp.Or(err, lookupErr)
}

// programPath finds the file name runs, as the pane's shell would from dir.
func programPath(name, dir string) (string, error) {
	if strings.ContainsRune(name, filepath.Separator) && !filepath.IsAbs(name) {
		name = filepath.Join(dir, name)
	}
	return exec.LookPath(name)
}

func notStarted(err error) string { return "program did not start: " + err.Error() }

// AdoptRecord makes pid the process in the pane's conversation record.
// Restore copies the record with the process from before the server was
// lost, so saves would drop the conversation as ended once its grace passed.
// The handoff calls this with its own PID just before it becomes the agent:
// exec keeps the PID and start time, so the record then names the running
// agent. Claude Code reports its new process in a hook as it starts, but
// Codex and agy run no hook until the person sends a message.
func AdoptRecord(ctx context.Context, tm Tmux, processes ProcessTable, pane string, pid int32, now time.Time) error {
	value, err := tm.Run(ctx, "show-options", "-p", "-v", "-t", pane, ResumeOption)
	if err != nil {
		return err
	}
	record, err := DecodeRecord(strings.TrimSuffix(value, "\n"))
	if err != nil {
		return err
	}
	info, err := processes.Lookup(ctx, pid)
	if err != nil {
		return err
	}
	record.Process = &ProcessRef{PID: pid, StartMillis: info.StartMillis}
	record.RecordedAt = now.Unix()
	encoded, err := record.Encode()
	if err != nil {
		return err
	}
	_, err = tm.Run(ctx, "set-option", "-p", "-t", pane, ResumeOption, encoded)
	return err
}

// probeLimit bounds how long supportedArgs waits for Codex.
const probeLimit = 10 * time.Second

// supportedArgs returns the target's arguments without "-a untrusted" when its
// Codex refuses that. Codex up to 0.148 needs the flag, since it does not take
// the policy from the conversation. Codex from 0.160 refuses the flag and does
// take it from there. Codex 0.149 to 0.159 refuses the flag and forgets the
// policy, so it keeps the flag and does not start: without the limit it could
// run commands of the conversation unasked. The pane asks its own Codex, since
// the PATH can name another one elsewhere.
func supportedArgs(ctx context.Context, target ExecTarget) []string {
	i := slices.Index(target.Argv, "-a")
	if i < 0 || i+1 >= len(target.Argv) || target.Argv[i+1] != "untrusted" {
		return target.Argv
	}
	ctx, cancel := context.WithTimeout(ctx, probeLimit)
	defer cancel()
	version := func(flags ...string) (string, error) {
		args := slices.Concat(target.Argv[1:agentArgsStart(target.Argv, "codex")], flags, []string{"--version"})
		probe := exec.CommandContext(ctx, target.Path, args...)
		probe.Dir = target.Dir
		output, err := probe.Output()
		return string(output), err
	}
	// Codex exits with 2 for a value it does not know. Any other failure says
	// nothing about the value, so the limit stays.
	_, err := version("-a", "untrusted")
	if exit, ok := errors.AsType[*exec.ExitError](err); !ok || exit.ExitCode() != 2 {
		return target.Argv
	}
	if output, err := version(); err != nil || !resumesApprovalPolicy(output) {
		return target.Argv
	}
	return slices.Delete(slices.Clone(target.Argv), i, i+2)
}

var codexVersion = regexp.MustCompile(`\b(\d+)\.(\d+)\.\d+`)

// resumesApprovalPolicy reports whether the Codex that printed output takes the
// approval policy from a resumed conversation, which 0.160 began to do.
func resumesApprovalPolicy(output string) bool {
	match := codexVersion.FindStringSubmatch(output)
	if match == nil {
		return false
	}
	major, _ := strconv.Atoi(match[1])
	minor, _ := strconv.Atoi(match[2])
	return major > 0 || minor >= 160
}

// Launch claims a launch and runs its program in place of this process. A
// program that cannot start is recorded as failed, so the restore does not
// report a conversation that never resumed. It returns only on failure.
func Launch(ctx context.Context, store Store, sock Socket, tm Tmux, processes ProcessTable, entryID string, launch int, tmuxPane, serverPID string) error {
	target, err := Claim(ctx, store, sock, entryID, launch, tmuxPane, serverPID)
	if err != nil {
		return err
	}
	target.Argv = supportedArgs(ctx, target)
	// A missed update leaves the old process in the record; the agent's
	// first hook then records the new one.
	_ = AdoptRecord(ctx, tm, processes, tmuxPane, int32(os.Getpid()), time.Now())
	execErr := Exec(target)
	_ = store.WithLock(ctx, sock, func(f *Files) error {
		entry := f.Entry(entryID)
		if entry == nil || launch >= len(entry.Launches) {
			return nil
		}
		if l := &entry.Launches[launch]; l.PaneID == tmuxPane && l.Status == LaunchStarted {
			l.Status, l.Note = LaunchFailed, notStarted(execErr)
		}
		return nil
	})
	return execErr
}
