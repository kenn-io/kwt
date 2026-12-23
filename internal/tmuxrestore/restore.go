package tmuxrestore

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	kwttmux "go.kenn.io/kwt/internal/tmux"
)

// Restore outcomes.
const (
	OutcomeRestored = "restored"
	// OutcomePartial: the session is back, but a pane is still waiting to
	// claim its launch or its launch failed.
	OutcomePartial  = "partially restored"
	OutcomeSkipped  = "skipped"
	OutcomeFailed   = "failed"
	OutcomeNotFound = "not found"
)

// ReasonAlreadyRestored is the reason on an entry whose restored session is
// still live.
const ReasonAlreadyRestored = "already restored"

// outcomeWorktree marks a worktree entry Restore opens through kwt after it
// releases the socket's lock. No report leaves Restore with it.
const outcomeWorktree = "worktree"

const claimPoll = 50 * time.Millisecond

// cleanupWait bounds removing a failed build, which runs after cancellation.
const cleanupWait = 10 * time.Second

// ErrWorktreeChanged reports that a saved worktree session no longer matches
// its worktree: the path holds a different checkout or none, or kwt would
// open it on another tmux server.
var ErrWorktreeChanged = errors.New("worktree changed")

// RestoreDeps are the inputs to Restore.
type RestoreDeps struct {
	Store Store
	// Executable is tmux.
	Executable string
	// Kwt is the absolute kwt path typed into panes for the launch handoff.
	Kwt string
	// Agents maps agent names to their configured commands.
	Agents     map[string]string
	Home       string
	Getenv     func(string) string
	Protection Protection
	// StripNames are configured credential variables kept out of a tmux
	// server restore starts.
	StripNames []string
	// Continue resumes each conversation its server's loss cut short with
	// ContinuePrompt, so the agent picks the turn back up.
	Continue bool
	// ClaimWait is how long Restore waits for panes to claim launches
	// before it reports them as still waiting.
	ClaimWait time.Duration
	Now       func() time.Time
	// Workspace opens a saved worktree session through kwt's worktree open
	// path, offering restore to it in place of the layout preset. It returns
	// ErrWorktreeChanged when the worktree no longer matches the entry. When
	// nil, Restore skips worktree sessions.
	Workspace func(ctx context.Context, entry Entry, restore kwttmux.SkeletonRestorer) error
}

func (d RestoreDeps) withDefaults() RestoreDeps {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Getenv == nil {
		d.Getenv = os.Getenv
	}
	return d
}

// PaneReport is what a restore did in one pane.
type PaneReport struct {
	Window  int      `json:"window"`
	Pane    int      `json:"pane"`
	Agent   string   `json:"agent,omitempty"`
	Status  string   `json:"status"`
	Note    string   `json:"note,omitempty"`
	Dropped []string `json:"dropped,omitempty"`
	// Continued means the conversation resumed with ContinuePrompt.
	Continued bool `json:"continued,omitempty"`
}

// LiveEndpoint identifies the session a restore created.
type LiveEndpoint struct {
	Socket          Socket `json:"socket"`
	Session         string `json:"session"`
	SessionID       string `json:"session_id"`
	ServerPID       string `json:"server_pid"`
	ServerStartTime string `json:"server_start_time"`
	Created         string `json:"created"`
}

// EntryReport is what a restore did with one entry.
type EntryReport struct {
	ID      string        `json:"id"`
	Session string        `json:"session,omitempty"`
	Socket  Socket        `json:"socket,omitzero"`
	Outcome string        `json:"outcome"`
	Reason  string        `json:"reason,omitempty"`
	Live    *LiveEndpoint `json:"live,omitempty"`
	Notes   []string      `json:"notes,omitempty"`
	Panes   []PaneReport  `json:"panes,omitempty"`
}

func failed(report EntryReport, err error) EntryReport {
	report.Outcome, report.Reason = OutcomeFailed, err.Error()
	return report
}

// Restore restores the entries with ids, or every entry when all is set.
// Each entry is restored under its socket's lock, so a concurrent restore
// cannot create the same session. Worktree sessions are opened through kwt
// after the lock is released, because kwt's open path takes it again.
// Programs start when the panes claim their launches; Restore waits up to
// ClaimWait for that.
func Restore(ctx context.Context, deps RestoreDeps, ids []string, all bool) ([]EntryReport, error) {
	deps = deps.withDefaults()
	sockets, err := deps.Store.Sockets()
	if err != nil {
		return nil, err
	}
	wanted := map[string]bool{}
	for _, id := range ids {
		wanted[id] = true
	}
	type worktree struct {
		report int
		sock   Socket
		entry  Entry
	}
	var reports []EntryReport
	var worktrees []worktree
	var errs []error
	for _, sock := range sockets {
		type savedSession struct {
			id, name, worktree string
			moved              bool
		}
		var selected []savedSession
		// Saved sessions can share a name or a worktree, and only one can
		// be restored for it: the one saved last, which entries list last.
		// One that has left its workspace is skipped, so it does not stand
		// in for an older one. Opening the workspace can bring it back.
		newest := map[string]string{}
		newestIn := map[string]string{}
		err := deps.Store.WithLock(ctx, sock, func(f *Files) error {
			for _, entry := range f.Restorable.Entries {
				if all || wanted[entry.ID] {
					s := savedSession{id: entry.ID, name: entry.Session.Name, moved: entry.Session.leftWorkspace()}
					if entry.Session.WorkspaceGeneration != "" {
						s.worktree = entry.Session.WorkspaceIdentity + " " + entry.Session.WorkspaceGeneration
					}
					if !s.moved {
						newest[s.name], newestIn[s.worktree] = s.id, s.id
					}
					selected = append(selected, s)
					delete(wanted, entry.ID)
				}
			}
			return nil
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("restore %s: %w", sock.Path, err))
			continue
		}
		// Each session holds the lock only while it is built, so the
		// panes of sessions built earlier can claim their launches.
		r := newRestorer(ctx, deps, sock)
		for _, s := range selected {
			id, skip := s.id, ""
			switch {
			case s.moved:
				skip = "worktree changed"
			case newest[s.name] != id:
				skip = "a newer saved session has this name"
			case s.worktree != "" && newestIn[s.worktree] != id:
				skip = "a newer saved session has this worktree"
			}
			if skip != "" {
				reports = append(reports, EntryReport{
					ID: id, Session: s.name, Socket: sock, Outcome: OutcomeSkipped, Reason: skip,
				})
				continue
			}
			err := deps.Store.WithLock(ctx, sock, func(f *Files) error {
				if f.Entry(id) == nil {
					// Another restore finished it in between.
					reports = append(reports, EntryReport{ID: id, Socket: sock, Outcome: OutcomeNotFound})
					return nil
				}
				r.files = f
				report := r.restore(ctx, id)
				if report.Outcome == outcomeWorktree {
					worktrees = append(worktrees, worktree{report: len(reports), sock: sock, entry: *f.Entry(id)})
				}
				reports = append(reports, report)
				return nil
			})
			if err != nil {
				errs = append(errs, fmt.Errorf("restore %s: %w", sock.Path, err))
			}
		}
	}
	for _, w := range worktrees {
		reports[w.report] = openWorktree(ctx, deps, w.sock, w.entry)
	}
	for _, id := range ids {
		if wanted[id] {
			reports = append(reports, EntryReport{ID: id, Outcome: OutcomeNotFound})
		}
	}
	if err := awaitClaims(ctx, deps, reports); err != nil {
		errs = append(errs, err)
	}
	// Save what was restored, so a server lost before the next save still
	// leaves it restorable and finished entries are settled. A failed save
	// keeps the entries until a later one.
	for _, sock := range sockets {
		if slices.ContainsFunc(reports, func(r EntryReport) bool { return r.Live != nil && r.Socket == sock }) {
			_, _ = Save(ctx, deps.saveDeps(sock))
		}
	}
	return reports, errors.Join(errs...)
}

func (d RestoreDeps) saveDeps(sock Socket) SaveDeps {
	return SaveDeps{
		Tmux:  Tmux{Executable: d.Executable, Socket: sock, StripNames: d.StripNames},
		Store: d.Store, Processes: SystemProcesses(),
		Protection: d.Protection, ClaudeDir: ClaudeDir(d.Home, d.Getenv), Now: d.Now,
	}
}

// RestoreWorkspace restores the saved session of the workspace req describes,
// on the server kwt is creating it on; see savedFor. It reports false when
// there is none, so kwt's layout preset builds the session. Programs start as
// the panes claim their launches; RestoreWorkspace does not wait for them.
func RestoreWorkspace(ctx context.Context, deps RestoreDeps, req kwttmux.SkeletonRequest) (EntryReport, bool, error) {
	sock, err := requestSocket(req)
	if err != nil {
		return EntryReport{}, false, err
	}
	saved, err := deps.Store.Sockets()
	if err != nil {
		return EntryReport{}, false, err
	}
	if !slices.ContainsFunc(saved, func(s Socket) bool { return s.Path == sock.Path }) {
		return EntryReport{}, false, nil
	}
	deps = deps.withDefaults()
	// Opening first after a reboot comes before any save has seen the
	// server go, so save now to make its sessions restorable. A failed save
	// leaves the files as they were, and entries saved earlier still match.
	if _, err := Save(ctx, deps.saveDeps(sock)); err != nil {
		// Without the save, a lost server's snapshot of this session is not
		// yet restorable, and the preset would take the session's name.
		held, checkErr := liveHolds(ctx, deps.Store, sock, req)
		if held || checkErr != nil {
			return EntryReport{}, false, fmt.Errorf("save tmux sessions before opening %q: %w", req.Session, errors.Join(err, checkErr))
		}
	}
	return restoreWorkspace(ctx, deps, sock, req, "")
}

// liveHolds reports whether the socket's live snapshot has the session req
// creates.
func liveHolds(ctx context.Context, store Store, sock Socket, req kwttmux.SkeletonRequest) (bool, error) {
	held := false
	err := store.WithLock(ctx, sock, func(f *Files) error {
		held = f.Live != nil && slices.ContainsFunc(f.Live.Sessions, func(s Session) bool {
			return savedFor(s, req)
		})
		return nil
	})
	return held, err
}

// savedFor reports whether s is a saved session of the workspace req
// describes. A worktree is known by its path and generation; its session name
// follows the branch, which can change while the session is saved. A
// directory workspace has no generation, so its name must match too.
func savedFor(s Session, req kwttmux.SkeletonRequest) bool {
	return s.WorkspaceIdentity == kwttmux.WorkspacePathIdentity(req.WorkspacePath) &&
		s.WorkspaceGeneration == req.Generation &&
		(req.Generation != "" || s.Name == req.Session)
}

// leftWorkspace reports whether "tmux attach-session -c" moved a workspace
// session's directory out of the workspace it was made for.
func (s Session) leftWorkspace() bool {
	return s.WorkspaceIdentity != "" && s.WorkspaceIdentity != kwttmux.WorkspacePathIdentity(s.Path)
}

func requestSocket(req kwttmux.SkeletonRequest) (Socket, error) {
	return SocketIn(req.SocketTempDir, cmp.Or(req.SocketName, "default"))
}

// openWorktree restores a worktree entry through kwt's worktree open path,
// which offers the session to restore before building a preset.
func openWorktree(ctx context.Context, deps RestoreDeps, sock Socket, entry Entry) EntryReport {
	report := EntryReport{ID: entry.ID, Session: entry.Session.Name, Socket: sock}
	if deps.Workspace == nil {
		report.Outcome, report.Reason = OutcomeSkipped, "worktree session"
		return report
	}
	var restored *EntryReport
	err := deps.Workspace(ctx, entry, func(ctx context.Context, req kwttmux.SkeletonRequest) (bool, error) {
		target, err := requestSocket(req)
		if err != nil {
			return false, err
		}
		if target.Path != sock.Path {
			return false, ErrWorktreeChanged
		}
		got, ok, err := restoreWorkspace(ctx, deps, sock, req, entry.ID)
		if !ok {
			// Returning an error keeps kwt from building a preset session
			// that would take the saved session's name.
			return false, cmp.Or(err, ErrWorktreeChanged)
		}
		restored = &got
		return true, err
	})
	switch {
	case restored != nil:
		return *restored
	case errors.Is(err, ErrWorktreeChanged):
		report.Outcome, report.Reason = OutcomeSkipped, "worktree changed"
	case err != nil:
		return failed(report, err)
	default:
		// kwt found the session already running and only repaired it.
		report.Outcome, report.Reason = OutcomeSkipped, "name in use"
	}
	return report
}

// restoreWorkspace restores the pending entry matching req, limited to the
// entry with id when id is set, through req's create path.
func restoreWorkspace(ctx context.Context, deps RestoreDeps, sock Socket, req kwttmux.SkeletonRequest, id string) (EntryReport, bool, error) {
	r := newRestorer(ctx, deps, sock)
	var report EntryReport
	found := false
	err := deps.Store.WithLock(ctx, sock, func(f *Files) error {
		r.files = f
		// The session saved last is the one to open; entries list it last.
		// One that left the workspace is used only when no other is saved.
		i := -1
		for j, e := range slices.Backward(f.Restorable.Entries) {
			if id != "" && e.ID != id || !savedFor(e.Session, req) {
				continue
			}
			if !e.Session.leftWorkspace() {
				i = j
				break
			}
			if i < 0 {
				i = j
			}
		}
		if i < 0 {
			return nil
		}
		entry := &f.Restorable.Entries[i]
		report = EntryReport{ID: entry.ID, Session: entry.Session.Name, Socket: sock}
		if !r.prepare(ctx, entry, &report) {
			// A matching entry kwt could not prepare still owns the name;
			// only a skipped one leaves it to the preset.
			found = report.Outcome == OutcomeFailed
			return nil
		}
		found = true
		// The session comes back under the name kwt gives it now.
		savedName := entry.Session.Name
		entry.Session.Name = req.Session
		report = r.create(ctx, entry, report, func(b Builder) (LiveEndpoint, []string, error) {
			var live LiveEndpoint
			var notes []string
			err := req.Create(ctx, b.Token, func(ctx context.Context, firstPane string) error {
				created, err := b.Adopt(ctx, firstPane, r.firstWindow(entry))
				if err != nil {
					return err
				}
				live, notes, err = r.buildWindows(ctx, b, entry, created)
				return err
			})
			return live, notes, err
		})
		if report.Outcome == OutcomeFailed {
			entry.Session.Name = savedName
		}
		return nil
	})
	if err != nil {
		return report, found, err
	}
	if found && report.Outcome == OutcomeFailed {
		return report, true, fmt.Errorf("restore saved session %q: %s; to open it without the saved layout, run `kwt session dismiss %s` and open it again",
			report.Session, report.Reason, report.ID)
	}
	return report, found, nil
}

type restorer struct {
	deps      RestoreDeps
	tm        Tmux
	files     *Files
	protected protectedSet
}

func newRestorer(ctx context.Context, deps RestoreDeps, sock Socket) restorer {
	return restorer{
		deps:      deps,
		tm:        Tmux{Executable: deps.Executable, Socket: sock, StripNames: deps.StripNames},
		protected: loadProtection(ctx, deps.Protection),
	}
}

func (r restorer) restore(ctx context.Context, id string) EntryReport {
	entry := r.files.Entry(id)
	report := EntryReport{ID: id, Session: entry.Session.Name, Socket: r.tm.Socket}
	if !r.prepare(ctx, entry, &report) {
		return report
	}
	taken, err := r.nameTaken(ctx, entry.Session.Name)
	if err != nil {
		return failed(report, err)
	}
	if taken {
		report.Outcome, report.Reason = OutcomeSkipped, "name in use"
		return report
	}
	if entry.Session.WorkspaceIdentity != "" {
		report.Outcome = outcomeWorktree
		return report
	}
	return r.create(ctx, entry, report, func(b Builder) (LiveEndpoint, []string, error) {
		created, err := b.CreateSession(ctx, entry.Session, r.firstWindow(entry))
		if err != nil {
			return LiveEndpoint{}, nil, err
		}
		return r.buildWindows(ctx, b, entry, created)
	})
}

// prepare settles what an earlier restore of entry left behind and checks
// that entry may be built now. It reports false, with report filled in, when
// entry must not be built.
func (r restorer) prepare(ctx context.Context, entry *Entry, report *EntryReport) bool {
	state, server, err := r.tm.Probe(ctx)
	if state == ServerUnknown {
		*report = failed(*report, err)
		return false
	}
	switch entry.State {
	case StateLaunching:
		if state == ServerRunning && server == entry.LiveServer && r.exists(ctx, entry.LiveSessionID) {
			// Programs may already run here; starting them again would
			// open each conversation twice.
			fillLaunches(report, *entry, r.tm.Socket)
			report.Reason = ReasonAlreadyRestored
			return false
		}
		resetEntry(entry)
	case StateCreating:
		// No program starts before launching, so anything still carrying
		// this restore's token is an unfinished skeleton.
		if _, err := (Builder{Tmux: r.tm, Token: entry.Token}).CleanupOwned(ctx); err != nil {
			*report = failed(*report, err)
			return false
		}
		resetEntry(entry)
	}
	switch {
	case len(entry.Session.Windows) == 0:
		*report = failed(*report, errors.New("saved session has no windows"))
		return false
	case r.protected.session(entry.Session):
		report.Outcome, report.Reason = OutcomeSkipped, "pull-request workspace"
		return false
	}
	return true
}

// create marks entry as creating under a new token, builds it, and hands
// off its launches. A failed build removes whatever carries the token and
// returns entry to pending.
func (r restorer) create(ctx context.Context, entry *Entry, report EntryReport, build func(Builder) (LiveEndpoint, []string, error)) EntryReport {
	entry.State, entry.Token = StateCreating, newEntryID()
	if err := r.files.Commit(); err != nil {
		resetEntry(entry)
		return failed(report, err)
	}
	b := Builder{Tmux: r.tm, Token: entry.Token, Home: r.deps.Home}
	live, notes, err := build(b)
	if err != nil {
		// Cleanup runs even when the restore was stopped. If it fails, the
		// entry keeps its token so the next restore removes the leftover.
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupWait)
		_, cleanupErr := b.CleanupOwned(cleanupCtx)
		cancel()
		if cleanupErr != nil {
			err = errors.Join(err, cleanupErr)
		} else {
			resetEntry(entry)
		}
		if commitErr := r.files.Commit(); commitErr != nil {
			err = errors.Join(err, commitErr)
		}
		return failed(report, err)
	}
	report.Notes = notes
	entry.State = StateLaunching
	entry.LiveSessionID, entry.LiveCreated = live.SessionID, live.Created
	entry.LiveServer = ServerID{PID: live.ServerPID, StartTime: live.ServerStartTime}
	entry.LaunchedAt = r.deps.Now().UnixMilli()
	if err := r.files.Commit(); err != nil {
		return failed(report, err)
	}
	r.typeLaunches(ctx, entry)
	fillLaunches(&report, *entry, r.tm.Socket)
	return report
}

func (r restorer) firstWindow(entry *Entry) Window {
	return r.files.Restorable.Windows[entry.Session.Windows[0].Key].Window
}

func resetEntry(e *Entry) {
	e.State, e.Token = StatePending, ""
	e.LiveSessionID, e.LiveServer, e.LiveCreated = "", ServerID{}, ""
	e.LaunchedAt, e.Launches = 0, nil
}

func (r restorer) exists(ctx context.Context, target string) bool {
	if target == "" {
		return false
	}
	out, err := r.tm.Run(ctx, "display-message", "-p", "-t", target, "#{session_id}")
	return err == nil && strings.TrimSpace(out) != ""
}

func (r restorer) windowExists(ctx context.Context, windowID string) bool {
	if windowID == "" {
		return false
	}
	out, err := r.tm.Run(ctx, "display-message", "-p", "-t", windowID, "#{window_id}")
	return err == nil && strings.TrimSpace(out) == windowID
}

func (r restorer) nameTaken(ctx context.Context, name string) (bool, error) {
	state, _, err := r.tm.Probe(ctx)
	switch state {
	case ServerAbsent:
		return false, nil
	case ServerUnknown:
		return false, err
	}
	out, err := r.tm.Run(ctx, "list-sessions", "-F", "#{session_name}")
	if err != nil {
		return false, fmt.Errorf("list sessions: %w", err)
	}
	return slices.Contains(strings.Split(strings.TrimSpace(out), "\n"), name), nil
}

// buildWindows gives a new session its saved windows and panes and plans
// each pane's launch. A window another restore already brought back is
// linked, not rebuilt, and its programs are left to the restore that created
// it.
func (r restorer) buildWindows(ctx context.Context, b Builder, entry *Entry, created CreatedSession) (LiveEndpoint, []string, error) {
	out, err := r.tm.Run(ctx, "display-message", "-p", "-t", created.ID, "#{pid}\t#{start_time}\t#{session_created}")
	if err != nil {
		return LiveEndpoint{}, nil, fmt.Errorf("read restored session: %w", err)
	}
	f := strings.Split(strings.TrimSpace(out), "\t")
	if len(f) != 3 {
		return LiveEndpoint{}, nil, fmt.Errorf("read restored session: unexpected tmux output %q", out)
	}
	// A PID alone can name a later server too; with the start time it
	// names this one.
	server := ServerID{PID: f[0], StartTime: f[1]}
	live := LiveEndpoint{
		Socket: r.tm.Socket, Session: entry.Session.Name, SessionID: created.ID,
		ServerPID: server.PID, ServerStartTime: server.StartTime, Created: f[2],
	}

	windows := r.files.Restorable.Windows
	var notes []string
	for i, ref := range entry.Session.Windows {
		shared := windows[ref.Key]
		if shared.LiveServer == server && r.windowExists(ctx, shared.LiveWindowID) {
			// The session's first window only holds the session open until
			// a real window takes its place.
			if err := b.LinkWindow(ctx, created.ID, shared.LiveWindowID, ref.Index, i == 0 && created.WindowIndex == ref.Index); err != nil {
				return live, notes, err
			}
			if i == 0 && created.WindowIndex != ref.Index {
				if _, err := r.tm.Run(ctx, "kill-window", "-t", created.WindowID); err != nil {
					return live, notes, fmt.Errorf("remove placeholder window: %w", err)
				}
			}
			continue
		}
		var built BuiltWindow
		if i == 0 {
			built, err = b.BuildFirstWindow(ctx, created, ref.Index, shared.Window)
		} else {
			built, err = b.BuildWindow(ctx, created.ID, ref.Index, shared.Window)
		}
		if err != nil {
			return live, notes, err
		}
		shared.LiveWindowID, shared.LiveServer, shared.CreatedBy = built.ID, server, entry.ID
		windows[ref.Key] = shared
		if built.LayoutDiffers {
			notes = append(notes, fmt.Sprintf("window %d: layout differs", ref.Index))
		}
		entry.Launches = append(entry.Launches, r.plan(ctx, ref, shared.Window, built)...)
	}
	if err := b.FinishSession(ctx, created.ID, entry.Session); err != nil {
		return live, notes, err
	}
	return live, notes, nil
}

// plan decides what starts in each pane of a window this restore created.
func (r restorer) plan(ctx context.Context, ref WindowRef, w Window, built BuiltWindow) []PaneLaunch {
	launches := make([]PaneLaunch, 0, len(built.Panes))
	for i, bp := range built.Panes {
		pane := w.Panes[i]
		l := PaneLaunch{
			WindowKey: ref.Key, WindowIndex: ref.Index, Index: pane.Index,
			PaneID: bp.ID, Status: LaunchNone, Dir: pane.Dir,
		}
		hasProgram := pane.Resume != nil || pane.PresetAgent != ""
		switch {
		case bp.DirMissing:
			l.Note = "directory missing"
		case !hasProgram:
		case r.protected.dir(ctx, pane.Dir):
			l.Note = "pull-request directory"
		case pane.Generation != "" && checkoutGeneration(ctx, pane.Dir) != pane.Generation:
			l.Note = "another checkout is in this directory"
			r.forgetAgent(ctx, bp.ID)
		case pane.Resume != nil:
			l.Agent = pane.Resume.Agent
			if !Resumable(pane.Resume.Agent) {
				l.Note = "agent cannot be resumed"
				break
			}
			presence, turn := latestTurn(*pane.Resume, r.deps.Home, r.deps.Getenv)
			if presence == PresenceAbsent {
				l.Note = "conversation not found"
				break
			}
			args := BuildLaunch(*pane.Resume, r.deps.Agents[pane.Resume.Agent], turn)
			l.Dropped = args.Dropped
			if args.Unsafe {
				l.Note = "runs without asking, and kwt does not know all of its launch flags; resume it yourself"
				r.forgetAgent(ctx, bp.ID)
				break
			}
			if slices.ContainsFunc(args.Paths, func(path string) bool { return r.protected.path(ctx, pane.Dir, path) }) {
				l.Note = "launch flags name a pull-request directory"
				r.forgetAgent(ctx, bp.ID)
				break
			}
			l.Status, l.Argv = LaunchWaiting, args.Argv
			if r.deps.Continue && cutShort(pane, turn) {
				// Both agents take a prompt after the conversation to resume.
				l.Argv = append(l.Argv, ContinuePrompt)
				l.Continued = true
			}
			if args.Fallback {
				l.Note = "launch settings not recorded; configured command used"
			}
		default:
			l.Agent = pane.PresetAgent
			command := strings.TrimSpace(r.deps.Agents[pane.PresetAgent])
			if command == "" {
				l.Note = "agent not configured"
				break
			}
			l.Status, l.Command = LaunchWaiting, command
		}
		launches = append(launches, l)
	}
	return launches
}

// forgetAgent removes what a later save would record of an agent that restore
// refused to start. That save would take the pane's current checkout for the
// agent's own, and keep the preset's command without the launch's limits.
func (r restorer) forgetAgent(ctx context.Context, paneID string) {
	for _, option := range []string{kwttmux.PaneAgentOption, ResumeOption} {
		_, _ = r.tm.Run(ctx, "set-option", "-p", "-u", "-t", paneID, option)
	}
}

// typeLaunches types each waiting pane's line. A resumed conversation gets
// the handoff, which claims its arguments from the restorable file; a preset
// agent gets its configured command, as a preset would.
func (r restorer) typeLaunches(ctx context.Context, entry *Entry) {
	for i := range entry.Launches {
		l := &entry.Launches[i]
		if l.Status != LaunchWaiting {
			continue
		}
		line := l.Command
		if line == "" {
			if !safeKwtPath(r.deps.Kwt) {
				l.Status, l.Note = LaunchFailed, "unsafe kwt path"
				continue
			}
			// The pane's shell can have another KWT_HOME than restore,
			// even when restore uses the default one; the handoff must
			// find the file restore wrote.
			home := filepath.Dir(r.deps.Store.Dir)
			if !safeKwtPath(home) {
				l.Status, l.Note = LaunchFailed, "unsafe kwt home"
				continue
			}
			line = fmt.Sprintf("env KWT_HOME='%s' '%s' session exec %s %d", home, r.deps.Kwt, entry.ID, i)
		}
		if _, err := r.tm.Run(ctx, "send-keys", "-t", l.PaneID, "-l", line,
			";", "send-keys", "-t", l.PaneID, "Enter"); err != nil {
			l.Status, l.Note = LaunchFailed, "could not type the launch"
			continue
		}
		if l.Command != "" {
			l.Status = LaunchStarted
		}
	}
	// A failed write leaves the panes waiting in the file; a later save
	// settles them once they close.
	_ = r.files.Commit()
}

// fillLaunches reports entry's live session and pane launches.
func fillLaunches(report *EntryReport, entry Entry, sock Socket) {
	report.Panes = nil
	for _, l := range entry.Launches {
		report.Panes = append(report.Panes, PaneReport{
			Window: l.WindowIndex, Pane: l.Index, Agent: l.Agent,
			Status: l.Status, Note: l.Note, Dropped: l.Dropped, Continued: l.Continued,
		})
	}
	report.Live = &LiveEndpoint{
		Socket: sock, Session: entry.Session.Name, SessionID: entry.LiveSessionID,
		ServerPID: entry.LiveServer.PID, ServerStartTime: entry.LiveServer.StartTime, Created: entry.LiveCreated,
	}
	setOutcome(report)
}

func setOutcome(report *EntryReport) {
	report.Outcome = OutcomeRestored
	if slices.ContainsFunc(report.Panes, func(p PaneReport) bool {
		return p.Status == LaunchWaiting || p.Status == LaunchFailed
	}) {
		report.Outcome = OutcomePartial
	}
}

// awaitClaims polls until no reported pane is waiting or ClaimWait passes.
func awaitClaims(ctx context.Context, deps RestoreDeps, reports []EntryReport) error {
	deadline := time.Now().Add(deps.ClaimWait)
	for {
		waiting := false
		var errs []error
		for i := range reports {
			if !hasWaiting(reports[i]) {
				continue
			}
			if err := refresh(ctx, deps.Store, &reports[i]); err != nil {
				errs = append(errs, err)
				continue
			}
			waiting = waiting || hasWaiting(reports[i])
		}
		if !waiting || time.Now().After(deadline) {
			return errors.Join(errs...)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(claimPoll):
		}
	}
}

func hasWaiting(report EntryReport) bool {
	return slices.ContainsFunc(report.Panes, func(p PaneReport) bool { return p.Status == LaunchWaiting })
}

// refresh rereads an entry's launches.
func refresh(ctx context.Context, store Store, report *EntryReport) error {
	return store.WithLock(ctx, report.Socket, func(f *Files) error {
		entry := f.Entry(report.ID)
		if entry == nil {
			// A save removes an entry only when no restored pane is
			// waiting, which in the seconds after a restore means the
			// panes claimed their launches.
			for i := range report.Panes {
				if report.Panes[i].Status == LaunchWaiting {
					report.Panes[i].Status = LaunchStarted
				}
			}
			setOutcome(report)
			return nil
		}
		fillLaunches(report, *entry, report.Socket)
		return nil
	})
}
