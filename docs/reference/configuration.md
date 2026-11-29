# Configuration

Use global configuration for machine-wide worktree paths, layouts, agents,
registered projects, directory workspaces, and lifecycle policy. A trusted
repository can override only the settings that are safe to scope to that
repository. Daemon replacement and SSH connection policy are always global.
Multi-machine sync is optional and also global-only.

Start with [Agent workspaces](../workflows/agent-workspaces.md) for a practical
layout example or [Multi-machine sync](../multi-machine-sync.md) before enabling
fleet settings. This page defines the complete keys, trust boundaries, and
storage locations.

Global config lives at `~/.config/kwt/config.toml`, or at
`$KWT_HOME/config.toml` when `KWT_HOME` is set. Repository-local overrides live
in `.kwt.toml` and are trust-gated before use. When `KWT_HOME` is set, that same
directory also holds `registry.json` and `pull-requests.json`, isolating kwt's
persistent state as a unit. Without it, each store follows its documented
platform config-directory behavior.

`KWT_HOME` is an isolation boundary: kwt never imports registry entries from
the platform config directory automatically. To move an existing installation,
stop other kwt processes and copy its `registry.json` into `KWT_HOME` before
running kwt with the new home. Do not combine two registry files.

The global file is the source of truth for worktree naming, tmux layouts, agent
commands, repository setup rules, and the known project registry.

```toml
[worktree]
basedir = "~/.kwt/worktrees"
auto_mkdir = true

[naming]
template = "{{.FullPath}}/{{.Branch}}"

[naming.sanitize_chars]
"/" = "-"
":" = "-"

[agents]
codex = "codex"
claude = "claude"
roborev = "roborev tui"

[layouts]
# default = "quad"  # unset or "none" = blank single-pane session
auto_launch_on_add = true

[daemon]
idle_timeout = "2h"        # 0s disables automatic background shutdown
auto_restart = "newer"     # newer or never
replacement_grace = "5m"  # must be positive

[ssh]
idle_timeout = "1h"        # 0s tears down after the final lease is released

[[layouts.presets]]
name = "quad"
arrange = "even-horizontal"
panes = ["agent:codex", "agent:claude", "agent:roborev", ""]

[[layouts.presets]]
name = "stack"
arrange = "even-vertical"
panes = ["agent:codex", "agent:claude", "agent:roborev", ""]
```

The default places newly created worktrees under `~/.kwt/worktrees`. Relative
paths in a trusted repository-local `.kwt.toml` are resolved from that
repository's root; a repository-local `worktree.basedir` cannot be empty.
For a detected bare-container repository (`.bare/` with a checked-out `main/`
worktree), generated paths preserve the repository's flat sibling layout
instead: the container is the base and the sanitized branch name is the
directory name. An explicit command-line path still takes precedence.
Repository-local path fields cannot reference environment variables, including
`naming.template` and `naming.sanitize_chars` replacements. Generated paths
influenced by repository-local naming are not environment-expanded after
rendering, so a template cannot synthesize a reference. Environment expansion
remains available for paths in the global configuration and for explicit
command-line paths. In a global naming template, expansion applies only to
literal template text, preserving Go template variables inside actions.
Global `naming.sanitize_chars` replacement values expand before branch
sanitization.

Daemon and SSH lifecycle policy is global-only. Repository-local `.kwt.toml`
files never control daemon lifetime, replacement, connection persistence, or
authority. `daemon.idle_timeout`
applies only to the detached background daemon; `kwt serve` stays active until
it is stopped. With `auto_restart = "newer"`, a newer compatible kwt binary
drains and replaces an older daemon, while an older binary continues using a
newer daemon. `auto_restart = "never"` disables automatic version replacement.
`ssh.idle_timeout` keeps an unleased OpenSSH master warm for one hour by
default. Zero requests immediate teardown; negative values are invalid.

Resolved worktree and directory-workspace paths cannot contain `#`, which tmux
reserves for format expansion. kwt rejects such paths before creating or
registering a workspace.

Pane entries are shell commands. `agent:<name>` expands through the `[agents]`
table before tmux starts, so command flags live in one local config file.

`layouts.default` is optional. When it is unset — or set to the reserved name
`none` — workspaces launch as a blank single-pane session in the worktree
directory. Repository-local `.kwt.toml` files may also set
`layouts.default = "none"` to opt a single project back into blank sessions
when the global config names a preset.

## Project registry

The dashboard lists worktrees from the configured base directory, the current
launch repository, and registered projects. Running `kwt` inside a repository
registers or refreshes that repository so future dashboard launches can find its
worktrees from anywhere.
Automation and graphical clients can perform the same explicit registration
without opening the dashboard by running `kwt projects add <path> --json`.
They can unregister that metadata with `kwt projects remove <path> --json`;
the command never deletes repository, worktree, or tmux-session data. The
project registry is structured metadata, so `kwt config set projects ...`
refuses direct scalar writes that would corrupt it. On startup, kwt also
repairs the historical string-encoded empty value `projects = '[]'` to the
canonical empty array. Other malformed project values still fail validation.

Project entries are discovery metadata, not worktree-creation policy:

```toml
[[projects]]
repository = "github.com/kenn-io/kwt"
name = "kwt"
path = "~/code/kwt"
last_touched = "2026-07-04T12:00:00Z"
```

Project refreshes update these known fields without discarding additional
fields written by a newer kwt version.

## Directory workspaces

Plain directories registered as tmux workspaces, independent of any Git
worktree:

```toml
[[workspaces]]
name = "notes"
path = "~/notes"
```

Paths are expanded and symlink-resolved on load. Entries are machine-level
configuration: repository-local `.kwt.toml` files cannot set them, and they are
never published over multi-machine sync. Manage entries with
`kwt workspace add|list|remove` rather than editing the file; see
[Directory workspaces](../workflows/directory-workspaces.md) for the workflow.

## Repository setup

Optional repository settings can copy files or run commands when `kwt add -b`
creates a new branch and worktree:

```toml
[[repository_settings]]
repository = "~/code/myapp"
basedir = "./worktrees"
copy_files = ["templates/.env.example"]
setup_commands = [
  "npm install",
  'printf "branch=%s\npath=%s\n" "{{.Branch}}" "{{.Path}}" > .worktree-info',
]
```

Template variables include `Host`, `Owner`, `Repository`, `FullPath`, `Branch`,
`Hash`, and `Path`. Quote variables in shell commands when values may contain
spaces. `repository` may also be a glob such as `**/acme/widget`; trusted
repository-local glob selectors remain repository selectors rather than being
resolved as paths beneath that repository.

Existing local and remote branches and PR imports skip `copy_files` and
`setup_commands` by default, including when you later open or attach to the
workspace. Run any desired project bootstrap explicitly after reviewing the
checkout.

Remote-only multi-machine sync skips repository setup (`copy_files` and
`setup_commands`) because the branch name is reported by another host. Run any
project bootstrap command manually after syncing if that branch needs it.

### Setup for existing branches and PR imports

Set `setup_unreviewed_checkouts = true` on a repository setting to also run its
`setup_commands` when kwt creates a worktree with `kwt add <branch>`,
`kwt add --from <ref> <branch>`, the dashboard's `b` picker, or a new
`kwt pr import`:

```toml
[[repository_settings]]
repository = "~/code/myapp"
setup_unreviewed_checkouts = true
setup_commands = [
  "git fetch",
  'printf "branch=%s\npath=%s\n" "{{.Branch}}" "{{.Path}}" > .worktree-info',
]
```

Those checkouts contain files you have not reviewed, and setup commands may
deliberately run programs from them: `npm install`, `make`, or a project script
executes whatever the branch or pull request supplies. Set the key only for a
repository whose branches and pull requests you would run that way. Existing
configurations are unchanged; without the key these paths still run nothing.

The key enables only `setup_commands`. On these paths kwt never applies
`copy_files` and keeps the unreviewed marker. The key itself launches no tmux
workspace or layout: an existing-branch worktree waits until you open it, and a
PR import starts its protected session only when you pass
`kwt pr import --start-session`. Setup runs once, after the checkout exists;
a repeated import of the same pull request, or a later `kwt open`, does not run
it again.

On these paths template fields such as `{{.Branch}}` and `{{.Path}}` become
references to shell variables that hold the actual values, so branch names and paths stay data and
cannot become shell syntax. Write them inside double quotes, as in the example.
Inside single quotes the reference stays literal and is not expanded, and
template conditionals see the reference rather than the value; test the value
in the shell command instead. This covers template values only: kwt does not
inspect or reject the rest of your command text. If a command's template is
malformed, kwt warns and skips that command. A failing command also warns;
the remaining commands still run and the worktree is kept. kwt-managed
credentials are removed from the setup environment. `kwt add -b` keeps its
existing template rendering.

## Multi-machine sync config

Multi-machine sync is an opt-in subsystem. The public command namespace is
`kwt sync`, and the config section is `[fleet]`. All `[fleet]` settings must be
set in the global `config.toml`; values in repository-local `.kwt.toml` files
are ignored.

```toml
[fleet]
enabled = true
host_id = "host-a"
hub_url = "https://host-a.example"
token_file = "~/.config/kwt/fleet.token"

[fleet.hub]
listen_addr = "127.0.0.1:8787"
store_path = "~/.local/share/kwt/fleet/state.json"
```

Plain `http://` hub URLs and hub listeners are accepted only for loopback
hosts. Loopback client requests bypass environment HTTP proxies. Every
multi-machine hub URL must use HTTPS, commonly by serving the loopback hub
through a private TLS endpoint.

See [Multi-machine sync](../multi-machine-sync.md) for the user-facing workflow
and [Multi-machine sync architecture](../design/multi-machine-sync.md) for the
wire protocol and hub behavior.
