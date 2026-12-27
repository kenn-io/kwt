package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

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
	unfiltered := "git"
	for _, entry := range []string{"clean=", "smudge=", "process=", "required=false"} {
		unfiltered += " -c " + shellSingleQuote("filter."+driver+"."+entry)
	}
	message := "kwt: the " + driver + " filter is off in this checkout, so this file would be stored without it. " +
		"Review the checkout, then turn the filter on with kwt open. In a pull request import, move your changed files away, run " +
		"git config --worktree --remove-section filter." + driver +
		", delete the files that use the filter, restore them with git -c filter." + driver +
		".required=true checkout -- <file>, and add your changes again."
	// Git converts line endings and encodings after this command, so it must
	// return the file as it is in the checkout, not as it is stored.
	command := `f() { oid=$(` + unfiltered +
		` hash-object --stdin --path="$1") && [ "$oid" = "$(git rev-parse --verify --quiet ":0:$1")" ] && ` +
		unfiltered + ` cat-file --filters ":0:$1" && return 0; ` +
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
// it would also fail for unchanged files. A filter without a clean command
// stores files as they are, so it needs no protection.
func RefuseUnfilteredChanges(ctx context.Context, runner gitcmd.Runner, path string) error {
	entries, err := isolatedConfig(ctx, runner, path)
	if err != nil {
		return err
	}
	for _, driver := range heldFilters(entries) {
		process, err := inheritedValues(ctx, runner, path, "filter."+driver+".process", entries)
		if err != nil {
			return fmt.Errorf("inspect the %s filter: %w", driver, err)
		}
		clean, err := inheritedValues(ctx, runner, path, "filter."+driver+".clean", entries)
		if err != nil {
			return fmt.Errorf("inspect the %s filter: %w", driver, err)
		}
		// Git ignores clean as soon as process is set, even to nothing.
		if len(process) > 0 || len(clean) == 0 || clean[len(clean)-1] == "" {
			continue
		}
		if _, err := runner.Output(ctx, path, "config", "--worktree", "--unset-all", "filter."+driver+".process"); err != nil && !gitcmd.IsExitCode(err, 5) {
			return fmt.Errorf("protect files that use the %s filter: %w", driver, err)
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
	runner, err = reportFailures(ctx, runner, path, drivers)
	if err != nil {
		return err
	}
	return convertFiles(ctx, runner, path, files)
}

// reportFailures makes a failed checkout filter an error. For a filter that is
// not required, Git keeps the stored contents and reports success. A filter
// without a checkout command would always fail then, so it stays as it is.
func reportFailures(ctx context.Context, runner gitcmd.Runner, path string, drivers []string) (gitcmd.Runner, error) {
	required := runner
	for _, driver := range drivers {
		for _, variable := range []string{"smudge", "process"} {
			command, err := runner.Output(ctx, path, "config", "--includes", "--get", "filter."+driver+"."+variable)
			if err != nil && !gitcmd.IsExitCode(err, 1) {
				return runner, fmt.Errorf("inspect the %s filter: %w", driver, err)
			}
			if strings.TrimSpace(string(command)) != "" {
				required = required.WithConfig("filter."+driver+".required", "true")
				break
			}
		}
	}
	return required, nil
}

// IsUnreviewedCheckout reports whether kwt created the checkout with hooks and
// filters off and nobody has opened it since. The checkout itself records that,
// so it stays true after a move.
func IsUnreviewedCheckout(ctx context.Context, path string) (bool, error) {
	execution, err := NewForInventory(ctx, path, nil).WorktreeExecution(nil, nil)
	if err != nil {
		return false, err
	}
	entries, err := isolatedConfig(ctx, execution.Runner, path)
	return len(entries) > 0, err
}

// inheritedValues returns the values that the checkout would have for key
// without its own configuration, which Git lists last.
func inheritedValues(ctx context.Context, runner gitcmd.Runner, path, key string, own []gitcmd.Config) ([]string, error) {
	output, err := runner.Output(ctx, path, "config", "--null", "--includes", "--get-all", key)
	if err != nil && !gitcmd.IsExitCode(err, 1) {
		return nil, err
	}
	values := strings.Split(string(output), "\x00")
	values = values[:len(values)-1]
	for _, entry := range own {
		if entry.Key == key && len(values) > 0 {
			values = values[:len(values)-1]
		}
	}
	return values, nil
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

// unconvertedFile is a tracked file that still has its stored contents, as it was
// when kwt looked at it.
type unconvertedFile struct {
	name       string
	info       os.FileInfo
	executable bool // in the index
}

// unconvertedFiles lists unchanged tracked files that one of the drivers should
// have converted at checkout.
func unconvertedFiles(ctx context.Context, runner gitcmd.Runner, path string, drivers []string) ([]unconvertedFile, error) {
	if len(drivers) == 0 {
		return nil, nil
	}
	index, err := runner.Output(ctx, path, "ls-files", "--stage", "-z")
	if err != nil {
		return nil, err
	}
	oids, executable := map[string]string{}, map[string]bool{}
	var names bytes.Buffer
	for record := range strings.SplitSeq(string(index), "\x00") {
		meta, name, found := strings.Cut(record, "\t")
		fields := strings.Fields(meta)
		if !found || len(fields) != 3 || !strings.HasPrefix(fields[0], "100") || fields[2] != "0" {
			continue
		}
		oids[name] = fields[1]
		executable[name] = fields[0] == "100755"
		names.WriteString(name + "\x00")
	}
	attributes, _, err := runner.Run(ctx, path, &names, "check-attr", "--stdin", "-z", "filter")
	if err != nil {
		return nil, err
	}
	var candidates []unconvertedFile
	fields := strings.Split(string(attributes), "\x00")
	for i := 0; i+2 < len(fields); i += 3 {
		if !slices.Contains(drivers, fields[i+2]) {
			continue
		}
		if info, err := os.Lstat(filepath.Join(path, filepath.FromSlash(fields[i]))); err == nil && info.Mode().IsRegular() {
			candidates = append(candidates, unconvertedFile{fields[i], info, executable[fields[i]]})
		}
	}
	plain := withoutFilters(runner, drivers)
	var files []unconvertedFile
	for batch := range slices.Chunk(candidates, 100) {
		args := []string{"hash-object", "--"}
		for _, file := range batch {
			args = append(args, file.name)
		}
		output, err := plain.Output(ctx, path, args...)
		if err != nil {
			return nil, err
		}
		for i, oid := range strings.Fields(string(output)) {
			if i < len(batch) && oids[batch[i].name] == oid {
				files = append(files, batch[i])
			}
		}
	}
	return files, nil
}

// convertFiles deletes the files and lets Git check them out again through their
// filters. Git writes only filtered contents and never replaces a file that
// exists, so a file that is saved during the conversion keeps its new contents.
// If a filter fails, files stay missing, which git status shows.
func convertFiles(ctx context.Context, runner gitcmd.Runner, path string, files []unconvertedFile) error {
	if len(files) == 0 {
		return nil
	}
	// The caller holds the repository lock, and a hook that runs kwt would wait
	// for it.
	runner = runner.WithConfig("core.hooksPath", os.DevNull)
	// Root does not follow a symbolic link that leads out of the checkout.
	root, err := os.OpenRoot(path)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	tracksExecutable, err := runner.Output(ctx, path, "config", "--type=bool", "--default=true", "--get", "core.fileMode")
	if err != nil {
		return err
	}
	// Git wrote this file together with the others, and nobody has a reason to
	// change its permissions.
	untouched, err := root.Lstat(".git")
	if err != nil {
		return err
	}
	var failure error
	var deleted, unconverted []string
	var names bytes.Buffer
	for _, file := range files {
		current, err := root.Lstat(filepath.FromSlash(file.name))
		if err != nil || !os.SameFile(file.info, current) || !current.ModTime().Equal(file.info.ModTime()) || current.Size() != file.info.Size() {
			continue
		}
		// Git would write a file that others may read, or drop the executable bit.
		private := untouched.Mode()&0o444&^current.Mode() != 0
		if private || strings.TrimSpace(string(tracksExecutable)) == "true" && file.executable != (current.Mode()&0o100 != 0) {
			failure = errors.Join(failure, fmt.Errorf("the permissions of %s were changed, and restoring the file resets them", file.name))
			unconverted = append(unconverted, file.name)
			continue
		}
		if err := root.Remove(filepath.FromSlash(file.name)); err != nil {
			failure = errors.Join(failure, err)
			unconverted = append(unconverted, file.name)
			continue
		}
		deleted = append(deleted, file.name)
		names.WriteString(file.name + "\x00")
	}
	_, _, err = runner.Run(ctx, path, &names, "checkout-index", "--ignore-skip-worktree-bits", "-z", "--stdin")
	failure = errors.Join(failure, err)
	present := map[string]bool{}
	for _, name := range deleted {
		if _, err := root.Lstat(filepath.FromSlash(name)); err != nil {
			unconverted = append(unconverted, name)
		} else {
			present[name] = true
		}
	}
	failure = errors.Join(failure, refreshConverted(ctx, runner, path, present))
	if len(unconverted) > 0 {
		slices.Sort(unconverted)
		// The filters are on now, so no later command can tell which files need
		// this. A small screen can cut off the end, so the names come after the
		// advice. Without required, Git ignores a filter that still fails.
		return fmt.Errorf("filters are on, but kwt did not convert %d of the files, so they can be missing; "+
			"fix the cause, then for each one delete it if it is still there and run git -c filter.<name>.required=true checkout --ignore-skip-worktree-bits -- <file>: %s: %w",
			len(unconverted), strings.Join(unconverted, ", "), failure)
	}
	if failure != nil {
		return fmt.Errorf("filters are on, but Git reported a problem while it converted files: %w", failure)
	}
	return nil
}

// refreshConverted makes Git compare the converted files with the index again.
// Git takes a file whose size changed for a modified one without reading it, so
// their index entries are written anew, without a size. Git does not compare
// files marked skip-worktree or assume-unchanged, and the mark would be lost.
func refreshConverted(ctx context.Context, runner gitcmd.Runner, path string, converted map[string]bool) error {
	// A canceled conversion has converted files as well.
	uncanceled := context.WithoutCancel(ctx)
	index, err := runner.Output(uncanceled, path, "ls-files", "-v", "--stage", "-z")
	if err != nil {
		return err
	}
	var entries bytes.Buffer
	for record := range strings.SplitSeq(string(index), "\x00") {
		record, unmarked := strings.CutPrefix(record, "H ")
		if _, name, _ := strings.Cut(record, "\t"); unmarked && converted[name] {
			entries.WriteString(record + "\x00")
		}
	}
	if _, _, err := runner.Run(uncanceled, path, &entries, "update-index", "-z", "--index-info"); err != nil {
		return err
	}
	// This fails when any file differs from the index, which can be the user's
	// own change.
	_, _ = runner.Output(ctx, path, "update-index", "-q", "--refresh")
	return nil
}
