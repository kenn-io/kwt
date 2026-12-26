package tmuxrestore

import (
	"path/filepath"
	"slices"
	"strings"
)

// LaunchArgs is the command restore runs to resume a conversation.
type LaunchArgs struct {
	Argv []string
	// Dropped names launch flags that are not replayed: those kwt did not
	// recognize, and those that Limited took away. It never holds their
	// values, which can be secrets.
	Dropped []string
	// Limited reports that the flags that let the agent act without asking are
	// left out, because an unrecognized flag can be what limited it.
	Limited bool
	// Fallback reports that the recorded arguments were missing, so the
	// configured agent command was used.
	Fallback bool
}

type arity int

const (
	argNone arity = iota
	argOne
	argOptional
	argVariadic
)

type flagSpec struct {
	arity arity
	keep  bool
}

// claudeFlags lists the Claude Code launch flags kwt understands. Settings
// are replayed; one-time actions and conversation selectors are not.
var claudeFlags = map[string]flagSpec{
	"--model":                              {argOne, true},
	"--fallback-model":                     {argOne, true},
	"--permission-mode":                    {argOne, true},
	"--dangerously-skip-permissions":       {argNone, true},
	"--allow-dangerously-skip-permissions": {argNone, true},
	"--add-dir":                            {argVariadic, true},
	"--settings":                           {argOne, true},
	"--setting-sources":                    {argOne, true},
	"--mcp-config":                         {argVariadic, true},
	"--strict-mcp-config":                  {argNone, true},
	"--allowedTools":                       {argVariadic, true},
	"--allowed-tools":                      {argVariadic, true},
	"--disallowedTools":                    {argVariadic, true},
	"--disallowed-tools":                   {argVariadic, true},
	"--append-system-prompt":               {argOne, true},
	"--system-prompt":                      {argOne, true},
	"--agent":                              {argOne, true},
	"--agents":                             {argOne, true},
	"--plugin-dir":                         {argOne, true},
	"--ide":                                {argNone, true},
	"--verbose":                            {argNone, true},
	"--debug":                              {argNone, true},
	"-d":                                   {argOptional, true},
	"--tools":                              {argVariadic, true},
	"--restricted":                         {argNone, true},
	"--safe-mode":                          {argNone, true},
	"--bare":                               {argNone, true},
	"--effort":                             {argOne, true},
	"--betas":                              {argVariadic, true},
	"--brief":                              {argNone, true},
	"--chrome":                             {argNone, true},
	"--no-chrome":                          {argNone, true},
	"--autocompact":                        {argOne, true},
	"--ax-screen-reader":                   {argNone, true},
	"--allow-account-switch":               {argNone, true},
	"--disable-slash-commands":             {argNone, true},
	"--exclude-dynamic-system-prompt-sections": {argNone, true},
	"--append-system-prompt-file":              {argOne, true},
	"--system-prompt-file":                     {argOne, true},
	"--system-prompt-snapshot":                 {argOne, true},
	"--permission-prompts":                     {argOne, true},
	"--permission-prompt-tool":                 {argOne, true},
	"--plugin-url":                             {argOne, true},
	"--debug-file":                             {argOne, false},
	"--name":                                   {argOne, false},
	"-n":                                       {argOne, false},
	"--remote-control":                         {argOptional, false},
	"--remote-control-session-name-prefix":     {argOne, false},
	"-w":                                       {argOptional, false},
	"--worktree":                               {argOptional, false},
	"--tmux":                                   {argNone, false},
	"-p":                                       {argNone, false},
	"--print":                                  {argNone, false},
	"-r":                                       {argOptional, false},
	"--resume":                                 {argOptional, false},
	"-c":                                       {argNone, false},
	"--continue":                               {argNone, false},
	"--session-id":                             {argOne, false},
	"--fork-session":                           {argNone, false},
	"--from-pr":                                {argOptional, false},
	"--output-format":                          {argOne, false},
	"--input-format":                           {argOne, false},
}

// codexFlags lists the Codex launch flags kwt understands.
var codexFlags = map[string]flagSpec{
	"-m":                 {argOne, true},
	"--model":            {argOne, true},
	"-s":                 {argOne, true},
	"--sandbox":          {argOne, true},
	"-a":                 {argOne, true},
	"--ask-for-approval": {argOne, true},
	"-p":                 {argOne, true},
	"--profile":          {argOne, true},
	"-c":                 {argOne, true},
	"--config":           {argOne, true},
	"--add-dir":          {argOne, true},
	"-C":                 {argOne, true},
	"--cd":               {argOne, true},
	"--enable":           {argOne, true},
	"--disable":          {argOne, true},
	"--full-auto":        {argNone, true},
	"--dangerously-bypass-approvals-and-sandbox": {argNone, true},
	"--yolo":           {argNone, true},
	"--search":         {argNone, true},
	"--oss":            {argNone, true},
	"--local-provider": {argOne, true},
	"--no-alt-screen":  {argNone, true},
	// Without it, a resumed session can join Codex's shared background
	// server, where kwt's hooks cannot record it.
	"--no-daemon":                     {argNone, true},
	"--strict-config":                 {argNone, true},
	"--approve-for-me":                {argNone, true},
	"--dangerously-bypass-hook-trust": {argNone, true},
	"--worktree":                      {argNone, false},
	"-i":                              {argOne, false},
	"--image":                         {argOne, false},
	"--last":                          {argNone, false},
	"--all":                           {argNone, false},
	"--include-non-interactive":       {argNone, false},
}

// agyFlags lists the Antigravity CLI (agy) launch flags kwt understands.
var agyFlags = map[string]flagSpec{
	"--model":                        {argOne, true},
	"--effort":                       {argOne, true},
	"--mode":                         {argOne, true},
	"--agent":                        {argOne, true},
	"--add-dir":                      {argOne, true},
	"--project":                      {argOne, true},
	"--settings":                     {argOne, true},
	"--sandbox":                      {argNone, true},
	"--dangerously-skip-permissions": {argNone, true},
	"--remote-agent":                 {argNone, true},
	"--remote-control":               {argNone, false},
	"--new-project":                  {argNone, false},
	"--log-file":                     {argOne, false},
	"--conversation":                 {argOne, false},
	"-c":                             {argNone, false},
	"--continue":                     {argNone, false},
	"-i":                             {argOne, false},
	"--prompt-interactive":           {argOne, false},
	"-p":                             {argNone, false},
	"--print":                        {argNone, false},
	"--prompt":                       {argNone, false},
	"--print-timeout":                {argOne, false},
	"--input-format":                 {argOne, false},
	"--output-format":                {argOne, false},
	"--json-schema":                  {argOne, false},
	"--disable-slash-commands":       {argNone, false},
}

// agentFlags and resumeArgs hold what restore knows about each agent.
var (
	agentFlags = map[string]map[string]flagSpec{
		"claude": claudeFlags, "codex": codexFlags, "agy": agyFlags,
	}
	resumeArgs = map[string]func(id string) []string{
		"claude": func(id string) []string { return []string{"--resume", id} },
		"codex":  func(id string) []string { return []string{"resume", id} },
		"agy":    func(id string) []string { return []string{"--conversation", id} },
	}
)

// Resumable reports whether restore knows how to resume agent.
func Resumable(agent string) bool {
	_, ok := resumeArgs[agent]
	return ok
}

// flagGroup is one flag with the values that belong to it.
type flagGroup struct {
	name   string
	tokens []string
}

// agentArgsStart returns the index of the agent's first argument in a
// non-empty argv. A runtime such as node keeps its own options and the
// agent's script, found the way process detection finds it.
func agentArgsStart(argv []string, agent string) int {
	base := filepath.Base(argv[0])
	if (base != "node" && base != "bun") || len(argv) < 2 {
		return 1
	}
	if pkg, ok := agentPackages[agent]; ok {
		if i := slices.IndexFunc(argv, func(arg string) bool { return strings.Contains(arg, pkg) }); i > 0 {
			return i + 1
		}
	}
	return 2
}

// BuildLaunch returns the command that resumes rec's conversation. It
// replays only recognized settings from the recorded arguments, then adds
// the agent's resume arguments. configured is kwt's configured command for
// the agent, used when no arguments were recorded. The turn's model, and a
// Codex turn's effort, replace the launch's, since the person may have
// changed them since.
func BuildLaunch(rec Record, configured string, turn Turn) LaunchArgs {
	argv := rec.Argv
	var result LaunchArgs
	if len(argv) == 0 {
		argv = strings.Fields(configured)
		if len(argv) == 0 {
			argv = []string{rec.Agent}
		}
		result.Fallback = true
	}
	prefix := agentArgsStart(argv, rec.Agent)
	groups, dropped := parseFlags(argv[prefix:], agentFlags[rec.Agent])
	result.Dropped = dropped
	head := slices.Clone(argv[:prefix])
	if prefix == 1 && agentBinary(filepath.Base(head[0]), rec.Agent) {
		// An installed agent records a versioned path, gone after an update,
		// or a platform binary that is not on PATH. Start the program kwt is
		// configured to run for the agent, or let the pane's PATH find the
		// current install by name, as when the user started it. Only an
		// absolute configured path is usable: no shell expands ~ or $HOME.
		head[0] = rec.Agent
		if fields := strings.Fields(configured); len(fields) > 0 && filepath.IsAbs(fields[0]) &&
			agentBinary(filepath.Base(fields[0]), rec.Agent) {
			head[0] = fields[0]
		}
	}

	if rec.Agent == "claude" && rec.PermissionMode != "" {
		bypass := slices.ContainsFunc(groups, func(g flagGroup) bool {
			return g.name == "--dangerously-skip-permissions" || g.name == "--allow-dangerously-skip-permissions"
		})
		groups = slices.DeleteFunc(groups, func(g flagGroup) bool {
			return g.name == "--permission-mode" || g.name == "--dangerously-skip-permissions"
		})
		groups = append(groups, flagGroup{
			name: "--permission-mode", tokens: []string{"--permission-mode", rec.PermissionMode},
		})
		if bypass && !slices.ContainsFunc(groups, func(g flagGroup) bool {
			return g.name == "--allow-dangerously-skip-permissions"
		}) {
			groups = append(groups, flagGroup{
				name:   "--allow-dangerously-skip-permissions",
				tokens: []string{"--allow-dangerously-skip-permissions"},
			})
		}
	}

	switch rec.Agent {
	case "codex":
		groups = applyCodexTurn(groups, turn)
	case "claude":
		groups = applyClaudeTurn(groups, turn)
	}

	if len(dropped) > 0 && slices.ContainsFunc(groups, flagGroup.permissive) {
		var removed []string
		groups, removed = askAgain(rec.Agent, groups)
		result.Dropped, result.Limited = append(result.Dropped, removed...), true
	}

	result.Argv = head
	for _, group := range groups {
		result.Argv = append(result.Argv, group.tokens...)
	}
	result.Argv = append(result.Argv, resumeArgs[rec.Agent](rec.ConversationID)...)
	return result
}

// askAgain removes the flags that let the agent act without asking, and returns
// their names. The agent's own config can allow the same, so flags that ask take
// their place where the agent has them. A Codex setting that no removed flag
// set stays with the config, which can be stricter.
func askAgain(agent string, groups []flagGroup) ([]flagGroup, []string) {
	var kept []flagGroup
	var removed []string
	sandbox, approval := false, false
	for _, group := range groups {
		if !group.permissive() {
			kept = append(kept, group)
			continue
		}
		removed = append(removed, group.name)
		switch group.name {
		case "-s", "--sandbox":
			sandbox = true
		case "-a", "--ask-for-approval":
			approval = true
		case "-c", "--config":
			sandbox = sandbox || group.codexSetting() == "sandbox_mode"
			approval = approval || group.codexSetting() == "approval_policy"
		case "--dangerously-bypass-hook-trust":
		default:
			sandbox, approval = true, true
		}
	}
	has := func(names ...string) bool {
		return slices.ContainsFunc(kept, func(g flagGroup) bool { return slices.Contains(names, g.name) })
	}
	add := func(name, value string) {
		kept = append(kept, flagGroup{name: name, tokens: []string{name, value}})
	}
	switch agent {
	case "claude":
		if !has("--permission-mode") {
			add("--permission-mode", "default")
		}
	case "codex":
		if sandbox && !has("-s", "--sandbox") {
			add("-s", "workspace-write")
		}
		if approval && !has("-a", "--ask-for-approval") {
			add("-a", "on-request")
		}
	}
	return kept, removed
}

// bypassFlags let an agent act without asking and without a sandbox.
var bypassFlags = []string{
	"--dangerously-skip-permissions", "--allow-dangerously-skip-permissions",
	"--dangerously-bypass-approvals-and-sandbox", "--yolo",
}

// permissive reports whether the flag lets the agent act without asking.
// --full-auto does not: it is a sandbox in which Codex asks to go further.
func (g flagGroup) permissive() bool {
	if slices.Contains(bypassFlags, g.name) {
		return true
	}
	switch g.name {
	case "--approve-for-me", "--dangerously-bypass-hook-trust":
		return true
	case "--permission-mode", "--ask-for-approval", "-a", "--sandbox", "-s":
		values := g.values()
		return len(values) == 1 && slices.Contains([]string{"bypassPermissions", "auto", "never", "danger-full-access"}, values[0])
	case "-c", "--config":
		_, assignment, _ := strings.Cut(g.tokens[len(g.tokens)-1], g.codexSetting())
		_, value, _ := strings.Cut(assignment, "=")
		return slices.Contains([]string{"sandbox_mode", "approval_policy"}, g.codexSetting()) &&
			slices.Contains([]string{"never", "danger-full-access"}, strings.Trim(value, `"' `))
	}
	return false
}

// codexSetting returns the key that a Codex config override sets, or "" for
// another flag.
func (g flagGroup) codexSetting() string {
	if g.name != "-c" && g.name != "--config" {
		return ""
	}
	return configKey(g.tokens)
}

// values returns the flag's values from each form: "-s x", "-s=x", and "-sx".
func (g flagGroup) values() []string {
	if len(g.tokens) > 1 {
		return g.tokens[1:]
	}
	value := strings.TrimPrefix(g.tokens[0], g.name)
	if value == "" {
		return nil
	}
	return []string{strings.TrimPrefix(value, "=")}
}

// attachedShortFlag returns the short flag whose value arg holds without a
// space, as in -sread-only, or "" when arg is something else.
func attachedShortFlag(arg string, flags map[string]flagSpec) string {
	if len(arg) < 3 || arg[1] == '-' || flags[arg[:2]].arity != argOne {
		return ""
	}
	return arg[:2]
}

// applyCodexTurn replaces the launch's model and reasoning effort with the
// ones the conversation last used.
func applyCodexTurn(groups []flagGroup, turn Turn) []flagGroup {
	groups = applyCodexPolicy(groups, turn)
	for i, group := range groups {
		// supportedArgs looks for the flag in this form.
		if value := group.values(); (group.name == "-a" || group.name == "--ask-for-approval") && len(value) == 1 {
			ask := value[0]
			if ask == "on-failure" {
				// Codex no longer takes it. Every version takes this value.
				ask = "on-request"
			}
			groups[i] = flagGroup{name: group.name, tokens: []string{"-a", ask}}
		}
	}
	if turn.Model != "" {
		groups = slices.DeleteFunc(groups, func(g flagGroup) bool {
			return g.name == "-m" || g.name == "--model"
		})
		groups = append(groups, flagGroup{name: "-m", tokens: []string{"-m", turn.Model}})
	}
	if turn.Effort != "" {
		groups = slices.DeleteFunc(groups, func(g flagGroup) bool {
			return g.codexSetting() == "model_reasoning_effort"
		})
		groups = append(groups, flagGroup{
			name: "-c", tokens: []string{"-c", "model_reasoning_effort=" + turn.Effort},
		})
	}
	return groups
}

// applyCodexPolicy replaces the launch's sandbox and approval flags with the
// policy of the latest turn, which the person can change with /permissions. It
// replaces only the kind of flag that the launch had. An added one would
// override the Codex config, which can hold a stricter permission profile, and
// the approvals that Codex uses in an untrusted folder.
func applyCodexPolicy(groups []flagGroup, turn Turn) []flagGroup {
	named := func(names ...string) func(flagGroup) bool {
		return func(g flagGroup) bool { return slices.Contains(names, g.name) }
	}
	bypass, review := named(bypassFlags...), named("--approve-for-me")
	setting := func(flag func(flagGroup) bool, key string) func(flagGroup) bool {
		return func(g flagGroup) bool { return flag(g) || g.codexSetting() == key }
	}
	sandbox := setting(named("-s", "--sandbox"), "sandbox_mode")
	approval := setting(named("-a", "--ask-for-approval"), "approval_policy")
	// These set the sandbox and the approvals at once.
	preset := func(g flagGroup) bool { return bypass(g) || review(g) || g.name == "--full-auto" }
	both := slices.ContainsFunc(groups, preset)
	setsSandbox := both || slices.ContainsFunc(groups, sandbox)
	setsApproval := both || slices.ContainsFunc(groups, approval)
	mode, ask := turn.Sandbox, turn.Approval
	switch {
	case mode == "":
		return groups
	case slices.ContainsFunc(groups, bypass) && mode == "danger-full-access" && (ask == "" || ask == "never"):
		return groups
	case slices.ContainsFunc(groups, review) && mode == "workspace-write" && ask == "on-request" && turn.Reviewer != "user":
		return groups
	}
	if ask == "" && both {
		// An older Codex did not record the policy.
		ask = "on-request"
	}
	if setsSandbox {
		groups = slices.DeleteFunc(groups, func(g flagGroup) bool { return preset(g) || sandbox(g) })
		groups = append(groups, flagGroup{name: "-s", tokens: []string{"-s", mode}})
	}
	if setsApproval && ask != "" {
		groups = slices.DeleteFunc(groups, approval)
		groups = append(groups, flagGroup{name: "-a", tokens: []string{"-a", ask}})
	}
	return groups
}

// applyClaudeTurn replaces the launch's model with the one the conversation
// last used.
func applyClaudeTurn(groups []flagGroup, turn Turn) []flagGroup {
	if turn.Model == "" {
		return groups
	}
	groups = slices.DeleteFunc(groups, func(g flagGroup) bool { return g.name == "--model" })
	return append(groups, flagGroup{name: "--model", tokens: []string{"--model", turn.Model}})
}

// configKey returns the key a Codex -c override sets, given as
// "-c key=value", "-c=key=value", or "-ckey=value".
func configKey(tokens []string) string {
	value := tokens[len(tokens)-1]
	if len(tokens) == 1 {
		value = strings.TrimPrefix(strings.TrimPrefix(strings.TrimPrefix(value, "--config"), "-c"), "=")
	}
	key, _, _ := strings.Cut(value, "=")
	return strings.TrimSpace(key)
}

// parseFlags keeps recognized settings and drops everything else. A
// positional argument is a prompt or subcommand and is never replayed.
func parseFlags(args []string, flags map[string]flagSpec) ([]flagGroup, []string) {
	var groups []flagGroup
	var dropped []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			continue
		}
		name, _, inline := strings.Cut(arg, "=")
		spec, known := flags[name]
		if short := attachedShortFlag(arg, flags); !known && short != "" {
			if flags[short].keep {
				groups = append(groups, flagGroup{name: short, tokens: []string{arg}})
			}
			continue
		}
		if !known {
			if !strings.HasPrefix(name, "--") && len(name) > 2 {
				name = name[:2]
			}
			dropped = append(dropped, name)
			continue
		}
		tokens := []string{arg}
		if !inline {
			switch spec.arity {
			case argOne:
				if i+1 < len(args) {
					i++
					tokens = append(tokens, args[i])
				}
			case argOptional:
				if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
					i++
					tokens = append(tokens, args[i])
				}
			case argVariadic:
				for i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
					i++
					tokens = append(tokens, args[i])
				}
			}
		}
		if spec.keep {
			groups = append(groups, flagGroup{name: name, tokens: tokens})
		}
	}
	return groups, dropped
}
