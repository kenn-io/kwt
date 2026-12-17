package worktree

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/url"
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

func handoffProject(g *git.Git) (string, error) {
	remote, err := g.GetRepositoryURL()
	if err != nil {
		return "", errors.New("handoff requires an origin remote")
	}
	id, ok := url.CanonicalRepositoryIdentityFromRemote(remote)
	if !ok {
		return "", errors.New("handoff requires a stable project identity from origin")
	}
	return id, nil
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
	if json.Unmarshal(line, &b) != nil || b.Version != 1 || b.Size <= 0 || b.Size > maxHandoffPatch {
		return nil, errors.New("invalid handoff version or patch length")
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

var errHandoffLimit = errors.New("handoff output exceeds 64 MiB")

type patchBuffer struct{ buf bytes.Buffer }

func (b *patchBuffer) Write(p []byte) (int, error) {
	if len(p) > maxHandoffPatch-b.buf.Len() {
		return 0, errHandoffLimit
	}
	return b.buf.Write(p)
}

func handoffDiff(ctx context.Context, g *git.Git, base string) ([]byte, error) {
	args := []string{"-c", "core.quotePath=true", "diff", "--binary", "--full-index", "--no-renames", "--no-ext-diff", "--no-textconv", "--no-color", "--src-prefix=a/", "--dst-prefix=b/", "--ignore-submodules=none"}
	var dst patchBuffer
	if err := g.RunToWriterWithEnvironment(&dst, nil, append(args, base, "--")...); err != nil {
		return nil, handoffCommandError(ctx, err, "cannot generate handoff patch")
	}
	return dst.buf.Bytes(), nil
}

// ExportHandoff captures the net tracked delta. Untracked paths are reported
// to the sender only, never included in the bundle.
func ExportHandoff(ctx context.Context, root, name string) (*Handoff, []string, error) {
	g := git.NewOffline(ctx, root, nil)
	project, err := handoffProject(g)
	if err != nil {
		return nil, nil, err
	}
	head, err := g.RunCommand("rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return nil, nil, errors.New("handoff requires a local HEAD commit")
	}
	b := &Handoff{Version: 1, Project: project, Base: strings.TrimSpace(head)}
	unmerged, err := g.RunBytesWithEnvironment(nil, "ls-files", "-u", "-z")
	if err != nil || len(unmerged) > 0 {
		return nil, nil, errors.New("cannot export an unreadable or unmerged index")
	}
	// Git diff may silently omit disk changes for entries with these flags.
	var flags patchBuffer
	if err := g.RunToWriterWithEnvironment(&flags, nil, "ls-files", "-v", "-z"); err != nil {
		return nil, nil, handoffCommandError(ctx, err, "cannot inspect index flags")
	}
	for _, entry := range bytes.Split(flags.buf.Bytes(), []byte{0}) {
		if len(entry) >= 3 && (entry[0] == 'S' || entry[0] >= 'a' && entry[0] <= 'z') {
			return nil, nil, fmt.Errorf("handoff cannot export an assume-unchanged or skip-worktree entry: %q", entry[2:])
		}
	}
	omitted, err := handoffOutput(ctx, g, nil, nil, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, nil, handoffCommandError(ctx, err, "cannot enumerate omitted files")
	}
	raw, err := handoffOutput(ctx, g, nil, nil, "diff", "--raw", "-z", "--no-renames", "--no-ext-diff", "--no-textconv", "--ignore-submodules=none", b.Base, "--")
	if err != nil {
		return nil, nil, handoffCommandError(ctx, err, "cannot inspect tracked edits")
	}
	if err := checkHandoffPaths(raw); err != nil {
		return nil, nil, err
	}
	b.patch, err = handoffDiff(ctx, g, b.Base)
	if err != nil {
		return nil, nil, err
	}
	if len(b.patch) == 0 {
		return nil, nil, errors.New("no tracked changes to export")
	}
	if err := b.write(name); err != nil {
		return nil, nil, err
	}
	names := strings.Split(string(omitted), "\x00")
	return b, names[:len(names)-1], nil
}

// Inspect Git's NUL-separated raw diff, not a list of paths from the sender.
func checkHandoffPaths(raw []byte) error {
	_, err := handoffRawPaths(raw)
	return err
}

func handoffRawPaths(raw []byte) (map[string]bool, error) {
	paths := make(map[string]bool)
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
		if paths[p] || (fields[4] != "A" && fields[4] != "M" && fields[4] != "D") {
			return nil, errors.New("invalid or duplicate handoff record")
		}
		paths[p] = true
		raw = tail
	}
	return paths, nil
}

// handoffOutput bounds all Git listings without exposing their contents in errors.
func handoffOutput(ctx context.Context, g *git.Git, input io.Reader, env map[string]string, args ...string) ([]byte, error) {
	var dst patchBuffer
	if err := g.RunWithStreams(input, &dst, env, args...); err != nil {
		return nil, handoffCommandError(ctx, err, "cannot read handoff output")
	}
	return dst.buf.Bytes(), nil
}

func handoffCommandError(ctx context.Context, err error, message string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, errHandoffLimit) {
		return errHandoffLimit
	}
	return errors.New(message)
}

func handoffNumstatPaths(data []byte) (map[string]bool, error) {
	paths := make(map[string]bool)
	for len(data) > 0 {
		record, rest, ok := bytes.Cut(data, []byte{0})
		fields := bytes.SplitN(record, []byte{'\t'}, 3)
		if !ok || len(fields) != 3 || len(fields[2]) == 0 {
			return nil, errors.New("invalid handoff patch record")
		}
		for _, count := range fields[:2] {
			if string(count) == "-" {
				continue
			}
			if len(count) == 0 {
				return nil, errors.New("invalid handoff patch record")
			}
			for _, c := range count {
				if c < '0' || c > '9' {
					return nil, errors.New("invalid handoff patch record")
				}
			}
		}
		p := string(fields[2])
		if paths[p] {
			return nil, errors.New("duplicate handoff patch record")
		}
		paths[p] = true
		data = rest
	}
	return paths, nil
}

// ReadHandoff validates against an isolated index even when the caller is dirty.
func ReadHandoff(ctx context.Context, root, name string) (*Handoff, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := readBundle(f)
	if err != nil {
		return nil, err
	}
	g := git.NewOffline(ctx, root, nil)
	project, err := handoffProject(g)
	if err != nil || project != b.Project {
		return nil, errors.New("handoff belongs to a different project")
	}
	if _, err := hex.DecodeString(b.Base); err != nil || (len(b.Base) != 40 && len(b.Base) != 64) {
		return nil, errors.New("invalid handoff base")
	}
	head, err := g.RunCommand("rev-parse", "--verify", b.Base+"^{commit}")
	if err != nil || strings.TrimSpace(head) != b.Base {
		return nil, errors.New("exact handoff base commit is not available locally")
	}
	dir, err := os.MkdirTemp("", "kwt-handoff-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	objects, err := g.RunCommand("rev-parse", "--git-path", "objects")
	if err != nil {
		return nil, err
	}
	objects = strings.TrimSuffix(objects, "\n")
	if !filepath.IsAbs(objects) {
		objects = filepath.Join(root, objects)
	}
	private := filepath.Join(dir, "objects")
	if err := os.Mkdir(private, 0700); err != nil {
		return nil, err
	}
	env := map[string]string{"GIT_INDEX_FILE": filepath.Join(dir, "index"), "GIT_OBJECT_DIRECTORY": private, "GIT_ALTERNATE_OBJECT_DIRECTORIES": quoteAlternate(objects)}
	if _, err := g.RunBytesWithEnvironment(env, "-c", "core.hooksPath="+filepath.Join(dir, "no-hooks"), "read-tree", b.Base); err != nil {
		return nil, errors.New("cannot read handoff base locally")
	}
	args := []string{"-c", "core.hooksPath=" + filepath.Join(dir, "no-hooks"), "apply", "--whitespace=nowarn", "--cached", "--check", "--numstat", "-z"}
	stats, err := handoffOutput(ctx, g, bytes.NewReader(b.patch), env, args...)
	if err != nil {
		return nil, handoffCommandError(ctx, err, "handoff patch cannot be applied cleanly")
	}
	declared, err := handoffNumstatPaths(stats)
	if err != nil {
		return nil, err
	}
	if err := b.apply(g, env, "--cached"); err != nil {
		return nil, err
	}
	raw, err := handoffOutput(ctx, g, nil, env, "diff-index", "--cached", "--raw", "-z", "--no-renames", b.Base, "--")
	if err != nil {
		return nil, handoffCommandError(ctx, err, "cannot inspect handoff edits")
	}
	actual, err := handoffRawPaths(raw)
	if err != nil {
		return nil, err
	}
	if len(declared) != len(actual) {
		return nil, errors.New("handoff patch records do not match verified edits")
	}
	for p := range declared {
		if !actual[p] {
			return nil, errors.New("handoff patch records do not match verified edits")
		}
	}

	return b, nil
}

func (b *Handoff) apply(g *git.Git, env map[string]string, extra ...string) error {
	args := append([]string{"apply", "--whitespace=nowarn"}, extra...)
	if env != nil {
		// Git still invokes post-index-change for writes to a private index.
		args = append([]string{"-c", "core.hooksPath=" + filepath.Join(filepath.Dir(env["GIT_INDEX_FILE"]), "no-hooks")}, args...)
	}
	if err := g.RunWithStreams(bytes.NewReader(b.patch), io.Discard, env, args...); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return errContext(err)
		}
		return errors.New("handoff patch cannot be applied cleanly")
	}
	return nil
}

func errContext(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	return context.Canceled
}

// Apply writes unstaged changes only after the caller verifies the checkout.
func (b *Handoff) Apply(ctx context.Context, dir string) error {
	return b.apply(git.NewOffline(ctx, dir, nil), nil)
}
