# kwt: Git worktree manager

Isolated Git worktrees for people and coding agents. Give each branch its own
checkout and tmux session. See every worktree across your repositories in one
dashboard, restore Claude Code, Codex, and Antigravity sessions after a reboot,
and script the whole lifecycle with JSON.

Latest release: [v0.10.0](https://kwt.sh/docs/changelog/) (agent hooks,
reboot-safe session restore, pane mode, and Rex bridge).

```sh
go install go.kenn.io/kwt/cmd/kwt@latest
cd your-repo
kwt          # registers the project and opens the dashboard
```

Single Go binary. Prebuilt macOS, Linux, and Windows archives with checksums are
on [GitHub Releases](https://github.com/kenn-io/kwt/releases). Needs Git 2.20+
and tmux 2.1+ (tmux 3.0+ for pane mode and conversation restore). See
[all install options](https://kwt.sh/docs/get-started/install/).

## One worktree and one tmux session per branch

Run five branches or five coding agents in parallel without them touching each
other's files. One command creates the branch, the checkout, and its tmux
session. The dashboard shows every worktree across every repository you have
opened.

- `kwt add -b <branch>` creates the branch, worktree, and tmux layout in one
  step. Pass `--no-launch` to skip tmux.
- `kwt open <branch> --pane` opens a worktree in a new pane in your current tmux
  window. Add `--agent codex` to start an agent inside it.
- `kwt` in any Git repo registers it and opens the dashboard. Plain folders work
  too as directory workspaces.
- `KWT_HOME` stores config, project registry, saved sessions, and pull-request
  records in one directory.

## Keep coding agents visible and reboot-proof

Install kwt's hooks once to track live agent status across tmux panes. When your
machine reboots or tmux crashes, `kwt session restore` brings back your windows,
pane layouts, and running Claude Code, Codex, and Antigravity CLI (`agy`)
conversations.

```sh
kwt agent-hook install --dry-run
kwt agent-hook install

# after a reboot or tmux kill-server:
kwt session restore --all --continue
```

- `kwt agent-hook install` writes `working`, `approval`, `input`, or `done` onto
  each pane so terminal front ends can flag sessions that need you. Preview
  changes first with `--dry-run`.
- `kwt session restore` rebuilds tmux windows, pane geometry, working
  directories, and Claude Code, Codex, or `agy` conversations. Also detects
  running Claude Code and Codex panes started without hooks.
- `--continue` tells Codex and Claude Code to pick up turns cut short when tmux
  stopped, while skipping turns that were waiting for your approval or answer.
- `kwt open mybranch --pane` splits your current tmux window directly into
  another worktree with a login shell or a configured `--agent`.

## Script the full lifecycle with JSON

Agents and scripts never need to scrape the dashboard. Every core command prints
stable JSON and structured errors. Each checkout carries a generation ID that
changes if the path is recreated, so scripts never act on a stale checkout.

```sh
kwt add -b fix/flaky-status --no-launch
kwt exec fix/flaky-status -- go test ./internal/status
kwt changes "$(kwt get fix/flaky-status)" --json
kwt list --json
kwt remove -b fix/flaky-status
```

- `kwt list --json` returns path, branch, commit, `generation`, repository slug,
  and tmux endpoint for every worktree. Reads live state and fails if a refresh
  cannot complete.
- `kwt changes --json` separates staged from working-tree files and includes
  untracked files, renames, deletions, and conflicts. Pass
  `--expected-generation` to guard against a replaced checkout.
- Failures print `{ "error": { "code", "retryable", "details" } }` on stdout and
  one summary line on stderr, so scripts branch on error codes and exit status.
- `kwt open <path> --start-session --json` creates the tmux session detached and
  prints `session_name`, `tmux_socket_name`, and `tmux_attach_mode` for another
  terminal client to attach.

## Untrusted branches start inert

Checking out someone else's branch or importing a pull request should not
execute code on your machine. kwt creates those worktrees with hooks, filters,
file copies, setup commands, and tmux turned off. Review the files with
`kwt changes`, then open the workspace when you are ready.

- `kwt pr import` imports a GitHub pull request into an inert worktree and wires
  `git push` to the contributor's branch. Attach with `kwt pr attach` on an
  isolated tmux socket; `kwt open` and the dashboard refuse imported PRs.
- `kwt remove` stops when a checkout is dirty, locked by Git, or still in use by
  a live shell or agent (and prints the blocking PIDs). `kwt doctor --fix`
  repairs broken metadata and stale registrations safely.

## Use the dashboard, the CLI, or the Go packages

A local daemon starts on demand to coordinate inventory, locks, and SSH leases
across tools. [Ghosthub](https://ghosthub.ai) embeds kwt to manage projects,
worktrees, pull requests, and remote workspaces on local and SSH hosts, and any
client can build on the same interfaces.

- Dashboard (`kwt`, `kwt tui`): browse every registered repo and remote fleet
  host.
- CLI and JSON: stable JSON output, error codes, and exit statuses for agents
  and scripts.
- Go packages: `go.kenn.io/kwt` for services and `go.kenn.io/kwt/worktree` for
  Git worktree lifecycle.
- Local daemon: one per-machine owner for shared inventory, locks, and streamed
  operations.
- tmux and [Rex](https://kwt.sh/docs/reference/cli/#kwt-rex): hand off tmux
  sessions or list, attach, and control Rex terminals locally or over the
  network.
- SSH routes and leases: reviewed OpenSSH routes, multi-connection leases, and
  native Windows OpenSSH support.

## Get started

- [The guide](https://kwt.sh/guide.md): registering a repo, layouts, agent hooks
  and session restore, inspection, pull requests, cleanup, sync, and embedding
  kwt.
- [Documentation](https://kwt.sh/docs/): commands, JSON fields, configuration
  keys, and design notes. Every page is also served as Markdown.
- [Changelog](https://kwt.sh/docs/changelog.md): release notes and contributors.
- [GitHub](https://github.com/kenn-io/kwt): source, issues, releases.
  Apache-2.0.
