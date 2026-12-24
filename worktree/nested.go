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
	owners := make(map[string]string)
	for _, probe := range probes {
		if !inside(probe.comparableKey) {
			continue
		}
		// A full clone has a .git folder. A submodule has a .git file, but it
		// does not name a worktree record.
		records := filepath.Dir(probe.dotGitTarget)
		switch {
		case probe.unreadable:
			owners[probe.path] = "another repository"
		case probe.dotGitExists && !probe.dotGitIsDir && filepath.Base(records) == "worktrees":
			owner := filepath.Dir(records)
			if base := filepath.Base(owner); base == ".git" || base == ".bare" {
				owner = filepath.Dir(owner)
			}
			owners[probe.path] = owner
		}
	}
	if len(owners) == 0 {
		return nil
	}
	return otherWorktreesError(path, target, owners)
}

// otherWorktreesError follows nestedRemovalError: inner paths first, relative
// where possible.
func otherWorktreesError(path string, target Entry, owners map[string]string) *ConditionError {
	shown := make([]string, 0, len(owners))
	for inner, owner := range owners {
		for _, root := range []string{target.Path, path} {
			if relative, err := filepath.Rel(filepath.FromSlash(root), inner); err == nil && filepath.IsLocal(relative) {
				inner = relative
				break
			}
		}
		shown = append(shown, fmt.Sprintf("'%s' (worktree of %s)", inner, owner))
	}
	slices.Sort(shown)
	pronoun, verb := "it", "it is"
	if len(shown) > 1 {
		pronoun, verb = "them", "they are"
	}
	return &ConditionError{Reason: ReasonNestedWorktree, Path: path, message: fmt.Sprintf(
		"remove %s first, or move %s with git worktree move; %s inside %s", strings.Join(shown, ", "), pronoun, verb, path)}
}
