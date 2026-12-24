package sessions

import (
	"bytes"
	"errors"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kwttmux "go.kenn.io/kwt/internal/tmux"
	"go.kenn.io/kwt/internal/tmuxrestore"
)

func TestKillingASessionForgetsItOnlyWhenTheKillSucceeds(t *testing.T) {
	for name, killErr := range map[string]error{"killed": nil, "kill failed": errors.New("tmux failed")} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("KWT_HOME", t.TempDir())
			store, err := tmuxrestore.DefaultStore()
			require.NoError(t, err)
			socket, err := tmuxrestore.ServerSocket("kwt")
			require.NoError(t, err)
			require.NoError(t, store.WithLock(t.Context(), socket, func(f *tmuxrestore.Files) error {
				f.Live = &tmuxrestore.Snapshot{
					Socket: socket, Server: tmuxrestore.ServerID{PID: "7"},
					Sessions: []tmuxrestore.Session{{ID: "$1", Created: "100"}, {ID: "$2", Created: "100"}},
				}
				return nil
			}))

			err = tmuxrestore.KillAndForget(t.Context(), "kwt",
				func() (kwttmux.SessionInstance, error) {
					return kwttmux.SessionInstance{ServerPID: "7", SessionID: "$1", Created: "100"}, nil
				},
				func() error { return killErr },
				func(err error) { assert.NoError(t, err) },
			)

			require.ErrorIs(t, err, killErr)
			want := []string{"$2"}
			if killErr != nil {
				want = []string{"$1", "$2"}
			}
			var saved []string
			require.NoError(t, store.WithLock(t.Context(), socket, func(f *tmuxrestore.Files) error {
				for _, session := range f.Live.Sessions {
					saved = append(saved, session.ID)
				}
				return nil
			}))
			assert.Equal(t, want, saved)
		})
	}
}

func TestRestoreReportTextSaysWhatHappenedInEachPane(t *testing.T) {
	cmd := &cobra.Command{}
	var out bytes.Buffer
	cmd.SetOut(&out)

	require.NoError(t, printRestoreReports(cmd, []tmuxrestore.EntryReport{
		{ID: "e1", Session: "done", Outcome: tmuxrestore.OutcomeRestored, Reason: tmuxrestore.ReasonAlreadyRestored},
		{ID: "e2", Session: "work", Outcome: tmuxrestore.OutcomePartial, Panes: []tmuxrestore.PaneReport{
			{Window: 0, Pane: 0, Status: tmuxrestore.LaunchNone, Note: "directory missing"},
			{Window: 0, Pane: 1, Agent: "claude", Status: tmuxrestore.LaunchNone, Note: "conversation not found"},
			{Window: 1, Pane: 0, Agent: "codex", Status: tmuxrestore.LaunchWaiting},
		}},
	}))

	assert.Equal(t, `done: already restored
work: partially restored
  window 0 pane 0: not started (directory missing)
  window 0 pane 1: claude not started (conversation not found)
  window 1 pane 0: codex waiting
`, out.String())
}
