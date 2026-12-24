package worktree

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"go.kenn.io/kwt/internal/registry"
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

func unreviewedSetupFixture(t *testing.T, commands ...string) (*Manager, string) {
	t.Helper()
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
	git := &mockGit{repoPath: "/mock/repo/path", repoURL: "https://github.com/test/repo"}
	setting := models.RepositorySetting{Repository: "/mock/repo/path", SetupUnreviewedCheckouts: true, SetupCommands: commands}
	return buildManagerWithRepoSetting(git, setting), dir
}

func TestUnreviewedSetupRunsOptedInCommands(t *testing.T) {
	m, dir := unreviewedSetupFixture(t,
		`printf '%s\n' {{.Branch}} "{{.Path}}" "$KWT_GITHUB_TOKEN" "$CUSTOM_FLEET_TOKEN" > result`,
		`pwd > cwd`,
	)
	t.Setenv("KWT_GITHUB_TOKEN", "secret")
	t.Setenv("CUSTOM_FLEET_TOKEN", "secret")
	m.config.Fleet.TokenEnv = "CUSTOM_FLEET_TOKEN"
	m.RunUnreviewedSetup(t.Context(), "fix/café", dir)
	got, err := os.ReadFile(filepath.Join(dir, "result"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "fix/café\n"+dir+"\n\n\n" {
		t.Fatalf("result = %q", got)
	}
	cwd, err := os.ReadFile(filepath.Join(dir, "cwd"))
	if err != nil {
		t.Fatal(err)
	}
	want, _ := filepath.EvalSymlinks(dir)
	if got, _ := filepath.EvalSymlinks(strings.TrimSpace(string(cwd))); got != want {
		t.Fatalf("cwd = %q, want %q", got, want)
	}
}

func TestQuietSetupFailureNamesFileWithOutput(t *testing.T) {
	m, dir := unreviewedSetupFixture(t, "echo out; echo cause >&2; exit 3")
	var problems []string
	m.QuietSetup(func(message string) { problems = append(problems, message) })

	m.RunUnreviewedSetup(t.Context(), "work", dir)

	_, path, _ := strings.Cut(strings.Join(problems, "\n"), "output saved in ")
	got, err := os.ReadFile(path)
	if err != nil || string(got) != "out\ncause\n" {
		t.Fatalf("problems = %q; output = %q, %v", problems, got, err)
	}
}

func TestSetupHoldsPathLockBeforeLeavingProject(t *testing.T) {
	m, dir := unreviewedSetupFixture(t, "true")
	reg, err := registry.NewAt(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m.openRemoteSourceState = func() (remoteSourceState, error) { return reg, nil }
	locked := func() bool {
		active, err := reg.CreationActive(dir)
		if err != nil {
			t.Fatal(err)
		}
		return active
	}
	released, lockedAtRelease := false, false
	m.ReleaseProjectDuringSetup(func() { released, lockedAtRelease = true, locked() })

	m.RunUnreviewedSetup(t.Context(), "work", dir)

	if !released || !lockedAtRelease {
		t.Fatalf("released project = %v with the path locked = %v, want both", released, lockedAtRelease)
	}
	if locked() {
		t.Fatal("the path stays locked after setup")
	}
}

func TestUnreviewedSetupSkipsUnsafeBranch(t *testing.T) {
	for _, branch := range []string{"feature/x$(touch${IFS}injected)", "o'b", "a;b", "#x"} {
		t.Run(branch, func(t *testing.T) {
			m, dir := unreviewedSetupFixture(t,
				`printf ran > ran`,
				`printf %s {{.Hash}} > hashed`,
				`printf %s {{.Branch}} > echoed`,
				`printf %s "{{.Path}}" > pathed`,
			)
			m.RunUnreviewedSetup(t.Context(), branch, dir)
			for _, name := range []string{"ran", "hashed"} {
				if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
					t.Errorf("branch-independent command did not run: %v", err)
				}
			}
			for _, name := range []string{"echoed", "pathed", "injected"} {
				if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
					t.Errorf("%s exists: %v", name, err)
				}
			}
		})
	}
}

func TestUnreviewedSetupSkipsBranchInHereDocument(t *testing.T) {
	for _, tc := range []struct{ branch, command string }{
		{"EOF", "cat > info <<E\\\nOF\n{{.Branch}}\ntouch injected\nEOF"},
		{"EOF", "cat > info <\\\n<EOF\n{{.Branch}}\ntouch injected\nEOF"},
		{"EOF", "cat > info <\\\n<'EOF'\n{{.Branch}}\ntouch injected\nEOF"},
		{"EOF", "cat > info <<EOF\n{{.Branch}}\ntouch injected\nEOF"},
		{"EOF", "cat > info <<'EOF'\n{{.Branch}}\ntouch injected\nEOF"},
		{"EOF", "cat > info << \"E\"OF\n{{.Branch}}\ntouch injected\nEOF"},
		{"EOF", "cat > info <<-EOF\n\t{{.Branch}}\n\ttouch injected\n\tEOF"},
		{"END", "cat > info <<END_\n{{.Branch}}_\ntouch injected\nEND_"},
	} {
		t.Run(tc.command, func(t *testing.T) {
			m, dir := unreviewedSetupFixture(t, `printf ran > ran`, tc.command)
			m.RunUnreviewedSetup(t.Context(), tc.branch, dir)
			if _, err := os.Stat(filepath.Join(dir, "ran")); err != nil {
				t.Errorf("branch-independent command did not run: %v", err)
			}
			for _, name := range []string{"info", "injected"} {
				if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
					t.Errorf("%s exists: %v", name, err)
				}
			}
		})
	}
}

func TestUnreviewedSetupRunsHereDocumentOpenedWithBranch(t *testing.T) {
	m, dir := unreviewedSetupFixture(t, "cat > {{.Branch}}.txt <<EOF\nstatic\nEOF")
	m.RunUnreviewedSetup(t.Context(), "work", dir)
	got, err := os.ReadFile(filepath.Join(dir, "work.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "static\n" {
		t.Fatalf("work.txt = %q", got)
	}
}
