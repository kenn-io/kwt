package tui

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/pkg/models"
)

// projectRow is a worktree row of the repository named by identity, such as
// github.com/alice/app.
func projectRow(identity, branch, path string) Row {
	parts := strings.Split(identity, "/")
	row := testRow(parts[len(parts)-1], branch, path)
	row.Entry.RepositoryInfo.Host = parts[0]
	row.Entry.RepositoryInfo.Owner = parts[1]
	row.Entry.RepositoryInfo.FullPath = identity
	row.Entry.Generation = "generation-" + branch
	row.Entry.CommitHash = "aaaaaaaa"
	return row
}

// deletionBackend deletes rows from its own inventory, refusing the paths in
// refusals.
func deletionBackend(refusals map[string]error, rows ...Row) *fakeBackend {
	backend := &fakeBackend{rows: rows}
	backend.removeWorktree = func(_ context.Context, row Row, _ bool) error {
		if err := refusals[rowPath(row)]; err != nil {
			return err
		}
		backend.rows = slices.DeleteFunc(slices.Clone(backend.rows), func(candidate Row) bool {
			return rowPath(candidate) == rowPath(row)
		})
		return nil
	}
	return backend
}

func deletionModel(t *testing.T, backend *fakeBackend) Model {
	t.Helper()
	model := currentModelWithRows(t, backend, backend.rows...)
	model.fetching = false
	model.backgroundGlobalStarted = true
	return model
}

func selectPath(t *testing.T, model Model, path string) Model {
	t.Helper()
	index, ok := indexByPathOK(model.filteredRows(), path)
	require.True(t, ok, "row %s", path)
	model.cursor = index
	return model
}

func confirmDeletePath(t *testing.T, model Model, path string) (Model, tea.Cmd) {
	t.Helper()
	model = selectPath(t, model, path)
	model, _ = updateModel(t, model, press("d"))
	return updateModel(t, model, press("y"))
}

// settle runs commands, and the commands their messages start, until none are
// left.
func settle(t *testing.T, model Model, cmds ...tea.Cmd) Model {
	t.Helper()
	for len(cmds) > 0 {
		cmd := cmds[0]
		cmds = cmds[1:]
		if cmd == nil {
			continue
		}
		msg := cmd()
		if batch, ok := msg.(tea.BatchMsg); ok {
			cmds = append(cmds, batch...)
			continue
		}
		var next tea.Cmd
		model, next = updateModel(t, model, msg)
		cmds = append(cmds, next)
	}
	return model
}

func statusText(model Model) string {
	return strings.Join(strings.Fields(stripANSI(viewContent(model))), " ")
}

func TestDeletionConfirmedDuringReloadRunsAfterIt(t *testing.T) {
	const project = "github.com/acme/widget"
	tests := []struct {
		name string
		// ask opens the question for the second row before or after the reload
		// starts.
		askFirst bool
	}{
		{name: "asked before the reload", askFirst: true},
		{name: "asked during the reload"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			backend := deletionBackend(nil,
				projectRow(project, "main", "/work/widget"),
				projectRow(project, "one", "/work/one"),
				projectRow(project, "two", "/work/two"),
			)
			model := deletionModel(t, backend)
			model, removeOne := confirmDeletePath(t, model, "/work/one")
			require.NotNil(t, removeOne)
			if tt.askFirst {
				model = selectPath(t, model, "/work/two")
				model, _ = updateModel(t, model, press("d"))
			}
			model, reload := updateModel(t, model, removeOne())
			require.NotNil(t, reload)
			if !tt.askFirst {
				model = selectPath(t, model, "/work/two")
				model, _ = updateModel(t, model, press("d"))
			}

			model, cmd := updateModel(t, model, press("y"))

			assert.Nil(t, cmd, "the deletion must wait for the reload")
			assert.Contains(t, viewContent(model), "removing…")
			assert.Equal(t, []string{"/work/one"}, backend.removeCalls)

			model = settle(t, model, reload)
			assert.Equal(t, []string{"/work/one", "/work/two"}, backend.removeCalls)
			assert.Len(t, model.rows, 1)
			assert.Contains(t, viewContent(model), "removed widget:two")
		})
	}
}

func TestDeletionConfirmedDuringReloadRefusesChangedRow(t *testing.T) {
	const project = "github.com/acme/widget"
	tests := []struct {
		name   string
		dirty  bool
		reload func(*inventoryMsg, *Row)
		want   string
	}{
		{
			name:   "new commit",
			reload: func(_ *inventoryMsg, row *Row) { row.Entry.CommitHash = "bbbbbbbb" },
			want:   "changed",
		},
		{
			name:   "replaced worktree",
			reload: func(_ *inventoryMsg, row *Row) { row.Entry.Generation = "replacement" },
			want:   "changed",
		},
		{
			name: "new uncommitted file",
			reload: func(_ *inventoryMsg, row *Row) {
				row.Status.Status = models.WorktreeStatusModified
				row.Status.GitStatus.Untracked = 1
			},
			want: "changed",
		},
		{
			name:  "another edit to a file already agreed to be discarded",
			dirty: true,
			reload: func(_ *inventoryMsg, row *Row) {
				row.Status.LastActivity = row.Status.LastActivity.Add(time.Second)
			},
			want: "changed",
		},
		{
			name:   "reload failed",
			reload: func(msg *inventoryMsg, _ *Row) { msg.err = errors.New("repository unavailable") },
			want:   "repository unavailable",
		},
		{
			name:   "reload returned old data",
			reload: func(msg *inventoryMsg, _ *Row) { msg.result.Current = false },
			want:   "not current",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			two := projectRow(project, "two", "/work/two")
			if tt.dirty {
				two.Status.Status = models.WorktreeStatusModified
				two.Status.GitStatus.Modified = 1
			}
			backend := deletionBackend(nil,
				projectRow(project, "main", "/work/widget"),
				projectRow(project, "one", "/work/one"),
				two,
			)
			model := deletionModel(t, backend)
			model, removeOne := confirmDeletePath(t, model, "/work/one")
			model, reload := updateModel(t, model, removeOne())
			model, _ = confirmDeletePath(t, model, "/work/two")

			msg, ok := reload().(inventoryMsg)
			require.True(t, ok)
			index, ok := indexByPathOK(msg.result.Rows, "/work/two")
			require.True(t, ok)
			entry, status := *two.Entry, *two.Status
			msg.result.Rows[index].Entry, msg.result.Rows[index].Status = &entry, &status
			tt.reload(&msg, &msg.result.Rows[index])
			model, next := updateModel(t, model, msg)
			model = settle(t, model, next)

			assert.Equal(t, []string{"/work/one"}, backend.removeCalls)
			assert.Contains(t, statusText(model), "widget:two was not deleted")
			assert.Contains(t, statusText(model), tt.want)
			assert.NotContains(t, viewContent(model), "removing…")
		})
	}
}

func TestWaitingDeletionSurvivesSupersededReload(t *testing.T) {
	const widget, gadget = "github.com/acme/widget", "github.com/acme/gadget"
	backend := deletionBackend(nil,
		projectRow(widget, "main", "/work/widget"),
		projectRow(widget, "one", "/work/one"),
		projectRow(widget, "two", "/work/two"),
		projectRow(gadget, "main", "/work/gadget"),
		projectRow(gadget, "three", "/work/three"),
	)
	model := deletionModel(t, backend)
	model, removeOne := confirmDeletePath(t, model, "/work/one")
	model, widgetReload := updateModel(t, model, removeOne())
	// The other project is current, so its deletion starts at once and its
	// completion discards the reload that the second deletion waits for.
	model, removeThree := confirmDeletePath(t, model, "/work/three")
	require.NotNil(t, removeThree)
	model, _ = confirmDeletePath(t, model, "/work/two")

	model = settle(t, model, removeThree, widgetReload)

	assert.Equal(t, []string{"/work/one", "/work/three", "/work/two"}, backend.removeCalls)
	assert.Len(t, model.rows, 2)
}

func TestRefusedDeletionReasonStaysUntilKeyPress(t *testing.T) {
	const project = "github.com/acme/widget"
	newModel := func(t *testing.T, refusals map[string]error) (*fakeBackend, Model) {
		t.Helper()
		backend := deletionBackend(refusals,
			projectRow(project, "main", "/work/widget"),
			projectRow(project, "one", "/work/one"),
			projectRow(project, "two", "/work/two"),
		)
		return backend, deletionModel(t, backend)
	}
	locked := map[string]error{"/work/one": errors.New("worktree is locked")}

	t.Run("later deletion succeeds", func(t *testing.T) {
		_, model := newModel(t, locked)
		model, removeOne := confirmDeletePath(t, model, "/work/one")
		model, _ = confirmDeletePath(t, model, "/work/two")
		model = settle(t, model, removeOne)

		assert.Contains(t, statusText(model), "widget:one: worktree is locked")
		model, _ = updateModel(t, model, press("j"))
		assert.NotContains(t, statusText(model), "worktree is locked")
	})

	t.Run("later deletion is refused too", func(t *testing.T) {
		_, model := newModel(t, map[string]error{
			"/work/one": errors.New("worktree is locked"),
			"/work/two": errors.New("worktree is in use"),
		})
		model, removeOne := confirmDeletePath(t, model, "/work/one")
		model, _ = confirmDeletePath(t, model, "/work/two")
		model = settle(t, model, removeOne)

		assert.Contains(t, statusText(model), "widget:one: worktree is locked")
		assert.Contains(t, statusText(model), "widget:two: worktree is in use")
	})

	t.Run("other action succeeds", func(t *testing.T) {
		_, model := newModel(t, locked)
		model, removeOne := confirmDeletePath(t, model, "/work/one")
		model = settle(t, model, removeOne)
		model, _ = updateModel(t, model, actionDoneMsg{message: "created topic"})

		assert.Contains(t, statusText(model), "widget:one: worktree is locked")
	})

	t.Run("arrives while the next question is open", func(t *testing.T) {
		_, model := newModel(t, locked)
		model, removeOne := confirmDeletePath(t, model, "/work/one")
		model = selectPath(t, model, "/work/two")
		model, _ = updateModel(t, model, press("d"))
		model = settle(t, model, removeOne)
		assert.Contains(t, statusText(model), "widget:one: worktree is locked")
		assert.Contains(t, statusText(model), "delete widget:two")

		model, removeTwo := updateModel(t, model, press("y"))
		model = settle(t, model, removeTwo)
		assert.Contains(t, statusText(model), "widget:one: worktree is locked")
	})
}

func TestStatusLineWrapsToTerminalWidth(t *testing.T) {
	path := "~/.kwt/worktrees/github.com/team/app/feature-login-page-with-a-long-name"
	rows := make([]Row, 0, 20)
	for _, branch := range strings.Split("abcdefghijklmnopqrst", "") {
		rows = append(rows, testRow("app", branch, "/w/app/"+branch))
	}
	model := NewModel(&fakeBackend{}, "/worktrees")
	model, _ = updateModel(t, model, tea.WindowSizeMsg{Width: 80, Height: 20})
	model, _ = updateModel(t, model, rowsMsg{rows: rows})
	model, _ = updateModel(t, model, actionDoneMsg{err: errors.New(
		"worktree " + path + " is locked: on a portable drive; run git worktree unlock " + path + " first",
	)})

	content := stripANSI(viewContent(model))
	lines := strings.Split(content, "\n")
	start := lineIndexContaining(lines, "is locked")
	require.Positive(t, start)
	for _, line := range lines[start-1:] {
		assert.LessOrEqual(t, visibleWidth(line), 80, line)
	}
	assert.Contains(t, statusText(model), "is locked: on a portable drive; run git worktree unlock")
	assert.Contains(t, content, "first")
	assert.LessOrEqual(t, len(lines), 20, "the wrapped error must not push the footer off-screen")
}

func TestSameNamedRepositoriesShowTheirOwner(t *testing.T) {
	render := func(t *testing.T, width int, rows ...Row) Model {
		t.Helper()
		model := NewModel(&fakeBackend{}, "/worktrees")
		model, _ = updateModel(t, model, tea.WindowSizeMsg{Width: width, Height: 30})
		model, _ = updateModel(t, model, rowsMsg{rows: rows})
		return model
	}

	t.Run("rows, header and delete question", func(t *testing.T) {
		model := render(t, 80,
			projectRow("github.com/alice/app", "one", "/w/alice/app/one"),
			projectRow("github.com/bob/app", "one", "/w/bob/app/one"),
			projectRow("github.com/bob/tool", "one", "/w/bob/tool/one"),
		)
		lines := strings.Split(stripANSI(viewContent(model)), "\n")
		assert.NotEmpty(t, findLineContaining(lines, "alice/app"))
		assert.NotEmpty(t, findLineContaining(lines, "bob/app"))
		assert.NotContains(t, viewContent(model), "bob/tool ", "a unique name stays short")
		assert.Contains(t, lines[0], "3 repos")

		model = selectPath(t, model, "/w/bob/app/one")
		model, _ = updateModel(t, model, press("d"))
		assert.Contains(t, statusText(model), "delete bob/app:one and stop")
	})

	t.Run("deletion result names the owner after the other repository's twin is gone", func(t *testing.T) {
		backend := deletionBackend(nil,
			projectRow("github.com/alice/app", "one", "/w/alice/app/one"),
			projectRow("github.com/bob/app", "one", "/w/bob/app/one"),
		)
		model := deletionModel(t, backend)
		model, remove := confirmDeletePath(t, model, "/w/bob/app/one")
		model, _ = updateModel(t, model, remove())
		assert.Contains(t, statusText(model), "removed bob/app:one")
	})

	t.Run("same owner on two hosts", func(t *testing.T) {
		model := render(t, 120,
			projectRow("github.com/al/app", "one", "/w/hub/one"),
			projectRow("gitlab.com/al/app", "one", "/w/lab/one"),
		)
		model = selectPath(t, model, "/w/lab/one")
		model, _ = updateModel(t, model, press("d"))
		assert.Contains(t, statusText(model), "delete gitlab.com/al/app:one")
	})

	t.Run("long owners stay distinct in a narrow table", func(t *testing.T) {
		model := render(t, 80,
			projectRow("github.com/organization-a/app", "one", "/w/a/one"),
			projectRow("github.com/organization-b/app", "one", "/w/b/one"),
		)
		lines := strings.Split(stripANSI(viewContent(model)), "\n")
		row := findLineContaining(lines, "organization-b/app")
		require.NotEmpty(t, row)
		assert.LessOrEqual(t, visibleWidth(row), 80)
	})
}

func TestQuitAsksWhileWorkIsRunning(t *testing.T) {
	const project = "github.com/acme/widget"
	oldValidate := validateShellDirectory
	validateShellDirectory = func(string) error { return nil }
	t.Cleanup(func() { validateShellDirectory = oldValidate })

	busyModel := func(t *testing.T) (Model, tea.Cmd) {
		t.Helper()
		backend := deletionBackend(nil,
			projectRow(project, "main", "/work/widget"),
			projectRow(project, "one", "/work/one"),
			projectRow(project, "two", "/work/two"),
		)
		backend.createPath = "/work/fresh"
		model := deletionModel(t, backend)
		model = selectPath(t, model, "/work/widget")
		model, _ = updateModel(t, model, press("n"))
		model, _ = updateModel(t, model, paste("fresh"))
		model, create := updateModel(t, model, press("enter"))
		require.NotNil(t, create)
		model, remove := confirmDeletePath(t, model, "/work/one")
		model, _ = confirmDeletePath(t, model, "/work/two")
		model = selectPath(t, model, "/work/widget")
		return model, tea.Batch(create, remove)
	}

	ctrlC := tea.KeyPressMsg(tea.Key{Code: 'c', Mod: tea.ModCtrl})
	tests := []struct {
		name    string
		keys    []tea.Msg
		handoff HandoffKind
	}{
		{name: "q", keys: []tea.Msg{press("q")}},
		{name: "ctrl+c", keys: []tea.Msg{ctrlC}},
		{name: "ctrl+c in the project switcher", keys: []tea.Msg{press("P"), ctrlC}},
		{name: "ctrl+c in the branch picker", keys: []tea.Msg{press("b"), ctrlC}},
		{name: "attach", keys: []tea.Msg{press("enter")}, handoff: HandoffAttach},
		{name: "shell", keys: []tea.Msg{press("c")}, handoff: HandoffShell},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			model, _ := busyModel(t)
			var cmd tea.Cmd
			for _, msg := range tt.keys {
				model, cmd = updateModel(t, model, msg)
			}

			require.Nil(t, cmd, "must not quit yet")
			assert.Contains(t, statusText(model), "deleting widget:one, widget:two")
			assert.Contains(t, statusText(model), "creating widget:fresh")

			stayed, cmd := updateModel(t, model, press("n"))
			assert.Nil(t, cmd)
			assert.Equal(t, HandoffNone, stayed.Handoff().Kind)
			assert.NotContains(t, statusText(stayed), "[y/N]")

			left, cmd := updateModel(t, model, press("y"))
			require.NotNil(t, cmd)
			assert.IsType(t, tea.QuitMsg{}, cmd())
			assert.Equal(t, tt.handoff, left.Handoff().Kind)
		})
	}

	t.Run("quits at once when the work is done", func(t *testing.T) {
		model, work := busyModel(t)
		model = settle(t, model, work)
		_, cmd := updateModel(t, model, press("q"))
		require.NotNil(t, cmd)
		assert.IsType(t, tea.QuitMsg{}, cmd())
	})

	t.Run("work finishes while the question is open", func(t *testing.T) {
		model, work := busyModel(t)
		model, _ = updateModel(t, model, press("q"))
		model = settle(t, model, work)
		assert.NotContains(t, statusText(model), "still")
		assert.Contains(t, statusText(model), "[y/N]")
	})
}
