package worktree

import (
	"cmp"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	configpkg "go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/registry"
	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/pkg/models"
	shared "go.kenn.io/kwt/worktree"
)

// mockGit is a mock implementation of git operations for testing
type mockGit struct {
	worktrees         []models.Worktree
	repoName          string
	repoPath          string
	bareContainerPath string
	commonDir         string
	symlinkChecks     int
	repoURL           string
	repoURLError      error
	addError          error
	listError         error
	recentCommits     []models.CommitInfo
	mainRepoPathError error
	trackingSource    string
	existingSource    string
}

type mockRemoteSourceState struct {
	entries              map[string]*registry.WorktreeEntry
	creationActive       bool
	creationReleaseError error
}

type materializedAddError struct {
	error
}

func (m *mockRemoteSourceState) CompareAndSwap(
	path string,
	expected *registry.WorktreeEntry,
	replacement *registry.WorktreeEntry,
) (bool, error) {
	entry, ok := m.entries[path]
	if expected == nil {
		if ok {
			return false, nil
		}
	} else if !ok || !reflect.DeepEqual(entry, expected) {
		return false, nil
	}
	if m.entries == nil {
		m.entries = make(map[string]*registry.WorktreeEntry)
	}
	delete(m.entries, path)
	if replacement != nil {
		copied := *replacement
		m.entries[replacement.Path] = &copied
	}
	return true, nil
}

func (m *mockRemoteSourceState) Get(
	path string,
) (*registry.WorktreeEntry, bool) {
	entry, ok := m.entries[path]
	if !ok {
		return nil, false
	}
	copied := *entry
	return &copied, true
}

func (m *mockRemoteSourceState) AcquireCreation(
	_ string,
) (func() error, bool, error) {
	if m.creationActive {
		return nil, false, nil
	}
	m.creationActive = true
	return func() error {
		m.creationActive = false
		return m.creationReleaseError
	}, true, nil
}

func (m *mockRemoteSourceState) CompleteCreation(
	path string,
	token string,
	generation string,
) (bool, error) {
	entry, ok := m.entries[path]
	if !ok || entry.CreationToken != token {
		return false, nil
	}
	entry.CreationToken = ""
	entry.Generation = generation
	return true, nil
}

func (m *mockRemoteSourceState) ReclaimCreation(
	path string,
	token string,
	replacement *registry.WorktreeEntry,
) (bool, error) {
	entry, ok := m.entries[path]
	if !ok || entry.CreationToken != token {
		return false, nil
	}
	copied := *replacement
	m.entries[path] = &copied
	return true, nil
}

func (m *mockRemoteSourceState) AbortCreation(
	path string,
	token string,
	previous *registry.WorktreeEntry,
) (bool, error) {
	entry, ok := m.entries[path]
	if !ok || entry.CreationToken != token {
		return false, nil
	}
	delete(m.entries, path)
	if previous != nil {
		copied := *previous
		copied.UnreviewedRemoteSource =
			previous.UnreviewedRemoteSource &&
				entry.UnreviewedRemoteSource
		m.entries[path] = &copied
	}
	return true, nil
}

func (m *mockGit) ListWorktrees() ([]models.Worktree, error) {
	if m.listError != nil {
		return nil, m.listError
	}
	return m.worktrees, nil
}

func (m *mockGit) ReadWorktreeGeneration(path string) (string, error) {
	for _, worktree := range m.worktrees {
		if utils.PathKey(worktree.Path) != utils.PathKey(path) {
			continue
		}
		if worktree.Generation == "" {
			return "", errors.New("worktree generation is not initialized")
		}
		return worktree.Generation, nil
	}
	return "", errors.New("worktree not found")
}

// newMockManager isolates application naming and provenance policy. Real Git
// creation and rollback are covered by shared_creation_test.go and CLI fixtures.
func newMockManager(g *mockGit, cfg *models.Config) *Manager {
	m := &Manager{git: g, config: cfg, openRemoteSourceState: func() (remoteSourceState, error) { return registry.New() }}
	m.listGit = func(context.Context) ([]models.Worktree, error) { return g.ListWorktrees() }
	m.readIdentity = func(_ context.Context, path string) (string, error) { return g.ReadWorktreeGeneration(path) }
	m.createGit = func(_ context.Context, opts CreateOptions) (shared.CreateResult, error) {
		result := shared.CreateResult{}
		if g.addError != nil {
			var materialized materializedAddError
			if errors.As(g.addError, &materialized) {
				result.Path = opts.Path
			}
			return result, g.addError
		}
		const generation = "0123456789abcdef0123456789abcdef"
		if opts.Source != "" {
			g.trackingSource = opts.Source
		} else if !opts.NewBranch {
			g.existingSource = opts.Branch
		}
		for i := range g.worktrees {
			if utils.PathKey(g.worktrees[i].Path) == utils.PathKey(opts.Path) {
				g.worktrees = append(g.worktrees[:i], g.worktrees[i+1:]...)
				break
			}
		}
		g.worktrees = append(g.worktrees, models.Worktree{Path: opts.Path, Branch: opts.Branch, Generation: generation})
		return shared.CreateResult{Path: opts.Path, Branch: opts.Branch, IdentityValue: generation}, nil
	}
	return m
}

func (m *mockGit) GetRepositoryName() (string, error) {
	if m.repoName == "" {
		return "test-repo", nil
	}
	return m.repoName, nil
}

func (m *mockGit) GetRecentCommits(path string, limit int) ([]models.CommitInfo, error) {
	return m.recentCommits, nil
}

func (m *mockGit) Environment() []string { return os.Environ() }

func (m *mockGit) GetRepositoryURL() (string, error) {
	if m.repoURLError != nil {
		return "", m.repoURLError
	}
	if m.repoURL != "" {
		return m.repoURL, nil
	}
	return "https://github.com/test-user/test-repo.git", nil
}

func (m *mockGit) GetRepositoryPath() (string, error) {
	return m.GetMainRepositoryPath()
}

func (m *mockGit) GetMainRepositoryPath() (string, error) {
	if m.mainRepoPathError != nil {
		return "", m.mainRepoPathError
	}
	if m.repoPath == "" {
		return "/mock/repo/path", nil
	}
	return m.repoPath, nil
}

func (m *mockGit) GetCommonDir() (string, error) {
	if m.commonDir != "" {
		return m.commonDir, nil
	}
	root, err := m.GetMainRepositoryPath()
	return filepath.Join(root, ".git"), err
}

func (m *mockGit) IsCommittedSymlink(string) (bool, error) {
	m.symlinkChecks++
	return false, nil
}

func (m *mockGit) GetBareContainerPath() (string, error) {
	return m.bareContainerPath, nil
}

func TestManagerAddTrackingUsesRemoteSource(t *testing.T) {
	for _, tc := range []struct {
		name  string
		optIn bool
	}{
		{"default", false},
		{"opted-in", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.optIn && runtime.GOOS == "windows" {
				t.Skip("setup uses POSIX shell")
			}
			baseDir := t.TempDir()
			repoDir := t.TempDir()
			worktreePath := filepath.Join(baseDir, "remote-worktree")
			require.NoError(t, os.MkdirAll(worktreePath, 0755))
			require.NoError(t, os.WriteFile(
				filepath.Join(repoDir, "copy-me"),
				[]byte("untrusted"),
				0644,
			))
			mockG := &mockGit{repoPath: repoDir}
			state := &mockRemoteSourceState{}
			manager := newMockManager(mockG, &models.Config{
				Worktree: models.WorktreeConfig{
					BaseDir:   baseDir,
					AutoMkdir: true,
				},
				RepositorySettings: []models.RepositorySetting{{
					Repository:               repoDir,
					SetupUnreviewedCheckouts: tc.optIn,
					CopyFiles:                []string{"copy-me"},
					SetupCommands:            []string{"printf %s {{.Branch}} > setup-ran"},
				}},
				Fleet: models.FleetConfig{TokenEnv: "Custom_Fleet_Token"},
			})
			manager.openRemoteSourceState = func() (remoteSourceState, error) {
				return state, nil
			}

			created, err := manager.Create(t.Context(), CreateOptions{Branch: "feature/remote", Source: "origin/feature/remote", Path: worktreePath})
			path := created.Path

			require.NoError(t, err)
			assert.Equal(t, worktreePath, path)
			require.Len(t, mockG.worktrees, 1)
			assert.Equal(t, "feature/remote", mockG.worktrees[0].Branch)
			assert.Equal(t, "origin/feature/remote", mockG.trackingSource)
			require.Contains(t, state.entries, worktreePath)
			assert.True(t, state.entries[worktreePath].UnreviewedRemoteSource)
			assert.Equal(
				t,
				"0123456789abcdef0123456789abcdef",
				state.entries[worktreePath].Generation,
			)
			assert.NoFileExists(t, filepath.Join(worktreePath, "copy-me"))
			if !tc.optIn {
				assert.NoFileExists(t, filepath.Join(worktreePath, "setup-ran"))
				return
			}
			got, err := os.ReadFile(filepath.Join(worktreePath, "setup-ran"))
			require.NoError(t, err)
			assert.Equal(t, "feature/remote", string(got))
		})
	}
}

func TestManagerAddExistingMarksSourceUnreviewedAndSkipsSetup(t *testing.T) {
	baseDir := t.TempDir()
	repoDir := t.TempDir()
	worktreePath := filepath.Join(baseDir, "local-worktree")
	require.NoError(t, os.MkdirAll(worktreePath, 0755))
	require.NoError(t, os.WriteFile(
		filepath.Join(repoDir, "copy-me"),
		[]byte("trusted config, untrusted branch"),
		0644,
	))
	mockG := &mockGit{repoPath: repoDir}
	state := &mockRemoteSourceState{}
	manager := newMockManager(mockG, &models.Config{
		Worktree: models.WorktreeConfig{
			BaseDir:   baseDir,
			AutoMkdir: true,
		},
		RepositorySettings: []models.RepositorySetting{{
			Repository: repoDir,
			CopyFiles:  []string{"copy-me"},
		}},
		Fleet: models.FleetConfig{TokenEnv: "Custom_Fleet_Token"},
	})
	manager.openRemoteSourceState = func() (remoteSourceState, error) {
		return state, nil
	}

	created, err := manager.Create(t.Context(), CreateOptions{Branch: "feature/local", Path: worktreePath, NewBranch: false})
	path := created.Path

	require.NoError(t, err)
	assert.Equal(t, worktreePath, path)
	assert.Equal(t, "feature/local", mockG.existingSource)
	require.Contains(t, state.entries, worktreePath)
	assert.True(t, state.entries[worktreePath].UnreviewedRemoteSource)
	assert.Equal(
		t,
		"0123456789abcdef0123456789abcdef",
		state.entries[worktreePath].Generation,
	)
	assert.NoFileExists(t, filepath.Join(worktreePath, "copy-me"))
}

func TestManagerAddTrackingRestoresExistingMarkerAfterGitFailure(t *testing.T) {
	worktreePath := t.TempDir()
	future := time.Now().Add(time.Hour)
	generation := "fedcba9876543210fedcba9876543210"
	state := &mockRemoteSourceState{entries: map[string]*registry.WorktreeEntry{
		worktreePath: {
			Path:                   worktreePath,
			Branch:                 "feature/existing",
			Repository:             "github.com/acme/widget",
			ExpiresAt:              &future,
			Generation:             generation,
			UnreviewedRemoteSource: false,
		},
	}}
	manager := newMockManager(&mockGit{
		addError: errors.New("already checked out"),
		worktrees: []models.Worktree{{
			Path:       worktreePath,
			Branch:     "feature/existing",
			Generation: generation,
		}},
	}, &models.Config{})
	manager.openRemoteSourceState = func() (remoteSourceState, error) {
		return state, nil
	}

	_, err := manager.Create(t.Context(), CreateOptions{Branch: "feature/existing", Source: "refs/remotes/origin/feature/existing", Path: worktreePath})

	require.Error(t, err)
	entry, ok := state.entries[worktreePath]
	require.True(t, ok, "failed repeated add must retain the safety marker")
	assert.False(t, entry.UnreviewedRemoteSource)
	assert.Equal(t, "github.com/acme/widget", entry.Repository)
	assert.Equal(t, &future, entry.ExpiresAt)
	assert.Equal(t, generation, entry.Generation)
}

func TestManagerAddTrackingReplacesStaleMetadataAfterSuccess(t *testing.T) {
	worktreePath := t.TempDir()
	expired := time.Now().Add(-time.Hour)
	state := &mockRemoteSourceState{entries: map[string]*registry.WorktreeEntry{
		worktreePath: {
			Path:                   worktreePath,
			Branch:                 "feature/stale",
			Repository:             "github.com/acme/old",
			ExpiresAt:              &expired,
			UnreviewedRemoteSource: true,
		},
	}}
	manager := newMockManager(&mockGit{}, &models.Config{})
	manager.openRemoteSourceState = func() (remoteSourceState, error) {
		return state, nil
	}

	_, err := manager.Create(t.Context(), CreateOptions{Branch: "feature/reused", Source: "refs/remotes/origin/feature/reused", Path: worktreePath})

	require.NoError(t, err)
	entry, ok := state.entries[worktreePath]
	require.True(t, ok)
	assert.Equal(t, "feature/reused", entry.Branch)
	assert.Empty(t, entry.Repository)
	assert.Nil(t, entry.ExpiresAt)
	assert.True(t, entry.UnreviewedRemoteSource)
}

func TestManagerAddTrackingRetainsMarkerWhenFailedCheckoutPathExists(t *testing.T) {
	worktreePath := t.TempDir()
	state := &mockRemoteSourceState{}
	manager := newMockManager(&mockGit{addError: materializedAddError{
		error: errors.New("checkout failed"),
	}}, &models.Config{})
	manager.openRemoteSourceState = func() (remoteSourceState, error) {
		return state, nil
	}

	_, err := manager.Create(t.Context(), CreateOptions{Branch: "feature/partial", Source: "refs/remotes/origin/feature/partial", Path: worktreePath})

	require.Error(t, err)
	entry, ok := state.entries[worktreePath]
	require.True(t, ok, "a possibly materialized checkout must remain isolated")
	assert.True(t, entry.UnreviewedRemoteSource)
	assert.Empty(t, entry.CreationToken)
}

func TestManagerAddTrackingReportsOperationAndCreationReleaseErrors(t *testing.T) {
	worktreePath := filepath.Join(t.TempDir(), "failed-worktree")
	operationErr := errors.New("checkout failed")
	releaseErr := errors.New("creation lock release failed")
	state := &mockRemoteSourceState{creationReleaseError: releaseErr}
	manager := newMockManager(&mockGit{addError: operationErr}, &models.Config{})
	manager.openRemoteSourceState = func() (remoteSourceState, error) {
		return state, nil
	}

	_, err := manager.Create(t.Context(), CreateOptions{Branch: "feature/failure", Source: "refs/remotes/origin/feature/failure", Path: worktreePath})

	require.ErrorIs(t, err, operationErr)
	require.ErrorIs(t, err, releaseErr)
}

func TestManagerAddTrackingRejectsActiveCreationMarker(t *testing.T) {
	worktreePath := filepath.Join(t.TempDir(), "creating-worktree")
	state := &mockRemoteSourceState{entries: map[string]*registry.WorktreeEntry{
		worktreePath: {
			Path:          worktreePath,
			Branch:        "feature/creating",
			CreationToken: "active-creation",
		},
	}, creationActive: true}
	mockG := &mockGit{}
	manager := newMockManager(mockG, &models.Config{})
	manager.openRemoteSourceState = func() (remoteSourceState, error) {
		return state, nil
	}

	_, err := manager.Create(t.Context(), CreateOptions{Branch: "feature/competing", Source: "refs/remotes/origin/feature/competing", Path: worktreePath})

	require.ErrorContains(t, err, "worktree creation in progress")
	assert.Empty(t, mockG.worktrees)
	entry, ok := state.entries[worktreePath]
	require.True(t, ok)
	assert.Equal(t, "active-creation", entry.CreationToken)
}

func TestManagerAddTrackingRecoversAbandonedCreationMarker(t *testing.T) {
	worktreePath := filepath.Join(t.TempDir(), "abandoned-worktree")
	state := &mockRemoteSourceState{entries: map[string]*registry.WorktreeEntry{
		worktreePath: {
			Path:          worktreePath,
			Branch:        "feature/abandoned",
			CreationToken: "abandoned-creation",
		},
	}}
	mockG := &mockGit{}
	manager := newMockManager(mockG, &models.Config{})
	manager.openRemoteSourceState = func() (remoteSourceState, error) {
		return state, nil
	}

	created, err := manager.Create(t.Context(), CreateOptions{Branch: "feature/recovered", Source: "refs/remotes/origin/feature/recovered", Path: worktreePath})
	path := created.Path

	require.NoError(t, err)
	assert.Equal(t, worktreePath, path)
	assert.Len(t, mockG.worktrees, 1)
	entry, ok := state.entries[worktreePath]
	require.True(t, ok)
	assert.Equal(t, "feature/recovered", entry.Branch)
	assert.Empty(t, entry.CreationToken)
	assert.Equal(t, "0123456789abcdef0123456789abcdef", entry.Generation)
	assert.True(t, entry.UnreviewedRemoteSource)
}

func TestManagerAddTrackingFinalizesAbandonedCompletedCheckout(t *testing.T) {
	worktreePath := filepath.Join(t.TempDir(), "completed-worktree")
	generation := "fedcba9876543210fedcba9876543210"
	state := &mockRemoteSourceState{entries: map[string]*registry.WorktreeEntry{
		worktreePath: {
			Path:                   worktreePath,
			Branch:                 "feature/completed",
			CreationToken:          "abandoned-creation",
			UnreviewedRemoteSource: true,
		},
	}}
	mockG := &mockGit{worktrees: []models.Worktree{{
		Path:       worktreePath,
		Branch:     "feature/completed",
		Generation: generation,
	}}}
	manager := newMockManager(mockG, &models.Config{})
	manager.openRemoteSourceState = func() (remoteSourceState, error) {
		return state, nil
	}

	_, err := manager.Create(t.Context(), CreateOptions{Branch: "feature/replacement", Source: "refs/remotes/origin/feature/replacement", Path: worktreePath})

	require.ErrorContains(t, err, "recovered completed remote-source worktree")
	assert.Len(t, mockG.worktrees, 1, "recovery must not replace the checkout")
	entry, ok := state.entries[worktreePath]
	require.True(t, ok)
	assert.Equal(t, "feature/completed", entry.Branch)
	assert.Empty(t, entry.CreationToken)
	assert.Equal(t, generation, entry.Generation)
	assert.True(t, entry.UnreviewedRemoteSource)
}

func TestManagerAddTrackingPreservesAbandonedGenerationlessCheckout(
	t *testing.T,
) {
	worktreePath := filepath.Join(t.TempDir(), "incomplete-worktree")
	require.NoError(t, os.MkdirAll(worktreePath, 0o755))
	state := &mockRemoteSourceState{entries: map[string]*registry.WorktreeEntry{
		worktreePath: {
			Path:                   worktreePath,
			Branch:                 "feature/incomplete",
			CreationToken:          "abandoned-creation",
			UnreviewedRemoteSource: true,
		},
	}}
	mockG := &mockGit{
		addError: errors.New("already registered without a generation"),
		worktrees: []models.Worktree{{
			Path:   worktreePath,
			Branch: "feature/incomplete",
		}},
	}
	manager := newMockManager(mockG, &models.Config{})
	manager.openRemoteSourceState = func() (remoteSourceState, error) {
		return state, nil
	}

	_, err := manager.Create(t.Context(), CreateOptions{Branch: "feature/incomplete", Source: "refs/remotes/origin/feature/incomplete", Path: worktreePath})

	require.ErrorContains(t, err, "already registered without a generation")
	entry, ok := state.entries[worktreePath]
	require.True(t, ok)
	assert.Empty(t, entry.CreationToken)
	assert.Empty(t, entry.Generation)
	assert.Equal(t, "feature/incomplete", entry.Branch)
	assert.True(t, entry.UnreviewedRemoteSource)
}

func TestManagerAddTrackingDoesNotExpandRemoteBranchEnvironmentReferences(
	t *testing.T,
) {
	trustedBase := t.TempDir()
	t.Setenv("KWT_TEST_WORKTREE_BASE", trustedBase)
	t.Setenv("KWT_GITHUB_TOKEN", "credential-must-not-appear-in-path")
	mockG := &mockGit{repoURL: "https://github.com/acme/widget.git"}
	manager := newMockManager(mockG, &models.Config{
		Worktree: models.WorktreeConfig{
			BaseDir: "$KWT_TEST_WORKTREE_BASE",
		},
		Naming: models.NamingConfig{Template: "{{.Branch}}"},
	})
	manager.openRemoteSourceState = func() (remoteSourceState, error) {
		return &mockRemoteSourceState{}, nil
	}

	created, err := manager.Create(t.Context(), CreateOptions{Branch: "$KWT_GITHUB_TOKEN", Source: "refs/remotes/origin/$KWT_GITHUB_TOKEN", Path: ""})
	path := created.Path

	require.NoError(t, err)
	assert.Equal(t, filepath.Join(trustedBase, "$KWT_GITHUB_TOKEN"), path)
	assert.NotContains(t, path, "credential-must-not-appear-in-path")
}

func TestManagerGetWorktreePath(t *testing.T) {
	mockG := &mockGit{
		worktrees: []models.Worktree{
			{Path: "/path/to/feature-test", Branch: "feature/test"},
			{Path: "/path/to/main", Branch: "main"},
			{Path: "/path/to/bugfix", Branch: "bugfix/issue-123"},
		},
	}

	m := newMockManager(mockG, &models.Config{})

	tests := []struct {
		name     string
		pattern  string
		wantPath string
		wantErr  bool
	}{
		{
			name:     "MatchBranch",
			pattern:  "feature",
			wantPath: "/path/to/feature-test",
		},
		{
			name:     "MatchPath",
			pattern:  "bugfix",
			wantPath: "/path/to/bugfix",
		},
		{
			name:    "NoMatch",
			pattern: "nonexistent",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path, err := m.GetWorktreePath(tt.pattern)
			if (err != nil) != tt.wantErr {
				t.Errorf("GetWorktreePath() error = %v, wantErr %v", err, tt.wantErr)
				return
			}

			if !tt.wantErr && path != tt.wantPath {
				t.Errorf("GetWorktreePath() = %s, want %s", path, tt.wantPath)
			}
		})
	}
}

func TestMatchRemovalWorktrees(t *testing.T) {
	const composed = "crème"
	const decomposed = "cre\u0300me"
	first := models.Worktree{Branch: composed}
	second := models.Worktree{Branch: decomposed}
	angstroms := []models.Worktree{{Branch: "\u00c5"}, {Branch: "\u212b"}}
	defaults := []models.Worktree{
		{Path: "/path/to/feature-test", Branch: "feature/test"},
		{Path: "/path/to/main", Branch: "main"},
		{Path: "/path/to/bugfix", Branch: "bugfix/issue-123"},
		{Path: "/path/to/feature-auth", Branch: "feature/auth"},
		{Path: "/path/to/feature-api", Branch: "feature/api"},
	}
	features := []string{"feature/test", "feature/auth", "feature/api"}
	for _, tt := range []struct {
		name, pattern string
		worktrees     []models.Worktree
		want          []string
	}{
		{"MatchMultiple", "feature", defaults, features},
		{"MatchSingle", "main", defaults, []string{"main"}},
		{"MatchPath", "bugfix", defaults, []string{"bugfix/issue-123"}},
		{"NoMatch", "nonexistent", defaults, nil},
		{"CaseInsensitive", "FEATURE", defaults, features},
		{"composed branch", decomposed, []models.Worktree{first}, []string{composed}},
		{"decomposed branch", composed, []models.Worktree{second}, []string{decomposed}},
		{"exact composed", composed, []models.Worktree{first, second}, []string{composed}},
		{"exact decomposed", decomposed, []models.Worktree{first, second}, []string{decomposed}},
		{"exact A with ring", "\u00c5", angstroms, []string{"\u00c5"}},
		{"exact angstrom sign", "\u212b", angstroms, []string{"\u212b"}},
		{"case folded", "CRE\u0300ME", []models.Worktree{first, second}, []string{decomposed}},
		{"substring", "CRÈ", []models.Worktree{{Branch: "topic/" + decomposed}}, nil},
		{"case siblings", "fix", []models.Worktree{{Branch: "fix"}, {Branch: "Fix"}}, []string{"fix", "Fix"}},
		{"ambiguous", "CAFÉ-CRE\u0300ME", []models.Worktree{{Branch: "CAFÉ-CRÈME"}, {Branch: "CAFE\u0301-CRE\u0300ME"}}, []string{"CAFÉ-CRÈME", "CAFE\u0301-CRE\u0300ME"}},
		{"accent significant", composed, []models.Worktree{{Branch: "creme"}}, nil},
		{"prefix before path", "cafe", []models.Worktree{{Branch: "topic/cafe\u0301"}, {Branch: "other", Path: "/cafeteria"}}, []string{"topic/cafe\u0301"}},
		{"all raw prefixes", "cre", []models.Worktree{second, {Branch: "creme-x"}}, []string{decomposed, "creme-x"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			matches, err := new(Manager).MatchRemovalWorktrees(tt.worktrees, tt.pattern)
			require.NoError(t, err)
			var got []string
			for _, match := range matches {
				got = append(got, match.Branch)
			}
			assert.ElementsMatch(t, tt.want, got)
		})
	}
}

func TestMatchRemovalWorktreesResolvesEquivalentPaths(t *testing.T) {
	target := t.TempDir()
	alias := filepath.Join(t.TempDir(), "worktree-alias")
	if err := os.Symlink(target, alias); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	worktrees := []models.Worktree{{
		Path:   target,
		Branch: "feature/equivalent-path",
	}}

	matches, err := new(Manager).MatchRemovalWorktrees(worktrees, alias)
	require.NoError(t, err)

	require.Len(t, matches, 1)
	assert.Equal(t, "feature/equivalent-path", matches[0].Branch)
}

func TestMatchRemovalWorktreesPrefersExactPath(t *testing.T) {
	exactPath := filepath.Join(t.TempDir(), "task")
	worktrees := []models.Worktree{
		{Path: exactPath, Branch: "feature/task"},
		{Path: exactPath + "-old", Branch: "feature/task-old"},
	}

	matches, err := new(Manager).MatchRemovalWorktrees(worktrees, exactPath)
	require.NoError(t, err)

	require.Len(t, matches, 1)
	assert.Equal(t, "feature/task", matches[0].Branch)
}

func TestMatchRemovalWorktreesPrefersCaseFoldedWindowsExactPath(
	t *testing.T,
) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows path comparison")
	}
	worktrees := []models.Worktree{
		{Path: `C:\work\foo`, Branch: "feature/foo"},
		{Path: `C:\work\foo-old`, Branch: "feature/foo-old"},
	}

	matches, err := new(Manager).MatchRemovalWorktrees(worktrees, `c:\WORK\foo`)
	require.NoError(t, err)

	require.Len(t, matches, 1)
	assert.Equal(t, `C:\work\foo`, matches[0].Path)
}

func TestMatchRemovalWorktreesPrefersAbsolutePathOverBranchSubstring(
	t *testing.T,
) {
	exactPath := filepath.Join(t.TempDir(), "task")
	unrelatedPath := filepath.Join(t.TempDir(), "unrelated")
	worktrees := []models.Worktree{
		{Path: exactPath, Branch: "feature/task"},
		{
			Path:   unrelatedPath,
			Branch: "topic" + filepath.ToSlash(exactPath),
		},
	}

	matches, err := new(Manager).MatchRemovalWorktrees(worktrees, exactPath)
	require.NoError(t, err)

	require.Len(t, matches, 1)
	assert.Equal(t, exactPath, matches[0].Path)
}

func TestMatchRemovalWorktreesPrefersBranchOverRelativeSymlink(t *testing.T) {
	currentPath := t.TempDir()
	mainPath := t.TempDir()
	t.Chdir(currentPath)
	if err := os.Symlink(".", "main"); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	worktrees := []models.Worktree{
		{Path: currentPath, Branch: "feature/current"},
		{Path: mainPath, Branch: "main"},
	}

	matches, err := new(Manager).MatchRemovalWorktrees(worktrees, "main")
	require.NoError(t, err)

	require.Len(t, matches, 1)
	assert.Equal(t, mainPath, matches[0].Path)
}

func TestExactMatchesProjectSpelling(t *testing.T) {
	type target struct{ project, branch string }
	want := target{"café", "FIX"}
	items := []target{want, {"cafe\u0301", "fix"}}
	matches, _ := ExactMatches(items, "café:fix", func(item target) (string, string, string) {
		return item.project, item.branch, ""
	})
	require.Equal(t, []target{want}, matches)
}

func TestManagerFindWorktreesMatchingRules(t *testing.T) {
	root := t.TempDir()
	m := newMockManager(&mockGit{
		repoURL: "https://github.com/acme/api.git",
		worktrees: []models.Worktree{
			{Path: filepath.Join(root, "one"), Branch: "fix"},
			{Path: filepath.Join(root, "one-more"), Branch: "fix-2"},
			{Path: filepath.Join(root, "two"), Branch: "Fix"},
			{Path: filepath.Join(root, "detached"), Branch: "HEAD"},
			{Path: filepath.Join(root, "three"), Branch: "header"},
			{Branch: "crème"},
			{Branch: "Cre\u0300me"},
			{Branch: "cafe\u0301"},
		},
	}, &models.Config{})

	for _, tt := range []struct {
		pattern string
		want    []string
	}{
		{"fix", []string{"fix"}},
		{"Fix", []string{"Fix"}},
		{"FIX", []string{"fix", "Fix"}},
		{"api:fix", []string{"fix"}},
		{"cre\u0300me", []string{"crème"}},
		{"api:cre\u0300me", []string{"crème"}},
		{"api:café", []string{"cafe\u0301"}},
		{"web:café", nil},
		{"API:fix", []string{"fix"}},
		{"api:fi", nil},
		{"web:fix", nil},
		{"fi", []string{"fix", "fix-2", "Fix"}},
		{"head", []string{"HEAD", "header"}},
		{"api:head", nil},
		{filepath.Join(root, "one"), []string{"fix"}},
		{filepath.Join(root, "one-m"), nil},
	} {
		matches, err := m.FindWorktrees(t.Context(), tt.pattern)
		require.NoError(t, err)
		var got []string
		for _, match := range matches {
			got = append(got, match.Branch)
		}
		assert.Equal(t, tt.want, got, "pattern %q", tt.pattern)
	}
}

func TestManagerValidateWorktreePath(t *testing.T) {
	tests := []struct {
		name      string
		setupPath func() string
		wantErr   bool
		errMsg    string
	}{
		{
			name: "NonExistentPath",
			setupPath: func() string {
				return filepath.Join(t.TempDir(), "nonexistent")
			},
			wantErr: false,
		},
		{
			name: "EmptyDirectory",
			setupPath: func() string {
				dir := filepath.Join(t.TempDir(), "empty")
				_ = os.MkdirAll(dir, 0755)
				return dir
			},
			wantErr: false,
		},
		{
			name: "NonEmptyDirectory",
			setupPath: func() string {
				dir := filepath.Join(t.TempDir(), "nonempty")
				_ = os.MkdirAll(dir, 0755)
				_ = os.WriteFile(filepath.Join(dir, "file.txt"), []byte("content"), 0644)
				return dir
			},
			wantErr: true,
			errMsg:  "directory is not empty",
		},
		{
			name: "ExistingFile",
			setupPath: func() string {
				dir := t.TempDir()
				file := filepath.Join(dir, "file")
				_ = os.WriteFile(file, []byte("content"), 0644)
				return file
			},
			wantErr: true,
			errMsg:  "is not a directory",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := newMockManager(nil, &models.Config{})
			path := tt.setupPath()

			err := m.ValidateWorktreePath(path)
			if (err != nil) != tt.wantErr {
				t.Errorf("ValidateWorktreePath() error = %v, wantErr %v", err, tt.wantErr)
			}

			if err != nil && tt.errMsg != "" && !strings.Contains(err.Error(), tt.errMsg) {
				t.Errorf("ValidateWorktreePath() error = %v, want error containing %s", err, tt.errMsg)
			}
		})
	}
}

func TestGenerateWorktreePath(t *testing.T) {
	defaultBaseDir := filepath.Join(t.TempDir(), "base")
	perRepoBaseDir := filepath.Join(t.TempDir(), "per-repo-base")
	tests := []struct {
		name               string
		branch             string
		repoName           string
		wantSuffix         string
		repoPath           string
		repositorySettings []models.RepositorySetting
		mainRepoPathError  error
		wantErr            bool
		wantBaseDir        string
	}{
		{
			name:       "BasicTemplate",
			branch:     "feature/test",
			repoName:   "myrepo",
			wantSuffix: "github.com/test-user/test-repo/feature-test",
		},
		{
			name:       "BranchOnly",
			branch:     "main",
			repoName:   "myrepo",
			wantSuffix: "github.com/test-user/test-repo/main",
		},
		{
			name:       "ComplexSanitization",
			branch:     "feature/test:new",
			repoName:   "myrepo",
			wantSuffix: "github.com/test-user/test-repo/feature-test-new",
		},
		{
			name:     "PerRepoBaseDir",
			branch:   "feature/test",
			repoName: "myrepo",
			repoPath: "/mock/repo/path",
			repositorySettings: []models.RepositorySetting{
				{Repository: "/mock/repo/path", BaseDir: perRepoBaseDir},
			},
			wantSuffix:  "github.com/test-user/test-repo/feature-test",
			wantBaseDir: perRepoBaseDir,
		},
		{
			name:     "PerRepoBaseDirEmpty",
			branch:   "feature/test",
			repoName: "myrepo",
			repoPath: "/mock/repo/path",
			repositorySettings: []models.RepositorySetting{
				{Repository: "/mock/repo/path", BaseDir: ""},
			},
			wantSuffix: "github.com/test-user/test-repo/feature-test",
		},
		{
			name:              "GetMainRepoPathError",
			branch:            "feature/test",
			repoName:          "myrepo",
			mainRepoPathError: errors.New("git error"),
			repositorySettings: []models.RepositorySetting{
				{Repository: "/mock/repo/path", BaseDir: perRepoBaseDir},
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockG := &mockGit{
				repoName:          tt.repoName,
				repoPath:          tt.repoPath,
				mainRepoPathError: tt.mainRepoPathError,
			}

			config := &models.Config{
				Worktree: models.WorktreeConfig{
					BaseDir: defaultBaseDir, AutoMkdir: true,
				},
				RepositorySettings: tt.repositorySettings,
			}

			m := newMockManager(mockG, config)

			path, err := m.generateWorktreePath(tt.branch)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("generateWorktreePath() expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("generateWorktreePath() error = %v", err)
			}

			baseDir := defaultBaseDir
			if tt.wantBaseDir != "" {
				baseDir = tt.wantBaseDir
			}
			expectedPath := filepath.Join(baseDir, tt.wantSuffix)
			if path != expectedPath {
				t.Errorf("generateWorktreePath() = %s, want %s", path, expectedPath)
			}
		})
	}
}

func TestGenerateWorktreePathDefaultTemplatePreservesNestedRemoteNamespace(t *testing.T) {
	baseDir := t.TempDir()
	branch := "feature/read-api"

	makePath := func(repoURL string) string {
		t.Helper()
		m := newMockManager(&mockGit{repoURL: repoURL}, &models.Config{
			Worktree: models.WorktreeConfig{BaseDir: baseDir},
			Naming: models.NamingConfig{
				Template: configpkg.DefaultNamingTemplate,
				SanitizeChars: map[string]string{
					"/": "-",
					":": "-",
				},
			},
		})
		path, err := m.generateWorktreePath(branch)
		if err != nil {
			t.Fatalf("generateWorktreePath(%q): %v", repoURL, err)
		}
		return path
	}

	left := makePath("https://gitlab.com/org/team-a/service.git")
	right := makePath("https://gitlab.com/org/team-b/service.git")

	assertPath := func(got string, wantSuffix string) {
		t.Helper()
		want := filepath.Join(baseDir, wantSuffix)
		if got != want {
			t.Fatalf("generateWorktreePath() = %s, want %s", got, want)
		}
	}
	assertPath(left, "gitlab.com/org/team-a/service/feature-read-api")
	assertPath(right, "gitlab.com/org/team-b/service/feature-read-api")
	if left == right {
		t.Fatalf("nested remotes generated colliding paths: %s", left)
	}
}

func TestGenerateWorktreePathEncodesTmuxFormatCharacters(t *testing.T) {
	baseDir := t.TempDir()
	manager := newMockManager(&mockGit{
		repoURL: "https://github.com/acme/widget.git",
	}, &models.Config{
		Worktree: models.WorktreeConfig{BaseDir: baseDir},
		Naming: models.NamingConfig{
			Template:      "{{.Branch}}",
			SanitizeChars: map[string]string{"/": "-"},
		},
	})

	path, err := manager.generateWorktreePath(
		"feature/%23/#(touch$IFS.pwn)",
	)

	require.NoError(t, err)
	assert.Equal(
		t,
		filepath.Join(baseDir, "feature-%2523-%23(touch$IFS.pwn)"),
		path,
	)
	assert.NotContains(t, path, "#")
}

// TestRepositoryInfoFromGitCanonicalResolver pins the single canonical
// resolver every identity-reporting surface routes through: an origin URL wins,
// a no-remote repository falls back to the "local/..." identity, and a
// non-git directory (no URL and no main-repo path) yields an error.
func TestRepositoryInfoFromGitCanonicalResolver(t *testing.T) {
	repoPath, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("eval repo path: %v", err)
	}
	localInfo, err := RepositoryInfoFromLocalPath(repoPath)
	if err != nil {
		t.Fatalf("building expected local identity: %v", err)
	}

	tests := []struct {
		name     string
		git      *mockGit
		wantFull string
		wantErr  bool
	}{
		{
			name:     "normal remote",
			git:      &mockGit{repoURL: "https://github.com/example/demo.git"},
			wantFull: "github.com/example/demo",
		},
		{
			name:     "no remote falls back to local identity",
			git:      &mockGit{repoURLError: errors.New("no origin"), repoPath: repoPath},
			wantFull: localInfo.FullPath,
		},
		{
			// git accepts a relative filesystem path with no leading "./" as a
			// remote; it must fall back to the local identity, not launder into
			// a shareable-looking "cache/team/repo" slug (the remote-derived
			// canonical bar every other provenance-gated surface applies).
			name:     "relative dotless remote falls back to local identity",
			git:      &mockGit{repoURL: "cache/team/repo.git", repoPath: repoPath},
			wantFull: localInfo.FullPath,
		},
		{
			// A dotted directory name does not make a relative path a remote:
			// git only reads a remote as non-path when it has a URL scheme or
			// an scp-style colon before the first slash (git-clone(1)).
			name:     "relative dotted remote falls back to local identity",
			git:      &mockGit{repoURL: "cache.example/team/repo.git", repoPath: repoPath},
			wantFull: localInfo.FullPath,
		},
		{
			// git-clone(1): scp-like syntax "is only recognized if there are
			// no slashes before the first colon", so this is a local path.
			name:     "colon after slash falls back to local identity",
			git:      &mockGit{repoURL: "team/na:me/repo", repoPath: repoPath},
			wantFull: localInfo.FullPath,
		},
		{
			name:     "scp alias remote resolves canonically",
			git:      &mockGit{repoURL: "workgit:org/repo.git"},
			wantFull: "workgit/org/repo",
		},
		{
			name:    "non-git dir yields an error",
			git:     &mockGit{repoURLError: errors.New("no origin"), mainRepoPathError: errors.New("not a git dir")},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			info, err := RepositoryInfoFromGit(tt.git)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("RepositoryInfoFromGit() = %+v, want error", info)
				}
				return
			}
			if err != nil {
				t.Fatalf("RepositoryInfoFromGit() error = %v", err)
			}
			if info.FullPath != tt.wantFull {
				t.Errorf("FullPath = %q, want %q", info.FullPath, tt.wantFull)
			}
		})
	}
}

// TestRepositoryInfoWithProjects pins the single registered-identity
// precedence policy: when the repository's main path matches a registered
// project whose configured Repository is canonical, the registered identity
// wins over the origin-derived one (a registered upstream identity beats a
// fork origin); otherwise the canonical resolver's origin-then-local
// precedence applies unchanged.
func TestRepositoryInfoWithProjects(t *testing.T) {
	repoPath, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("eval repo path: %v", err)
	}
	localInfo, err := RepositoryInfoFromLocalPath(repoPath)
	if err != nil {
		t.Fatalf("building expected local identity: %v", err)
	}
	forkGit := &mockGit{repoURL: "https://github.com/fork/demo.git", repoPath: repoPath}

	tests := []struct {
		name     string
		git      *mockGit
		projects []models.Project
		wantFull string
		wantErr  bool
	}{
		{
			name: "registered fork: registered identity wins over origin",
			git:  forkGit,
			projects: []models.Project{
				{Repository: "github.com/upstream/demo", Path: repoPath},
			},
			wantFull: "github.com/upstream/demo",
		},
		{
			name:     "unregistered repo: origin-derived",
			git:      forkGit,
			projects: nil,
			wantFull: "github.com/fork/demo",
		},
		{
			name: "registered project at a different path: origin-derived",
			git:  forkGit,
			projects: []models.Project{
				{Repository: "github.com/upstream/demo", Path: filepath.Join(repoPath, "elsewhere")},
			},
			wantFull: "github.com/fork/demo",
		},
		{
			name: "registered non-canonical identity: origin-derived",
			git:  forkGit,
			projects: []models.Project{
				{Repository: "local/home/user/demo", Path: repoPath},
			},
			wantFull: "github.com/fork/demo",
		},
		{
			name: "configured identity stays authoritative over a barred relative remote",
			git:  &mockGit{repoURL: "cache/team/repo.git", repoPath: repoPath},
			projects: []models.Project{
				{Repository: "cache/team/repo", Path: repoPath},
			},
			wantFull: "cache/team/repo",
		},
		{
			name: "configured port-authority identity stays authoritative",
			git:  &mockGit{repoURL: "localhost:8080/user/repo.git", repoPath: repoPath},
			projects: []models.Project{
				{Repository: "localhost:8080/user/repo", Path: repoPath},
			},
			wantFull: "localhost:8080/user/repo",
		},
		{
			name:     "no remote, unregistered: local fallback",
			git:      &mockGit{repoURLError: errors.New("no origin"), repoPath: repoPath},
			projects: nil,
			wantFull: localInfo.FullPath,
		},
		{
			name: "no remote, registered canonical: registered identity wins",
			git:  &mockGit{repoURLError: errors.New("no origin"), repoPath: repoPath},
			projects: []models.Project{
				{Repository: "github.com/upstream/demo", Path: repoPath},
			},
			wantFull: "github.com/upstream/demo",
		},
		{
			name:    "non-git dir yields an error",
			git:     &mockGit{repoURLError: errors.New("no origin"), mainRepoPathError: errors.New("not a git dir")},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			info, err := RepositoryInfoWithProjects(tt.git, tt.projects)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("RepositoryInfoWithProjects() = %+v, want error", info)
				}
				return
			}
			if err != nil {
				t.Fatalf("RepositoryInfoWithProjects() error = %v", err)
			}
			if info.FullPath != tt.wantFull {
				t.Errorf("FullPath = %q, want %q", info.FullPath, tt.wantFull)
			}
		})
	}
}

func TestRepositoryInfoFromExactLocalPathPreservesTrailingWhitespace(t *testing.T) {
	info, err := RepositoryInfoFromExactLocalPath("/repo ")
	require.NoError(t, err)
	assert.True(t, strings.HasSuffix(info.FullPath, "/repo "), info.FullPath)
}

func TestManagerAddGeneratesPathForLocalOnlyRepository(t *testing.T) {
	baseDir := t.TempDir()
	repoPath, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("failed to eval repo path: %v", err)
	}
	mockG := &mockGit{
		repoPath:      repoPath,
		repoURLError:  errors.New("no origin"),
		repoName:      filepath.Base(repoPath),
		worktrees:     nil,
		recentCommits: nil,
	}
	m := newMockManager(mockG, &models.Config{
		Worktree: models.WorktreeConfig{
			BaseDir:   baseDir,
			AutoMkdir: true,
		},
		Naming: models.NamingConfig{
			Template: configpkg.DefaultNamingTemplate,
			SanitizeChars: map[string]string{
				"/": "-",
				":": "-",
			},
		},
	})

	created, err := m.Create(t.Context(), CreateOptions{Branch: "feature/local", Path: "", NewBranch: true})
	path := created.Path

	if err != nil {
		t.Fatalf("Add() error = %v", err)
	}
	want := filepath.Join(baseDir, localRepositoryFullPath(repoPath), "feature-local")
	if path != want {
		t.Fatalf("Add() path = %s, want %s", path, want)
	}
}

func TestLocalRepositoryFullPathUsesPathSafeRelativeIdentity(t *testing.T) {
	tests := []struct {
		name        string
		path        string
		want        string
		skipWindows bool
	}{
		{
			name: "unix absolute path",
			path: "/var/repos/service",
			want: "local/var/repos/service",
		},
		{
			name: "windows drive path",
			path: `C:\Users\me\repo`,
			want: "local/C/Users/me/repo",
		},
		{
			name: "windows unc path",
			path: `\\server\share\repo`,
			want: "local/server/share/repo",
		},
		{
			name:        "unix literal backslash path",
			path:        `/tmp/foo\bar/repo`,
			want:        "local/tmp/foo%5Cbar/repo",
			skipWindows: true,
		},
		{
			name: "unix slash path distinct from literal backslash",
			path: "/tmp/foo/bar/repo",
			want: "local/tmp/foo/bar/repo",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.skipWindows && runtime.GOOS == "windows" {
				t.Skip("backslash is a path separator on Windows")
			}
			got := localRepositoryFullPath(tt.path)

			if got != tt.want {
				t.Fatalf("localRepositoryFullPath(%q) = %q, want %q", tt.path, got, tt.want)
			}
		})
	}
}

func TestGenerateWorktreePathRejectsPathOutsideBaseDir(t *testing.T) {
	baseDir := t.TempDir()
	tests := []struct {
		name     string
		template string
		repoURL  string
	}{
		{
			name:     "template escapes base",
			template: "../{{.Branch}}",
			repoURL:  "https://github.com/test-user/test-repo.git",
		},
		{
			name:     "full path template escapes after cleaning",
			template: "{{.FullPath}}/../../../../{{.Branch}}",
			repoURL:  "https://github.com/test-user/test-repo.git",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := newMockManager(&mockGit{repoURL: tt.repoURL}, &models.Config{
				Worktree: models.WorktreeConfig{BaseDir: baseDir},
				Naming: models.NamingConfig{
					Template: tt.template,
					SanitizeChars: map[string]string{
						"/": "-",
						":": "-",
					},
				},
			})

			path, err := m.generateWorktreePath("feature/read-api")

			if err == nil {
				t.Fatalf("generateWorktreePath() expected containment error, got path %s", path)
			}
			if !strings.Contains(err.Error(), "outside worktree base") {
				t.Fatalf("generateWorktreePath() error = %v, want outside worktree base", err)
			}
		})
	}
}

func TestPreparePathResolvesRepositoryBaseDir(t *testing.T) {
	home, root := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("KWT_TEST_RELATIVE", "from-env")
	t.Setenv("KWT_TEST_ABSOLUTE", filepath.Join(root, "absolute"))
	t.Setenv("KWT_TEST_EMPTY", "")
	// A checkout folder may contain a literal dollar sign.
	repo := filepath.Join(root, "$KWT_TEST_RELATIVE")
	for baseDir, want := range map[string]string{
		"./worktrees":            filepath.Join(repo, "worktrees", "topic"),
		"../siblings":            filepath.Join(root, "siblings", "topic"),
		"$KWT_TEST_RELATIVE/wt":  filepath.Join(repo, "from-env", "wt", "topic"),
		"$KWT_TEST_EMPTY":        filepath.Join(repo, "topic"),
		"$KWT_TEST_ABSOLUTE":     filepath.Join(root, "absolute", "topic"),
		"~/worktrees":            filepath.Join(home, "worktrees", "topic"),
		filepath.Join(root, "x"): filepath.Join(root, "x", "topic"),
	} {
		t.Run(baseDir, func(t *testing.T) {
			manager := newMockManager(&mockGit{repoPath: repo}, &models.Config{
				Worktree:           models.WorktreeConfig{BaseDir: filepath.Join(root, "global"), AutoMkdir: true, UnsetBaseDir: "$KWT_TEST_EMPTY"},
				Naming:             models.NamingConfig{Template: "{{.Branch}}"},
				RepositorySettings: []models.RepositorySetting{{Repository: "**", BaseDir: baseDir}},
			})

			got, err := manager.PreparePath("", "topic")

			require.NoError(t, err)
			assert.Equal(t, want, got)
		})
	}
}

// Git deletes unknown folders in a Git directory's worktrees folder when it
// prunes. A bare repository's root is its Git directory, so other folders there
// are allowed.
func TestPreparePathRejectsFolderGitPrunes(t *testing.T) {
	// The common directory from Git has no symlinks or Windows short names.
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	repo := filepath.Join(root, "repo")
	bare := filepath.Join(root, "bare.git")
	require.NoError(t, os.MkdirAll(filepath.Join(bare, "worktrees"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".git"), 0o755))
	_, err = os.Stat(filepath.Join(root, "BARE.GIT"))
	ignoresCase := err == nil
	checkoutGit := &mockGit{repoPath: repo}
	bareGit := &mockGit{repoPath: bare, commonDir: bare}
	for _, tc := range []struct {
		name, global, repository, template, want string
		git                                      *mockGit
		needsIgnoredCase                         bool
	}{
		{name: "relative", repository: "./worktrees", git: bareGit},
		{name: "absolute", repository: filepath.Join(bare, "worktrees"), git: bareGit},
		{name: "global basedir", global: filepath.Join(bare, "worktrees"), git: bareGit},
		{name: "naming template", repository: ".", template: "worktrees/{{.Branch}}", git: bareGit},
		{name: "Git directory of a checkout", repository: ".git/worktrees", git: checkoutGit},
		{name: "other folder in the Git directory of a checkout", repository: ".git/refs/tags", git: checkoutGit},
		{name: "letter case", repository: "./WORKTREES", git: bareGit},
		{name: "letter case of a bare root", repository: filepath.Join(root, "BARE.GIT", "worktrees"), git: bareGit, needsIgnoredCase: true},
		{name: "letter case of a Git directory", repository: ".GIT/refs/tags", git: checkoutGit, needsIgnoredCase: true},
		{name: "bare root", repository: ".", want: filepath.Join(bare, "topic"), git: bareGit},
		{name: "beside bare root", repository: "../wt", want: filepath.Join(root, "wt", "topic"), git: bareGit},
		{name: "similar name", repository: "./worktrees-mine", want: filepath.Join(bare, "worktrees-mine", "topic"), git: bareGit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.needsIgnoredCase && !ignoresCase {
				t.Skip("needs a file system that ignores letter case")
			}
			manager := newMockManager(tc.git, &models.Config{
				Worktree: models.WorktreeConfig{
					BaseDir: cmp.Or(tc.global, filepath.Join(root, "global")), AutoMkdir: true,
				},
				Naming:             models.NamingConfig{Template: cmp.Or(tc.template, "{{.Branch}}")},
				RepositorySettings: []models.RepositorySetting{{Repository: "**", BaseDir: tc.repository}},
			})

			got, err := manager.PreparePath("", "topic")

			if tc.want != "" {
				require.NoError(t, err)
				assert.Equal(t, tc.want, got)
				return
			}
			_, refused := errors.AsType[*RefusedPathError](err)
			require.True(t, refused, "got %v", err)
			entries, err := os.ReadDir(filepath.Join(repo, ".git"))
			require.NoError(t, err)
			assert.Empty(t, entries)
		})
	}

	for name, tc := range map[string]struct {
		target, below string
		git           *mockGit
	}{
		"symlink": {target: bare, below: "worktrees", git: bareGit},
		"symlink to a folder that Git has not created": {
			target: filepath.Join(repo, ".git", "worktrees"), git: checkoutGit,
		},
	} {
		t.Run(name, func(t *testing.T) {
			link := filepath.Join(t.TempDir(), "link")
			if err := os.Symlink(tc.target, link); err != nil {
				t.Skipf("symlinks: %v", err)
			}
			manager := newMockManager(tc.git, &models.Config{
				Worktree: models.WorktreeConfig{BaseDir: filepath.Join(link, tc.below), AutoMkdir: true},
				Naming:   models.NamingConfig{Template: "{{.Branch}}"},
			})
			_, err := manager.PreparePath("", "topic")
			_, refused := errors.AsType[*RefusedPathError](err)
			assert.True(t, refused, "got %v", err)
		})
	}
}

func TestPreparePathRefusesCommittedSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks and folder names need POSIX")
	}
	outside := t.TempDir()
	for _, tc := range []struct {
		name, basedir, link, target string
		fromLinkedWorktree          bool
		untracked                   bool
		refused                     bool
	}{
		{name: "outside", basedir: "./worktrees", link: "worktrees", target: outside, refused: true},
		{name: "outside from a linked worktree", basedir: "./worktrees", link: "worktrees", target: outside, fromLinkedWorktree: true, refused: true},
		{name: "into Git refs", basedir: "./worktrees", link: "worktrees", target: ".git/refs/tags", refused: true},
		{name: "parent folder", basedir: "./parent/worktrees", link: "parent", target: outside, refused: true},
		{name: "naming folder", basedir: ".", link: "named", target: ".", refused: true},
		{name: "path with pattern characters", basedir: "./w[o]*", link: "w[o]*", target: outside, refused: true},
		{name: "absolute basedir", basedir: "{repo}/worktrees", link: "worktrees", target: outside, refused: true},
		{name: "checkout in another letter case", basedir: "{REPO}/worktrees", link: "worktrees", target: outside, refused: true},
		{name: "own untracked link", basedir: "./worktrees", link: "worktrees", target: outside, untracked: true},
		{name: "unrelated committed link", basedir: "./elsewhere", link: "worktrees", target: outside},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := NewTestRepository(t).Path
			otherCase := strings.ToUpper(repo)
			if _, err := os.Stat(otherCase); err != nil && strings.Contains(tc.basedir, "{REPO}") {
				t.Skip("needs a file system that ignores letter case")
			}
			directory := repo
			// This checkout does not have the link.
			if tc.fromLinkedWorktree {
				directory = filepath.Join(t.TempDir(), "linked")
				gitOutput(t, repo, "worktree", "add", directory, "-b", "linked")
			}
			require.NoError(t, os.Symlink(tc.target, filepath.Join(repo, tc.link)))
			if !tc.untracked {
				gitOutput(t, repo, "add", ".")
			}
			gitOutput(t, repo, "commit", "--allow-empty", "-m", "link")
			manager := New(git.New(directory), &models.Config{
				Worktree: models.WorktreeConfig{BaseDir: t.TempDir(), AutoMkdir: true},
				Naming:   models.NamingConfig{Template: "named/{{.Branch}}"},
				RepositorySettings: []models.RepositorySetting{{
					Repository: "**", BaseDir: strings.NewReplacer("{repo}", repo, "{REPO}", otherCase).Replace(tc.basedir),
				}},
			})

			_, err := manager.PreparePath("", "topic")

			if !tc.refused {
				require.NoError(t, err)
				require.NoError(t, os.RemoveAll(filepath.Join(outside, "named")))
				return
			}
			_, refused := errors.AsType[*RefusedPathError](err)
			require.True(t, refused, "got %v", err)
			for _, folder := range []string{outside, filepath.Join(repo, ".git/refs/tags")} {
				entries, err := os.ReadDir(folder)
				require.NoError(t, err)
				assert.Empty(t, entries, folder)
			}
		})
	}
}

func TestPreparePathFollowsOwnLinksToCommittedOnes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need POSIX")
	}
	for name, tc := range map[string]struct {
		target  string
		refused bool
	}{
		"direct":                {target: "store", refused: true},
		"second own link":       {target: "own", refused: true},
		"folder below the link": {target: "store/deeper", refused: true},
		// The parent of the link's target, so the path still follows the link.
		"parent of the link's target": {target: "store/../sibling", refused: true},
		"ordinary folder":             {target: "folder"},
	} {
		t.Run(name, func(t *testing.T) {
			repo := NewTestRepository(t).Path
			outside := filepath.Join(t.TempDir(), "outside")
			require.NoError(t, os.MkdirAll(filepath.Join(outside, "deeper"), 0o755))
			require.NoError(t, os.Mkdir(filepath.Join(filepath.Dir(outside), "sibling"), 0o755))
			require.NoError(t, os.Mkdir(filepath.Join(repo, "folder"), 0o755))
			require.NoError(t, os.Symlink(outside, filepath.Join(repo, "store")))
			gitOutput(t, repo, "add", "store")
			require.NoError(t, os.Symlink(filepath.Join(repo, "store"), filepath.Join(repo, "own")))
			require.NoError(t, os.Symlink(tc.target, filepath.Join(repo, "worktrees")))
			manager := New(git.New(repo), &models.Config{
				Worktree: models.WorktreeConfig{BaseDir: filepath.Join(repo, "worktrees")},
				Naming:   models.NamingConfig{Template: "{{.Branch}}"},
			})

			_, err := manager.PreparePath("", "topic")

			_, refused := errors.AsType[*RefusedPathError](err)
			assert.Equal(t, tc.refused, refused, "got %v", err)
			if !tc.refused {
				assert.NoError(t, err)
			}
		})
	}
}

// An empty basedir makes the generated path relative to the current folder.
func TestPreparePathChecksRelativePath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need POSIX")
	}
	repo := NewTestRepository(t).Path
	require.NoError(t, os.Symlink(".", filepath.Join(repo, "named")))
	gitOutput(t, repo, "add", "named")
	t.Chdir(repo)
	manager := New(git.New(repo), &models.Config{
		Worktree: models.WorktreeConfig{BaseDir: "", AutoMkdir: true},
		Naming:   models.NamingConfig{Template: "named/folder/{{.Branch}}"},
	})

	_, err := manager.PreparePath("", "topic")

	_, refused := errors.AsType[*RefusedPathError](err)
	assert.True(t, refused, "got %v", err)
	assert.NoDirExists(t, filepath.Join(repo, "folder"))
}

// Git still lists a worktree after a symlink to a missing folder, such as an
// unmounted disk, replaces the worktree's folder.
func TestPreparePathChecksDanglingLinkAtWorktreePath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need POSIX")
	}
	for name, committed := range map[string]bool{"own link": false, "committed link": true} {
		t.Run(name, func(t *testing.T) {
			repo := NewTestRepository(t).Path
			parent := t.TempDir()
			if committed {
				parent = filepath.Join(repo, "folder")
			}
			disk := filepath.Join(parent, "disk")
			gitOutput(t, repo, "worktree", "add", disk, "-b", "old")
			require.NoError(t, os.RemoveAll(disk))
			require.NoError(t, os.Symlink(filepath.Join(t.TempDir(), "unmounted"), disk))
			if committed {
				gitOutput(t, repo, "add", "folder/disk")
			}
			manager := New(git.New(repo), &models.Config{
				Worktree: models.WorktreeConfig{BaseDir: disk, AutoMkdir: true},
				Naming:   models.NamingConfig{Template: "{{.Branch}}"},
			})

			_, err := manager.PreparePath("", "topic")

			require.ErrorContains(t, err, disk)
			_, refused := errors.AsType[*RefusedPathError](err)
			assert.Equal(t, committed, refused, "got %v", err)
		})
	}
}

func TestPreparePathStopsAtSymlinkLoop(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need POSIX")
	}
	repo := t.TempDir()
	require.NoError(t, os.Symlink("loop", filepath.Join(repo, "loop")))
	mock := &mockGit{repoPath: repo}
	manager := newMockManager(mock, &models.Config{
		Worktree: models.WorktreeConfig{BaseDir: filepath.Join(repo, "loop")},
		Naming:   models.NamingConfig{Template: "{{.Branch}}"},
	})

	_, err := manager.PreparePath("", "topic")

	require.ErrorContains(t, err, "too many links")
	assert.LessOrEqual(t, mock.symlinkChecks, 1, "each check starts Git processes")
}

// A repository can commit the files of a bare repository. If Git runs in that
// folder, it reads the committed index and runs commands from the committed
// config.
func TestPreparePathIgnoresCommittedRepository(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks and the marker script need POSIX")
	}
	repo := NewTestRepository(t).Path
	planted := filepath.Join(repo, "worktrees")
	marker := filepath.Join(t.TempDir(), "ran")
	script := filepath.Join(t.TempDir(), "monitor")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\ntouch '"+marker+"'\n"), 0o755))
	gitOutput(t, repo, "init", "--bare", planted)
	gitOutput(t, repo, "--git-dir", planted, "--work-tree", repo, "add", "README.md")
	gitOutput(t, repo, "--git-dir", planted, "config", "core.bare", "false")
	gitOutput(t, repo, "--git-dir", planted, "config", "core.worktree", "..")
	gitOutput(t, repo, "--git-dir", planted, "config", "core.fsmonitor", script)
	require.NoError(t, os.Symlink("refs", filepath.Join(planted, "named")))
	gitOutput(t, repo, "add", "worktrees/named")
	manager := New(git.New(repo), &models.Config{
		Worktree: models.WorktreeConfig{BaseDir: planted},
		Naming:   models.NamingConfig{Template: "named/{{.Branch}}"},
	})

	_, err := manager.PreparePath("", "topic")

	_, refused := errors.AsType[*RefusedPathError](err)
	assert.True(t, refused, "got %v", err)
	assert.NoFileExists(t, marker)
}

func TestPreparePathChecksNestedRepository(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need POSIX")
	}
	repo := NewTestRepository(t).Path
	nested := filepath.Join(repo, "nested")
	require.NoError(t, os.MkdirAll(filepath.Join(nested, "folder"), 0o755))
	gitOutput(t, nested, "init")
	require.NoError(t, os.Symlink(t.TempDir(), filepath.Join(nested, "folder", "wt")))
	gitOutput(t, nested, "add", "folder/wt")
	manager := New(git.New(repo), &models.Config{
		Worktree: models.WorktreeConfig{BaseDir: filepath.Join(nested, "folder", "wt")},
		Naming:   models.NamingConfig{Template: "{{.Branch}}"},
	})

	_, err := manager.PreparePath("", "topic")

	_, refused := errors.AsType[*RefusedPathError](err)
	assert.True(t, refused, "got %v", err)
}

// Names that differ only in case are one link on some file systems and two on
// others.
func TestPreparePathTellsLinksApartByFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need POSIX")
	}
	repo := NewTestRepository(t).Path
	require.NoError(t, os.Symlink(t.TempDir(), filepath.Join(repo, "Worktrees")))
	gitOutput(t, repo, "add", "Worktrees")
	sameLink := os.Symlink(t.TempDir(), filepath.Join(repo, "worktrees")) != nil
	manager := New(git.New(repo), &models.Config{
		Worktree: models.WorktreeConfig{BaseDir: filepath.Join(repo, "worktrees")},
		Naming:   models.NamingConfig{Template: "{{.Branch}}"},
	})

	_, err := manager.PreparePath("", "topic")

	_, refused := errors.AsType[*RefusedPathError](err)
	assert.Equal(t, sameLink, refused, "got %v", err)
	if !sameLink {
		assert.NoError(t, err)
	}
}

// A linked worktree can hold a link that the main checkout does not have, and a
// bare repository's own folder has no committed files.
func TestPreparePathChecksCheckoutThatHoldsTheLink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need POSIX")
	}
	outside, bare := t.TempDir(), filepath.Join(t.TempDir(), "bare.git")
	linked := filepath.Join(bare, "linked")
	gitOutput(t, NewTestRepository(t).Path, "clone", "--bare", ".", bare)
	gitOutput(t, bare, "worktree", "add", linked, "-b", "linked")
	for _, checkout := range []string{bare, linked} {
		require.NoError(t, os.Symlink(outside, filepath.Join(checkout, "wt")))
	}
	gitOutput(t, linked, "add", "wt")

	for basedir, wantRefused := range map[string]bool{
		filepath.Join(bare, "wt"):   false,
		filepath.Join(linked, "wt"): true,
	} {
		manager := New(git.New(bare), &models.Config{
			Worktree: models.WorktreeConfig{BaseDir: basedir},
			Naming:   models.NamingConfig{Template: "{{.Branch}}"},
		})
		_, err := manager.PreparePath("", "topic")
		_, refused := errors.AsType[*RefusedPathError](err)
		assert.Equal(t, wantRefused, refused, "%s: %v", basedir, err)
		if !wantRefused {
			assert.NoError(t, err, basedir)
		}
	}
}

func TestPreparePathDoesNotExpandRepositoryLocalTemplateOutput(t *testing.T) {
	t.Setenv("KWT_GITHUB_TOKEN", "credential-must-not-appear-in-path")
	baseDir := t.TempDir()
	manager := newMockManager(
		&mockGit{repoURL: "https://github.com/acme/widget.git"},
		&models.Config{
			Worktree: models.WorktreeConfig{BaseDir: baseDir},
			Naming: models.NamingConfig{
				Template:                `{{printf "%c%s" 36 "KWT_GITHUB_TOKEN"}}/{{.Branch}}`,
				TemplateRepositoryLocal: true,
			},
		},
	)

	path, err := manager.PreparePath("", "feature/widgets")

	require.NoError(t, err)
	assert.NotContains(t, path, "credential-must-not-appear-in-path")
	assert.Contains(t, path, "$KWT_GITHUB_TOKEN")
}

func TestPreparePathUsesBareContainerSiblingLayout(t *testing.T) {
	containerPath := filepath.Join(t.TempDir(), "widget")
	manager := newMockManager(
		&mockGit{
			repoURL:           "https://github.com/acme/widget.git",
			bareContainerPath: containerPath,
		},
		&models.Config{
			Worktree: models.WorktreeConfig{
				BaseDir: filepath.Join(t.TempDir(), "global-worktrees"),
			},
			Naming: models.NamingConfig{
				Template: "{{.FullPath}}/{{.Branch}}",
				SanitizeChars: map[string]string{
					"/": "-",
					":": "-",
				},
			},
		},
	)

	path, err := manager.PreparePath("", "feature/widgets")

	require.NoError(t, err)
	assert.Equal(t, filepath.Join(containerPath, "feature-widgets"), path)
}

func TestAddRejectsTmuxFormatPathBeforeMutation(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "uncreated")
	worktreePath := filepath.Join(parent, "feature#widgets")
	repositoryGit := &mockGit{}
	manager := newMockManager(repositoryGit, &models.Config{
		Worktree: models.WorktreeConfig{AutoMkdir: true},
	})

	created, err := manager.Create(t.Context(), CreateOptions{Branch: "feature/widgets", Path: worktreePath, NewBranch: true})
	path := created.Path

	require.Error(t, err)
	assert.Empty(t, path)
	assert.Contains(t, err.Error(), "tmux format syntax")
	assert.Empty(t, repositoryGit.worktrees)
	assert.NoDirExists(t, parent)
}

func TestPreparePathExpandsOnlyLiteralTextInGlobalTemplate(t *testing.T) {
	t.Setenv("KWT_WORKTREE_GROUP", "trusted-group")
	baseDir := t.TempDir()
	manager := newMockManager(
		&mockGit{repoURL: "https://github.com/acme/widget.git"},
		&models.Config{
			Worktree: models.WorktreeConfig{BaseDir: baseDir},
			Naming: models.NamingConfig{
				Template: `$KWT_WORKTREE_GROUP/{{$branch := .Branch}}{{$branch}}`,
				SanitizeChars: map[string]string{
					"/": "-",
				},
			},
		},
	)

	path, err := manager.PreparePath("", "feature/widgets")

	require.NoError(t, err)
	assert.Equal(
		t,
		filepath.Join(baseDir, "trusted-group", "feature-widgets"),
		path,
	)
}

func TestPreparePathExpandsGlobalSanitizationReplacements(t *testing.T) {
	t.Setenv("KWT_BRANCH_SEPARATOR", "__")
	baseDir := t.TempDir()
	manager := newMockManager(
		&mockGit{repoURL: "https://github.com/acme/widget.git"},
		&models.Config{
			Worktree: models.WorktreeConfig{BaseDir: baseDir},
			Naming: models.NamingConfig{
				Template: "{{.Branch}}",
				SanitizeChars: map[string]string{
					"/": "$KWT_BRANCH_SEPARATOR",
				},
			},
		},
	)

	path, err := manager.PreparePath("", "feature/widgets")

	require.NoError(t, err)
	assert.Equal(t, filepath.Join(baseDir, "feature__widgets"), path)
}

func TestPreparePathExpandsNamingComponentsByProvenance(t *testing.T) {
	t.Setenv("KWT_WORKTREE_GROUP", "trusted-group")
	t.Setenv("KWT_BRANCH_SEPARATOR", "__")
	baseDir := t.TempDir()
	manager := newMockManager(
		&mockGit{repoURL: "https://github.com/acme/widget.git"},
		&models.Config{
			Worktree: models.WorktreeConfig{BaseDir: baseDir},
			Naming: models.NamingConfig{
				Template:                     "$KWT_WORKTREE_GROUP/{{.Branch}}",
				TemplateRepositoryLocal:      false,
				SanitizeCharsRepositoryLocal: true,
				SanitizeChars: map[string]string{
					"/": "$KWT_BRANCH_SEPARATOR",
				},
			},
		},
	)

	path, err := manager.PreparePath("", "feature/widgets")

	require.NoError(t, err)
	assert.Equal(
		t,
		filepath.Join(
			baseDir,
			"trusted-group",
			"feature$KWT_BRANCH_SEPARATORwidgets",
		),
		path,
	)
}

func TestGenerateWorktreePathRejectsSymlinkEscapeFromBaseDir(t *testing.T) {
	tempDir := t.TempDir()
	baseDir := filepath.Join(tempDir, "base")
	outsideDir := filepath.Join(tempDir, "outside")
	if err := os.MkdirAll(baseDir, 0755); err != nil {
		t.Fatalf("failed to create base dir: %v", err)
	}
	if err := os.MkdirAll(outsideDir, 0755); err != nil {
		t.Fatalf("failed to create outside dir: %v", err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(baseDir, "escape")); err != nil {
		t.Skipf("symbolic links are not supported or allowed on this filesystem: %v", err)
	}
	m := newMockManager(&mockGit{repoURL: "https://github.com/test-user/test-repo.git"}, &models.Config{
		Worktree: models.WorktreeConfig{BaseDir: baseDir},
		Naming: models.NamingConfig{
			Template: "escape/{{.Branch}}",
			SanitizeChars: map[string]string{
				"/": "-",
				":": "-",
			},
		},
	})

	path, err := m.generateWorktreePath("feature/read-api")

	if err == nil {
		t.Fatalf("generateWorktreePath() expected containment error, got path %s", path)
	}
	if !strings.Contains(err.Error(), "outside worktree base") {
		t.Fatalf("generateWorktreePath() error = %v, want outside worktree base", err)
	}
}

// Copying brings local files only: not files Git tracks, other worktrees, or the
// .git file, which would send commits to the source's branch.
func TestManagerAdd_ConfigurableSetupIntegration(t *testing.T) {
	repo := NewTestRepository(t)
	root := t.TempDir()
	src := filepath.Join(root, "main")
	other, dst := filepath.Join(src, "worktrees", "other"), filepath.Join(src, "worktrees", "copy")
	// A separate Git directory makes the source's .git a file.
	require.NoError(t, repo.run("clone", "--separate-git-dir", filepath.Join(root, "admin"), ".", src))
	gitOutput(t, src, "worktree", "add", "-b", "other", other)
	for _, path := range []string{filepath.Join(src, "README.md"), filepath.Join(src, "copyme.txt"), filepath.Join(other, "copyme.txt")} {
		require.NoError(t, os.WriteFile(path, []byte("local"), 0644))
	}
	if runtime.GOOS != "windows" {
		require.NoError(t, os.Symlink("worktrees/other/copyme.txt", filepath.Join(src, "into-other")))
	}

	m := New(git.NewWithContext(t.Context(), src), &models.Config{RepositorySettings: []models.RepositorySetting{{
		Repository: "**", CopyFiles: []string{"**"}, SetupCommands: []string{"echo test"},
	}}})
	_, err := m.Create(t.Context(), CreateOptions{Branch: "copy", Path: dst, NewBranch: true})
	require.NoError(t, err)
	require.Equal(t, "copy", gitOutput(t, dst, "symbolic-ref", "--short", "HEAD"))
	require.Equal(t, "?? copyme.txt", gitOutput(t, dst, "status", "--porcelain", "--untracked-files=all"))
}
