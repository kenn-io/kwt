package remote

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/spf13/cobra"
	"go.kenn.io/kwt"
	"go.kenn.io/kwt/internal/cmd/cli"
	"go.kenn.io/kwt/internal/cmd/safeguard"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/credentials"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/lifecycle"
	"go.kenn.io/kwt/internal/registry"
	"go.kenn.io/kwt/internal/scratch"
	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/pkg/models"
	shared "go.kenn.io/kwt/worktree"
)

// Leave room for the SSH route and options on Windows command lines.
const execOnMaxToken = 16 << 10

type execOnRequest struct {
	Version int    `json:"version"`
	Project string `json:"project"`
	Branch  string `json:"branch"`
	// JSON strings would replace invalid UTF-8 in Unix arguments.
	Argv [][]byte `json:"argv"`
}

func (r execOnRequest) validate() error {
	if r.Version != 1 || len(r.Argv) == 0 || len(r.Argv[0]) == 0 {
		return errors.New("invalid remote exec version or command")
	}
	if !validExecOnSelector(r.Project, r.Branch) {
		return errors.New("invalid remote project or branch")
	}
	for _, arg := range r.Argv {
		if arg == nil || bytes.IndexByte(arg, 0) >= 0 {
			return errors.New("invalid remote argument")
		}
	}
	return nil
}

func validExecOnSelector(project, branch string) bool {
	for _, name := range []string{project, branch} {
		if name == "" || !utf8.ValidString(name) || strings.ContainsAny(name, ":\x00") {
			return false
		}
	}
	return true
}

func decodeExecOnRequest(token string) (execOnRequest, error) {
	var r execOnRequest
	invalid := errors.New("invalid remote exec request")
	if len(token) > execOnMaxToken {
		return r, invalid
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(token)
	if err != nil || !utf8.Valid(raw) {
		return r, invalid
	}
	// Reject repeated keys before decoding: encoding/json otherwise accepts the last value.
	fields := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := fields.Token(); err != nil || tok != json.Delim('{') {
		return r, invalid
	}
	seen := make(map[string]bool)
	for fields.More() {
		tok, err := fields.Token()
		if err != nil {
			return r, invalid
		}
		key, ok := tok.(string)
		if !ok || (key != "version" && key != "project" && key != "branch" && key != "argv") || seen[key] {
			return r, invalid
		}
		seen[key] = true
		var value json.RawMessage
		if fields.Decode(&value) != nil {
			return r, invalid
		}
	}
	if _, err := fields.Token(); err != nil {
		return r, invalid
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if dec.Decode(&r) != nil || dec.Decode(new(any)) != io.EOF {
		return r, invalid
	}
	return r, r.validate()
}

func runExecOn(cmd *cobra.Command, args *execArgs) error {
	project, branch, _ := strings.Cut(args.pattern, ":")
	request := execOnRequest{Version: 1, Project: project, Branch: branch}
	for _, arg := range args.commandArgs {
		request.Argv = append(request.Argv, []byte(arg))
	}
	if err := request.validate(); err != nil {
		return err
	}
	raw, err := json.Marshal(request)
	if err != nil {
		return err
	}
	if base64.RawURLEncoding.EncodedLen(len(raw)) > execOnMaxToken {
		return errors.New("remote exec request exceeds 16 KiB, send large inputs on stdin")
	}
	// Only the fixed helper and a shell-safe word cross the login shell.
	remote := "kwt _exec-on " + base64.RawURLEncoding.EncodeToString(raw)
	return runLeasedSSHCommand(cmd, kwt.SSHTarget{Hostname: args.on}, kwt.SSHHostKeyPolicy(args.hostKeyPolicy), "", true, false, "exec --on", []string{remote})
}

var execPeerCmd = &cobra.Command{
	Use: "_exec-on TOKEN", Hidden: true, DisableFlagParsing: true, Args: cobra.ExactArgs(1),
	PersistentPreRunE: cli.GlobalOnlyPreRun, RunE: cli.WithGracefulSignals(runExecOnPeer),
}

func runExecOnPeer(cmd *cobra.Command, args []string) error {
	r, err := decodeExecOnRequest(args[0])
	if err != nil {
		return err
	}
	snapshot, err := config.LoadGlobalSnapshot()
	if err != nil {
		return err
	}
	ctx := cli.Context(cmd)
	target, err := ResolveExecTarget(ctx, snapshot, r.Project, r.Branch)
	if err != nil {
		return err
	}
	var argv []string
	for _, arg := range r.Argv {
		argv = append(argv, string(arg))
	}
	var child *exec.Cmd
	err = target.start(ctx, func(dir string) error {
		child = execChild(ctx, argv, dir, target.protected)
		if scratchDir := ensureExecScratchDir(target.entry.Generation); scratchDir != "" {
			child.Env = cli.UpdateEnvVar(child.Env, scratch.EnvVar, scratchDir)
		}
		return child.Start()
	})
	if child != nil && child.Process != nil {
		waitErr := child.Wait()
		if err != nil {
			if waitErr != nil {
				// A guard failure must remain a normal command failure, even if the child failed.
				err = errors.Join(err, fmt.Errorf("child process: %v", waitErr))
			}
			return err
		}
		err = waitErr
	}
	if child != nil && child.Process != nil {
		err = childSignalError(err)
		var exit interface{ ExitCode() int }
		if errors.As(err, &exit) {
			cmd.Root().SilenceErrors = true
		}
	}
	return err
}

type execOnTarget struct {
	main        string
	reg         *registry.Registry
	entry       registry.WorktreeEntry
	protected   []string
	guard       *safeguard.ProjectOperation
	common      string
	projectPath string
	projectName string
}

func ResolveExecTarget(ctx context.Context, snapshot *config.GlobalSnapshot, project, branch string) (*execOnTarget, error) {
	var match *models.Project
	var persistedPath string
	var fingerprint string
	for i := range snapshot.Projects {
		if snapshot.Projects[i].Effective.Name == project {
			if match != nil {
				return nil, errors.New("ambiguous registered project name")
			}
			match = &snapshot.Projects[i].Effective
			persistedPath = snapshot.Projects[i].Persisted.Path
			var err error
			fingerprint, err = snapshot.Projects[i].Fingerprint()
			if err != nil {
				return nil, err
			}
		}
	}
	if match == nil {
		return nil, errors.New("missing registered project on host, register it with kwt projects add <path>")
	}
	if !filepath.IsAbs(persistedPath) || !filepath.IsAbs(match.Path) {
		return nil, errors.New("project path must be absolute on host; register it with kwt projects add <path>")
	}
	reg, err := registry.New()
	if err != nil {
		return nil, err
	}
	repo, err := git.NewForInventory(ctx, match.Path, credentials.ProtectedNames(snapshot.Config)).WorktreeRepository(ctx, nil)
	if err != nil {
		return nil, err
	}
	home, err := config.CanonicalHome()
	if err != nil {
		return nil, err
	}
	expansion, err := kwt.CaptureExpansionContext()
	if err != nil {
		return nil, err
	}
	guard, err := safeguard.ObserveProject(ctx, home, match.Path, expansion)
	if err != nil {
		return nil, err
	}
	if guard.Claim == nil || !guard.Claim.Registered {
		return nil, errors.New("project registration changed")
	}
	actual, err := guard.Claim.Registration.Fingerprint()
	if err != nil || actual != fingerprint {
		return nil, errors.New("project registration changed")
	}
	primary, err := repo.PrimaryPath(ctx)
	if err != nil {
		return nil, err
	}

	common, err := git.NewForInventory(ctx, primary, nil).GetCommonDir()
	if err != nil {
		return nil, err
	}
	if !execOnRegistered(ctx, repo, nil, primary, common, match.Path) {
		return nil, errors.New("project path is not a live registered checkout")
	}
	found, err := selectExecOnLive(ctx, reg, repo, nil, primary, common, branch)
	if err != nil {
		return nil, err
	}
	const record = "inspect the checkout and explicitly open it on the host with kwt open, or kwt pr attach for an imported pull request, to record review when its generation exists; existing incomplete entries require repair"
	switch {
	case found == nil:
		return nil, errors.New("missing matching repository and branch in the worktree registry, " + record)
	case found.Generation == "":
		return nil, errors.New("missing registry generation, " + record)
	case found.CreationToken != "":
		return nil, errors.New("remote worktree creation is provisional")
	case found.IsExpired():
		return nil, expiredExecOnError(found.Path)
	case found.UnreviewedRemoteSource:
		return nil, errors.New("unreviewed remote checkout, inspect it on the host before using kwt open, or kwt pr attach for an imported pull request, to acknowledge it")
	}
	return &execOnTarget{main: primary, reg: reg, entry: *found, protected: credentials.ProtectedNames(snapshot.Config), guard: guard, common: filepath.Clean(common), projectPath: match.Path, projectName: project}, nil
}

func expiredExecOnError(path string) error {
	return fmt.Errorf("remote worktree registration has expired; to keep using it, run kwt expire %s <duration|never> on the host", path)
}

// execOnRegistered uses the worktree owner for linked registrations; the
// primary checkout has no linked administrative entry.
func execOnRegistered(ctx context.Context, repo *shared.Repository, scope *shared.Scope, primary, common, path string) bool {
	var state shared.Registration
	var err error
	if scope != nil {
		state, err = scope.InspectRegistration(ctx, path)
	} else {
		state, err = repo.ObserveRegistration(ctx, path, "")
	}
	if err != nil || state.Symlink {
		return false
	}
	if state.GitDir != "" {
		return state.Live
	}
	if utils.PathKey(path) != utils.PathKey(primary) {
		return false
	}
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return false
	}
	admin, err := git.NewForInventory(ctx, path, nil).RunWithContext(ctx, "rev-parse", "--absolute-git-dir")
	return err == nil && utils.PathKey(strings.TrimSuffix(strings.TrimSuffix(admin, "\n"), "\r")) == utils.PathKey(common)
}

func selectExecOnLive(ctx context.Context, reg *registry.Registry, repo *shared.Repository, scope *shared.Scope, primary, common, branch string) (*registry.WorktreeEntry, error) {
	var output []byte
	var err error
	if scope != nil {
		output, err = scope.RunGit(ctx, primary, "worktree", "list", "--porcelain")
	} else {
		var text string
		text, err = git.NewForInventory(ctx, primary, nil).RunWithContext(ctx, "worktree", "list", "--porcelain")
		output = []byte(text)
	}
	if err != nil {
		return nil, fmt.Errorf("list project worktrees: %w", err)
	}
	members := make(map[string]bool)
	for _, line := range strings.Split(string(output), "\n") {
		value, ok := strings.CutPrefix(strings.TrimSuffix(line, "\r"), "worktree ")
		if !ok {
			continue
		}
		if strings.HasPrefix(value, "\"") {
			value, err = strconv.Unquote(value)
			if err != nil {
				return nil, fmt.Errorf("invalid quoted worktree path: %w", err)
			}
		}
		members[utils.PathKey(value)] = true
	}
	var found *registry.WorktreeEntry
	var paths []string
	for _, entry := range reg.List() {
		// Older Git prints newline-containing paths unquoted, so its line-oriented
		// listing cannot safely exclude them. Inspect their registration directly.
		listed := members[utils.PathKey(entry.Path)] || strings.ContainsAny(entry.Path, "\r\n")
		if entry.Branch != branch || !filepath.IsAbs(entry.Path) || !listed || !execOnRegistered(ctx, repo, scope, primary, common, entry.Path) {
			continue
		}
		actualBranch, err := git.ExactBranch(ctx, entry.Path)
		if err != nil || actualBranch != branch {
			continue
		}
		found = entry
		paths = append(paths, fmt.Sprintf("%q", entry.Path))
	}
	if len(paths) > 1 {
		return nil, fmt.Errorf("ambiguous worktree registry entries for project and branch: %s", strings.Join(paths, ", "))
	}
	return found, nil
}

func (t *execOnTarget) start(ctx context.Context, start func(string) error) (result error) {
	g := git.NewForInventory(ctx, t.main, t.protected)
	repo, err := g.WorktreeRepository(ctx, nil)
	if err != nil {
		return err
	}
	identity := shared.IdentityPolicy{FileName: "kwt-generation", Value: t.entry.Generation}
	release, err := lifecycle.AcquireRequiredProjectClaimWithTransition(ctx, t.guard.Home, t.guard.Claim)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, release()) }()
	snapshot, err := config.LoadGlobalSnapshot()
	if err != nil {
		return err
	}
	count := 0
	for _, project := range snapshot.Projects {
		if project.Effective.Name == t.projectName {
			count++
		}
	}
	if count != 1 {
		return errors.New("ambiguous or missing registered project name")
	}
	return repo.WithIdentity(ctx, t.entry.Path, identity, func(s *shared.Scope) error {
		matches, err := t.reg.EntryMatches(t.entry.Path, &t.entry)
		if err != nil {
			return err
		}
		if !matches {
			return errors.New("worktree registry entry changed before remote exec")
		}
		if !execOnRegistered(ctx, repo, s, t.main, t.common, t.projectPath) {
			return errors.New("project registration does not match checkout")
		}
		selected, err := selectExecOnLive(ctx, t.reg, repo, s, t.main, t.common, t.entry.Branch)
		if err != nil {
			return err
		}
		if selected == nil || utils.PathKey(selected.Path) != utils.PathKey(t.entry.Path) {
			return errors.New("worktree registration changed before remote exec")
		}
		if t.entry.IsExpired() {
			return expiredExecOnError(t.entry.Path)
		}
		return start(t.entry.Path)
	})
}
