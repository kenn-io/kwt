package git

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	gitcmd "go.kenn.io/kit/git/cmd"
	managed "go.kenn.io/kit/git/managed"
)

// filterDefinition holds the commands that a checkout would use for a filter if
// kwt had not turned it off there.
type filterDefinition struct {
	driver, clean, smudge, process string
	hasProcess                     bool
}

// defined reports whether the filter has any command. Kit turns off only
// configured filters, so one without commands had them in the worktree
// configuration that Kit replaced.
func (f filterDefinition) defined() bool { return f.clean+f.smudge+f.process != "" }

// converts reports whether checkout changes the stored contents of a file.
func (f filterDefinition) converts() bool { return f.smudge+f.process != "" }

// canRefuse reports whether a clean command can refuse changes. Git ignores it
// as soon as process is set, even to nothing. A filter without a clean command
// stores files as they are, so there is nothing to refuse.
func (f filterDefinition) canRefuse() bool {
	return !f.hasProcess && (f.clean != "" || !f.defined())
}

// steps returns the shell command that turns the filter on in the current folder
// and converts the files that skipped it.
func (f filterDefinition) steps(refusing bool) string {
	var steps []string
	if refusing {
		steps = append(steps, "git config --worktree --remove-section "+shellWord("filter."+f.driver))
	}
	if f.converts() {
		files := "<files>"
		if attributeValue.MatchString(f.driver) {
			files = shellSingleQuote(":(attr:filter=" + f.driver + ")")
		}
		// Git does not rewrite an unchanged file, so the files have to go first.
		// Without required, Git ignores a filter that fails.
		steps = append(steps, "git ls-files -z -- "+files+" | xargs -0 rm -f --",
			"git -c "+shellWord("filter."+f.driver+".required=true")+" checkout --ignore-skip-worktree-bits -- "+files)
	}
	return strings.Join(steps, " && ")
}

// attributeValue matches what Git accepts in an attr pathspec.
var (
	attributeValue = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	plainShellWord = regexp.MustCompile(`^[A-Za-z0-9_.=-]+$`)
)

func shellWord(value string) string {
	if plainShellWord.MatchString(value) {
		return value
	}
	return shellSingleQuote(value)
}

func shellSingleQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

// refusal starts the message of the clean command that kwt writes. kwt also
// recognizes its command by it.
func refusal(driver string) string { return "kwt: the " + driver + " filter is off in this worktree" }

// refusingClean returns a clean command for a filter that is off. It passes
// content that matches the index, so status, reset, and switch work, and refuses
// other content, which Git would otherwise store without the filter.
func (f filterDefinition) refusingClean() string {
	unfiltered := "git"
	for _, entry := range []string{"clean=", "smudge=", "process=", "required=false"} {
		unfiltered += " -c " + shellSingleQuote("filter."+f.driver+"."+entry)
	}
	message := refusal(f.driver) + ", so this file would be stored without it. "
	switch {
	case !f.defined():
		message += "Its commands are set only in the configuration of another worktree. Set them here with git config --worktree."
	case f.converts():
		message += "Review the worktree and run kwt open there. If the filter stays off, or in a pull request import, " +
			"move your changed files away, because this deletes them, and run at the top of the worktree: " + f.steps(true)
	default:
		message += "Review the worktree and run kwt open there. In a pull request import, run instead: " + f.steps(true)
	}
	// Git converts line endings and encodings after this command, so it must
	// return the file as it is in the checkout, not as it is stored.
	command := `f() { oid=$(` + unfiltered +
		` hash-object --stdin --path="$1") && [ "$oid" = "$(git rev-parse --verify --quiet ":0:$1")" ] && ` +
		unfiltered + ` cat-file --filters ":0:$1" && return 0; ` +
		`echo ` + shellSingleQuote(message) + ` >&2; return 1; }; f `
	// Git expands percent signs in filter commands.
	return strings.ReplaceAll(command, "%", "%%") + "%f"
}

// RefuseUnfilteredChanges completes Kit's checkout isolation. Kit turns filters
// off, and Git then stores changed files as they are, so files that a filter
// encrypts would be committed as plain text. Filters with a process command,
// such as Git LFS, stay plainly off: Git ignores clean for them.
func RefuseUnfilteredChanges(ctx context.Context, runner gitcmd.Runner, path string) error {
	// An alias or hook that runs kwt can name another checkout there.
	runner = withoutRepositoryBindings(runner)
	entries, err := isolatedConfig(ctx, runner, path)
	if err != nil {
		return err
	}
	for _, driver := range heldFilters(entries) {
		filter, err := inheritedFilter(ctx, runner, path, driver, entries)
		if err != nil {
			return err
		}
		if err := refuseChanges(ctx, runner, path, filter); err != nil {
			return err
		}
	}
	return nil
}

// refuseChanges can run again after an interruption. Each step leaves the filter
// off, and none lets Git store a file that it refused before.
func refuseChanges(ctx context.Context, runner gitcmd.Runner, path string, filter filterDefinition) error {
	if !filter.canRefuse() {
		return nil
	}
	for _, entry := range [][2]string{
		{"required", "true"},
		{"clean", filter.refusingClean()},
		// Git treats a missing smudge command as a failure for a required filter.
		{"smudge", passThroughFilter},
	} {
		if _, err := runner.Output(ctx, path, "config", "--worktree", "filter."+filter.driver+"."+entry[0], entry[1]); err != nil {
			return fmt.Errorf("protect files that use the %s filter: %w", filter.driver, err)
		}
	}
	if _, err := runner.Output(ctx, path, "config", "--worktree", "--unset-all", "filter."+filter.driver+".process"); err != nil && !gitcmd.IsExitCode(err, 5) {
		return fmt.Errorf("protect files that use the %s filter: %w", filter.driver, err)
	}
	return nil
}

const passThroughFilter = "cat"

// RestoreReviewedCheckout turns the repository's hooks and filters back on in a
// checkout that kwt created with them off. Other checkouts are left alone.
//
// It never changes files. When files skipped a filter at checkout, the filter
// keeps refusing changes, because Git would convert their stored contents a
// second time. The advice then says how to convert them. An interrupted call can
// be repeated: the checkout counts as unreviewed until everything else is done.
func RestoreReviewedCheckout(ctx context.Context, path string, protectedNames []string) (advice []string, err error) {
	execution, err := NewForInventory(ctx, path, protectedNames).WorktreeExecution(nil, nil)
	if err != nil {
		return nil, err
	}
	runner := execution.Runner
	runner.TerminalPrompt = false
	entries, err := isolatedConfig(ctx, runner, path)
	if err != nil || len(entries) == 0 {
		return nil, err
	}
	for _, driver := range heldFilters(entries) {
		filter, err := inheritedFilter(ctx, runner, path, driver, entries)
		if err != nil {
			return nil, err
		}
		files, err := filesWithFilter(ctx, runner, path, driver)
		if err != nil {
			return nil, err
		}
		if refuse := filter.canRefuse() && (!filter.defined() || filter.converts() && files > 0); refuse {
			// A worktree from an older kwt does not refuse them yet.
			if err := refuseChanges(ctx, runner, path, filter); err != nil {
				return nil, err
			}
			switch {
			case files == 0:
			case !filter.defined():
				advice = append(advice, fmt.Sprintf("the %s filter stays off in %s: its commands are set only in the configuration of another worktree; set them with git config --worktree", driver, path))
			default:
				advice = append(advice, fmt.Sprintf("the %s filter stays off in %s, because %d files skipped it at checkout; to turn it on, "+
					"move your changed files away, because this deletes them, and run there: %s", driver, path, files, filter.steps(true)))
			}
			continue
		}
		// One write removes the whole section, so no part of it can stay behind.
		if _, err := runner.Output(ctx, path, "config", "--worktree", "--remove-section", "filter."+driver); err != nil {
			return nil, fmt.Errorf("turn on the %s filter: %w", driver, err)
		}
		if filter.converts() && files > 0 {
			advice = append(advice, fmt.Sprintf("the %s filter is on in %s, but %d files skipped it at checkout; to convert them, "+
				"move your changed files away, because this deletes them, and run there: %s", driver, path, files, filter.steps(false)))
		}
	}
	if err := managed.RestoreTrustedCheckout(ctx, managed.RestoreTrustedCheckoutOptions{Path: path, Runner: runner}); err != nil {
		// The hooks path marks the checkout as unreviewed, and Kit can have removed
		// it already. The next open must continue here.
		for _, entry := range entries {
			if entry.Key == "core.hookspath" {
				_, _ = runner.Output(context.WithoutCancel(ctx), path, "config", "--worktree", entry.Key, entry.Value)
			}
		}
		return nil, fmt.Errorf("turn on hooks and filters: %w", err)
	}
	return advice, nil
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

func withoutRepositoryBindings(runner gitcmd.Runner) gitcmd.Runner {
	environment := runner.Env
	if environment == nil {
		environment = os.Environ()
	}
	return runner.WithEnv(WithoutRepositoryBindings(environment))
}

// inheritedFilter returns the filter as it is defined outside the checkout's own
// configuration, which Git lists last.
func inheritedFilter(ctx context.Context, runner gitcmd.Runner, path, driver string, own []gitcmd.Config) (filterDefinition, error) {
	filter := filterDefinition{driver: driver}
	for variable, value := range map[string]*string{"clean": &filter.clean, "smudge": &filter.smudge, "process": &filter.process} {
		key := "filter." + driver + "." + variable
		output, err := runner.Output(ctx, path, "config", "--null", "--includes", "--get-all", key)
		if err != nil && !gitcmd.IsExitCode(err, 1) {
			return filter, fmt.Errorf("inspect the %s filter: %w", driver, err)
		}
		values := strings.Split(string(output), "\x00")
		values = values[:len(values)-1]
		for _, entry := range own {
			if entry.Key == key && len(values) > 0 {
				values = values[:len(values)-1]
			}
		}
		if len(values) > 0 {
			*value = values[len(values)-1]
			filter.hasProcess = filter.hasProcess || variable == "process"
		}
	}
	return filter, nil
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
	// Listing fails in a worktree without a configuration of its own.
	hooksPath, err := runner.Output(ctx, path, "config", "--worktree", "--get", "core.hooksPath")
	if gitcmd.IsExitCode(err, 1) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !strings.HasSuffix(filepath.ToSlash(strings.TrimRight(string(hooksPath), "\r\n")), "/kit-managed/empty-hooks") {
		return nil, nil
	}
	output, err := runner.Output(ctx, path, "config", "--worktree", "--null", "--list")
	if err != nil {
		return nil, err
	}
	var entries []gitcmd.Config
	for field := range bytes.SplitSeq(output, []byte{0}) {
		if len(field) > 0 {
			key, value, _ := strings.Cut(string(field), "\n")
			entries = append(entries, gitcmd.Config{Key: key, Value: value})
		}
	}
	return entries, nil
}

// heldFilters names the filters that Kit or RefuseUnfilteredChanges keeps off.
// One that the user set in this worktree is left alone.
func heldFilters(entries []gitcmd.Config) []string {
	held := map[string]bool{}
	var drivers []string
	for _, entry := range entries {
		rest, ok := strings.CutPrefix(entry.Key, "filter.")
		dot := strings.LastIndexByte(rest, '.')
		if !ok || dot <= 0 {
			continue
		}
		driver, variable := rest[:dot], rest[dot+1:]
		if _, seen := held[driver]; !seen {
			held[driver] = true
			drivers = append(drivers, driver)
		}
		off := false
		switch variable {
		case "clean":
			off = entry.Value == "" || strings.Contains(entry.Value, strings.ReplaceAll(refusal(driver), "%", "%%"))
		case "smudge":
			off = entry.Value == "" || entry.Value == passThroughFilter
		case "process":
			off = entry.Value == ""
		case "required":
			off = entry.Value == "true" || entry.Value == "false"
		}
		held[driver] = held[driver] && off
	}
	return slices.DeleteFunc(drivers, func(driver string) bool { return !held[driver] })
}

// filesWithFilter counts the files in the checkout that use the filter.
func filesWithFilter(ctx context.Context, runner gitcmd.Runner, path, driver string) (int, error) {
	tracked, err := runner.Output(ctx, path, "ls-files", "-z")
	if err != nil {
		return 0, fmt.Errorf("find files that use the %s filter: %w", driver, err)
	}
	attributes, _, err := runner.Run(ctx, path, bytes.NewReader(tracked), "check-attr", "--stdin", "-z", "filter")
	if err != nil {
		return 0, fmt.Errorf("find files that use the %s filter: %w", driver, err)
	}
	count := 0
	fields := strings.Split(string(attributes), "\x00")
	for i := 0; i+2 < len(fields); i += 3 {
		if fields[i+2] != driver {
			continue
		}
		if info, err := os.Lstat(filepath.Join(path, filepath.FromSlash(fields[i]))); err == nil && info.Mode().IsRegular() {
			count++
		}
	}
	return count, nil
}
