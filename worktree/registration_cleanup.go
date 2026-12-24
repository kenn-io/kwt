package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"go.kenn.io/kit/fslink"
)

// Registration describes the exact recorded path without adopting a replacement
// checkout. Symlink paths never authorize removal of their target or metadata.
type Registration struct {
	GitDir, Identity      string
	Exists, Live, Symlink bool
}

func (s *Scope) InspectRegistration(ctx context.Context, path string) (Registration, error) {
	if err := s.check(ctx); err != nil {
		return Registration{}, err
	}
	return s.repo.ObserveRegistration(ctx, path, "")
}

// RegisteredPathsNamed returns the recorded paths of linked worktrees whose last
// element is name in any letter case. It reads only the repository's own files,
// so a disconnected or stalled drive neither hides a registration nor delays the
// answer. InspectRegistration resolves the paths and can miss one in that case.
func (s *Scope) RegisteredPathsNamed(ctx context.Context, name string) ([]string, error) {
	if err := s.check(ctx); err != nil {
		return nil, err
	}
	admin := s.repo.buildAdminSnapshot()
	if admin.err != nil {
		return nil, admin.err
	}
	return slices.DeleteFunc(admin.checkoutPaths(), func(path string) bool {
		return !strings.EqualFold(filepath.Base(path), name)
	}), nil
}

// ObserveRegistration reads an exact linked registration and an optional identity
// marker without locking or writing. It supports repository selection before a
// Scope is acquired; mutations must revalidate through the held Scope.
// Missing or malformed markers have an empty Identity.
func (r *Repository) ObserveRegistration(ctx context.Context, path, identityFile string) (Registration, error) {
	var state Registration
	if err := ctx.Err(); err != nil {
		return state, err
	}
	if identityFile != "" && !validFileName(identityFile) {
		return state, errors.New("identity filename is invalid")
	}
	if !filepath.IsAbs(path) {
		return state, errors.New("registration path must be absolute")
	}
	info, err := os.Lstat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return state, err
	}
	state.Exists = err == nil
	if err == nil && info.Mode()&os.ModeSymlink != 0 {
		state.Symlink = true
		return state, nil
	}
	matches, err := r.linkedRegistrations(ctx, path)
	if err != nil {
		return state, err
	}
	if len(matches) > 1 {
		return state, errors.New("multiple worktree registrations match path")
	}
	if len(matches) == 0 {
		return state, nil
	}
	state.GitDir = matches[0]
	if identityFile != "" {
		marker := filepath.Join(state.GitDir, identityFile)
		info, err := os.Lstat(marker)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return state, err
		}
		if err == nil && info.Mode().IsRegular() && info.Size() <= 256 {
			data, err := fslink.ReadFile(marker)
			if err != nil {
				return state, err
			}
			state.Identity = strings.TrimSpace(string(data))
		}
	}
	if info == nil || !info.IsDir() {
		return state, nil
	}
	backlink, err := r.readWorktreeBacklinkFresh(ctx, path)
	if err != nil {
		return state, err
	}
	if backlink == "" || pathKey(backlink) != pathKey(state.GitDir) {
		return state, nil
	}
	english := r.withEnglishErrors()
	inside, err := english.run(ctx, path, "rev-parse", "--is-inside-work-tree")
	if IsCheckoutAbsent(err) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	if strings.TrimSpace(string(inside)) != "true" {
		return state, nil
	}
	var paths []string
	for _, option := range []string{"--show-toplevel", "--absolute-git-dir", "--git-common-dir"} {
		out, err := english.run(ctx, path, "rev-parse", option)
		if IsCheckoutAbsent(err) {
			return state, nil
		}
		if err != nil {
			return state, err
		}
		value := strings.TrimSuffix(string(out), "\n")
		if runtime.GOOS == "windows" {
			value = strings.TrimSuffix(value, "\r")
		}
		paths = append(paths, value)
	}
	if !filepath.IsAbs(paths[0]) || !filepath.IsAbs(paths[1]) {
		return state, errors.New("unexpected registration path output")
	}
	common := paths[2]
	if !filepath.IsAbs(common) {
		common = filepath.Join(path, common)
	}
	state.Live = pathKey(paths[0]) == pathKey(path) && pathKey(paths[1]) == pathKey(state.GitDir) && pathKey(common) == pathKey(r.commonDir)
	return state, nil
}

// PruneRegistration removes only a stale administrative directory for path.
// It never removes checkout files, branches, or other missing registrations.
func (s *Scope) PruneRegistration(ctx context.Context, path string) (bool, error) {
	if err := s.check(ctx); err != nil {
		return false, err
	}
	if err := s.rejectCreation(); err != nil {
		return false, err
	}
	state, err := s.InspectRegistration(ctx, path)
	if err != nil {
		return false, err
	}
	if state.Live {
		return false, errors.New("cannot prune a live worktree registration")
	}
	if state.GitDir == "" {
		return false, nil
	}
	if state.Exists && !state.Symlink {
		// Git keeps a registration whose checkout still links back to it, even
		// when that checkout is unusable; pruning would lose its index and HEAD.
		backlink, err := s.repo.readWorktreeBacklinkFresh(ctx, path)
		if err != nil {
			return false, err
		}
		if backlink != "" && pathKey(backlink) == pathKey(state.GitDir) {
			return false, errors.New("cannot prune a registration its checkout still uses")
		}
	}
	if _, err := os.Lstat(filepath.Join(state.GitDir, "locked")); err == nil {
		return false, &ConditionError{Reason: ReasonLocked, Path: path}
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if err := os.RemoveAll(state.GitDir); err != nil {
		return false, fmt.Errorf("remove stale worktree registration: %w", err)
	}
	return true, nil
}

// PruneReplaced removes this repository's record for reviewed, an entry whose
// StaleGitDir says that another repository's checkout took over the path. It
// never touches that checkout. guard runs under the repository lock and calls
// prune when the record holds nothing worth keeping. The record stays, and guard
// does not run, when the path or any registration changed since the review.
//
// Other checkouts are probed before the lock is taken, so a stalled one cannot
// hold it. Under the lock only this path is probed again.
func (r *Repository) PruneReplaced(ctx context.Context, reviewed Entry, guard func(prune func() error) error) error {
	inventory, admin, err := r.inspect(ctx)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(inventory.Entries, func(entry Entry) bool {
		return entry.Path == reviewed.Path && entry.StaleGitDir != "" && entry.StaleGitDir == reviewed.StaleGitDir &&
			entry.DotGitTarget == reviewed.DotGitTarget && entry.StaleInside == ""
	}) {
		return nil
	}
	if info, err := os.Lstat(reviewed.Path); err != nil || info.Mode()&os.ModeSymlink != 0 {
		return err
	}
	return r.WithLock(ctx, func(s *Scope) error {
		if err := s.rejectCreation(); err != nil {
			return err
		}
		current := r.buildAdminSnapshot()
		if current.err != nil || !sameAdminSnapshot(admin, current) {
			return current.err
		}
		if _, err := os.Lstat(filepath.Join(reviewed.StaleGitDir, "locked")); !errors.Is(err, os.ErrNotExist) {
			return err
		}
		probe, err := r.probeCheckoutFresh(ctx, reviewed.Path)
		if err != nil || probe.owner == nil || probe.dotGitTarget != reviewed.DotGitTarget {
			return err
		}
		return guard(func() error { return r.discardRecord(reviewed.StaleGitDir) })
	})
}

// discardRecord moves the record away before it deletes anything, so Git never
// sees half of it, even when the deletion fails.
func (r *Repository) discardRecord(gitDir string) error {
	trash, err := os.MkdirTemp(r.commonDir, "kwt-discarded-*")
	if err != nil {
		return fmt.Errorf("remove stale worktree registration: %w", err)
	}
	renameErr := os.Rename(gitDir, filepath.Join(trash, filepath.Base(gitDir)))
	if err := errors.Join(renameErr, os.RemoveAll(trash)); err != nil {
		return fmt.Errorf("remove stale worktree registration: %w", err)
	}
	return nil
}
