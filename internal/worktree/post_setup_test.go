package worktree

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"go.kenn.io/kwt/pkg/models"
)

// recordingExecutor records every Execute call so we can assert the exact
// rendered command string passed to `sh -c`.
type recordingExecutor struct {
	fakeExecutor
}

func newRecordingExecutor() *recordingExecutor {
	return &recordingExecutor{}
}

func (r *recordingExecutor) rendered() []string {
	out := make([]string, 0, len(r.calls))
	for _, c := range r.calls {
		// args layout is always ["-c", "<rendered cmd>"]
		if len(c.args) == 2 && c.args[0] == "-c" {
			out = append(out, c.args[1])
		}
	}
	return out
}

func buildManagerWithRepoSetting(g *mockGit, setting models.RepositorySetting) *Manager {
	cfg := &models.Config{
		RepositorySettings: []models.RepositorySetting{setting},
	}
	return &Manager{git: g, config: cfg}
}

func TestRunPostWorktreeSetup_RendersTemplateVariables(t *testing.T) {
	git := &mockGit{
		repoPath: "/mock/repo/path",
		repoURL:  "https://github.com/test-user/test-repo.git",
	}
	setting := models.RepositorySetting{
		Repository: "/mock/repo/path",
		SetupCommands: []string{
			"echo branch={{.Branch}} path={{.Path}}",
			"echo host={{.Host}} owner={{.Owner}} repo={{.Repository}} full={{.FullPath}}",
		},
	}
	m := buildManagerWithRepoSetting(git, setting)

	exec := newRecordingExecutor()
	results := m.runPostWorktreeSetupWithExecutor(t.Context(), exec, "feature/new-ui", "/tmp/worktrees/kwt/feature-new-ui")

	if len(results) != 2 {
		t.Fatalf("expected 2 results, got %d", len(results))
	}

	got := exec.rendered()
	wantContains := []string{
		"branch=feature/new-ui path=/tmp/worktrees/kwt/feature-new-ui",
		"host=github.com owner=test-user repo=test-repo full=github.com/test-user/test-repo",
	}
	for i, w := range wantContains {
		if i >= len(got) {
			t.Fatalf("missing rendered command at index %d", i)
		}
		if !strings.Contains(got[i], w) {
			t.Errorf("rendered[%d] = %q; want it to contain %q", i, got[i], w)
		}
	}
}

func TestRunPostWorktreeSetup_FallbackWhenRemoteUnavailable(t *testing.T) {
	git := &mockGit{
		repoPath:     "/mock/repo/path",
		repoURLError: errors.New("no origin remote"),
	}
	setting := models.RepositorySetting{
		Repository: "/mock/repo/path",
		SetupCommands: []string{
			"echo branch={{.Branch}} path={{.Path}} host=[{{.Host}}]",
		},
	}
	m := buildManagerWithRepoSetting(git, setting)

	exec := newRecordingExecutor()
	results := m.runPostWorktreeSetupWithExecutor(t.Context(), exec, "topic", "/wt/topic")

	if len(results) != 1 {
		t.Fatalf("expected 1 result, got %d", len(results))
	}
	got := exec.rendered()
	if len(got) != 1 {
		t.Fatalf("expected 1 rendered call, got %d", len(got))
	}
	if !strings.Contains(got[0], "branch=topic") {
		t.Errorf("rendered = %q; missing branch=topic", got[0])
	}
	if !strings.Contains(got[0], "path=/wt/topic") {
		t.Errorf("rendered = %q; missing path=/wt/topic", got[0])
	}
	if !strings.Contains(got[0], "host=[]") {
		t.Errorf("rendered = %q; Host should be empty when remote is unavailable", got[0])
	}
}

func TestRunPostWorktreeSetup_TemplateErrorSkipsOnlyFailing(t *testing.T) {
	git := &mockGit{
		repoPath: "/mock/repo/path",
		repoURL:  "https://github.com/test-user/test-repo.git",
	}
	setting := models.RepositorySetting{
		Repository: "/mock/repo/path",
		SetupCommands: []string{
			"echo ok {{.Branch}}",
			"echo bad {{.NoSuchVar}}",
			"echo also ok {{.Path}}",
		},
	}
	m := buildManagerWithRepoSetting(git, setting)

	exec := newRecordingExecutor()
	results := m.runPostWorktreeSetupWithExecutor(t.Context(), exec, "br", "/wt/br")

	if len(results) != 2 {
		t.Fatalf("expected 2 results (bad skipped), got %d", len(results))
	}
	got := exec.rendered()
	if len(got) != 2 {
		t.Fatalf("expected 2 executor calls, got %d", len(got))
	}
	if !strings.Contains(got[0], "ok br") {
		t.Errorf("rendered[0] = %q; want contains \"ok br\"", got[0])
	}
	if !strings.Contains(got[1], "also ok /wt/br") {
		t.Errorf("rendered[1] = %q; want contains \"also ok /wt/br\"", got[1])
	}
}

func TestRunPostWorktreeSetup_NoMatchingRepoSetting(t *testing.T) {
	git := &mockGit{repoPath: "/mock/repo/path"}
	setting := models.RepositorySetting{
		Repository:    "/different/repo",
		SetupCommands: []string{"echo should-not-run"},
	}
	m := buildManagerWithRepoSetting(git, setting)

	exec := newRecordingExecutor()
	results := m.runPostWorktreeSetupWithExecutor(t.Context(), exec, "br", "/wt/br")

	if len(results) != 0 {
		t.Errorf("expected no results when repo does not match, got %d", len(results))
	}
	if len(exec.calls) != 0 {
		t.Errorf("expected no executor calls, got %d", len(exec.calls))
	}
}

func TestUnreviewedSetupOptInAndShellSafety(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("setup uses POSIX shell")
	}
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh unavailable")
	}
	dir := filepath.Join(t.TempDir(), "path space")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("KWT_HOME", t.TempDir())
	t.Setenv("KWT_GITHUB_TOKEN", "secret")
	t.Setenv("CUSTOM_FLEET_TOKEN", "secret")
	git := &mockGit{repoPath: "/mock/repo/path", repoURL: "https://github.com/test/repo"}
	setting := models.RepositorySetting{Repository: "/mock/repo/path", SetupUnreviewedCheckouts: true, SetupCommands: []string{
		`false`,
		`printf '%s\n%s\n%s\n%s\n%s\n' "{{.Branch}}" "{{.Path}}" "$KWT_GITHUB_TOKEN" "$CUSTOM_FLEET_TOKEN" "$KWT_HOME" > result`,
	}}
	m := buildManagerWithRepoSetting(git, setting)
	m.config.Fleet.TokenEnv = "CUSTOM_FLEET_TOKEN"
	branch := `feature/$(touch${IFS}injected)`
	m.RunUnreviewedSetup(t.Context(), branch, dir)
	got, err := os.ReadFile(filepath.Join(dir, "result"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != branch+"\n"+dir+"\n\n\n"+os.Getenv("KWT_HOME")+"\n" {
		t.Fatalf("got %q", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "injected")); !os.IsNotExist(err) {
		t.Fatalf("injection: %v", err)
	}
}

func TestUnreviewedSetupTemplateValues(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("setup uses POSIX shell")
	}
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh unavailable")
	}
	dir := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("KWT_HOME", t.TempDir())
	git := &mockGit{repoPath: "/mock/repo/path", repoURL: "https://github.com/test/repo"}
	setting := models.RepositorySetting{Repository: "/mock/repo/path", SetupUnreviewedCheckouts: true, SetupCommands: []string{
		`printf '%s' '{{.Branch}}' > quoted`,
		`{{if eq .Branch "feature/selected"}}printf yes{{else}}printf no{{end}} > conditional`,
		`printf '%s' {{.Path}} > path`,
		`printf '%s' '{{.Branch | printf "%s"}}' > pipeline`,
	}}
	m := buildManagerWithRepoSetting(git, setting)
	m.RunUnreviewedSetup(t.Context(), "feature/selected", dir)
	for name, want := range map[string]string{"quoted": "feature/selected", "conditional": "yes", "path": dir, "pipeline": "feature/selected"} {
		got, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || string(got) != want {
			t.Errorf("%s = %q, %v; want %q", name, got, err, want)
		}
	}
}

func TestUnreviewedSetupPreservesPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("setup uses POSIX shell")
	}
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh unavailable")
	}
	dir := filepath.Join(t.TempDir(), `path $(touch injected)`)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("KWT_HOME", t.TempDir())
	git := &mockGit{repoPath: "/mock/repo/path", repoURL: "https://github.com/test/repo"}
	setting := models.RepositorySetting{Repository: "/mock/repo/path", SetupUnreviewedCheckouts: true, SetupCommands: []string{
		`printf '%s' "{{.Path}}" > unsafe`,
		`printf continued > later`,
	}}
	buildManagerWithRepoSetting(git, setting).RunUnreviewedSetup(t.Context(), "topic", dir)
	if got, err := os.ReadFile(filepath.Join(dir, "unsafe")); err != nil || string(got) != dir {
		t.Errorf("path = %q, %v; want %q", got, err, dir)
	}
	if _, err := os.Stat(filepath.Join(dir, "injected")); !os.IsNotExist(err) {
		t.Errorf("injection ran: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "later")); err != nil || string(got) != "continued" {
		t.Errorf("later command = %q, %v", got, err)
	}
}

func TestUnreviewedSetupPreservesValuesAndContinues(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("setup uses POSIX shell")
	}
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh unavailable")
	}
	dir := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("KWT_HOME", t.TempDir())
	git := &mockGit{repoPath: "/mock/repo/path", repoURL: "https://github.com/test/repo"}
	setting := models.RepositorySetting{Repository: "/mock/repo/path", SetupUnreviewedCheckouts: true, SetupCommands: []string{
		`printf '%s' {{.Branch}} > unsafe`,
		`printf '%s' '{{.Branch}}' > unsafe-single`,
		`printf '%s' "{{.Branch}}" > unsafe-double`,
		`printf continued > later`,
	}}
	m := buildManagerWithRepoSetting(git, setting)
	m.RunUnreviewedSetup(t.Context(), `topic'";$(touch injected)`, dir)
	for _, name := range []string{"unsafe", "unsafe-single", "unsafe-double"} {
		if got, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(got) != `topic'";$(touch injected)` {
			t.Errorf("%s = %q, %v", name, got, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "injected")); !os.IsNotExist(err) {
		t.Errorf("injection ran: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "later")); err != nil || string(got) != "continued" {
		t.Errorf("later command = %q, %v", got, err)
	}
}
