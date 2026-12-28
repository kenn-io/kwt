---
title: Changelog
description: Release history for kwt
---

# Changelog

## 0.12.0

<small>2026-12-28</small>

kwt 0.12.0 adds worktree expiration management (`kwt expire`), fast-forward
landing checks (`kwt land --check`), seeding new worktrees from staged or
on-disk edits (`kwt add -b --take`), parallel `setup_commands` across worktrees,
scoped worktree diffs (`kwt diff`), remote, subdirectory-relative, and
disposable execution (`kwt exec --on`, `--relative`, and `--temp`), structured
JSON and agent-status output for `kwt herdr`, the `go.kenn.io/kwt/herdrcore` Go
client, and broad safety and reliability hardening across removal, pruning,
doctor, configuration, tmux, session restore, SSH, daemon, and multi-machine
sync.

### Worktree creation, expiration, diffing, and landing

- Manage worktree expirations with `kwt expire <worktree> <duration|never>`,
  accepting an exact branch in the current repository or an absolute path.
  `kwt list --json` now reports `expires_at`, and `kwt add --expires` and
  `kwt expire` reject overly large day counts that previously wrapped into the
  past. `kwt prune --expired` now keeps detached worktrees whose commit is
  unreachable from any branch, tag, or stash (reporting `unreachable_commit`,
  even with `--force`) and names the live branch or commit in reports.
- Check for fast-forward blockers between two registered worktrees of the same
  repository with `kwt land --check <source> --into <target>`. It reports
  uncommitted changes in the source checkout and target edits that overlap paths
  changed by the source's commits.
- Seed a new worktree with selected changes from your current checkout using
  `kwt add -b <branch> --take :PATH` (staged) or `--take .:PATH` (on disk). The
  new branch starts at `HEAD`, changes arrive unstaged without modifying the
  source checkout, private file permissions are preserved, and `--take` is
  refused inside unreviewed checkouts or imported pull requests.
- Set up several worktrees of one project in parallel. `kwt add` releases the
  project claim while `setup_commands` run so setups execute side by side and
  `kwt open` on sibling worktrees proceeds without waiting. `kwt add` also
  prints each setup command as it starts, streams its output, returns cleanly
  even if a command backgrounds a child process, and logs failed setup output.
- Compare selected paths in a worktree against a local commit with
  `kwt diff --from <commit> --path <dir>` using `--stat` or `--patch`. Output
  includes committed, staged, and untracked changes and counts changed paths
  outside the filter.

### Remote, relative, and disposable execution

- Run a command in an existing worktree on another host over SSH with
  `kwt exec --on <host> project:branch -- <command>`, returning its output and
  exit status (requires `kwt` on the remote `PATH`; pass secrets on stdin).
- Start commands in the matching subdirectory of the target worktree with
  `kwt exec --relative` when both worktrees belong to the same repository.
- Run commands in a disposable detached checkout with
  `kwt exec --temp [--rev <rev>] [--keep] -- <command>`. kwt removes the
  checkout on exit unless `--keep` is passed, and `kwt sync publish` skips
  temporary checkouts.
- `kwt exec` now sets `PWD` to the selected worktree, leaves `Ctrl+C` handling
  to the child process, omits redundant `Error: exit status 1` trailers, and
  fails explicitly when `--stay` cannot start its shell.

### Herdr Core terminals and Go client

- Added the [`go.kenn.io/kwt/herdrcore`](https://pkg.go.dev/go.kenn.io/kwt/herdrcore)
  Go package so Go applications can manage local Herdr Core terminals and stream
  input, output, and resizes without a TTY.
- Detached `kwt herdr run`, `rename`, and `kill` now support `--json`. When kwt
  loses Core's reply to a mutation, `--json` exits with status `4` without
  retrying so callers can inspect `kwt herdr list --all` first.
- `kwt herdr list --watch --agent-status` surfaces agent progress and status
  changes while a terminal stays live, and JSON output adds `status_ms`,
  `reported`, and `progress`.
- `kwt herdr attach`, `kill`, and `rename` treat Core addresses such as `t7`
  strictly (use `--pattern` to match address-like labels), prefer exact
  identifiers or names over partial matches, handle restarted names alongside
  finished records, and leave pending launches untouched (pointing to `hc get`).
  `kwt list` now warns when Herdr Core cannot be read.

### Safety, selection, and removal hardening

- Commands now act strictly on the worktree named: exact branches,
  `project:branch`, and absolute paths win over partial matches without falling
  back. `exec`, `cd`, `get`, and `open` reject extra or empty names, and `list`
  and `status` reject positional arguments.
- `kwt remove` deletes without asking only on an exact branch name or absolute
  path; partial matches open the picker (or list candidates and exit `1` without
  a terminal). `kwt remove` now works outside a repository, refuses empty names
  and `--force-delete-branch` without `-b`, stops the worktree's own session on
  `--force`, deletes only the selected branch under `-b`, and clearly explains
  every refusal and how to clear it.
- `kwt remove` and `kwt prune` now refuse to delete a worktree that contains a
  nested registered worktree (same or another registered repository, even with
  `--force`), has a rebase, merge, cherry-pick, revert, bisect, or `git am` in
  progress, or holds edits to files marked `--skip-worktree` or
  `--assume-unchanged`. `kwt remove` also catches untracked files even when
  `status.showUntrackedFiles=no`, and `kwt prune` skips worktrees used by a live
  process and reports a skip reason for every kept entry.
- Deleting a worktree with `d` in the dashboard now closes its running tmux
  session once all other removal checks pass, keeps queued deletions and error
  messages visible, and asks before quitting while mutations are still in
  flight.
- Protected private files, tokens, and encrypted checkouts: `copy_files` and
  `--take` preserve restrictive file modes; kwt strips its own tokens
  (`KWT_GITHUB_TOKEN`, `KWT_FLEET_TOKEN`, and configured fleet token variables)
  from setup commands, hooks, `exec`, and launched shells; credentials embedded
  in remote URLs are redacted from output and daemon state; `gh` is queried
  specifically for `github.com`; and Git-filtered files in unreviewed checkouts
  cannot be committed unfiltered.
- `copy_files` now accepts leading `./`, preserves executable bits, copies
  matched directories recursively, skips overwriting tracked files or reading
  named pipes, and warns on unmatched patterns. A relative `basedir` in
  `repository_settings` now resolves from the main checkout and refuses `.git`,
  `.bare`, and committed symlinks.
- Hardened pull-request imports: `kwt pr` accepts `ssh.github.com:443` and
  `github.com:22`, bounds GitHub API waits (30s) and fetch stalls (2m) without
  blocking other repositories, records review on `kwt pr attach` so
  `kwt exec --on` works smoothly, keeps moved, copied, and nested imports
  protected, supports re-binding moved checkouts via `kwt pr attach <new-path>`,
  and cleans up interrupted imports that left no directory behind.
- Hardened `kwt doctor` and discovery: one unresponsive repository (such as a
  sleeping network share) is bounded to one 12-second wait and shown as
  unreadable instead of emptying listings; moved or recreated folders without a
  valid `.git` file are refused instead of reading a parent checkout; worktrees
  taken over by another clone no longer break listings; and `kwt doctor` caches
  per-repository inspection, formats copy-pasteable commands on single lines,
  replaces outdated registry entries on `--fix`, and keeps unreachable or
  single-copy worktrees under **Needs review**.

### Sessions, tmux, configuration, daemon, SSH, and sync

- `kwt session restore` now preserves agent launch limits: unknown launch flags
  drop permissive approval flags and report both, and Codex sandbox/approval
  flags tighten to the last turn's policy (`-a on-failure` becomes
  `-a on-request`) and never loosen. Restores also survive moved worktrees
  (`git worktree move`), renamed branches, tabs/newlines in folder names, and
  `#(command)` strings in names, and refuse another account's tmux socket
  folder on shared machines.
- `kwt tmux run` runs detached by default (`--no-detach` attaches), keeps
  finished sessions until `kwt tmux kill` unless `--auto-cleanup` is passed,
  and works with trailing `#` comments and `#` in folder names (while still
  refusing `#[`). `kwt tmux list` adds a `STATUS` column (`finished` and
  `exit_status` in JSON and CSV), `--watch` rejects `--json`/`--csv`, and
  `kwt tmux kill` fails non-interactively without `--yes`.
- Stricter configuration handling: kwt warns on stderr about unknown keys in
  `config.toml`, reports file and line numbers on syntax errors, refuses
  unitless durations (except bare `0`), empty `worktree.basedir`, and invalid
  `naming.template` values, skips symlinked `.kwt.toml` files, applies only the
  first matching `repository_settings` entry (exact global, then trusted local
  `.kwt.toml`, then global wildcard), allows dots in `[agents]` names (such as
  `gpt-4.1`), avoids rewriting `config.toml` on read-only commands, and formats
  the `.kwt.toml` trust prompt with line numbers, invisible-character escapes,
  and a 4 KiB review cap.
- `kwt status` now reports `clean` instead of `up to date`, displays `PATH` for
  global or detached rows and `AHEAD/BEHIND` when non-zero, appends five columns
  to CSV output (`untracked`, `staged`, `conflicts`, `repository`, `path`),
  validates `--filter` and `--sort`, skips taking Git's index lock, and keeps
  listing siblings when a worktree folder is missing. `kwt open --json` now
  returns the standard structured `error` object on failure.
- Daemon, SSH, sync, and shell improvements: clients verify daemon identity on
  every connection; daemon restarts wait cleanly for the previous owner; full
  disks report which filesystem needs space; SSH prompts prefix the prompting
  host (`[host] Prompt:`) and close cleanly on daemon shutdown; `kwt sync`
  verifies the hub holds the bearer token before sending it, rejects redirects,
  closes stalled hub requests, uses a persistent `machine-id` file, and
  improves `kwt sync forget` errors; `kwt rex` refuses HTTP redirects; tab
  completion skips shell-syntax names, never triggers trust prompts, and bounds
  slow drives to 5 seconds; invisible control/bidirectional characters are
  escaped in human output; macOS matches case and Unicode variants; and Codex
  hooks now show human-readable names.

### Upgrade notes

- **Multi-machine sync:** update `kwt` on the hub machine before updating
  clients. Updated clients check that the hub holds the same token before
  sending it and do not sync with older hubs. If `hub_url` redirects, point it
  at the final URL.
- **Configuration validation:** `config.toml` files containing unitless
  durations (such as `idle_timeout = 7200`), an empty `worktree.basedir`, or an
  invalid `naming.template` now fail fast instead of silently falling back. Fix
  them with `kwt config set` (for example `kwt config set daemon.idle_timeout 2h`).
- **Scripts using `kwt remove`, `kwt tmux`, or `kwt status --csv`:**
  - Pass an exact branch name or absolute path to `kwt remove`; partial matches
    no longer delete non-interactively.
  - Pass `--yes` to `kwt tmux kill` in scripts; piped input such as `echo y |`
    no longer confirms. `kwt tmux run` now starts detached by default
    (`--no-detach` attaches) and keeps finished sessions unless `--auto-cleanup`
    is set; `kwt tmux list --csv` adds `finished` and `exit_status` columns.
  - `kwt status --csv` adds `untracked`, `staged`, `conflicts`, `repository`,
    and `path` after `last_activity`; update parsers that expect 8 columns.
- **Parallel `setup_commands`:** `kwt add` no longer serializes `setup_commands`
  across worktrees of the same project. Add your own locking if setup commands
  modify shared state such as a database or the main checkout.
- **Herdr Core and Rex:** `kwt herdr kill`, `rename`, and `attach` treat
  Core addresses strictly once gone; pass `--pattern` to search labels for
  address-like text. `kwt rex` and `go.kenn.io/kwt/rex` refuse HTTP redirects;
  set `REX_SERVER` to the final URL.
- **Dashboard, hooks, and non-default state directories:** restart or allow the
  daemon to upgrade so dashboard `d` can close running sessions; reinstall
  Codex hooks (`kwt agent-hook uninstall --agent codex && kwt agent-hook install --agent codex`)
  to pick up named hooks (and rerun `kwt agent-hook install` on Windows if the
  path to `kwt` has a space or apostrophe); and run `kwt doctor --fix` if
  earlier removals on macOS, Windows, or custom `XDG_CONFIG_HOME` left stale
  registry entries behind.

### Dependencies

- Updated `go.kenn.io/kit` to `v0.74.0`.

### Contributors

Thanks to everyone who contributed to 0.12.0:
[@cpcloud](https://github.com/cpcloud),
[@cxi09l](https://github.com/cxi09l),
[@mariusvniekerk](https://github.com/mariusvniekerk),
[@rodboev](https://github.com/rodboev),
[@salmonumbrella](https://github.com/salmonumbrella), and
[@wesm](https://github.com/wesm).

[Compare v0.11.1...v0.12.0](https://github.com/kenn-io/kwt/compare/v0.11.1...v0.12.0)

## 0.11.0

<small>2026-12-06</small>

kwt 0.11.0 adds an opt-in Herdr Core workspace backend and standalone Core
terminal commands, expands Rex session lifecycle management and exposes the
`go.kenn.io/kwt/rex` Go client, extends agent status hooks to Rex and Herdr
Core while protecting hooks managed by other tools, adds `.kwt.toml` trust
reporting and `kwt config trust`, and isolates unreadable worktrees and stalled
daemon refreshes.

### Herdr Core workspaces and terminals

- Run workspaces in Herdr Core instead of tmux by setting
  `backend = "herdr-core"` and an absolute `core_socket` path in `[workspace]`
  in the global config. `kwt add`, `kwt open`, registered directory workspaces,
  PR workspaces, and the dashboard work without tmux. tmux stays the default,
  and Core workspaces reject multi-pane layouts.
- Start long-running commands in Herdr Core terminals with `kwt herdr run`, and
  manage them with `kwt herdr list`, `kwt herdr attach`, and `kwt herdr kill`.
- `kwt herdr list --json` includes each terminal's `title`, `turn`, status
  `kind`, `msg`, and `title`, and child `records`. Pass `--include-unmanaged`
  to include local terminals kwt did not start; `attach` and `kill` still act
  only on terminals kwt manages.
- Rename a managed Herdr Core terminal with
  `kwt herdr rename <terminal> -- <name>`. The terminal keeps its address and
  Core name; workspace terminals and empty names are refused.
- `kwt herdr list --watch` follows Core's event stream and prints a new listing
  only when a reported change alters the output, without polling every five
  seconds. It exits non-zero when Core goes away.

### Rex session lifecycle and Go client

- `kwt rex ls --json` adds a top-level `sessions` array (including sessions
  with no windows, with `active_window_id` and `windows`) and per-terminal
  OSC 7501 `statuses` records when supported by the Rex server.
- Follow an entire Rex session with `kwt rex control --session SESSION_ID`,
  which rereads the session when a pane's Program Status changes and accepts
  window switching, creation, closing (with an explicit `window_id`), and
  session or window renaming. `kwt rex attach --session SESSION_ID` attaches
  without scanning every session.
- Rename, close, or kill Rex sessions and windows with `kwt rex rename`,
  `kwt rex close`, and `kwt rex kill`, supporting `--json` output. They exit
  with status `3` when the target does not exist, and `kill` exits with status
  `4` when the connection drops after dispatching `session.destroy`.
- Go applications can import `go.kenn.io/kwt/rex` to create, reattach to,
  rename, close, and kill Rex shells and sessions. Keyed creates require a
  server that negotiates API revision 31.

### Agent hooks

- `kwt agent-hook` reports agent status via OSC 7501 child Program Status
  records (`id=kwt`) when an agent runs directly inside a Rex pane or Herdr
  Core terminal (`HC_TERMINAL_ID`), as well as tmux panes, without disturbing
  the root record or nested tmux behavior. Front ends such as Ghosthub can show
  when Claude Code, Codex, or `agy` is working, waiting, or done there.
- `kwt agent-hook install` and `kwt agent-hook uninstall` leave hooks managed by
  another tool (such as Skillshare or dotfiles) intact, name the owner, and
  exit non-zero. Pass `--replace` to take them over or remove them.
- `kwt agent-hook status` reports hooks owned by another tool as present but
  not owned by kwt, in a `foreign` array with `--json`, instead of failing.

### Configuration, trust, and setup

- `kwt projects --json` and `kwt workspace list --json` report `config_trust`
  as `trusted`, `untrusted`, or `unsafe` for entries that have a `.kwt.toml`.
  Entries without the file omit the field.
- Trust a repository's or directory workspace's `.kwt.toml` without running
  `kwt open` using `kwt config trust [path]`, which shows the file and records
  trust if you agree. Without a terminal it refuses unless you pass `--yes`.
- Set `setup_unreviewed_checkouts = true` in `[[repository_settings]]` to run
  `setup_commands` for worktrees created by `kwt add <branch>`,
  `kwt add --from`, the dashboard `b` picker, and `kwt pr import`. The setting
  is off by default because these checkouts hold unreviewed files. `copy_files`
  still never applies to them.

### Resilience, diagnostics, and fixes

- A worktree whose `.git` file stalls on a permission prompt (such as macOS
  TCC) or fails with a permission or I/O error no longer blocks `kwt list`,
  `kwt status`, `kwt doctor`, `kwt prune`, `kwt remove`, or dashboard refreshes
  for other worktrees. kwt reports that worktree as `unreadable`, and commands
  that modify worktrees refuse it by name.
- A stalled daemon inventory refresh no longer leaves `kwt list` waiting until
  the daemon restarts. The refresh fails with `inventory_timeout`, and the next
  request starts fresh.
- `kwt daemon status` shows how long the oldest active work item has been
  running. `kwt daemon status --json` and `/api/v1/status` report it as
  `oldest_active_work_seconds`, omitted when idle.
- When a worktree command or daemon inventory refresh times out or is canceled
  while waiting for `kwt-worktree.lock`, the error names the holding process's
  PID and command.
- `kwt session restore --continue` no longer restarts a Claude Code turn you
  stopped with `Esc`. A turn still continues if you pressed `Esc` before Claude
  replied, or if another entry follows the interruption.
- `layouts.default` no longer follows a symlinked `.kwt.toml`.

### Upgrade notes

- Hooks installed before 0.11.0 that point at a moved `kwt` executable path
  need `kwt agent-hook install --replace` once.
- If you used a symlinked `.kwt.toml` for `layouts.default`, replace it with a
  regular file and trust it with `kwt config trust`.

### Dependencies

- Updated `go.kenn.io/kit` to `v0.63.0`, then to commit `143d68dbb400`.

### Contributors

Thanks to everyone who contributed to 0.11.0:
[@cpcloud](https://github.com/cpcloud),
[@mariusvniekerk](https://github.com/mariusvniekerk),
[@mempko](https://github.com/mempko),
[@salmonumbrella](https://github.com/salmonumbrella), and
[@wesm](https://github.com/wesm).

[Compare v0.10.0...v0.11.0](https://github.com/kenn-io/kwt/compare/v0.10.0...v0.11.0)

## 0.10.0

<small>2026-11-29</small>

kwt 0.10.0 adds coding-agent status hooks, reboot-safe tmux and conversation
recovery for Claude Code, Codex, and Antigravity CLI (`agy`), a terminal bridge
for Rex, pane mode for `kwt open`, and broader OpenSSH support including native
Windows OpenSSH without WSL.

### Agent hooks and session recovery

- Run `kwt agent-hook install` to record live agent activity (`working`,
  `approval`, `input`, or `done`) on tmux panes for supported coding agents that
  already have a configuration directory. Terminal front ends such as Ghosthub
  can show which sessions need your attention.
- Preview hook changes with `kwt agent-hook install --dry-run` or
  `kwt agent-hook uninstall --dry-run`. Add `--json` to see each agent, its
  configuration path, and whether it would change.
- Restore saved tmux windows, pane layouts, and Claude Code, Codex, or
  Antigravity CLI (`agy`) conversations after a reboot or `tmux kill-server`
  with `kwt session restore`. Recording conversations requires tmux 3.0 or
  newer. Opening a workspace with `kwt open` (without `--layout` or
  `--select-layout`) also restores a matching saved session when the live
  session is missing.
- Save and restore conversations found in panes that do not have a kwt hook
  record. kwt checks running Claude Code processes on Linux and macOS and
  running Codex processes on Linux, skipping panes with a shell in the
  foreground.
- Support Antigravity CLI (`agy`) in `kwt agent-hook install` and
  `kwt session restore`, recording `working` and `done` status and resuming
  saved conversations. Omitting `--agent` includes `agy` when its configuration
  directory exists.
- Pass `--continue` to `kwt session restore` to ask Codex and Claude Code to
  pick up turns interrupted when their tmux server stopped. Turns recorded as
  waiting for approval or input are skipped. Claude Code requires kwt hooks and
  can also continue a turn stopped with `Esc`.
- Forget a deliberately closed session by its `tmux -L` socket name with
  `kwt session forget --socket-name NAME`, even after the server has stopped.

### Workspaces, tmux, and pull requests

- From inside tmux 3.0 or newer, run `kwt open <branch> --pane` to open a login
  shell in that worktree in a new pane in your current window. Add
  `--agent <name>` (for example `--agent codex`) to launch a configured agent
  from global `[agents]` in that pane.
- Open a registered directory by path with
  `kwt open <path> --expected-session <name>`. kwt rejects removed
  registrations or changed session names before creating or repairing a session.
- List one level of child folders in a local or SSH-hosted directory as JSON
  without registering them using `kwt workspace browse <absolute-path>`. It
  skips hidden entries and symlinks and reports `truncated` when bounded.
- Guard directory unregistration with
  `kwt workspace remove --if-path <path> -- <name>`, removing the entry only if
  the name still points to that path.
- Skip the confirmation prompt on `kwt tmux kill --all --yes`.
- Set `trusted_merge_drivers` in the global `[pull_request]` table to keep
  approved Git merge drivers such as `mergiraf` available in newly imported
  pull-request worktrees. Pull requests can select an approved driver, so list
  only drivers safe to run on contributor files.
- Embedding terminals can set `KWT_TMUX_CLIENT_FEATURES` to a comma-separated
  list of tmux client features for new attachments (requires tmux 3.2 or newer;
  hyperlink forwarding requires tmux 3.4 or newer).

### Rex terminal bridge

- List Rex terminals with `kwt rex ls --json` and attach from an ordinary
  terminal with `kwt rex attach BLOCK_ID`. Closing your terminal detaches and
  leaves the Rex program running.
- Follow and change a Rex window's layout over one JSON connection with
  `kwt rex control WINDOW_ID`. Clients can split, resize, focus, zoom, close,
  and swap panes, and manage floating layers.
- Open a shell in a new window on a running Rex server with `kwt rex new`,
  printing its session and window IDs. Use `--session` to join an existing
  session and `--cwd` to set the shell's starting directory.
- Point `REX_SERVER` at an `http://` or `https://` URL to run `kwt rex ls`,
  `attach`, `control`, and `new` against a remote Rex server. Pass an absolute
  server path to `--cwd` on network servers.

### SSH

- `kwt ssh lease` now works with OpenSSH clients that lack `ControlMaster`
  multiplexing, including native Win32-OpenSSH without WSL. These leases support
  host-key review, browser authentication, and SFTP-only accounts when
  authentication works without an interactive password or passphrase prompt.
- Lease additional OpenSSH masters on one route with
  `kwt ssh lease --connection <n>` (1 through 15 for separate masters; 0 for the
  shared default) to open more concurrent sessions past the server's
  `MaxSessions` limit. Nonzero indexes require a daemon that supports them.
- Override SSH agent forwarding per destination with `--forward-agent=yes|no`.
  Omitting the flag follows OpenSSH configuration.

### Performance and fixes

- `kwt list` and `kwt open` run faster in repositories with many worktrees or
  live tmux sessions.
- `kwt open` keeps a new workspace alive during setup when tmux has
  `destroy-unattached` enabled.
- `kwt remove` shows Git's lock reason when recorded and prints the command to
  unlock the worktree before retrying. Locked worktrees stay intact even with
  `--force`.
- If a detached daemon exits before it is ready, kwt reports the exit
  immediately. Startup timeouts now include the last readiness error observed.
- `kwt open` calls with `--expected-repository` or `--expected-session` no
  longer hang waiting for a repository config trust prompt.
- Opening the first workspace on a fresh tmux socket no longer races the
  shutdown of an empty server (`server exited unexpectedly`).
- `kwt list` and the dashboard still list worktrees when tmux fails to list
  sessions, marking those workspaces as not live.
- SSH clients resumed in the background leave the shell in control of the
  terminal.

### Dependencies and build

- Require Go 1.27.4 or newer when building from source.
- Updated `github.com/cenkalti/backoff/v7` to `v7.0.3`,
  `github.com/shirou/gopsutil/v4` to `v4.26.10`, and `go.kenn.io/kit` to
  `v0.60.0`.
- Updated Huma to `v2.41.0`. The daemon's default JSON decoder now rejects
  duplicate object keys during validation.

### Contributors

Thanks to everyone who contributed to 0.10.0:
[@cpcloud](https://github.com/cpcloud),
[@mariusvniekerk](https://github.com/mariusvniekerk),
[@salmonumbrella](https://github.com/salmonumbrella),
[@sarcasticbird](https://github.com/sarcasticbird), and
[@wesm](https://github.com/wesm).

[Compare v0.9.6...v0.10.0](https://github.com/kenn-io/kwt/compare/v0.9.6...v0.10.0)

## 0.9.6

<small>2026-11-04</small>

### Improved

- Canceling a command stops worktree discovery, listing, Git operations, and
  shell launches that previously kept running.
- kwt.sh and its documentation paint text in their own fonts from the first
  frame, preventing visible font swaps on page load.

### Fixed

- `kwt open` works when kwt's tmux server is running with no sessions,
  including servers kept alive with `exit-empty off`.
- `kwt remove` exits with status `1` when any selected worktree removal fails
  or remains incomplete, including when `-b` fails to delete the branch.

### Contributors

Thanks to [@cpcloud](https://github.com/cpcloud),
[@mariusvniekerk](https://github.com/mariusvniekerk), and
[@wesm](https://github.com/wesm).

[Compare v0.9.5...v0.9.6](https://github.com/kenn-io/kwt/compare/v0.9.5...v0.9.6)

## 0.9.5

<small>2026-10-23</small>

### Fixed

- Removing a worktree on macOS 27 no longer panics when checking for processes
  using the directory; kwt reads process state from the macOS kernel and still
  skips zombie processes.
- On Windows, background Git commands no longer flash open console windows.
- When a persistent SSH connection fails to start, kwt stops an OpenSSH control
  master that bound its socket late instead of leaving it running.

### Contributors

Thanks to [@cpcloud](https://github.com/cpcloud).

[Compare v0.9.4...v0.9.5](https://github.com/kenn-io/kwt/compare/v0.9.4...v0.9.5)

## 0.9.4

<small>2026-10-23</small>

### Security

- Built with Go 1.27.3, whose certificate verification rejects chains through the
  intermediates distrusted after the eMudhra CA compromise (CVE-2026-111943) on
  Linux, macOS, and Windows. This covers GitHub API requests and HTTPS fleet
  connections.

### Fixed

- Applications using `go.kenn.io/kwt/worktree` can again inspect, quarantine,
  and prune a worktree registration whose checkout has a corrupt `HEAD` under
  Git 2.56 or newer.
- Applications using `go.kenn.io/kwt/worktree` can retry creation after a
  canceled new-branch checkout in a warm worktree, cleaning up the interrupted
  spare and any unchanged branch it created while preserving checkouts whose
  move outcome is uncertain.

### Contributors

Thanks to [@mariusvniekerk](https://github.com/mariusvniekerk) and
[@wesm](https://github.com/wesm).

[Compare v0.9.3...v0.9.4](https://github.com/kenn-io/kwt/compare/v0.9.3...v0.9.4)

## 0.9.3

<small>2026-10-12</small>

- Applications using `go.kenn.io/kwt/worktree` can choose branch names for new
  workspaces without waiting for another workspace's fetch in the same
  repository.

[Compare v0.9.2...v0.9.3](https://github.com/kenn-io/kwt/compare/v0.9.2...v0.9.3)

## 0.9.2

<small>2026-10-12</small>

### Fixed

- Reconnecting to a worktree session works after the worktree's branch changes.
- Opening a worktree with `--expected-session` fails if that session disappears
  during attachment, without creating a replacement session or running layout
  commands.
- Failed opens with `--expected-session` leave remote sources marked as
  unreviewed.

### Contributors

Thanks to [@fmcmac](https://github.com/fmcmac).

[Compare v0.9.1...v0.9.2](https://github.com/kenn-io/kwt/compare/v0.9.1...v0.9.2)

## 0.9.0 and 0.9.1

<small>2026-10-12</small>

- Keep stray worktree entries from blocking inventory and workspace operations
  for healthy worktrees (`v0.9.0`).
- `v0.9.1` updated CI runners with no user-facing changes.

[Compare v0.8.0...v0.9.1](https://github.com/kenn-io/kwt/compare/v0.8.0...v0.9.1)

## 0.8.0

<small>2026-10-11</small>

Other Go applications can now import kwt's Git worktree lifecycle directly.
kwt's own CLI, TUI, fleet, daemon, and pull-request imports all run on the same
package.

- Added `go.kenn.io/kwt/worktree` for creating, inspecting, recovering,
  removing, and preparing warm spare checkouts. Callers choose lock locations,
  identity markers, and Git execution settings.
- Reduced workspace creation memory use through Kit v0.35.1's Git output
  buffering and config-read improvements.
- Fixed Windows test failures caused by comparing Git's forward-slash paths
  with native Windows paths.

[Compare v0.7.0...v0.8.0](https://github.com/kenn-io/kwt/compare/v0.7.0...v0.8.0)

## 0.7.0

<small>2026-10-08</small>

kwt opens the repository you launch it from before refreshing global inventory,
so a slow or unavailable repository elsewhere does not block your checkout.
This release also adds project recovery and SSH connection controls.

### Added

- Recover a moved checkout with `kwt projects recover <registered-path>`, or
  select its new location with `--to`. Missing and ambiguous projects stay
  registered.
- Honor OpenSSH compression settings and override them for a destination with
  `--compression=yes|no` on `ssh resolve`, `lease`, `exec`, and `copy`.
- Show Tailscale SSH browser-authentication links while the connection waits
  for approval. Use `--open-browser` to open the link automatically on a local
  desktop.

### Fixed

- Open regular checkouts, subdirectories, and linked worktrees directly in the
  dashboard. Refresh warnings clear when requests finish, and refresh failures
  remain visible.
- List linked worktrees from bare project roots without requiring a main
  checkout.
- Identify an outdated CLI when it cannot use a newer daemon's inventory
  contract, with guidance to upgrade the CLI.
- Keep command errors concise without appending the full usage text. Explicit
  `--help` still shows usage.

### Upgrade notes

- Native clients that validate the SSH execution policy must accept
  `kwt.openssh.projection.v2` before upgrading their bundled kwt. If resolution
  uses a compression override, carry the same setting into lease acquisition.

[Compare v0.6.1...v0.7.0](https://github.com/kenn-io/kwt/compare/v0.6.1...v0.7.0)

## 0.6.1

<small>2026-09-07</small>

### Fixed

- See why an SSH connection failed in native clients, including OpenSSH's
  public-key authentication error, with exit status and diagnostic text
  attached.

[Compare v0.6.0...v0.6.1](https://github.com/kenn-io/kwt/compare/v0.6.0...v0.6.1)

## 0.6.0

<small>2026-09-07</small>

Use repositories with a `.bare/` directory and sibling worktrees, keep both
sides of imported merge conflicts, and review new SSH host keys in the right
dialog. This release also cleans up leftover worktree-creation locks.

### Added

- Register a repository arranged as `.bare/`, `main/`, and sibling worktrees
  with `kwt projects add`. You can pass the container directory or any of its
  worktrees. New worktrees use the same flat layout and a sanitized branch
  name; an explicit destination path still takes precedence. The `.bare/`
  control directory stays out of the worktree list.

### Fixed

- New SSH hosts show a host-key trust review in native clients instead of a
  password prompt. kwt recognizes OpenSSH's complete standard host-key question
  even when it arrives without an askpass hint.
- Answering an SSH prompt no longer fails intermittently when the other end
  closes its connection immediately after receiving the response.
- Imported pull-request worktrees keep both sides of a text conflict and the
  common ancestor's text in diff3 markers when a later merge conflicts.
- Worktree creation no longer leaves unused per-path lock files on macOS and
  Linux. Use `kwt doctor --fix` to remove older leftovers; locks still held by
  a running process are kept. Windows keeps its existing lock-file behavior.

### Upgrade notes

- Restart running kwt processes after upgrading, before using
  `kwt doctor --fix` to clean up creation locks. Old and new kwt processes
  cannot share this lock protocol.
- Pull-request imports now require Git 2.42.0+ on macOS and Linux, or Git for
  Windows 2.53.0.windows.3+. These requirements are specific to PR import.

[Compare v0.5.1...v0.6.0](https://github.com/kenn-io/kwt/compare/v0.5.1...v0.6.0)

## 0.5.1

<small>2026-08-29</small>

kwt 0.5.1 is the publishable build of the 0.5 release. The original 0.5.0 tag
did not produce release artifacts because its verification jobs depended on
the host runner's process table and path syntax. This release makes those
checks portable without changing the CLI's removal safeguards.

Applications that embed kwt can now supply
`RemovalServiceOptions.ProcessGuard` when they already have their own way to
detect processes that use a worktree. kwt's default remains unchanged: removal
stops when a process uses the worktree or when that check is inconclusive,
unless the caller explicitly uses `Force`.

[Compare v0.5.0...v0.5.1](https://github.com/kenn-io/kwt/compare/v0.5.0...v0.5.1)

## 0.5.0

<small>2026-08-28</small>

kwt 0.5.0 makes the complete worktree lifecycle safer to manage and easier to
automate. It adds practical maintenance and change inspection, moves shared
state behind a local daemon, and exposes the same core services to applications
that embed kwt.

### Maintain worktrees safely

- Find broken worktree metadata and stale project registrations with
  `kwt doctor`. The command is read-only by default. `kwt doctor --fix` makes
  only repairs that kwt can prove are unambiguous, then scans again and leaves
  uncertain cases for you to review.
- Preview expired or merged worktrees before removing them with
  `kwt prune --expired --dry-run` or `kwt prune --merged --dry-run`. Merged
  pruning requires a confirmed GitHub pull request and preserves the local
  branch. A dirty merged worktree requires interactive confirmation, so an
  unattended cleanup fails closed instead of discarding work.
- See progress, the current phase, and an estimated completion time during
  longer doctor and prune runs. The terminal dashboard stays responsive while
  removals wait in a first-in, first-out background queue.
- Avoid deleting a checkout from under a shell, agent, or other local process.
  Removal now stops when a live process is using the worktree as its current
  directory and reports the blocking process IDs. `kwt remove --force` remains
  the explicit override.
- Treat a worktree as removed when Git has deregistered it but could not delete
  every file. kwt finishes its guarded bookkeeping and reports
  `cleanup_incomplete` with the remaining path instead of hiding the partial
  result behind a generic failure.

### Run dependable workspaces

- Register and open ordinary directories as workspaces, even when they are not
  Git repositories. Directory workspaces use the same layouts, structured
  inventory, and session-starting commands as worktree workspaces.
- Use one current view of projects and worktrees across the CLI and dashboard.
  A local kwt daemon now owns inventory and worktree removal, while the
  dashboard can paint its last known view immediately and refresh the active
  project first.
- Keep kwt sessions separate from tmux sessions you manage yourself. New
  ordinary workspaces and `kwt tmux run` jobs use the dedicated `tmux -L kwt`
  server. kwt can adopt a verified existing workspace session from the default
  server during the transition, but it does not create a new session there.
- Resolve a workspace session from the exact observed worktree generation, so
  replacing or switching a checkout at the same path cannot silently attach a
  client to the old workspace.
- Import a pull request again after its old worktree has been removed. kwt now
  reuses the preserved local branch when it creates the replacement worktree.

### Automate with confidence

- Inspect the exact changed files in one registered worktree with
  `kwt changes [path]`. Human output separates staged and working-tree changes;
  `--json` returns a stable, deterministic list including untracked files,
  renames, copies, deletions, and conflicts. kwt discards the result if the
  worktree is replaced while Git is reading it.
- Follow long-running daemon work through ordered, reconnectable operation
  events. Stable error codes distinguish ownership, compatibility, transport,
  stale-state, and unknown-outcome failures without making clients parse prose.
- Bind destructive or identity-sensitive actions to the inventory that a
  client actually reviewed. Guarded project removal, worktree creation,
  protected attachment, and pull-request import stop with a retryable error if
  the project registration, worktree generation, or session changed first.
- Remove stale project metadata noninteractively with
  `kwt projects remove <path> --json`. This command removes only the registry
  entry; it never deletes a repository, worktree, or tmux session.

### Embed and connect kwt

- Build on public Go services for project and worktree inventory, removal,
  change inspection, operations, typed errors, and SSH. These are supported kwt
  building blocks; Ghosthub is one consumer, not the only intended client.
- Use the authenticated local daemon when a separate process needs current
  inventory, lifecycle ownership, ordered progress, or stable failure details.
  Remote clients still run kwt on the remote machine and connect only to that
  machine's loopback daemon.
- Attach clients through an explicit tmux session endpoint. JSON records carry
  `session_name`, `tmux_socket_name`, and `tmux_attach_mode`, so a client does
  not have to infer whether a workspace uses the dedicated server, an adopted
  default-server session, or a protected socket. These endpoint fields are a
  client contract, not daemon tmux routes.
- Resolve OpenSSH routes and let kwt hold generation-bound connection leases.
  Clients can review structured host-key prompts, keep direct and ProxyJump
  connections alive, run commands, and copy files without reconstructing kwt's
  private SSH arguments. Unattended connections require already trusted keys;
  reviewed connections use an explicit host-key policy.

### Upgrade notes

- Bare `kwt prune` no longer repairs structural metadata. Use
  `kwt doctor --fix` for that work.
- `kwt prune --expired` now applies only to live worktrees covered by an
  expiration policy. An already-absent path reports `doctor_required` and
  points you to `kwt doctor --fix` instead of silently removing its registry
  entry.
- The general minimum remains Git 2.20. `kwt doctor`,
  `kwt prune --expired`, and `kwt prune --merged` require Git 2.31.
- Building from source, including `go install`, now requires Go 1.27. Supported
  macOS versions start at macOS 13.
- `KWT_HOME` now isolates `registry.json` as well as configuration and
  pull-request state. If you move an existing installation to a new
  `KWT_HOME`, copy the old `registry.json` explicitly; kwt will not import it
  automatically.
- Ordinary workspaces now use kwt's dedicated tmux server. Upgrade cooperating
  kwt clients, including embedded clients such as Ghosthub, together during the
  transition so an older client does not create a parallel default-server
  session.

### Fixes

- Project listings omit registered paths that no longer exist, while retaining
  their stored identity so registering the checkout at its new path can still
  relocate the project.
- Empty project registries are repaired without overwriting newer or concurrent
  registration changes.
- Pull-request re-import works after the previous worktree was removed and its
  local branch was preserved.

[Compare v0.4.0...v0.5.0](https://github.com/kenn-io/kwt/compare/v0.4.0...v0.5.0)

## 0.4.0

<small>2026-08-02</small>

kwt 0.4.0 expanded the project from creating new-branch worktrees into managing
workspaces from existing branches and pull requests. It also made worktree
identity and tmux handoff safer for both interactive use and automation.

### Start from work that already exists

- Create a worktree from an existing local or remote branch with
  `kwt add --from`. The dashboard offers the same branch search with `b`, and
  automation can read the normalized choices from `kwt branches --json`.
- Open exact primary or linked-worktree paths outside the configured global
  worktree directory. `kwt open <path> --start-session` can prepare a missing
  workspace without attaching to it.
- Import pull requests with the host's configured Git credential helpers and
  keep their workspace history when a GitHub repository is renamed or
  transferred.

### Keep workspace identity intact

- Bind destructive worktree actions to the checkout's durable creation
  identity. A replacement checkout at the same path is not removed because of
  a stale confirmation.
- Finish bookkeeping when Git deregisters a worktree but cannot complete the
  final directory removal, while continuing to preserve ordinary dirty-worktree
  errors.
- Create missing protected and ordinary tmux sessions before attachment. On
  Unix-like systems, kwt hands an external attachment directly to tmux instead
  of remaining resident for the session's lifetime; Windows keeps the child
  process behavior.
- Make inventory easier to read by labeling primary checkouts with `[primary]`
  and detached worktrees with their abbreviated commit, including in
  multi-machine views.

### Install a released build

- Download checksummed archives for macOS, Linux, and Windows on AMD64 and
  ARM64. Development installs also use the shared GOPATH binary directory by
  default, so the same `kwt` binary resolves across repositories.

[Compare v0.3.0...v0.4.0](https://github.com/kenn-io/kwt/compare/v0.3.0...v0.4.0)

## 0.3.0

<small>2026-07-27</small>

kwt 0.3.0 established the `vMAJOR.MINOR.PATCH` release line and made project
registration available to automation. `kwt projects add <path> --json` lets a
new machine register an existing checkout without opening the dashboard or
editing configuration by hand. Repeating the command converges on one canonical
project entry instead of creating duplicates.

This release remains installable through the Go module proxy. It predates the
automated GitHub archive and checksum pipeline introduced in v0.4.0.
