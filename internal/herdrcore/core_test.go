package herdrcore

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	hc "go.kenn.io/kwt/herdrcore"
)

const testGeneration = "0123456789abcdef0123456789abcdef"

func testWorkspace(t *testing.T) Workspace {
	return Workspace{Directory: filepath.Join(t.TempDir(), "repo"), Generation: testGeneration, Identifier: "kwt-wt-repo-main", Command: "claude"}
}

func TestCoreDeadlineIncludesStalledList(t *testing.T) {
	fake := StartFakeCore(t)
	core := NewCore(fake.Socket(), nil)
	core.operationTimeout = 250 * time.Millisecond
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	fake.BeforeList(func(int) { <-ctx.Done() })

	_, err := core.List(ctx)
	if fake.Calls("terminal.list") != 1 || !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		t.Fatalf("expected Core to time out a pending list before the caller's deadline, got %v (caller: %v)", err, ctx.Err())
	}
}

func TestEstablishLaunchesOnceAndReopensLiveTerminal(t *testing.T) {
	fake := StartFakeCore(t)
	core := NewCore(fake.Socket(), []string{"CUSTOM_TOKEN"})
	w := testWorkspace(t)
	first, err := core.Establish(t.Context(), w, "")
	if err != nil {
		t.Fatal(err)
	}
	second, err := core.Establish(t.Context(), w, "")
	if err != nil {
		t.Fatal(err)
	}
	if first.Address != second.Address || fake.Calls("terminal.run") != 1 || !slices.Equal(fake.Sent(), []string{"claude"}) {
		t.Fatalf("reopen relaunched or resent: %s %s runs=%d sent=%q", first.Address, second.Address, fake.Calls("terminal.run"), fake.Sent())
	}
	stored := fake.Terminals()[0]
	executable, _ := os.Executable()
	if stored.Argv[0] != executable || !slices.Equal(stored.Argv[1:4], []string{"herdr", "_run-command", "--workspace"}) || !slices.Contains(stored.Argv, "CUSTOM_TOKEN") {
		t.Fatalf("workspace bypassed the credential helper: %q", stored.Argv)
	}
	if stored.Directory != w.Directory || stored.Identifier() != w.Identifier || stored.WorkspaceGeneration() != testGeneration {
		t.Fatalf("workspace identity not recorded: %+v", stored)
	}
}

func TestEstablishAfterExitStartsNewTerminal(t *testing.T) {
	fake := StartFakeCore(t)
	core := NewCore(fake.Socket(), nil)
	w := testWorkspace(t)
	first, err := core.Establish(t.Context(), w, "")
	if err != nil {
		t.Fatal(err)
	}
	fake.Finish(first.Address)
	second, err := core.Establish(t.Context(), w, "")
	if err != nil || second.Address == first.Address {
		t.Fatalf("finished history blocked reopen: %v %v", second, err)
	}
}

// Upgrading kwt to a new path or adding a credential name must not strand an
// ordinary workspace that is already running.
func TestOrdinaryWorkspaceSurvivesHelperAndPolicyChanges(t *testing.T) {
	fake := StartFakeCore(t)
	w := testWorkspace(t)
	running, err := NewCore(fake.Socket(), nil).Establish(t.Context(), w, "")
	if err != nil {
		t.Fatal(err)
	}
	fake.Update(running.Address, func(t *Terminal) { t.Argv[0] = "/old/release/kwt" })
	reopened, err := NewCore(fake.Socket(), []string{"NEW_TOKEN"}).Establish(t.Context(), w, "")
	if err != nil || reopened.Address != running.Address {
		t.Fatalf("existing workspace rejected after upgrade: %v %v", reopened, err)
	}
}

func TestProtectedWorkspaceRequiresCurrentCredentialHelper(t *testing.T) {
	w := Workspace{Directory: filepath.Join(t.TempDir(), "pr"), Generation: testGeneration, Identifier: "kwt-pr", Protected: true}
	for _, change := range []string{"new credential", "keep", "not the helper"} {
		t.Run(change, func(t *testing.T) {
			fake := StartFakeCore(t)
			running, err := NewCore(fake.Socket(), nil).Establish(t.Context(), w, "")
			if err != nil {
				t.Fatal(err)
			}
			names := []string(nil)
			switch change {
			case "new credential":
				names = []string{"NEW_TOKEN"}
			case "keep":
				fake.Update(running.Address, func(t *Terminal) { t.Keep = true })
			case "not the helper":
				fake.Update(running.Address, func(t *Terminal) { t.Argv = []string{"/bin/zsh", "-l"} })
			}
			if _, err := NewCore(fake.Socket(), names).Establish(t.Context(), w, ""); err == nil {
				t.Fatal("protected workspace accepted without current credential policy")
			}
			if fake.Calls("terminal.run") != 1 {
				t.Fatal("rejected protected workspace was replaced")
			}
		})
	}
}

// A protected terminal that no longer meets the credential policy must stay
// stoppable, or the user could not clear it.
func TestStaleProtectedWorkspaceCanBeStoppedButNotAttached(t *testing.T) {
	fake := StartFakeCore(t)
	w := Workspace{Directory: filepath.Join(t.TempDir(), "pr"), Generation: testGeneration, Identifier: "kwt-pr", Protected: true}
	running, err := NewCore(fake.Socket(), nil).Establish(t.Context(), w, "")
	if err != nil {
		t.Fatal(err)
	}
	stricter := NewCore(fake.Socket(), []string{"NEW_TOKEN"})
	if _, err := stricter.PrepareAttach(t.Context(), w, running.Address, running.CreatedMS); err == nil {
		t.Fatal("attached to a protected workspace without the current credential policy")
	}
	if err := stricter.Stop(t.Context(), w, running.Address, running.CreatedMS); err != nil || fake.Calls("terminal.kill") != 1 {
		t.Fatalf("stale protected workspace could not be stopped: %v", err)
	}
}

func TestProtectedRequestRefusesOrdinaryTerminal(t *testing.T) {
	fake := StartFakeCore(t)
	core := NewCore(fake.Socket(), nil)
	w := testWorkspace(t)
	w.Command = ""
	if _, err := core.Establish(t.Context(), w, ""); err != nil {
		t.Fatal(err)
	}
	w.Protected = true
	if _, err := core.Establish(t.Context(), w, ""); !errors.Is(err, ErrIdentityChanged) {
		t.Fatalf("protected request adopted an ordinary shell: %v", err)
	}
}

// A failed command delivery leaves an ordinary shell, never a wedged record.
func TestUncertainCommandDeliveryIsNotRepeated(t *testing.T) {
	fake := StartFakeCore(t)
	core := NewCore(fake.Socket(), nil)
	w := testWorkspace(t)
	fake.Fail("terminal.send", &RPCError{Message: "connection lost", Kind: "unavailable"})
	if _, err := core.Establish(t.Context(), w, ""); err == nil {
		t.Fatal("uncertain delivery reported success")
	}
	fake.Fail("terminal.send", nil)
	reopened, err := core.Establish(t.Context(), w, "")
	if err != nil || reopened == nil {
		t.Fatalf("shell after uncertain delivery cannot be reopened: %v", err)
	}
	if fake.Calls("terminal.run") != 1 || fake.Calls("terminal.send") != 1 {
		t.Fatalf("uncertain mutation retried: runs=%d sends=%d", fake.Calls("terminal.run"), fake.Calls("terminal.send"))
	}
}

func TestUncertainLaunchIsNotRetried(t *testing.T) {
	fake := StartFakeCore(t)
	fake.Fail("terminal.run", &RPCError{Message: "spawn failed", Kind: "spawn_failed", Hint: "check the shell"})
	_, err := NewCore(fake.Socket(), nil).Establish(t.Context(), testWorkspace(t), "")
	if err == nil || fake.Calls("terminal.run") != 1 {
		t.Fatalf("launch failure: %v runs=%d", err, fake.Calls("terminal.run"))
	}
	if !hc.IsKind(err, "spawn_failed") || !strings.Contains(err.Error(), "check the shell") {
		t.Fatalf("Core's error was not surfaced: %v", err)
	}
}

func TestEstablishRefusesNameHeldByUnownedTerminal(t *testing.T) {
	fake := StartFakeCore(t)
	w := testWorkspace(t)
	fake.Add(Terminal{Name: w.name(), Labels: map[string]string{labelManaged: "true"}})
	if _, err := NewCore(fake.Socket(), nil).Establish(t.Context(), w, ""); err == nil {
		t.Fatal("adopted a terminal kwt does not own")
	}
}

func TestEstablishExpectedSessionMismatchDoesNotLaunch(t *testing.T) {
	fake := StartFakeCore(t)
	_, err := NewCore(fake.Socket(), nil).Establish(t.Context(), testWorkspace(t), "kwt-wt-repo-old-branch")
	if !errors.Is(err, ErrIdentityChanged) || fake.Calls("terminal.run") != 0 {
		t.Fatalf("mismatch: %v runs=%d", err, fake.Calls("terminal.run"))
	}
}

func TestGenerationWorkspaceSurvivesMove(t *testing.T) {
	fake := StartFakeCore(t)
	core := NewCore(fake.Socket(), nil)
	w := testWorkspace(t)
	first, err := core.Establish(t.Context(), w, "")
	if err != nil {
		t.Fatal(err)
	}
	w.Directory = filepath.Join(filepath.Dir(w.Directory), "moved")
	moved, err := core.Establish(t.Context(), w, "")
	if err != nil || moved.Address != first.Address {
		t.Fatalf("move lost the workspace: %v %v", moved, err)
	}
}

func TestUnreachableCoreIsReportedWithoutStartingIt(t *testing.T) {
	fake := StartFakeCore(t)
	fake.Stop()
	_, err := NewCore(fake.Socket(), nil).Establish(t.Context(), testWorkspace(t), "")
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("unreachable Core: %v", err)
	}
}

func TestSelectTreatsPendingSpawnAsUncertain(t *testing.T) {
	fake := StartFakeCore(t)
	core := NewCore(fake.Socket(), nil)
	w := testWorkspace(t)
	fake.Add(Terminal{State: "finished", Reason: "spawn_pending", Labels: map[string]string{labelManaged: "true", labelContext: ContextWorkspace, labelWorkspaceKey: w.Key()}})
	if _, err := core.Establish(t.Context(), w, ""); err == nil || fake.Calls("terminal.run") != 0 {
		t.Fatalf("pending spawn replaced: %v", err)
	}
}

func TestCurrentDetectsReplacementAndRemoval(t *testing.T) {
	fake := StartFakeCore(t)
	core := NewCore(fake.Socket(), nil)
	w := testWorkspace(t)
	terminal, err := core.Establish(t.Context(), w, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := core.Current(t.Context(), w, terminal.Address, terminal.CreatedMS+1); !errors.Is(err, ErrIdentityChanged) {
		t.Fatalf("replacement: %v", err)
	}
	fake.Finish(terminal.Address)
	if err := core.RemoveFinished(t.Context(), *terminal); err != nil {
		t.Fatal(err)
	}
	if _, err := core.Current(t.Context(), w, terminal.Address, terminal.CreatedMS); !errors.Is(err, ErrNotLive) {
		t.Fatalf("removal: %v", err)
	}
}

func TestStopEndsTerminalAndKeepsHistory(t *testing.T) {
	fake := StartFakeCore(t)
	core := NewCore(fake.Socket(), nil)
	w := testWorkspace(t)
	terminal, err := core.Establish(t.Context(), w, "")
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := core.Stop(t.Context(), w, terminal.Address, terminal.CreatedMS); err != nil {
			t.Fatal(err)
		}
	}
	if stored := fake.Terminals(); len(stored) != 1 || !stored[0].Finished() || fake.Calls("terminal.kill") != 1 {
		t.Fatalf("stop: %+v kills=%d", stored, fake.Calls("terminal.kill"))
	}
}

func TestRemoveFinishedLeavesRestartedTerminal(t *testing.T) {
	fake := StartFakeCore(t)
	core := NewCore(fake.Socket(), nil)
	live := fake.Add(Terminal{Labels: map[string]string{labelManaged: "true"}})
	if err := core.RemoveFinished(t.Context(), live); err == nil || len(fake.Terminals()) != 1 {
		t.Fatalf("removed a running terminal: %v", err)
	}
	if err := core.RemoveFinished(t.Context(), Terminal{Address: "t404"}); err != nil {
		t.Fatalf("already removed record: %v", err)
	}
}

func TestListSkipsRemoteAndUnmanagedTerminals(t *testing.T) {
	fake := StartFakeCore(t)
	local := fake.Add(Terminal{Labels: map[string]string{labelManaged: "true"}})
	fake.Add(Terminal{Address: "work/t3", Labels: map[string]string{labelManaged: "true"}})
	fake.Add(Terminal{})
	terminals, err := NewCore(fake.Socket(), nil).List(t.Context())
	if err != nil || len(terminals) != 1 || terminals[0].Address != local.Address {
		t.Fatalf("list %+v: %v", terminals, err)
	}
}
