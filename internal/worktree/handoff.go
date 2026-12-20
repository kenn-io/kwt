package worktree

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"unicode"

	"go.kenn.io/kwt/internal/credentials"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/url"
	"go.kenn.io/kwt/pkg/models"
)

const maxHandoffPatch = 64 << 20

// Handoff keeps the validated bytes in memory. Import never reopens the bundle.
type Handoff struct {
	Version int    `json:"version"`
	Project string `json:"project"`
	Base    string `json:"base"`
	Size    int    `json:"size"`
	patch   []byte
}

// CreateOptions selects an isolated new checkout at the verified commit.
func (b *Handoff) CreateOptions(branch string) CreateOptions {
	return CreateOptions{Branch: branch, baseRef: b.Base, NewBranch: true, isolatedNewBranch: true, SkipSetup: true}
}

func handoffProject(g *git.Git, projects []models.Project) (string, error) {
	info, err := RepositoryInfoWithProjects(g, projects)
	if err != nil || url.IsLocalFallbackIdentity(info.FullPath) || strings.IndexFunc(info.FullPath, unicode.IsControl) >= 0 {
		return "", errors.New("handoff requires a registered project identity or a stable origin remote")
	}
	return info.FullPath, nil
}

// CheckProject uses the currently effective registration, including a pinned
// upstream for a checkout whose origin is a fork.
func (b *Handoff) CheckProject(g *git.Git, projects []models.Project) error {
	project, err := handoffProject(g, projects)
	if err != nil || url.FoldRepositoryIdentity(project) != url.FoldRepositoryIdentity(b.Project) {
		return errors.New("handoff belongs to a different project")
	}
	return nil
}

// CheckDestination must also run under the project guard before creation.
func (b *Handoff) CheckDestination(g *git.Git, mainPath string, projects []models.Project) error {
	// Kit trims its project root. It could silently select a sibling repository.
	if strings.TrimSpace(mainPath) != mainPath {
		return errors.New("handoff import cannot use a primary checkout path ending in whitespace")
	}
	return b.checkImportCheckout(g, projects)
}

func (b *Handoff) checkImportCheckout(g *git.Git, projects []models.Project) error {
	if err := b.CheckProject(g, projects); err != nil {
		return err
	}
	sparse, err := g.RunCommand("config", "--bool", "--default=false", "--get", "core.sparseCheckout")
	if err != nil {
		return errors.New("cannot determine whether the handoff destination uses sparse checkout")
	}
	if strings.TrimSpace(sparse) == "true" {
		return errors.New("handoff import does not support sparse checkout")
	}
	return nil
}

func (b *Handoff) write(name string) error {
	b.Size = len(b.patch)
	header, err := json.Marshal(b)
	if err != nil {
		return err
	}
	if len(header) >= 4096 {
		return errors.New("handoff manifest too long")
	}
	out, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	digest := sha256.New()
	content := io.MultiWriter(out, digest)
	_, err = content.Write(append(header, '\n'))
	if err == nil {
		_, err = content.Write(b.patch)
	}
	if err == nil {
		_, err = out.Write(digest.Sum(nil))
	}
	if err = errors.Join(err, out.Close()); err != nil {
		_ = os.Remove(name)
	}
	return err
}

func readBundle(r io.Reader) (*Handoff, error) {
	reader := bufio.NewReaderSize(r, 4096)
	line, err := reader.ReadSlice('\n')
	if err != nil {
		return nil, errors.New("invalid handoff manifest")
	}
	var b Handoff
	if err := validateHandoffHeader(line, &b); err != nil {
		return nil, err
	}
	canonical, err := json.Marshal(&b)
	if err != nil || !bytes.Equal(line[:len(line)-1], canonical) {
		return nil, errors.New("invalid handoff metadata")
	}
	digest := sha256.New()
	digest.Write(line)
	b.patch = make([]byte, b.Size)
	if _, err := io.ReadFull(io.TeeReader(reader, digest), b.patch); err != nil {
		return nil, errors.New("truncated handoff patch")
	}
	var want [sha256.Size]byte
	if _, err := io.ReadFull(reader, want[:]); err != nil || !bytes.Equal(want[:], digest.Sum(nil)) {
		return nil, errors.New("handoff checksum mismatch")
	}
	if _, err := reader.ReadByte(); err != io.EOF {
		return nil, errors.New("trailing handoff bytes")
	}
	return &b, nil
}

func validateHandoffHeader(line []byte, b *Handoff) error {
	if json.Unmarshal(line, b) != nil {
		return errors.New("invalid handoff manifest")
	}
	if b.Version != 1 {
		return fmt.Errorf("unsupported handoff version %d", b.Version)
	}
	if b.Size <= 0 || b.Size > maxHandoffPatch {
		return errors.New("invalid handoff patch length")
	}
	return nil
}

var errHandoffLimit = errors.New("handoff output exceeds 64 MiB")

// ExportHandoff captures the net tracked delta. Untracked paths are reported
// to the sender only, never included in the bundle.
func ExportHandoff(ctx context.Context, root, name string, cfg *models.Config) (*Handoff, []string, error) {
	g := git.NewOffline(ctx, root, credentials.ProtectedNames(cfg))
	project, err := handoffProject(g, cfg.Projects)
	if err != nil {
		return nil, nil, err
	}
	head, err := g.RunCommand("rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return nil, nil, errors.New("handoff requires a local HEAD commit")
	}
	b := &Handoff{Version: 1, Project: project, Base: strings.TrimSpace(head)}
	run := func(args ...string) ([]byte, error) {
		return handoffOutput(ctx, g, nil, nil, args...)
	}
	if err := checkUnmergedIndex(run); err != nil {
		return nil, nil, err
	}
	if err := checkHandoffFlags(ctx, g); err != nil {
		return nil, nil, err
	}
	omitted, err := run("ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, nil, err
	}
	names := strings.Split(string(omitted), "\x00")
	names = names[:len(names)-1] // ls-files -z terminates every name.
	// Check the source too: a dirty gitlink may have no applicable patch.
	diff := []string{
		"-c", "core.splitIndex=false", "-c", "core.quotePath=true",
		"diff", "--no-ext-diff", "--no-textconv", "--no-renames", "--no-color",
		"--ignore-submodules=none", "--src-prefix=a/", "--dst-prefix=b/",
	}
	raw, err := run(append(diff, "--raw", "-z", b.Base, "--")...)
	if err != nil {
		return nil, nil, err
	}
	paths, err := checkHandoffPaths(raw)
	if err != nil {
		return nil, nil, err
	}
	if len(paths) == 0 {
		return nil, names, errors.New("no tracked changes to export")
	}
	if err := checkHandoffFilters(ctx, g, nil, paths); err != nil {
		return nil, nil, err
	}
	b.patch, err = run(append(diff, "--binary", "--full-index", "--unified=3", "--submodule=short", b.Base, "--")...)
	if err != nil {
		return nil, nil, err
	}
	if len(b.patch) == 0 {
		return nil, names, errors.New("no tracked changes to export")
	}
	// The source can change between Git commands. Validate the exact bytes
	// we are about to publish with the same checks as import.
	if err := b.validatePatch(ctx, g, root); err != nil {
		return nil, nil, err
	}
	if err := b.write(name); err != nil {
		return nil, nil, err
	}
	return b, names, nil
}

// ErrHandoffCheckoutChanged signals that even status-based rollback may
// discard another writer's work (for example an assume-unchanged file).
var ErrHandoffCheckoutChanged = errors.New("handoff checkout changed")

func checkHandoffFlags(ctx context.Context, g *git.Git) error {
	flags, err := handoffOutput(ctx, g, nil, nil, "ls-files", "-v", "-z")
	if err != nil {
		return err
	}
	if name := hiddenIndexEntry(flags); name != "" {
		return fmt.Errorf("handoff cannot use an assume-unchanged or skip-worktree entry (including sparse checkout): %q", name)
	}
	return nil
}

// Inspect Git's NUL-separated raw diff, not a list of paths from the sender.
func checkHandoffPaths(raw []byte) ([]string, error) {
	var names []string
	for len(raw) > 0 {
		meta, rest, ok := bytes.Cut(raw, []byte{0})
		name, tail, found := bytes.Cut(rest, []byte{0})
		p := string(name)
		fields := strings.Fields(strings.TrimPrefix(string(meta), ":"))
		if !ok || !found || len(fields) != 5 || p == "." || path.Clean(p) != p || !filepath.IsLocal(p) || strings.ContainsAny(p, "\\:") {
			return nil, errors.New("invalid handoff path")
		}
		for _, part := range strings.Split(p, "/") {
			if strings.EqualFold(part, ".git") {
				return nil, errors.New("handoff cannot modify Git metadata")
			}
		}
		for _, mode := range fields[:2] {
			if mode != "000000" && mode != "100644" && mode != "100755" {
				return nil, errors.New("handoff does not support symlink or submodule changes")
			}
		}
		if fields[4] != "A" && fields[4] != "M" && fields[4] != "D" {
			return nil, errors.New("invalid handoff record")
		}
		names = append(names, p)
		raw = tail
	}
	return names, nil
}

// handoffOutput bounds all Git listings without exposing their contents in errors.
func handoffOutput(ctx context.Context, g *git.Git, input io.Reader, env map[string]string, args ...string) ([]byte, error) {
	out, err := g.RunBounded(input, maxHandoffPatch, env, args...)
	if err != nil {
		return nil, handoffCommandError(ctx, err, "cannot read handoff output")
	}
	return out, nil
}

func handoffCommandError(ctx context.Context, err error, message string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, git.ErrStdoutLimitExceeded) {
		return errHandoffLimit
	}
	return errors.New(message)
}

// ReadHandoff validates against an isolated index even when the caller is dirty.
func ReadHandoff(ctx context.Context, root, name string, cfg *models.Config) (*Handoff, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := readBundle(f)
	if err != nil {
		return nil, err
	}
	g := git.NewOffline(ctx, root, credentials.ProtectedNames(cfg))
	if id, ok := url.CanonicalRepositoryIdentity(b.Project); !ok || id != b.Project || strings.IndexFunc(b.Project, unicode.IsControl) >= 0 {
		return nil, errors.New("invalid handoff project")
	}
	if err := g.RequireIsolatedCheckoutVersion(); err != nil {
		return nil, err
	}
	mainPath, err := g.GetMainRepositoryPath()
	if err != nil {
		return nil, err
	}
	primary := g
	if mainPath != root {
		if err := b.checkImportCheckout(g, cfg.Projects); err != nil {
			return nil, err
		}
		primary = git.NewOffline(ctx, mainPath, credentials.ProtectedNames(cfg))
	}
	if err := b.CheckDestination(primary, mainPath, cfg.Projects); err != nil {
		return nil, err
	}
	if !git.ValidObjectID(b.Base) {
		return nil, errors.New("invalid handoff base")
	}
	head, err := primary.RunCommand("rev-parse", "--verify", b.Base+"^{commit}")
	if err != nil || strings.TrimSpace(head) != b.Base {
		return nil, errors.New("exact handoff base commit is not available locally")
	}
	if err := b.validatePatch(ctx, primary, mainPath); err != nil {
		return nil, err
	}
	return b, nil
}

func (b *Handoff) readBase(ctx context.Context, g *git.Git, env map[string]string) error {
	if _, err := g.RunBytesWithEnvironment(env, "-c", "core.splitIndex=false", "-c", "core.hooksPath=/dev/null", "read-tree", b.Base); err != nil {
		return handoffCommandError(ctx, err, "cannot read handoff base locally")
	}
	return nil
}

// withPatchedIndex resolves the patch against its base without touching the
// caller's objects or index. A split index would still write into .git.
func (b *Handoff) withPatchedIndex(ctx context.Context, g *git.Git, root string, inspect func(map[string]string) error) error {
	dir, err := os.MkdirTemp("", "kwt-handoff-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	env, err := privateGitEnv(g, root, dir, "index")
	if err != nil {
		return err
	}
	if err := b.readBase(ctx, g, env); err != nil {
		return err
	}
	if err := b.apply(ctx, g, env, "--cached"); err != nil {
		return err
	}
	return inspect(env)
}

func (b *Handoff) validatePatch(ctx context.Context, g *git.Git, root string) error {
	return b.withPatchedIndex(ctx, g, root, func(env map[string]string) error {
		raw, err := handoffOutput(ctx, g, nil, env, "diff-index", "--cached", "--raw", "-z", "--no-renames", "--ignore-submodules=none", b.Base, "--")
		if err != nil {
			return err
		}
		paths, err := checkHandoffPaths(raw)
		if err != nil {
			return err
		}
		if len(paths) == 0 {
			return errors.New("handoff patch has no tracked changes")
		}
		if err := checkHandoffFilters(ctx, g, env, paths); err != nil {
			return err
		}
		files, err := handoffOutput(ctx, g, nil, env, "ls-files", "-z")
		if err != nil {
			return err
		}
		if err := checkHandoffDestinations(paths, files); err != nil {
			return err
		}
		// An edit can remove .gitattributes. Reuse the private index to
		// inspect the base without requiring Git 2.40's check-attr --source.
		if err := b.readBase(ctx, g, env); err != nil {
			return err
		}
		return checkHandoffFilters(ctx, g, env, paths)
	})
}

func checkHandoffFilters(ctx context.Context, g *git.Git, env map[string]string, paths []string) error {
	args := []string{"check-attr", "-z", "--stdin"}
	if env != nil {
		args = append(args, "--cached")
	}
	input := strings.NewReader(strings.Join(paths, "\x00") + "\x00")
	out, err := handoffOutput(ctx, g, input, env, append(args, "filter")...)
	if err != nil {
		return err
	}
	for _, name := range paths {
		p, rest, _ := bytes.Cut(out, []byte{0})
		attr, rest, _ := bytes.Cut(rest, []byte{0})
		value, tail, ok := bytes.Cut(rest, []byte{0})
		if !ok || string(p) != name || string(attr) != "filter" {
			return errors.New("cannot inspect handoff attributes")
		}
		if strings.EqualFold(string(value), "lfs") {
			return fmt.Errorf("handoff cannot carry Git LFS changes: %q", name)
		}
		out = tail
	}
	return nil
}

// Check changed paths (including deletions) together with the resulting
// index. A private index can represent names that alias on disk and changes
// between files and directories that --intent-to-add cannot install.
func checkHandoffDestinations(changed []string, files []byte) error {
	seen := make(map[string]string)
	check := func(name string, record bool) error {
		for p := name; p != "."; p = path.Dir(p) {
			key := strings.ToLower(p)
			spelling := p
			if p != name {
				spelling += "/"
			}
			if prev, ok := seen[key]; ok && prev != spelling {
				return errors.New("handoff does not support case collisions or file/directory replacements")
			}
			if record {
				seen[key] = spelling
			}
		}
		return nil
	}
	for _, name := range changed {
		if err := check(name, true); err != nil {
			return err
		}
	}
	for file := range bytes.SplitSeq(files, []byte{0}) {
		if len(file) > 0 {
			if err := check(string(file), false); err != nil {
				return err
			}
		}
	}
	return nil
}

func (b *Handoff) apply(ctx context.Context, g *git.Git, env map[string]string, mode string) error {
	args := []string{"-c", "core.hooksPath=/dev/null", "-c", "core.splitIndex=false", "-c", "core.ignoreCase=false", "apply", "--whitespace=nowarn", mode}
	if err := g.RunWithStreams(bytes.NewReader(b.patch), io.Discard, env, args...); err != nil {
		return handoffCommandError(ctx, err, "handoff patch cannot be applied cleanly")
	}
	return nil
}

// Apply writes unstaged edits to the guarded checkout and compares them
// against the expected result of the same patch in a private index.
func (b *Handoff) Apply(ctx context.Context, g *git.Git, root, branch string) error {
	return b.withPatchedIndex(ctx, g, root, func(env map[string]string) error {
		if err := checkHandoffFlags(ctx, g); err != nil {
			return fmt.Errorf("%w: %w", ErrHandoffCheckoutChanged, err)
		}
		status, err := handoffOutput(ctx, g, nil, nil, "status", "--porcelain=v1", "-z", "--untracked-files=all", "--ignored=matching", "--ignore-submodules=none")
		if err != nil {
			return err
		}
		if len(status) != 0 {
			return fmt.Errorf("%w: unexpected edits", ErrHandoffCheckoutChanged)
		}
		ref, err := g.RunCommand("symbolic-ref", "--quiet", "HEAD")
		if err != nil || strings.TrimSuffix(ref, "\n") != "refs/heads/"+branch {
			return fmt.Errorf("%w: branch changed", ErrHandoffCheckoutChanged)
		}
		if err := b.apply(ctx, g, nil, "--intent-to-add"); err != nil {
			return err
		}
		if _, err := g.RunBytesWithEnvironment(env, "-c", "core.splitIndex=false", "diff", "--quiet", "--no-ext-diff", "--no-textconv", "--ignore-submodules=none", "--"); err != nil {
			return handoffCommandError(ctx, err, "restored files differ from the verified handoff")
		}
		extra, err := handoffOutput(ctx, g, nil, env, "ls-files", "--others", "-z")
		if err != nil {
			return err
		}
		if len(extra) != 0 {
			return errors.New("unexpected files after handoff")
		}
		return nil
	})
}
