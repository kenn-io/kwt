package git

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	gitcmd "go.kenn.io/kit/git/cmd"
	managed "go.kenn.io/kit/git/managed"
)

// passThroughFilter replaces a smudge filter while clean is required, because
// Git treats a missing smudge command as a failure then.
const passThroughFilter = "cat"

// refusingCleanFilter returns a clean command for a filter that is off. It
// passes content that matches the index, so status, reset, and switch work, and
// refuses other content, which Git would otherwise store without the filter.
func refusingCleanFilter(driver string) string {
	off := func(variable, value string) string {
		return "-c " + shellSingleQuote("filter."+driver+"."+variable+"="+value)
	}
	message := "kwt: the " + driver + " filter is off in this checkout, so this file would be stored without it. " +
		"Review the checkout, then turn the filter on with kwt open, or in a pull request import with: " +
		"git config --worktree --remove-section filter." + driver
	command := `f() { oid=$(git ` + off("clean", "") + " " + off("process", "") + " " + off("required", "false") +
		` hash-object --stdin --path="$1") && [ "$oid" = "$(git rev-parse --verify --quiet ":0:$1")" ] && ` +
		`git cat-file blob "$oid" && return 0; ` +
		`echo ` + shellSingleQuote(message) + ` >&2; return 1; }; f `
	// Git expands percent signs in filter commands.
	return strings.ReplaceAll(command, "%", "%%") + "%f"
}

func shellSingleQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

// RefuseUnfilteredChanges completes Kit's checkout isolation. Kit turns filters
// off, and Git then stores changed files as they are, so files that a filter
// encrypts would be committed as plain text. Filters with a process command,
// such as Git LFS, stay plainly off: Git ignores clean for them, so requiring
// it would also fail for unchanged files.
func RefuseUnfilteredChanges(ctx context.Context, runner gitcmd.Runner, path string) error {
	entries, err := isolatedConfig(ctx, runner, path)
	if err != nil {
		return err
	}
	for _, driver := range heldFilters(entries) {
		usesProcess, err := configuresProcess(ctx, runner, path, driver, entries)
		if err != nil {
			return fmt.Errorf("inspect the %s filter: %w", driver, err)
		}
		if usesProcess {
			continue
		}
		for _, entry := range [][2]string{
			{"smudge", passThroughFilter},
			{"clean", refusingCleanFilter(driver)},
			{"required", "true"},
		} {
			if _, err := runner.Output(ctx, path, "config", "--worktree", "filter."+driver+"."+entry[0], entry[1]); err != nil {
				return fmt.Errorf("protect files that use the %s filter: %w", driver, err)
			}
		}
	}
	return nil
}

// RestoreReviewedCheckout turns the repository's hooks and filters back on in a
// checkout that kwt created with them off, and converts unchanged files that
// skipped a filter. Other checkouts are left alone. A failed conversion is
// reported after everything else is restored, so a second call succeeds.
func RestoreReviewedCheckout(ctx context.Context, path string, protectedNames []string) error {
	execution, err := NewForInventory(ctx, path, protectedNames).WorktreeExecution(nil, nil)
	if err != nil {
		return err
	}
	runner := execution.Runner
	runner.TerminalPrompt = false
	entries, err := isolatedConfig(ctx, runner, path)
	if err != nil || len(entries) == 0 {
		return err
	}
	drivers := heldFilters(entries)
	files, err := unconvertedFiles(ctx, runner, path, drivers)
	if err != nil {
		return fmt.Errorf("find files that skipped a filter: %w", err)
	}
	for _, entry := range entries {
		if driver, _ := filterEntry(entry.Key); !slices.Contains(drivers, driver) || !isHeldFilterEntry(entry) {
			continue
		}
		if _, err := runner.Output(ctx, path, "config", "--worktree", "--unset-all", entry.Key); err != nil {
			return fmt.Errorf("turn on filters: %w", err)
		}
	}
	if err := managed.RestoreTrustedCheckout(ctx, managed.RestoreTrustedCheckoutOptions{Path: path, Runner: runner}); err != nil {
		return fmt.Errorf("turn on hooks and filters: %w", err)
	}
	return convertFiles(ctx, runner, path, drivers, files)
}

// configuresProcess reports whether the filter has a process command apart from
// the empty one in the worktree's own configuration, which it removes when the
// filter has none.
func configuresProcess(ctx context.Context, runner gitcmd.Runner, path, driver string, entries []gitcmd.Config) (bool, error) {
	key := "filter." + driver + ".process"
	output, err := runner.Output(ctx, path, "config", "--null", "--includes", "--get-all", key)
	if err != nil && !gitcmd.IsExitCode(err, 1) {
		return false, err
	}
	for value := range strings.SplitSeq(string(output), "\x00") {
		if value != "" {
			return true, nil
		}
	}
	if !slices.Contains(entries, gitcmd.Config{Key: key, Value: ""}) {
		return false, nil
	}
	_, err = runner.Output(ctx, path, "config", "--worktree", "--unset-all", key)
	return false, err
}

// isolatedConfig returns the worktree's own Git configuration, or nothing when
// kwt did not turn hooks off there.
func isolatedConfig(ctx context.Context, runner gitcmd.Runner, path string) ([]gitcmd.Config, error) {
	enabled, err := runner.Output(ctx, path, "config", "--local", "--type=bool", "--get", "extensions.worktreeConfig")
	if gitcmd.IsExitCode(err, 1) || err == nil && strings.TrimSpace(string(enabled)) != "true" {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	output, err := runner.Output(ctx, path, "config", "--worktree", "--null", "--list")
	if err != nil {
		return nil, err
	}
	var entries []gitcmd.Config
	isolated := false
	for field := range bytes.SplitSeq(output, []byte{0}) {
		if len(field) == 0 {
			continue
		}
		key, value, _ := strings.Cut(string(field), "\n")
		entries = append(entries, gitcmd.Config{Key: key, Value: value})
		if key == "core.hookspath" && strings.HasSuffix(filepath.ToSlash(value), "/kit-managed/empty-hooks") {
			isolated = true
		}
	}
	if !isolated {
		return nil, nil
	}
	return entries, nil
}

// heldFilters names the filters that the checkout keeps off.
func heldFilters(entries []gitcmd.Config) []string {
	var drivers []string
	for _, entry := range entries {
		driver, variable := filterEntry(entry.Key)
		if variable == "clean" && (entry.Value == "" || entry.Value == refusingCleanFilter(driver)) && !slices.Contains(drivers, driver) {
			drivers = append(drivers, driver)
		}
	}
	return drivers
}

// isHeldFilterEntry reports whether RefuseUnfilteredChanges wrote the entry.
func isHeldFilterEntry(entry gitcmd.Config) bool {
	driver, variable := filterEntry(entry.Key)
	switch variable {
	case "clean":
		return entry.Value == refusingCleanFilter(driver)
	case "smudge":
		return entry.Value == passThroughFilter
	case "required":
		return entry.Value == "true"
	}
	return false
}

func filterEntry(key string) (driver, variable string) {
	rest, ok := strings.CutPrefix(key, "filter.")
	dot := strings.LastIndexByte(rest, '.')
	if !ok || dot <= 0 {
		return "", ""
	}
	return rest[:dot], rest[dot+1:]
}

// withoutFilters makes the drivers pass content through for one command.
func withoutFilters(runner gitcmd.Runner, drivers []string) gitcmd.Runner {
	for _, driver := range drivers {
		for _, variable := range []string{"clean", "smudge", "process"} {
			runner = runner.WithConfig("filter."+driver+"."+variable, "")
		}
		runner = runner.WithConfig("filter."+driver+".required", "false")
	}
	return runner
}

// unconvertedFiles lists unchanged tracked files that one of the drivers should
// have converted at checkout.
func unconvertedFiles(ctx context.Context, runner gitcmd.Runner, path string, drivers []string) ([]string, error) {
	if len(drivers) == 0 {
		return nil, nil
	}
	index, err := runner.Output(ctx, path, "ls-files", "--stage", "-z")
	if err != nil {
		return nil, err
	}
	oids := map[string]string{}
	var names bytes.Buffer
	for record := range strings.SplitSeq(string(index), "\x00") {
		meta, name, found := strings.Cut(record, "\t")
		fields := strings.Fields(meta)
		if !found || len(fields) != 3 || !strings.HasPrefix(fields[0], "100") || fields[2] != "0" {
			continue
		}
		oids[name] = fields[1]
		names.WriteString(name + "\x00")
	}
	attributes, _, err := runner.Run(ctx, path, &names, "check-attr", "--stdin", "-z", "filter")
	if err != nil {
		return nil, err
	}
	var candidates []string
	fields := strings.Split(string(attributes), "\x00")
	for i := 0; i+2 < len(fields); i += 3 {
		if !slices.Contains(drivers, fields[i+2]) {
			continue
		}
		if info, err := os.Lstat(filepath.Join(path, filepath.FromSlash(fields[i]))); err == nil && info.Mode().IsRegular() {
			candidates = append(candidates, fields[i])
		}
	}
	plain := withoutFilters(runner, drivers)
	var files []string
	for batch := range slices.Chunk(candidates, 100) {
		output, err := plain.Output(ctx, path, append([]string{"hash-object", "--"}, batch...)...)
		if err != nil {
			return nil, err
		}
		for i, oid := range strings.Fields(string(output)) {
			if i < len(batch) && oids[batch[i]] == oid {
				files = append(files, batch[i])
			}
		}
	}
	return files, nil
}

// convertFiles checks the files out again through their filters. Git skips
// files whose recorded time matches, so it changes the time first. If a filter
// fails, files that Git already removed return in their stored form.
func convertFiles(ctx context.Context, runner gitcmd.Runner, path string, drivers, files []string) error {
	if len(files) == 0 {
		return nil
	}
	var names bytes.Buffer
	for _, name := range files {
		full := filepath.Join(path, filepath.FromSlash(name))
		info, err := os.Lstat(full)
		if err != nil {
			return err
		}
		changed := info.ModTime().Add(-time.Hour)
		if err := os.Chtimes(full, changed, changed); err != nil {
			return err
		}
		names.WriteString(name + "\x00")
	}
	checkout := func(ctx context.Context, runner gitcmd.Runner, names *bytes.Buffer) error {
		_, _, err := runner.Run(ctx, path, names, "checkout-index", "--force", "--index", "-z", "--stdin")
		return err
	}
	err := checkout(ctx, runner, &names)
	if err == nil {
		return nil
	}
	var missing bytes.Buffer
	for _, name := range files {
		if _, statErr := os.Lstat(filepath.Join(path, filepath.FromSlash(name))); os.IsNotExist(statErr) {
			missing.WriteString(name + "\x00")
		}
	}
	if missing.Len() > 0 {
		// The files must return even if the caller canceled the filter.
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if restoreErr := checkout(cleanupCtx, withoutFilters(runner, drivers), &missing); restoreErr != nil {
			return fmt.Errorf("filters are on, but some files are missing; run git checkout -- . in %s: %w", path, restoreErr)
		}
	}
	return fmt.Errorf("filters are on, but some files still have their stored contents: %w", err)
}
