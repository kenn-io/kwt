package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
)

func parseFlags(args []string) (benchConfig, error) {
	var c benchConfig
	fs := flag.NewFlagSet("worktreebench", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&c.Out, "out", "", "output directory")
	fs.StringVar(&c.Tmp, "tmp", "", "temporary directory")
	fs.Uint64Var(&c.Seed, "seed", 1, "fixture seed")
	fs.IntVar(&c.Files, "files", 100, "tracked file count")
	fs.IntVar(&c.IgnoredFiles, "ignored-files", 256, "dependency file count")
	fs.IntVar(&c.IgnoredMB, "ignored-mb", 8, "dependency size in MiB")
	fs.IntVar(&c.Rounds, "rounds", 3, "number of rounds")
	concurrency := fs.String("concurrency", "1,2,4", "worker counts")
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
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	result, err := benchmark(ctx, cfg, os.Stdout, false)
	if result.RetainedRoot != "" {
		fmt.Fprintf(os.Stderr, "Synthetic benchmark root retained: %s\n", result.RetainedRoot)
	}
	if err != nil {
		if result.Error != "" {
			fmt.Fprintln(os.Stderr, result.Error)
		} else {
			fmt.Fprintln(os.Stderr, "benchmark failed; see samples.json")
		}
		os.Exit(1)
	}
}
