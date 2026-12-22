package status

import (
	"cmp"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/service"
	"go.kenn.io/kwt/worktree"
)

// LandCheck is a snapshot of committed history and local edits, not a merge prediction.
type LandCheck struct {
	Source              LandWorktree    `json:"source"`
	Target              LandWorktree    `json:"target"`
	Ancestry            string          `json:"ancestry"`
	OperationInProgress string          `json:"operation_in_progress,omitempty"`
	SourceChanges       []FileChange    `json:"source_changes"`
	TargetCollisions    []LandCollision `json:"target_collisions"`
	TargetUnrelated     []FileChange    `json:"target_unrelated"`
	ObservedAt          time.Time       `json:"observed_at"`
}

type LandWorktree struct {
	CommonDir  string `json:"common_dir"`
	Generation string `json:"generation"`
	Path       string `json:"path"`
	Head       string `json:"head"`
	Branch     string `json:"branch"`
}

type LandCollision struct {
	FileChange
	IncomingPaths []string `json:"incoming_paths"`
}

func CheckLand(ctx context.Context, source, target string, names []string) (LandCheck, error) {
	return checkLand(ctx, source, target, names, collectLandChanges)
}

func collectLandChanges(ctx context.Context, path string, names []string) (ChangeSet, error) {
	return collectChanges(ctx, path, names, func(ctx context.Context, path string, names []string) ([]byte, error) {
		return runCollectChangesGit(ctx, path, names, "--ignore-submodules=none")
	})
}

func checkLand(ctx context.Context, source, target string, names []string,
	collect func(context.Context, string, []string) (ChangeSet, error),
) (LandCheck, error) {
	if !filepath.IsAbs(source) || !filepath.IsAbs(target) || utils.PathKey(source) == utils.PathKey(target) {
		return LandCheck{}, inspectionInvalid("expected two distinct worktree paths")
	}
	op, cancel := context.WithTimeout(ctx, collectChangesTimeout)
	defer cancel()
	result, err := inspectLand(op, source, target, names, collect)
	if expired := inspectionExpiredContext(ctx, op); expired != nil {
		return LandCheck{}, expired
	}
	if err != nil {
		if _, ok := errors.AsType[*service.Error](err); !ok {
			err = inspectionFailure(err)
		}
		return LandCheck{}, err
	}
	return result, nil
}

func landGit(g *git.Git, args ...string) (string, error) {
	data, err := g.RunBytesWithEnvironment(map[string]string{
		"GIT_OPTIONAL_LOCKS": "0", "GIT_NO_LAZY_FETCH": "1", "LC_ALL": "C",
	}, args...)
	return string(data), err
}

func readLandHead(g *git.Git, path, role string) (LandWorktree, error) {
	oid, err := landGit(g, "rev-parse", "--verify", "-q", "HEAD^{commit}")
	if err != nil {
		if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() == 1 {
			return LandWorktree{}, inspectionInvalid(role + " has no HEAD commit")
		}
		return LandWorktree{}, err
	}
	ref, err := landGit(g, "symbolic-ref", "-q", "HEAD")
	if err != nil {
		if exit, ok := errors.AsType[*exec.ExitError](err); !ok || exit.ExitCode() != 1 {
			return LandWorktree{}, err
		}
	}
	branch := strings.TrimSpace(ref)
	if role == "target" && !strings.HasPrefix(branch, "refs/heads/") {
		return LandWorktree{}, inspectionInvalid("target must have a branch checked out")
	}
	return LandWorktree{Path: path, Head: strings.TrimSpace(oid), Branch: strings.TrimPrefix(branch, "refs/heads/")}, nil
}

func landHistory(g *git.Git, target, source string) (string, []string, error) {
	if target == source {
		return "equal", nil, nil
	}
	revisions := target + "..." + source
	out, err := landGit(g, "rev-list", "--left-right", "--count", revisions, "--")
	if err != nil {
		return "", nil, err
	}
	left, right, _ := strings.Cut(strings.TrimSpace(out), "\t")
	targetOnly, err := strconv.ParseUint(left, 10, 64)
	if err != nil {
		return "", nil, err
	}
	sourceOnly, err := strconv.ParseUint(right, 10, 64)
	if err != nil {
		return "", nil, err
	}
	if sourceOnly == 0 {
		return "source_contained", nil, nil
	}
	ancestry := "fast_forward"
	if targetOnly != 0 {
		ancestry = "diverged"
	}
	diffRevisions := []string{revisions}
	if ancestry == "diverged" {
		_, baseErr := landGit(g, "merge-base", target, source)
		if baseErr != nil {
			if exit, ok := errors.AsType[*exec.ExitError](baseErr); !ok || exit.ExitCode() != 1 {
				return "", nil, baseErr
			}
			diffRevisions = []string{target, source}
		}
	}
	args := []string{"diff", "--no-ext-diff", "--no-textconv", "--no-renames", "--ignore-submodules=none", "--name-only", "-z"}
	args = append(args, diffRevisions...)
	args = append(args, "--")
	diff, err := landGit(g, args...)
	if err != nil || diff == "" {
		return ancestry, nil, err
	}
	body, ok := strings.CutSuffix(diff, "\x00")
	if !ok || !utf8.ValidString(body) {
		return "", nil, inspectionFailure(nil)
	}
	paths := strings.Split(body, "\x00")
	slices.Sort(paths)
	return ancestry, paths, nil
}

func (result *LandCheck) classify(ctx context.Context, files []FileChange, incoming []string, ignoreCase bool) error {
	result.TargetCollisions = []LandCollision{}
	result.TargetUnrelated = []FileChange{}
	type pathEntry struct{ key, original string }
	compared := make([]pathEntry, len(incoming))
	for i, path := range incoming {
		key := strings.TrimSuffix(path, "/")
		if ignoreCase {
			key = strings.ToLower(key)
		}
		compared[i] = pathEntry{key, path}
	}
	slices.SortFunc(compared, func(a, b pathEntry) int { return cmp.Compare(a.key, b.key) })
	lookup := func(path string, matches []string) []string {
		path = strings.TrimSuffix(path, "/")
		if ignoreCase {
			path = strings.ToLower(path)
		}
		addExact := func(key string) {
			i := sort.Search(len(compared), func(i int) bool { return compared[i].key >= key })
			for i < len(compared) && compared[i].key == key {
				matches = append(matches, compared[i].original)
				i++
			}
		}
		addExact(path)
		for i := 0; i < len(path); i++ {
			if path[i] == '/' {
				addExact(path[:i])
			}
		}
		prefix := path + "/"
		i := sort.Search(len(compared), func(i int) bool { return compared[i].key >= prefix })
		for i < len(compared) && strings.HasPrefix(compared[i].key, prefix) {
			matches = append(matches, compared[i].original)
			i++
		}
		return matches
	}
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		matches := lookup(file.Path, []string{})
		if file.OriginalPath != "" {
			matches = lookup(file.OriginalPath, matches)
		}
		slices.Sort(matches)
		matches = slices.Compact(matches)
		if len(matches) == 0 && file.Index != FileStateConflicted && file.Worktree != FileStateConflicted {
			result.TargetUnrelated = append(result.TargetUnrelated, file)
		} else {
			result.TargetCollisions = append(result.TargetCollisions, LandCollision{file, matches})
		}
	}
	return nil
}

func inspectLand(ctx context.Context, source, target string, names []string,
	collect func(context.Context, string, []string) (ChangeSet, error),
) (LandCheck, error) {
	if _, err := os.Stat(target); errors.Is(err, os.ErrNotExist) {
		return LandCheck{}, service.NewError(service.NotFound, "target is not a worktree", false, nil, err)
	} else if err != nil {
		return LandCheck{}, err
	}
	repo, err := git.NewForInventory(ctx, target, names).WorktreeRepository(ctx, nil)
	if err != nil {
		if _, ok := errors.AsType[*exec.ExitError](err); ok && worktree.IsCheckoutAbsent(err) {
			return LandCheck{}, service.NewError(service.NotFound, "target is not a worktree", false, nil, err)
		}
		return LandCheck{}, err
	}
	src, err := observeLand(ctx, repo, source, "source", names)
	if err != nil {
		return LandCheck{}, err
	}
	dst, err := observeLand(ctx, repo, target, "target", names)
	if err != nil {
		return LandCheck{}, err
	}
	pending, err := collect(ctx, source, names)
	if err != nil {
		return LandCheck{}, err
	}
	local, err := collect(ctx, target, names)
	if err != nil {
		return LandCheck{}, err
	}
	for _, files := range [][]FileChange{pending.Files, local.Files} {
		for _, file := range files {
			if !utf8.ValidString(file.Path) || !utf8.ValidString(file.OriginalPath) {
				return LandCheck{}, inspectionFailure(nil)
			}
		}
	}
	caseConfig, err := landGit(git.NewForInventory(ctx, target, names), "config", "--bool", "--get", "core.ignorecase")
	if err != nil {
		if exit, ok := errors.AsType[*exec.ExitError](err); !ok || exit.ExitCode() != 1 {
			return LandCheck{}, err
		}
	}
	ignoreCase := strings.TrimSpace(caseConfig) == "true"
	ancestry, incoming, err := landHistory(git.NewForInventory(ctx, target, names), dst.Head, src.Head)
	if err != nil {
		return LandCheck{}, err
	}
	result := LandCheck{
		Source: src.LandWorktree, Target: dst.LandWorktree,
		SourceChanges: pending.Files, Ancestry: ancestry,
		OperationInProgress: dst.operationInProgress,
	}
	if err := result.classify(ctx, local.Files, incoming, ignoreCase); err != nil {
		return LandCheck{}, err
	}
	for _, before := range []landObservation{src, dst} {
		after, err := observeLand(ctx, repo, before.Path, before.role, names)
		if err != nil && !service.IsCode(err, service.InvalidRequest) && !service.IsCode(err, service.NotFound) && !inspectionRegistrationDidChange(err) {
			return LandCheck{}, err
		}
		if err != nil || before != after {
			return LandCheck{}, inspectionRegistrationChanged(before.role+" registration or HEAD changed during inspection", err)
		}
	}
	result.ObservedAt = time.Now().UTC()
	return result, nil
}

type landObservation struct {
	LandWorktree
	worktree.WorktreeObservation
	role                string
	operationInProgress string
}

func readLandOperationInProgress(g *git.Git) (string, error) {
	for _, op := range []struct {
		ref, name string
	}{
		{"MERGE_HEAD", "merge"},
		{"CHERRY_PICK_HEAD", "cherry_pick"},
		{"REVERT_HEAD", "revert"},
	} {
		_, err := landGit(g, "rev-parse", "--verify", "-q", op.ref)
		if err == nil {
			return op.name, nil
		}
		if exit, ok := errors.AsType[*exec.ExitError](err); !ok || exit.ExitCode() != 1 {
			return "", err
		}
	}
	return "", nil
}

func observeLand(ctx context.Context, repo *worktree.Repository, path, role string, names []string) (landObservation, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if errors.Is(err, os.ErrNotExist) {
		return landObservation{}, service.NewError(service.NotFound, role+" is not an exact worktree of the target repository", false, nil, err)
	}
	if err != nil {
		return landObservation{}, err
	}
	reg, err := repo.ObserveWorktree(ctx, resolved)
	if err != nil {
		return landObservation{}, err
	}
	if !reg.Live {
		return landObservation{}, service.NewError(service.NotFound, role+" is not an exact worktree of the target repository", false, nil, nil)
	}
	if reg.GenerationStatus != worktree.GenerationValid && reg.GenerationStatus != worktree.GenerationMissing {
		return landObservation{}, inspectionFailure(nil)
	}
	g := git.NewForInventory(ctx, path, names)
	head, err := readLandHead(g, path, role)
	head.CommonDir = reg.CommonDir
	head.Generation = reg.Generation
	if err != nil {
		return landObservation{}, err
	}
	var op string
	if role == "target" {
		op, err = readLandOperationInProgress(g)
		if err != nil {
			return landObservation{}, err
		}
	}
	return landObservation{LandWorktree: head, WorktreeObservation: reg, role: role, operationInProgress: op}, nil
}
