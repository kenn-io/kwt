package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/discovery"
	repositoryurl "go.kenn.io/kwt/internal/url"
	"go.kenn.io/kwt/pkg/models"
	shared "go.kenn.io/kwt/worktree"
)

var fixedTime = time.Date(2026, 7, 4, 12, 0, 0, 0, time.UTC)

func TestBuildManifestIncludesConfiguredProjectWorktrees(t *testing.T) {
	repo := initFleetTestRepo(t, "https://github.com/kenn-io/kwt.git")
	wtPath := filepath.Join(t.TempDir(), "feature-fleet")
	runGit(t, repo, "worktree", "add", "-b", "feature/fleet", wtPath)

	cfg := &models.Config{Fleet: models.FleetConfig{HostID: "host-a"}, Projects: []models.Project{{
		Repository: "github.com/kenn-io/kwt",
		Name:       "kwt",
		Path:       repo,
	}}}
	manifest, err := NewManifestBuilder(ManifestBuilderOptions{
		Now:      func() time.Time { return fixedTime },
		Hostname: func() (string, error) { return "Host-A", nil },
	}).Build(t.Context(), cfg)

	require.NoError(t, err)
	assert.Equal(t, 1, manifest.SchemaVersion)
	assert.Equal(t, "host-a", manifest.HostID)
	assert.Equal(t, fixedTime, manifest.ObservedAt)
	assert.Contains(t, worktreeRefs(manifest), "branch:feature/fleet")
	assert.Equal(t, "github.com/kenn-io/kwt", manifest.Projects[0].Identity)
}

func TestBuildManifestKeysDetachedWorktreeByHead(t *testing.T) {
	repo := initFleetTestRepo(t, "https://github.com/kenn-io/kwt.git")
	head := strings.TrimSpace(runGitOutput(t, repo, "rev-parse", "HEAD"))
	wtPath := filepath.Join(t.TempDir(), "detached")
	runGit(t, repo, "worktree", "add", "--detach", wtPath, head)

	manifest, err := buildTestManifestForRepo(t, repo)
	require.NoError(t, err)
	detached := findKind(t, manifest, "detached")
	assert.Equal(t, head, detached.Ref)
	assert.Equal(t, head, detached.Head)
}

func TestBuildManifestIncludesDirtyCountsAndLastActivity(t *testing.T) {
	repo := initFleetTestRepo(t, "https://github.com/kenn-io/kwt.git")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "README.md"), []byte("# changed\n"), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "notes.txt"), []byte("untracked\n"), 0644))

	manifest, err := buildTestManifestForRepo(t, repo)
	require.NoError(t, err)
	main := findBranch(t, manifest, "main")
	assert.Equal(t, ChangeStatus{Modified: 1, Untracked: 1}, main.Status)
	assert.False(t, main.LastActivity.IsZero())
}

func TestBuildManifestIncludesLocalUpstreamAheadBehind(t *testing.T) {
	remote := filepath.Join(t.TempDir(), "origin.git")
	require.NoError(t, os.MkdirAll(remote, 0755))
	runGit(t, remote, "init", "--bare")
	repo := initFleetTestRepo(t, remote)
	runGit(t, repo, "push", "-u", "origin", "main")
	runGit(t, repo, "checkout", "-b", "feature/upstream")
	runGit(t, repo, "push", "-u", "origin", "feature/upstream")
	runGit(t, repo, "checkout", "main")
	wtPath := filepath.Join(t.TempDir(), "feature-upstream")
	runGit(t, repo, "worktree", "add", wtPath, "feature/upstream")
	require.NoError(t, os.WriteFile(filepath.Join(wtPath, "feature.txt"), []byte("local commit\n"), 0644))
	runGit(t, wtPath, "add", ".")
	runGit(t, wtPath, "commit", "-m", "Local commit")

	manifest, err := buildTestManifestForRepo(t, repo)
	require.NoError(t, err)
	feature := findBranch(t, manifest, "feature/upstream")
	assert.Equal(t, "origin/feature/upstream", feature.Upstream)
	assert.Equal(t, 1, feature.Ahead)
	assert.Equal(t, 0, feature.Behind)
	assert.Equal(t, ChangeStatus{}, feature.Status)
}

func TestBuildManifestUsesConfiguredProjectIdentityOverRemote(t *testing.T) {
	repo := initFleetTestRepo(t, "https://github.com/fork/kwt.git")
	wtPath := filepath.Join(t.TempDir(), "feature-fleet")
	runGit(t, repo, "worktree", "add", "-b", "feature/fleet", wtPath)

	cfg := &models.Config{Fleet: models.FleetConfig{HostID: "host-a"}, Projects: []models.Project{{
		Repository: "github.com/kenn-io/kwt",
		Name:       "kwt",
		Path:       repo,
	}}}
	manifest, err := NewManifestBuilder(ManifestBuilderOptions{
		Now:      func() time.Time { return fixedTime },
		Hostname: func() (string, error) { return "Host-A", nil },
	}).Build(t.Context(), cfg)

	require.NoError(t, err)
	require.Len(t, manifest.Projects, 1)
	assert.Equal(t, "github.com/kenn-io/kwt", manifest.Projects[0].Identity)
	for _, wt := range manifest.Worktrees {
		assert.Equal(t, "github.com/kenn-io/kwt", wt.ProjectIdentity)
	}
}

func TestBuildManifestNeverPublishesCredentialBearingIdentities(t *testing.T) {
	tests := []struct {
		name       string
		remote     string
		configured string
		token      string
	}{
		{
			name:       "userinfo in configured port authority",
			configured: "ghp_configured_secret@github.com:2222/org/repo",
			token:      "ghp_configured_secret",
		},
		{
			name:   "credential-shaped SCP path",
			remote: "user:ghp_remote_SECRET@github.com/org/repo.git",
			token:  "ghp_remote_SECRET",
		},
		{
			name:   "remote-helper command line with password",
			remote: "ext::/usr/bin/sshpass -p p@ss_SECRET ssh user@example.com git-upload-pack /org/repo.git",
			token:  "p@ss_SECRET",
		},
		{
			name:   "remote-helper command line with key path",
			remote: "ext::ssh -i /home/user/.ssh/manifest_deploy_key user@example.com git-upload-pack /org/repo.git",
			token:  "manifest_deploy_key",
		},
		{
			name:       "remote-helper configured identity",
			configured: "myhelper::github.com/org/repo.git",
			token:      "myhelper::github.com",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := initLocalOnlyFleetTestRepo(t)
			if tt.remote != "" {
				runGit(t, repo, "remote", "add", "origin", tt.remote)
			}

			manifest, err := NewManifestBuilder(ManifestBuilderOptions{
				Now:      func() time.Time { return fixedTime },
				Hostname: func() (string, error) { return "Host-A", nil },
			}).Build(t.Context(), &models.Config{
				Fleet: models.FleetConfig{HostID: "host-a"},
				Projects: []models.Project{{
					Repository: tt.configured,
					Name:       "repo",
					Path:       repo,
				}},
			})

			require.NoError(t, err)
			body, err := json.Marshal(manifest)
			require.NoError(t, err)
			assert.NotContains(t, string(body), tt.token)
			assert.Empty(t, manifest.Projects)
			assert.Empty(t, manifest.Worktrees)
		})
	}
}

func TestBuildManifestAndStoreAcceptExplicitPortIdentity(t *testing.T) {
	repo := initLocalOnlyFleetTestRepo(t)
	identity := "github.com:2222/kenn-io/kwt"
	manifest, err := NewManifestBuilder(ManifestBuilderOptions{
		Now:      func() time.Time { return fixedTime },
		Hostname: func() (string, error) { return "Host-A", nil },
	}).Build(t.Context(), &models.Config{
		Fleet: models.FleetConfig{HostID: "host-a"},
		Projects: []models.Project{{
			Repository: identity,
			Name:       "kwt",
			Path:       repo,
		}},
	})

	require.NoError(t, err)
	require.Len(t, manifest.Projects, 1)
	assert.Equal(t, identity, manifest.Projects[0].Identity)
	require.NoError(t, NewFileStore(filepath.Join(t.TempDir(), "state.json")).Put(t.Context(), *manifest))
}

func TestBuildManifestGlobalFallbackPreservesRegisteredIdentity(t *testing.T) {
	repo := initFleetTestRepo(t, "https://github.com/fork/kwt.git")
	registered, ok := repositoryurl.CanonicalRepositoryInfo("github.com/kenn-io/kwt")
	require.True(t, ok)

	manifest, err := NewManifestBuilder(ManifestBuilderOptions{
		Now:      func() time.Time { return fixedTime },
		Hostname: func() (string, error) { return "Host-A", nil },
		ListProjectWorktrees: func(context.Context, models.Project) ([]models.Worktree, error) {
			return nil, errors.New("configured listing unavailable")
		},
		DiscoverGlobalWorktrees: func(
			string,
			[]models.Project,
		) ([]*discovery.GlobalWorktreeEntry, error) {
			return []*discovery.GlobalWorktreeEntry{{
				RepositoryURL:  "https://github.com/fork/kwt.git",
				RepositoryInfo: registered,
				Branch:         "main",
				Path:           repo,
				IsMain:         true,
			}}, nil
		},
	}).Build(t.Context(), &models.Config{
		Fleet:    models.FleetConfig{HostID: "host-a"},
		Worktree: models.WorktreeConfig{BaseDir: t.TempDir()},
		Projects: []models.Project{{
			Repository: "github.com/kenn-io/kwt",
			Name:       "kwt",
			Path:       repo,
		}},
	})

	require.NoError(t, err)
	require.Len(t, manifest.Projects, 1)
	assert.Equal(t, "github.com/kenn-io/kwt", manifest.Projects[0].Identity)
	require.Len(t, manifest.Worktrees, 1)
	assert.Equal(t, "github.com/kenn-io/kwt", manifest.Worktrees[0].ProjectIdentity)
}

func TestBuildManifestFailsOnlyWhenRepositoryDoesNotRespond(t *testing.T) {
	for _, unresponsive := range []string{"", "stalled-repository"} {
		manifest, err := NewManifestBuilder(ManifestBuilderOptions{
			DiscoverGlobalWorktrees: func(string, []models.Project) ([]*discovery.GlobalWorktreeEntry, error) {
				return []*discovery.GlobalWorktreeEntry{{
					Path: t.TempDir(), Unreadable: true, UnresponsiveRepository: unresponsive,
				}}, nil
			},
		}).Build(t.Context(), &models.Config{
			Fleet:    models.FleetConfig{HostID: "host-a"},
			Worktree: models.WorktreeConfig{BaseDir: t.TempDir()},
		})

		if unresponsive == "" {
			// A folder that stays unreadable must not stop publishing for good.
			require.NoError(t, err)
			continue
		}
		require.ErrorContains(t, err, unresponsive)
		assert.Nil(t, manifest)
	}
}

func TestBuildManifestReturnsCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	manifest, err := NewManifestBuilder(ManifestBuilderOptions{
		Now:      func() time.Time { return fixedTime },
		Hostname: func() (string, error) { return "Host-A", nil },
	}).Build(ctx, &models.Config{Fleet: models.FleetConfig{HostID: "host-a"}})

	require.Error(t, err)
	assert.True(t, errors.Is(err, context.Canceled))
	assert.Nil(t, manifest)
}

func TestBuildManifestPropagatesCanceledProjectWorktreeListing(t *testing.T) {
	repo := initFleetTestRepo(t, "https://github.com/kenn-io/kwt.git")

	manifest, err := NewManifestBuilder(ManifestBuilderOptions{
		Now:      func() time.Time { return fixedTime },
		Hostname: func() (string, error) { return "Host-A", nil },
		ListProjectWorktrees: func(context.Context, models.Project) ([]models.Worktree, error) {
			return nil, context.Canceled
		},
	}).Build(t.Context(), &models.Config{
		Fleet: models.FleetConfig{HostID: "host-a"},
		Projects: []models.Project{{
			Repository: "github.com/kenn-io/kwt",
			Name:       "kwt",
			Path:       repo,
		}},
	})

	require.Error(t, err)
	assert.True(t, errors.Is(err, context.Canceled))
	assert.Nil(t, manifest)
}

func TestBuildManifestPropagatesIncompleteProjectInventory(t *testing.T) {
	repo := initFleetTestRepo(t, "https://github.com/kenn-io/kwt.git")
	incomplete := &shared.IncompleteInventoryError{
		Path: repo,
		Err:  errors.New("generation is unreadable"),
	}

	manifest, err := NewManifestBuilder(ManifestBuilderOptions{
		Now:      func() time.Time { return fixedTime },
		Hostname: func() (string, error) { return "Host-A", nil },
		ListProjectWorktrees: func(
			context.Context,
			models.Project,
		) ([]models.Worktree, error) {
			return nil, incomplete
		},
	}).Build(t.Context(), &models.Config{
		Fleet: models.FleetConfig{HostID: "host-a"},
		Projects: []models.Project{{
			Repository: "github.com/kenn-io/kwt",
			Name:       "kwt",
			Path:       repo,
		}},
	})

	require.Error(t, err)
	assert.ErrorIs(t, err, incomplete)
	assert.Nil(t, manifest)
}

func TestBuildManifestUsesRemoteWhenConfiguredProjectIdentityIsPathBacked(t *testing.T) {
	repo := initFleetTestRepo(t, "https://github.com/kenn-io/kwt.git")

	manifest, err := NewManifestBuilder(ManifestBuilderOptions{
		Now:      func() time.Time { return fixedTime },
		Hostname: func() (string, error) { return "Host-A", nil },
	}).Build(t.Context(), &models.Config{
		Fleet: models.FleetConfig{HostID: "host-a"},
		Projects: []models.Project{{
			Repository: repo,
			Name:       "kwt",
			Path:       repo,
		}},
	})

	require.NoError(t, err)
	require.Len(t, manifest.Projects, 1)
	assert.Equal(t, "github.com/kenn-io/kwt", manifest.Projects[0].Identity)
	assert.Equal(t, "github.com/kenn-io/kwt", findBranch(t, manifest, "main").ProjectIdentity)
}

func TestBuildManifestUsesRemoteForUnsupportedConfiguredProjectIdentity(t *testing.T) {
	for _, tc := range []struct {
		name       string
		configured string
	}{
		{name: "bare path-like", configured: "workspace/repo"},
		{name: "tilde path", configured: "~/.config/kwt"},
		{name: "file URL", configured: "file:///tmp/org/repo"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := initFleetTestRepo(t, "https://github.com/kenn-io/kwt.git")

			manifest, err := NewManifestBuilder(ManifestBuilderOptions{
				Now:      func() time.Time { return fixedTime },
				Hostname: func() (string, error) { return "Host-A", nil },
			}).Build(t.Context(), &models.Config{
				Fleet: models.FleetConfig{HostID: "host-a"},
				Projects: []models.Project{{
					Repository: tc.configured,
					Name:       "kwt",
					Path:       repo,
				}},
			})

			require.NoError(t, err)
			require.Len(t, manifest.Projects, 1)
			assert.Equal(t, "github.com/kenn-io/kwt", manifest.Projects[0].Identity)
		})
	}
}

// TestBuildManifestUsesConfiguredAliasSlugIdentity pins that a configured
// host/owner/name slug with a dotless host (the identity the canonicalizer
// emits for SSH config alias remotes like "workspace:org/repo") is canonical
// and takes precedence over the checkout's remote, matching the round-trip
// contract in url.CanonicalRepositoryInfo.
func TestBuildManifestUsesConfiguredAliasSlugIdentity(t *testing.T) {
	repo := initFleetTestRepo(t, "https://github.com/kenn-io/kwt.git")

	manifest, err := NewManifestBuilder(ManifestBuilderOptions{
		Now:      func() time.Time { return fixedTime },
		Hostname: func() (string, error) { return "Host-A", nil },
	}).Build(t.Context(), &models.Config{
		Fleet: models.FleetConfig{HostID: "host-a"},
		Projects: []models.Project{{
			Repository: "workspace/org/repo",
			Name:       "kwt",
			Path:       repo,
		}},
	})

	require.NoError(t, err)
	require.Len(t, manifest.Projects, 1)
	assert.Equal(t, "workspace/org/repo", manifest.Projects[0].Identity)
}

func TestBuildManifestSkipsProjectWhenConfiguredAndRemoteIdentitiesAreUnsupported(t *testing.T) {
	repo := initFleetTestRepo(t, "workspace/repo")

	manifest, err := NewManifestBuilder(ManifestBuilderOptions{
		Now:      func() time.Time { return fixedTime },
		Hostname: func() (string, error) { return "Host-A", nil },
	}).Build(t.Context(), &models.Config{
		Fleet: models.FleetConfig{HostID: "host-a"},
		Projects: []models.Project{{
			Repository: repo,
			Name:       "kwt",
			Path:       repo,
		}},
	})

	require.NoError(t, err)
	assert.Empty(t, manifest.Projects)
	assert.Empty(t, manifest.Worktrees)
}

func TestBuildManifestSkipsConfiguredProjectWithoutStableIdentity(t *testing.T) {
	repo := initLocalOnlyFleetTestRepo(t)

	manifest, err := NewManifestBuilder(ManifestBuilderOptions{
		Now:      func() time.Time { return fixedTime },
		Hostname: func() (string, error) { return "Host-A", nil },
	}).Build(t.Context(), &models.Config{
		Fleet: models.FleetConfig{HostID: "host-a"},
		Projects: []models.Project{{
			Name: "local-only",
			Path: repo,
		}},
	})

	require.NoError(t, err)
	assert.Empty(t, manifest.Projects)
	assert.Empty(t, manifest.Worktrees)
}

func TestBuildManifestSkipsConfiguredProjectWithPathLikeRemote(t *testing.T) {
	repo := initFleetTestRepo(t, "workspace/repo")

	manifest, err := NewManifestBuilder(ManifestBuilderOptions{
		Now:      func() time.Time { return fixedTime },
		Hostname: func() (string, error) { return "Host-A", nil },
	}).Build(t.Context(), &models.Config{
		Fleet: models.FleetConfig{HostID: "host-a"},
		Projects: []models.Project{{
			Name: "local-remote",
			Path: repo,
		}},
	})

	require.NoError(t, err)
	assert.Empty(t, manifest.Projects)
	assert.Empty(t, manifest.Worktrees)
}

// TestBuildManifestSkipsConfiguredProjectWithRelativeDotlessRemote pins the
// remote-derived provenance of the canonical bar: a git remote can be a
// relative filesystem path with no leading "./" ("cache/team/repo.git"),
// which is byte-ambiguous with an alias slug. Publishing it would group a
// machine-local repository under the bogus host "cache", so the manifest must
// skip it.
func TestBuildManifestSkipsConfiguredProjectWithRelativeDotlessRemote(t *testing.T) {
	repo := initFleetTestRepo(t, "cache/team/repo.git")

	manifest, err := NewManifestBuilder(ManifestBuilderOptions{
		Now:      func() time.Time { return fixedTime },
		Hostname: func() (string, error) { return "Host-A", nil },
	}).Build(t.Context(), &models.Config{
		Fleet: models.FleetConfig{HostID: "host-a"},
		Projects: []models.Project{{
			Name: "relative-remote",
			Path: repo,
		}},
	})

	require.NoError(t, err)
	assert.Empty(t, manifest.Projects)
	assert.Empty(t, manifest.Worktrees)
}

// TestBuildManifestPublishesConfiguredIdentityOverBarredRemote pins the
// configured-bar policy: a registry identity that passes the canonical bar is
// authoritative and published even when the repository's current origin is a
// relative filesystem remote the remote bar rejects.
func TestBuildManifestPublishesConfiguredIdentityOverBarredRemote(t *testing.T) {
	repo := initFleetTestRepo(t, "cache/team/repo.git")

	manifest, err := NewManifestBuilder(ManifestBuilderOptions{
		Now:      func() time.Time { return fixedTime },
		Hostname: func() (string, error) { return "Host-A", nil },
	}).Build(t.Context(), &models.Config{
		Fleet: models.FleetConfig{HostID: "host-a"},
		Projects: []models.Project{{
			Repository: "cache/team/repo",
			Name:       "repo",
			Path:       repo,
		}},
	})

	require.NoError(t, err)
	require.Len(t, manifest.Projects, 1)
	assert.Equal(t, "cache/team/repo", manifest.Projects[0].Identity)
}

// TestBuildManifestUsesScpAliasRemoteIdentity pins the remote round-trip the
// provenance split must not break: an SSH config alias remote in scp form
// carries explicit remote syntax, so it still yields a canonical identity on
// the remote-derived path.
func TestBuildManifestUsesScpAliasRemoteIdentity(t *testing.T) {
	repo := initFleetTestRepo(t, "workspace:org/repo.git")

	manifest, err := NewManifestBuilder(ManifestBuilderOptions{
		Now:      func() time.Time { return fixedTime },
		Hostname: func() (string, error) { return "Host-A", nil },
	}).Build(t.Context(), &models.Config{
		Fleet: models.FleetConfig{HostID: "host-a"},
		Projects: []models.Project{{
			Name: "alias-remote",
			Path: repo,
		}},
	})

	require.NoError(t, err)
	require.Len(t, manifest.Projects, 1)
	assert.Equal(t, "workspace/org/repo", manifest.Projects[0].Identity)
}

func TestBuildManifestSkipsConfiguredProjectWithFileURLRemote(t *testing.T) {
	repo := initFleetTestRepo(t, "file:///tmp/org/repo")

	manifest, err := NewManifestBuilder(ManifestBuilderOptions{
		Now:      func() time.Time { return fixedTime },
		Hostname: func() (string, error) { return "Host-A", nil },
	}).Build(t.Context(), &models.Config{
		Fleet: models.FleetConfig{HostID: "host-a"},
		Projects: []models.Project{{
			Name: "file-remote",
			Path: repo,
		}},
	})

	require.NoError(t, err)
	assert.Empty(t, manifest.Projects)
	assert.Empty(t, manifest.Worktrees)
}

func TestBuildManifestReadsOnlyRepositoriesThatStartAtTheProjectPath(t *testing.T) {
	outer := initFleetTestRepo(t, "https://github.com/kenn-io/outer.git")
	left := filepath.Join(outer, "app")
	require.NoError(t, os.Mkdir(left, 0o755))
	// The inventory never lists a bare repository itself.
	bare := filepath.Join(t.TempDir(), "bare.git")
	runGit(t, outer, "clone", "--bare", outer, bare)
	runGit(t, bare, "worktree", "add", "-b", "topic", filepath.Join(t.TempDir(), "topic"), "main")

	manifest, err := NewManifestBuilder(ManifestBuilderOptions{
		Now:      func() time.Time { return fixedTime },
		Hostname: func() (string, error) { return "Host-A", nil },
	}).Build(t.Context(), &models.Config{
		Fleet: models.FleetConfig{HostID: "host-a"},
		Projects: []models.Project{
			{Repository: "github.com/kenn-io/app", Name: "app", Path: left},
			{Repository: "github.com/kenn-io/bare", Name: "bare", Path: bare},
		},
	})

	require.NoError(t, err)
	require.Len(t, manifest.Projects, 1)
	assert.Equal(t, "bare", manifest.Projects[0].Name)
	assert.Equal(t, []string{"branch:topic"}, worktreeRefs(manifest))
	assert.NoFileExists(t, filepath.Join(outer, ".git", "kwt-generation"), "the repository around it stays untouched")
}

func TestBuildManifestIncludesGlobalBaseDirWorktrees(t *testing.T) {
	baseDir := t.TempDir()
	repo := initFleetTestRepoAt(t, filepath.Join(baseDir, "github.com", "kenn-io", "kwt", "main"), "https://github.com/kenn-io/kwt.git")
	runGit(t, repo, "worktree", "add", "-b", "feature/global", filepath.Join(baseDir, "github.com", "kenn-io", "kwt", "feature-global"))

	manifest, err := NewManifestBuilder(ManifestBuilderOptions{
		Now:      func() time.Time { return fixedTime },
		Hostname: func() (string, error) { return "Host-A", nil },
	}).Build(t.Context(), &models.Config{
		Fleet:    models.FleetConfig{HostID: "host-a"},
		Worktree: models.WorktreeConfig{BaseDir: baseDir},
	})

	require.NoError(t, err)
	assert.Contains(t, worktreeRefs(manifest), "branch:feature/global")
	assert.Equal(t, "github.com/kenn-io/kwt", findBranch(t, manifest, "feature/global").ProjectIdentity)
}

func TestBuildManifestSkipsGlobalWorktreeWithoutStableRemoteIdentity(t *testing.T) {
	for _, tc := range []struct {
		name   string
		remote string
	}{
		{name: "no remote", remote: ""},
		{name: "file URL remote", remote: "file:///tmp/org/repo"},
		{name: "path-like remote", remote: "workspace/repo"},
		// Relative dotless remotes must not be published under a bogus host grouping.
		{name: "relative dotless remote", remote: "cache/team/repo.git"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			baseDir := t.TempDir()
			repoPath := filepath.Join(baseDir, "local", "kwt", "main")
			if tc.remote == "" {
				initLocalOnlyFleetTestRepoAt(t, repoPath)
			} else {
				initFleetTestRepoAt(t, repoPath, tc.remote)
			}

			manifest, err := NewManifestBuilder(ManifestBuilderOptions{
				Now:      func() time.Time { return fixedTime },
				Hostname: func() (string, error) { return "Host-A", nil },
			}).Build(t.Context(), &models.Config{
				Fleet:    models.FleetConfig{HostID: "host-a"},
				Worktree: models.WorktreeConfig{BaseDir: baseDir},
			})

			require.NoError(t, err)
			assert.Empty(t, manifest.Projects)
			assert.Empty(t, manifest.Worktrees)
		})
	}
}

func buildTestManifestForRepo(t *testing.T, repo string) (*Manifest, error) {
	t.Helper()
	return NewManifestBuilder(ManifestBuilderOptions{
		Now:      func() time.Time { return fixedTime },
		Hostname: func() (string, error) { return "Host-A", nil },
	}).Build(t.Context(), &models.Config{
		Fleet: models.FleetConfig{HostID: "host-a"},
		Projects: []models.Project{{
			Repository: "github.com/kenn-io/kwt",
			Name:       "kwt",
			Path:       repo,
		}},
	})
}

func initFleetTestRepo(t *testing.T, remoteURL string) string {
	t.Helper()
	repo := t.TempDir()
	return initFleetTestRepoAt(t, repo, remoteURL)
}

func initFleetTestRepoAt(t *testing.T, repo, remoteURL string) string {
	t.Helper()
	repo = initLocalOnlyFleetTestRepoAt(t, repo)
	runGit(t, repo, "remote", "add", "origin", remoteURL)
	return repo
}

func initLocalOnlyFleetTestRepo(t *testing.T) string {
	t.Helper()
	return initLocalOnlyFleetTestRepoAt(t, t.TempDir())
}

func initLocalOnlyFleetTestRepoAt(t *testing.T, repo string) string {
	t.Helper()
	require.NoError(t, os.MkdirAll(repo, 0755))
	runGit(t, repo, "init", "-b", "main")
	runGit(t, repo, "config", "user.name", "Test User")
	runGit(t, repo, "config", "user.email", "test@example.com")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "README.md"), []byte("# Test Repository\n"), 0644))
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "Initial commit")
	return repo
}

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	_ = runGitOutput(t, dir, args...)
}

func runGitOutput(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test User",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test User",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v failed: %s", args, string(output))
	return string(output)
}

func worktreeRefs(manifest *Manifest) []string {
	refs := make([]string, 0, len(manifest.Worktrees))
	for _, wt := range manifest.Worktrees {
		refs = append(refs, wt.Kind+":"+wt.Ref)
	}
	return refs
}

func findKind(t *testing.T, manifest *Manifest, kind string) WorktreeManifest {
	t.Helper()
	for _, wt := range manifest.Worktrees {
		if wt.Kind == kind {
			return wt
		}
	}
	require.Failf(t, "worktree not found", "kind %q not found in %#v", kind, manifest.Worktrees)
	return WorktreeManifest{}
}

func findBranch(t *testing.T, manifest *Manifest, branch string) WorktreeManifest {
	t.Helper()
	for _, wt := range manifest.Worktrees {
		if wt.Branch == branch {
			return wt
		}
	}
	require.Failf(t, "worktree not found", "branch %q not found in %#v", branch, manifest.Worktrees)
	return WorktreeManifest{}
}

// Git accepts these commits, and one of them must not stop the whole report.
func TestBuildManifestWithImpossibleCommitDate(t *testing.T) {
	for _, date := range []string{"1700000000 +2400", "1700000000 +9900", "99999999999999 +0000"} {
		t.Run(date, func(t *testing.T) {
			repo := initFleetTestRepo(t, "https://github.com/kenn-io/kwt.git")
			tree := strings.TrimSpace(runGitOutput(t, repo, "rev-parse", "HEAD^{tree}"))
			object := filepath.Join(t.TempDir(), "commit")
			identity := "Test User <test@example.com> " + date
			require.NoError(t, os.WriteFile(object, []byte("tree "+tree+"\nauthor "+identity+"\ncommitter "+identity+"\n\nodd date\n"), 0o600))
			commit := strings.TrimSpace(runGitOutput(t, repo, "hash-object", "-t", "commit", "--literally", "-w", object))
			runGit(t, repo, "reset", "--hard", commit)

			manifest, err := buildTestManifestForRepo(t, repo)

			require.NoError(t, err)
			assert.Equal(t, commit, findBranch(t, manifest, "main").Head)
			_, err = json.Marshal(manifest)
			require.NoError(t, err)
		})
	}
}
