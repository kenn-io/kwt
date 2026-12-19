package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/shirou/gopsutil/v4/disk"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

type benchConfig struct {
	command      func(context.Context, string, string) error
	Out          string   `json:"-"`
	Tmp          string   `json:"-"`
	Seed         uint64   `json:"seed"`
	Files        int      `json:"files"`
	IgnoredMB    int      `json:"ignored_mb"`
	IgnoredFiles int      `json:"ignored_files"`
	Rounds       int      `json:"rounds"`
	Concurrency  []int    `json:"concurrency"`
	Targets      []string `json:"targets"`
}
type benchResult struct {
	Version      int               `json:"version"`
	Config       benchConfig       `json:"config"`
	Environment  map[string]string `json:"environment"`
	Commit       string            `json:"commit"`
	Manifest     []manifestEntry   `json:"manifest"`
	Samples      []sample          `json:"samples"`
	Groups       []groupMetrics    `json:"groups"`
	Summary      []summary         `json:"summary"`
	RetainedRoot string            `json:"retained_root,omitempty"`
	Error        string            `json:"error,omitempty"`
}

func (c benchConfig) validate() error {
	if c.Out == "" || c.Rounds < 1 || c.Files < 0 || c.IgnoredMB < 0 || c.IgnoredMB > int(^uint(0)>>1)/(1024*1024) || c.IgnoredFiles < 1 || len(c.Targets) == 0 || len(c.Concurrency) == 0 {
		return errors.New("invalid benchmark configuration")
	}
	seenN := map[int]bool{}
	for _, n := range c.Concurrency {
		if n < 1 || n > 256 || seenN[n] {
			return errors.New("concurrency must be between 1 and 256 and unique")
		}
		seenN[n] = true
	}
	seen := map[string]bool{}
	for _, v := range c.Targets {
		if !targetNames[v] || seen[v] {
			return fmt.Errorf("unknown or duplicate target %q", v)
		}
		seen[v] = true
	}
	return nil
}
func benchmark(ctx context.Context, c benchConfig, out io.Writer, inProcess bool) (result benchResult, runErr error) {
	result = benchResult{Version: 1, Config: c, Environment: map[string]string{"os": runtime.GOOS, "arch": runtime.GOARCH, "go": runtime.Version(), "page_cache": "not flushed"}, Samples: []sample{}, Groups: []groupMetrics{}}
	if err := c.validate(); err != nil {
		return result, err
	}
	file, err := createResultFile(c.Out)
	if err != nil {
		return result, err
	}
	defer func() {
		result.Summary = summarize(result.Samples, result.Groups)
		if runErr != nil {
			result.Error = runErr.Error()
		}
		if err := writeResultFile(file, result); err != nil {
			runErr = errors.Join(runErr, err)
		}
		fmt.Fprintf(out, "OS=%s/%s filesystem=%s Git=%s; page cache not flushed\n", result.Environment["os"], result.Environment["arch"], result.Environment["filesystem"], result.Environment["git"])
		for _, row := range result.Summary {
			printSummary(out, row)
		}
	}()
	root, err := os.MkdirTemp(c.Tmp, "worktreebench-")
	if err != nil {
		return result, err
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return result, err
	}
	keep := true
	defer func() {
		if keep {
			result.RetainedRoot = root
		} else if err := os.RemoveAll(root); err != nil {
			result.RetainedRoot = root
			runErr = err
		}
	}()
	if parts, e := disk.Partitions(false); e == nil {
		best := 0
		for _, p := range parts {
			mount := filepath.Clean(p.Mountpoint)
			rel, e := filepath.Rel(mount, root)
			if e == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && len(mount) > best {
				result.Environment["filesystem"] = p.Fstype
				best = len(mount)
			}
		}
	}
	failed := false
	for index, n := range c.Concurrency {
		failedFixtures := map[string]bool{}
		fixtures := map[string]fixture{}
		for _, name := range c.Targets {
			f, e := makeFixtureWithCount(ctx, filepath.Join(root, fmt.Sprintf("%d-%s", n, name)), c.Seed, c.Files, c.IgnoredMB*1024*1024, c.IgnoredFiles)
			if e != nil {
				return result, e
			}
			fixtures[name] = f
			if result.Commit == "" {
				result.Commit = f.Commit
				result.Manifest = f.Manifest
				result.Environment["git"], _ = runGit(ctx, f, "--version")
			}
		}
		for round := 0; round < c.Rounds; round++ {
			for _, name := range rotate(c.Targets, round+index) {
				if failedFixtures[name] {
					continue
				}
				f := fixtures[name]
				t, e := newTarget(ctx, name, f)
				if e != nil {
					return result, e
				}
				t.round = round
				command := func(ctx context.Context, path, id string) error {
					if c.command != nil {
						return c.command(ctx, path, id)
					}
					if inProcess {
						return checkChild(path, f.Manifest, id)
					}
					exe, e := os.Executable()
					if e != nil {
						return e
					}
					cmd := exec.CommandContext(ctx, exe, filepath.Join(f.Root, "manifest.json"))
					cmd.Dir = path
					cmd.Env = fixtureEnv(f, true, id)
					return cmd.Run()
				}
				samples, g, e := runGroup(ctx, t, n, time.Now, command)
				class := "reuse"
				if round == 0 {
					class = "first"
				}
				g.Class = class
				for i := range samples {
					samples[i].Class = class
				}
				result.Samples = append(result.Samples, samples...)
				if g.Target != "" {
					result.Groups = append(result.Groups, g)
				}
				if e != nil {
					return result, e
				}
				if g.Failed {
					failed = true
					failedFixtures[name] = true
				}
			}
		}
		for name, f := range fixtures {
			if failedFixtures[name] {
				continue
			}
			if err := os.RemoveAll(f.Root); err != nil {
				return result, err
			}
		}
	}
	if failed {
		return result, errors.New("benchmark failed or left artifacts; comparison may be incomplete")
	}
	keep = false
	return result, nil
}

// createResultFile reserves samples.json exclusively so a previous run's
// results are never truncated, even by a concurrent benchmark.
func createResultFile(dir string) (*os.File, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	return os.OpenFile(filepath.Join(dir, "samples.json"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
}

func writeResultFile(file *os.File, result benchResult) error {
	data, err := json.MarshalIndent(result, "", "  ")
	if err == nil {
		_, err = file.Write(append(data, '\n'))
	}
	return errors.Join(err, file.Close())
}

func printSummary(out io.Writer, row summary) {
	fmt.Fprintf(out, "%s %d %s %s: n=%d failures=%d", row.Target, row.Concurrency, row.Class, row.Metric, row.N, row.Failures)
	if row.N > 0 {
		fmt.Fprintf(out, " median=%d range=%d–%d", row.Median, row.Min, row.Max)
	}
	fmt.Fprintln(out)
}
