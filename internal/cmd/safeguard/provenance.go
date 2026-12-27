package safeguard

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	gitadapter "go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/pullrequest"
	"go.kenn.io/kwt/internal/utils"
	shared "go.kenn.io/kwt/worktree"
)

var ReadGeneration = func(projectPath, path string) (string, error) {
	repo, err := gitadapter.New(projectPath).WorktreeRepository(context.Background(), nil)
	if err != nil {
		return "", err
	}
	return repo.ReadIdentity(context.Background(), path, "kwt-generation")
}

func GenerationMatches(recorded, live string) bool {
	return recorded == "" || recorded == live
}

func RejectProtectedOpen(
	ctx context.Context,
	workspacePath string,
	liveGeneration string,
) error {
	checkout, err := importedCheckout(ctx, workspacePath, liveGeneration)
	if err != nil || checkout == "" {
		return err
	}
	return fmt.Errorf("protected pull-request workspaces must be opened with kwt pr attach %s", checkout)
}

// isImportedPullRequest reports whether the path is an imported pull request or
// a folder inside one.
func isImportedPullRequest(ctx context.Context, path, liveGeneration string) (bool, error) {
	checkout, err := importedCheckout(ctx, path, liveGeneration)
	return checkout != "", err
}

// importedCheckout returns the imported pull request that is at workspacePath,
// has liveGeneration wherever it is now, or contains workspacePath. It returns
// "" for any other path.
func importedCheckout(
	ctx context.Context,
	workspacePath string,
	liveGeneration string,
) (string, error) {
	var recorded []pullrequest.Provenance
	err := pullrequest.NewFileStore(pullrequest.DefaultStorePath()).View(
		ctx,
		func(records map[string]pullrequest.Provenance) error {
			for _, record := range records {
				recorded = append(recorded, record)
			}
			return nil
		},
	)
	if err != nil {
		return "", fmt.Errorf(
			"failed to verify pull-request protection for workspace: %w",
			err,
		)
	}
	if len(recorded) == 0 {
		return "", nil
	}
	pathMatched := false
	for _, record := range recorded {
		pathMatched = pathMatched || SamePath(record.Workspace.Path, workspacePath)
	}
	if pathMatched {
		liveGeneration, err = ReadGeneration(
			workspacePath,
			workspacePath,
		)
		if err != nil {
			return "", fmt.Errorf(
				"failed to verify live generation for pull-request workspace: %w",
				err,
			)
		}
	}
	if liveGeneration != "" {
		if err := shared.ValidateWorktreeGeneration(liveGeneration); err != nil {
			return "", fmt.Errorf(
				"failed to verify live generation for pull-request workspace: %w",
				err,
			)
		}
	}
	for _, record := range recorded {
		workspace := record.Workspace
		generationMatch := workspace.Generation != "" &&
			workspace.Generation == liveGeneration
		legacyPathMatch := workspace.Generation == "" &&
			SamePath(workspace.Path, workspacePath)
		if generationMatch || legacyPathMatch {
			return workspacePath, nil
		}
	}
	return importedAncestor(ctx, workspacePath, recorded)
}

// importedAncestor covers a folder inside an import, such as a directory
// workspace. Every checkout above the folder counts, since one can contain
// another.
func importedAncestor(ctx context.Context, workspacePath string, recorded []pullrequest.Provenance) (string, error) {
	for folder := utils.CanonicalPath(workspacePath); ; folder = filepath.Dir(folder) {
		if _, err := os.Lstat(filepath.Join(folder, ".git")); err == nil {
			generation, err := readCheckoutGeneration(ctx, folder)
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			for _, record := range recorded {
				workspace := record.Workspace
				atPath := SamePath(workspace.Path, folder)
				if err != nil && atPath && (workspace.Generation != "" || !errors.Is(err, shared.ErrWorktreeGenerationNotFound)) {
					return "", fmt.Errorf("failed to verify live generation for pull-request workspace: %w", err)
				}
				if workspace.Generation != "" && workspace.Generation == generation || workspace.Generation == "" && atPath {
					return folder, nil
				}
			}
		}
		if folder == filepath.Dir(folder) {
			return "", nil
		}
	}
}

// readCheckoutGeneration reads the generation without checking that the checkout
// is registered at path. A copy is not, but holds the same files.
func readCheckoutGeneration(ctx context.Context, path string) (string, error) {
	gitDir, err := gitadapter.NewForInventory(ctx, path, nil).RunWithContext(ctx, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return "", err
	}
	generation, err := os.ReadFile(filepath.Join(strings.TrimSpace(gitDir), "kwt-generation"))
	if errors.Is(err, os.ErrNotExist) {
		return "", shared.ErrWorktreeGenerationNotFound
	}
	return strings.TrimSpace(string(generation)), err
}

func SamePath(left, right string) bool {
	if strings.TrimSpace(left) == "" || strings.TrimSpace(right) == "" {
		return false
	}
	leftAbs, leftErr := filepath.Abs(left)
	rightAbs, rightErr := filepath.Abs(right)
	if leftErr != nil || rightErr != nil {
		return utils.PathKey(left) == utils.PathKey(right)
	}
	if resolved, err := filepath.EvalSymlinks(leftAbs); err == nil {
		leftAbs = resolved
	}
	if resolved, err := filepath.EvalSymlinks(rightAbs); err == nil {
		rightAbs = resolved
	}
	return utils.PathKey(leftAbs) == utils.PathKey(rightAbs)
}
