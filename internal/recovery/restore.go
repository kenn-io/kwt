package recovery

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/pullrequest"
	"go.kenn.io/kwt/internal/registry"
	"go.kenn.io/kwt/internal/template"
	"go.kenn.io/kwt/internal/tmux"
	repositoryurl "go.kenn.io/kwt/internal/url"
	"go.kenn.io/kwt/internal/utils"
	shared "go.kenn.io/kwt/worktree"
)

// RestoreOptions configures restoring a trashed worktree.
type RestoreOptions struct {
	TargetPath     string
	DryRun         bool
	ProtectedNames []string
	RegistryDir    string
	ProvenancePath string
}

// RestoreResult describes the outcome of restoring a trashed worktree.
type RestoreResult struct {
	ID                 string `json:"id"`
	Path               string `json:"path"`
	Branch             string `json:"branch,omitempty"`
	HeadCommit         string `json:"head_commit,omitempty"`
	Detached           bool   `json:"detached,omitempty"`
	BranchRecreated    bool   `json:"branch_recreated,omitempty"`
	DetachedOnRestore  bool   `json:"detached_on_restore,omitempty"`
	ProvenanceRestored bool   `json:"provenance_restored,omitempty"`
	Note               string `json:"note,omitempty"`
	DryRun             bool   `json:"dry_run,omitempty"`
}

// Restore moves a trashed worktree back into place under creation lease and
// repository lock coordination, repairs its Git registration and any submodule
// links, restores registry/PR provenance protections, and removes the trash entry.
func (s *Store) Restore(ctx context.Context, id string, opts RestoreOptions) (RestoreResult, error) {
	if opts.DryRun {
		return s.restoreInternal(ctx, id, opts)
	}
	var res RestoreResult
	err := s.withLock(ctx, func() error {
		var innerErr error
		res, innerErr = s.restoreInternal(ctx, id, opts)
		return innerErr
	})
	return res, err
}

func (s *Store) restoreInternal(ctx context.Context, id string, opts RestoreOptions) (RestoreResult, error) {
	m, err := s.Load(id)
	if err != nil {
		return RestoreResult{}, err
	}
	if err := verifyRealDir(m.TrashCheckoutPath, "trashed checkout"); err != nil {
		return RestoreResult{}, err
	}
	if err := verifyRealDir(m.TrashGitDirPath, "trashed gitdir"); err != nil {
		return RestoreResult{}, err
	}
	if err := verifyRealDir(m.CommonDir, "repository common directory"); err != nil {
		return RestoreResult{}, err
	}
	if strings.TrimSpace(m.RepositoryRoot) == "" {
		return RestoreResult{}, fmt.Errorf("trash manifest %s has an empty repository root", m.ID)
	}
	if err := verifyRealDir(m.RepositoryRoot, "repository root"); err != nil {
		return RestoreResult{}, err
	}

	destPath := strings.TrimSpace(opts.TargetPath)
	if destPath == "" {
		destPath = m.OriginalPath
	}
	destPath, err = filepath.Abs(destPath)
	if err != nil {
		return RestoreResult{}, fmt.Errorf("resolve destination path: %w", err)
	}
	destPath = filepath.Clean(destPath)
	if _, err := os.Lstat(destPath); !errors.Is(err, os.ErrNotExist) {
		if err == nil {
			return RestoreResult{}, fmt.Errorf("%w: %s", ErrTargetExists, destPath)
		}
		return RestoreResult{}, fmt.Errorf("inspect destination path %s: %w", destPath, err)
	}

	repoGit := git.NewForInventory(ctx, m.RepositoryRoot, opts.ProtectedNames)
	actualCommonOut, err := repoGit.RunWithContext(ctx, "rev-parse", "--git-common-dir")
	if err != nil {
		return RestoreResult{}, fmt.Errorf("verify repository common dir for %s: %w", m.RepositoryRoot, err)
	}
	actualCommonDir := strings.TrimSpace(actualCommonOut)
	if !filepath.IsAbs(actualCommonDir) {
		actualCommonDir = filepath.Join(m.RepositoryRoot, actualCommonDir)
	}
	if !isSamePath(actualCommonDir, m.CommonDir) {
		return RestoreResult{}, fmt.Errorf("repository root %s resolves to %s instead of recorded common dir %s", m.RepositoryRoot, actualCommonDir, m.CommonDir)
	}
	wtRepo, err := repoGit.WorktreeRepository(ctx, nil)
	if err != nil {
		return RestoreResult{}, fmt.Errorf("open repository %s: %w", m.RepositoryRoot, err)
	}

	res := RestoreResult{
		ID:         m.ID,
		Path:       destPath,
		Branch:     m.Branch,
		HeadCommit: m.HeadCommit,
		Detached:   m.Detached,
		DryRun:     opts.DryRun,
	}

	if opts.DryRun {
		if !m.Detached && m.Branch != "" && m.HeadCommit != "" {
			branchOID, checkedOut, checkErr := inspectBranchForRestore(ctx, repoGit, m.CommonDir, m.Branch)
			if checkErr == nil {
				switch {
				case branchOID == "":
					res.BranchRecreated = true
				case branchOID != m.HeadCommit || checkedOut:
					res.Detached = true
					res.DetachedOnRestore = true
					res.Note = fmt.Sprintf("branch %s moved or is checked out elsewhere; would restore detached at %s", m.Branch, shortSHA(m.HeadCommit))
				}
			}
		}
		return res, nil
	}

	var reg *registry.Registry
	if opts.RegistryDir != "" {
		reg, err = registry.NewAt(opts.RegistryDir)
	} else {
		reg, err = registry.New()
	}
	if err != nil {
		return RestoreResult{}, fmt.Errorf("open worktree registry: %w", err)
	}
	releaseLease, acquired, err := reg.AcquireCreation(destPath)
	if err != nil {
		return RestoreResult{}, fmt.Errorf("acquire creation lease for %s: %w", destPath, err)
	}
	if !acquired {
		return RestoreResult{}, fmt.Errorf("another operation is creating %s", destPath)
	}
	defer func() {
		_ = releaseLease()
	}()

	var generation string
	if err := wtRepo.WithLock(ctx, func(scope *shared.Scope) error {
		if err := scope.RejectCreation(); err != nil {
			return err
		}
		if _, statErr := os.Lstat(destPath); !errors.Is(statErr, os.ErrNotExist) {
			if statErr == nil {
				return fmt.Errorf("%w: %s", ErrTargetExists, destPath)
			}
			return fmt.Errorf("inspect destination path %s: %w", destPath, statErr)
		}
		existingEntries, listErr := scope.List(ctx, shared.IdentityPolicy{})
		if listErr != nil {
			return fmt.Errorf("inspect existing worktree registrations: %w", listErr)
		}
		for _, entry := range existingEntries {
			if isSamePath(entry.Path, destPath) {
				return fmt.Errorf("a Git worktree registration already exists for %s; run `kwt doctor --fix` first", destPath)
			}
		}
		if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
			return fmt.Errorf("create parent directory for %s: %w", destPath, err)
		}

		// Step 1: Pick an unused administrative directory under <commonDir>/worktrees.
		worktreesDir := filepath.Join(m.CommonDir, "worktrees")
		if err := os.MkdirAll(worktreesDir, 0o755); err != nil {
			return fmt.Errorf("create worktrees admin directory: %w", err)
		}
		newGitDir, err := chooseWorktreeAdminDir(worktreesDir, filepath.Base(m.OriginalGitDir))
		if err != nil {
			return err
		}

		// Step 2: Move checkout back to destPath atomically (same filesystem).
		if err := os.Rename(m.TrashCheckoutPath, destPath); err != nil {
			return fmt.Errorf("move trashed worktree to %s (must be on same filesystem as %s): %w", destPath, m.TrashCheckoutPath, err)
		}

		// Step 3: Move administrative gitdir back into <commonDir>/worktrees/<name>.
		if err := os.Rename(m.TrashGitDirPath, newGitDir); err != nil {
			_ = os.Rename(destPath, m.TrashCheckoutPath)
			return fmt.Errorf("restore worktree gitdir: %w", err)
		}

		rollbackMoved := func() {
			if res.BranchRecreated && res.Branch != "" && !isUnbornOID(m.HeadCommit) {
				cleanupCtx := context.WithoutCancel(ctx)
				_, _ = repoGit.RunWithContext(cleanupCtx, "--git-dir="+m.CommonDir, "-c", "core.hooksPath=/dev/null", "update-ref", "-d", "refs/heads/"+res.Branch, m.HeadCommit)
			}
			_ = os.Rename(newGitDir, m.TrashGitDirPath)
			_ = os.Rename(destPath, m.TrashCheckoutPath)
		}

		// Step 4: Rewrite .git and gitdir backlinks cleanly.
		if err := writeWorktreeBacklinks(destPath, newGitDir); err != nil {
			rollbackMoved()
			return err
		}

		// Step 5: Repair submodule links if present.
		if m.HasSubmodules {
			if err := repairRestoredSubmodules(ctx, repoGit, m, destPath, newGitDir); err != nil {
				res.Note = appendNote(res.Note, fmt.Sprintf("submodule repair warning: %v", err))
			}
		}

		// Step 6: Reattach or recreate branch safely (hooks disabled), and restore
		// saved upstream/push configuration when recreating a deleted branch.
		if err := reconcileRestoredBranch(ctx, existingEntries, repoGit, m, destPath, &res); err != nil {
			rollbackMoved()
			return err
		}

		// Step 7: Ensure a valid durable kwt-generation marker exists.
		gen, err := ensureGenerationFile(newGitDir)
		if err != nil {
			rollbackMoved()
			return err
		}
		generation = gen

		// Step 8: Establish pull-request provenance protection BEFORE
		// completing recovery so an imported PR can never be opened unprotected.
		var rollbackProvenance func()
		if m.Provenance != nil && m.ProvenanceKey != "" {
			provPath := opts.ProvenancePath
			if provPath == "" {
				provPath = pullrequest.DefaultStorePath()
			}
			provStore := pullrequest.NewFileStore(provPath)
			restoredProv := rebuildRestoredProvenance(*m.Provenance, destPath, generation, res.Branch, res.Detached)
			var savedBefore map[string]pullrequest.Provenance
			var writtenKey string
			if err := provStore.Update(ctx, func(records map[string]pullrequest.Provenance) error {
				savedBefore = make(map[string]pullrequest.Provenance, len(records))
				for k, v := range records {
					savedBefore[k] = v
				}
				key := m.ProvenanceKey
				if existing, exists := records[key]; exists {
					if !provenanceMatchesWorkspace(existing, m.Provenance.Workspace.Generation, generation, m.OriginalPath, destPath) {
						// Preserve a genuinely different live import under the original
						// key while protecting this recovered checkout separately.
						key = m.ProvenanceKey + ":recovered:" + m.ID
					}
				}
				// Remove any stale duplicate records pointing to this exact workspace
				// generation or destination path so repeated remove/recover cycles
				// never create ambiguous provenance entries.
				for otherKey, other := range records {
					if otherKey == key {
						continue
					}
					if provenanceMatchesWorkspace(other, m.Provenance.Workspace.Generation, generation, m.OriginalPath, destPath) {
						delete(records, otherKey)
					}
				}
				records[key] = restoredProv
				writtenKey = key
				res.ProvenanceRestored = true
				return nil
			}); err != nil {
				rollbackMoved()
				return fmt.Errorf("restore pull-request provenance protection: %w", err)
			}
			rollbackProvenance = func() {
				cleanupCtx := context.WithoutCancel(ctx)
				_ = provStore.Update(cleanupCtx, func(records map[string]pullrequest.Provenance) error {
					if writtenKey != "" {
						delete(records, writtenKey)
					}
					for k, v := range savedBefore {
						records[k] = v
					}
					return nil
				})
				res.ProvenanceRestored = false
			}
		}

		// Step 9: Restore registry entry (preserving UnreviewedRemoteSource) inside
		// the repository lock — matching Remove/Prune lock ordering (repo lock ->
		// registry lock) — so a registry write failure rolls back cleanly instead of
		// discarding UnreviewedRemoteSource protection or deleting the trash manifest.
		regBranch := res.Branch
		if res.Detached {
			regBranch = "HEAD"
		}
		if err := reg.Register(&registry.WorktreeEntry{
			Repository:             m.RegistryRepository,
			Branch:                 regBranch,
			Path:                   destPath,
			Hash:                   res.HeadCommit,
			IsMain:                 false,
			RegisteredAt:           time.Now(),
			Generation:             generation,
			UnreviewedRemoteSource: m.UnreviewedRemoteSource,
		}); err != nil {
			if rollbackProvenance != nil {
				rollbackProvenance()
			}
			rollbackMoved()
			return fmt.Errorf("register restored worktree: %w", err)
		}
		return nil
	}); err != nil {
		return RestoreResult{}, err
	}

	// Step 10: Clean up empty trash entry dirs, delete pin ref, and delete manifest.
	removeEmptyTrashParent(m.TrashCheckoutPath, m.ID)
	removeEmptyTrashParent(m.TrashGitDirPath, m.ID)
	pinOID := m.PinOID
	if pinOID == "" {
		pinOID = m.HeadCommit
	}
	if err := deletePinRef(ctx, m.CommonDir, m.PinRef, pinOID, opts.ProtectedNames); err != nil {
		res.Note = appendNote(res.Note, fmt.Sprintf("delete trash pin ref: %v", err))
	} else if err := os.Remove(filepath.Join(s.dir, m.ID+".json")); err != nil && !errors.Is(err, os.ErrNotExist) {
		res.Note = appendNote(res.Note, fmt.Sprintf("remove trash manifest: %v", err))
	}

	return res, nil
}

func verifyRealDir(p, label string) error {
	if p == "" {
		return fmt.Errorf("%s path is empty", label)
	}
	info, err := os.Lstat(p)
	if err != nil {
		return fmt.Errorf("inspect %s %s: %w", label, p, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("%s %s is not a real directory", label, p)
	}
	return nil
}

func chooseWorktreeAdminDir(worktreesDir, preferred string) (string, error) {
	base := preferred
	if base == "" || base == "." || base == ".." || strings.ContainsAny(base, `/\`) {
		base = "restored"
	}
	candidate := filepath.Join(worktreesDir, base)
	if _, err := os.Lstat(candidate); errors.Is(err, os.ErrNotExist) {
		return candidate, nil
	}
	for i := 1; i <= 1000; i++ {
		candidate = filepath.Join(worktreesDir, fmt.Sprintf("%s-restored-%d", base, i))
		if _, err := os.Lstat(candidate); errors.Is(err, os.ErrNotExist) {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("could not allocate worktree admin directory under %s", worktreesDir)
}

func writeWorktreeBacklinks(destPath, gitDir string) error {
	dotGit := filepath.Join(destPath, ".git")
	if info, err := os.Lstat(dotGit); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || info.IsDir() {
			return fmt.Errorf("unexpected .git entry at %s", dotGit)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := writeAtomicFile(dotGit, []byte("gitdir: "+filepath.ToSlash(gitDir)+"\n"), 0o644); err != nil {
		return fmt.Errorf("write restored .git file: %w", err)
	}
	if err := writeAtomicFile(filepath.Join(gitDir, "gitdir"), []byte(filepath.ToSlash(dotGit)+"\n"), 0o644); err != nil {
		return fmt.Errorf("write restored admin gitdir file: %w", err)
	}
	return nil
}

func writeAtomicFile(path string, data []byte, perm fs.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".kwt-backlink-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func inspectBranchForRestore(ctx context.Context, repoGit *git.Git, commonDir, branch string) (oid string, checkedOut bool, err error) {
	out, err := repoGit.RunWithContext(ctx, "--git-dir="+commonDir, "for-each-ref", "--format=%(objectname)", "refs/heads/"+branch)
	if err != nil {
		return "", false, err
	}
	oid = strings.TrimSpace(out)
	if oid == "" {
		return "", false, nil
	}
	wtOut, err := repoGit.RunWithContext(ctx, "--git-dir="+commonDir, "worktree", "list", "--porcelain")
	if err != nil {
		return oid, false, err
	}
	target := "branch refs/heads/" + branch
	for line := range strings.SplitSeq(wtOut, "\n") {
		if strings.TrimSpace(line) == target {
			return oid, true, nil
		}
	}
	return oid, false, nil
}

func reconcileRestoredBranch(
	ctx context.Context,
	existingEntries []shared.Entry,
	repoGit *git.Git,
	m Manifest,
	destPath string,
	res *RestoreResult,
) error {
	if m.Detached || m.Branch == "" {
		return nil
	}
	branchRef := "refs/heads/" + m.Branch
	out, err := repoGit.RunWithContext(ctx, "--git-dir="+m.CommonDir, "for-each-ref", "--format=%(objectname)", branchRef)
	if err != nil {
		return fmt.Errorf("check branch %s before restore: %w", m.Branch, err)
	}
	existingOID := strings.TrimSpace(out)
	heldElsewhere := branchHeldByOtherWorktree(ctx, repoGit, m.CommonDir, existingEntries, m.Branch, destPath)

	// Handle unborn HEAD explicitly: never pass an empty or all-zero OID to
	// `update-ref --no-deref HEAD`, and never collide with an existing or held branch.
	if isUnbornOID(m.HeadCommit) {
		if existingOID == "" && !heldElsewhere {
			if _, err := repoGit.RunWithContext(ctx, "-C", destPath, "-c", "core.hooksPath=/dev/null", "symbolic-ref", "HEAD", branchRef); err != nil {
				return fmt.Errorf("attach unborn HEAD to %s: %w", m.Branch, err)
			}
			return nil
		}
		altBranch, err := chooseUnusedBranchName(ctx, repoGit, m.CommonDir, existingEntries, m.Branch, m.ID)
		if err != nil {
			return err
		}
		if _, err := repoGit.RunWithContext(ctx, "-C", destPath, "-c", "core.hooksPath=/dev/null", "symbolic-ref", "HEAD", "refs/heads/"+altBranch); err != nil {
			return fmt.Errorf("attach unborn HEAD to %s: %w", altBranch, err)
		}
		res.Branch = altBranch
		res.Note = appendNote(res.Note, fmt.Sprintf("unborn branch %s is already in use; restored unborn on %s", m.Branch, altBranch))
		return nil
	}

	if existingOID == "" {
		if heldElsewhere {
			// Another unborn worktree or paused rebase already owns this branch name.
			if _, err := repoGit.RunWithContext(ctx, "-C", destPath, "-c", "core.hooksPath=/dev/null", "update-ref", "--no-deref", "HEAD", m.HeadCommit); err != nil {
				return fmt.Errorf("detach restored HEAD at %s: %w", shortSHA(m.HeadCommit), err)
			}
			res.Detached = true
			res.DetachedOnRestore = true
			res.Note = appendNote(res.Note, fmt.Sprintf("branch %s is held by another worktree; restored detached at %s", m.Branch, shortSHA(m.HeadCommit)))
			return nil
		}
		// Branch was deleted; recreate it atomically at the pinned HEAD commit.
		zeroOID := strings.Repeat("0", len(m.HeadCommit))
		if _, err := repoGit.RunWithContext(ctx, "--git-dir="+m.CommonDir, "-c", "core.hooksPath=/dev/null", "update-ref", branchRef, m.HeadCommit, zeroOID); err != nil {
			return fmt.Errorf("recreate branch %s at %s: %w", m.Branch, shortSHA(m.HeadCommit), err)
		}
		if _, err := repoGit.RunWithContext(ctx, "-C", destPath, "-c", "core.hooksPath=/dev/null", "symbolic-ref", "HEAD", branchRef); err != nil {
			return fmt.Errorf("attach restored HEAD to %s: %w", m.Branch, err)
		}
		res.BranchRecreated = true
		restoreRecreatedBranchConfig(ctx, repoGit, m, res)
		return nil
	}

	// Branch still exists. Only keep attached if it still points to HeadCommit
	// AND is not checked out (or mid-rebase) in another worktree.
	if existingOID == m.HeadCommit && !heldElsewhere {
		if _, err := repoGit.RunWithContext(ctx, "-C", destPath, "-c", "core.hooksPath=/dev/null", "symbolic-ref", "HEAD", branchRef); err != nil {
			return fmt.Errorf("attach restored HEAD to %s: %w", m.Branch, err)
		}
		return nil
	}

	// Detach HEAD at HeadCommit without altering working tree or index.
	if _, err := repoGit.RunWithContext(ctx, "-C", destPath, "-c", "core.hooksPath=/dev/null", "update-ref", "--no-deref", "HEAD", m.HeadCommit); err != nil {
		return fmt.Errorf("detach restored HEAD at %s: %w", shortSHA(m.HeadCommit), err)
	}
	res.Detached = true
	res.DetachedOnRestore = true
	res.Note = appendNote(res.Note, fmt.Sprintf("branch %s already exists elsewhere or moved; restored detached at %s", m.Branch, shortSHA(m.HeadCommit)))
	return nil
}

func isUnbornOID(oid string) bool {
	oid = strings.TrimSpace(oid)
	if oid == "" {
		return true
	}
	for _, r := range oid {
		if r != '0' {
			return false
		}
	}
	return true
}

// branchHeldByOtherWorktree checks committed worktrees, unborn worktrees, and
// paused rebases (rebase-merge/head-name and rebase-apply/head-name).
func branchHeldByOtherWorktree(
	ctx context.Context,
	repoGit *git.Git,
	commonDir string,
	entries []shared.Entry,
	branch, destPath string,
) bool {
	targetRef := "refs/heads/" + branch
	for _, entry := range entries {
		if isSamePath(entry.Path, destPath) {
			continue
		}
		if !entry.Detached && entry.Branch == branch {
			return true
		}
		gitDir := entry.GitDir
		if gitDir == "" && entry.IsMain {
			gitDir = commonDir
		}
		if gitDir == "" {
			continue
		}
		// Check symbolic HEAD directly (catches unborn worktrees whose Branch may be empty).
		if sym, err := repoGit.RunWithContext(ctx, "--git-dir="+gitDir, "symbolic-ref", "--quiet", "HEAD"); err == nil {
			if strings.TrimSpace(sym) == targetRef {
				return true
			}
		}
		// Check paused rebase state.
		for _, rebaseFile := range []string{
			filepath.Join(gitDir, "rebase-merge", "head-name"),
			filepath.Join(gitDir, "rebase-apply", "head-name"),
		} {
			if data, err := os.ReadFile(rebaseFile); err == nil {
				if strings.TrimSpace(string(data)) == targetRef {
					return true
				}
			}
		}
	}
	return false
}

func chooseUnusedBranchName(
	ctx context.Context,
	repoGit *git.Git,
	commonDir string,
	entries []shared.Entry,
	baseBranch, id string,
) (string, error) {
	suffix := id
	if len(suffix) > 8 {
		suffix = suffix[len(suffix)-8:]
	}
	for i := 0; i < 100; i++ {
		candidate := fmt.Sprintf("%s-recovered-%s", baseBranch, suffix)
		if i > 0 {
			candidate = fmt.Sprintf("%s-recovered-%s-%d", baseBranch, suffix, i)
		}
		out, err := repoGit.RunWithContext(ctx, "--git-dir="+commonDir, "for-each-ref", "--format=%(objectname)", "refs/heads/"+candidate)
		if err != nil {
			return "", err
		}
		if strings.TrimSpace(out) == "" && !branchHeldByOtherWorktree(ctx, repoGit, commonDir, entries, candidate, "") {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("could not allocate unused branch name for unborn recovery of %s", baseBranch)
}

// repairRestoredSubmodules updates submodule `.git` files and module
// `core.worktree` settings when the restored checkout path or worktree admin
// directory name changed.
func repairRestoredSubmodules(
	ctx context.Context,
	repoGit *git.Git,
	m Manifest,
	destPath, newGitDir string,
) error {
	oldGitDirLex := filepath.ToSlash(filepath.Clean(m.OriginalGitDir))
	oldGitDirKey := utils.PathKey(m.OriginalGitDir)
	oldModulesLex := strings.TrimSuffix(oldGitDirLex, "/") + "/modules/"
	oldModulesKey := strings.TrimSuffix(oldGitDirKey, "/") + "/modules/"
	commonModulesLex := strings.TrimSuffix(filepath.ToSlash(filepath.Clean(m.CommonDir)), "/") + "/modules/"
	commonModulesKey := strings.TrimSuffix(utils.PathKey(m.CommonDir), "/") + "/modules/"

	var firstErr error
	err := filepath.WalkDir(destPath, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if p == destPath {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() != ".git" {
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return nil
		}
		line := strings.TrimSpace(string(data))
		targetRaw, ok := strings.CutPrefix(line, "gitdir:")
		if !ok {
			return nil
		}
		targetRaw = strings.TrimSpace(targetRaw)
		if targetRaw == "" {
			return nil
		}
		subDir := filepath.Dir(p)
		relSub, relErr := filepath.Rel(destPath, subDir)
		if relErr != nil {
			return nil
		}
		origSubDir := filepath.Join(m.OriginalPath, relSub)
		resolvedTarget := targetRaw
		if !filepath.IsAbs(resolvedTarget) {
			resolvedTarget = filepath.Clean(filepath.Join(origSubDir, filepath.FromSlash(resolvedTarget)))
		} else {
			resolvedTarget = filepath.Clean(filepath.FromSlash(resolvedTarget))
		}
		targetLex := filepath.ToSlash(resolvedTarget)
		targetKey := utils.PathKey(resolvedTarget)

		var newModuleGitDir string
		switch {
		case strings.HasPrefix(targetLex, oldModulesLex):
			relMod := strings.TrimPrefix(targetLex, oldModulesLex)
			newModuleGitDir = filepath.Join(newGitDir, "modules", filepath.FromSlash(relMod))
		case strings.HasPrefix(targetKey, oldModulesKey):
			relMod := strings.TrimPrefix(targetKey, oldModulesKey)
			newModuleGitDir = filepath.Join(newGitDir, "modules", filepath.FromSlash(relMod))
		case strings.HasPrefix(targetLex, commonModulesLex) || strings.HasPrefix(targetKey, commonModulesKey):
			newModuleGitDir = resolvedTarget
		default:
			return nil
		}
		if _, statErr := os.Stat(newModuleGitDir); statErr != nil {
			return nil
		}
		if err := writeAtomicFile(p, []byte("gitdir: "+filepath.ToSlash(newModuleGitDir)+"\n"), 0o644); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			return nil
		}
		configPath := filepath.Join(newModuleGitDir, "config")
		if _, err := repoGit.RunWithContext(ctx, "config", "--file", configPath, "core.worktree", filepath.ToSlash(subDir)); err != nil {
			if firstErr == nil {
				firstErr = err
			}
		}
		return nil
	})
	if err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}

func ensureGenerationFile(gitDir string) (string, error) {
	genPath := filepath.Join(gitDir, "kwt-generation")
	if data, err := os.ReadFile(genPath); err == nil {
		existing := strings.TrimSpace(string(data))
		if shared.ValidateWorktreeGeneration(existing) == nil {
			return existing, nil
		}
	}
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate worktree generation: %w", err)
	}
	gen := hex.EncodeToString(buf)
	if err := writeAtomicFile(genPath, []byte(gen+"\n"), 0o644); err != nil {
		return "", fmt.Errorf("write kwt-generation: %w", err)
	}
	return gen, nil
}

func shortSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

func appendNote(existing, next string) string {
	if existing == "" {
		return next
	}
	return existing + "; " + next
}

func rebuildRestoredProvenance(
	orig pullrequest.Provenance,
	destPath, generation, restoredBranch string,
	detached bool,
) pullrequest.Provenance {
	restored := orig
	pathChanged := !isSamePath(destPath, orig.Workspace.Path)
	restored.Workspace.Path = destPath
	restored.Workspace.Generation = generation
	branchChanged := false
	if !detached && restoredBranch != "" {
		branchChanged = restoredBranch != orig.Workspace.Branch
		restored.Workspace.Branch = restoredBranch
	}
	if pathChanged || branchChanged || restored.Workspace.SessionName == "" {
		branchForSession := restored.Workspace.Branch
		for _, identity := range pullrequest.ProvenanceRepositoryIdentities(restored) {
			info, valid := repositoryurl.CanonicalRepositoryInfo(identity)
			if !valid {
				continue
			}
			sessionName := tmux.WorkspaceSessionName(info, branchForSession, destPath)
			restored.Workspace.SessionName = sessionName
			restored.Workspace.TmuxSocketName = tmux.ProtectedWorkspaceSocketName(sessionName, destPath)
			break
		}
		if restored.Workspace.Repository != "" && branchForSession != "" {
			restored.Workspace.ID = restored.Workspace.Repository + ":" + branchForSession + ":" + template.ShortHash(destPath)
		}
	}
	return restored
}

func provenanceMatchesWorkspace(
	rec pullrequest.Provenance,
	origGen, newGen, origPath, destPath string,
) bool {
	if rec.Workspace.Generation != "" {
		if (origGen != "" && rec.Workspace.Generation == origGen) ||
			(newGen != "" && rec.Workspace.Generation == newGen) {
			return true
		}
	}
	return (origPath != "" && utils.PathKey(rec.Workspace.Path) == utils.PathKey(origPath)) ||
		(destPath != "" && utils.PathKey(rec.Workspace.Path) == utils.PathKey(destPath))
}

func restoreRecreatedBranchConfig(
	ctx context.Context,
	repoGit *git.Git,
	m Manifest,
	res *RestoreResult,
) {
	if m.Branch == "" {
		return
	}
	entries := []struct {
		key   string
		value string
	}{
		{"remote", m.BranchRemote},
		{"merge", m.BranchMerge},
		{"pushRemote", m.BranchPushRemote},
		{"kwt-start-commit", m.BranchStartCommit},
	}
	for _, item := range entries {
		if item.value == "" {
			continue
		}
		if _, err := repoGit.RunWithContext(ctx, "--git-dir="+m.CommonDir, "config", "--local", "branch."+m.Branch+"."+item.key, item.value); err != nil {
			res.Note = appendNote(res.Note, fmt.Sprintf("restore branch.%s.%s: %v", m.Branch, item.key, err))
		}
	}
}
