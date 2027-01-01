---
type: Reference
title: Configuration
description: Global and repository configuration covers worktree paths, layouts, agents, setup, and trust.
generated: { by: "human:cxi09l", at: "2026-12-27T18:23:05Z" }
---

# Configuration

Use global configuration for machine-wide worktree paths, layouts, agents,
registered projects, directory workspaces, and lifecycle policy. A trusted
repository can override only the settings that are safe to scope to that
repository. Daemon replacement and SSH connection policy are always global.
Multi-machine sync and workspace backend selection are also global-only.

Start with [Agent workspaces](../workflows/agent-workspaces.md) for a practical
layout example or [Multi-machine sync](../multi-machine-sync.md) before enabling
fleet settings. This page defines the complete keys, trust boundaries, and
storage locations.

Global config lives at `~/.config/kwt/config.toml`, or at
`$KWT_HOME/config.toml` when `KWT_HOME` is set. Repository-local overrides live
in `.kwt.toml` and are trust-gated before use. The same directory holds
`pull-requests.json`, saved tmux sessions and the rest of kwt's persistent state.

`registry.json` is there too when `KWT_HOME` is set. It records expiration dates,
checkouts you have not reviewed, and worktrees that are being created. Without
`KWT_HOME`, it is in the platform's config directory:

| Platform | Default `registry.json`                                                                 |
| -------- | --------------------------------------------------------------------------------------- |
| macOS    | `~/Library/Application Support/kwt/registry.json`                                       |
| Windows  | `%AppData%\kwt\registry.json`                                                           |
| Linux    | `$XDG_CONFIG_HOME/kwt/registry.json`, or `~/.config/kwt/registry.json` when it is unset |

The daemon uses the registry of the command that calls it. Set `KWT_HOME` in
every shell or in none, even to `~/.config/kwt`: with it, kwt reads the
`registry.json` there and not the platform's.

`KWT_HOME` is an isolation boundary: kwt never imports registry entries from
the platform config directory automatically. To move an existing installation,
stop other kwt processes and copy its `registry.json` into `KWT_HOME` before
running kwt with the new home. Do not combine two registry files.

kwt works without a global file: it uses the settings below, plus the `grid` and
`focus` layout presets. Reading configuration never creates or changes the
file. A setting that the file leaves out uses its default. The built-in layout
presets are the exception: they apply only when there is no file.

Commands that change configuration, such as `kwt config set`,
`kwt projects add`, `kwt workspace add` and `kwt add`, create or rewrite the
file. They keep every setting, including ones kwt does not know, but they drop
comments and may reorder keys. When the file has a syntax error, they stop and
leave it unchanged.

A syntax error in the file stops every command. The message names the file and
the line, except in `kwt pr` and `kwt changes`, which report only that kwt could
not initialize its configuration. A key that kwt does not know has no effect:
each command prints one warning to stderr with the file and the unknown keys.
`kwt completion` and `kwt agent-hook` leave the warning out.

`kwt config set` also refuses a value that does not fit the setting, such as a
duration without a unit or a global `layouts.default` without a matching preset.
It does not set tables or lists, or the `projects`, `workspaces` and
`pull_request` sections. With `--local` it refuses the global-only sections and
a symlinked `.kwt.toml`. Changing `.kwt.toml` makes it untrusted, so
run `kwt config trust` afterwards. Inside a checkout, `--local` writes the file
at the checkout's root. `kwt config get` fails when a setting has no
value, and says whether the setting is unset or unknown.

The global file is the source of truth for worktree naming, tmux layouts, agent
commands, repository setup rules, and the known project registry.

```toml
[workspace]
backend = "tmux" # or "herdr-core"; machine-wide only
# core_socket = "/absolute/path/to/core.sock" # required for herdr-core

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
idle_timeout = "2h" # 0s disables automatic background shutdown
auto_restart = "newer" # newer or never
replacement_grace = "5m" # must be positive

[ssh]
idle_timeout = "1h" # 0s tears down after the final lease is released

[[layouts.presets]]
name = "quad"
arrange = "even-horizontal"
panes = ["agent:codex", "agent:claude", "agent:roborev", ""]

[[layouts.presets]]
name = "stack"
arrange = "even-vertical"
panes = ["agent:codex", "agent:claude", "agent:roborev", ""]
```

Write durations as text with a unit, such as `"30s"`, `"5m"` or `"2h"`. kwt
refuses a bare number other than `0`.

When kwt cannot use `naming.template`, for example because of a misspelled
variable, it stops before creating a worktree and shows the template error.
Listing and removing worktrees keep working.

The default places newly created worktrees under `~/.kwt/worktrees`. Relative
paths in a trusted repository-local `.kwt.toml` are resolved from that
repository's root. `worktree.basedir` cannot be empty in either file. When the
global value is only a variable, such as `"$WORKTREES"`, and that variable is
empty or not set, commands still work, but kwt refuses to create a worktree there.
With `auto_mkdir = false`, kwt refuses to create a worktree when its base folder
does not exist, or when the parent of a path you pass does not. Folders below an
existing base folder are still created.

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

Each `naming.sanitize_chars` key is literal, case-sensitive text, so `"."`
replaces dots and `"X"` leaves `x` alone. Rules in the global file replace the
two defaults. Rules in a trusted `.kwt.toml` add to the global rules and win
when both name the same text. To set one from the command line, put the text
after the setting name: `kwt config set naming.sanitize_chars.. -` replaces dots
with dashes.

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
table before tmux starts, so command flags live in one local config file. Quote
an agent name containing a dot in TOML, for example `"gpt-4.1"`, and use
`agents.gpt-4.1` as its key in `kwt config set` and `kwt config get`.

`layouts.default` is optional. When it is unset or set to the reserved name
`none`, workspaces launch as a blank single-pane session in the worktree
directory. Repository-local `.kwt.toml` files may also set
`layouts.default = "none"` to opt a single project back into blank sessions
when the global config names a preset. Like all repository-local settings,
`layouts.default` requires a trusted regular `.kwt.toml` file and skips
symlinks.

## Pull request merge drivers

PR imports disable configured merge drivers by default. To retain selected
drivers in newly imported worktrees, list their exact, case-sensitive Git
driver names under `[pull_request]` in the global config.

```toml
[pull_request]
trusted_merge_drivers = ["mergiraf"]
```

Set this key by editing the global `config.toml` directly. `kwt config set`
refuses `pull_request` keys. The value must be a TOML array of strings, each an
exact driver name. Any other type is a malformed policy, and `kwt pr import`
then refuses to create a fresh imported worktree with an error that names the
key. Other commands, including re-opening an existing import, keep working.

Only the global config grants this trust. Git can also run a listed driver
when a pull request's own attributes select it, so list only drivers safe to
run on contributor files. Filter and diff drivers and hooks stay disabled
during import. The setting applies to worktrees imported after you change it.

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
refuses direct scalar writes that would corrupt it. kwt reads the historical
string-encoded value `projects = '[]'` as an empty list. Other malformed project
values still fail validation.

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

## Repository config trust

kwt ignores a repository's or directory workspace's `.kwt.toml` until you trust
its current contents. Trust is stored by file path and SHA-256 in
`trusted_configs.json` in the kwt config directory, so editing the file makes
it untrusted again. Commands that use the current repository's settings read the
`.kwt.toml` at the root of the current checkout, from any folder inside it. They
ignore a `.kwt.toml` in a subfolder, and one that is a symlink. In a terminal, `kwt open` shows the file and asks. Guarded
and `--start-session` opens never ask; they skip an untrusted file.

`kwt config trust [path]` shows the file and records trust if you agree. The
path is the repository or workspace directory, or the `.kwt.toml` itself. It
defaults to the root of the current checkout, or to the current directory outside
a checkout. Without a terminal, the command requires `--yes`, which records trust
without showing the file. The dashboard never asks: its warning line names an
untrusted file that it skipped.

The prompt numbers the lines, folds long runs of blank lines and spaces, and shows invisible
characters as codes such as `\u202e`. It cannot show a whole file over 4 KiB, so it
does not offer to trust one. Read such a file yourself, then use `--yes`.

The command refuses a file with a syntax error, and the message names the line.

`kwt projects --json` and `kwt workspace list --json` report each entry's
`config_trust`:

| Value       | Meaning                                                    |
| ----------- | ---------------------------------------------------------- |
| `trusted`   | kwt applies the file as it is now.                         |
| `untrusted` | kwt skips the file until its current contents are trusted. |
| `unsafe`    | The path is a symlink or not a regular file; kwt skips it. |

Entries without a `.kwt.toml` omit the field. Reading the status never prompts
or changes trust.

## Repository setup

Optional repository settings can copy files or run commands when `kwt add -b`
creates a new branch and worktree:

```toml
[[repository_settings]]
repository = "~/code/myapp"
basedir = "./worktrees"
copy_files = ["config/local.toml", ".vscode"]
setup_commands = [
  "npm install",
  'printf "branch=%s\npath=%s\n" "{{.Branch}}" "{{.Path}}" > .worktree-info',
]
```

`basedir` overrides `worktree.basedir` for the matching repository. A relative
`basedir` starts at the repository's main checkout, so the example always uses
`~/code/myapp/worktrees`, even when you run `kwt add` in a subfolder or in
another worktree. If `basedir` is inside the checkout, tell Git to ignore it. For
the example above, add `worktrees/` to `.gitignore`.

kwt refuses to create a worktree inside the repository's Git directory, such as
`.git` or `.bare`, when any `basedir` leads there, relative or absolute. Git
keeps its own files there and can delete worktrees placed among them.

In a bare repository without a main checkout, a relative `basedir` starts at the
repository's own folder, which is also its Git directory. There kwt refuses only
the `worktrees` folder, in any letter case, so `./worktrees` does not work. Use
another folder, such as `../worktrees`.

kwt also refuses a `basedir` that goes through a symlink committed to the
repository, because the repository's contents would then choose where kwt writes.
Your own symlinks work if you do not add them to Git and they do not lead through
a committed symlink.

Template variables include `Host`, `Owner`, `Repository`, `FullPath`, `Branch`,
`Hash`, and `Path`. Quote variables in shell commands when values may contain
spaces. `repository` matches that exact path first, so its folder names can contain
brackets. It may also be a glob such as `**/acme/widget` or `~/code/*`;
trusted repository-local glob selectors remain repository selectors rather than
being resolved as paths beneath that repository. In the global config, a glob may
also start with a variable, as in `$HOME/code/*`. When the variable is not set,
such a glob matches nothing.

Only the first entry that matches a repository applies, and entries are not
combined. When a project's trusted `.kwt.toml` has entries, kwt tries them in
this order:

1. Global entries that name one repository, without a wildcard.
2. Entries in the project's `.kwt.toml`.
3. Global entries with a wildcard, such as `~/code/*`.

An entry in the project's file replaces a global entry for the same `repository`.
Within each group, and in every other project, the order in the file decides, so
put an entry for one project above a general one.

Setup commands run without `KWT_GITHUB_TOKEN`, `KWT_FLEET_TOKEN`, and the
configured fleet token variable, because tools such as package installers run
programs you did not write.

kwt prints each setup command when it starts and streams its output to stderr. A
failing command is a warning, and the remaining commands still run. kwt goes on
as soon as the command itself exits, so a server started with `&` keeps running
and does not hold up `kwt add`. If a script captures kwt's stderr through a pipe,
redirect that server's output, or the pipe stays open until the server stops.
The dashboard hides setup output and shows only what failed or was skipped. When
a command fails, the message names a private log in `$KWT_HOME/cache` with the
output of that setup run. kwt keeps the log until you delete it.

Setup commands of several new worktrees can run at the same time. A command that
changes something the worktrees share, such as the primary checkout, the
repository's Git configuration, or a database, must therefore allow that or take a
lock of its own, for example with `flock`.

`copy_files` takes paths and glob patterns from the root of the primary checkout.
A leading `./` is optional: `./.env` and `.env` match the same file.
A matching folder is copied with everything in it, so `*` and `.*` also bring
whole folders such as `node_modules` or `.venv`. New files and folders get no
more access than the originals, so a private file stays private, and executable
bits are kept. kwt prints a warning for a pattern that matches nothing and for
a match that is not a regular file, such as a named pipe. Wildcards and folder
copies do not follow links to folders; name the link itself, as in
`copy_files = ["shared-config"]`, to copy what it leads to. That works only for a
link that Git does not track. A tracked link is already in the new worktree, so
name the folder it leads to instead.

These are never copied, and kwt prints no message for them:

- Files that Git tracks in the new worktree. They keep the version from the
  branch you started from.
- The `.git` at the top of the primary checkout, and everything below it.
- Other worktrees of the same repository, such as those under `./worktrees`,
  even when a link leads into them.

A bare repository has no checkout to copy from, so kwt prints a warning and
copies nothing.

kwt writes only inside the new worktree. If a symlink in the new worktree leads a
match outside it, kwt skips that file and prints a warning.

With `kwt add -b --take`, kwt copies `copy_files` from the primary checkout,
then applies the selected changes, then runs `setup_commands`. If a copy changes
or adds a file you selected, kwt names that file, removes the new worktree and
branch, and skips `setup_commands`.
Ignored, untracked files are not selected and can still be copied.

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

These checkouts hold files you have not reviewed, and commands such as
`npm install` or `make` run programs those files supply. Opt in only for a
repository whose branches and pull requests you would run that way.

The key enables only `setup_commands`; `copy_files` never applies here. Setup
runs once, from the new worktree, after checkout, and not on a repeated import
or a later `kwt open`. Templates render as they do for `kwt add -b`, which is
unchanged. For a branch name with shell-special characters (anything other than
letters, digits and `._-/+=@,%#`, or not starting with a letter or digit),
commands that use the branch or path are skipped with a warning; other
commands still run. A multi-line command is also skipped when the branch or path appears after its
first line, because a branch named `EOF` there could end a here-document
early; write such text with `printf` instead.
Output goes to stderr, a failing command is a warning, the remaining commands
still run, and the worktree is kept. kwt-managed credentials are removed from
the setup environment.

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

## Disk cleanup config

`[cleanup]` controls build-output cleanup and shared Go build cache limits. All
`[cleanup]` settings are global-only; values in repository-local `.kwt.toml`
files are ignored. Per-repository clearable build output folders are listed
under `[[repository_settings]]` via `build_output`:

```toml
[cleanup]
keep_warm = 2
go_cache_max_size = "50GB"

[cleanup.auto]
enabled = false
idle = "3d"
check_interval = "15m"

[[repository_settings]]
repository = "~/code/myapp"
build_output = ["node_modules", "target", ".venv"]
```

When `[cleanup.auto] enabled = true`, the kwt daemon stays alive past its
normal idle timeout and runs periodic build-output sweeps every
`check_interval` (minimum `1m`). Automatic sweeps clean only configured,
ignored build-output folders in clean, idle, inactive worktrees and append each
deletion to `$KWT_HOME/cleanup/history.jsonl` (viewable with `kwt clean --log`).
Toggling `cleanup.auto.enabled` or changing `check_interval` takes effect
without restarting the daemon.

- `keep_warm` (default `0`): keep the N most recently active worktrees of each
  repository warm during `kwt clean`.
- `go_cache_max_size` (default unset): opt-in maximum Go build cache size; when
  exceeded and no Go build process is running, `kwt clean` wipes the entire
  shared Go build cache with `go clean -cache` (rather than selectively
  trimming entries).
