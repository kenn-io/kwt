---
title: kwt documentation
description: Technical documentation for kwt, a workspace engine for local and remote coding agents.
---

# kwt documentation

kwt is a workspace engine for local and remote coding agents. One Go binary and
on-demand local daemon manage isolated Git worktrees and plain directory
workspaces, tmux, Herdr Core, and Rex sessions, live coding-agent status hooks
and reboot-safe conversation recovery (Claude Code, Codex, and Antigravity CLI),
inert pull-request checkouts, reviewed OpenSSH connection leases, and
multi-machine fleet visibility.

This site documents the workflows, CLI and JSON contracts, Go packages,
configuration, and design notes. For shorter introductions, start with the
[product overview](https://kwt.sh/) or the [guide](https://kwt.sh/guide/).

## Requirements

- macOS 13 or newer, Linux, or Windows.
- Git 2.20 or newer. `kwt doctor`, `kwt land`, and `kwt prune` require Git 2.31 or newer.
  Checking out an existing branch with `kwt add`, `kwt pr import`, and
  `kwt exec --temp` require Git 2.42.0 or newer on macOS and Linux, or Git for
  Windows 2.53.0.windows.3 or newer.
- Herdr Core (`hc`) for the optional
  [Core workspace backend](workflows/agent-workspaces.md#choose-herdr-core) and
  `kwt herdr` terminal commands.
- tmux 2.6 or newer for the default workspace backend and `kwt tmux`. tmux 3.0
  or newer is required for `kwt open --pane`, `destroy-unattached` handling, and
  `kwt session` conversation saving. tmux 3.2 or newer is required for
  `KWT_TMUX_CLIENT_FEATURES` (3.4 or newer for hyperlink forwarding). Worktree
  commands and Herdr Core workspaces work without tmux.
- Go 1.27.5 or newer for `go install` and source builds.

See [Install](get-started/install.md) for all install options and
[Releases](releases.md) for versioning.

## Where to start

| Goal                                                    | Page                                                      |
| ------------------------------------------------------- | --------------------------------------------------------- |
| Create and open your first worktree interactively       | [Quickstart](get-started/quickstart.md)                   |
| Run coding agents, install hooks, and restore sessions  | [Agent workspaces](workflows/agent-workspaces.md)         |
| Inspect, diagnose, prune, and remove worktrees          | [Worktree lifecycle](workflows/worktree-maintenance.md)   |
| Manage workspaces for non-Git directories               | [Directory workspaces](workflows/directory-workspaces.md) |
| Import a pull request into an isolated checkout         | [Pull-request automation](reference/pull-requests.md)     |
| Compare worktree state across machines                  | [Multi-machine sync](multi-machine-sync.md)               |
| Embed kwt in a Go app, terminal client, or SSH workflow | [Embed and connect kwt](integrations/embedding.md)        |

## Reference and project docs

| Topic                                                                 | Page                                        |
| --------------------------------------------------------------------- | ------------------------------------------- |
| Commands, JSON fields, `kwt rex`, `kwt herdr`, `kwt session`, SSH     | [CLI reference](reference/cli.md)           |
| `config.toml`, `.kwt.toml` trust, backends, layouts, agents, PR setup | [Configuration](reference/configuration.md) |
| Trusted local state and untrusted branch boundaries                   | [Threat model](development/threat-model.md) |
| Architecture behind each boundary                                     | [Design notes](design/index.md)             |
| Release history and contributor acknowledgments                       | [Changelog](changelog.md)                   |

## State and configuration

Global configuration lives at `~/.config/kwt/config.toml`, or
`$KWT_HOME/config.toml` when `KWT_HOME` is set. `KWT_HOME` also holds
`registry.json`, `pull-requests.json`, and saved tmux sessions under `tmux/`,
keeping kwt's state in one directory. Without `KWT_HOME`, `registry.json` is in
the [platform's config directory](reference/configuration.md). Repository-local
`.kwt.toml` files require explicit trust before use (run
`kwt config trust [path]` to review and trust one without opening a workspace).

## Safety boundaries

Worktrees created from existing local or remote branches start inert: kwt skips
repository hooks, setup commands, file copies, and workspace launch until you
review the checkout and open it explicitly. A repository setting with
`setup_unreviewed_checkouts = true` opts in to running its `setup_commands`
once at creation. Pull-request imports run on an isolated tmux socket (or a
protected Herdr Core terminal) and wire `git push` to the contributor's branch.
Removal refuses dirty checkouts, Git-locked worktrees, unreadable worktrees,
and directories in use by a live process or Core workspace. Multi-machine sync
is opt-in and advisory.

## For agents

Every page on this site is also served as Markdown at the same path with a
`.md` suffix, for example `https://kwt.sh/docs/reference/cli.md`, and each HTML
page links to it with `rel="alternate"`. [`/llms.txt`](https://kwt.sh/llms.txt)
indexes the product page, guide, and docs. Machine-readable command output is
documented in the [CLI reference](reference/cli.md).
