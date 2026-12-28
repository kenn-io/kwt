# kwt: Workspace engine for local and remote coding agents

One Go binary and local daemon for parallel AI-assisted development: isolated
Git worktrees and plain folders, tmux, Herdr Core, and Rex sessions, live
coding-agent status and reboot-safe conversation recovery (Claude Code, Codex,
Antigravity), safe pull-request checkouts, and reviewed OpenSSH connections
across machines. Use the built-in dashboard and JSON CLI directly, or embed it
in front ends and Go tools.

Latest release: [v0.12.0](https://kwt.sh/docs/changelog/) (worktree expirations,
landing & diff checks, remote & disposable exec, `herdrcore` Go client).

```sh
brew install kenn-io/tap/kwt               # macOS and Linux
go install go.kenn.io/kwt/cmd/kwt@latest   # or with Go
uv tool install kwt                        # or from PyPI
cd your-repo
kwt          # registers the project and opens the dashboard
```

Single Go binary. Prebuilt macOS, Linux, and Windows archives with checksums are
on [GitHub Releases](https://github.com/kenn-io/kwt/releases). Needs Git 2.20+
and tmux 2.6+ (tmux 3.0+ for pane mode and conversation restore) or Herdr Core.
See [all install options](https://kwt.sh/docs/get-started/install/).

## Workspaces across branches, folders, and PRs

Run parallel branches and coding agents without them editing the same files.
kwt creates isolated Git worktrees, handles bare-container repositories,
registers plain non-Git folders as workspaces, and lists every project in one
live dashboard.

- `kwt add -b <branch>` creates the branch, worktree, and workspace layout in
  one step. Pass `--no-launch` to skip session startup.
- `kwt open <branch> --pane` splits your current tmux window into another
  worktree with a login shell or a configured `--agent`.
- Herdr Core backend: set `backend = "herdr-core"` in `[workspace]` to run
  workspaces without tmux, or manage standalone terminals with `kwt herdr`.
- `kwt workspace` registers plain folders as workspaces, reports `config_trust`,
  and browses local or remote folder trees without registering them.
- `KWT_HOME` keeps config, project registry, saved sessions, and pull-request
  provenance in one isolated directory.

## Agent sessions that survive reboots

Install kwt's hooks once to track live agent status across tmux panes, Rex
panes, and Herdr Core terminals. When a machine reboots or tmux crashes,
`kwt session restore` rebuilds your windows, pane layouts, and running Claude
Code, Codex, and Antigravity CLI (`agy`) conversations.

```sh
kwt agent-hook install --dry-run
kwt agent-hook install

# after a reboot or tmux kill-server:
kwt session restore --all --continue
```

- `kwt agent-hook install` reports `working`, `approval`, `input`, or `done`
  onto tmux panes, Rex panes, and Herdr Core terminals so front ends flag
  sessions that need you. Preserves foreign hooks unless you pass `--replace`.
- `kwt session restore` rebuilds saved tmux windows, pane geometry, working
  directories, and Claude Code, Codex, or `agy` conversations. Without hooks,
  run `kwt session snapshot` while tmux and the agents are running so kwt
  records their panes before shutdown.
- `--continue` asks Codex and Claude Code to pick up turns interrupted when
  tmux stopped, skipping turns waiting for your approval or input and Claude
  Code turns stopped with `Esc`.
- `kwt rex` lists Rex sessions and Program Status records, attaches from an
  ordinary terminal, follows whole sessions with `control --session`, and
  renames, closes, or kills sessions and windows locally or over `REX_SERVER`.

## Remote hosts and multi-machine visibility

Workspaces often live on build boxes, dev servers, and laptops at the same
time. kwt resolves OpenSSH configuration into reviewed routes, holds
generation-bound connection leases, browses remote folders, and syncs advisory
worktree state across machines.

```sh
kwt ssh resolve build.example.com --json
kwt ssh lease build.example.com --host-key-policy review --connection 2 --json
kwt ssh exec build.example.com -- kwt list --json
kwt sync status
```

- `kwt ssh resolve` and `lease` resolve `ssh -G` routes with direct and
  `ProxyJump` hops, stream structured host-key review and Tailscale SSH
  browser-auth prompts, and power `ssh exec` and `ssh copy`.
- Pass `--connection 1..15` to open extra masters past server `MaxSessions`
  limits, override `--compression` or `--forward-agent`, and lease connections
  on native Win32-OpenSSH without WSL.
- `kwt sync` runs a loopback hub (`kwt sync serve`) that you expose over
  private HTTPS so the dashboard shows remote-only branches, differing commits,
  and where dirty files were last seen across your machines.
- `kwt workspace browse` lists child folders and Git roots on local or
  SSH-hosted machines as JSON without registering anything.

## JSON automation and safety boundaries

Scripts and agents drive every operation over JSON with structured error codes
and generation checks. Untrusted branches and contributor pull requests start
inert: hooks, filters, file copies, setup commands, and tmux stay off until you
review and open them.

```sh
kwt add -b fix/flaky-status --no-launch
kwt exec fix/flaky-status -- go test ./internal/status
kwt changes "$(kwt get fix/flaky-status)" --json
kwt list --json
kwt remove -b fix/flaky-status
```

- `kwt list` and `kwt changes`: every worktree carries a `generation` ID that
  changes if the path is recreated. Guard reads and mutations with
  `--expected-generation` and branch on structured error codes.
- `kwt pr import` and `kwt pr attach`: imports a GitHub PR into an inert
  checkout wired to push back to the contributor's branch. `kwt pr attach` runs
  it on a dedicated tmux socket and strips kwt-managed credentials.
- `kwt remove` and `kwt prune`: stops when a checkout is dirty, locked by Git
  (printing Git's lock reason and unlock command), or in use by a live shell or
  agent (listing blocking PIDs). Preview policies with `--dry-run`.
- `kwt doctor --fix`: detects broken Git backlinks, moved repositories, and
  registry drift without changing anything, applies only unambiguous repairs,
  and rescans.

## One daemon, four ways in

An on-demand local daemon coordinates inventory, cross-process locks,
repository trust, and SSH leases on each machine.
[Ghosthub](https://ghosthub.ai) embeds kwt as its workspace backend across
local and SSH hosts, and any script, editor, or Go app can build on the same
interfaces.

- Terminal dashboard (`kwt`, `kwt tui`): manage every local repo, folder
  workspace, and remote fleet host.
- JSON CLI: stable schemas, error envelopes, and exit codes for agents,
  editors, and shell scripts.
- Go packages: `go.kenn.io/kwt` for inventory, removal, inspection, and SSH;
  `go.kenn.io/kwt/worktree` for locked Git worktrees; `go.kenn.io/kwt/rex` for
  reconnectable Rex shells and sessions; `go.kenn.io/kwt/herdrcore` for local
  Herdr Core terminals and PTY streaming.
- Terminal and SSH endpoints: `kwt open --start-session`,
  `kwt herdr list --watch`, `kwt rex control --session`, and
  `kwt ssh lease --json` for custom front ends.

## Get started

- [The guide](https://kwt.sh/guide.md): ten-step walkthrough from registering a
  project to restoring agent sessions, leasing SSH routes, and embedding kwt.
- [Documentation](https://kwt.sh/docs/): commands, JSON fields, configuration
  keys, and design notes. Every page is also served as Markdown.
- [Changelog](https://kwt.sh/docs/changelog.md): release notes and contributors.
- [GitHub](https://github.com/kenn-io/kwt): source, issues, releases.
  Apache-2.0.
