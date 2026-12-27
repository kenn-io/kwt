// Package agentstate records coding-agent lifecycle state on the tmux pane
// the agent runs in, so terminal front ends such as Ghosthub can show which
// sessions need attention without a daemon or network listener.
//
// Agent hooks installed by Install invoke `kwt agent-hook run`, which maps
// each lifecycle event to a state and writes it to the pane user option
// Option as "<state> <unix-seconds> <agent>". SessionStart and SessionEnd
// clear the option, except that a SessionStart after compaction leaves it
// alone. Outside tmux the hook does nothing.
package agentstate

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/gofrs/flock"
	"go.kenn.io/kit/agenthook"
)

// Option is the tmux pane user option that holds the recorded state.
const Option = "@kwt_agent"

// Marker identifies the hook commands kwt owns inside agent configs.
const Marker = "--source kwt-tmux-agent-state"

// State is the recorded agent lifecycle state.
type State string

const (
	Working  State = "working"
	Approval State = "approval"
	Input    State = "input"
	Done     State = "done"
)

// Recorder persists the state of the pane running the agent.
type Recorder interface {
	Record(ctx context.Context, value string) error
	Clear(ctx context.Context) error
}

// Handler maps agent hook events to pane state.
type Handler struct {
	agenthook.NoopHandler
	Agent    agenthook.Agent
	Recorder Recorder
	Now      func() time.Time
}

func (h Handler) SessionStart(
	ctx context.Context, input agenthook.SessionStartInput,
) (agenthook.SessionStartOutput, error) {
	// Compaction can happen in the middle of a turn, so the state still holds.
	if input.Source == agenthook.SessionSourceCompact {
		return agenthook.SessionStartOutput{}, nil
	}
	return agenthook.SessionStartOutput{}, h.clear(ctx, input.CommonInput)
}

func (h Handler) UserPromptSubmit(
	ctx context.Context, input agenthook.UserPromptSubmitInput,
) (agenthook.UserPromptSubmitOutput, error) {
	return agenthook.UserPromptSubmitOutput{}, h.record(ctx, input.CommonInput, Working)
}

func (h Handler) PreToolUse(
	ctx context.Context, input agenthook.PreToolUseInput,
) (agenthook.PreToolUseOutput, error) {
	state := Working
	if isUserInputTool(input.ToolName) {
		state = Input
	}
	return agenthook.PreToolUseOutput{}, h.record(ctx, input.CommonInput, state)
}

func (h Handler) PostToolUse(
	ctx context.Context, input agenthook.PostToolUseInput,
) (agenthook.PostToolUseOutput, error) {
	return agenthook.PostToolUseOutput{}, h.record(ctx, input.CommonInput, Working)
}

func (h Handler) PostToolUseFailure(
	ctx context.Context, input agenthook.PostToolUseFailureInput,
) (agenthook.PostToolUseFailureOutput, error) {
	return agenthook.PostToolUseFailureOutput{}, h.record(ctx, input.CommonInput, Working)
}

func (h Handler) PermissionRequest(
	ctx context.Context, input agenthook.PermissionRequestInput,
) (agenthook.PermissionRequestOutput, error) {
	return agenthook.PermissionRequestOutput{}, h.record(ctx, input.CommonInput, Approval)
}

func (h Handler) Notification(
	ctx context.Context, input agenthook.NotificationInput,
) (agenthook.NotificationOutput, error) {
	var state State
	switch input.NotificationType {
	case agenthook.NotificationPermissionPrompt:
		state = Approval
	case agenthook.NotificationElicitationDialog, agenthook.NotificationAgentNeedsInput:
		state = Input
	case agenthook.NotificationAgentCompleted:
		state = Done
	default:
		// idle_prompt follows Stop by about a minute; recording it would
		// restamp a finished turn that the user may already have seen.
		return agenthook.NotificationOutput{}, nil
	}
	return agenthook.NotificationOutput{}, h.record(ctx, input.CommonInput, state)
}

func (h Handler) Stop(
	ctx context.Context, input agenthook.StopInput,
) (agenthook.StopOutput, error) {
	return agenthook.StopOutput{}, h.record(ctx, input.CommonInput, Done)
}

func (h Handler) SessionEnd(
	ctx context.Context, input agenthook.SessionEndInput,
) (agenthook.SessionEndOutput, error) {
	return agenthook.SessionEndOutput{}, h.clear(ctx, input.CommonInput)
}

func (h Handler) record(ctx context.Context, input agenthook.CommonInput, state State) error {
	if input.AgentID != "" || h.Recorder == nil {
		return nil
	}
	now := time.Now
	if h.Now != nil {
		now = h.Now
	}
	return h.Recorder.Record(ctx, fmt.Sprintf("%s %d %s", state, now().Unix(), h.Agent))
}

func (h Handler) clear(ctx context.Context, input agenthook.CommonInput) error {
	if input.AgentID != "" || h.Recorder == nil {
		return nil
	}
	return h.Recorder.Clear(ctx)
}

func isUserInputTool(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "askuserquestion", "request_user_input", "tool_user_input":
		return true
	default:
		return false
	}
}

// TmuxRecorder writes the pane option of the pane named by TMUX_PANE on the
// server named by TMUX.
type TmuxRecorder struct {
	pane string
}

// NewTmuxRecorder reads the calling process's tmux environment.
func NewTmuxRecorder() TmuxRecorder {
	if strings.TrimSpace(os.Getenv("TMUX")) == "" {
		return TmuxRecorder{}
	}
	return TmuxRecorder{pane: strings.TrimSpace(os.Getenv("TMUX_PANE"))}
}

func (r TmuxRecorder) Record(ctx context.Context, value string) error {
	return r.run(ctx, "set-option", "-p", "-t", r.pane, Option, value)
}

func (r TmuxRecorder) Clear(ctx context.Context) error {
	return r.run(ctx, "set-option", "-p", "-u", "-t", r.pane, Option)
}

func (r TmuxRecorder) run(ctx context.Context, args ...string) error {
	if !strings.HasPrefix(r.pane, "%") {
		return nil
	}
	tmux, err := TmuxExecutable()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	output, err := exec.CommandContext(ctx, tmux, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("tmux %s: %w: %s", args[0], err, strings.TrimSpace(string(output)))
	}
	return nil
}

// TmuxExecutable finds tmux even when an agent runs its hooks with a PATH
// that omits the usual package-manager directories.
func TmuxExecutable() (string, error) {
	if path, err := exec.LookPath("tmux"); err == nil {
		return path, nil
	}
	for _, candidate := range []string{
		"/opt/homebrew/bin/tmux", "/usr/local/bin/tmux", "/usr/bin/tmux",
	} {
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate, nil
		}
	}
	return "", errors.New("tmux not found")
}

// ForeignHook describes a hook containing kwt's marker that kwt did not write.
type ForeignHook struct {
	Event     string `json:"event"`
	Matcher   string `json:"matcher,omitempty"`
	Command   string `json:"command"`
	ManagedBy string `json:"managed_by,omitempty"`
}

// Options configures hook installation and removal.
type Options struct {
	Executable     string
	Exact          bool
	Agents         []agenthook.Agent
	DryRun         bool
	ReplaceForeign bool
}

// Status reports one agent's hook installation.
type Status struct {
	Agent       agenthook.Agent `json:"agent"`
	DisplayName string          `json:"display_name"`
	ConfigPath  string          `json:"config_path"`
	// Available reports whether the agent's config directory exists.
	Available bool `json:"available"`
	// Installed reports whether any kwt-owned hook command is present.
	Installed bool `json:"installed"`
	// Current reports whether the installed hooks match this executable
	// and event set exactly, with no foreign marker hooks remaining.
	Current bool `json:"current"`
	// Foreign lists marker hooks present in ConfigPath that kwt did not write.
	Foreign []ForeignHook `json:"foreign,omitempty"`
}

// Install writes kwt's hooks into each agent's user config. With no agents,
// it targets every supported agent whose config directory already exists.
// Claude Code and Codex hooks that run another kwt that still exists stay as
// they are, so an update that moves kwt does not make Codex ask for trust
// again; Exact moves them to Executable. Foreign marker hooks are left alone
// and returned in Result.Foreign with agenthook.ErrForeignHook unless
// ReplaceForeign is set. DryRun only plans the changes.
func Install(opts Options) ([]agenthook.Result, error) {
	targets, err := installTargets(opts.Agents)
	if err != nil {
		return nil, err
	}
	results := make([]agenthook.Result, 0, len(targets))
	var foreignErr error
	for _, agent := range targets {
		operation := agenthook.Install
		var unlock func()
		if opts.DryRun {
			operation = agenthook.PlanInstall
		} else {
			unlock, err = lockAgentConfig(agent)
			if err != nil {
				return results, err
			}
		}
		hookOpts := installOptions(agent, opts.Executable, opts.Exact)
		hookOpts.ReplaceForeign = opts.ReplaceForeign
		result, err := operation(agent, hookOpts)
		if unlock != nil {
			unlock()
		}
		if err != nil {
			if errors.Is(err, agenthook.ErrForeignHook) {
				results = append(results, result)
				foreignErr = joinForeignError(foreignErr, err)
				continue
			}
			return results, err
		}
		results = append(results, result)
	}
	return results, foreignErr
}

// Uninstall removes kwt's hooks. With no agents, it checks every supported
// agent and reports only configs that changed or hold foreign marker hooks.
// Foreign marker hooks stay untouched and return agenthook.ErrForeignHook
// unless ReplaceForeign is set. DryRun only plans the changes.
func Uninstall(opts Options) ([]agenthook.Result, error) {
	agents := opts.Agents
	if len(agents) == 0 {
		agents = allAgents()
	}
	results := []agenthook.Result{}
	var foreignErr error
	for _, agent := range agents {
		operation := agenthook.Uninstall
		var unlock func()
		if opts.DryRun {
			operation = agenthook.PlanUninstall
		} else {
			var err error
			unlock, err = lockAgentConfig(agent)
			if err != nil {
				return results, err
			}
		}
		result, err := operation(agent, uninstallOptions(agent, opts))
		if unlock != nil {
			unlock()
		}
		if err != nil {
			if errors.Is(err, agenthook.ErrForeignHook) {
				if result.Changed || len(result.Foreign) > 0 {
					results = append(results, result)
				}
				foreignErr = joinForeignError(foreignErr, err)
				continue
			}
			return results, err
		}
		if result.Changed {
			results = append(results, result)
		}
	}
	return results, foreignErr
}

// Statuses reports every supported agent's installation for executable. With
// exact, hooks that run another kwt are not current. Foreign marker hooks are
// reported in Status.Foreign without failing the status check.
func Statuses(executable string, exact bool) ([]Status, error) {
	return StatusesFor(executable, exact, nil)
}

// StatusesFor reports hook installation status for the selected agents, or
// every supported agent when agents is empty.
func StatusesFor(executable string, exact bool, agents []agenthook.Agent) ([]Status, error) {
	profiles := agenthook.Profiles()
	if len(agents) > 0 {
		selected := make([]agenthook.Profile, 0, len(agents))
		seen := make(map[agenthook.Agent]struct{}, len(agents))
		for _, agent := range agents {
			if _, ok := seen[agent]; ok {
				continue
			}
			seen[agent] = struct{}{}
			if profile, ok := agenthook.LookupProfile(agent); ok {
				selected = append(selected, profile)
			}
		}
		profiles = selected
	}
	statuses := []Status{}
	for _, profile := range profiles {
		path, err := agenthook.ConfigPath(profile.Agent)
		if err != nil {
			return nil, err
		}
		status := Status{
			Agent:       profile.Agent,
			DisplayName: profile.DisplayName,
			ConfigPath:  path,
			Available:   isDirectory(filepath.Dir(path)),
		}
		if status.Available {
			hookOpts := installOptions(profile.Agent, executable, exact)
			removal, err := agenthook.PlanUninstall(profile.Agent, hookOpts)
			if err != nil && !errors.Is(err, agenthook.ErrForeignHook) {
				return nil, err
			}
			status.Installed = removal.Changed
			foreign := removal.Foreign
			if status.Installed {
				install, err := agenthook.PlanInstall(profile.Agent, hookOpts)
				if err != nil && !errors.Is(err, agenthook.ErrForeignHook) {
					return nil, err
				}
				if len(foreign) == 0 {
					foreign = install.Foreign
				}
				status.Current = !install.Changed && len(foreign) == 0
			}
			status.Foreign = ToForeignHooks(foreign)
		}
		statuses = append(statuses, status)
	}
	return statuses, nil
}

func joinForeignError(existing, next error) error {
	if existing == nil {
		return next
	}
	if errors.Is(next, agenthook.ErrForeignHook) && next == agenthook.ErrForeignHook {
		return existing
	}
	return errors.Join(existing, next)
}

func configLockPath(path string) string {
	cleaned := filepath.Clean(path)
	dir := filepath.Dir(cleaned)
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}
	return filepath.Join(dir, "."+filepath.Base(cleaned)+".agenthook.lock")
}

// lockAgentConfig serializes concurrent install and uninstall mutations of the
// same agent config file across processes, as required by kit/agenthook.
func lockAgentConfig(agent agenthook.Agent) (func(), error) {
	path, err := agenthook.ConfigPath(agent)
	if err != nil {
		return nil, err
	}
	lockPath := configLockPath(path)
	if !isDirectory(filepath.Dir(lockPath)) {
		return func() {}, nil
	}
	lock := flock.New(lockPath)
	if err := lock.Lock(); err != nil {
		return nil, fmt.Errorf("lock agent hook config %s: %w", path, err)
	}
	return func() { _ = lock.Unlock() }, nil
}

// ToForeignHooks converts agenthook.ForeignHook values into JSON-ready records.
func ToForeignHooks(hooks []agenthook.ForeignHook) []ForeignHook {
	if len(hooks) == 0 {
		return nil
	}
	out := make([]ForeignHook, len(hooks))
	for i, hook := range hooks {
		out[i] = ForeignHook{
			Event:     hook.Event,
			Matcher:   hook.Matcher,
			Command:   hook.Command,
			ManagedBy: hook.ManagedBy,
		}
	}
	return out
}

func uninstallOptions(agent agenthook.Agent, opts Options) agenthook.InstallOptions {
	if strings.TrimSpace(opts.Executable) != "" {
		hookOpts := installOptions(agent, opts.Executable, opts.Exact)
		hookOpts.ReplaceForeign = opts.ReplaceForeign
		return hookOpts
	}
	return agenthook.InstallOptions{
		Marker:         Marker,
		ReplaceForeign: opts.ReplaceForeign,
	}
}

var eventWordStart = regexp.MustCompile("[A-Z]")

// hookName is the name Codex lists for a hook, such as "kwt session start".
func hookName(event agenthook.Event) string {
	return "kwt" + strings.ToLower(eventWordStart.ReplaceAllString(string(event), " $0"))
}

func installOptions(agent agenthook.Agent, executable string, exact bool) agenthook.InstallOptions {
	profile, _ := agenthook.LookupProfile(agent)
	hooks := make([]agenthook.Hook, 0, len(profile.SupportedEvents))
	for _, event := range profile.SupportedEvents {
		hooks = append(hooks, agenthook.Hook{
			Event: event, Timeout: 2 * time.Second, StatusMessage: hookName(event),
		})
	}
	return agenthook.InstallOptions{
		Executable: executable,
		Arguments: append(
			[]string{"agent-hook", "run", "--agent", string(agent)},
			strings.Fields(Marker)...,
		),
		Marker:       Marker,
		Hooks:        hooks,
		ReplaceMoved: exact,
	}
}

func installTargets(agents []agenthook.Agent) ([]agenthook.Agent, error) {
	explicit := len(agents) > 0
	if !explicit {
		agents = allAgents()
	}
	targets := []agenthook.Agent{}
	for _, agent := range agents {
		path, err := agenthook.ConfigPath(agent)
		if err != nil {
			return nil, err
		}
		if isDirectory(filepath.Dir(path)) {
			targets = append(targets, agent)
			continue
		}
		if explicit {
			profile, _ := agenthook.LookupProfile(agent)
			return nil, fmt.Errorf(
				"%s config directory %s does not exist; run %s once first",
				profile.DisplayName, filepath.Dir(path), profile.DisplayName,
			)
		}
	}
	return targets, nil
}

func allAgents() []agenthook.Agent {
	profiles := agenthook.Profiles()
	agents := make([]agenthook.Agent, 0, len(profiles))
	for _, profile := range profiles {
		agents = append(agents, profile.Agent)
	}
	return agents
}

func isDirectory(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}
