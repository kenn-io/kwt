package safeguard

import (
	"context"
	"fmt"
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
	imported, err := isImportedPullRequest(ctx, workspacePath, liveGeneration)
	if err != nil || !imported {
		return err
	}
	return fmt.Errorf(
		"protected pull-request workspaces must be opened with kwt pr attach %s",
		workspacePath,
	)
}

// isImportedPullRequest reports whether provenance records workspacePath, or
// the checkout with liveGeneration wherever it is now, as an imported pull
// request.
func isImportedPullRequest(
	ctx context.Context,
	workspacePath string,
	liveGeneration string,
) (bool, error) {
	var recordedWorkspaces []pullrequest.Workspace
	err := pullrequest.NewFileStore(pullrequest.DefaultStorePath()).View(
		ctx,
		func(records map[string]pullrequest.Provenance) error {
			for _, record := range records {
				recordedWorkspaces = append(recordedWorkspaces, record.Workspace)
			}
			return nil
		},
	)
	if err != nil {
		return false, fmt.Errorf(
			"failed to verify pull-request protection for workspace: %w",
			err,
		)
	}
	if len(recordedWorkspaces) == 0 {
		return false, nil
	}
	pathMatched := false
	for _, workspace := range recordedWorkspaces {
		pathMatched = pathMatched || SamePath(workspace.Path, workspacePath)
	}
	if pathMatched {
		liveGeneration, err = ReadGeneration(
			workspacePath,
			workspacePath,
		)
		if err != nil {
			return false, fmt.Errorf(
				"failed to verify live generation for pull-request workspace: %w",
				err,
			)
		}
	}
	if liveGeneration != "" {
		if err := shared.ValidateWorktreeGeneration(liveGeneration); err != nil {
			return false, fmt.Errorf(
				"failed to verify live generation for pull-request workspace: %w",
				err,
			)
		}
	}
	for _, workspace := range recordedWorkspaces {
		generationMatch := workspace.Generation != "" &&
			workspace.Generation == liveGeneration
		legacyPathMatch := workspace.Generation == "" &&
			SamePath(workspace.Path, workspacePath)
		if !generationMatch && !legacyPathMatch {
			continue
		}
		return true, nil
	}
	return false, nil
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
