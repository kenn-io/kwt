package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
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
