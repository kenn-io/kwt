package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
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
	name string
	info os.FileInfo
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
	var candidates []unconvertedFile
	fields := strings.Split(string(attributes), "\x00")
	for i := 0; i+2 < len(fields); i += 3 {
		if !slices.Contains(drivers, fields[i+2]) {
			continue
		}
		if info, err := os.Lstat(filepath.Join(path, filepath.FromSlash(fields[i]))); err == nil && info.Mode().IsRegular() {
			candidates = append(candidates, unconvertedFile{fields[i], info})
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

// convertFiles replaces the files with their filtered contents. A filter can
// take minutes or fail, so Git writes the contents to temporary files first, and
// a file that changed in the meantime keeps its new contents.
func convertFiles(ctx context.Context, runner gitcmd.Runner, path string, files []unconvertedFile) error {
	if len(files) == 0 {
		return nil
	}
	// The caller holds the repository lock, and a hook that runs kwt would wait
	// for it.
	runner = runner.WithConfig("core.hooksPath", os.DevNull)
	var edited []string
	remaining, converted := map[string]os.FileInfo{}, map[string]bool{}
	var names bytes.Buffer
	for _, file := range files {
		remaining[file.name] = file.info
		names.WriteString(file.name + "\x00")
	}
	// The output pairs each temporary file with its name, also after a failure.
	output, _, failure := runner.Run(ctx, path, &names, "checkout-index", "--temp", "-z", "--stdin")
	for record := range strings.SplitSeq(string(output), "\x00") {
		temporary, name, found := strings.Cut(record, "\t")
		if !found || temporary == "." {
			continue
		}
		temporary = filepath.Join(path, temporary)
		if err := replaceUnchanged(temporary, filepath.Join(path, filepath.FromSlash(name)), remaining[name]); err != nil {
			failure = errors.Join(failure, os.Remove(temporary))
			if errors.Is(err, errChangedMeanwhile) {
				edited = append(edited, name)
				delete(remaining, name)
			} else {
				failure = errors.Join(failure, err)
			}
			continue
		}
		delete(remaining, name)
		converted[name] = true
	}
	failure = errors.Join(failure, refreshConverted(ctx, runner, path, converted))
	for name, info := range remaining {
		// A failed filter can leave time for an edit as well.
		if unchanged(filepath.Join(path, filepath.FromSlash(name)), info) != nil {
			edited = append(edited, name)
			delete(remaining, name)
		}
	}
	// The errors name every file. The filters are on now, so no later command can
	// tell which files still have their stored contents.
	if len(edited) > 0 {
		slices.Sort(edited)
		failure = errors.Join(failure, fmt.Errorf("filters are on, but these files changed during the conversion and keep your version: %s; "+
			"check that they do not mix it with stored contents before you commit them", strings.Join(edited, ", ")))
	}
	if len(remaining) > 0 {
		// A small screen can cut off the end, so the names come after the advice.
		// Without required, Git ignores a filter that still fails.
		failure = fmt.Errorf("filters are on, but kwt did not convert %d of the files; "+
			"fix the filter, then for each one delete it and run git -c filter.<name>.required=true checkout -- <file>: %s: %w", len(remaining), strings.Join(slices.Sorted(maps.Keys(remaining)), ", "), failure)
	}
	return failure
}

// refreshConverted makes Git compare the converted files with the index again.
// Git takes a file whose size changed for a modified one without reading it, so
// their index entries are written anew, without a size.
func refreshConverted(ctx context.Context, runner gitcmd.Runner, path string, converted map[string]bool) error {
	index, err := runner.Output(ctx, path, "ls-files", "--stage", "-z")
	if err != nil {
		return err
	}
	var entries bytes.Buffer
	for record := range strings.SplitSeq(string(index), "\x00") {
		if _, name, found := strings.Cut(record, "\t"); found && converted[name] {
			entries.WriteString(record + "\x00")
		}
	}
	if _, _, err := runner.Run(ctx, path, &entries, "update-index", "-z", "--index-info"); err != nil {
		return err
	}
	// This fails when any file differs from the index, which can be the user's
	// own change.
	_, _ = runner.Output(ctx, path, "update-index", "-q", "--refresh")
	return nil
}

var errChangedMeanwhile = errors.New("the file changed during the conversion")

// replaceUnchanged moves the converted file into place unless the destination
// is no longer the file that was converted.
func replaceUnchanged(converted, destination string, expected os.FileInfo) error {
	if err := unchanged(destination, expected); err != nil {
		return err
	}
	if err := os.Chmod(converted, expected.Mode().Perm()); err != nil {
		return err
	}
	return os.Rename(converted, destination)
}

func unchanged(path string, expected os.FileInfo) error {
	current, err := os.Lstat(path)
	if err != nil {
		return errors.Join(errChangedMeanwhile, err)
	}
	if expected == nil || !os.SameFile(expected, current) || !current.ModTime().Equal(expected.ModTime()) || current.Size() != expected.Size() {
		return errChangedMeanwhile
	}
	return nil
}
