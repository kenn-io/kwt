package pullrequest

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/internal/worktree"
	"go.kenn.io/kwt/pkg/models"
)

type linkBackend struct {
	*fakeWorkspaceBackend
	verifyErr    error
	beforeVerify func()
}

func (b *linkBackend) WithLinkWorkspace(_ context.Context, path string, _ PullRequest, fn func(Workspace, []Workspace) error) error {
	if b.beforeVerify != nil {
		b.beforeVerify()
	}
	if b.verifyErr != nil {
		return b.verifyErr
	}
	for _, ws := range b.workspaces {
		if ws.Path == path {
			return fn(ws, b.workspaces)
		}
	}
	return errors.New("not a live worktree")
}

func TestLinkPreservesOrdinaryWorkspaceAndImportReusesIt(t *testing.T) {
	pr := testPR(42, false)
	ws := Workspace{
		ID: "existing", Repository: testProject().Identity, Path: "/worktrees/feature",
		Branch: "feature", Generation: "generation-one", SessionName: "ordinary-session",
		State: "ready", TmuxAttachMode: models.TmuxAttachNone,
	}
	backend := &linkBackend{fakeWorkspaceBackend: newFakeBackend()}
	backend.workspaces = []Workspace{ws}
	imports, links := newMemoryStore(), newMemoryStore()
	backend.beforeVerify = func() {
		require.True(t, imports.mu.TryLock(), "waiting for the repository must not block other projects")
		imports.mu.Unlock()
	}
	svc := newTestService(&fakeProvider{prs: []PullRequest{pr}}, backend, imports).WithLinkStore(links)
	result, err := svc.Link(t.Context(), testProject(), "42", ws.Path)
	require.NoError(t, err)
	assert.Equal(t, LinkCreated, result.Status)
	assert.Equal(t, ws, result.Workspace)
	assert.True(t, result.PullRequest.Linked)
	assert.False(t, result.PullRequest.Imported)
	assert.Empty(t, imports.records, "ordinary links must not enter protected provenance")
	assert.Equal(t, ws.Generation, links.records[pr.ID].Workspace.Generation)
	result, err = svc.Link(t.Context(), testProject(), "42", ws.Path)
	require.NoError(t, err, "linking the same workspace is idempotent")
	assert.Equal(t, ImportLinked, result.Status)
	prs, err := svc.List(t.Context(), testProject(), "open")
	require.NoError(t, err)
	require.Len(t, prs, 1)
	require.NotNil(t, prs[0].Workspace)
	assert.Equal(t, ws, *prs[0].Workspace)
	assert.True(t, prs[0].Linked)
	assert.False(t, prs[0].Imported)
	result, err = svc.Import(t.Context(), testProject(), "42")
	require.NoError(t, err)
	assert.Equal(t, ImportLinked, result.Status)
	assert.Equal(t, ws, result.Workspace)
	assert.Zero(t, backend.createCalls)
}

func TestImportPrefersProtectedWorkspaceWhenLinkedBranchReturns(t *testing.T) {
	pr := testPR(42, false)
	ws := Workspace{Path: "/worktrees/feature", Branch: "feature", Generation: "one"}
	backend := &linkBackend{fakeWorkspaceBackend: newFakeBackend()}
	backend.workspaces = []Workspace{ws}
	svc := newTestService(&fakeProvider{prs: []PullRequest{pr}}, backend, newMemoryStore()).WithLinkStore(newMemoryStore())
	_, err := svc.Link(t.Context(), testProject(), "42", ws.Path)
	require.NoError(t, err)

	backend.workspaces[0].Branch = "unrelated"
	created, err := svc.Import(t.Context(), testProject(), "42")
	require.NoError(t, err)
	require.Equal(t, ImportCreated, created.Status)

	backend.workspaces[0].Branch = ws.Branch
	prs, err := svc.List(t.Context(), testProject(), "open")
	require.NoError(t, err)
	require.Len(t, prs, 1)
	require.True(t, prs[0].Imported)
	result, err := svc.Import(t.Context(), testProject(), "42")
	require.NoError(t, err)
	require.Equal(t, ImportExisting, result.Status)
	assert.Equal(t, created.Workspace.Path, result.Workspace.Path)
}

func TestImportPrefersLegacyProtectedWorkspaceOverLink(t *testing.T) {
	pr := testPR(42, false)
	linked := Workspace{Path: "/worktrees/feature", Branch: "feature", Generation: "one"}
	legacy := Workspace{Path: "/worktrees/review", Branch: "review"}
	backend := &linkBackend{fakeWorkspaceBackend: newFakeBackend()}
	backend.workspaces = []Workspace{linked, legacy}
	imports, links := newMemoryStore(), newMemoryStore()
	svc := newTestService(&fakeProvider{prs: []PullRequest{pr}}, backend, imports).WithLinkStore(links)
	links.records[pr.ID] = svc.newProvenance(pr, testProject(), linked)
	imports.records[pr.ID] = svc.newProvenance(pr, testProject(), legacy)

	result, err := svc.Import(t.Context(), testProject(), "42")
	require.NoError(t, err)
	assert.Equal(t, ImportExisting, result.Status)
	assert.Equal(t, legacy.Path, result.Workspace.Path)
}

func TestLinkRejectsConflictsAndVerificationFailure(t *testing.T) {
	for _, scenario := range []string{"verification", "other worktree", "other PR", "protected import", "import in another clone", "missing generation", "save failure"} {
		t.Run(scenario, func(t *testing.T) {
			pr := testPR(42, false)
			ws := Workspace{Repository: testProject().Identity, Path: "/worktrees/feature", Branch: "feature", Generation: "one"}
			other := ws
			other.Path = "/worktrees/other"
			other.Generation = "two"
			backend := &linkBackend{fakeWorkspaceBackend: newFakeBackend()}
			backend.workspaces = []Workspace{ws, other}
			imports, links := newMemoryStore(), newMemoryStore()
			record := Provenance{
				PullRequestID: pr.ID, Repository: pr.Repository.Identity, Number: pr.Number,
				Provider: pr.Provider, Project: testProject(), Workspace: ws,
				SourceRepo: pr.Source.Repository.Identity, SourceBranch: pr.Source.Name,
			}
			switch scenario {
			case "verification":
				backend.verifyErr = errors.New("upstream does not match")
			case "other worktree":
				record.Workspace = other
				links.records[pr.ID] = record
			case "other PR":
				record.Number = 43
				record.PullRequestID = "other-pr"
				links.records["other-pr"] = record
			case "protected import":
				imports.records[pr.ID] = record
			case "import in another clone":
				record.Project.Path = "/other-clone"
				record.Workspace.Path = "/other-clone-feature"
				imports.records[pr.ID] = record
			case "missing generation":
				backend.workspaces[0].Generation = ""
			}
			var linkStore Store = links
			if scenario == "save failure" {
				linkStore = &commitFailStore{memoryStore: links, updates: 1}
			}
			svc := newTestService(&fakeProvider{prs: []PullRequest{pr}}, backend, imports).WithLinkStore(linkStore)
			_, err := svc.Link(t.Context(), testProject(), "42", ws.Path)
			require.Error(t, err)
			assert.Zero(t, backend.createCalls)
			assert.Len(t, backend.workspaces, 2, "failure must never roll back an existing workspace")
		})
	}
}

func TestGitBackendLinkVerifiesSourceAndPreservesCheckout(t *testing.T) {
	for _, scenario := range []string{"matching", "fork", "wrong repository", "wrong branch", "missing upstream", "multiple merge targets", "dash remote", "detached", "replacement"} {
		t.Run(scenario, func(t *testing.T) {
			repo, backend := newBackendRepo(t)
			path := filepath.Join(t.TempDir(), "existing")
			runGit(t, repo, "worktree", "add", "-b", "local-name", path)
			runGit(t, repo, "config", "branch.local-name.remote", "origin")
			runGit(t, repo, "config", "branch.local-name.merge", "refs/heads/feature/widgets")
			pr := testPR(42, scenario == "fork")
			switch scenario {
			case "fork":
				runGit(t, repo, "remote", "set-url", "origin", pr.Source.Repository.CloneURL)
			case "wrong repository":
				runGit(t, repo, "remote", "set-url", "origin", "https://github.com/other/project.git")
			case "wrong branch":
				runGit(t, repo, "config", "branch.local-name.merge", "refs/heads/unrelated")
			case "missing upstream":
				runGit(t, repo, "config", "--unset", "branch.local-name.remote")
			case "multiple merge targets":
				runGit(t, repo, "config", "--add", "branch.local-name.merge", "")
			case "dash remote":
				runGit(t, repo, "config", "branch.local-name.remote", "--push")
			case "detached":
				runGit(t, path, "checkout", "--detach")
			case "replacement":
				require.NoError(t, os.Rename(path, path+"-original"))
				require.NoError(t, os.MkdirAll(path, 0o755))
				runGit(t, path, "init")
			}
			dirty := filepath.Join(path, "uncommitted.txt")
			require.NoError(t, os.WriteFile(dirty, []byte("keep me"), 0o600))
			before := runGit(t, repo, "config", "--local", "--list")
			called := false
			err := backend.WithLinkWorkspace(t.Context(), path, pr, func(ws Workspace, _ []Workspace) error {
				called = true
				assert.Equal(t, "local-name", ws.Branch)
				assert.NotEmpty(t, ws.Generation)
				assert.Empty(t, ws.TmuxSocketName)
				assert.Equal(t, models.TmuxAttachNone, ws.TmuxAttachMode)
				return nil
			})
			if scenario == "matching" || scenario == "fork" {
				require.NoError(t, err)
				assert.True(t, called)
			} else {
				require.Error(t, err)
				if scenario == "dash remote" {
					var typed *Error
					require.ErrorAs(t, err, &typed)
					assert.Equal(t, CodeConflict, typed.Code)
				}
				assert.False(t, called)
			}
			data, readErr := os.ReadFile(dirty)
			require.NoError(t, readErr)
			assert.Equal(t, "keep me", string(data))
			assert.Equal(t, before, runGit(t, repo, "config", "--local", "--list"))
		})
	}
}

func TestGitBackendLinkVerifiesProjectSSHAuthority(t *testing.T) {
	repo, backend := newBackendRepo(t)
	path := filepath.Join(t.TempDir(), "existing")
	runGit(t, repo, "worktree", "add", "-b", "local-name", path)
	runGit(t, repo, "config", "branch.local-name.merge", "refs/heads/feature/widgets")
	runGit(t, repo, "remote", "add", "fork", "git@github-work:octocat/widget.git")
	runGit(t, repo, "config", "branch.local-name.pushRemote", "origin")
	runGit(t, repo, "config", "remote.origin.pushurl", "https://github.com/acme/widget.git")
	for _, tc := range []struct {
		name, origin, fork string
		wantErr            bool
	}{
		{"project alias", "git@github-work:acme/widget.git", "", false},
		{"fork alias", "git@github-work:acme/widget.git", "git@github-work:octocat/widget.git", false},
		{"fork port", "ssh://git@github.com:22/acme/widget.git", "ssh://git@github.com:22/octocat/widget.git", false},
		{"unrelated HTTPS host", "https://example.org/acme/widget.git", "", true},
		{"other alias", "git@github-work:acme/widget.git", "git@github-other:octocat/widget.git", true},
		{"other port", "ssh://git@github.com:22/acme/widget.git", "ssh://git@github.com:2222/octocat/widget.git", true},
		{"wrong owner", "git@github-work:acme/widget.git", "git@github-work:other/widget.git", true},
		{"wrong project", "git@github-work:other/widget.git", "git@github-work:octocat/widget.git", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runGit(t, repo, "remote", "set-url", "origin", tc.origin)
			remote := "origin"
			if tc.fork != "" {
				remote = "fork"
				runGit(t, repo, "remote", "set-url", remote, tc.fork)
			}
			runGit(t, repo, "config", "branch.local-name.remote", remote)
			before := runGit(t, repo, "config", "--local", "--list")
			called := false
			err := backend.WithLinkWorkspace(t.Context(), path, testPR(42, remote == "fork"), func(Workspace, []Workspace) error {
				called = true
				return nil
			})
			if tc.wantErr {
				var typed *Error
				require.ErrorAs(t, err, &typed)
				assert.Equal(t, CodeRepositoryMismatch, typed.Code)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, !tc.wantErr, called)
			assert.Equal(t, before, runGit(t, repo, "config", "--local", "--list"))
		})
	}
}

func TestLinkRejectsMovedProtectedImport(t *testing.T) {
	repo, backend := newBackendRepo(t)
	root := t.TempDir()
	original, moved := filepath.Join(root, "original"), filepath.Join(root, "moved")
	runGit(t, repo, "worktree", "add", "-b", "review", original)
	runGit(t, repo, "config", "branch.review.remote", "origin")
	runGit(t, repo, "config", "branch.review.merge", "refs/heads/feature/widgets")
	pr := testPR(42, false)
	imports, links := newMemoryStore(), newMemoryStore()
	svc := newTestService(&fakeProvider{prs: []PullRequest{pr}}, backend, imports).WithLinkStore(links)
	inventory, err := backend.ListWorkspaces(t.Context())
	require.NoError(t, err)
	ws := workspacePaths(inventory)[utils.CanonicalPath(original)]
	require.NotEmpty(t, ws.Generation)
	imports.records[pr.ID] = svc.newProvenance(pr, testProject(), ws)

	runGit(t, repo, "worktree", "move", original, moved)
	_, err = svc.Link(t.Context(), testProject(), "42", moved)
	assertErrorCode(t, err, CodeConflict)
	assert.Empty(t, links.records)
	assert.Equal(t, ws, imports.records[pr.ID].Workspace)
}

func TestLinkChecksProtectedGenerationIndependentlyOfPath(t *testing.T) {
	for _, tc := range []struct {
		name         string
		number       int
		recorded     Workspace
		wantConflict bool
	}{
		{"other PR moved here", 41, Workspace{Path: "/old", Generation: "current"}, true},
		{"same PR moved elsewhere", 42, Workspace{Path: "/old", Generation: "other"}, true},
		{"legacy import changed branch", 41, Workspace{Path: "/current", Branch: "previous"}, true},
		{"replacement at old path", 42, Workspace{Path: "/current", Generation: "gone"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := &linkBackend{fakeWorkspaceBackend: newFakeBackend()}
			backend.workspaces = []Workspace{
				{Path: "/current", Branch: "feature", Generation: "current"},
				{Path: "/other", Branch: "review", Generation: "other"},
			}
			imports, links := newMemoryStore(), newMemoryStore()
			svc := newTestService(&fakeProvider{prs: []PullRequest{testPR(42, false)}}, backend, imports).WithLinkStore(links)
			imported := testPR(tc.number, false)
			imports.records[imported.ID] = svc.newProvenance(imported, testProject(), tc.recorded)
			_, err := svc.Link(t.Context(), testProject(), "42", "/current")
			if tc.wantConflict {
				assertErrorCode(t, err, CodeConflict)
				assert.Empty(t, links.records)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestLinkPersistsAcrossServiceRestartWithoutCreatingImport(t *testing.T) {
	repo, backend := newBackendRepo(t)
	path := filepath.Join(t.TempDir(), "existing")
	runGit(t, repo, "worktree", "add", "-b", "my-local-name", path)
	runGit(t, repo, "config", "branch.my-local-name.remote", "origin")
	runGit(t, repo, "config", "branch.my-local-name.merge", "refs/heads/feature/widgets")
	dirty := filepath.Join(path, "uncommitted.txt")
	require.NoError(t, os.WriteFile(dirty, []byte("keep me"), 0o600))
	pr := testPR(42, false)
	provider := &fakeProvider{prs: []PullRequest{pr}}
	home := t.TempDir()
	newService := func() *Service {
		return NewService(provider, backend, NewFileStore(filepath.Join(home, "imports.json"))).
			WithLinkStore(NewFileStore(filepath.Join(home, "links.json")))
	}
	result, err := newService().Link(t.Context(), testProject(), "42", path)
	require.NoError(t, err)
	generation := result.Workspace.Generation
	result, err = newService().Import(t.Context(), testProject(), "42")
	require.NoError(t, err)
	assert.Equal(t, ImportLinked, result.Status)
	assert.Equal(t, utils.CanonicalPath(path), utils.CanonicalPath(filepath.FromSlash(result.Workspace.Path)))
	assert.Equal(t, generation, result.Workspace.Generation)
	assert.Equal(t, models.TmuxAttachNone, result.Workspace.TmuxAttachMode)
	assert.NoFileExists(t, filepath.Join(home, "imports.json"))
	assert.Equal(t, "my-local-name", runGit(t, path, "branch", "--show-current"))
	data, err := os.ReadFile(dirty)
	require.NoError(t, err)
	assert.Equal(t, "keep me", string(data))
	prs, err := newService().List(t.Context(), testProject(), "open")
	require.NoError(t, err)
	require.Len(t, prs, 1)
	assert.True(t, prs[0].Linked)
	assert.False(t, prs[0].Imported)
}

func TestLinkDoesNotFollowReusedPathsOrChangedSources(t *testing.T) {
	for _, change := range []string{"generation", "branch", "source", "missing"} {
		t.Run(change, func(t *testing.T) {
			pr := testPR(42, false)
			provider := &fakeProvider{prs: []PullRequest{pr}}
			ws := Workspace{Repository: testProject().Identity, Path: "/worktrees/feature", Branch: "feature", Generation: "one"}
			backend := &linkBackend{fakeWorkspaceBackend: newFakeBackend()}
			backend.workspaces = []Workspace{ws}
			svc := newTestService(provider, backend, newMemoryStore()).WithLinkStore(newMemoryStore())
			_, err := svc.Link(t.Context(), testProject(), "42", ws.Path)
			require.NoError(t, err)
			switch change {
			case "generation":
				backend.workspaces[0].Generation = "replacement"
			case "branch":
				backend.workspaces[0].Branch = "unrelated"
			case "missing":
				backend.workspaces[0].State = workspaceMissing
			case "source":
				provider.prs[0].Source.Name = "renamed"
			}
			prs, err := svc.List(t.Context(), testProject(), "open")
			require.NoError(t, err)
			assert.False(t, prs[0].Linked)
			assert.Nil(t, prs[0].Workspace)
		})
	}
}

func TestLinkAfterLocalBranchRenameCreatesNewAssociation(t *testing.T) {
	ws := Workspace{Path: "/worktrees/feature", Branch: "feature", Generation: "one"}
	backend := &linkBackend{fakeWorkspaceBackend: newFakeBackend()}
	backend.workspaces = []Workspace{ws}
	provider := &fakeProvider{prs: []PullRequest{testPR(42, false)}}
	svc := newTestService(provider, backend, newMemoryStore()).WithLinkStore(newMemoryStore())
	_, err := svc.Link(t.Context(), testProject(), "42", ws.Path)
	require.NoError(t, err)

	backend.workspaces[0].Branch = "renamed"
	result, err := svc.Link(t.Context(), testProject(), "42", ws.Path)
	require.NoError(t, err)
	assert.Equal(t, LinkCreated, result.Status)
	assert.Equal(t, "renamed", result.Workspace.Branch)
}

func TestLinkRejectsSecondPRForMovedWorktree(t *testing.T) {
	repo, backend := newBackendRepo(t)
	root := t.TempDir()
	original, moved := filepath.Join(root, "original"), filepath.Join(root, "moved")
	runGit(t, repo, "worktree", "add", "-b", "feature", original)
	runGit(t, repo, "config", "branch.feature.remote", "origin")
	runGit(t, repo, "config", "branch.feature.merge", "refs/heads/feature/widgets")
	first, second := testPR(41, false), testPR(42, false)
	second.Target.Name = "release"
	svc := newTestService(&fakeProvider{prs: []PullRequest{first, second}}, backend, newMemoryStore()).WithLinkStore(newMemoryStore())
	_, err := svc.Link(t.Context(), testProject(), "41", original)
	require.NoError(t, err)
	runGit(t, repo, "worktree", "move", original, moved)

	_, err = svc.Link(t.Context(), testProject(), "42", moved)
	assertErrorCode(t, err, CodeConflict)
	prs, err := svc.List(t.Context(), testProject(), "open")
	require.NoError(t, err)
	require.Len(t, prs, 2)
	require.NotNil(t, prs[0].Workspace)
	assert.Equal(t, utils.CanonicalPath(moved), utils.CanonicalPath(prs[0].Workspace.Path))
	assert.Nil(t, prs[1].Workspace)
}

func TestImportLinkedWorkspaceSkipsUnusableDestination(t *testing.T) {
	repo, backend := newBackendRepo(t)
	path := filepath.Join(t.TempDir(), "existing")
	runGit(t, repo, "worktree", "add", "-b", "feature", path)
	runGit(t, repo, "config", "branch.feature.remote", "origin")
	runGit(t, repo, "config", "branch.feature.merge", "refs/heads/feature/widgets")
	// A regular file blocks MkdirAll even when tests run as root.
	base := filepath.Join(t.TempDir(), "blocked")
	require.NoError(t, os.WriteFile(base, nil, 0o600))
	backend.manager = worktree.New(backend.git, &models.Config{
		Worktree: models.WorktreeConfig{BaseDir: base, AutoMkdir: true},
	})
	backend.openCreationGuard = func() (WorktreeCreationGuard, error) {
		return &recordingCreationGuard{}, nil
	}
	svc := newTestService(&fakeProvider{prs: []PullRequest{testPR(42, false)}}, backend, newMemoryStore()).WithLinkStore(newMemoryStore())
	_, err := svc.Link(t.Context(), testProject(), "42", path)
	require.NoError(t, err)
	result, err := svc.Import(t.Context(), testProject(), "42")
	require.NoError(t, err)
	assert.Equal(t, ImportLinked, result.Status)
	assert.Equal(t, utils.CanonicalPath(path), utils.CanonicalPath(result.Workspace.Path))
}

func TestLinkReplacesStaleOtherPRLinkWhenBranchChanged(t *testing.T) {
	pr1 := testPR(41, false)
	pr2 := testPR(42, false)
	pr2.Source.Name = "feature/second"
	ws := Workspace{Repository: testProject().Identity, Path: "/worktrees/feature", Branch: "feat-1", Generation: "one"}
	backend := &linkBackend{fakeWorkspaceBackend: newFakeBackend()}
	backend.workspaces = []Workspace{ws}
	links := newMemoryStore()
	svc := newTestService(&fakeProvider{prs: []PullRequest{pr1, pr2}}, backend, newMemoryStore()).WithLinkStore(links)

	_, err := svc.Link(t.Context(), testProject(), "41", ws.Path)
	require.NoError(t, err)

	// Reuse the moved worktree for a different branch and open a new PR.
	backend.workspaces[0].Path = "/worktrees/moved"
	backend.workspaces[0].Branch = "feat-2"
	result, err := svc.Link(t.Context(), testProject(), "42", backend.workspaces[0].Path)
	require.NoError(t, err)
	assert.Equal(t, LinkCreated, result.Status)
	assert.Equal(t, "feat-2", result.Workspace.Branch)
	_, staleExists := links.records[pr1.ID]
	assert.False(t, staleExists, "stale link for previous branch should be cleared")
}

func TestLinkRejectsInaccessibleHead(t *testing.T) {
	pr := testPR(42, true)
	pr.Source.Repository.Identity = ""
	ws := Workspace{Repository: testProject().Identity, Path: "/worktrees/feature", Branch: "feature", Generation: "one"}
	backend := &linkBackend{fakeWorkspaceBackend: newFakeBackend()}
	backend.workspaces = []Workspace{ws}
	svc := newTestService(&fakeProvider{prs: []PullRequest{pr}}, backend, newMemoryStore()).WithLinkStore(newMemoryStore())

	_, err := svc.Link(t.Context(), testProject(), "42", ws.Path)
	require.Error(t, err)
	var typed *Error
	require.ErrorAs(t, err, &typed)
	assert.Equal(t, CodeInaccessibleHead, typed.Code)
}

type countingLinkStore struct {
	*memoryStore
	views int
}

func (s *countingLinkStore) View(ctx context.Context, fn func(map[string]Provenance) error) error {
	s.views++
	return s.memoryStore.View(ctx, fn)
}

func TestListReadsLinkStoreOnceAcrossMultiplePRs(t *testing.T) {
	prs := []PullRequest{testPR(1, false), testPR(2, false), testPR(3, false)}
	links := &countingLinkStore{memoryStore: newMemoryStore()}
	svc := newTestService(&fakeProvider{prs: prs}, newFakeBackend(), newMemoryStore()).WithLinkStore(links)

	_, err := svc.List(t.Context(), testProject(), "open")
	require.NoError(t, err)
	assert.Equal(t, 1, links.views)
}
