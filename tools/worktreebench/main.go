package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
)

func parseFlags(args []string) (benchConfig, error) {
	var c benchConfig
	fs := flag.NewFlagSet("worktreebench", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.StringVar(&c.Out, "out", "", "output directory")
	fs.StringVar(&c.Tmp, "tmp", "", "temporary directory")
	fs.Uint64Var(&c.Seed, "seed", 1, "fixture seed")
	fs.IntVar(&c.Files, "files", 100, "tracked file count")
	fs.IntVar(&c.IgnoredFiles, "ignored-files", 256, "dependency file count")
	fs.IntVar(&c.IgnoredMB, "ignored-mb", 8, "dependency size in MiB")
	fs.IntVar(&c.Rounds, "rounds", 3, "number of rounds")
	concurrency := fs.String("concurrency", "1,2,4", "worker counts (1–256)")
	targets := fs.String("targets", "git,kwt-shared-create,kwt-shared-warm", "benchmark targets")
	if err := fs.Parse(args); err != nil {
		return c, err
	}
	if fs.NArg() != 0 {
		return c, fmt.Errorf("unexpected arguments")
	}
	for _, value := range strings.Split(*concurrency, ",") {
		n, err := strconv.Atoi(value)
		if err != nil {
			return c, fmt.Errorf("invalid concurrency %q", value)
		}
		c.Concurrency = append(c.Concurrency, n)
	}
	c.Targets = strings.Split(*targets, ",")
	if err := c.validate(); err != nil {
		return c, err
	}
	return c, nil
}
func main() {
	if os.Getenv("WORKTREEBENCH_CHILD") == "1" {
		if len(os.Args) != 2 {
			os.Exit(1)
		}
		data, err := os.ReadFile(os.Args[1])
		if err != nil {
			os.Exit(1)
		}
		var manifest []manifestEntry
		if json.Unmarshal(data, &manifest) != nil || checkChild(".", manifest, os.Getenv("WORKTREEBENCH_RUN_ID")) != nil {
			os.Exit(1)
		}
		return
	}
	cfg, err := parseFlags(os.Args[1:])
	if flagsFailed(err) {
		return
	}
	if err := run(cfg); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// run cancels the benchmark on an interrupt or a termination request, so
// finished rounds are still written.
func run(cfg benchConfig) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	result, err := benchmark(ctx, cfg, os.Stdout)
	if result.RetainedRoot != "" {
		fmt.Fprintf(os.Stderr, "Synthetic benchmark root retained: %s\n", result.RetainedRoot)
	}
	return err
}

// flagsFailed prints parse errors and treats the standard help request as success.
func flagsFailed(err error) bool {
	if err == flag.ErrHelp {
		return true
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	return false
}
