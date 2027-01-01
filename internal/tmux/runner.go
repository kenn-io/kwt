package tmux

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"go.kenn.io/kwt/internal/scratch"
	"go.kenn.io/kwt/pkg/models"
	shared "go.kenn.io/kwt/worktree"
)

type sessionEnvironmentReader interface {
	GlobalEnvironmentContext(context.Context) (string, error)
	SessionEnvironmentContext(context.Context, string) (string, error)
}

// workspaceTmux is the minimal tmux surface the workspace runner needs.
// *TmuxCommand satisfies it; tests use a mock.
type workspaceTmux interface {
	sessionEnvironmentReader
	HasSessionContext(context.Context, string) (bool, error)
	InspectSessionContext(context.Context, string) (SessionInstance, error)
	RunCommandContext(ctx context.Context, args ...string) error
	RunCommandOutputContext(ctx context.Context, args ...string) (string, error)
	SwitchClient(target string) error
	AttachSession(session string) error
	AttachSessionWithoutEnvironment(context.Context, string) error
	KillSessionContext(context.Context, string) error
	sessionOptionContext(context.Context, string, string) (string, error)
	sessionUserOption(context.Context, string, string) (string, error)
	globalOptionContext(context.Context, string) (string, error)
	commandPath() (string, error)
}

// ProtectedWorkspaceSocketName returns the deterministic tmux socket name for
// one protected workspace. The path participates in the identity so equal
// session names from separate repositories cannot share a server.
func ProtectedWorkspaceSocketName(session, worktreeDir string) string {
	sum := sha256.Sum256([]byte(session + "\x00" + worktreeDir))
	return fmt.Sprintf("kwt-pr-%x", sum[:8])
}

var _ workspaceTmux = (*TmuxCommand)(nil)

// SessionSafetyError is safe to return through the machine-readable PR
// contract because it names only the rejected tmux state, never its value.
type SessionSafetyError struct {
	Reason string
}

func (e *SessionSafetyError) Error() string {
	if e == nil {
		return ""
	}
	return e.Reason
}

// WorkspaceRunner creates or reuses a tmux workspace session and attaches to it.
type WorkspaceRunner struct {
	tmux            workspaceTmux
	extraStripNames []string
	credentialNames []string
	protected       bool
	// restore, when set, is offered each missing worktree session before
	// the layout preset builds it.
	restore       SkeletonRestorer
	socketName    string
	socketTempDir string
	scratchHome   string
}

// WithScratchHome enables per-worktree KWT_SCRATCH_DIR preparation under
// <home>/scratch/<generation> without requiring a physical config file.
func (r *WorkspaceRunner) WithScratchHome(home string) *WorkspaceRunner {
	r.scratchHome = home
	return r
}

// SkeletonRequest describes a worktree session about to be created.
type SkeletonRequest struct {
	// SocketName is the server's socket name, or "" for the default server.
	SocketName string
	// SocketTempDir is the TMUX_TMPDIR the server runs with, or "" when it
	// runs with TMUX_TMPDIR unset.
	SocketTempDir string
	Session       string
	WorkspacePath string
	Generation    string
	// Create builds the session through the worktree create path, as
	// CreateFromSkeleton does.
	Create func(ctx context.Context, token string, build func(ctx context.Context, firstPane string) error) error
}

// SkeletonRestorer creates a missing worktree session from saved state. It
// reports false when nothing is saved for the session, so the layout preset
// builds it instead.
type SkeletonRestorer func(ctx context.Context, request SkeletonRequest) (bool, error)

const partialSessionCleanupTimeout = 2 * time.Second

var errWorkspaceSessionAbsent = errors.New("tmux workspace session is no longer running")

// NewProtectedWorkspaceRunner requires credential-clean tmux state and a
// matching kwt workspace marker before it reuses an existing session.
func NewProtectedWorkspaceRunner(
	t workspaceTmux,
	credentialNames []string,
) *WorkspaceRunner {
	names := cleanNames(credentialNames)
	return &WorkspaceRunner{
		tmux:            t,
		extraStripNames: names,
		credentialNames: names,
		protected:       true,
	}
}

// NewWorkspaceRunner returns a runner backed by the given tmux surface while
// ensuring caller-owned credential variables cannot reach workspace panes.
func NewWorkspaceRunner(
	t workspaceTmux,
	credentialNames []string,
) *WorkspaceRunner {
	return &WorkspaceRunner{
		tmux:            t,
		extraStripNames: cleanNames(credentialNames),
	}
}

func cleanNames(names []string) []string {
	cleaned := make([]string, 0, len(names))
	seen := make(map[string]bool)
	for _, name := range names {
		name = strings.TrimSpace(name)
		folded := strings.ToLower(name)
		if name == "" || seen[folded] {
			continue
		}
		seen[folded] = true
		cleaned = append(cleaned, name)
	}
	return cleaned
}

// EnsureAndAttach attaches to the workspace session, creating it first if it
// does not already exist. Creation spawns the first pane, applies the session
// bootstrap, spawns and arranges the remaining panes, then sends each pane's
// command to its captured ID. When the session already exists (e.g. an
// external tool ran new-session first), it re-applies the safe bootstrap
// subset — default-command plus the remove-markers — which is idempotent and
// non-destructive on any session, so a session created bare still gets
// consistent behavior for future windows. attachesResident selects switch-client
// (already in tmux) over attach-session.
func (r *WorkspaceRunner) EnsureAndAttach(
	ctx context.Context, session, worktreeDir string, layout models.Layout, attachesResident bool,
) error {
	if err := r.Ensure(ctx, session, worktreeDir, layout); err != nil {
		return err
	}
	return r.attach(session, attachesResident)
}

// Attach presents an already-established workspace session. Callers that
// guard Ensure with a lifecycle lock can release that lock before the direct
// tmux client occupies the foreground.
func (r *WorkspaceRunner) Attach(session string, attachesResident bool) error {
	return r.attach(session, attachesResident)
}

// Ensure creates or repairs the workspace session without attaching a client.
// Automation callers can use this to establish kwt's canonical layout and
// bootstrap before handing presentation to another direct tmux client.
func (r *WorkspaceRunner) Ensure(
	ctx context.Context, session, worktreeDir string, layout models.Layout,
) error {
	return r.ensure(ctx, session, worktreeDir, "", layout)
}

// EnsureWithGeneration creates or repairs a worktree session and records its
// durable Git generation so guarded removal remains safe after path moves.
func (r *WorkspaceRunner) EnsureWithGeneration(
	ctx context.Context,
	session, worktreeDir, generation string,
	layout models.Layout,
) error {
	return r.ensure(ctx, session, worktreeDir, generation, layout)
}

// RepairExisting repairs a verified directory session without creating a
// replacement if the observed session exits concurrently.
func (r *WorkspaceRunner) RepairExisting(
	ctx context.Context,
	session, worktreeDir string,
	_ models.Layout,
) error {
	return r.repairExisting(ctx, session, worktreeDir, "")
}

// RepairExistingWithGeneration repairs a verified worktree session without
// creating a replacement if the observed session exits concurrently.
func (r *WorkspaceRunner) RepairExistingWithGeneration(
	ctx context.Context,
	session, worktreeDir, generation string,
	_ models.Layout,
) error {
	return r.repairExisting(ctx, session, worktreeDir, generation)
}

// RepairLive repairs the running session and returns its ID. The caller holds no
// lock, so the session can end, or another can take its name, at any time. Every
// check and write uses the ID, which tmux does not give to another session while
// the server runs.
func (r *WorkspaceRunner) RepairLive(
	ctx context.Context,
	session, worktreeDir, generation string,
) (string, error) {
	instance, err := r.tmux.InspectSessionContext(ctx, session)
	if err != nil {
		return "", err
	}
	return instance.SessionID, r.repairExisting(ctx, instance.SessionID, worktreeDir, generation)
}

func (r *WorkspaceRunner) repairExisting(
	ctx context.Context,
	session, worktreeDir, generation string,
) error {
	if err := ValidateStartDirectory(worktreeDir); err != nil {
		return err
	}
	exists, err := r.tmux.HasSessionContext(ctx, session)
	if err != nil {
		return fmt.Errorf("cannot inspect tmux session: %w", err)
	}
	if !exists {
		return errWorkspaceSessionAbsent
	}
	if generation == "" {
		err = r.validateExistingWorkspaceIdentity(ctx, session, worktreeDir)
	} else {
		err = r.validateExistingWorktreeIdentity(ctx, session, worktreeDir, generation)
	}
	if err != nil {
		return err
	}
	return r.repairBootstrap(ctx, session, worktreeDir, generation)
}

func (r *WorkspaceRunner) ensure(
	ctx context.Context,
	session, worktreeDir, generation string,
	layout models.Layout,
) error {
	if err := ValidateStartDirectory(worktreeDir); err != nil {
		return err
	}
	sessionExists, err := r.tmux.HasSessionContext(ctx, session)
	if err != nil {
		return fmt.Errorf("cannot inspect tmux session: %w", err)
	}
	if sessionExists && generation != "" {
		if err := r.validateExistingWorktreeIdentity(
			ctx,
			session,
			worktreeDir,
			generation,
		); err != nil {
			return err
		}
	}
	if r.protected {
		if err := r.validateProtectedState(
			ctx,
			session,
			worktreeDir,
			sessionExists,
		); err != nil {
			return err
		}
	}
	if sessionExists {
		return r.repairBootstrap(ctx, session, worktreeDir, generation)
	}
	// A directory workspace has no generation; restore matches it by name
	// and path alone.
	if r.restore != nil && !r.protected {
		restored, err := r.restore(ctx, SkeletonRequest{
			SocketName:    r.socketName,
			SocketTempDir: r.socketTempDir,
			Session:       session,
			WorkspacePath: worktreeDir,
			Generation:    generation,
			Create: func(ctx context.Context, token string, build func(context.Context, string) error) error {
				return r.CreateFromSkeleton(ctx, session, worktreeDir, generation, token, build)
			},
		})
		if err != nil || restored {
			return err
		}
	}
	return r.create(ctx, session, worktreeDir, generation, layout)
}

func (r *WorkspaceRunner) validateExistingWorktreeIdentity(
	ctx context.Context,
	session string,
	worktreeDir string,
	generation string,
) error {
	identityErr := r.validateExistingWorkspaceIdentity(ctx, session, worktreeDir)
	if _, unsafe := errors.AsType[*SessionSafetyError](identityErr); identityErr != nil && !unsafe {
		return identityErr
	}
	if err := r.validateExistingWorktreeGeneration(ctx, session, generation); err != nil {
		if _, unsafe := errors.AsType[*SessionSafetyError](err); !unsafe {
			return err
		}
		return cmp.Or(identityErr, err)
	}
	if identityErr == nil {
		return nil
	}
	// The generation proves the worktree; its path differs after a move.
	recorded, err := r.tmux.sessionUserOption(ctx, session, workspacePathOption)
	if err != nil {
		return fmt.Errorf("cannot inspect tmux workspace path: %w", err)
	}
	if !worktreeLeft(ctx, trimTmuxField(recorded), worktreeDir, generation) {
		return identityErr
	}
	return nil
}

func (r *WorkspaceRunner) validateExistingWorkspaceIdentity(
	ctx context.Context,
	session string,
	worktreeDir string,
) error {
	workspaceIdentity, err := r.tmux.sessionUserOption(
		ctx,
		session,
		workspaceIdentityOption,
	)
	if err != nil {
		return fmt.Errorf("cannot inspect tmux workspace identity: %w", err)
	}
	workspaceIdentity = strings.TrimSpace(workspaceIdentity)
	if workspaceIdentity == "" {
		return &SessionSafetyError{Reason: fmt.Sprintf(
			"tmux session %q lacks worktree identity markers; remove it before reopening the worktree",
			session,
		)}
	}
	if !matchesWorkspaceIdentity(workspaceIdentity, session, worktreeDir) {
		return &SessionSafetyError{Reason: fmt.Sprintf(
			"tmux session %q belongs to a different workspace identity",
			session,
		)}
	}
	return nil
}

func (r *WorkspaceRunner) validateExistingWorktreeGeneration(
	ctx context.Context,
	session string,
	generation string,
) error {
	existingGeneration, err := r.tmux.sessionUserOption(
		ctx,
		session,
		workspaceGenerationOption,
	)
	if err != nil {
		return fmt.Errorf("cannot inspect tmux workspace generation: %w", err)
	}
	existingGeneration = strings.TrimSpace(existingGeneration)
	if existingGeneration == "" {
		return &SessionSafetyError{Reason: fmt.Sprintf(
			"tmux session %q lacks worktree identity markers; remove it before reopening the worktree",
			session,
		)}
	}
	if existingGeneration != generation {
		return &SessionSafetyError{Reason: fmt.Sprintf(
			"tmux session %q belongs to a different worktree generation",
			session,
		)}
	}
	return nil
}

// AttachProtected verifies and repairs an existing protected session before
// attaching without tmux's client-environment update. The -E attach is the
// final enforcement point: session options are mutable by pane processes, so
// attachment must not trust update-environment to remain filtered.
func (r *WorkspaceRunner) AttachProtected(
	ctx context.Context,
	session, worktreeDir string,
) error {
	if !r.protected {
		return fmt.Errorf("protected attachment requires a protected workspace runner")
	}
	if err := ValidateStartDirectory(worktreeDir); err != nil {
		return err
	}
	sessionExists, err := r.tmux.HasSessionContext(ctx, session)
	if err != nil {
		return fmt.Errorf("cannot inspect protected tmux session: %w", err)
	}
	if !sessionExists {
		return &SessionSafetyError{Reason: fmt.Sprintf(
			"protected tmux session %q is not running",
			session,
		)}
	}
	if err := r.validateProtectedState(ctx, session, worktreeDir, true); err != nil {
		return err
	}
	if err := r.repairBootstrap(ctx, session, worktreeDir, ""); err != nil {
		return err
	}
	return r.tmux.AttachSessionWithoutEnvironment(ctx, session)
}

// LiteralArg protects data ending in a semicolon from tmux's command parser.
func LiteralArg(arg string) string {
	if strings.HasSuffix(arg, ";") {
		return strings.TrimSuffix(arg, ";") + `\;`
	}
	return arg
}

// LiteralDirectory protects a start directory from tmux format and command parsing.
func LiteralDirectory(dir string) string {
	dir = strings.ReplaceAll(dir, "#", "##")
	if strings.HasSuffix(dir, ";") {
		dir += "/."
	}
	return dir
}

// LiteralName protects a session or window name from tmux format and command
// parsing.
func LiteralName(name string) string {
	return LiteralArg(strings.ReplaceAll(name, "#", "##"))
}

// ValidateStartDirectory rejects paths tmux would interpret as format syntax
// when they are passed as pane and window start directories.
func ValidateStartDirectory(worktreeDir string) error {
	if strings.Contains(worktreeDir, "#") {
		return fmt.Errorf(
			"workspace path %q contains tmux format syntax ('#'); choose a path without '#'",
			worktreeDir,
		)
	}
	return nil
}

// EnsureAndAttachProtected creates or repairs a protected workspace session
// before attaching without tmux's client-environment update. This is the
// convergent open path for persisted PR imports: the isolated session may not
// exist yet when import omitted startup, or may have disappeared since import.
func (r *WorkspaceRunner) EnsureAndAttachProtected(
	ctx context.Context,
	session, worktreeDir string,
	layout models.Layout,
) error {
	if !r.protected {
		return fmt.Errorf(
			"protected attachment requires a protected workspace runner",
		)
	}
	if err := r.Ensure(ctx, session, worktreeDir, layout); err != nil {
		return err
	}
	return r.tmux.AttachSessionWithoutEnvironment(ctx, session)
}

func (r *WorkspaceRunner) validateProtectedState(
	ctx context.Context,
	session, worktreeDir string,
	sessionExists bool,
) error {
	globalEnvironment, err := r.tmux.GlobalEnvironmentContext(ctx)
	if err != nil {
		return fmt.Errorf("cannot verify tmux server environment: %w", err)
	}
	if name, ok := firstMatchingName(
		setServerEnvNames(globalEnvironment),
		r.credentialNames,
	); ok {
		return &SessionSafetyError{Reason: fmt.Sprintf(
			"tmux server environment contains sensitive variable %s; remove it before starting the imported workspace",
			name,
		)}
	}
	if !sessionExists {
		return nil
	}

	sessionEnvironment, err := r.tmux.SessionEnvironmentContext(ctx, session)
	if err != nil {
		return fmt.Errorf(
			"cannot verify existing tmux session environment: %w",
			err,
		)
	}
	if name, ok := firstMatchingName(
		setServerEnvNames(sessionEnvironment),
		r.credentialNames,
	); ok {
		return &SessionSafetyError{Reason: fmt.Sprintf(
			"existing tmux session contains sensitive variable %s; remove the session before retrying",
			name,
		)}
	}
	workspacePath, err := r.tmux.sessionOptionContext(
		ctx,
		session,
		workspacePathOption,
	)
	workspacePath = strings.TrimSuffix(workspacePath, "\n")
	workspacePath = strings.TrimSuffix(workspacePath, "\r")
	if err != nil || workspacePath != worktreeDir {
		return &SessionSafetyError{Reason: fmt.Sprintf(
			"existing tmux session %q is not verified for workspace %q; remove or rename it before retrying",
			session,
			worktreeDir,
		)}
	}
	return nil
}

func firstMatchingName(names, sensitive []string) (string, bool) {
	sensitiveSet := make(map[string]bool, len(sensitive))
	for _, name := range sensitive {
		sensitiveSet[strings.ToLower(name)] = true
	}
	for _, name := range names {
		if sensitiveSet[strings.ToLower(name)] {
			return name, true
		}
	}
	return "", false
}

// sessionStripNames derives the remove-marker set for session: the
// terminal-agnostic bootstrap kwt applies to every workspace session it
// creates or repairs so launcher-state variables do not leak into panes.
//
// The set is the union of up to four sources so neither a stale server-global
// table nor a stale session-local table can leak variables kwt's own process
// environment happens to lack:
//   - every canonical exact key, unconditionally (a marker for an absent
//     variable is harmless);
//   - the launcher-derived names present in kwt's own environment (this is what
//     picks up prefix-matched variables like VSCODE_* that kwt inherited);
//   - the prefix-matched names read from the server's global environment table,
//     which catches stale variables a pre-existing server holds (e.g. an
//     editor-launched server's VSCODE_*) that kwt's env does not;
//   - only when the session already exists (the repair path), the
//     prefix-matched names read from the session's own environment table,
//     which catches variables a pre-existing session holds ONLY locally —
//     e.g. an editor terminal that created the session captured its VSCODE_*/
//     STARSHIP_* into the session table directly, never promoting them to the
//     server-global table the previous source reads.
//
// A non-cancellation show-environment failure on either query falls back to
// whichever sources remain. Cancellation stops the operation so lifecycle
// locks are not retained by bootstrap discovery.
func (r *WorkspaceRunner) sessionStripNames(
	ctx context.Context,
	session string,
	sessionExists bool,
) ([]string, error) {
	return deriveSessionStripNames(
		ctx, r.tmux, session, sessionExists, r.extraStripNames,
	)
}

func deriveSessionStripNames(
	ctx context.Context,
	environment sessionEnvironmentReader,
	session string,
	sessionExists bool,
	extraStripNames []string,
) ([]string, error) {
	launcherEnv := os.Environ()
	launcher := append(
		StripEnvNames(launcherEnv),
		matchingProtectedEnvironmentNames(launcherEnv, extraStripNames)...,
	)
	var serverDerived, sessionDerived []string
	if output, err := environment.GlobalEnvironmentContext(ctx); err == nil {
		serverNames := ParseServerEnvNames(output)
		serverDerived = ObservedStripNames(serverNames, extraStripNames)
	} else if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	if sessionExists {
		if output, err := environment.SessionEnvironmentContext(ctx, session); err == nil {
			sessionNames := ParseServerEnvNames(output)
			sessionDerived = ObservedStripNames(sessionNames, extraStripNames)
		} else if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
	}
	return MergeStripNames(
		CanonicalStripExactNames(),
		extraStripNames,
		launcher,
		serverDerived,
		sessionDerived,
	), nil
}

func matchingProtectedEnvironmentNames(
	env, protectedNames []string,
) []string {
	names := make([]string, 0, len(env))
	for _, entry := range env {
		if name, _, ok := strings.Cut(entry, "="); ok {
			names = append(names, name)
		}
	}
	return matchingProtectedNames(names, protectedNames)
}

func matchingProtectedNames(names, protectedNames []string) []string {
	protected := make(map[string]bool, len(protectedNames))
	for _, name := range protectedNames {
		protected[strings.ToLower(name)] = true
	}
	var matched []string
	for _, name := range names {
		if protected[strings.ToLower(name)] {
			matched = append(matched, name)
		}
	}
	return matched
}

// ObservedStripNames applies the canonical and protected-name policy to observed names.
func ObservedStripNames(names, protectedNames []string) []string {
	return append(CanonicalStripNames(names), matchingProtectedNames(names, protectedNames)...)
}

// create spawns the first pane as an inert placeholder (it spawns before the
// session exists to carry remove-markers, and a login shell there would run
// profile scripts under the dirty environment and then again after respawn;
// see FirstPanePlaceholderArgv), applies the session bootstrap so the
// strips are in place before any further pane spawns, respawns the first pane
// into the real login shell — its only login-shell spawn, from the stripped
// session environment (see BuildFirstPaneRespawnCommand) — then spawns and
// arranges the remaining panes (capturing one pane ID per pane) and runs the
// pane-command sequence against those IDs. If a command after new-session
// fails, it kills the session it just started rather than leaving a
// half-built workspace — including one whose only pane is still the
// placeholder — behind for a later EnsureAndAttach to find and attach to.
func (r *WorkspaceRunner) create(
	ctx context.Context,
	session, worktreeDir, generation string,
	layout models.Layout,
) error {
	return r.createWith(ctx, session, worktreeDir, generation, rand.Text(), false,
		func(ctx context.Context, firstPane string) error {
			paneIDs := make([]string, 0, len(layout.Panes))
			paneIDs = append(paneIDs, firstPane)
			for _, args := range BuildRemainingPaneSequence(session, LiteralDirectory(worktreeDir), layout) {
				out, err := r.tmux.RunCommandOutputContext(ctx, args...)
				if err != nil {
					return wrapTmuxErr(args, err)
				}
				paneIDs = append(paneIDs, strings.TrimSpace(out))
			}
			for _, args := range BuildPaneCommandSequence(paneIDs, layout.Panes, layout.Agents) {
				err := r.tmux.RunCommandContext(ctx, args...)
				if err != nil && args[0] == "set-option" {
					// The mark only lets session restore start the agent
					// again, and tmux before 3.0 has no pane options.
					continue
				}
				if err != nil {
					return wrapTmuxErr(args, err)
				}
			}
			return nil
		})
}

// runSessionCreate runs a command batch that starts with new-session. It runs
// the batch again when an exiting server closed the connection, because that
// server never read it.
func runSessionCreate(
	ctx context.Context,
	command interface {
		RunCommandOutputContext(context.Context, ...string) (string, error)
	},
	args []string,
) (string, error) {
	const attempts = 3
	for attempt := 1; ; attempt++ {
		output, err := command.RunCommandOutputContext(ctx, args...)
		if attempt == attempts || !errors.Is(err, errServerExited) {
			return output, err
		}
	}
}

// CreateFromSkeleton creates a worktree session the way create does — the
// same bootstrap, lifetime hold, and first-pane login shell — but runs build
// in place of a layout preset. Session restore uses it to rebuild a saved
// session's windows. token marks the session in the create batch, so the
// caller can find its unfinished session after an interruption. Every
// failure removes the session only if it still carries token.
func (r *WorkspaceRunner) CreateFromSkeleton(
	ctx context.Context,
	session, worktreeDir, generation, token string,
	build func(ctx context.Context, firstPane string) error,
) error {
	return r.createWith(ctx, session, worktreeDir, generation, token, true, build)
}

// createWith runs the shared create steps, then fill. owned selects
// token-checked removal for failures after new-session; otherwise the
// session is killed by name.
func (r *WorkspaceRunner) createWith(
	ctx context.Context,
	session, worktreeDir, generation, token string,
	owned bool,
	fill func(ctx context.Context, firstPane string) error,
) error {
	fail := func(err error) error {
		if owned {
			return r.removeOwnedSession(ctx, session, token, err)
		}
		return r.abortWith(ctx, session, err)
	}
	// The session does not exist yet, so only the launcher and server-global
	// sources contribute strip names; querying the session table would be a
	// guaranteed-to-fail subprocess.
	stripNames, err := r.sessionStripNames(ctx, session, false)
	if err != nil {
		return fmt.Errorf("cannot inspect tmux bootstrap environment: %w", err)
	}
	executable, err := r.tmux.commandPath()
	if err != nil {
		return err
	}
	// The token marks the session as this call's, so a failed batch removes
	// only a session it created, even when cancellation hides that outcome.
	createCmd := append(BuildSessionCreateCommand(session, LiteralDirectory(worktreeDir)),
		";", "set-option", "-t", "="+session+":", CreationTokenOption, token)
	createCmd = append(createCmd, holdWorkspaceLifetime(session, executable)...)
	// tmux starts a session in the home directory when its folder is
	// missing, and the layout's agent would run there. Check as late as
	// possible: the folder can go after the caller looked.
	if info, err := os.Stat(worktreeDir); err != nil {
		return fmt.Errorf("workspace folder is unavailable: %w", err)
	} else if !info.IsDir() {
		return fmt.Errorf("workspace path %s is not a folder", worktreeDir)
	}
	firstPane, err := runSessionCreate(ctx, r.tmux, createCmd)
	if err != nil {
		return r.removeOwnedSession(ctx, session, token, wrapTmuxErr(createCmd, err))
	}
	if err := r.checkWorkspaceLifetimeHooks(ctx, session); err != nil {
		return fail(fmt.Errorf("cannot keep workspace alive until first attach: %w", err))
	}
	firstPane = strings.TrimSpace(firstPane)

	bootCmd := buildWorkspaceSessionBootstrapCommand(
		session, worktreeDir, generation, stripNames,
	)
	if r.protected {
		updateEnvironment, updateErr := r.protectedUpdateEnvironment(ctx, session)
		if updateErr != nil {
			return fail(wrapTmuxErr([]string{
				"show-options", "-t", session, "update-environment",
			}, updateErr))
		}
		bootCmd = buildProtectedSessionBootstrapCommand(
			session,
			worktreeDir,
			generation,
			stripNames,
			updateEnvironment,
		)
	}
	if shared.ValidateWorktreeGeneration(generation) == nil {
		if scratchDir := r.prepareScratchDir(generation); scratchDir != "" {
			bootCmd = append(bootCmd, ";", "set-environment", "-t", session, scratch.EnvVar, scratchDir)
		}
	}
	if err := r.tmux.RunCommandContext(ctx, bootCmd...); err != nil {
		return fail(wrapTmuxErr(bootCmd, err))
	}
	defaultShellCmd := []string{
		"show-options", "-v", "-t", session, "default-shell",
	}
	defaultShellOut, err := r.tmux.RunCommandOutputContext(ctx, defaultShellCmd...)
	if err != nil {
		return fail(wrapTmuxErr(defaultShellCmd, err))
	}
	defaultShell := strings.TrimSpace(defaultShellOut)
	if defaultShell == "" {
		defaultShellCmd = []string{"show-options", "-gv", "default-shell"}
		defaultShellOut, err = r.tmux.RunCommandOutputContext(
			ctx,
			defaultShellCmd...,
		)
		if err != nil {
			return fail(wrapTmuxErr(defaultShellCmd, err))
		}
		defaultShell = strings.TrimSpace(defaultShellOut)
	}
	if defaultShell == "" {
		return fail(wrapTmuxErr(defaultShellCmd, fmt.Errorf("tmux returned an empty default-shell")))
	}
	respawnCmd := BuildFirstPaneRespawnCommand(firstPane, LiteralDirectory(worktreeDir), defaultShell)
	if err := r.tmux.RunCommandContext(ctx, respawnCmd...); err != nil {
		return fail(wrapTmuxErr(respawnCmd, err))
	}
	if err := fill(ctx, firstPane); err != nil {
		return fail(err)
	}
	return nil
}

// repairBootstrap re-applies the safe bootstrap subset (default-command and
// the session-scoped remove-markers) to an already-existing session. It runs
// no construction or pane commands, so it is non-destructive on any session,
// including one an external tool created bare with new-session. The session is
// not kwt's to tear down, so a failure is wrapped and returned without killing
// it.
func (r *WorkspaceRunner) repairBootstrap(
	ctx context.Context,
	session, worktreeDir, generation string,
) error {
	stripNames, err := r.sessionStripNames(ctx, session, true)
	if err != nil {
		return fmt.Errorf("cannot inspect tmux bootstrap environment: %w", err)
	}
	bootCmd := buildWorkspaceSessionBootstrapCommand(
		session, worktreeDir, generation, stripNames,
	)
	if r.protected {
		updateEnvironment, err := r.protectedUpdateEnvironment(ctx, session)
		if err != nil {
			return fmt.Errorf("cannot inspect protected tmux update-environment: %w", err)
		}
		bootCmd = buildProtectedSessionBootstrapCommand(
			session,
			worktreeDir,
			generation,
			stripNames,
			updateEnvironment,
		)
	}
	if shared.ValidateWorktreeGeneration(generation) == nil {
		if scratchDir := r.prepareScratchDir(generation); scratchDir != "" {
			bootCmd = append(bootCmd, ";", "set-environment", "-t", session, scratch.EnvVar, scratchDir)
		}
	}
	if err := r.tmux.RunCommandContext(ctx, bootCmd...); err != nil {
		return wrapTmuxErr(bootCmd, err)
	}
	return r.restoreWorkspaceLifetime(ctx, session)
}

func (r *WorkspaceRunner) protectedUpdateEnvironment(
	ctx context.Context,
	session string,
) (string, error) {
	value, err := r.tmux.sessionOptionContext(ctx, session, "update-environment")
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(value) == "" {
		value, err = r.tmux.globalOptionContext(ctx, "update-environment")
		if err != nil {
			return "", err
		}
	}
	protected := make(map[string]bool, len(r.credentialNames))
	for _, name := range r.credentialNames {
		protected[name] = true
	}
	kept := make([]string, 0)
	for _, name := range strings.Fields(value) {
		if !protected[name] {
			kept = append(kept, name)
		}
	}
	return strings.Join(kept, " "), nil
}

// abortWith kills the session this call created so it does not linger
// half-built, and returns err. Killing is best-effort: a failure there is
// annotated onto the returned error but never replaces it.
func (r *WorkspaceRunner) abortWith(ctx context.Context, session string, err error) error {
	// Cleanup must finish after the caller cancels.
	cleanupCtx, cancel := context.WithTimeout(
		context.WithoutCancel(ctx),
		partialSessionCleanupTimeout,
	)
	defer cancel()
	if killErr := r.tmux.KillSessionContext(cleanupCtx, session); killErr != nil {
		return fmt.Errorf("%w (also failed to kill partial session: %v)", err, killErr)
	}
	return err
}

// removeOwnedSession kills session only when it carries token. A failed
// creation batch may have created nothing, or the name may belong to another
// caller; cancellation can also stop kwt from seeing how far the batch ran.
func (r *WorkspaceRunner) removeOwnedSession(ctx context.Context, session, token string, err error) error {
	// Cleanup must finish after the caller cancels.
	cleanupCtx, cancel := context.WithTimeout(
		context.WithoutCancel(ctx),
		partialSessionCleanupTimeout,
	)
	defer cancel()
	target := "=" + session + ":"
	cleanupErr := r.tmux.RunCommandContext(cleanupCtx, "if-shell", "-F", "-t", target,
		"#{==:#{"+CreationTokenOption+"},"+token+"}", "kill-session -t "+quoteTmuxCommandArgument(target))
	if cleanupErr == nil {
		return err
	}
	exists, existsErr := r.tmux.HasSessionContext(cleanupCtx, session)
	if existsErr == nil && !exists {
		return err
	}
	return fmt.Errorf("%w (also failed to remove partial session: %v)", err, errors.Join(cleanupErr, existsErr))
}

// wrapTmuxErr annotates a failed tmux invocation with the command that failed.
func wrapTmuxErr(args []string, err error) error {
	return fmt.Errorf("tmux %s: %w", strings.Join(args, " "), err)
}

// attach connects the current client to the session.
func (r *WorkspaceRunner) attach(session string, attachesResident bool) error {
	if attachesResident {
		return r.tmux.SwitchClient(session)
	}
	return r.tmux.AttachSession(session)
}

func (r *WorkspaceRunner) prepareScratchDir(generation string) string {
	if r.scratchHome == "" || generation == "" {
		return ""
	}
	dir, err := scratch.EnsureDir(r.scratchHome, generation)
	if err != nil {
		return ""
	}
	return dir
}
