package worktree

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.kenn.io/kit/fslink"

	"go.kenn.io/kwt/internal/utils"
)

// registeredPathsTimeout bounds the wait for all repositories together. It is
// short because the other repositories only add protection to a removal.
const registeredPathsTimeout = 2 * time.Second

// registeredPathsTracker has its own slots, so repositories that do not answer
// cannot use up those of the repository that is being changed.
var registeredPathsTracker = newProbeFlightTracker(
	defaultProbeActiveSlots,
	defaultMaxStalledProbes,
	func(root string) checkoutProbe {
		return checkoutProbe{path: root, registeredPaths: readRegisteredPaths(root)}
	},
)

// RegisteredPaths lists the linked worktree folders that Git records for the
// repositories at roots. It reads only their administrative files: it does not
// run Git or open a linked checkout, and a listed folder can be gone. A
// repository that cannot be read or does not answer in time adds nothing. While
// it is still not answering, later calls skip it without waiting.
func RegisteredPaths(ctx context.Context, roots []string) []string {
	probes, err := registeredPathsTracker.probeAllFresh(ctx, roots, registeredPathsTimeout)
	if err != nil {
		return nil
	}
	var paths []string
	for _, probe := range probes {
		paths = append(paths, probe.registeredPaths...)
	}
	return paths
}

func readRegisteredPaths(root string) []string {
	commonDir := doProbeCheckout(root).dotGitTarget
	if commonDir == "" {
		commonDir = root // A bare repository has no .git.
	}
	if data, err := fslink.ReadFile(filepath.Join(commonDir, "commondir")); err == nil {
		linked := strings.TrimSpace(string(data))
		if !filepath.IsAbs(linked) {
			linked = filepath.Join(commonDir, linked)
		}
		commonDir = linked
	}
	// Git can record paths relative to the resolved administrative directory.
	worktrees := filepath.Join(utils.CanonicalPath(commonDir), "worktrees")
	entries, err := os.ReadDir(worktrees)
	if err != nil {
		return nil
	}
	var paths []string
	for _, entry := range entries {
		// One damaged record must not hide the others.
		if path, ok, err := readWorktreeAdminBacklink(filepath.Join(worktrees, entry.Name())); err == nil && ok {
			paths = append(paths, path)
		}
	}
	return paths
}

// rejectOtherWorktrees refuses a removal that would delete one of the listed
// linked worktrees inside target's folder. rejectNestedWorktrees has already
// refused for those that this repository registers. Force does not skip this
// check, for the same reason.
func (s *Scope) rejectOtherWorktrees(ctx context.Context, listed []string, path string, target Entry, targetKey string) error {
	roots := []string{targetKey, lexicalProbeKey(path), lexicalProbeKey(target.Path)}
	inside := func(key string) bool {
		return slices.ContainsFunc(roots, func(root string) bool { return keyInside(key, root) })
	}
	// Select by the path as written, so that worktrees elsewhere, perhaps on a
	// drive that does not answer, are never touched. Some filesystems ignore
	// letter case; the resolved key below settles what this lets through.
	var candidates []string
	for _, other := range listed {
		folded := strings.ToLower(lexicalProbeKey(other))
		if slices.ContainsFunc(roots, func(root string) bool { return keyInside(folded, strings.ToLower(root)) }) {
			candidates = append(candidates, other)
		}
	}
	probes, err := s.repo.probeCheckoutsFresh(ctx, candidates)
	if err != nil {
		return err
	}
	if err := s.repo.locateTimedOutCheckouts(ctx, probes); err != nil {
		return err
	}
	// Keyed by the resolved path, because two records can spell one path
	// differently.
	found := make(map[string]otherWorktree)
	for _, probe := range probes {
		if !inside(probe.comparableKey) {
			continue
		}
		if probe.unreadable {
			found[probe.comparableKey] = otherWorktree{path: probe.path}
			continue
		}
		// A full clone has a .git folder. A .git file can also belong to a
		// submodule, or be left over from a worktree that was moved away, so its
		// record must name this folder in return. A missing record can be on a
		// drive that is not connected now, and then its name has to be enough.
		records := filepath.Dir(probe.dotGitTarget)
		recordMissing := !probe.dotGitTargetIsDir && filepath.Base(records) == "worktrees"
		if !probe.dotGitExists || probe.dotGitIsDir || probe.owner == nil && !recordMissing {
			continue
		}
		owner := filepath.Dir(records)
		if base := filepath.Base(owner); base == ".git" || base == ".bare" {
			owner = filepath.Dir(owner)
		}
		found[probe.comparableKey] = otherWorktree{path: probe.path, owner: owner}
	}
	if len(found) == 0 {
		return nil
	}
	return otherWorktreesError(path, target, found)
}

// otherWorktree has no owner when kwt cannot read the folder.
type otherWorktree struct{ path, owner string }

// otherWorktreesError follows nestedRemovalError: inner paths first, relative
// where possible.
func otherWorktreesError(path string, target Entry, found map[string]otherWorktree) *ConditionError {
	var shown, unreadable []string
	for _, other := range found {
		inner := other.path
		for _, root := range []string{target.Path, path} {
			if relative, err := filepath.Rel(filepath.FromSlash(root), inner); err == nil && filepath.IsLocal(relative) {
				inner = relative
				break
			}
		}
		if other.owner == "" {
			unreadable = append(unreadable, fmt.Sprintf("'%s'", inner))
		} else {
			shown = append(shown, fmt.Sprintf("'%s' (worktree of %s)", inner, other.owner))
		}
	}
	if len(unreadable) > 0 {
		slices.Sort(unreadable)
		return &ConditionError{Reason: ReasonNestedWorktree, Path: path, message: fmt.Sprintf(
			"check %s first; kwt cannot read what is recorded there as a worktree of another repository, inside %s",
			strings.Join(unreadable, ", "), path)}
	}
	slices.Sort(shown)
	pronoun, verb := "it", "it is"
	if len(shown) > 1 {
		pronoun, verb = "them", "they are"
	}
	return &ConditionError{Reason: ReasonNestedWorktree, Path: path, message: fmt.Sprintf(
		"remove %s first, or move %s with git worktree move; %s inside %s", strings.Join(shown, ", "), pronoun, verb, path)}
}
