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
// kwt had not turned it off there, and how many of its files use the filter.
type filterDefinition struct {
	driver, clean, smudge, process string
	hasProcess, required           bool
	files                          int
}

// unconverted reports whether files still have the contents that checkout would
// have converted.
func (f filterDefinition) unconverted() bool { return f.smudge+f.process != "" && f.files > 0 }

// lost reports whether the clean command is missing although the filter needs
// one. It was then set only in the configuration of another worktree: Git copies
// that to a new worktree, and Kit replaces the commands in the copy.
func (f filterDefinition) lost() bool {
	return !f.hasProcess && f.clean == "" && (f.required || f.smudge == "")
}

// canRefuse reports whether a clean command can refuse changes. Git ignores it
// as soon as process is set, even to nothing. Other filters without a clean
// command store files as they are, so there is nothing to refuse.
func (f filterDefinition) canRefuse() bool { return !f.hasProcess && f.clean != "" || f.lost() }

// pathspec names the files that use the filter, for a command in the shell.
func (f filterDefinition) pathspec() string {
	if attributeValue.MatchString(f.driver) {
		return shellSingleQuote(":(attr:filter=" + f.driver + ")")
	}
	return "FILES"
}

// checkoutSteps returns the shell command that checks out the files again, now
// through the filter. Git does not rewrite an unchanged file, so they get another
// time first. It differs in each run, because git status can record it after a
// failed one. If the filter fails, Git stops and leaves the other files alone.
func (f filterDefinition) checkoutSteps() string {
	files := f.pathspec()
	return "git ls-files -z -- " + files + " | xargs -0 touch -c -h -t \"$(date +2000%m%d%H%M.%S)\" -- && " +
		"git -c " + shellWord("filter."+f.driver+".required=true") + " checkout --ignore-skip-worktree-bits -- " + files
}

// advice says how to turn on a filter that refuses changes. Changes are refused
// until all files are converted, so every step can be repeated.
func (f filterDefinition) advice() string {
	section := shellWord("filter." + f.driver)
	switch {
	case f.lost():
		return "Its commands are set only in the configuration of another worktree. Here, set " + section + ".smudge with git config --worktree. " +
			f.beforeCheckout() + f.checkoutSteps() + " - After that, set " + section + ".clean the same way."
	case f.unconverted():
		return f.beforeCheckout() + "git config --worktree --unset " + section + ".smudge; " + f.checkoutSteps() +
			" && git config --worktree --remove-section " + section
	}
	return "Run at the top of the worktree: git config --worktree --remove-section " + section
}

// beforeCheckout says what to do before the files are checked out again. A plain
// git reset reads changed files through the filter, which refuses them.
func (f filterDefinition) beforeCheckout() string {
	return "First make sure that the filter works here, for example that it has its key. " +
		"Unstage your changes to files that use the filter with git reset --no-refresh -- " + f.pathspec() +
		" at the top of the worktree, and move those files away, " +
		"because the next command restores all of them. Then run there, in a shell such as bash: "
}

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
	message := refusal(f.driver) + ", so this file would be stored without it. " +
		"Review the worktree and run kwt open there. If the filter stays off, or in a pull request import: " + f.advice()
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
	entries, unreviewed, err := ownConfig(ctx, runner, path)
	if err != nil || !unreviewed {
		return err
	}
	filters, err := inheritedFilters(ctx, runner, path, entries)
	if err != nil {
		return err
	}
	for _, filter := range filters {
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
// second time. The advice then says how to convert them, also on later opens. An interrupted call can
// be repeated: the checkout counts as unreviewed until everything else is done.
func RestoreReviewedCheckout(ctx context.Context, path string, protectedNames []string) (advice []string, err error) {
	execution, err := NewForInventory(ctx, path, protectedNames).WorktreeExecution(nil, nil)
	if err != nil {
		return nil, err
	}
	runner := execution.Runner
	runner.TerminalPrompt = false
	entries, unreviewed, err := ownConfig(ctx, runner, path)
	if err != nil || len(entries) == 0 {
		return nil, err
	}
	filters, err := inheritedFilters(ctx, runner, path, entries)
	if err != nil {
		return nil, err
	}
	for _, filter := range filters {
		if filter.canRefuse() && (filter.lost() || filter.unconverted()) {
			// A worktree from an older kwt does not refuse them yet. After the first
			// open, the user can be running the command from the advice.
			if unreviewed {
				if err := refuseChanges(ctx, runner, path, filter); err != nil {
					return nil, err
				}
			}
			if filter.files > 0 {
				advice = append(advice, fmt.Sprintf("the %s filter stays off in %s, because %d files skipped it at checkout. %s",
					filter.driver, path, filter.files, filter.advice()))
			}
			continue
		}
		// One write removes the whole section, so no part of it can stay behind.
		if _, err := runner.Output(ctx, path, "config", "--worktree", "--remove-section", "filter."+filter.driver); err != nil {
			return nil, fmt.Errorf("turn on the %s filter: %w", filter.driver, err)
		}
		if filter.unconverted() {
			advice = append(advice, fmt.Sprintf("the %s filter is on in %s, but %d files skipped it at checkout. Convert them before you stage changes. %s",
				filter.driver, path, filter.files, filter.beforeCheckout()+filter.checkoutSteps()))
		}
	}
	if !unreviewed {
		return advice, nil
	}
	// Kit removes the hooks path first. Until this mark goes too, the next open
	// continues what this one could not finish.
	if _, err := runner.Output(ctx, path, "config", "--worktree", openingKey, "true"); err != nil {
		return nil, fmt.Errorf("turn on hooks: %w", err)
	}
	if err := managed.RestoreTrustedCheckout(ctx, managed.RestoreTrustedCheckoutOptions{Path: path, Runner: runner}); err != nil {
		return nil, fmt.Errorf("turn on hooks: %w", err)
	}
	if _, err := runner.Output(ctx, path, "config", "--worktree", "--unset-all", openingKey); err != nil {
		return nil, fmt.Errorf("turn on hooks: %w", err)
	}
	return advice, nil
}

// openingKey marks a checkout that is being opened.
const openingKey = "kwt.opening"

// IsUnreviewedCheckout reports whether kwt created the checkout with hooks and
// filters off and nobody has opened it since. The checkout itself records that,
// so it stays true after a move.
func IsUnreviewedCheckout(ctx context.Context, path string) (bool, error) {
	execution, err := NewForInventory(ctx, path, nil).WorktreeExecution(nil, nil)
	if err != nil {
		return false, err
	}
	_, unreviewed, err := ownConfig(ctx, execution.Runner, path)
	return unreviewed, err
}

func withoutRepositoryBindings(runner gitcmd.Runner) gitcmd.Runner {
	environment := runner.Env
	if environment == nil {
		environment = os.Environ()
	}
	return runner.WithEnv(WithoutRepositoryBindings(environment))
}

// inheritedFilters returns the filters that are held off in a checkout, as they
// are defined outside its own configuration, which Git lists last.
func inheritedFilters(ctx context.Context, runner gitcmd.Runner, path string, own []gitcmd.Config) ([]filterDefinition, error) {
	var filters []filterDefinition
	for _, driver := range heldFilters(own) {
		values := map[string][]string{}
		for _, variable := range []string{"clean", "smudge", "process", "required"} {
			key := "filter." + driver + "." + variable
			args := []string{"config", "--null", "--includes", "--get-all", key}
			if variable == "required" {
				args = slices.Insert(args, 1, "--type=bool")
			}
			output, err := runner.Output(ctx, path, args...)
			if err != nil && !gitcmd.IsExitCode(err, 1) {
				return nil, fmt.Errorf("inspect the %s filter: %w", driver, err)
			}
			inherited := strings.Split(string(output), "\x00")
			inherited = inherited[:len(inherited)-1]
			for _, entry := range own {
				if entry.Key == key && len(inherited) > 0 {
					inherited = inherited[:len(inherited)-1]
				}
			}
			values[variable] = inherited
		}
		last := func(variable string) string {
			if len(values[variable]) == 0 {
				return ""
			}
			return values[variable][len(values[variable])-1]
		}
		filters = append(filters, filterDefinition{
			driver: driver, clean: last("clean"), smudge: last("smudge"), process: last("process"),
			hasProcess: len(values["process"]) > 0,
			required:   last("required") == "true",
		})
	}
	if len(filters) == 0 {
		return nil, nil
	}
	files, err := filesPerFilter(ctx, runner, path)
	if err != nil {
		return nil, fmt.Errorf("find files that use a filter: %w", err)
	}
	for i := range filters {
		filters[i].files = files[filters[i].driver]
	}
	return filters, nil
}

// ownConfig returns the worktree's own Git configuration when kwt still keeps
// something off there: everything until the first open, and after that a filter
// that refuses changes.
func ownConfig(ctx context.Context, runner gitcmd.Runner, path string) (entries []gitcmd.Config, unreviewed bool, err error) {
	enabled, err := runner.Output(ctx, path, "config", "--local", "--type=bool", "--get", "extensions.worktreeConfig")
	if gitcmd.IsExitCode(err, 1) || err == nil && strings.TrimSpace(string(enabled)) != "true" {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	// Unlike --list, this does not fail in a worktree without its own configuration.
	output, err := runner.Output(ctx, path, "config", "--worktree", "--null", "--get-regexp", ".")
	if gitcmd.IsExitCode(err, 1) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	refusing := map[string]bool{}
	for field := range strings.SplitSeq(string(output), "\x00") {
		key, value, _ := strings.Cut(field, "\n")
		if key == "" {
			continue
		}
		entries = append(entries, gitcmd.Config{Key: key, Value: value})
		unreviewed = unreviewed || key == openingKey ||
			key == "core.hookspath" && strings.HasSuffix(filepath.ToSlash(value), "/kit-managed/empty-hooks")
		if driver, variable := filterKey(key); variable == "clean" && refuses(value, driver) {
			refusing[driver] = true
		}
	}
	if !unreviewed {
		entries = slices.DeleteFunc(entries, func(entry gitcmd.Config) bool {
			driver, _ := filterKey(entry.Key)
			return !refusing[driver]
		})
	}
	return entries, unreviewed, nil
}

func filterKey(key string) (driver, variable string) {
	rest, ok := strings.CutPrefix(key, "filter.")
	dot := strings.LastIndexByte(rest, '.')
	if !ok || dot <= 0 {
		return "", ""
	}
	return rest[:dot], rest[dot+1:]
}

// refuses reports whether kwt wrote the clean command.
func refuses(clean, driver string) bool {
	return strings.Contains(clean, strings.ReplaceAll(refusal(driver), "%", "%%"))
}

// heldFilters names the filters that Kit or RefuseUnfilteredChanges keeps off.
// One that the user set in this worktree is left alone.
func heldFilters(entries []gitcmd.Config) []string {
	held := map[string]bool{}
	var drivers []string
	for _, entry := range entries {
		driver, variable := filterKey(entry.Key)
		if driver == "" {
			continue
		}
		if _, seen := held[driver]; !seen {
			held[driver] = true
			drivers = append(drivers, driver)
		}
		off := false
		switch variable {
		case "clean":
			off = entry.Value == "" || refuses(entry.Value, driver)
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

// filesPerFilter counts the tracked files that use each filter. A file that is
// missing from the checkout counts too: plain text can be staged for it.
func filesPerFilter(ctx context.Context, runner gitcmd.Runner, path string) (map[string]int, error) {
	index, err := runner.Output(ctx, path, "ls-files", "--stage", "-z")
	if err != nil {
		return nil, err
	}
	var names bytes.Buffer
	for record := range strings.SplitSeq(string(index), "\x00") {
		// Git filters only regular files.
		if meta, name, found := strings.Cut(record, "\t"); found && strings.HasPrefix(meta, "100") {
			names.WriteString(name + "\x00")
		}
	}
	attributes, _, err := runner.Run(ctx, path, &names, "check-attr", "--stdin", "-z", "filter")
	if err != nil {
		return nil, err
	}
	files := map[string]int{}
	fields := strings.Split(string(attributes), "\x00")
	for i := 0; i+2 < len(fields); i += 3 {
		files[fields[i+2]]++
	}
	return files, nil
}
