package git

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	gitworktree "go.kenn.io/kit/git/worktree"
	"go.kenn.io/kwt/internal/url"
	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/pkg/models"
)

// GetRepositoryName returns the name of the repository.
func (g *Git) GetRepositoryName() (string, error) {
	rootDir, err := g.getRootDir()
	if err != nil {
		return "", err
	}
	return filepath.Base(rootDir), nil
}

// GetRepositoryPath returns the root path of the git repository.
func (g *Git) GetRepositoryPath() (string, error) {
	return g.getRootDir()
}

// GetMainRepositoryPath returns the root path of the main repository.
// Unlike GetRepositoryPath, this always returns the main repo root even when
// called from inside a worktree. A bare repository returns its bare root,
// or the main checkout beside a conventional .bare control directory.
func (g *Git) GetMainRepositoryPath() (string, error) {
	return g.getMainRepoRoot()
}

// GetCommonDir returns the canonical Git directory shared by a repository's worktrees.
func (g *Git) GetCommonDir() (string, error) {
	commonDirOutput, err := g.run("rev-parse", "--git-common-dir")
	if err != nil {
		return "", fmt.Errorf("failed to get git common dir: %w", err)
	}
	commonDir := strings.TrimSuffix(commonDirOutput, "\n")
	if runtime.GOOS == "windows" {
		commonDir = strings.TrimSuffix(commonDir, "\r")
	}
	if commonDir == "" {
		return "", fmt.Errorf("git returned an empty common directory")
	}
	if !filepath.IsAbs(commonDir) {
		// Git prints the path relative to the resolved working directory.
		commonDir = filepath.Join(utils.CanonicalPath(g.workDir), commonDir)
	}
	return utils.CanonicalPath(commonDir), nil
}

// IsCommittedSymlink reports whether a checkout of this repository tracks link
// as a symlink, so that repository contents choose where it leads.
func (g *Git) IsCommittedSymlink(link string) (bool, error) {
	folder := utils.CanonicalPath(filepath.Dir(link))
	link = filepath.Join(folder, filepath.Base(link))
	commonDir, err := g.GetCommonDir()
	if err != nil {
		return false, err
	}
	main, err := g.GetMainRepositoryPath()
	if err != nil {
		return false, err
	}
	output, err := g.run("worktree", "list", "--porcelain")
	if err != nil {
		return false, fmt.Errorf("failed to list repository worktrees: %w", err)
	}
	// The innermost folder decides: a checkout can be inside a bare repository,
	// and the Git directory itself has no committed files. A link that replaced a
	// checkout belongs to the repository around it.
	folders := []string{main}
	for _, entry := range gitworktree.ParsePorcelain(output) {
		folders = append(folders, utils.CanonicalPath(entry.Path))
	}
	owner := ""
	for _, candidate := range append(folders, commonDir) {
		if candidate != link && len(candidate) > len(owner) &&
			utils.IsSameOrChildPathLexical(link, candidate) {
			owner = candidate
		}
	}
	if owner == "" || owner == commonDir {
		return false, nil
	}

	environment := g.environment
	if environment == nil {
		environment = os.Environ()
	}
	// Git runs commands from the config of the repository it finds, and contents
	// can include the files of a bare repository. They cannot include .git, so
	// run only in a folder that has it. That can be a submodule's folder.
	root := folder
	for ; ; root = filepath.Dir(root) {
		_, err := os.Lstat(filepath.Join(root, ".git"))
		if err == nil {
			break
		}
		if root == owner || root == filepath.Dir(root) || !errors.Is(err, os.ErrNotExist) {
			return false, fmt.Errorf("failed to find the repository of %s: %w", link, err)
		}
	}
	atRoot := &Git{
		workDir: root, ctx: g.ctx, executable: g.executable,
		environment: WithoutRepositoryBindings(environment),
	}
	linkInfo, err := os.Lstat(link)
	if err != nil {
		return false, fmt.Errorf("failed to check symlink: %w", err)
	}
	relative, err := filepath.Rel(root, link)
	if err != nil {
		return false, fmt.Errorf("failed to check symlink: %w", err)
	}
	// A file system that ignores case follows a link whose committed name
	// differs in case.
	staged, err := atRoot.run(
		"ls-files", "-z", "--stage", "--", ":(icase,literal)"+filepath.ToSlash(relative),
	)
	if err != nil {
		return false, fmt.Errorf("failed to check whether Git tracks %s: %w", link, err)
	}
	for entry := range strings.SplitSeq(staged, "\x00") {
		info, path, _ := strings.Cut(entry, "\t")
		if !strings.HasPrefix(info, "120000 ") {
			continue
		}
		// Where case matters, a name that differs in case is another link.
		tracked, err := os.Lstat(filepath.Join(root, path))
		if err == nil && os.SameFile(tracked, linkInfo) {
			return true, nil
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, fmt.Errorf("failed to check committed symlink: %w", err)
		}
	}
	return false, nil
}

// GetBareContainerPath returns the parent directory shared by a conventional
// bare-container repository's worktrees. It returns an empty path for other
// repository layouts.
func (g *Git) GetBareContainerPath() (string, error) {
	commonDir, err := g.GetCommonDir()
	if err != nil {
		return "", err
	}
	output, err := g.run("worktree", "list", "--porcelain")
	if err != nil {
		return "", fmt.Errorf("failed to list repository worktrees: %w", err)
	}
	entries := gitworktree.ParsePorcelain(output)
	if _, ok := bareContainerAnchor(entries, commonDir); !ok {
		return "", nil
	}
	return utils.CanonicalPath(filepath.Dir(commonDir)), nil
}

// GetMainRepositoryPathWithoutCredentials resolves the main repository while
// removing the named credentials from Git's environment.
func (g *Git) GetMainRepositoryPathWithoutCredentials(
	protectedNames []string,
) (string, error) {
	return g.getMainRepoRootWithoutCredentials(protectedNames)
}

// GetRepositoryURL returns the remote origin URL without a login that it may
// hold. Callers show, save, or parse it; none of them connects with it.
func (g *Git) GetRepositoryURL() (string, error) {
	output, err := g.run("remote", "get-url", "origin")
	if err != nil {
		return "", fmt.Errorf("failed to get repository URL: %w", err)
	}
	return url.WithoutLogin(strings.TrimSpace(output)), nil
}

// RemotesWithoutOrigin returns the repository's remotes when none of them is
// called origin, and nothing otherwise.
func (g *Git) RemotesWithoutOrigin() []string {
	remotes, err := g.remoteNames()
	if err != nil || slices.Contains(remotes, "origin") {
		return nil
	}
	return remotes
}

// GetRecentCommits returns recent commits for a specific path.
func (g *Git) GetRecentCommits(path string, limit int) ([]models.CommitInfo, error) {
	oldWorkDir := g.workDir
	g.workDir = path
	defer func() { g.workDir = oldWorkDir }()

	args := []string{"log", fmt.Sprintf("-%d", limit), "--pretty=format:%H|%s|%an|%ai"}
	output, err := g.run(args...)
	if err != nil {
		return nil, fmt.Errorf("failed to get recent commits: %w", err)
	}

	var commits []models.CommitInfo
	lines := strings.SplitSeq(strings.TrimSpace(output), "\n")

	for line := range lines {
		if line == "" {
			continue
		}

		parts := strings.Split(line, "|")
		if len(parts) < 4 {
			continue
		}

		date, _ := time.Parse("2006-01-02 15:04:05 -0700", parts[3])

		commits = append(commits, models.CommitInfo{
			Hash:    parts[0],
			Message: parts[1],
			Author:  parts[2],
			Date:    utils.JSONTime(date),
		})
	}

	return commits, nil
}

// getMainRepoRoot returns the main repository root directory using git-common-dir.
// This works correctly from both the main repo and worktrees.
func (g *Git) getMainRepoRoot() (string, error) {
	return g.getMainRepoRootWithoutCredentials(nil)
}

func (g *Git) getMainRepoRootWithoutCredentials(
	protectedNames []string,
) (string, error) {
	ctx := g.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	repo, err := g.WorktreeRepository(ctx, protectedNames)
	if err != nil {
		return "", err
	}
	primary, err := repo.PrimaryPath(ctx)
	if err != nil {
		return "", err
	}
	// Git reports forward slashes on Windows; callers compare native paths.
	return utils.CanonicalPath(primary), nil
}

func bareContainerAnchor(
	entries []gitworktree.PorcelainEntry,
	commonDir string,
) (string, bool) {
	if filepath.Base(commonDir) != ".bare" ||
		len(entries) == 0 || !entries[0].Bare ||
		utils.PathKey(entries[0].Path) != utils.PathKey(commonDir) {
		return "", false
	}
	anchor := utils.CanonicalPath(filepath.Join(filepath.Dir(commonDir), "main"))
	for _, entry := range entries[1:] {
		if !entry.Bare && utils.PathKey(entry.Path) == utils.PathKey(anchor) {
			return anchor, true
		}
	}
	return "", false
}

// getRootDir returns the repository root directory.
func (g *Git) getRootDir() (string, error) {
	output, err := g.run("rev-parse", "--show-toplevel")
	if err != nil {
		return "", fmt.Errorf("failed to get repository root: %w", err)
	}
	return strings.TrimSpace(output), nil
}
