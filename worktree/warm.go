package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.kenn.io/kit/atomicfile"
	"go.kenn.io/kit/fslink"
	gitcmd "go.kenn.io/kit/git/cmd"
	managed "go.kenn.io/kit/git/managed"

	"go.kenn.io/kwt/internal/utils"
)

// WarmRequest describes an application-selected spare and its existing marker
// and pool-lock names. IdentityFile disqualifies checkouts already assigned to
// an application workspace. Revision is resolved when the spare is prepared.
type WarmRequest struct {
	Path, PoolLockName, MarkerFile, IdentityFile, Revision string
}
type WarmClaimRequest struct {
	Warm   WarmRequest
	Create CreateRequest
}

func (req WarmRequest) validate() error {
	if !filepath.IsAbs(req.Path) || !validFileName(req.PoolLockName) || !validFileName(req.MarkerFile) || req.IdentityFile != "" && (!validFileName(req.IdentityFile) || req.IdentityFile == req.MarkerFile) || req.Revision == "" {
		return errors.New("invalid warm worktree request")
	}
	return nil
}

// PrepareWarm takes the pool lock before the repository lock. Materialization
// holds only the pool lock so foreground operations can continue during reset;
// the spare's native Git lock keeps removal and replacement away until it is ready.
// It keeps a ready spare whose files changed, because the marker does not prove
// that nobody works there, and returns an error since no claim can use it.
func (r *Repository) PrepareWarm(ctx context.Context, req WarmRequest) error {
	if err := req.validate(); err != nil {
		return err
	}
	pool := filepath.Join(filepath.Dir(req.Path), req.PoolLockName)
	if pathKey(pool) == pathKey(filepath.Join(r.lockDir, r.coordinator.policy.FileName)) {
		return errors.New("warm pool lock must differ from repository lock")
	}
	return r.coordinator.withFileLock(ctx, pool, func() error {
		var metadata string
		fill, locked := false, false
		err := r.WithLock(ctx, func(s *Scope) error {
			if err := s.rejectCreation(); err != nil {
				return err
			}
			if _, err := os.Lstat(req.Path); err == nil {
				state, dir, err := s.warmState(ctx, req)
				if err != nil {
					return err
				}
				if state == "ready" {
					return s.checkReadySpare(ctx, req.Path)
				}
				if state != "preparing" {
					return nil
				}
				metadata = dir
				// Another owner's lock means its work may still be using the index.
				if locked, err = spareLocked(dir, req); err != nil {
					return err
				}
				if err := os.Remove(filepath.Join(dir, "index.lock")); err != nil && !errors.Is(err, os.ErrNotExist) {
					return err
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			} else {
				// Only the exact missing checkout's stale registration is removed.
				dir, err := r.registration(ctx, req.Path)
				if err != nil && !errors.Is(err, ErrWorktreeNotFound) {
					return err
				}
				if err == nil {
					if pathKey(dir) == pathKey(r.commonDir) {
						return errors.New("warm path is the primary worktree")
					}
					if err = requireStaleSpare(dir, req); err != nil {
						return err
					}
					if err = os.RemoveAll(dir); err != nil {
						return err
					}
				}
				// Finish Git's shared registration write even if shutdown cancels the
				// caller. The lock reason makes interrupted preparation recognizable.
				registrationCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				_, err = s.Create(registrationCtx, CreateRequest{Git: managed.CreateWorktreeOptions{Path: req.Path, Mode: managed.CheckoutDetached, BaseRef: req.Revision, NoCheckout: true, LockReason: req.MarkerFile}})
				cancel()
				if err != nil {
					return err
				}
				if err = ctx.Err(); err != nil {
					return err
				}
				metadata, err = r.registration(ctx, req.Path)
				if err != nil {
					return err
				}
				if locked, err = spareLocked(metadata, req); err != nil {
					return err
				}
			}
			if err := s.configureBareLinked(ctx, req.Path); err != nil {
				return err
			}
			if err := atomicfile.WriteFile(filepath.Join(metadata, req.MarkerFile), []byte("preparing\n"), atomicfile.WithPrivate()); err != nil {
				return err
			}
			// The native lock keeps removal and replacement away from the spare
			// while reset runs without the repository lock.
			if !locked {
				if _, err := r.run(ctx, r.path, "worktree", "lock", "--reason", req.MarkerFile, req.Path); err != nil {
					return err
				}
			}
			fill = true
			return nil
		})
		if err != nil || !fill {
			return err
		}
		if _, err = r.run(ctx, req.Path, "-c", "submodule.recurse=false", "reset", "--hard", "HEAD"); err != nil {
			return err
		}
		return r.WithLock(ctx, func(s *Scope) error {
			state, current, err := s.warmState(ctx, req)
			if err != nil {
				return err
			}
			if state != "preparing" || pathKey(current) != pathKey(metadata) {
				return errors.New("warm checkout changed during preparation")
			}
			if locked, err := spareLocked(metadata, req); err != nil || !locked {
				return errors.Join(errors.New("warm checkout lost its preparation lock"), err)
			}
			// Claims move the spare, and Git refuses to move a locked worktree.
			// An interruption before ready leaves preparing, which relocks on retry.
			if _, err = r.run(ctx, r.path, "worktree", "unlock", req.Path); err != nil {
				return err
			}
			return atomicfile.WriteFile(filepath.Join(metadata, req.MarkerFile), []byte("ready\n"), atomicfile.WithPrivate())
		})
	})
}

// spareChanges lists what keeps a spare from being claimed, ignored files
// included, as Git's short status lines.
func (s *Scope) spareChanges(ctx context.Context, path string) ([]string, error) {
	// Refreshing the index could run a hook that waits for the lock held here.
	out, err := s.repo.run(ctx, path, "--no-optional-locks", "status", "--porcelain", "--untracked-files=all", "--ignored")
	return strings.FieldsFunc(string(out), func(r rune) bool { return r == '\n' }), err
}

func (s *Scope) checkReadySpare(ctx context.Context, path string) error {
	changes, err := s.spareChanges(ctx, path)
	if err != nil || len(changes) == 0 {
		return err
	}
	const limit = 3
	shown := strings.Join(changes[:min(limit, len(changes))], ", ")
	if extra := len(changes) - limit; extra > 0 {
		shown += fmt.Sprintf(" and %d more", extra)
	}
	return &ConditionError{Reason: ReasonDirty, Path: path, message: fmt.Sprintf(
		"prepared worktree %s cannot be used because its files changed: %s; undo the changes, or remove it with: git -C %s worktree remove --force %s",
		path, shown, utils.QuoteShellPath(s.repo.path), utils.QuoteShellPath(path))}
}

func (s *Scope) warmState(ctx context.Context, req WarmRequest) (string, string, error) {
	if err := s.check(ctx); err != nil {
		return "", "", err
	}
	info, err := os.Lstat(req.Path)
	if errors.Is(err, os.ErrNotExist) {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", "", nil
	}
	metadata, err := s.repo.registration(ctx, req.Path)
	if errors.Is(err, ErrWorktreeNotFound) || errors.Is(err, ErrWorktreeRepositoryMismatch) {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	if pathKey(metadata) == pathKey(s.repo.commonDir) {
		return "", "", nil
	}
	direct, err := s.repo.readWorktreeBacklinkFresh(ctx, req.Path)
	if err != nil {
		return "", "", err
	}
	if pathKey(direct) != pathKey(metadata) {
		return "", "", nil
	}
	state, err := spareState(metadata, req)
	if err != nil || state == "" {
		return "", "", err
	}
	return state, metadata, nil
}

// hooksDisabled reports whether the caller's Git policy points native hooks at
// the null device, so no checkout, reference, or index hook can run.
func (r *Repository) hooksDisabled() bool {
	path := ""
	for _, entry := range r.runner.Config {
		if strings.EqualFold(entry.Key, "core.hooksPath") {
			path = entry.Value
		}
	}
	return path == os.DevNull || path == "/dev/null"
}

// spareState reads spare evidence from a registration directory. It reports no
// state for an assigned identity, an attached branch, or an unmarked checkout.
func spareState(metadata string, req WarmRequest) (string, error) {
	if req.IdentityFile != "" {
		if _, err := os.Lstat(filepath.Join(metadata, req.IdentityFile)); !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
	}
	head, err := fslink.ReadFile(filepath.Join(metadata, "HEAD"))
	if err != nil {
		return "", err
	}
	if strings.HasPrefix(strings.TrimSpace(string(head)), "ref: ") {
		return "", nil
	}
	state, err := fslink.ReadFile(filepath.Join(metadata, req.MarkerFile))
	if errors.Is(err, os.ErrNotExist) {
		locked, err := spareLocked(metadata, req)
		var condition *ConditionError
		if errors.As(err, &condition) {
			return "", nil
		}
		if err != nil || !locked {
			return "", err
		}
		return "preparing", nil
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(state)), nil
}

// spareLocked reports whether the spare's own lock reason holds its
// registration. Any other native lock belongs to someone else.
func spareLocked(metadata string, req WarmRequest) (bool, error) {
	reason, err := fslink.ReadFile(filepath.Join(metadata, "locked"))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if strings.TrimSpace(string(reason)) != req.MarkerFile {
		return false, &ConditionError{Reason: ReasonLocked, Path: req.Path}
	}
	return true, nil
}

// requireStaleSpare permits discarding a missing checkout's registration only
// while it still carries spare evidence. Discarding any other registration
// would lose its saved index, HEAD, and reflog.
func requireStaleSpare(metadata string, req WarmRequest) error {
	if _, err := spareLocked(metadata, req); err != nil {
		return err
	}
	state, err := spareState(metadata, req)
	if err != nil {
		return err
	}
	if state == "" {
		return fmt.Errorf("warm path is registered to a worktree that is not a spare: %s", req.Path)
	}
	return nil
}

// ClaimWarm holds only the repository lock. It never waits on the pool lock,
// and treats absent, preparing, changed, or unsupported spares as cache misses.
func (r *Repository) ClaimWarm(ctx context.Context, req WarmClaimRequest) (result CreateResult, claimed bool, err error) {
	err = r.WithLock(ctx, func(s *Scope) error { result, claimed, err = s.ClaimWarm(ctx, req); return err })
	return result, claimed, err
}
func (s *Scope) ClaimWarm(ctx context.Context, req WarmClaimRequest) (CreateResult, bool, error) {
	if err := s.check(ctx); err != nil {
		return CreateResult{}, false, err
	}
	if err := req.Warm.validate(); err != nil {
		return CreateResult{}, false, err
	}
	if err := s.rejectCreation(); err != nil {
		return CreateResult{}, false, err
	}
	opts := req.Create.Git
	if err := s.repo.validateCreation(opts.ProjectRoot, opts.SetupScript, req.Create.Identity); err != nil {
		return CreateResult{}, false, err
	}
	if req.Create.Serialization != CreateSerialized || len(req.Create.Candidates) != 0 || opts.Checkout != managed.CheckoutTrusted || opts.NoCheckout || opts.LockReason != "" || (opts.Mode != managed.CheckoutNewBranch && opts.Mode != managed.CheckoutExistingBranch && opts.Mode != managed.CheckoutDetached) {
		return CreateResult{}, false, nil
	}
	// The claim checks out under the held lock. A native hook that re-enters
	// worktree inventory would wait on that lock, so only callers that disable
	// hooks can claim; others create normally, where hooks may re-enter.
	if !s.repo.hooksDisabled() {
		return CreateResult{}, false, nil
	}
	if !filepath.IsAbs(opts.Path) || comparableWorktreePath(opts.Path) == comparableWorktreePath(req.Warm.Path) {
		return CreateResult{}, false, errors.New("warm claim requires a distinct absolute destination")
	}
	state, metadata, err := s.warmState(ctx, req.Warm)
	if err != nil || state != "ready" {
		return CreateResult{}, false, err
	}
	// Preparation unlocks a spare before publishing it, so any native lock on a
	// ready spare belongs to someone else; leave it untouched.
	if _, err := os.Lstat(filepath.Join(metadata, "locked")); err == nil {
		return CreateResult{}, false, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return CreateResult{}, false, err
	}
	changes, err := s.spareChanges(ctx, req.Warm.Path)
	if err != nil || len(changes) > 0 {
		return CreateResult{}, false, err
	}
	if opts.Mode != managed.CheckoutNewBranch {
		args := []string{"-c", "submodule.recurse=false", "checkout", "--no-guess"}
		if opts.Mode == managed.CheckoutDetached {
			ref := opts.BaseRef
			if ref == "" {
				ref = req.Warm.Revision
			}
			oid, exists, err := s.repo.refOID(ctx, ref)
			if err != nil {
				return CreateResult{}, false, err
			}
			if !exists {
				return CreateResult{}, false, fmt.Errorf("warm checkout revision %q is missing", ref)
			}
			args = append(args, "--detach", oid)
		} else {
			if opts.BaseRef != "" {
				return CreateResult{}, false, managed.ErrInvalidWorktreeOptions
			}
			if _, err := s.repo.run(ctx, s.repo.path, "check-ref-format", "--branch", opts.Branch); err != nil {
				return CreateResult{}, false, errors.Join(managed.ErrInvalidBranchName, err)
			}
			if _, exists, err := s.repo.refOID(ctx, "refs/heads/"+opts.Branch); err != nil {
				return CreateResult{}, false, err
			} else if !exists {
				return CreateResult{}, false, managed.ErrBranchNotFound
			}
			args = append(args, opts.Branch)
		}
		if _, err = s.repo.run(ctx, req.Warm.Path, args...); err != nil {
			return s.discardWarmCheckout(ctx, req.Warm.Path, metadata, managed.BranchRemoval{}, err)
		}

	}
	move := managed.MoveWorktreeOptions{ProjectRoot: s.repo.path, Source: req.Warm.Path, Path: opts.Path, Runner: s.repo.runner, RunGit: s.repo.runGit}
	if opts.Mode == managed.CheckoutNewBranch {
		ref := opts.BaseRef
		if ref == "" {
			ref = "HEAD"
		}
		oid, exists, err := s.repo.refOID(ctx, ref)
		if err != nil {
			return CreateResult{}, false, err
		}
		if !exists {
			return CreateResult{}, false, fmt.Errorf("warm checkout revision %q is missing", ref)
		}
		move.NewBranch, move.BaseRef = opts.Branch, oid
	}
	moved, moveErr := managed.MoveWorktreeOnDisk(ctx, move)
	if moveErr != nil && pathKey(moved.Path) == pathKey(req.Warm.Path) {
		// The clean spare was ours before checkout. Kit cannot grant acquisition
		// evidence for an interrupted checkout; its uncertain move result instead
		// names the destination and must stay outside this cleanup path.
		return s.discardWarmCheckout(ctx, req.Warm.Path, metadata, managed.BranchRemoval{Name: moved.Branch, ExpectedOID: move.BaseRef, Force: true}, moveErr)
	}
	if moveErr != nil && moved.Path == "" {
		if opts.Mode == managed.CheckoutNewBranch {
			return CreateResult{}, false, moveErr
		}
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_, detachErr := s.repo.run(cleanupCtx, req.Warm.Path, "-c", "submodule.recurse=false", "checkout", "--detach")
		return CreateResult{}, true, errors.Join(moveErr, detachErr)
	}
	result := CreateResult{Path: moved.Path, CommonDir: s.repo.commonDir, Branch: moved.Branch, Disposition: Created, acquired: &acquisition{repo: s.repo, git: moved, identity: req.Create.Identity, ready: req.Create.Identity.FileName == ""}}
	if moved.BranchCreated {
		result.OwnedBranch = moved.Branch
	}
	result.acquired.registration, _ = s.repo.registration(ctx, moved.Path)
	if moveErr != nil {
		return result, true, moveErr
	}
	if err = s.SetUpstream(ctx, managed.WorktreeUpstreamOptions{Path: moved.Path, Policy: opts.Upstream}); err != nil {
		return result, true, err
	}
	result, err = s.finalize(ctx, result)
	return result, true, err
}

func (s *Scope) discardWarmCheckout(ctx context.Context, path, metadata string, ownedBranch managed.BranchRemoval, cause error) (CreateResult, bool, error) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	remaining := managed.RollbackResult{Path: path, Registration: metadata, Branch: ownedBranch.Name}
	branch, err := s.currentBranch(cleanupCtx, path)
	if err != nil {
		return s.preservedWarmResult(remaining, ""), true, errors.Join(cause, err)
	}
	opts := managed.RemoveWorktreeOptions{ProjectRoot: s.repo.path, Path: path, Branch: branch, Force: true, Runner: s.repo.runner, RunGit: s.repo.runGit}
	if ownedBranch.Name != "" {
		_, exists, err := s.repo.refOID(cleanupCtx, "refs/heads/"+ownedBranch.Name)
		if err != nil {
			return s.preservedWarmResult(remaining, branch), true, errors.Join(cause, err)
		}
		if exists {
			opts.Branches = []managed.BranchRemoval{ownedBranch}
		} else {
			remaining.Branch = ""
		}
	}
	removed, err := managed.RemoveWorktreeFromDisk(cleanupCtx, opts)
	if err != nil && !removed.CheckoutRemoved && !removed.RegistrationRemoved && removed.Remaining.Path == "" {
		removed.Remaining = remaining
	}
	return s.preservedWarmResult(removed.Remaining, branch), true, errors.Join(cause, err)
}

func (s *Scope) currentBranch(ctx context.Context, path string) (string, error) {
	out, err := s.repo.run(ctx, path, "symbolic-ref", "--quiet", "--short", "HEAD")
	if gitcmd.IsExitCode(err, 1) {
		return "", nil
	}
	return strings.TrimSpace(string(out)), err
}

// Bare repositories retain their shared core.bare value. Once worktree config
// is enabled, each linked checkout needs its own override to remain usable.
func (s *Scope) configureBareLinked(ctx context.Context, path string) error {
	// A prepared spare already carries its override, and moving it keeps the
	// registration, so a claim need not ask Git to write it again.
	if metadata, err := s.repo.registration(ctx, path); err == nil && bareOverrideSet(filepath.Join(metadata, "config.worktree")) {
		return nil
	}
	for _, key := range []string{"core.bare", "extensions.worktreeConfig"} {
		out, err := s.repo.run(ctx, s.repo.commonDir, "config", "--bool", key)
		if gitcmd.IsExitCode(err, 1) {
			return nil
		}
		if err != nil {
			return err
		}
		if strings.TrimSpace(string(out)) != "true" {
			return nil
		}
	}
	metadata, err := s.repo.registration(ctx, path)
	if err != nil {
		return err
	}
	if _, err = s.repo.run(ctx, s.repo.commonDir, "config", "--file", filepath.Join(metadata, "config.worktree"), "core.bare", "false"); err != nil {
		return fmt.Errorf("configure linked checkout: %w", err)
	}
	return nil
}

// bareOverrideSet reports whether a per-worktree config file plainly sets
// core.bare=false. It accepts only the simple layout Git writes; includes,
// continued lines, quoted or commented values, and other spellings return
// false so that Git resolves the file instead.
func bareOverrideSet(file string) bool {
	data, err := fslink.ReadFile(file)
	if err != nil || len(data) > 64<<10 {
		return false
	}
	core, bare := false, ""
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		switch {
		case line == "" || line[0] == '#' || line[0] == ';':
			continue
		case strings.HasSuffix(line, "\\"):
			return false
		case line[0] == '[':
			header := strings.ToLower(line)
			if !strings.HasSuffix(header, "]") || strings.Count(header, "]") != 1 || strings.HasPrefix(header, "[include") {
				return false
			}
			core = header == "[core]"
			continue
		}
		if !core {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			return false
		}
		if strings.EqualFold(strings.TrimSpace(key), "bare") {
			bare = strings.TrimSpace(value)
			if bare != "false" && bare != "true" {
				return false
			}
		}
	}
	return bare == "false"
}

// Failed warm cleanup is a report, never new authority to remove the spare.
func (s *Scope) preservedWarmResult(remaining managed.RollbackResult, branch string) CreateResult {
	return CreateResult{Path: remaining.Path, CommonDir: s.repo.commonDir, Branch: branch, OwnedBranch: remaining.Branch, acquired: &acquisition{repo: s.repo, git: managed.CreateWorktreeResult{Path: remaining.Path, Branch: remaining.Branch, BranchCreated: remaining.Branch != ""}, registration: remaining.Registration, preserve: true}}
}
