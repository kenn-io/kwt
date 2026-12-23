package tmuxrestore

import (
	"context"
	"fmt"
	"slices"
	"time"
)

// goneGrace is how long a save waits, after first finding an agent process
// gone, before it drops the conversation. A shutdown kills the tmux server
// within this window, so a conversation interrupted by a reboot survives.
const goneGrace = 10 * time.Second

// SaveDeps are the inputs to Save.
type SaveDeps struct {
	Tmux       Tmux
	Store      Store
	Processes  ProcessTable
	Protection Protection
	// ClaudeDir is Claude Code's directory, where a save reads which
	// conversation a Claude process without a record runs. Empty skips that.
	ClaudeDir string
	Now       func() time.Time
	// MinInterval, when set, makes a save leave alone a snapshot of the
	// running server that is younger than this. A lost or replaced server is
	// still noticed.
	MinInterval time.Duration
	// Pane and Activity, when Pane is set, are a hook's pane and the
	// activity its agent recorded there. A save goes ahead despite
	// MinInterval when the snapshot holds another activity for the pane, so
	// a restore never reads a turn as working after it stopped for the
	// person, or the reverse.
	Pane     string
	Activity *Activity
}

// SaveResult reports what a save found and did.
type SaveResult struct {
	Server   ServerState
	Promoted bool
}

// Save records the socket's current server. When the server that produced
// the last snapshot is gone, its sessions become restorable. A probe that
// fails leaves every file as it was. The server is read under the socket's
// lock, so saves that overlap publish in the order they read and none can
// replace a newer view with an older one.
func Save(ctx context.Context, deps SaveDeps) (SaveResult, error) {
	now := time.Now
	if deps.Now != nil {
		now = deps.Now
	}
	protected := loadProtection(ctx, deps.Protection)
	var result SaveResult
	err := deps.Store.WithLock(ctx, deps.Tmux.Socket, func(f *Files) error {
		state, server, err := deps.Tmux.Probe(ctx)
		result.Server = state
		if err != nil {
			return err
		}
		if state == ServerAbsent {
			if f.Live != nil {
				f.Promote()
				result.Promoted = true
			}
			f.Release(ServerID{})
			return nil
		}
		if protected.failed {
			// A snapshot taken now would have to leave out every workspace
			// session and conversation; the last good one is worth more.
			return fmt.Errorf("snapshot left as it was: %w", protected.err)
		}
		if f.Live != nil && f.Live.Server == server &&
			(deps.Pane == "" || sameActivity(f.Live.activityOf(deps.Pane), deps.Activity)) {
			if age := now().UnixMilli() - f.Live.SavedAt; age >= 0 && age < deps.MinInterval.Milliseconds() {
				return nil
			}
		}

		readAt := now().UnixMilli()
		snap, err := ReadSnapshot(ctx, deps.Tmux)
		if err != nil {
			result.Server = ServerUnknown
			return err
		}
		protected.apply(ctx, &snap)
		if f.Live != nil && f.Live.Server != snap.Server {
			f.Promote()
			result.Promoted = true
		}
		f.Release(snap.Server)
		f.Settle(&snap, readAt)
		var previous map[string]int64
		if f.Live != nil {
			previous = f.Live.Gone
			if f.Live.Server == snap.Server {
				carryDiscovered(&snap, f.Live)
				carryActivity(&snap, f.Live)
			}
		}
		discover(ctx, &snap, deps.Processes, deps.ClaudeDir, now())
		// Discovery can add a conversation to a pane that was cleared above.
		protected.apply(ctx, &snap)
		reconcile(ctx, &snap, previous, deps.Processes, now())
		snap.dropFinished()
		recordGenerations(ctx, &snap, f.Live)
		snap.SavedAt = now().UnixMilli()
		f.Live = &snap
		return nil
	})
	return result, err
}

// dropFinished leaves out sessions that remain-on-exit keeps after every
// command in them ended, because a restore would open an empty shell. A pane
// whose conversation reconcile still holds is not finished.
func (s *Snapshot) dropFinished() {
	s.Sessions = slices.DeleteFunc(s.Sessions, func(session Session) bool {
		return !slices.ContainsFunc(session.Windows, func(ref WindowRef) bool {
			return slices.ContainsFunc(s.Windows[ref.Key].Panes, func(p Pane) bool {
				return !p.Dead || p.Resume != nil
			})
		})
	})
}

// carryDiscovered keeps the conversations earlier saves read from running
// agents. No pane option holds them, so without this an agent that exits
// while tmux shuts down would lose its conversation at the next save;
// reconcile drops it only after the same grace a hook record gets. A
// discovered record in a pane option was written at restore, so the earlier
// save's record replaces it unless the restore's handoff recorded the
// resumed agent after that save read the pane.
func carryDiscovered(snap *Snapshot, earlier *Snapshot) {
	// Pane IDs are unique on a server, so a pane moved to another window,
	// as by break-pane or join-pane, keeps its conversation.
	discovered := map[string]*Record{}
	for _, window := range earlier.Windows {
		for _, was := range window.Panes {
			if was.Resume != nil && was.Resume.Discovered {
				discovered[was.ID] = was.Resume
			}
		}
	}
	for key, window := range snap.Windows {
		for i := range window.Panes {
			pane := &window.Panes[i]
			if pane.Resume != nil && !pane.Resume.Discovered {
				continue
			}
			was := discovered[pane.ID]
			if was == nil || pane.endedOnPurpose(was) {
				continue
			}
			if pane.Resume == nil || was.RecordedAt >= pane.Resume.RecordedAt {
				pane.Resume = was
			}
		}
		snap.Windows[key] = window
	}
}

// reconcile drops conversations whose agent exited while tmux kept running.
// The first save that finds the process gone only notes the time; a later
// save at least goneGrace after that drops the conversation.
func reconcile(ctx context.Context, snap *Snapshot, previous map[string]int64, table ProcessTable, now time.Time) {
	snap.Gone = map[string]int64{}
	for key, window := range snap.Windows {
		for i := range window.Panes {
			pane := &window.Panes[i]
			if pane.Resume == nil || table == nil {
				continue
			}
			goneKey := pane.ID + "\x00" + pane.Resume.ConversationID
			if CheckLiveness(ctx, table, pane.Resume.Process) != LivenessGone {
				continue
			}
			since, seen := previous[goneKey]
			if !seen {
				since = now.Unix()
			}
			snap.Gone[goneKey] = since
			if now.Unix()-since >= int64(goneGrace/time.Second) {
				pane.Resume = nil
			}
		}
		snap.Windows[key] = window
	}
	if len(snap.Gone) == 0 {
		snap.Gone = nil
	}
}

// carryActivity keeps the activity an earlier save read for a pane whose
// agent's end hook has since cleared it. A shutdown can end an agent before
// it stops tmux, and any save in between, such as another pane's hook, would
// otherwise forget the turn the shutdown cut short. Only the same
// conversation in the same process keeps it: a deliberate end drops the
// record, and a new conversation or process starts over.
func carryActivity(snap *Snapshot, earlier *Snapshot) {
	was := map[string]Pane{}
	for _, window := range earlier.Windows {
		for _, pane := range window.Panes {
			if pane.Activity != nil && pane.Resume != nil {
				was[pane.ID] = pane
			}
		}
	}
	for key, window := range snap.Windows {
		for i := range window.Panes {
			pane := &window.Panes[i]
			prev, ok := was[pane.ID]
			if !ok || pane.Activity != nil || !sameAgentProcess(pane.Resume, prev.Resume) {
				continue
			}
			pane.Activity = prev.Activity
		}
		snap.Windows[key] = window
	}
}

// sameAgentProcess reports whether both records name the same conversation
// in the same agent process.
func sameAgentProcess(a, b *Record) bool {
	if a == nil || b == nil || a.Process == nil || b.Process == nil {
		return false
	}
	return a.Agent == b.Agent && a.ConversationID == b.ConversationID && *a.Process == *b.Process
}

// activityOf returns the activity the snapshot saved for the pane, or nil.
func (s *Snapshot) activityOf(pane string) *Activity {
	for _, window := range s.Windows {
		for _, p := range window.Panes {
			if p.ID == pane {
				return p.Activity
			}
		}
	}
	return nil
}

func sameActivity(a, b *Activity) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}
