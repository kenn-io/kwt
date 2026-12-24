package cmd

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/cmd/cmdtest"
	"go.kenn.io/kwt/internal/pullrequest"
	"go.kenn.io/kwt/internal/registry"
)

func TestExecOnTarget(t *testing.T) {
	binary := cmdtest.ToolBinary(t, "./cmd/kwt", "kwt")
	primary, checkout := cmdtest.NewWidgetWorktrees(t)
	generation := cmdtest.EnsureGeneration(t, primary, checkout)
	for _, tc := range []string{"reviewed", "normalized", "stale branch", "unrelated symlink", "fork origin", "fork ambiguous", "no project", "empty project path", "relative project path", "nested project path", "empty worktree path", "relative worktree path", "duplicate project", "missing", "unreviewed", "wrong generation", "no generation", "wrong branch", "nonbreaking branch", "detached", "provisional", "other clone", "expired", "wrong name", "prefix only", "missing repository", "missing repository foreign", "missing repository ambiguous", "local identity", "empty identity foreign", "broken unrelated", "case match", "case duplicate", "protected"} {
		t.Run(tc, func(t *testing.T) {
			home := cmdtest.NewWidgetHome(t, primary)
			entry := registry.WorktreeEntry{Repository: "github.com/acme/widget", Branch: "feature", Path: checkout, Generation: generation}
			reg, err := registry.NewAt(home)
			require.NoError(t, err)
			switch tc {
			case "stale branch":
				other := filepath.Join(filepath.Dir(checkout), "stale")
				cmdtest.Git(t, primary, "worktree", "add", "-b", "other", other)
				stale := entry
				stale.Path = other
				require.NoError(t, reg.Register(&stale))
			case "unrelated symlink":
				other := filepath.Join(t.TempDir(), "other")
				require.NoError(t, os.Mkdir(other, 0755))
				if err := os.Symlink(filepath.Join(primary, ".git"), filepath.Join(other, ".git")); err != nil {
					t.Skip(err)
				}
				stale := entry
				stale.Path = other
				require.NoError(t, reg.Register(&stale))
			case "normalized":
				entry.Path = filepath.Dir(checkout) + string(filepath.Separator) + "." + string(filepath.Separator) + filepath.Base(checkout)
			case "fork origin", "fork ambiguous":
				cmdtest.Git(t, primary, "remote", "add", "origin", "https://github.com/fork/widget.git")
				defer cmdtest.Git(t, primary, "remote", "remove", "origin")
				entry.Repository = "github.com/fork/widget"
				if tc == "fork ambiguous" {
					other := entry
					other.Repository = "github.com/acme/widget"
					other.Path = t.TempDir()
					require.NoError(t, reg.Register(&other))
				}
			case "empty project path", "relative project path", "nested project path":
				path := ""
				if tc == "nested project path" {
					path = filepath.Join(primary, "nested")
					require.NoError(t, os.MkdirAll(path, 0755))
				}
				if tc == "relative project path" {
					path = "."
				}
				home = cmdtest.NewWidgetHome(t, path)
				reg, err = registry.NewAt(home)
				require.NoError(t, err)
			case "empty worktree path":
				entry.Path = ""
			case "relative worktree path":
				entry.Path, err = filepath.Rel(primary, checkout)
				require.NoError(t, err)
			case "local identity", "empty identity foreign":
				if tc == "local identity" {
					entry.Repository = ""
				}
				configPath := filepath.Join(home, "config.toml")
				data, err := os.ReadFile(configPath)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(configPath, bytes.ReplaceAll(data, []byte("github.com/acme/widget"), []byte("local/widget")), 0600))
			case "broken unrelated":
				other := entry
				other.Repository = ""
				other.Path = filepath.Join(t.TempDir(), "missing")
				require.NoError(t, reg.Register(&other))
			case "case match":
				entry.Repository = "github.com/ACME/Widget"
			case "case duplicate":
				other := entry
				other.Repository = "github.com/ACME/Widget"
				other.Path = t.TempDir()
				require.NoError(t, reg.Register(&other))
			case "protected":
				require.NoError(t, pullrequest.NewFileStore(filepath.Join(home, "pull-requests.json")).Update(t.Context(), func(records map[string]pullrequest.Provenance) error {
					records["record"] = pullrequest.Provenance{Workspace: pullrequest.Workspace{Path: checkout, Generation: generation}}
					return nil
				}))
			case "no project":
				require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(cmdtest.DaemonConfig), 0600))
			case "duplicate project":
				home = cmdtest.NewHome(t, cmdtest.DaemonConfig+fmt.Sprintf(`
[[projects]]
repository="github.com/acme/widget"
name="widget"
path=%q
[[projects]]
repository="github.com/acme/other"
name="widget"
path=%q
`, primary, t.TempDir()))
				reg, err = registry.NewAt(home)
				require.NoError(t, err)
			case "unreviewed":
				entry.UnreviewedRemoteSource = true
			case "wrong generation":
				entry.Generation = strings.Repeat("b", 32)
			case "no generation":
				entry.Generation = ""
			case "wrong branch", "nonbreaking branch", "detached":
				cmdtest.Git(t, checkout, "switch", "--detach")
				if tc == "nonbreaking branch" {
					cmdtest.Git(t, checkout, "switch", "-c", "feature\u00a0")
				}
				if tc == "wrong branch" {
					cmdtest.Git(t, checkout, "switch", "-c", "feature-2")
				}
				defer cmdtest.Git(t, checkout, "switch", "feature")
			case "expired":
				past := time.Now().Add(-time.Hour)
				entry.ExpiresAt = &past
			case "wrong name":
				entry.Repository = "github.com/acme/widget-2"
			case "missing repository", "missing repository foreign", "missing repository ambiguous":
				entry.Repository = ""
				if tc == "missing repository foreign" {
					_, entry.Path = cmdtest.NewWidgetWorktrees(t)
				}
				if tc == "missing repository ambiguous" {
					other := entry
					other.Repository = "github.com/acme/widget"
					other.Path = t.TempDir()
					require.NoError(t, reg.Register(&other))
				}
			case "prefix only":
				entry.Branch = "feature-2"
			case "provisional":
				entry.CreationToken = "pending"
			case "other clone":
				_, entry.Path = cmdtest.NewWidgetWorktrees(t)
				entry.Generation = cmdtest.PersistedGeneration(t, entry.Path, entry.Path)
			}
			if tc != "missing" {
				require.NoError(t, reg.Register(&entry))
			}
			request := map[string]any{"version": 1, "project": "widget", "branch": "feature", "argv": [][]byte{[]byte("git"), []byte("rev-parse"), []byte("--show-toplevel")}}
			raw, err := json.Marshal(request)
			require.NoError(t, err)
			token := base64.RawURLEncoding.EncodeToString(raw)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, binary, "_exec-on", token)
			cmd.Env = append(os.Environ(), "KWT_HOME="+home)
			cmd.Dir = primary
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			out, err := cmd.Output()
			require.NotContains(t, stderr.String(), token)
			if tc == "protected" || tc == "stale branch" || tc == "unrelated symlink" || tc == "normalized" || tc == "wrong name" || tc == "empty identity foreign" || tc == "fork ambiguous" || tc == "case duplicate" || tc == "missing repository ambiguous" || tc == "local identity" || tc == "broken unrelated" || tc == "reviewed" || tc == "case match" || tc == "fork origin" || tc == "missing repository" {
				require.NoError(t, err, stderr.String())
				require.Equal(t, checkout, filepath.FromSlash(strings.TrimSpace(string(out))))
				return
			}
			require.Error(t, err)
			require.Empty(t, out)
			require.NotEmpty(t, stderr.String())
			want := map[string]string{
				"missing": "missing matching repository and branch", "unreviewed": "unreviewed remote checkout",
				"wrong generation": "generation_changed", "other clone": "missing matching repository and branch",
				"nonbreaking branch": "missing matching repository and branch", "wrong branch": "missing matching repository and branch", "detached": "missing matching repository and branch",
				"provisional": "creation is provisional", "expired": "registration has expired",
				"prefix only":       "missing matching repository and branch",
				"duplicate project": "ambiguous registered project name",
			}
			if message, ok := want[tc]; ok {
				require.Contains(t, stderr.String(), message)
			}
			switch tc {
			case "empty project path", "relative project path":
				require.Contains(t, stderr.String(), "project path")
				require.Contains(t, stderr.String(), "kwt projects add")
			case "nested project path":
				require.Contains(t, stderr.String(), "project path is not a live registered checkout")
			case "empty worktree path", "relative worktree path":
				require.Contains(t, stderr.String(), "missing matching repository and branch")
				require.Contains(t, stderr.String(), "explicitly open")

			case "no generation":
				require.Contains(t, stderr.String(), "existing incomplete entries")
				require.Contains(t, stderr.String(), "record review")
				require.Contains(t, stderr.String(), "generation")
				require.Contains(t, stderr.String(), "explicitly open")
			case "no project":
				require.Contains(t, stderr.String(), "kwt projects add")
			}
		})
	}
}
