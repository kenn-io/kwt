package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	managed "go.kenn.io/kit/git/managed"
)

// TrashOptions configures moving a worktree checkout and its Git administrative
// directory into a same-filesystem trash folder instead of deleting them from
// disk during Repository.Remove.
type TrashOptions struct {
	// ID is a safe filename segment uniquely identifying this trash entry.
	ID string
	// PinRef is the full Git ref name (e.g. "refs/kwt/trash/<ID>") created with
	// hooks disabled to pin HEAD against garbage collection while in trash.
	PinRef string
	// BeforeMove, when non-nil, is called BEFORE moving any files into trash
	// (and again before a cross-device fallback rename updates CheckoutPath) so
	// callers can persist the recovery manifest before any destructive move.
	BeforeMove func(TrashResult) error
	// AfterMove, when non-nil, is called after BOTH the checkout and its Git
	// administrative directory have been moved into trash so callers can mark
	// the manifest finalized and release any in-progress move guard.
	AfterMove func(TrashResult) error
	// RollbackMove, when non-nil, is called if the move fails or rolls back
	// completely before files leave their original path, so callers can remove
	// an unused manifest.
	RollbackMove func()
}

// TrashResult describes the artifacts moved into trash by Repository.Remove.
type TrashResult struct {
	ID                string
	CommonDir         string
	OriginalGitDir    string
	CheckoutPath      string
	GitDirPath        string
	PinRef            string
	PinOID            string
	Head              string
	Branch            string
	Detached          bool
	HasSubmodules     bool
	BranchRemote      string
	BranchMerge       string
	BranchPushRemote  string
	BranchStartCommit string
}

func validateTrashID(id string) error {
	if id == "" || id == "." || id == ".." {
		return errors.New("trash ID must be non-empty")
	}
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			continue
		}
		return fmt.Errorf("invalid trash ID %q", id)
	}
	return nil
}

// trashWorktree moves the verified checkout directory and its Git
// administrative directory into a same-filesystem trash location, pins HEAD
// with hooks disabled, removes any requested branches, and populates result.
// On any failure before the administrative directory is moved, it rolls back
// both the checkout rename and the pinned ref so the checkout stays intact.
func (s *Scope) trashWorktree(
	ctx context.Context,
	req RemovalRequest,
	check RemovalCheck,
	branch string,
	branches []managed.BranchRemoval,
	result *RemovalResult,
) error {
	if err := validateTrashID(req.Trash.ID); err != nil {
		return err
	}
	commonDir := filepath.Clean(s.repo.commonDir)
	worktreesRoot := filepath.Join(commonDir, "worktrees")
	gitDir := filepath.Clean(check.Entry.GitDir)
	if pathKey(filepath.Dir(gitDir)) != pathKey(worktreesRoot) {
		return fmt.Errorf("refuse to trash worktree with unexpected gitdir %s", gitDir)
	}
	gitDirInfo, err := os.Lstat(gitDir)
	if err != nil {
		return fmt.Errorf("inspect worktree gitdir %s: %w", gitDir, err)
	}
	if gitDirInfo.Mode()&os.ModeSymlink != 0 || !gitDirInfo.IsDir() {
		return fmt.Errorf("refuse to trash non-directory worktree gitdir %s", gitDir)
	}

	// Step 1: Pin HEAD commit AND any staged index blobs with hooks disabled so
	// aggressive `git gc --prune=now` cannot collect either the commit or staged
	// objects while the worktree sits in trash. Use an expected all-zero OID so
	// a colliding trash ID never overwrites an existing pin.
	pinRef := ""
	pinOID := ""
	headOID := strings.TrimSpace(check.Entry.Head)
	if req.Trash.PinRef != "" {
		if !strings.HasPrefix(req.Trash.PinRef, "refs/kwt/trash/") {
			return fmt.Errorf("invalid trash pin ref %q", req.Trash.PinRef)
		}
		targetOID, pinErr := s.buildTrashPinObject(ctx, commonDir, gitDir, headOID)
		if pinErr != nil {
			return pinErr
		}
		if targetOID != "" {
			zeroOID := strings.Repeat("0", len(targetOID))
			if _, err := s.repo.run(ctx, commonDir, "-c", "core.hooksPath=/dev/null", "update-ref", req.Trash.PinRef, targetOID, zeroOID); err != nil {
				return fmt.Errorf("pin worktree objects %s at %s: %w", targetOID, req.Trash.PinRef, err)
			}
			pinRef = req.Trash.PinRef
			pinOID = targetOID
		}
	}
	rollbackPin := func() {
		if pinRef == "" {
			return
		}
		cleanupCtx := context.WithoutCancel(ctx)
		_, _ = s.repo.run(cleanupCtx, commonDir, "-c", "core.hooksPath=/dev/null", "update-ref", "-d", pinRef, pinOID)
	}

	// Step 2: Prepare <commonDir>/kwt-trash/<ID>, persist the manifest via
	// BeforeMove BEFORE moving any files, and move the checkout atomically.
	// If the checkout lives on a different mount from commonDir (EXDEV), update
	// the manifest with the sibling .kwt-trash/<ID>/checkout path before running
	// the fallback rename on the checkout's own filesystem.
	commonTrashBase := filepath.Join(commonDir, "kwt-trash")
	if err := ensureRealTrashRoot(commonTrashBase); err != nil {
		rollbackPin()
		return fmt.Errorf("prepare repository trash directory: %w", err)
	}
	commonTrashEntry := filepath.Join(commonTrashBase, req.Trash.ID)
	if err := os.Mkdir(commonTrashEntry, 0o700); err != nil {
		rollbackPin()
		return fmt.Errorf("create trash entry directory: %w", err)
	}

	trashCheckout := filepath.Join(commonTrashEntry, "checkout")
	trashGitDir := filepath.Join(commonTrashEntry, "gitdir")
	hasSubmodules := false
	if info, statErr := os.Stat(filepath.Join(gitDir, "modules")); statErr == nil && info.IsDir() {
		hasSubmodules = true
	} else if _, statErr := os.Lstat(filepath.Join(req.Path, ".gitmodules")); statErr == nil {
		hasSubmodules = true
	}
	var branchRemote, branchMerge, branchPushRemote, branchStartCommit string
	if !check.Entry.Detached && branch != "" {
		readBranchConfig := func(key string) string {
			out, cfgErr := s.repo.run(ctx, commonDir, "--git-dir="+commonDir, "config", "--local", "--get", "branch."+branch+"."+key)
			if cfgErr != nil {
				return ""
			}
			return strings.TrimSpace(string(out))
		}
		branchRemote = readBranchConfig("remote")
		branchMerge = readBranchConfig("merge")
		branchPushRemote = readBranchConfig("pushRemote")
		branchStartCommit = readBranchConfig("kwtbase")
	}
	planned := TrashResult{
		ID:                req.Trash.ID,
		CommonDir:         commonDir,
		OriginalGitDir:    gitDir,
		CheckoutPath:      trashCheckout,
		GitDirPath:        trashGitDir,
		PinRef:            pinRef,
		PinOID:            pinOID,
		Head:              headOID,
		Branch:            branch,
		Detached:          check.Entry.Detached,
		HasSubmodules:     hasSubmodules,
		BranchRemote:      branchRemote,
		BranchMerge:       branchMerge,
		BranchPushRemote:  branchPushRemote,
		BranchStartCommit: branchStartCommit,
	}
	rollbackManifest := func() {
		if req.Trash.RollbackMove != nil {
			req.Trash.RollbackMove()
		}
	}
	if req.Trash.BeforeMove != nil {
		if err := req.Trash.BeforeMove(planned); err != nil {
			_ = os.Remove(commonTrashEntry)
			rollbackPin()
			return fmt.Errorf("record trash manifest before move: %w", err)
		}
	}

	var altTrashEntry string
	if renameErr := os.Rename(req.Path, trashCheckout); renameErr != nil {
		if isCrossDeviceRenameError(renameErr) {
			altBase := filepath.Join(filepath.Dir(req.Path), ".kwt-trash")
			if mkErr := ensureRealTrashRoot(altBase); mkErr != nil {
				_ = os.Remove(commonTrashEntry)
				rollbackManifest()
				rollbackPin()
				return fmt.Errorf("prepare same-filesystem trash directory: %w", mkErr)
			}
			altTrashEntry = filepath.Join(altBase, req.Trash.ID)
			if mkErr := os.Mkdir(altTrashEntry, 0o700); mkErr != nil {
				_ = os.Remove(commonTrashEntry)
				rollbackManifest()
				rollbackPin()
				return fmt.Errorf("create same-filesystem trash entry: %w", mkErr)
			}
			trashCheckout = filepath.Join(altTrashEntry, "checkout")
			planned.CheckoutPath = trashCheckout
			if req.Trash.BeforeMove != nil {
				if err := req.Trash.BeforeMove(planned); err != nil {
					_ = os.Remove(altTrashEntry)
					_ = os.Remove(commonTrashEntry)
					rollbackManifest()
					rollbackPin()
					return fmt.Errorf("update trash manifest before same-filesystem move: %w", err)
				}
			}
			if altErr := os.Rename(req.Path, trashCheckout); altErr != nil {
				_ = os.Remove(altTrashEntry)
				_ = os.Remove(commonTrashEntry)
				rollbackManifest()
				rollbackPin()
				return fmt.Errorf("move worktree to same-filesystem trash: %w", altErr)
			}
		} else {
			_ = os.Remove(commonTrashEntry)
			rollbackManifest()
			rollbackPin()
			return fmt.Errorf("move worktree to trash: %w", renameErr)
		}
	}

	// Step 3: Move the worktree administrative directory (<commonDir>/worktrees/<name>)
	// into <commonDir>/kwt-trash/<ID>/gitdir. Because both live inside commonDir,
	// this rename is always same-filesystem and preserves index, HEAD, reftable,
	// and any initialized submodule databases under modules/.
	if err := os.Rename(gitDir, trashGitDir); err != nil {
		// Roll back the checkout move so the worktree stays untouched. Only delete
		// the pre-written manifest and pin when the checkout actually returned to
		// its original path; otherwise keep them so trash remains visible and expirable.
		if restoreErr := os.Rename(trashCheckout, req.Path); restoreErr == nil {
			if altTrashEntry != "" {
				_ = os.Remove(altTrashEntry)
			}
			_ = os.Remove(commonTrashEntry)
			rollbackManifest()
			rollbackPin()
		}
		return fmt.Errorf("move worktree registration to trash: %w", err)
	}

	// Registration is now cleanly removed and files are preserved intact in trash.
	if req.Trash.AfterMove != nil {
		_ = req.Trash.AfterMove(planned)
	}
	result.CheckoutRemoved = true
	result.RegistrationRemoved = true
	result.Remaining.Path = ""
	result.Remaining.Registration = ""
	result.Trash = &planned

	// Step 4: Remove requested branches now that the worktree registration is gone.
	// Any branch deletion error must NOT discard result.Trash.
	return s.removeRequestedBranches(ctx, branches, result)
}

// ensureRealTrashRoot creates dir if absent and refuses symlinked or
// non-directory trash roots so deletion never refuses to clean them up later.
func ensureRealTrashRoot(dir string) error {
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		if mkErr := os.MkdirAll(dir, 0o700); mkErr != nil {
			return mkErr
		}
		info, err = os.Lstat(dir)
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("trash root %s is not a real directory", dir)
	}
	return nil
}

// buildTrashPinObject returns a commit OID that keeps both headOID and all
// blobs referenced by gitDir/index reachable from Git garbage collection.
// Hooks are disabled on every Git command so post-index-change hooks never run.
func (s *Scope) buildTrashPinObject(ctx context.Context, commonDir, gitDir, headOID string) (string, error) {
	hasHead := headOID != "" && !isZeroOID(headOID)
	indexPath := filepath.Join(gitDir, "index")
	indexTree := ""
	if _, statErr := os.Stat(indexPath); statErr == nil {
		if treeOut, err := s.repo.run(ctx, gitDir, "--git-dir="+gitDir, "-c", "core.hooksPath=/dev/null", "write-tree"); err == nil {
			indexTree = strings.TrimSpace(string(treeOut))
		} else {
			// Conflicted index: collect every staged blob (stages 0-3) into a flat tree
			// via mktree so gc cannot prune any conflict stage blob.
			stageOut, lsErr := s.repo.run(ctx, gitDir, "--git-dir="+gitDir, "-c", "core.hooksPath=/dev/null", "ls-files", "--stage", "-z")
			if lsErr != nil {
				return "", fmt.Errorf("inspect conflicted index for trash pin: %w", lsErr)
			}
			var mktreeInput strings.Builder
			idx := 0
			for entry := range strings.SplitSeq(string(stageOut), "\x00") {
				if entry == "" {
					continue
				}
				meta, _, ok := strings.Cut(entry, "\t")
				if !ok {
					continue
				}
				// `ls-files --stage` format: "<mode> <blob-oid> <stage>\t<path>".
				fields := strings.Fields(meta)
				if len(fields) < 3 || fields[0] == "160000" {
					continue
				}
				fmt.Fprintf(&mktreeInput, "%s blob %s\tb%d\n", fields[0], fields[1], idx)
				idx++
			}
			if idx > 0 {
				stdout, stderr, mkErr := s.repo.runner.Run(ctx, commonDir, strings.NewReader(mktreeInput.String()), "--git-dir="+commonDir, "-c", "core.hooksPath=/dev/null", "mktree")
				if mkErr != nil {
					return "", fmt.Errorf("build trash pin tree for conflicted index: %w: %s", mkErr, strings.TrimSpace(string(stderr)))
				}
				indexTree = strings.TrimSpace(string(stdout))
			}
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return "", fmt.Errorf("inspect worktree index %s: %w", indexPath, statErr)
	}

	if indexTree == "" {
		if !hasHead {
			return "", nil
		}
		return headOID, nil
	}

	if hasHead {
		if headTreeOut, err := s.repo.run(ctx, commonDir, "--git-dir="+commonDir, "-c", "core.hooksPath=/dev/null", "rev-parse", headOID+"^{tree}"); err == nil {
			if strings.TrimSpace(string(headTreeOut)) == indexTree {
				return headOID, nil
			}
		}
	}

	args := []string{
		"--git-dir=" + commonDir,
		"-c", "core.hooksPath=/dev/null",
		"-c", "user.name=kwt",
		"-c", "user.email=kwt@localhost",
		"-c", "commit.gpgsign=false",
		"commit-tree", indexTree,
	}
	if hasHead {
		args = append(args, "-p", headOID)
	}
	args = append(args, "-m", "kwt trash pin")
	out, err := s.repo.run(ctx, commonDir, args...)
	if err != nil {
		return "", fmt.Errorf("create trash pin commit: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

func isZeroOID(oid string) bool {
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
