package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

type manifestEntry struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Bytes  int64  `json:"bytes"`
}
type fixture struct {
	Root     string
	Repo     string
	Commit   string
	Manifest []manifestEntry
}

func fixtureEnv(f fixture, child bool, runID string) []string {
	env := []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + filepath.Join(f.Root, "home"),
		"TMPDIR=" + filepath.Join(f.Root, "tmp"), "TMP=" + filepath.Join(f.Root, "tmp"),
		"KWT_HOME=" + filepath.Join(f.Root, "kwt"), "GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + filepath.Join(f.Root, "gitconfig"),
		"GIT_CEILING_DIRECTORIES=" + f.Root, "GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=worktreebench", "GIT_AUTHOR_EMAIL=bench@example.invalid",
		"GIT_COMMITTER_NAME=worktreebench", "GIT_COMMITTER_EMAIL=bench@example.invalid",
		"GIT_AUTHOR_DATE=2000-01-01T00:00:00Z", "GIT_COMMITTER_DATE=2000-01-01T00:00:00Z", "TZ=UTC",
	}
	if child {
		env = append(env, "WORKTREEBENCH_CHILD=1", "WORKTREEBENCH_RUN_ID="+runID)
	}
	return env
}

func runGit(ctx context.Context, f fixture, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = f.Repo
	cmd.Env = fixtureEnv(f, false, "")
	output, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(string(output)))
	}
	return strings.TrimSpace(string(output)), nil
}

func makeFixture(ctx context.Context, root string, seed uint64, files int, dependencyBytes int) (fixture, error) {
	return makeFixtureWithCount(ctx, root, seed, files, dependencyBytes, 0)
}

func makeFixtureWithCount(ctx context.Context, root string, seed uint64, files, dependencyBytes, dependencyFiles int) (fixture, error) {
	f := fixture{Root: root, Repo: filepath.Join(root, "repo")}
	if files < 0 || dependencyBytes < 0 || dependencyFiles < 0 {
		return f, fmt.Errorf("negative fixture size")
	}
	for _, dir := range []string{f.Repo, filepath.Join(root, "home"), filepath.Join(root, "kwt"), filepath.Join(root, "tmp")} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return f, err
		}
	}
	config := "[user]\n name = worktreebench\n email = bench@example.invalid\n[commit]\n gpgsign = false\n[core]\n autocrlf = false\n[init]\n defaultBranch = main\n"
	if err := os.WriteFile(filepath.Join(root, "gitconfig"), []byte(config), 0600); err != nil {
		return f, err
	}
	rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	write := func(path string, data []byte) error {
		full := filepath.Join(f.Repo, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(full), 0700); err != nil {
			return err
		}
		if err := os.WriteFile(full, data, 0600); err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		f.Manifest = append(f.Manifest, manifestEntry{Path: path, SHA256: hex.EncodeToString(sum[:]), Bytes: int64(len(data))})
		return nil
	}
	if err := write(".gitignore", []byte("/deps/\n")); err != nil {
		return f, err
	}
	if err := write("bench/sentinel.txt", []byte("source")); err != nil {
		return f, err
	}
	for i := 0; i < files; i++ {
		data := make([]byte, 256)
		for j := range data {
			data[j] = byte(rng.Uint64())
		}
		if err := write(fmt.Sprintf("source/%06d.dat", i), data); err != nil {
			return f, err
		}
	}
	// Split the configured size across a tree of files to model dependency copying.
	if dependencyFiles == 0 {
		dependencyFiles = min(128, max(1, dependencyBytes))
	}
	for i := 0; i < dependencyFiles; i++ {
		size := dependencyBytes / dependencyFiles
		if i < dependencyBytes%dependencyFiles {
			size++
		}
		data := make([]byte, size)
		for j := range data {
			data[j] = byte(rng.Uint64())
		}
		if err := write(fmt.Sprintf("deps/%03d/data-%06d.bin", i/32, i), data); err != nil {
			return f, err
		}
	}

	for _, args := range [][]string{{"init", "-q"}, {"add", "--all"}, {"commit", "-q", "-m", "synthetic fixture"}} {
		if _, err := runGit(ctx, f, args...); err != nil {
			return f, err
		}
	}
	var err error
	f.Commit, err = runGit(ctx, f, "rev-parse", "HEAD")
	if err != nil {
		return f, err
	}
	manifest, err := json.MarshalIndent(f.Manifest, "", "  ")
	if err != nil {
		return f, err
	}
	if err = os.WriteFile(filepath.Join(root, "manifest.json"), manifest, 0600); err != nil {
		return f, err
	}
	return f, nil
}
