package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/pullrequest"
	"go.kenn.io/kwt/internal/template"
	"go.kenn.io/kwt/internal/tmux"
	repositoryurl "go.kenn.io/kwt/internal/url"
	workspaceRuntime "go.kenn.io/kwt/internal/workspace"
	"go.kenn.io/kwt/pkg/models"
	"go.kenn.io/kwt/service"
)

func TestPublishedProjectRegistrationsStopsWhenContextIsCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := publishedProjectRegistrations(ctx, "", []config.ProjectRegistration{{
		Persisted: models.Project{Path: t.TempDir()},
	}})

	require.ErrorIs(t, err, context.Canceled)
}

func TestSourceClassifiesInventoryFailuresWithActionableMessage(t *testing.T) {
	home := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(home, "config.toml"),
		[]byte("[[projects]\n"),
		0o600,
	))

	_, err := NewSource(SourceOptions{Home: home}).Load(t.Context(), Request{
		View: ViewProjects, Expansion: testExpansion(t), UntrustedConfig: IgnoreUntrustedConfig,
	})

	var typed *service.Error
	require.ErrorAs(t, err, &typed)
	assert.Equal(t, service.InventoryFailed, typed.Code)
	assert.False(t, typed.Retryable)
	assert.NotEqual(t, "internal failure", typed.Message)
	assert.Contains(t, typed.Message, "config")
	assert.LessOrEqual(t, len(typed.Message), 512)
}

func TestClassifyInventoryErrorPreservesTimeoutAndCancellation(t *testing.T) {
	for _, test := range []struct {
		name  string
		cause error
		code  service.Code
	}{
		{name: "deadline", cause: context.DeadlineExceeded, code: service.InventoryTimeout},
		{name: "cancellation", cause: context.Canceled, code: service.InventoryFailed},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := classifyInventoryError(test.cause)
			var typed *service.Error
			require.ErrorAs(t, err, &typed)
			assert.Equal(t, test.code, typed.Code)
			assert.True(t, typed.Retryable)
			assert.ErrorIs(t, err, test.cause)
		})
	}
}

func TestClassifyInventoryErrorHidesUnexpectedCredentialBearingCause(t *testing.T) {
	const secret = "inventory-password"
	cause := errors.New("fetch https://user:" + secret + "@example.invalid/repository")

	err := classifyInventoryError(cause)

	typed := service.AsError(err)
	assert.Equal(t, service.Internal, typed.Code)
	assert.Equal(t, "internal failure", typed.Message)
	assert.NotContains(t, typed.Message, secret)
	assert.ErrorIs(t, err, cause)
}

func TestBoundedDiagnosticRemovesControlCharacters(t *testing.T) {
	got := boundedDiagnostic(errors.New("unsafe\nmessage\twith\rcontrols"))

	assert.Equal(t, "unsafe message with controls", got)
}

func TestScanRepositoriesBoundsConcurrencyAndPreservesOrder(t *testing.T) {
	paths := make([]string, maxDashboardRepositoryScans+4)
	for index := range paths {
		paths[index] = string(rune('a' + index))
	}
	release := make(chan struct{})
	var active atomic.Int32
	var maximum atomic.Int32
	type scanOutcome struct {
		results []repositoryScanResult
		err     error
	}
	done := make(chan scanOutcome, 1)
	go func() {
		results, err := scanRepositories(t.Context(), paths, func(
			_ context.Context,
			path string,
		) ([]Entry, error) {
			current := active.Add(1)
			defer active.Add(-1)
			for {
				observed := maximum.Load()
				if current <= observed || maximum.CompareAndSwap(observed, current) {
					break
				}
			}
			<-release
			return []Entry{{Path: path}}, nil
		})
		done <- scanOutcome{results: results, err: err}
	}()
	require.Eventually(t, func() bool {
		return active.Load() == maxDashboardRepositoryScans
	}, time.Second, time.Millisecond)
	assert.LessOrEqual(t, maximum.Load(), int32(maxDashboardRepositoryScans))
	close(release)
	outcome := <-done
	require.NoError(t, outcome.err)
	results := outcome.results
	require.Len(t, results, len(paths))
	for index, result := range results {
		require.NoError(t, result.err)
		require.Len(t, result.entries, 1)
		assert.Equal(t, paths[index], result.entries[0].Path)
	}
}

func TestScanRepositoriesPropagatesCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	started := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := scanRepositories(ctx, []string{"repository"}, func(
			ctx context.Context,
			_ string,
		) ([]Entry, error) {
			close(started)
			<-ctx.Done()
			return nil, ctx.Err()
		})
		done <- err
	}()
	<-started
	cancel()
	select {
	case err := <-done:
		assert.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("repository scan did not stop after cancellation")
	}
}

func testExpansion(t *testing.T) ExpansionContext {
	t.Helper()
	expansion, err := CaptureExpansionContext()
	require.NoError(t, err)
	return expansion
}

func TestSourceProjectsRetainsInaccessibleRegistrations(t *testing.T) {
	home := t.TempDir()
	repository := filepath.Join(t.TempDir(), "repo")
	require.NoError(t, os.Mkdir(repository, 0o755))
	command := exec.CommandContext(t.Context(), "git", "init", repository)
	require.NoError(t, command.Run())
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(
		"[[projects]]\nrepository = 'github.com/acme/repo'\nname = 'repo'\npath = '"+repository+"'\n\n"+
			"[[projects]]\nrepository = 'github.com/acme/missing'\nname = 'missing'\npath = '"+filepath.Join(t.TempDir(), "missing")+"'\n",
	), 0o600))

	result, err := NewSource(SourceOptions{Home: home}).Load(t.Context(), Request{
		View: ViewProjects, Expansion: testExpansion(t), UntrustedConfig: IgnoreUntrustedConfig,
	})

	require.NoError(t, err)
	require.Len(t, result.Snapshot.Projects, 2)
	assert.Equal(t, "github.com/acme/repo", result.Snapshot.Projects[0].Repository)
	assert.Equal(t, "github.com/acme/missing", result.Snapshot.Projects[1].Repository)
	assert.Regexp(t, `^v1:[0-9a-f]{64}$`, result.Snapshot.Projects[0].RegistrationFingerprint)
	assert.Regexp(t, `^v1:[0-9a-f]{64}$`, result.Snapshot.Projects[1].RegistrationFingerprint)
}

func TestSourceProjectFingerprintChangesWithUnknownPersistedField(t *testing.T) {
	home := t.TempDir()
	configPath := filepath.Join(home, "config.toml")
	writeConfig := func(value string) {
		require.NoError(t, os.WriteFile(configPath, []byte(
			"[[projects]]\nrepository = 'github.com/acme/repo'\nname = 'repo'\npath = '/missing/repo'\nfuture = '"+value+"'\n",
		), 0o600))
	}
	load := func(view View) InventoryProject {
		result, err := NewSource(SourceOptions{Home: home}).Load(t.Context(), Request{
			View: view, Expansion: testExpansion(t), UntrustedConfig: IgnoreUntrustedConfig,
		})
		require.NoError(t, err)
		require.Len(t, result.Snapshot.Projects, 1)
		return result.Snapshot.Projects[0]
	}

	writeConfig("one")
	projectsView := load(ViewProjects)
	globalView := load(ViewGlobal)
	assert.Equal(t, projectsView, globalView)

	writeConfig("two")
	changed := load(ViewProjects)
	assert.Equal(t, projectsView.Path, changed.Path)
	assert.Equal(t, projectsView.Repository, changed.Repository)
	assert.NotEqual(t, projectsView.RegistrationFingerprint, changed.RegistrationFingerprint)
}

// Older kwt versions stored the login of a project's address.
func TestSourcePublishesNoStoredLogin(t *testing.T) {
	home := t.TempDir()
	repository := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(
		"[[projects]]\nrepository = 'https://user:secret@example.com/acme/repo.git'\nname = 'repo'\npath = '/missing/repo'\n",
	), 0o600))
	stored, err := config.LoadGlobalSnapshotAt(home)
	require.NoError(t, err)
	require.Len(t, stored.Projects, 1)
	fingerprint, err := stored.Projects[0].Fingerprint()
	require.NoError(t, err)

	for _, view := range []View{ViewProjects, ViewGlobal, ViewDashboard, ViewRepository} {
		request := Request{View: view, Expansion: testExpansion(t), UntrustedConfig: IgnoreUntrustedConfig}
		if view == ViewRepository {
			request.WorkingDirectory = repository
		}
		result, err := NewSource(SourceOptions{Home: home}).Load(t.Context(), request)
		require.NoError(t, err, view)
		published, err := json.Marshal(result)
		require.NoError(t, err)
		assert.NotContains(t, string(published), "secret", view)
		require.Len(t, result.Snapshot.Config.Projects, 1)
		assert.Equal(t, "https://example.com/acme/repo.git", result.Snapshot.Config.Projects[0].Repository)
		require.Len(t, result.Snapshot.Projects, 1)
		assert.Equal(t, fingerprint, result.Snapshot.Projects[0].RegistrationFingerprint, "checks compare the stored address")
	}
}

func TestSourceProjectsUsesRequestExpansionForMissingLocalRegistration(t *testing.T) {
	home := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(
		"[[projects]]\nname = 'local'\npath = '$PROJECT_ROOT/repo ' \n",
	), 0o600))
	expansion := testExpansion(t)
	expansion.Environment["PROJECT_ROOT"] = filepath.Join(t.TempDir(), "one")

	result, err := NewSource(SourceOptions{Home: home}).Load(t.Context(), Request{
		View: ViewProjects, Expansion: expansion, UntrustedConfig: IgnoreUntrustedConfig,
	})

	require.NoError(t, err)
	require.Len(t, result.Snapshot.Projects, 1)
	assert.Equal(t, "$PROJECT_ROOT/repo ", result.Snapshot.Projects[0].Path)
	assert.Equal(t,
		"local/"+filepath.ToSlash(strings.TrimPrefix(filepath.Join(expansion.Environment["PROJECT_ROOT"], "repo "), string(filepath.Separator))),
		result.Snapshot.Projects[0].Repository,
	)
}

func TestSourceSnapshotIncludesEffectiveGlobalConfig(t *testing.T) {
	home := t.TempDir()
	baseDirectory := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(home, "config.toml"),
		[]byte("[worktree]\nbasedir = '"+baseDirectory+"'\n[layouts]\ndefault = 'quad'\n"),
		0o600,
	))

	result, err := NewSource(SourceOptions{Home: home}).Load(t.Context(), Request{
		View: ViewProjects, Expansion: testExpansion(t), UntrustedConfig: IgnoreUntrustedConfig,
	})

	require.NoError(t, err)
	require.NotNil(t, result.Snapshot.Config)
	assert.Equal(t, baseDirectory, result.Snapshot.Config.Worktree.BaseDir)
	assert.Equal(t, "quad", result.Snapshot.Config.Layouts.Default)
}

func TestSourceRepositorySnapshotIncludesEffectiveGlobalConfig(t *testing.T) {
	home := t.TempDir()
	repository := filepath.Join(t.TempDir(), "repository")
	for _, args := range [][]string{
		{"init", "-b", "main", repository},
		{"-C", repository, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "initial"},
	} {
		command := exec.CommandContext(t.Context(), "git", args...)
		require.NoError(t, command.Run())
	}
	require.NoError(t, os.WriteFile(
		filepath.Join(home, "config.toml"),
		[]byte("[fleet]\ntoken_env = 'CUSTOM_FLEET_TOKEN'\n"),
		0o600,
	))

	result, err := NewSource(SourceOptions{Home: home}).Load(t.Context(), Request{
		View: ViewRepository, WorkingDirectory: repository,
		Expansion: testExpansion(t), UntrustedConfig: IgnoreUntrustedConfig,
	})

	require.NoError(t, err)
	require.NotNil(t, result.Snapshot.Config)
	assert.Equal(t, "CUSTOM_FLEET_TOKEN", result.Snapshot.Config.Fleet.TokenEnv)
}

func TestSourceRejectsRelativeRepositoryDirectory(t *testing.T) {
	_, err := NewSource(SourceOptions{Home: t.TempDir()}).Load(t.Context(), Request{
		View: ViewRepository, WorkingDirectory: "relative", Expansion: testExpansion(t),
		UntrustedConfig: IgnoreUntrustedConfig,
	})
	assert.ErrorContains(t, err, "must be absolute")
}

func TestSourceRejectsMissingPathExpansionContext(t *testing.T) {
	_, err := NewSource(SourceOptions{Home: t.TempDir()}).Load(t.Context(), Request{
		View: ViewProjects, UntrustedConfig: IgnoreUntrustedConfig,
	})

	assert.ErrorContains(t, err, "path-expansion working directory must be absolute")
}

func TestSourcePropagatesRepositoryInventoryErrors(t *testing.T) {
	workingDirectory := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(workingDirectory, ".git"),
		[]byte("gitdir: /missing/repository\n"),
		0o600,
	))

	_, err := NewSource(SourceOptions{Home: t.TempDir()}).Load(t.Context(), Request{
		View: ViewRepository, WorkingDirectory: workingDirectory, UntrustedConfig: IgnoreUntrustedConfig,
		Expansion: testExpansion(t),
	})

	require.Error(t, err)
}

func TestSourceRecognizesRepositoryThroughSymlinkedSubdirectory(t *testing.T) {
	repository := filepath.Join(t.TempDir(), "repository")
	for _, args := range [][]string{
		{"init", "-b", "main", repository},
		{"-C", repository, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "initial"},
	} {
		command := exec.CommandContext(t.Context(), "git", args...)
		require.NoError(t, command.Run())
	}
	subdirectory := filepath.Join(repository, "nested", "directory")
	require.NoError(t, os.MkdirAll(subdirectory, 0o755))
	linkedDirectory := filepath.Join(t.TempDir(), "linked-directory")
	if err := os.Symlink(subdirectory, linkedDirectory); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	result, err := NewSource(SourceOptions{Home: t.TempDir()}).Load(t.Context(), Request{
		View: ViewRepository, WorkingDirectory: linkedDirectory,
		UntrustedConfig: IgnoreUntrustedConfig, Expansion: testExpansion(t),
	})

	require.NoError(t, err)
	require.NotEmpty(t, result.Snapshot.Entries)
	canonicalRepository, err := filepath.EvalSymlinks(repository)
	require.NoError(t, err)
	assert.Equal(t, canonicalRepository, result.Snapshot.Entries[0].Path)
}

func TestSourceRepositoryInventoryIgnoresInheritedGitRouting(t *testing.T) {
	createRepository := func(path string) {
		t.Helper()
		for _, args := range [][]string{
			{"init", "-b", "main", path},
			{"-C", path, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "initial"},
		} {
			command := exec.CommandContext(t.Context(), "git", args...)
			require.NoError(t, command.Run())
		}
	}
	target := filepath.Join(t.TempDir(), "target")
	redirected := filepath.Join(t.TempDir(), "redirected")
	createRepository(target)
	createRepository(redirected)
	t.Setenv("GIT_DIR", filepath.Join(redirected, ".git"))

	result, err := NewSource(SourceOptions{Home: t.TempDir()}).Load(t.Context(), Request{
		View: ViewRepository, WorkingDirectory: target,
		UntrustedConfig: IgnoreUntrustedConfig, Expansion: testExpansion(t),
	})

	require.NoError(t, err)
	require.NotEmpty(t, result.Snapshot.Entries)
	canonicalTarget, err := filepath.EvalSymlinks(target)
	require.NoError(t, err)
	assert.Equal(t, canonicalTarget, result.Snapshot.Entries[0].Path)
}

func TestSourceRequiresValidProvenanceForProtectedClassification(t *testing.T) {
	home := t.TempDir()
	baseDirectory := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(
		"[worktree]\nbasedir = '"+baseDirectory+"'\n",
	), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(home, "pull-requests.json"), []byte("{"), 0o600))
	source := NewSource(SourceOptions{Home: home})

	_, err := source.Load(t.Context(), Request{
		View: ViewDashboard, Expansion: testExpansion(t), UntrustedConfig: IgnoreUntrustedConfig,
	})
	require.ErrorContains(t, err, "failed to read pull-request provenance")

	_, err = source.Load(t.Context(), Request{
		View: ViewDashboard, Expansion: testExpansion(t), UntrustedConfig: IgnoreUntrustedConfig,
		IncludeProtectedSockets: true,
	})
	require.ErrorContains(t, err, "failed to read pull-request provenance")
}

func TestAnnotateProtectedSocketsPreservesVerifiedPersistedEndpoint(t *testing.T) {
	path := "/worktrees/widget/main"
	branch := "main"
	generation := "0123456789abcdef0123456789abcdef"
	derived := "kwt-wt-widget-main-" + template.ShortHash(path)
	previous := "kwt-workspace-github-com-acme-widget-main-" +
		template.ShortHash(path)

	for _, test := range []struct {
		name       string
		persisted  string
		unfinished bool
		wantName   string
		wantSocket string
	}{
		{
			name: "unfinished import", persisted: previous, unfinished: true,
			wantName: derived,
		},
		{
			name:       "previous deterministic name",
			persisted:  previous,
			wantName:   previous,
			wantSocket: tmux.ProtectedWorkspaceSocketName(previous, path),
		},
		{
			name:      "arbitrary name",
			persisted: "arbitrary-session",
			wantName:  derived,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			home := t.TempDir()
			record := pullrequest.Provenance{
				Repository: "github.com/acme/widget", SourceRepo: "github.com/acme/widget", SourceBranch: "feature/test",
				Project: pullrequest.Project{
					Identity: "github.com/acme/widget",
				},
				Workspace: pullrequest.Workspace{
					Repository: "github.com/acme/widget",
					Path:       path, Branch: branch, Generation: generation,
					SessionName: test.persisted,
				},
			}
			if test.unfinished {
				record.SourceRepo, record.SourceBranch = "", ""
			}
			require.NoError(t, pullrequest.NewFileStore(
				filepath.Join(home, "pull-requests.json"),
			).Update(t.Context(), func(records map[string]pullrequest.Provenance) error {
				records["github:github.com/acme/widget#1"] = record
				return nil
			}))
			entries := []Entry{{
				Path: path, Branch: branch, Generation: generation,
				Repository:  Repository{FullPath: "github.com/acme/widget"},
				SessionName: derived,
				SessionLive: true,
			}}

			err := (&currentSource{home: home}).annotateProtectedSockets(
				t.Context(), true, entries,
			)

			require.NoError(t, err)
			assert.Equal(t, test.wantName, entries[0].SessionName)
			assert.Equal(t, test.wantSocket, entries[0].TmuxSocketName)
			assert.Equal(t, models.TmuxAttachProtected, entries[0].TmuxAttachMode)
			assert.False(t, entries[0].SessionLive,
				"shared-server liveness must not be retained for a protected endpoint")
		})
	}
}

func TestAnnotateProtectedSocketsPreservesProtectionAfterBranchSwitch(t *testing.T) {
	path := "/worktrees/widget/pr-17-feature-stack"
	recordedBranch := "pr-17-feature-stack"
	generation := "0123456789abcdef0123456789abcdef"
	info, ok := repositoryurl.CanonicalRepositoryInfo("github.com/acme/widget")
	require.True(t, ok)
	recordedSession := tmux.WorkspaceSessionName(info, recordedBranch, path)
	expectedSocket := tmux.ProtectedWorkspaceSocketName(recordedSession, path)

	for _, tc := range []struct {
		name               string
		recordedGeneration string
		liveGeneration     string
		liveBranch         string
		wantProtected      bool
	}{
		{
			name:               "switched branch with matching generation",
			recordedGeneration: generation,
			liveGeneration:     generation,
			liveBranch:         "feature/stack",
			wantProtected:      true,
		},
		{
			name:               "detached head with matching generation",
			recordedGeneration: generation,
			liveGeneration:     generation,
			liveBranch:         "HEAD",
			wantProtected:      true,
		},
		{
			name:               "switched branch with mismatched generation",
			recordedGeneration: generation,
			liveGeneration:     "fedcba9876543210fedcba9876543210",
			liveBranch:         "feature/stack",
			wantProtected:      false,
		},
		{
			name:               "legacy record without generation requires matching branch",
			recordedGeneration: "",
			liveGeneration:     generation,
			liveBranch:         "feature/stack",
			wantProtected:      false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			record := pullrequest.Provenance{
				Repository: "github.com/acme/widget", SourceRepo: "github.com/acme/widget", SourceBranch: "feature/test",
				Project: pullrequest.Project{Identity: "github.com/acme/widget"},
				Workspace: pullrequest.Workspace{
					Repository:  "github.com/acme/widget",
					Path:        path,
					Branch:      recordedBranch,
					Generation:  tc.recordedGeneration,
					SessionName: recordedSession,
				},
			}
			require.NoError(t, pullrequest.NewFileStore(
				filepath.Join(home, "pull-requests.json"),
			).Update(t.Context(), func(records map[string]pullrequest.Provenance) error {
				records["github:github.com/acme/widget#17"] = record
				return nil
			}))
			derived := tmux.WorkspaceSessionName(info, tc.liveBranch, path)
			entries := []Entry{{
				Path:           path,
				Branch:         tc.liveBranch,
				Generation:     tc.liveGeneration,
				Repository:     Repository{FullPath: "github.com/acme/widget"},
				SessionName:    derived,
				TmuxSocketName: tmux.KWTServerSocketName,
				TmuxAttachMode: models.TmuxAttachDirect,
				SessionLive:    true,
			}}

			err := (&currentSource{home: home}).annotateProtectedSockets(
				t.Context(), true, entries,
			)

			require.NoError(t, err)
			if tc.wantProtected {
				assert.Equal(t, models.TmuxAttachProtected, entries[0].TmuxAttachMode)
				assert.Equal(t, recordedSession, entries[0].SessionName)
				assert.Equal(t, expectedSocket, entries[0].TmuxSocketName)
				assert.False(t, entries[0].SessionLive)
				return
			}
			assert.Equal(t, models.TmuxAttachDirect, entries[0].TmuxAttachMode)
			assert.Equal(t, derived, entries[0].SessionName)
			assert.Equal(t, tmux.KWTServerSocketName, entries[0].TmuxSocketName)
		})
	}
}

func TestSourceDashboardLaunchEntryRetainsProtectedPolicy(t *testing.T) {
	home := t.TempDir()
	baseDirectory := t.TempDir()
	repository := filepath.Join(baseDirectory, "widget")
	for _, args := range [][]string{
		{"init", "-b", "main", repository},
		{"-C", repository, "-c", "user.name=Test", "-c", "user.email=test@example.com",
			"commit", "--allow-empty", "-m", "initial"},
		{"-C", repository, "remote", "add", "origin", "https://github.com/acme/widget.git"},
	} {
		command := exec.CommandContext(t.Context(), "git", args...)
		require.NoError(t, command.Run())
	}
	var err error
	baseDirectory, err = filepath.EvalSymlinks(baseDirectory)
	require.NoError(t, err)
	repository, err = filepath.EvalSymlinks(repository)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(
		"[worktree]\nbasedir = '"+baseDirectory+"'\n"+
			"[[projects]]\nrepository = 'github.com/acme/widget'\nname = 'widget'\npath = '"+
			repository+"'\n",
	), 0o600))
	sessionName := "kwt-wt-widget-main-" + template.ShortHash(repository)
	require.NoError(t, pullrequest.NewFileStore(
		filepath.Join(home, "pull-requests.json"),
	).Update(t.Context(), func(records map[string]pullrequest.Provenance) error {
		records["github:github.com/acme/widget#1"] = pullrequest.Provenance{
			Repository: "github.com/acme/widget", SourceRepo: "github.com/acme/widget", SourceBranch: "feature/test",
			Project: pullrequest.Project{Identity: "github.com/acme/widget"},
			Workspace: pullrequest.Workspace{
				Repository: "github.com/acme/widget",
				Path:       repository, Branch: "main", SessionName: sessionName,
			},
		}
		return nil
	}))
	source := &currentSource{
		home: home,
		workspaceSessions: &tmux.WorkspaceSessionsOptions{
			Command: "kwt-test-missing-tmux-binary",
		},
	}

	wantSocket := tmux.ProtectedWorkspaceSocketName(sessionName, repository)
	for _, test := range []struct {
		name                    string
		includeProtectedSockets bool
		wantSocket              string
	}{
		{name: "mode only"},
		{
			name:                    "mode and socket",
			includeProtectedSockets: true,
			wantSocket:              wantSocket,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			result, err := source.Load(t.Context(), Request{
				View: ViewDashboard, LaunchDirectory: repository,
				IncludeProtectedSockets: test.includeProtectedSockets,
				Expansion:               testExpansion(t),
				UntrustedConfig:         IgnoreUntrustedConfig,
			})

			require.NoError(t, err)
			require.NotEmpty(t, result.Snapshot.Entries)
			require.NotEmpty(t, result.Snapshot.LaunchEntries)
			for _, group := range [][]Entry{
				result.Snapshot.Entries,
				result.Snapshot.LaunchEntries,
			} {
				var matched *Entry
				for index := range group {
					if group[index].Path == repository {
						matched = &group[index]
						break
					}
				}
				require.NotNil(t, matched)
				assert.Equal(t, models.TmuxAttachProtected, matched.TmuxAttachMode)
				assert.Equal(t, test.wantSocket, matched.TmuxSocketName)
			}
		})
	}
}

func TestAnnotateWorkspaceEndpointsUsesCanonicalStateWhenTmuxIsUnavailable(t *testing.T) {
	options := tmux.WorkspaceSessionsOptions{Command: "kwt-test-missing-tmux-binary"}
	source := &currentSource{
		workspaceSessions: &options,
	}
	entries := []Entry{{
		Path: "/work/widget", SessionName: "kwt-wt-widget-main-01234567",
	}}

	_, err := source.annotateWorkspaceEndpoints(
		t.Context(), &models.Config{}, testExpansion(t), nil, entries, nil,
	)

	require.NoError(t, err)
	assert.Equal(t, tmux.KWTServerSocketName, entries[0].TmuxSocketName)
	assert.Equal(t, models.TmuxAttachDirect, entries[0].TmuxAttachMode)
}

func TestAnnotateWorkspaceEndpointsPublishesCanonicalAndAdoptedState(t *testing.T) {
	source := &currentSource{
		resolveWorkspaceSessions: func(
			_ context.Context,
			_ *models.Config,
			_ tmux.WorkspaceSessionsOptions,
			requests []workspaceRuntime.Request,
		) ([]workspaceRuntime.Resolution, error) {
			require.Len(t, requests, 2)
			return []workspaceRuntime.Resolution{
				{Session: workspaceRuntime.Session{Endpoint: workspaceRuntime.Endpoint{
					SessionName: "canonical-renamed",
					SocketName:  tmux.KWTServerSocketName,
				}}},
				{
					Session: workspaceRuntime.Session{Endpoint: workspaceRuntime.Endpoint{
						SessionName: "adopted-renamed",
					},
						Live: true,
					},
				},
			}, nil
		},
	}
	entries := []Entry{
		{Path: "/work/one", SessionName: "one"},
		{Path: "/work/two", SessionName: "two"},
	}

	_, err := source.annotateWorkspaceEndpoints(
		t.Context(), &models.Config{}, testExpansion(t), nil, entries, nil,
	)

	require.NoError(t, err)
	assert.Equal(t, "canonical-renamed", entries[0].SessionName)
	assert.Equal(t, tmux.KWTServerSocketName, entries[0].TmuxSocketName)
	assert.Equal(t, models.TmuxAttachDirect, entries[0].TmuxAttachMode)
	assert.Equal(t, "adopted-renamed", entries[1].SessionName)
	assert.Empty(t, entries[1].TmuxSocketName)
	assert.Equal(t, models.TmuxAttachDirect, entries[1].TmuxAttachMode)
	assert.True(t, entries[1].SessionLive)
}

func TestAnnotateWorkspaceEndpointsDegradesOnlyUnsafeEntry(t *testing.T) {
	source := &currentSource{
		resolveWorkspaceSessions: func(
			_ context.Context,
			_ *models.Config,
			_ tmux.WorkspaceSessionsOptions,
			requests []workspaceRuntime.Request,
		) ([]workspaceRuntime.Resolution, error) {
			require.Len(t, requests, 2)
			return []workspaceRuntime.Resolution{
				{
					Session: workspaceRuntime.Session{Endpoint: workspaceRuntime.Endpoint{
						SessionName: requests[0].SessionName,
						SocketName:  tmux.KWTServerSocketName,
					}},
					Err: &tmux.SessionSafetyError{Reason: "stale generation"},
				},
				{Session: workspaceRuntime.Session{
					Endpoint: workspaceRuntime.Endpoint{SessionName: requests[1].SessionName},
					Live:     true,
				}},
			}, nil
		},
	}
	entries := []Entry{
		{Path: "/work/one", SessionName: "one"},
		{Path: "/work/two", SessionName: "two"},
	}

	notes, err := source.annotateWorkspaceEndpoints(
		t.Context(), &models.Config{}, testExpansion(t), nil, entries, nil,
	)

	require.NoError(t, err)
	require.Len(t, notes, 1)
	assert.Equal(t, "tmux_endpoint_degraded", notes[0].Code)
	assert.Equal(t, "/work/one", notes[0].Path)
	assert.Contains(t, notes[0].Message, "stale generation")
	assert.Equal(t, tmux.KWTServerSocketName, entries[0].TmuxSocketName)
	assert.Equal(t, models.TmuxAttachDirect, entries[0].TmuxAttachMode)
	assert.Empty(t, entries[1].TmuxSocketName)
	assert.Equal(t, models.TmuxAttachDirect, entries[1].TmuxAttachMode)
}

func TestAnnotateWorkspaceEndpointsPublishesResolverDiagnostic(t *testing.T) {
	source := &currentSource{
		resolveWorkspaceSessions: func(
			_ context.Context,
			_ *models.Config,
			options tmux.WorkspaceSessionsOptions,
			requests []workspaceRuntime.Request,
		) ([]workspaceRuntime.Resolution, error) {
			require.NotNil(t, options.ReportDiagnostic)
			options.ReportDiagnostic(errors.New("default tmux server unavailable"))
			return []workspaceRuntime.Resolution{{
				Session: workspaceRuntime.Session{Endpoint: workspaceRuntime.Endpoint{
					SessionName: requests[0].SessionName,
					SocketName:  tmux.KWTServerSocketName,
				}},
			}}, nil
		},
	}
	entries := []Entry{{Path: "/work/widget", SessionName: "workspace"}}

	notes, err := source.annotateWorkspaceEndpoints(
		t.Context(), &models.Config{}, testExpansion(t), nil, entries, nil,
	)

	require.NoError(t, err)
	require.Len(t, notes, 1)
	assert.Equal(t, "tmux_lookup_degraded", notes[0].Code)
	assert.Empty(t, notes[0].Path)
	assert.Contains(t, notes[0].Message, "default tmux server unavailable")
}

func TestAnnotateWorkspaceEndpointsTreatsRequestTempDirAsExplicitlyUnset(t *testing.T) {
	expansion := testExpansion(t)
	delete(expansion.Environment, normalizedEnvironmentName("TMUX_TMPDIR"))
	var captured tmux.WorkspaceSessionsOptions
	source := &currentSource{
		resolveWorkspaceSessions: func(
			_ context.Context,
			_ *models.Config,
			options tmux.WorkspaceSessionsOptions,
			requests []workspaceRuntime.Request,
		) ([]workspaceRuntime.Resolution, error) {
			captured = options
			return []workspaceRuntime.Resolution{{
				Session: workspaceRuntime.Session{Endpoint: workspaceRuntime.Endpoint{
					SessionName: requests[0].SessionName,
					SocketName:  tmux.KWTServerSocketName,
				}},
			}}, nil
		},
	}
	entries := []Entry{{Path: "/work/widget", SessionName: "workspace"}}

	_, err := source.annotateWorkspaceEndpoints(
		t.Context(), &models.Config{}, expansion, nil, entries, nil,
	)

	require.NoError(t, err)
	assert.True(t, captured.DefaultServerTempDirSet)
	assert.Empty(t, captured.DefaultServerTempDir)
}

func TestSourceSeparatesLaunchInventoryFromDashboardEntries(t *testing.T) {
	launchDirectory := t.TempDir()
	for _, args := range [][]string{
		{"init", "-b", "main", launchDirectory},
		{"-C", launchDirectory, "remote", "add", "origin", "https://github.com/acme/launch.git"},
		{"-C", launchDirectory, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "initial"},
	} {
		command := exec.CommandContext(t.Context(), "git", args...)
		require.NoError(t, command.Run())
	}
	source := &currentSource{}

	entries, launchEntries, err := source.loadDashboard(t.Context(), Request{
		LaunchDirectory: launchDirectory,
	}, &models.Config{Worktree: models.WorktreeConfig{BaseDir: t.TempDir()}})

	require.NoError(t, err)
	require.NotEmpty(t, entries)
	require.NotEmpty(t, launchEntries)
	canonicalLaunchDirectory, err := filepath.EvalSymlinks(launchDirectory)
	require.NoError(t, err)
	for _, entry := range launchEntries {
		assert.Equal(t, canonicalLaunchDirectory, entry.Path)
		assert.Equal(t, "github.com/acme/launch", entry.Repository.FullPath)
	}
}

func TestDashboardLaunchInventoryPropagatesRefreshDeadline(t *testing.T) {
	launchDirectory := filepath.Join(t.TempDir(), "launch")
	for _, args := range [][]string{
		{"init", "-b", "main", launchDirectory},
		{"-C", launchDirectory, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "initial"},
	} {
		command := exec.CommandContext(t.Context(), "git", args...)
		require.NoError(t, command.Run())
	}
	lock := flock.New(
		filepath.Join(launchDirectory, ".git", "kwt-worktree.lock"),
		flock.SetPermissions(0o600),
	)
	require.NoError(t, lock.Lock())
	t.Cleanup(func() { _ = lock.Unlock() })
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	_, _, err := (&currentSource{}).loadDashboard(ctx, Request{
		LaunchDirectory: launchDirectory,
	}, &models.Config{Worktree: models.WorktreeConfig{BaseDir: t.TempDir()}})

	require.ErrorIs(t, err, context.DeadlineExceeded)
}

// The generation stays with a checkout that was moved or copied. No recorded
// session belongs to its new path.
func TestAnnotateProtectedEntriesRecognizesAMovedImport(t *testing.T) {
	const generation = "0123456789abcdef0123456789abcdef"
	records := map[string]pullrequest.Provenance{"pr": {
		Repository: "github.com/acme/widget", SourceRepo: "github.com/acme/widget", SourceBranch: "topic",
		Project: pullrequest.Project{Identity: "github.com/acme/widget"},
		Workspace: pullrequest.Workspace{
			Repository: "github.com/acme/widget", Path: "/worktrees/original", Branch: "pr-1", Generation: generation,
		},
	}}
	entries := []Entry{
		{Path: "/worktrees/moved", Branch: "pr-1", Generation: generation, TmuxAttachMode: models.TmuxAttachDirect, TmuxSocketName: "kwt", SessionLive: true, WorkspaceAddress: "core-1", WorkspaceCreatedMS: 5},
		{Path: "/worktrees/other", Branch: "pr-1", Generation: "fedcba9876543210fedcba9876543210", TmuxAttachMode: models.TmuxAttachDirect, SessionLive: true},
		{Path: "/worktrees/plain", Branch: "pr-1", TmuxAttachMode: models.TmuxAttachDirect},
	}

	annotateProtectedEntries(t.Context(), records, entries, true)

	assert.Equal(t, models.TmuxAttachProtected, entries[0].TmuxAttachMode)
	assert.Empty(t, entries[0].TmuxSocketName)
	assert.False(t, entries[0].SessionLive)
	assert.Empty(t, entries[0].WorkspaceAddress, "killing this row must not stop the recorded checkout's terminal")
	assert.Zero(t, entries[0].WorkspaceCreatedMS)
	assert.Equal(t, models.TmuxAttachDirect, entries[1].TmuxAttachMode)
	assert.Equal(t, models.TmuxAttachDirect, entries[2].TmuxAttachMode)
}

// Core finds terminals by generation, which a copy shares with the original.
func TestSourceKeepsACoreTerminalWithItsOwnCheckout(t *testing.T) {
	home, repository := t.TempDir(), t.TempDir()
	repository, err := filepath.EvalSymlinks(repository)
	require.NoError(t, err)
	for _, args := range [][]string{
		{"init", "-b", "main", repository},
		{"-C", repository, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "initial"},
	} {
		require.NoError(t, exec.CommandContext(t.Context(), "git", args...).Run())
	}
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(
		"[workspace]\nbackend = '"+models.WorkspaceBackendHerdrCore+"'\ncore_socket = '"+filepath.Join(home, "core.sock")+"'\n[[projects]]\nrepository = 'github.com/acme/widget'\nname = 'widget'\npath = '"+repository+"'\n",
	), 0o600))
	source := &currentSource{home: home, resolveWorkspaceSessions: func(
		_ context.Context, _ *models.Config, _ tmux.WorkspaceSessionsOptions, requests []workspaceRuntime.Request,
	) ([]workspaceRuntime.Resolution, error) {
		resolutions := make([]workspaceRuntime.Resolution, len(requests))
		for i, request := range requests {
			resolutions[i].Session = workspaceRuntime.Session{Live: true, Endpoint: workspaceRuntime.Endpoint{
				Runtime: models.WorkspaceBackendHerdrCore, SessionName: request.SessionName, Address: "core-1", CreatedMS: 5, Protected: request.Protected,
			}}
		}
		return resolutions, nil
	}}
	load := func() Entry {
		t.Helper()
		result, err := source.Load(t.Context(), Request{View: ViewDashboard, LaunchDirectory: repository, Expansion: testExpansion(t), UntrustedConfig: IgnoreUntrustedConfig})
		require.NoError(t, err)
		require.NotEmpty(t, result.Snapshot.Entries)
		return result.Snapshot.Entries[0]
	}
	live := load()
	require.Equal(t, "core-1", live.WorkspaceAddress)
	require.NotEmpty(t, live.Generation)
	require.NoError(t, pullrequest.NewFileStore(filepath.Join(home, "pull-requests.json")).Update(t.Context(), func(records map[string]pullrequest.Provenance) error {
		records["pr"] = pullrequest.Provenance{Workspace: pullrequest.Workspace{Path: "/worktrees/original", Generation: live.Generation}}
		return nil
	}))

	copied := load()

	assert.Equal(t, models.TmuxAttachProtected, copied.TmuxAttachMode)
	assert.Empty(t, copied.WorkspaceAddress)
	assert.False(t, copied.SessionLive)
}
