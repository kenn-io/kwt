// Package worktree provides high-level worktree management functionality.
package worktree

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode"

	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/registry"
	"go.kenn.io/kwt/internal/template"
	"go.kenn.io/kwt/internal/tmux"
	"go.kenn.io/kwt/internal/url"
	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/pkg/models"
	shared "go.kenn.io/kwt/worktree"
	"golang.org/x/text/unicode/norm"
)

// GitInterface defines the git operations used by Manager.
type GitInterface interface {
	GetRepositoryName() (string, error)
	GetRecentCommits(path string, limit int) ([]models.CommitInfo, error)
	GetRepositoryURL() (string, error)
	GetMainRepositoryPath() (string, error)
	GetCommonDir() (string, error)
	IsCommittedSymlink(link string) (bool, error)
	GetRepositoryPath() (string, error)
	Environment() []string
}

type bareContainerGit interface {
	GetBareContainerPath() (string, error)
}

// Manager handles worktree operations.
type Manager struct {
	git                   GitInterface
	config                *models.Config
	listGit               func(context.Context) ([]models.Worktree, error)
	readIdentity          func(context.Context, string) (string, error)
	createGit             func(context.Context, CreateOptions) (shared.CreateResult, error)
	openRemoteSourceState func() (remoteSourceState, error)
	setupProblem          func(message string)
	releaseProject        func()
}

type remoteSourceState interface {
	AbortCreation(
		string,
		string,
		*registry.WorktreeEntry,
	) (bool, error)
	AcquireCreation(string) (func() error, bool, error)
	CompareAndSwap(
		string,
		*registry.WorktreeEntry,
		*registry.WorktreeEntry,
	) (bool, error)
	CompleteCreation(string, string, string) (bool, error)
	Get(string) (*registry.WorktreeEntry, bool)
	ReclaimCreation(
		string,
		string,
		*registry.WorktreeEntry,
	) (bool, error)
}

// New creates a new worktree Manager.
func New(g *git.Git, config *models.Config) *Manager {
	m := &Manager{
		git:                   g,
		config:                config,
		openRemoteSourceState: func() (remoteSourceState, error) { return registry.New() },
	}
	m.listGit = func(ctx context.Context) ([]models.Worktree, error) {
		repo, err := g.WorktreeRepository(ctx, nil)
		if err != nil {
			return nil, err
		}
		entries, err := repo.List(ctx, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
		return models.WorktreeModels(entries), err
	}
	m.readIdentity = func(ctx context.Context, path string) (string, error) {
		repo, err := g.WorktreeRepository(ctx, nil)
		if err != nil {
			return "", err
		}
		return repo.ReadIdentity(ctx, path, "kwt-generation")
	}
	m.createGit = func(ctx context.Context, opts CreateOptions) (shared.CreateResult, error) {
		return createShared(ctx, g, config, opts)
	}
	return m
}

func (m *Manager) addUnreviewedSource(
	ctx context.Context,
	path,
	branch string,
	add func() (shared.CreateResult, error),
) (result shared.CreateResult, resultErr error) {
	state, err := m.openRemoteSourceState()
	if err != nil {
		return result, fmt.Errorf("open remote-source state: %w", err)
	}
	release, acquired, err := state.AcquireCreation(path)
	if err != nil {
		return result, fmt.Errorf("lock remote-source creation: %w", err)
	}
	if !acquired {
		return result, fmt.Errorf(
			"worktree creation in progress for %s",
			path,
		)
	}
	defer func() {
		if err := release(); err != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf(
				"release remote-source creation lock: %w",
				err,
			))
		}
	}()

	previous, existed := state.Get(path)
	creationToken, err := newRegistryCreationToken()
	if err != nil {
		return result, err
	}
	entry := &registry.WorktreeEntry{
		Branch:                 branch,
		Path:                   path,
		RegisteredAt:           time.Now(),
		CreationToken:          creationToken,
		UnreviewedRemoteSource: true,
	}
	var claimed bool
	reclaimedAbandoned := false
	if existed && previous.CreationToken != "" {
		generation, found, recoveryErr := m.registeredGeneration(ctx, path)
		if recoveryErr == nil && found {
			completed, completeErr := state.CompleteCreation(
				path,
				previous.CreationToken,
				generation,
			)
			if completeErr != nil {
				return result, fmt.Errorf(
					"recover completed remote-source worktree: %w",
					completeErr,
				)
			}
			if !completed {
				return result, fmt.Errorf(
					"registry ownership changed for %s; retry creation",
					path,
				)
			}
			return result, fmt.Errorf(
				"recovered completed remote-source worktree at %s; retry after reviewing it",
				path,
			)
		}
		claimed, err = state.ReclaimCreation(
			path,
			previous.CreationToken,
			entry,
		)
		reclaimedAbandoned = claimed
	} else {
		var expected *registry.WorktreeEntry
		if existed {
			expected = previous
		}
		claimed, err = state.CompareAndSwap(path, expected, entry)
	}
	if err != nil {
		return result, fmt.Errorf("mark remote-source worktree unreviewed: %w", err)
	}
	if !claimed {
		return result, fmt.Errorf(
			"registry ownership changed for %s; retry creation",
			path,
		)
	}

	result, err = add()
	if err != nil {
		var cleaned bool
		var cleanupErr error
		if result.Path != "" {
			cleaned, cleanupErr = state.CompleteCreation(path, creationToken, result.IdentityValue)
		} else {
			restore := previous
			if reclaimedAbandoned {
				if pathExists(path) {
					finalized := *previous
					finalized.CreationToken = ""
					restore = &finalized
				} else {
					restore = nil
				}
			}
			cleaned, cleanupErr = state.AbortCreation(
				path,
				creationToken,
				restore,
			)
		}
		if cleanupErr != nil {
			return result, fmt.Errorf(
				"%w (failed to finalize remote-source state: %v)",
				err,
				cleanupErr,
			)
		}
		if !cleaned {
			return result, fmt.Errorf(
				"%w (registry ownership changed for %s; preserved)",
				err,
				path,
			)
		}
		return result, err
	}
	replaced, err := state.CompleteCreation(
		path,
		creationToken,
		result.IdentityValue,
	)
	if err != nil {
		return result, fmt.Errorf(
			"record remote-source worktree generation: %w",
			err,
		)
	}
	if !replaced {
		return result, fmt.Errorf(
			"worktree created at %s but registry ownership changed; preserved",
			path,
		)
	}
	return result, nil
}

func (m *Manager) registeredGeneration(
	ctx context.Context,
	path string,
) (string, bool, error) {
	generation, err := m.readIdentity(ctx, path)
	if err != nil {
		return "", false, err
	}
	return generation, true, nil
}

func pathExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func newRegistryCreationToken() (string, error) {
	tokenBytes := make([]byte, 16)
	if _, err := rand.Read(tokenBytes); err != nil {
		return "", fmt.Errorf("generate registry creation token: %w", err)
	}
	return hex.EncodeToString(tokenBytes), nil
}

// List returns all worktrees. Prefer ListContext when a context is available.
func (m *Manager) List() ([]models.Worktree, error) {
	return m.ListContext(context.Background())
}

// ListContext returns all worktrees and stops its Git commands when ctx ends.
func (m *Manager) ListContext(ctx context.Context) ([]models.Worktree, error) {
	return m.listGit(ctx)
}

// GetWorktreePath returns the path for a worktree by pattern matching.
func (m *Manager) GetWorktreePath(pattern string) (string, error) {
	worktrees, err := m.List()
	if err != nil {
		return "", err
	}

	pattern = strings.ToLower(pattern)
	for _, wt := range worktrees {
		if strings.Contains(strings.ToLower(wt.Branch), pattern) ||
			strings.Contains(strings.ToLower(wt.Path), pattern) {
			return wt.Path, nil
		}
	}

	return "", fmt.Errorf("no worktree found matching pattern: %s", pattern)
}

// ExactMatches returns the items that pattern names exactly. An absolute path or
// a project:branch can only match exactly, so exactOnly tells the caller not to
// try partial matches: a name saved by a script must not drift to a similar
// worktree after removal. A name in its exact case wins, then a branch in its
// exact case, then any case.
func ExactMatches[T any](
	items []T,
	pattern string,
	identify func(T) (project, branch, path string),
) (matches []T, exactOnly bool) {
	if filepath.IsAbs(pattern) {
		key := utils.PathKey(pattern)
		for _, item := range items {
			if _, _, path := identify(item); utils.PathKey(path) == key {
				matches = append(matches, item)
			}
		}
		return matches, true
	}

	// Branch names cannot contain a colon, so the last one ends the project.
	colon := strings.LastIndex(pattern, ":")
	exactOnly = colon >= 0
	wantBranch := pattern[colon+1:]
	var exactBranch, equivalent, folded, foldedEquivalent []T
	normalized := norm.NFC.String(wantBranch)
	for _, item := range items {
		project, branch, _ := identify(item)
		// Inventory labels a detached worktree HEAD. That names no branch.
		if branch == "" || branch == "HEAD" {
			continue
		}
		if exactOnly && (project == "" || !strings.EqualFold(project, pattern[:colon])) {
			continue
		}
		switch {
		case branch == wantBranch && (!exactOnly || project == pattern[:colon]):
			matches = append(matches, item)
		case branch == wantBranch:
			exactBranch = append(exactBranch, item)
		case norm.NFC.String(branch) == normalized:
			equivalent = append(equivalent, item)
		case strings.EqualFold(branch, wantBranch):
			folded = append(folded, item)
		case strings.EqualFold(norm.NFC.String(branch), normalized):
			foldedEquivalent = append(foldedEquivalent, item)
		}
	}
	if len(matches) == 0 {
		matches = exactBranch
	}
	if len(matches) == 0 {
		matches = equivalent
	}
	if len(matches) == 0 {
		matches = folded
	}
	if len(matches) == 0 {
		matches = foldedEquivalent
	}
	return matches, exactOnly
}

// FindWorktrees resolves a name given to a command that acts on a worktree:
// first by exact name, then by branch substring, then by path.
func (m *Manager) FindWorktrees(ctx context.Context, pattern string) ([]models.Worktree, error) {
	worktrees, err := m.ListContext(ctx)
	if err != nil {
		return nil, err
	}
	return m.matchWorktrees(worktrees, pattern)
}

// MatchRemovalWorktrees offers all case variants of a literal branch and includes detached HEAD.
func (m *Manager) MatchRemovalWorktrees(worktrees []models.Worktree, pattern string) ([]models.Worktree, error) {
	var matches []models.Worktree
	exact := false
	upperPattern := strings.ToUpper(pattern)
	for _, wt := range worktrees {
		if strings.ToUpper(wt.Branch) == upperPattern {
			matches = append(matches, wt)
			exact = exact || wt.Branch == pattern || wt.Branch == "HEAD"
		}
	}
	if exact {
		return matches, nil
	}
	return m.matchWorktrees(worktrees, pattern)
}

func (m *Manager) matchWorktrees(worktrees []models.Worktree, pattern string) ([]models.Worktree, error) {
	project := ""
	if !filepath.IsAbs(pattern) && strings.Contains(pattern, ":") {
		info, err := RepositoryInfoWithProjects(m.git, m.config.Projects)
		if err != nil {
			return nil, err
		}
		project = info.Repository
	}
	matches, exactOnly := ExactMatches(worktrees, pattern, func(wt models.Worktree) (string, string, string) {
		return project, wt.Branch, wt.Path
	})
	if exactOnly || len(matches) > 0 {
		return matches, nil
	}

	// Composition can erase a prefix ending just before a combining mark.
	lowerPattern := strings.ToLower(pattern)
	for _, wt := range worktrees {
		if strings.Contains(strings.ToLower(wt.Branch), lowerPattern) {
			matches = append(matches, wt)
		}
	}
	if len(matches) > 0 {
		return matches, nil
	}
	pathPattern := strings.ToLower(filepath.ToSlash(pattern))
	var pathMatches []models.Worktree
	for _, wt := range worktrees {
		if strings.Contains(
			strings.ToLower(filepath.ToSlash(wt.Path)),
			pathPattern,
		) {
			pathMatches = append(pathMatches, wt)
		}
	}
	return pathMatches, nil
}

// ValidateWorktreePath checks if a path can be used for a new worktree.
func (m *Manager) ValidateWorktreePath(path string) error {
	info, err := os.Stat(path)
	if err == nil {
		if info.IsDir() {
			entries, err := os.ReadDir(path)
			if err != nil {
				return fmt.Errorf("failed to read directory: %w", err)
			}
			if len(entries) > 0 {
				return fmt.Errorf("directory is not empty: %s", path)
			}
		} else {
			return fmt.Errorf("path exists and is not a directory: %s", path)
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("failed to check path: %w", err)
	}

	return nil
}

// PreparePath applies KWT's configured naming and destination policy without
// creating a worktree. Callers can then hand the resolved path to a shared
// lifecycle implementation.
func (m *Manager) PreparePath(customPath, branch string) (string, error) {
	return m.preparePath(customPath, branch, nil)
}

// PreparePathForRepository applies KWT's destination policy using an explicit
// registered repository identity rather than inferring it from the origin
// remote.
func (m *Manager) PreparePathForRepository(
	customPath, branch, repository string,
) (string, error) {
	repoInfo, ok := url.CanonicalRepositoryInfo(repository)
	if !ok {
		return "", fmt.Errorf("invalid repository identity %q", repository)
	}
	return m.preparePath(customPath, branch, repoInfo)
}

// RefusedPathError reports a configured worktree path that kwt does not use.
// The user must change their config to continue.
type RefusedPathError struct {
	message string
}

func (e *RefusedPathError) Error() string { return e.message }

// preparePath resolves and prepares the worktree path, creating parent directories if needed.
func (m *Manager) preparePath(
	customPath, branch string, repoInfo *url.RepositoryInfo,
) (string, error) {
	path := customPath
	generated := path == ""
	if generated {
		generatedPath, err := m.generateWorktreePathForRepository(branch, repoInfo)
		if err != nil {
			return "", fmt.Errorf("failed to generate worktree path: %w", err)
		}
		if err := m.checkGeneratedPath(generatedPath); err != nil {
			return "", err
		}
		path = generatedPath
	}

	if !generated {
		expandedPath, err := utils.ExpandPath(path)
		if err != nil {
			return "", fmt.Errorf("failed to expand path: %w", err)
		}
		// With a trailing slash, filepath.Dir would name the destination itself.
		path = filepath.Clean(expandedPath)
	}

	if err := tmux.ValidateStartDirectory(path); err != nil {
		return "", err
	}

	if m.config.Worktree.AutoMkdir {
		dir := filepath.Dir(path)
		if err := os.MkdirAll(dir, 0755); err != nil {
			if pathErr, ok := errors.AsType[*os.PathError](err); ok && errors.Is(err, os.ErrExist) {
				if target, linkErr := os.Readlink(pathErr.Path); linkErr == nil {
					return "", fmt.Errorf("%s is a link to %s, which does not exist", pathErr.Path, target)
				}
			}
			return "", fmt.Errorf("failed to create directory: %w", err)
		}
	} else if !generated {
		if err := requireFolder(filepath.Dir(filepath.Clean(path))); err != nil {
			return "", err
		}
	}

	return path, nil
}

// requireFolder refuses a missing folder that worktree.auto_mkdir = false keeps
// kwt from creating. Git would create it.
func requireFolder(folder string) error {
	if _, err := os.Stat(folder); errors.Is(err, os.ErrNotExist) {
		return &RefusedPathError{message: fmt.Sprintf(
			"the folder %s does not exist, and worktree.auto_mkdir is false; create it, or set worktree.auto_mkdir to true", folder,
		)}
	}
	return nil
}

// generateWorktreePath generates a path for a new worktree using template configuration.
func (m *Manager) generateWorktreePath(branch string) (string, error) {
	return m.generateWorktreePathForRepository(branch, nil)
}

func (m *Manager) generateWorktreePathForRepository(
	branch string, repoInfo *url.RepositoryInfo,
) (string, error) {
	if repoInfo == nil {
		var err error
		repoInfo, err = m.repositoryInfo()
		if err != nil {
			return "", err
		}
	}
	branch = encodeBranchForWorktreePath(branch)
	if repositoryGit, ok := m.git.(bareContainerGit); ok {
		containerPath, err := repositoryGit.GetBareContainerPath()
		if err != nil {
			return "", fmt.Errorf("failed to resolve bare repository container: %w", err)
		}
		if containerPath != "" {
			naming := m.config.Naming
			processor, err := template.NewWithEnvironmentOptions(
				"{{.Branch}}",
				naming.SanitizeChars,
				template.EnvironmentOptions{
					ExpandSanitizeChars: !naming.SanitizeCharsRepositoryLocal,
				},
			)
			if err != nil {
				return "", fmt.Errorf("failed to prepare bare-container naming: %w", err)
			}
			path, err := processor.GeneratePath(containerPath, repoInfo, branch)
			if err != nil {
				return "", fmt.Errorf("failed to generate bare-container path: %w", err)
			}
			return path, ensurePathWithinBase(containerPath, path)
		}
	}

	// Determine effective base directory: per-repo setting overrides global
	baseDir, err := utils.ExpandPath(m.config.Worktree.BaseDir)
	if err != nil {
		return "", fmt.Errorf("failed to expand worktree base: %w", err)
	}
	unsetBaseDir := m.config.Worktree.UnsetBaseDir
	if len(m.config.RepositorySettings) > 0 {
		repoRoot, err := m.git.GetMainRepositoryPath()
		if err != nil {
			return "", fmt.Errorf("failed to get repository path: %w", err)
		}
		if setting := findRepoSetting(m.config.RepositorySettings, repoRoot); setting != nil && setting.BaseDir != "" {
			unsetBaseDir = ""
			baseDir, err = utils.ExpandPathReferences(setting.BaseDir)
			if err != nil {
				return "", fmt.Errorf("failed to expand repository basedir: %w", err)
			}
			// Start at the main checkout, so the folder kwt runs in does not
			// change where worktrees go.
			if !filepath.IsAbs(baseDir) {
				baseDir = filepath.Join(repoRoot, baseDir)
			}
		}
	}
	if unsetBaseDir != "" {
		return "", &RefusedPathError{message: fmt.Sprintf(
			"worktree.basedir is %q, but the variable is empty or not set", unsetBaseDir,
		)}
	}
	if !m.config.Worktree.AutoMkdir {
		if err := requireFolder(baseDir); err != nil {
			return "", err
		}
	}
	namingTemplate := m.config.Naming.Template

	// Use template if configured, otherwise fall back to default URL hierarchy
	if namingTemplate != "" {
		// Create template processor
		naming := m.config.Naming
		environmentOptions := template.EnvironmentOptions{
			ExpandTemplate:      !naming.TemplateRepositoryLocal,
			ExpandSanitizeChars: !naming.SanitizeCharsRepositoryLocal,
		}
		processor, err := template.NewWithEnvironmentOptions(
			namingTemplate,
			naming.SanitizeChars,
			environmentOptions,
		)
		if err != nil {
			return "", unusableTemplate(namingTemplate, err)
		}

		// Generate path using template
		path, err := processor.GeneratePath(baseDir, repoInfo, branch)
		if err != nil {
			return "", unusableTemplate(namingTemplate, err)
		}

		return path, ensurePathWithinBase(baseDir, path)
	}

	// Fall back to default URL hierarchy
	path := url.GenerateWorktreePath(baseDir, repoInfo, branch)
	return path, ensurePathWithinBase(baseDir, path)
}

func unusableTemplate(namingTemplate string, err error) error {
	return &RefusedPathError{message: fmt.Sprintf("cannot use naming.template %q: %v", namingTemplate, err)}
}

// maxSymlinks stops a loop of links. Go's filepath.EvalSymlinks has the same limit.
const maxSymlinks = 255

// checkGeneratedPath refuses two kinds of configured path. A symlink committed
// to the repository would let its contents choose where kwt writes. The Git
// directory is for Git's own files: in its worktrees folder, `git worktree
// prune` deletes anything that Git does not recognize, including uncommitted
// files.
func (m *Manager) checkGeneratedPath(path string) error {
	commonDir, err := m.git.GetCommonDir()
	if err != nil {
		return fmt.Errorf("failed to check worktree path: %w", err)
	}
	mainPath, err := m.git.GetMainRepositoryPath()
	if err != nil {
		return fmt.Errorf("failed to check worktree path: %w", err)
	}
	// Stop at a loop of links here: checking each link starts Git processes.
	if _, err := resolveExistingPathPrefix(path); err != nil {
		return fmt.Errorf("failed to resolve worktree path: %w", err)
	}
	// Continue with the path that the links lead to. A link to a folder that
	// does not exist yet would otherwise look like an ordinary missing name.
	path, err = m.refuseCommittedSymlinks(path)
	if err != nil {
		return err
	}
	resolved, err := resolveExistingPathPrefix(path)
	if err != nil {
		return fmt.Errorf("failed to resolve worktree path: %w", err)
	}
	// A bare repository's own folder is its Git directory, so only the records
	// folder is refused there.
	records := filepath.Join(commonDir, "worktrees")
	folder := commonDir
	if utils.PathKey(mainPath) == utils.PathKey(commonDir) {
		folder = records
	}
	// Git creates the records folder with the first linked worktree. Until then
	// the file system cannot tell whether another letter case names it.
	name := ""
	if below, err := filepath.Rel(commonDir, resolved); err == nil {
		name, _, _ = strings.Cut(filepath.ToSlash(below), "/")
	}
	if utils.IsSameOrChildPath(resolved, folder) ||
		utils.IsSameOrChildPath(resolved, records) || strings.EqualFold(name, "worktrees") {
		return &RefusedPathError{message: fmt.Sprintf(
			"basedir leads to a folder that Git keeps for its own files: %s (change it in [worktree] or [[repository_settings]])",
			folder,
		)}
	}
	return nil
}

// refuseCommittedSymlinks follows path one name at a time, as the operating
// system does. A user's own link can lead to a committed one, so checking only
// the names in path would miss it. It returns path without symlinks.
func (m *Manager) refuseCommittedSymlinks(path string) (string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("failed to check worktree path: %w", err)
	}
	separator := string(filepath.Separator)
	split := func(path string) []string { return strings.Split(filepath.ToSlash(path), "/") }
	volume := filepath.VolumeName(path)
	current, names := volume+separator, split(path[len(volume):])
	for links := 0; len(names) > 0; {
		name := names[0]
		names = names[1:]
		if name == ".." {
			current = filepath.Dir(current)
			continue
		}
		next := filepath.Join(current, name)
		info, err := os.Lstat(next)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("failed to check worktree path: %w", err)
		}
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			current = next
			continue
		}
		if links++; links > maxSymlinks {
			return "", fmt.Errorf("failed to check worktree path: too many symlinks in %s", path)
		}
		committed, err := m.git.IsCommittedSymlink(next)
		if err != nil {
			return "", fmt.Errorf("failed to check worktree path: %w", err)
		}
		if committed {
			return "", &RefusedPathError{message: fmt.Sprintf(
				"basedir goes through a symlink that the repository commits: %s (change it in [worktree] or [[repository_settings]])",
				next,
			)}
		}
		target, err := os.Readlink(next)
		if err != nil {
			return "", fmt.Errorf("failed to check worktree path: %w", err)
		}
		targetVolume := filepath.VolumeName(target)
		if targetVolume != "" || os.IsPathSeparator(target[0]) {
			current = cmp.Or(targetVolume, filepath.VolumeName(current)) + separator
		}
		names = append(split(target[len(targetVolume):]), names...)
	}
	return current, nil
}

func encodeBranchForWorktreePath(branch string) string {
	return strings.NewReplacer("%", "%25", "#", "%23").Replace(branch)
}

func (m *Manager) repositoryInfo() (*url.RepositoryInfo, error) {
	return RepositoryInfoFromGit(m.git)
}

// RepoIdentityGit is the minimal git surface RepositoryInfoFromGit needs: the
// origin URL and the main-repository path. GitInterface satisfies it, and so
// does *git.Git, so the single canonical resolver serves every surface that
// reports repository identity (kwt list, kwt list -g discovery, and project
// registration) rather than each re-deriving a divergent fallback.
type RepoIdentityGit interface {
	GetRepositoryURL() (string, error)
	GetMainRepositoryPath() (string, error)
}

// CachedIdentityGit memoizes the RepoIdentityGit surface so one identity
// resolution pass costs at most one `git remote get-url` and one
// `git rev-parse` subprocess, however many consumers ask. Discovery, for
// example, records the remote URL on the entry and then resolves identity
// through the same URL; without the cache each read is a fresh subprocess.
type CachedIdentityGit struct {
	g        RepoIdentityGit
	urlOnce  bool
	url      string
	urlErr   error
	mainOnce bool
	main     string
	mainErr  error
}

// NewCachedIdentityGit wraps g with per-call memoization. Not safe for
// concurrent use; create one per resolution pass.
func NewCachedIdentityGit(g RepoIdentityGit) *CachedIdentityGit {
	return &CachedIdentityGit{g: g}
}

func (c *CachedIdentityGit) GetRepositoryURL() (string, error) {
	if !c.urlOnce {
		c.urlOnce = true
		c.url, c.urlErr = c.g.GetRepositoryURL()
	}
	return c.url, c.urlErr
}

func (c *CachedIdentityGit) GetMainRepositoryPath() (string, error) {
	if !c.mainOnce {
		c.mainOnce = true
		c.main, c.mainErr = c.g.GetMainRepositoryPath()
	}
	return c.main, c.mainErr
}

// RepositoryInfoFromGit returns repository identity from origin when the
// origin passes the remote-derived canonical bar
// (url.CanonicalRepositoryInfoFromRemote), falling back to a path-safe local
// identity (a "local/..." full path) otherwise. Raw `git remote get-url`
// output is ambiguous: git accepts a relative filesystem path with no leading
// "./" ("cache/team/repo.git"), which must not launder into a
// shareable-looking identity. This is the single canonical resolver; all
// identity-reporting surfaces route through it so a repository without a
// usable (barred or missing) remote gets the same identity everywhere.
func RepositoryInfoFromGit(g RepoIdentityGit) (*url.RepositoryInfo, error) {
	repoURL, urlErr := g.GetRepositoryURL()
	if urlErr == nil {
		if repoInfo, ok := url.CanonicalRepositoryInfoFromRemote(repoURL); ok {
			return repoInfo, nil
		}
		urlErr = fmt.Errorf(
			"origin %q does not qualify as a canonical repository identity", repoURL)
	} else {
		urlErr = fmt.Errorf("failed to get repository URL: %w", urlErr)
	}

	repoRoot, pathErr := g.GetMainRepositoryPath()
	if pathErr != nil {
		return nil, fmt.Errorf("%v; failed to get repository path for local fallback: %w", urlErr, pathErr)
	}
	repoInfo, pathErr := RepositoryInfoFromLocalPath(repoRoot)
	if pathErr != nil {
		return nil, fmt.Errorf("%v; failed to build local repository identity: %w", urlErr, pathErr)
	}
	return repoInfo, nil
}

// RepositoryInfoWithProjects extends the canonical resolver with the single
// registered-identity precedence policy: when the repository's main path
// matches a registered project whose configured Repository is canonical, the
// REGISTERED identity wins, so a checkout whose origin is a fork still
// reports the project's canonical identity on every surface (list enrichment,
// global discovery, session-name derivation) and joins with the
// registry-backed `projects` surface. For unregistered repositories — or a
// registered project whose identity is not canonical —
// RepositoryInfoFromGit's origin-then-local precedence applies unchanged.
func RepositoryInfoWithProjects(
	g RepoIdentityGit, projects []models.Project,
) (*url.RepositoryInfo, error) {
	if info, ok := registeredProjectIdentity(g, projects); ok {
		return info, nil
	}
	return RepositoryInfoFromGit(g)
}

// registeredProjectIdentity returns the canonical identity pinned by a
// registered project whose Path is the repository's main path, if any.
func registeredProjectIdentity(
	g RepoIdentityGit, projects []models.Project,
) (*url.RepositoryInfo, bool) {
	if len(projects) == 0 {
		return nil, false
	}
	mainPath, err := g.GetMainRepositoryPath()
	if err != nil {
		return nil, false
	}
	mainPath = utils.CanonicalPath(mainPath)
	for _, project := range projects {
		if project.Path == "" || utils.CanonicalPath(project.Path) != mainPath {
			continue
		}
		if info, ok := url.CanonicalRepositoryInfo(project.Repository); ok {
			return info, true
		}
	}
	return nil, false
}

// RepositoryInfoFromLocalPath builds the path-safe local identity ("local/..."
// full path) for a repository root that has no usable remote. It is the raw-path
// entry point to the same canonical local fallback RepositoryInfoFromGit uses,
// for callers that hold a directory path rather than a git surface.
func RepositoryInfoFromLocalPath(repoRoot string) (*url.RepositoryInfo, error) {
	return repositoryInfoFromLocalPath(repoRoot, true, true)
}

// RepositoryInfoFromLexicalLocalPath builds a local identity without touching
// the filesystem, for paths already known to be unreadable or timed out.
func RepositoryInfoFromLexicalLocalPath(repoRoot string) (*url.RepositoryInfo, error) {
	return repositoryInfoFromLocalPath(repoRoot, true, false)
}

// RepositoryInfoFromExactLocalPath derives a local identity without changing
// the caller's path spelling. Project registry paths may legitimately end in
// whitespace, so identity-bound registry operations use this variant.
func RepositoryInfoFromExactLocalPath(repoRoot string) (*url.RepositoryInfo, error) {
	return repositoryInfoFromLocalPath(repoRoot, false, true)
}

func repositoryInfoFromLocalPath(repoRoot string, trim, resolveFS bool) (*url.RepositoryInfo, error) {
	if trim {
		repoRoot = strings.TrimSpace(repoRoot)
	}
	if repoRoot == "" {
		return nil, fmt.Errorf("empty repository path")
	}
	cleanPath := repoRoot
	if absPath, err := absolutePathPreservingTrailingWhitespace(cleanPath); err == nil {
		cleanPath = absPath
	} else {
		return nil, err
	}
	if resolveFS {
		if resolvedPath, err := utils.ResolvePathBounded(context.Background(), cleanPath); err == nil && resolvedPath != "" {
			cleanPath = resolvedPath
		}
	}
	name := filepath.Base(cleanPath)
	if name == "" || name == "." || name == string(filepath.Separator) {
		name = filepath.ToSlash(cleanPath)
	}
	return &url.RepositoryInfo{
		Repository: name,
		FullPath:   localRepositoryFullPath(cleanPath),
	}, nil
}

func absolutePathPreservingTrailingWhitespace(path string) (string, error) {
	suffix := path[len(strings.TrimRightFunc(path, unicode.IsSpace)):]
	absPath, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if suffix != "" && !strings.HasSuffix(absPath, suffix) {
		absPath += suffix
	}
	return absPath, nil
}

func localRepositoryFullPath(cleanPath string) string {
	slashPath := slashLocalPath(cleanPath)
	volumeName, slashPath := splitLocalPathVolume(slashPath)
	slashPath = strings.TrimLeft(slashPath, "/")

	parts := []string{"local"}
	if volumeName != "" {
		volumeName = strings.Trim(volumeName, "/")
		if volumeName != "" {
			parts = append(parts, volumeName)
		}
	}
	if slashPath != "" {
		parts = append(parts, slashPath)
	}
	return strings.Join(parts, "/")
}

func slashLocalPath(cleanPath string) string {
	slashPath := filepath.ToSlash(cleanPath)
	if runtime.GOOS == "windows" || isWindowsPathLiteral(cleanPath) {
		return strings.ReplaceAll(slashPath, `\`, "/")
	}
	slashPath = strings.ReplaceAll(slashPath, "%", "%25")
	return strings.ReplaceAll(slashPath, `\`, "%5C")
}

func isWindowsPathLiteral(cleanPath string) bool {
	if len(cleanPath) >= 2 && cleanPath[1] == ':' {
		return true
	}
	return strings.HasPrefix(cleanPath, `\\`) || strings.HasPrefix(cleanPath, "//")
}

func splitLocalPathVolume(slashPath string) (string, string) {
	if len(slashPath) >= 2 && slashPath[1] == ':' {
		return slashPath[:1], slashPath[2:]
	}
	if strings.HasPrefix(slashPath, "//") {
		rest := strings.TrimLeft(slashPath, "/")
		host, rest, ok := strings.Cut(rest, "/")
		if !ok {
			return host, ""
		}
		share, rest, ok := strings.Cut(rest, "/")
		if !ok {
			return host + "/" + share, ""
		}
		return host + "/" + share, rest
	}
	return "", slashPath
}

func ensurePathWithinBase(baseDir, path string) error {
	baseResolved, err := resolveExistingPathPrefix(baseDir)
	if err != nil {
		return fmt.Errorf("failed to resolve worktree base path: %w", err)
	}
	pathResolved, err := resolveExistingPathPrefix(path)
	if err != nil {
		return fmt.Errorf("failed to resolve generated worktree path: %w", err)
	}
	rel, err := filepath.Rel(baseResolved, pathResolved)
	if err != nil {
		return fmt.Errorf("failed to compare generated path with worktree base: %w", err)
	}
	if rel == "." || (!filepath.IsAbs(rel) && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))) {
		return nil
	}
	return fmt.Errorf("generated worktree path %s is outside worktree base %s", path, baseDir)
}

// resolveExistingPathPrefix resolves symlinks in the part of rawPath that
// exists, and spells that part as the volume stores it.
func resolveExistingPathPrefix(rawPath string) (string, error) {
	absPath, err := filepath.Abs(rawPath)
	if err != nil {
		return "", err
	}

	if resolved, err := filepath.EvalSymlinks(absPath); err == nil {
		return utils.StoredPath(resolved), nil
	} else if !os.IsNotExist(err) {
		return "", err
	}

	current := absPath
	var missingParts []string
	for {
		parent := filepath.Dir(current)
		if parent == current {
			return filepath.Clean(absPath), nil
		}
		missingParts = append(missingParts, filepath.Base(current))
		current = parent

		resolved, err := filepath.EvalSymlinks(current)
		if err == nil {
			resolved = utils.StoredPath(resolved)
			for i := len(missingParts) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, missingParts[i])
			}
			return filepath.Clean(resolved), nil
		}
		if !os.IsNotExist(err) {
			return "", err
		}
	}
}
