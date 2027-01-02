---
type: Reference
title: CLI reference
description: The CLI reference documents command behavior, JSON fields, exit status, and automation contracts.
generated: { by: claude-code/claude-opus-5-6, at: "2026-12-28T10:19:19Z" }
---

# CLI reference

Use this page for stable command behavior, JSON fields, exit status, and guarded
automation contracts. Run `kwt <command> --help` for the complete flags on your
installed version.

Command failures print the error without appending the full usage text. Run
`kwt <command> --help` to see usage and flags.

For task-first guides, start with the [quickstart](../get-started/quickstart.md)
or [worktree lifecycle](../workflows/worktree-maintenance.md). Agent and terminal
clients should read [Agent workspaces](../workflows/agent-workspaces.md) for
layouts, hooks, and session restore. Applications choosing between the CLI, Go
packages, local daemon, tmux or Rex endpoints, and SSH leases should start with
[Embed and connect kwt](../integrations/embedding.md). Pull-request imports have
their own [automation contract](pull-requests.md).

kwt requires Git 2.20 or newer. `kwt add` for an existing local or remote
branch, `kwt pr import`, and `kwt exec --temp` require Git 2.42.0 or newer on
macOS and Linux, or Git for Windows 2.53.0.windows.3 or newer.
`kwt doctor` and the `kwt prune --expired` or `--merged` policies require
Git 2.31 or newer:
maintenance inventory relies on `git worktree list --expire`, and structural
repair uses `git worktree repair`. `kwt land` also requires Git 2.31 or newer
for registration verification.
Workspace attachment requires tmux 2.6 or newer. `kwt open --pane`,
`destroy-unattached` handling, and `kwt session` conversation saving require
tmux 3.0 or newer. `KWT_TMUX_CLIENT_FEATURES` requires tmux 3.2 or newer (3.4
or newer for hyperlinks). kwt identifies the current client's server with tmux's
`#{pid}` format without a separate version preflight. A non-numeric PID response
blocks attachment with tmux 2.6 guidance. Other PID lookup failures report the
underlying tmux error.

| Command          | Purpose                                                                          |
| ---------------- | -------------------------------------------------------------------------------- |
| `kwt`, `kwt tui` | Open the cross-project and multi-machine dashboard.                              |
| `kwt add`        | Create a worktree and optionally launch its workspace.                           |
| `kwt branches`   | List branches available for a new worktree.                                      |
| `kwt open`       | Open a workspace session or split a tmux pane into it.                           |
| `kwt list`       | List worktrees.                                                                  |
| `kwt status`     | Show Git status, sync state, and activity.                                       |
| `kwt expire`     | Change when a worktree expires.                                                  |
| `kwt land`       | Check a fast-forward between two local worktrees.                                |
| `kwt changes`    | Inspect changed files in one exact worktree.                                     |
| `kwt diff`       | Compare a worktree or selected paths with a local commit.                        |
| `kwt projects`   | List, add, recover, or remove registered project repos.                          |
| `kwt pr`         | Discover, import, and attach to GitHub pull requests.                            |
| `kwt get`        | Print a matching worktree path.                                                  |
| `kwt cd`         | Open a shell in a matching worktree.                                             |
| `kwt exec`       | Run a command in an existing or temporary worktree.                              |
| `kwt remove`     | Delete a worktree, optionally its branch.                                        |
| `kwt doctor`     | Inspect or repair structural worktree consistency.                               |
| `kwt prune`      | Remove live worktrees by an explicit policy.                                     |
| `kwt agent-hook` | Install, inspect, or remove coding-agent status hooks.                           |
| `kwt session`    | Save and restore tmux sessions and agent conversations.                          |
| `kwt rex`        | List, attach, create, control, rename, close, and kill Rex sessions and windows. |
| `kwt sync`       | Publish and inspect multi-machine sync state.                                    |
| `kwt ssh`        | Resolve, lease, and use reviewed OpenSSH routes.                                 |
| `kwt herdr`      | Manage standalone Herdr Core terminals.                                          |
| `kwt tmux`       | Manage standalone tmux sessions.                                                 |
| `kwt workspace`  | Browse, add, list, and remove directory workspaces.                              |
| `kwt config`     | Read, write, and trust config values.                                            |
| `kwt daemon`     | Manage the background local service daemon.                                      |
| `kwt serve`      | Run the local service daemon in the foreground.                                  |
| `kwt completion` | Generate shell completion and integration.                                       |
| `kwt version`    | Show version and build information.                                              |

When you enter a full branch name, `kwt get`, `exec`, `cd`, and `open` accept
either Unicode spelling of an accented letter. In `project:branch`, only the branch name accepts either spelling.
If both spellings exist, the exact spelling wins. Partial patterns still
match the original spelling.

Local `kwt remove` asks before removing a worktree matched by the other
spelling or by `project:branch`. Without a terminal, use the exact branch
name or absolute path. Global removal is unchanged.

## Examples

```sh
kwt add -b fix/parser-race
kwt add --from origin/fix/review fix/review
kwt branches --json
kwt open parser
kwt open parser --pane --agent codex
kwt open /path/to/worktree --start-session
kwt agent-hook install --dry-run
kwt session restore --all --continue
kwt rex ls --json
kwt status
kwt changes --json
kwt changes /path/to/worktree \
  --expected-repository github.com/acme/widget \
  --expected-generation <worktree.generation> --json
kwt pr list --project github.com/acme/widget --json
kwt pr import 17 --project github.com/acme/widget \
  --expected-repository github.com/acme/widget \
  --expected-registration <project.registration_fingerprint> \
  --start-session --json
kwt sync status
kwt exec fix/parser-race -- go test ./internal/parser
kwt exec --relative feature -- go test ./...
kwt exec --on devbox widget:feature -- go test ./...
kwt exec --temp --rev HEAD -- go test ./internal/parser
kwt doctor
kwt prune --merged --dry-run
kwt workspace add ~/notes
kwt workspace list
kwt workspace list --json
kwt open ~/notes --start-session
kwt config get layouts.default
kwt config set --local layouts.default stack
kwt config trust ~/code/widget
kwt daemon start
kwt daemon status
kwt daemon status --json
kwt daemon restart
kwt daemon stop
kwt serve
```

`kwt get`, `kwt cd` and `kwt exec` take one worktree name or path. An exact
branch, `project:branch` or absolute path wins over partial matches, with and
without `-g`, and a branch in its exact case wins over other cases. An absolute
path or `project:branch` never falls back to a partial match, so a script that
saved one fails once that worktree is gone. `kwt open` follows the same rule. A
second or empty name is an error, and nothing runs. Everything after `--` in
`kwt exec` goes to the command.

Outside a Git repository, these three commands search all projects. If several
worktrees match, kwt opens a picker. Without a terminal, the command fails and
lists the matches.

Shell completion for these commands also covers all projects there. It offers
`project:branch` where the branch alone would match several worktrees.

`kwt tmux run -w` and `kwt herdr run -w` select a worktree in the same way. They
have no `-g`, so inside a repository, name a worktree of another project by its
absolute path.

`kwt exec` runs at the selected worktree's root by default. From
`services/api`, run `kwt exec --relative feature -- go test ./...` to test
only the matching directory on `feature`. The `--stay` shell opens there too.
Both worktrees must be registered in the same Git repository, even with
`--global`. If the directory is missing, is a file, or resolves outside the
target worktree, the command fails before launch. Only a caller at the root
can map to the target root. You cannot combine `--relative` with `--temp`.
The command and the `--stay` shell run without `GIT_DIR`, `GIT_WORK_TREE`,
`GIT_COMMON_DIR`, `GIT_INDEX_FILE` and `GIT_NAMESPACE`, so Git uses the target
worktree even when kwt runs from a Git alias or hook. They also run without
`KWT_GITHUB_TOKEN`, `KWT_FLEET_TOKEN` and the configured fleet token variable,
because programs in a checkout can come from its branch. `kwt cd` and the
dashboard start their shells the same way.

The command's `PWD` names the directory it starts in. Ctrl+C goes to the
command, and kwt waits until the command ends. kwt then exits with the
command's status and prints no error of its own. If the command dies from a
signal, the status is 128 plus the signal number. If the `--stay` shell cannot
start, kwt reports that and fails. The shell's own exit status does not count.

`kwt exec --on HOST project:branch -- command [args...]` runs at the root
of one existing checkout on the SSH host. Both names must match exactly.
The host needs kwt on its non-interactive shell's PATH. Supply an SSH host
alias or hostname only; user and port come from SSH config. The command defaults
to the same strict host-key policy as `kwt ssh exec`, which requires a known
key. Use `--host-key-policy review` with `--on` to review an unknown host key
interactively before trusting it.

On the host, register the project with `kwt projects add <path>` using an
absolute path. The checkout needs a reviewed registry entry with a branch,
absolute worktree path and existing current generation. It must be a live Git
worktree of that project. The project path itself must be an absolute,
normalized live checkout. Selection uses the checkout's exact Git registration
and registry path, regardless of repository identity. Before launch, kwt checks
that the checkout points to its registered Git directory and retains its existing
generation; exec does not create a generation or review a checkout. Exactly one live member
entry may match; stale or unrelated records do not count toward ambiguity.

With a canonical network origin, `kwt add --expires <duration> <branch>` records
these fields for a new checkout, which qualifies until its expiry. An already
reviewed complete entry without an expiry also qualifies. For an unregistered Git worktree with an existing generation, inspect its contents
first and explicitly open it on the host to record review without an expiry.
For an imported pull request, `kwt pr attach <path>` on the host records the
review the same way; `kwt open` still refuses it.
Opening the same checkout generation again refreshes its branch and fills in a
canonical repository identity when the origin provides one, while retaining
other registry metadata. Opening does not replace an entry for another or
missing generation; these entries remain available for local opens but do not
qualify for remote execution. This also applies to `kwt open --start-session`. If the
session opens but recording its review fails, kwt reports the failure; fix the
registry and open it again to retry. Only a successful, generation-guarded
worktree open records review; opening a directory workspace does not.

Missing, ambiguous, unreviewed, expired and changed checkouts are refused.
Opening an expired checkout does not renew it; run
[`kwt expire`](#kwt-expire) on the host.
Reviewed pull-request workspaces can run commands directly; `kwt pr attach`
attaches to their protected sessions separately.
There is no file transfer, creation, setup or picker. You cannot combine
`--on` with `--global`, `--relative`, `--stay` or `--temp`.
The encoded request is limited to 16 KiB and is visible in process listings.
Send secrets and large inputs on stdin. The command's output and exit code
pass through. If the host lacks the helper, kwt reports the failure once.
When a helper refusal and a child failure have the same exit code, stderr
distinguishes them.
The host strips `KWT_GITHUB_TOKEN`, `KWT_FLEET_TOKEN`, the globally configured
fleet token variable and Git repository routing variables from the command's
environment.
Disconnecting the client does not guarantee that the host process exits.

`kwt exec --temp [--rev REV] [--keep] -- command [args...]` runs the command
at the root of a private, detached Git worktree. It resolves `REV` once
(default `HEAD`), so uncommitted changes, untracked and ignored files, and
uninitialized submodule contents stay out of the run. Each invocation gets
its own files. There is no session, kwt setup, checkout hook, or tree-selected
Git filter. Git LFS files therefore remain pointers. This mode requires Git
2.42.0 or newer (Git for Windows 2.53.0.windows.3 or newer) and rejects
incompatible worktree configuration. It enables `extensions.worktreeConfig` in
the shared Git config, and that setting remains enabled after the temporary
checkout is removed. kwt removes its built-in credential variables and the
globally configured fleet token variable from checkout and command environments.
Other environment variables, ports, databases, Git refs and files outside the
checkout remain shared.

Writes in the checkout are disposable. kwt forwards SIGTERM. Terminal SIGINT
and SIGHUP reach the foreground command directly. SIGINT and SIGHUP sent only
to kwt are not forwarded. A signal that is ignored when kwt starts, as SIGHUP
is under `nohup`, stays ignored for the command too. kwt waits for the command
and removes the checkout even if the command fails.

If another kwt command is using the repository, for example to create a
worktree, kwt waits for it before it starts the command and again before it
removes the checkout, up to 10 minutes each time. Press Ctrl+C to stop waiting. If kwt stops waiting before the
removal, it leaves the checkout and prints its path. A Git hook that runs while
kwt creates a worktree cannot use `kwt exec --temp`: the creation waits for the
hook, so the command fails at once.

Background processes are not stopped. Use `--keep`
to retain the files. kwt also leaves the checkout alone if it
cannot verify ownership, the directory changed, the worktree is locked,
or HEAD moved or attached to a branch. It prints the retained path to
stderr without changing the command’s exit status. Inspect it before removing
it with `git worktree remove <path>`. To continue work there, create a branch;
until then, `kwt sync publish` leaves the checkout out.
An unfinished merge or rebase that did not move HEAD does not keep the checkout.
kwt never deletes a branch during this cleanup. A crash or SIGKILL can leave a
registered checkout; inspect it, then run `git worktree remove --force <path>`
to remove it. If Git left it locked while initializing, unlock it first with
`git worktree unlock <path>`.

`kwt daemon start` replaces a compatible running daemon only when the invoking
build is provably newer and `daemon.auto_restart` is `"newer"`. `kwt daemon
restart` refuses a provable downgrade and also refuses different builds whose
order is unknown, including distinct revisions with the same source commit
time. Use `kwt daemon stop` followed by `kwt daemon start` as the explicit
override when you intend to install an otherwise unordered build. Replacement
and restart print drain progress to stderr before waiting; JSON stdout and
ordinary command exit behavior remain unchanged. When work is running, `kwt
daemon status` reports `oldest active work`, and `kwt daemon status --json` and
`/api/v1/status` report `oldest_active_work_seconds` (omitted when idle). A
stalled daemon inventory refresh fails with `inventory_timeout` so the next
request starts fresh instead of waiting for a daemon restart. When a worktree
command or daemon inventory refresh times out or is canceled while waiting for
`kwt-worktree.lock`, the error names the holding process's PID and command.

`kwt projects`, `kwt list`, `kwt changes`, `kwt diff`, `kwt remove`, and TUI
inventory/removal auto-start or reuse a compatible local daemon. CLI inventory
requires a current refresh and fails if one cannot complete; it never prints
cached data. When available, the TUI paints the daemon's last-known-good cache;
a cold start waits for the initial current inventory. It then refreshes the
displayed repository with Git status, and refreshes the global catalog without
status once in the background. Cached rows permit shells in directories that
still exist and attachment to sessions that Kwt re-verifies as live. Mutations
and new session creation wait for current inventory. SSH route resolution and
connection leases use the same-machine daemon. For `kwt ssh exec` and `kwt ssh
copy`, the daemon owns the reviewed route and lease while the foreground kwt
process runs the system SSH or SFTP child and streams its output.

Successful `kwt list --json` and `kwt projects --json` output remains a bare
top-level array. A daemon or inventory failure instead writes this shared
shape to stdout:

```json
{
  "error": {
    "code": "daemon_draining",
    "message": "the kwt daemon is draining",
    "retryable": true,
    "details": { "drain_deadline": "2026-08-10T01:02:03Z" }
  }
}
```

`code`, `retryable`, and documented detail types are the machine contract;
`message` is explanatory prose and may change. A corresponding single human
line remains on stderr. `list` daemon/inventory failures exit `1`.
`projects` preserves its existing command contract: argument and not-found
failures exit `2`, operational failures exit `1`, and existing mutation codes
such as `registration_changed` retain the same envelope. Kwt does not
normalize unrelated commands' exit behavior. Exit `255` remains unused so an
SSH caller can distinguish a remote-shell transport failure.

If the daemon lacks the inventory contract required by the CLI and build
comparison identifies the CLI as older, inventory commands return
non-retryable `client_outdated`. The message identifies both versions and
their source revision times when available. Upgrade the CLI or run the
daemon's own binary. Restarting with the older CLI refuses the downgrade.
If the CLI is not known to be older, a missing inventory contract returns
`daemon_incompatible`. A newer daemon that still provides the required
contract remains usable.

Daemon ownership must not buffer human-facing operation progress. Removal
continues to print each selected worktree's result as soon as that target
finishes. SSH lifecycle uses the bounded `operation.stream.v1` transport for
ordered progress and prompts. If longer mutations such as add, pull-request
import, doctor, or prune move behind the daemon, their status events must
likewise reach CLI stderr as they occur; machine-readable stdout and established
exit codes remain unchanged. Progress and warnings are flushed to stderr,
prompt responses are bound to the prompt that requested them, and only the
owning command writes its final stdout result. Advertising the capability alone
does not change a command's execution owner or user-facing behavior.

An interrupted client may resume one retained stream from its last accepted
event sequence on the same daemon. If the daemon or retained result is gone,
kwt reports `operation_outcome_unknown`; it does not repeat the domain command
and risk duplicating a mutation. This outcome is always non-retryable because
the mutation may already have completed.

## SSH route resolution

```sh
kwt ssh resolve build.example.com --json
kwt ssh resolve build.example.com --compression=yes --json
kwt ssh resolve 2001:db8::42 --user deploy --port 2200 --json
```

`kwt ssh resolve <hostname> [--user USER] [--port PORT] [--compression=yes|no]` asks the same-machine
daemon for the effective OpenSSH route. JSON is the native-consumer contract;
human output prints only credential-free targets in connection order. Stable
kwt domain failures use the shared error envelope and exits `1` or `2`, never
SSH's reserved exit `255`.

Resolution preserves explicit user and port precedence, aliases, raw IPv6
command grammar, and direct ProxyJump order. POSIX hosts evaluate `ssh -G`
inside the account login shell with nonce-framed stdout; Windows invokes
system OpenSSH directly. Opaque ProxyCommand routes and a jump host that adds
another proxy route return `ssh_route_unreviewable`. The command only observes
configuration: it does not connect, approve trust, prompt for credentials, or
create a ControlMaster.

Execution policy `kwt.openssh.projection.v2` emits
`CanonicalizeHostname=no` and resolved `HostName`, `User`, `Port`,
and `HostKeyAlias` in fixed order for each route target. Snapshot targets are
ordered in connection order. A downstream projection is not a standalone
direct-connect command: the current connection-lifecycle owner must combine it
with master-backed proxy transport through the preceding prepared target. Its
positive directive set is:

- trust and crypto: `UserKnownHostsFile`, `GlobalKnownHostsFile`,
  `KnownHostsCommand`, `RevokedHostKeys`, `HostKeyAlgorithms`,
  `KexAlgorithms`, `Ciphers`, `MACs`, `RequiredRSASize`,
  `CASignatureAlgorithms`, `CheckHostIP`, `HashKnownHosts`,
  `VerifyHostKeyDNS`, `VisualHostKey`, and `FingerprintHash`;
- network selection: `AddressFamily`, `BindAddress`, and `BindInterface`;
- transport compression: `Compression`;
- authentication: `AddKeysToAgent`, `CertificateFile`, `EnableSSHKeysign`,
  `ForwardAgent`, `GSSAPIAuthentication`, `GSSAPIDelegateCredentials`,
  `HostbasedAcceptedAlgorithms`, `HostbasedAuthentication`, `IdentitiesOnly`,
  `IdentityAgent`, explicitly configured `IdentityFile` values,
  `KbdInteractiveAuthentication`,
  `PasswordAuthentication`, `PKCS11Provider`, `PreferredAuthentications`,
  `PubkeyAcceptedAlgorithms`, `PubkeyAuthentication`, `SecurityKeyProvider`,
  and `UseKeychain`;
- client environment and behavior: `EscapeChar`, `SendEnv`, and `SetEnv`.

Path-bearing authentication values and `SetEnv` are represented only as
owner-private ephemeral configuration lines, not argv or diagnostics. Every
unlisted directive, including forwards, commands, and user ControlMaster
settings, still changes route identity and is never replayed for execution.

Policy v2 preserves the user's `Compression` setting. The shared
`--compression=yes|no` flag on `ssh resolve`, `lease`, `exec`, and `copy`
overrides that setting for the destination only; ProxyJump hosts retain their
own settings. Omission follows OpenSSH configuration. The override is applied
during `ssh -G` evaluation, so different effective settings have different
route identities and shared connections.

The JSON resolve request and route snapshot carry an optional boolean
`compression`: `true` enables compression, `false` disables it, and omission
uses OpenSSH configuration. Native clients must carry this value into their
lease snapshot, or pass the same CLI flag when acquiring a reviewed route.
Compression is fixed when a connection opens. Consumers that validate the
projection policy must accept v2 before upgrading their bundled kwt.

`--forward-agent=yes|no` overrides `ForwardAgent` for the destination on the
same SSH commands. Omission follows OpenSSH configuration, including agent
socket paths. Jump hosts retain their own forwarding settings. Resolve
requests and route snapshots carry this choice as the optional boolean
`forward_agent`; pass it through when acquiring a lease. The effective choice
participates in connection identity. A forwarded-agent connection closes when
its last lease is released.

## SSH connection leases

```sh
kwt ssh lease build.example.com \
  --route-identity <identity-from-ssh-resolve> \
  --projection-policy kwt.openssh.projection.v2 \
  --host-key-policy review \
  --json
```

`kwt ssh lease` is the long-lived native-client bridge to the same-machine
daemon. Native clients that already reviewed a snapshot pass
`--route-identity` and `--projection-policy`; kwt refuses a changed route.
If resolution used `--compression` or `--forward-agent`, pass the same values
to `ssh lease`.
When those flags are omitted, the same CLI invocation resolves the route and
immediately acquires it, avoiding a second helper process while retaining the
daemon's pre- and post-connection revalidation. The daemon prepares
every ProxyJump hop in order, and streams operation events as NDJSON. Prompt
capable clients use `--host-key-policy review`, which requires an explicit
OpenSSH review prompt unless the route already requires a known key.
Unattended clients use `--host-key-policy strict`, which accepts only keys
already trusted by OpenSSH and never modifies an empty known-hosts file.
Events may occur repeatedly; the client answers each with one
`{"prompt_id":"...","value":"..."}` line on stdin. The completion event
contains generation-bound OpenSSH arguments. Each prompt carries the daemon's
deadline, so blocked input ends when the prompt expires and the command reports
the daemon's terminal timeout. OpenSSH confirmation requests use the
`ssh_host_key` kind and are not sensitive; credential and keyboard-interactive
requests use `ssh_authentication` and are sensitive. Every prompt includes its
credential-free logical target, effective target, display target, zero-based
hop index, and route hop count in `details`, so a native client can identify
which direct or ProxyJump target controls the prompt. Host-key prompts also
include a `host_key` object containing the reviewed `host`, `algorithm`, and
`fingerprint`, so native clients do not parse OpenSSH prose. The prompt message
remains OpenSSH's original text. Other OpenSSH confirmation shapes are
preserved as sensitive `ssh_authentication` prompts without a claimed host-key
identity. The complete standard host-key question is recognized even without
an askpass hint, as OpenSSH sends that question without one. The process keeps the lease alive
while stdin remains open, touches it every ten seconds, and releases it when
stdin reaches EOF or the command is canceled. Progress and warnings are written
as they occur rather than buffered.

Every lease on a route shares one OpenSSH master by default, and every session
a client opens through it counts against the server's per-connection limit
(`MaxSessions` in `sshd_config`, 10 by default). A client that needs more
concurrent sessions passes `--connection <n>` (1 through 15) to lease another
master for the same route. Each index is its own master with its own
authentication, idle timeout, and generation; leases that pass the same index
share it. ProxyJump hosts stay shared across indexes because forwarded
connections do not count as sessions. The daemon advertises this with the
`ssh.lease.connections.v1` capability, and `kwt ssh lease` refuses a nonzero
index when the running daemon lacks it.

Tailscale SSH browser checks use a non-sensitive `ssh_browser_authentication`
prompt on the `kwt ssh lease --json` stream. Its `details` includes
`method: "browser"` and `authentication_url`, alongside the target and hop
fields above. This prompt arrives while SSH is
still waiting for approval, not after a connection timeout. A graphical client
should display the URL and immediately acknowledge with an empty `value`.
Acknowledgement confirms presentation only; it does not approve access. Keep
reading the operation stream until completion or failure, and let the user
open the link explicitly. The original SSH attempt stays alive for up to two
minutes from the prompt, including time after acknowledgement. Expiry reports
`ssh_prompt_timed_out`; cancellation closes the attempt.

Text prompts start with the host that sent them, as in
`[me@relay.example.test] Password:`. The Tailscale link comes from that host and
kwt cannot confirm it, so open it only if you expect a check from that host.

Browser opening is controlled by the client-side `--open-browser` option on
`kwt ssh lease`, `exec`, and `copy`. The default is false: text output shows the
URL, while `kwt ssh lease --json` clients receive the prompt and handle the
link themselves. Ghosthub uses this deferred behavior. With `--open-browser`,
kwt also opens the URL in the local desktop browser. SSH sessions, Linux sessions without an X11
or Wayland display, and Windows service sessions only show the URL. If the
browser launcher fails, kwt leaves the link visible and continues waiting for
approval. Text clients acknowledge display automatically; no Enter is required.
`kwt ssh lease --json` clients still send their matching prompt response, even
when they request browser opening. `kwt ssh exec` and `kwt ssh copy` carry no
prompt channel (their `--json` flag formats only kwt failures), so they always
print the URL to stderr and acknowledge it themselves, with or without
`--open-browser`.

When an SSH connection command fails, its `ssh_connection_failed` error
includes the exit status in `details.exit_code` and OpenSSH's diagnostic in
the human-readable `message`. For example, accepting a new host key can be
followed by `Permission denied (publickey)` if account authentication fails.
Trusting the host does not authenticate your account. Clients should display
the message as plain text and use the error code, not its wording, for logic.
Diagnostics retain the last 8 KiB of stderr, with an omission notice for
longer output. Successful commands do not turn stderr banners into errors.
The `ssh lease`, `ssh exec`, and `ssh copy` commands render terminal control
characters as visible `\xHH` escapes in their human-readable failure lines,
while keeping tabs and newlines for layout.
JSON messages retain the diagnostic with JSON encoding; consumers must not
print decoded messages directly to a terminal without escaping controls.

Multiplexed-client arguments reapply the final target's reviewed
`ForwardAgent`, `SendEnv`, `SetEnv`, and `EscapeChar` settings. Private
`SetEnv` values remain in daemon-owned ephemeral configuration rather than
appearing in argv.

On platforms where OpenSSH does not support persistent multiplexing (such as
Windows), `kwt ssh lease` runs a connect-time verification probe through the
daemon's forced askpass channel so host-key review still happens before the
lease completes. Interactive password and passphrase prompts are rejected with
`ssh_interaction_required` because no persistent master exists to hold them
across follow-up commands; use an SSH key, the OpenSSH agent, or browser
authentication instead. Published masterless lease arguments lock
`StrictHostKeyChecking=yes`, `ControlMaster=no`, `ControlPersist=no`,
`-S none`, and `BatchMode=yes`, while the daemon retains and cleans up any
private projection file on release or expiry.

The daemon expires a lease after thirty seconds without a successful touch.
Release and expiry cleanup are bounded; a timed-out cleanup retains the lease
for a later retry instead of releasing its daemon reservation.
A master runs in the kwt home directory, so it does not keep your worktree in
use. After final release, `ssh.idle_timeout` controls how long a non-agent-forwarding
master remains warm. Agent-forwarding masters disconnect immediately. Daemon
replacement reports its active lease count, waits through
`daemon.replacement_grace`, then invalidates remaining leases and terminates
their verified masters; a successor never adopts them as live connections.

When the daemon stops, it asks all of its masters to exit at the same time and
gives them up to five seconds in total. A master that does not react stays, and
the daemon log records the failure. The masters of a daemon that was itself
killed stay too. Such masters end `ssh.idle_timeout` after their last session,
or after one minute if that setting is shorter.

## Short-lived SSH commands and copies

```sh
kwt ssh exec build.example.com -- uname -a
kwt ssh copy build.example.com ./kwt /tmp/kwt.incoming
```

`kwt ssh exec` and `kwt ssh copy` resolve and acquire a daemon-owned route,
run one system OpenSSH client through that generation-bound master, hold the
lease through an authenticated owner stream while it runs, and release the
lease afterward. The owner stream remains live when job control suspends the
foreground CLI, and closes automatically if that process exits. kwt constructs
the SSH or SFTP invocation itself,
including ProxyJump transport, port grammar, private projection files, and
fail-closed control-socket behavior. Remote stdout and stderr are streamed as
they arrive; connection progress is streamed to stderr unless `--quiet` is
set. An OpenSSH or SFTP exit status is preserved, including SSH's status 255,
while failures before client execution keep kwt's stable typed error surface.
Destructive callers can pass `kwt ssh exec --route-identity <reviewed>` to
require the same route they previously reviewed; route drift fails as
`ssh_configuration_changed` before the remote command starts.
Machine callers add `--json`: a kwt failure before SSH or SFTP starts writes the
shared error envelope to stdout, while successful client execution continues
to stream the remote command's unmodified output. Cleanup failures after the
client starts are reported only on stderr and never append framing to stdout.

Both commands default to `--host-key-policy strict` for unattended callers.
Use `--host-key-policy review` from a terminal to permit the daemon's bounded
host-key and authentication prompts. A nonterminal caller never answers a
prompt implicitly and receives `ssh_interaction_required`. Copy accepts one
local file and one remote path, resolves the local source to an absolute
literal path, quotes both paths so SFTP takes every character in them
literally, and never embeds the destination in a remote shell command. It
translates the reviewed SSH projection into SFTP's option grammar internally, so
consumers never handle control-path quoting or the SSH/SFTP `-p` versus `-P`
distinction.

## `kwt add` and `kwt branches`

kwt refuses a destination path that already exists, even an empty folder, and
`--force` does not change that. Unless standard input and standard output are
both terminals, `kwt add -b` starts the workspace, prints the `kwt open` command
to attach later, and exits `0`. Pass `--no-launch` to create only the worktree.

When `kwt add -b` creates a branch, it fetches `origin` and starts from its
default branch. The fetch does not change your `FETCH_HEAD` or import tags. If
no `origin` is configured, or the fetch fails or takes longer than two minutes,
kwt starts from the local branch with the name of origin's default branch, if Git
has recorded that name (`git remote set-head origin --auto` updates it). Otherwise
it starts from local `main`, then `master`, then the branch checked out in the
primary worktree. Kwt does not fetch a remote with another name in place of
`origin`. After a failed fetch, `kwt add` prints one line to stderr with the
branch it used and the reason, and the dashboard shows the same warning. If the
branch name already exists or conflicts with an existing branch, creation
stops before fetching.

If `kwt add -b` fails or you press Ctrl-C before the checkout is complete, kwt
deletes the new branch, so you can run the same command again. It never deletes
a branch that existed before, that has changed, or whose worktree Git kept, for
example after a failing `post-checkout` hook. If the new branch stays, the error
says so and gives the next command. Ctrl-C during repository setup keeps the
finished worktree and its branch.

When it creates a worktree, the dashboard does not let Git or SSH ask for a
login on its terminal, also in hooks and setup commands. A program that you set
in `GIT_ASKPASS` or `SSH_ASKPASS` can still ask in its own window. Otherwise a
fetch that needs a login fails, and the dashboard uses the local base. For SSH,
this needs OpenSSH 8.4 or later.

To start at the current checkout's `HEAD` and bring selected changes along,
pass `--take` with `-b` (repeatable):

```sh
kwt add -b spike --take :pkg --take .:README.md
```

Use `:PATH` for the staged version and `.:PATH` for the version on disk. The
example above takes the staged files under `pkg` and the version of `README.md`
on disk. Both arrive unstaged before setup or workspace launch, and kwt does not
write to the source checkout's files or index. Disk selections include untracked
files except ignored ones; explicitly selecting an ignored, untracked path
fails. Git clean/checkout filters and line-ending conversion apply, so lossy
filters can change the resulting bytes.

On Linux and macOS, a new file never gets more access than the file on disk in
the source checkout has, so a private key that you add with `--take` stays
private. A file that `HEAD` already has gets Git's usual permissions, unless
that would let more users read it than the source does; then it keeps the
source's permissions too. A private `.gitattributes` file can be readable for a
moment, because Git must create it before the files that use its rules.

kwt does not carry folder permissions, so restrict the file itself if only a
private folder protects it. If the destination folder has a default access
control list, its entries for other users and groups can still apply to new files.

Use literal paths from the repository root with forward slashes. Omit the
path (`:` or `.:`) to select the whole checkout. Paths cannot overlap or
contain `.` or `..` components. kwt captures the selection before it creates the
worktree, so later edits to the source are not included. An unmerged index stops
before worktree creation. A conflicting `copy_files` match removes the new
worktree and branch and runs no setup. Disk selections reject paths marked
assume-unchanged or skip-worktree. In a sparse checkout, kwt omits staged
changes outside the sparse area from the new worktree without a message.
Submodule changes are not supported. Disk selections skip untracked nested
repositories, such as an agent's worktree inside the checkout, and name each one
on stderr. You cannot combine `--take` with `--from`
or `-i`. kwt refuses `--take` in an imported pull request, and in a branch
checkout or a checkout kept with `kwt exec --temp --keep` until you open it with
`kwt open`, because setup commands and layouts would run code you have not
reviewed. If kwt cannot establish checkout identity, it keeps the worktree
without applying the selection or running setup.

Commands that create, open, or register worktrees take turns within one project.
A command that has to wait prints one line to stderr naming the project. Other
projects are not held up.

`kwt add` gives up its turn while `setup_commands` run, so you can create and open
other worktrees of the project meanwhile. The worktree being set up stays
protected: `kwt open` waits for its setup to end, while opening it inside the
dashboard or removing it is refused until then. `kwt pr import` keeps its turn
until its setup ends.

`kwt add <branch>` checks out an existing local branch. Use
`kwt add --from <remote-ref> <branch>` when a remote candidate must become a
local tracking branch. Shorthand such as `origin/topic` is accepted, but kwt
verifies it against fetched refs and passes the full `refs/remotes/...` identity
to Git. `--from` also accepts the `source` that `kwt branches --json` reports for
a local branch, so `kwt add --from refs/heads/topic topic` is the same as
`kwt add topic`. If `kwt add <branch>` finds no local branch but a fetched remote has it,
the error shows the `--from` command. Neither existing-branch path copies files or launches a workspace;
`--layout` and `--select-layout` are rejected. They run repository
`setup_commands` only when the repository sets
`setup_unreviewed_checkouts = true`; see
[Setup for existing branches and PR imports](configuration.md#setup-for-existing-branches-and-pr-imports).
Git branch mutation and checkout run with an empty hooks directory, configured
smudge and process filters disabled, and kwt credential variables removed.
Environment references in the source-derived branch name remain literal when
kwt builds the destination path. Submodules are not recursively updated during
creation; inspect the superproject first, then update submodules explicitly
after acknowledgement.

Hooks and filters stay off in the checkout until you open it with `kwt open`,
`kwt open --pane`, or the dashboard. Until then, Git refuses to store a changed
or new file that needs a filter with a `clean` command, so an encrypted file
cannot be committed as plain text. `git diff` and sometimes `git status` report
the same error for such a file.

Opening turns hooks and filters on, but never changes your files. Files that a
filter should have converted at checkout still have their stored contents, for
example encrypted text. The filter would convert these a second time, so it then
stays off and keeps refusing changes. kwt warns and prints the command that turns
the filter on and checks the files out again. Git shows the same command when it
refuses a file. Run it at the top of the worktree in a shell such as bash; on
Windows, use Git Bash. It restores every file that uses the filter, also one that
you changed or deleted or that a sparse checkout leaves out, so first move your
changed files away. If you staged changes to such files, unstage them at the top
of the worktree with `git reset --no-refresh -- ':(attr:filter=<name>)'`: a file
staged before kwt refused changes can be plain text. Your other staged files stay
staged. kwt repeats the warning each time you open the worktree until you have
run the command.

Make sure that the filter works first, for example that it has its key. If it
fails, Git stops, one file can be missing, and changes stay refused. Restore that
file with `git -c filter.<name>.smudge=cat checkout -- <file>`, because
`git-crypt unlock`, for example, refuses to run while a file is missing. Then run
the command again.

Filters with a `process` command, such as Git LFS, cannot refuse changes: open the
worktree before you commit their files. Opening turns such a filter on and prints
the command that converts the files, which can download Git LFS files. Run it
before you stage changes, because some filters convert a file twice. A worktree
that an earlier kwt version created gets its hooks and filters back the next time
you open it.

These checkouts use worktree-scoped Git configuration, which Git cannot enable
while the shared config sets `core.bare=true` or `core.worktree`.
`kwt add` for an existing branch, `kwt pr import`, and `kwt exec --temp` stop
there.

`git clone --bare` sets `core.bare=true`. kwt does not change this setting; the
error prints the commands for your repository. For a `.bare/` layout, run them
once from the container directory:

```sh
git --git-dir=.bare config extensions.worktreeConfig true
git --git-dir=.bare config --worktree core.bare true
git --git-dir=.bare config --local --unset core.bare
```

This is the move that
[git-worktree(1)](https://git-scm.com/docs/git-worktree#_configuration_file)
describes.

A submodule checkout sets `core.worktree`. Do not move that setting:
`git submodule update` writes it back, and linked worktrees then point at the
submodule's Git directory. Use `git worktree add <path> <branch>` there instead.

The created worktree participates in ordinary status and fleet observation.
Review the checkout and run `kwt open <worktree>` as the explicit
acknowledgement that opts in to its layout and pane commands.

`kwt branches --json` emits only candidates not already checked out, with
`name`, a source-qualified display `label`, the full source ref, and
`is_remote` fields for interactive clients. `source` is `refs/heads/<name>` for
a local branch, so a tag with the same name cannot change what it resolves to.

`--expires <duration>` records when `kwt prune --expired` may remove the new
worktree. Use Go durations such as `12h` or whole days such as `7d`. Nothing is
removed until you run that command.

## `kwt expire`

```sh
kwt expire feature/experiment 7d
kwt expire /path/to/worktree never
```

`kwt expire <worktree> <duration|never>` sets, extends, or clears the expiration
of an existing worktree. The duration counts from now and takes the same values
as `kwt add --expires`. `never` keeps the worktree until you remove it.

Name the worktree by its exact branch in the current repository or by its
absolute path. Partial matches are refused, as is a branch checked out in
several worktrees or one whose folder is missing or unreadable. The main
worktree cannot expire. `kwt list --json` reports the current expiration as
`expires_at`.

Changing an expiration does not count as reviewing the checkout for
`kwt exec --on`.

## `kwt open`

With no argument, `kwt open` fuzzy-picks a worktree. A pattern narrows the
cross-project list and opens the sole match directly. An exact registered
directory workspace path resolves before Git worktree discovery. Kwt creates
or reuses the workspace through the global `workspace.backend` setting.
The default tmux backend creates or repairs the canonical workspace on the
dedicated `kwt` server with its resolved layout before attaching. See
[Core workspaces](../workflows/agent-workspaces.md#choose-herdr-core) for the
required socket, single-terminal layout support, and history behavior.
On POSIX systems, the equivalent manual tmux inventory command is:

```sh
env -u TMUX_TMPDIR tmux -L kwt list-sessions
```

Kwt deliberately removes `TMUX_TMPDIR` for the canonical server, so clients
that attach independently, including remote clients, must do the same.

Inside tmux 3.0 or newer, `kwt open <worktree> --pane` splits the invoking
pane and starts a login shell in the Git worktree. tmux selects the new pane.
`--agent <name>` requires `--pane` and starts the pane's shell with that
configured agent as its command. When the agent exits, tmux's `remain-on-exit`
option decides what happens to the pane. With `off`, the pane closes. With
`on`, it stays open. With `failed` (tmux 3.2 or newer), it stays open only
when the agent exits with an error. Pane mode creates or repairs no workspace
session and applies no layout, so it rejects `--layout`, `--select-layout`,
`--start-session`, `--json`, and `--expected-*`. It opens Git worktrees only.
Protected pull-request workspaces still require `kwt pr attach`. Credential and
VS Code launcher variables are removed from the new pane without changing the
caller's tmux environment. When VS Code's askpass variables are present,
`GIT_ASKPASS` goes with them, since VS Code's helper cannot run without them.

An exact worktree-root path is resolved directly from Git before pattern
matching, including registered primary checkouts and linked worktrees outside
the configured global worktree base.

On Unix-like systems, an external direct or protected attachment replaces
the `kwt` process with the tmux client. tmux therefore owns signal handling and
the final exit status, and no waiting `kwt` parent remains. Windows retains a
waiting parent because it has no Unix process-replacement primitive.
A direct open from a client already on the resolved server switches that
client. From a different tmux server, kwt removes `TMUX` and `TMUX_PANE` and
starts a nested client on the resolved endpoint. Detaching returns to the outer
server; because both clients normally use the same prefix, reaching the inner
client may require sending the prefix twice. Protected attachment uses the same
cross-server nesting mechanism while retaining its stricter environment rules.

`kwt open <exact-workspace-path> --start-session` performs the same layout and
session bootstrap without attaching a client. Its JSON result preserves the
selected runtime and address separately from tmux socket fields. Use it before
an external direct tmux client attaches to a session that may not exist yet.
Registered directory paths resolve from the workspace registry. Worktree paths
resolve directly from Git rather than the global worktree base. Both `--start-session`
and guarded opens (`--expected-*`) skip interactive `.kwt.toml` trust prompts
while still honoring already-trusted target configs, keeping automation
noninteractive and supporting both plain directories and linked worktrees stored
outside that base.
With `--json`, a failed open prints the same `error` object to stdout as
[`kwt changes`](#kwt-changes) and exits 1. Its `code` is
`registration_changed` when the workspace no longer matches the `--expected-*`
flags, `not_found` when the path is missing or is no workspace,
`invalid_request` when the arguments are wrong, including an unknown layout,
and `internal` for most other failures.
Opening a registered directory whose folder is missing attaches to its session
if that is still running, and otherwise fails.
Protected pull-request imports remain restricted to `kwt pr attach`.

With tmux 3.0 or newer, a new workspace stays alive through setup even when tmux has
`destroy-unattached` enabled. Kwt temporarily disables that option for the new
session. When the first client attaches or switches to it, the session follows
its own or global setting again. Server defaults, existing sessions, and user attachment
hooks remain intact. With `--start-session`, the new session waits for that first
client; detaching afterward follows the restored policy. Restoration runs before
user attachment hooks, so their policy changes remain in effect. Reopening through kwt
repairs restore hooks removed by a tmux configuration reload.

During rollout, a verified matching session on the default server is adopted
instead of creating a parallel session. If matching sessions
exist on both servers, the `kwt` server wins. Mixed old and new Kwt binaries can
still create parallel same-name sessions because older binaries neither use nor
inspect the dedicated server. Once a new binary has created canonical sessions,
do not run destructive workspace operations such as remove, prune, or repair
with an older Kwt binary: its removal guard cannot see those sessions. A
coordinated upgrade of all cooperating clients is required before enabling the
new topology on a shared host.

## `kwt workspace`

`workspace browse <absolute-path>` prints a JSON listing of the folder's
visible immediate child folders without registering anything. The response has
the resolved `path`, an `entries` array of `name`, `path`, and an optional
`project_path`, and a `truncated` flag. `project_path` is the folder to pass
to `projects add`: the primary checkout of a normal checkout or linked
worktree, the `main` worktree of a `.bare` container, or the folder itself
when it holds a bare repository named `.git`. Any entry's `path` can be passed
to `workspace add`.

Browsing skips hidden entries and symlinks and does not recurse. It lists at
most 1,000 folders and inspects at most 10,000 entries, setting `truncated`
when either limit stops it. Missing, unreadable, or non-directory paths fail,
and browsing never creates or changes kwt settings.

`workspace add [path]` registers a plain directory under its folder name, or
under `--name`, which a folder named only with spaces needs. The `workspace remove`
command accepts its name and unregisters it without deleting the directory or
stopping a live workspace. `workspace list` reports registered directories
and session state.

Use `workspace remove --if-path <path> -- <name>` with the exact name and
absolute path reported by `workspace list --json`. Kwt checks both under the
registry lock and leaves the registration in place if either has changed.

`workspace list --json` emits an array of objects with `name`, canonical
absolute `path`, effective `session_name`, and boolean `session_live`. An empty
registry emits `[]` with no table prose. When a workspace was renamed while its
session remained live, `session_name` reports that matching live session so
clients can attach to it; otherwise it reports the canonical name kwt will use
when establishing the session. When a session has that name but kwt cannot use
it, for example because another tool created it without
[identity markers](#attaching-from-other-tools), `session_error` says why and
`session_live` is `false`; the table shows `error` and prints the reason on
stderr. Other workspaces are still listed. Core records also carry the separate
`workspace_runtime`, `workspace_address`, and `workspace_created_ms` fields,
and report `tmux_attach_mode: "none"`. A workspace with a `.kwt.toml` carries
`config_trust`; see [Repository config trust](configuration.md#repository-config-trust).

## `kwt list`

`kwt list` and `kwt status` accept no path. Run them inside the repository you
want, or pass `-g` to list the worktrees under `worktree.basedir` from every
repository.

The command obtains inventory from the same-machine daemon, including when a
remote shell invokes kwt. Its human output and machine-readable schema are
unchanged; freshness metadata stays in the daemon API envelope and is not
added to the top-level JSON array.

Worktree inventory excludes bare repository control directories and lists their
linked checkouts. A project root with a `.git` directory marked `core.bare=true`
does not need a main checkout. Its linked checkouts have `is_main=false`. In the
conventional `.bare/` plus `main/` layout, the `main/` checkout retains
`is_main=true`.

`--json` emits an array of objects with `path`, `branch`, `commit_hash`,
`is_main`, `created_at` (worktree directory mtime), `generation` (the durable
identity for conditional removal), `repository` (the `host/owner/name` slug,
or a `local/<path>` fallback for a repository without a usable remote, described
below), `session_name`, `tmux_socket_name`, and `tmux_attach_mode`. Pass
`--size` to measure each worktree's disk footprint (without following symlinks,
and without double-counting hard links on Unix) and idle time; `--size` adds
`SIZE` and `IDLE` columns to the table and optional `size_bytes`,
`idle_seconds`, and `active` fields to `--json`, leaving plain `kwt list` fast. When a
registered checkout, its `.git` backlink, or its repository cannot be read (for example due to
permissions, I/O errors, or a timed-out probe such as a macOS TCC prompt), the
entry remains in the list with `unreadable: true` and `unreadable_reason`
instead of failing the rest of the repository or global listing. A worktree
with an expiration also has `expires_at`, an RFC 3339 time that may be in the
past; change it with [`kwt expire`](#kwt-expire). `kwt status`
warns on stderr while keeping healthy sibling output valid on stdout,
`kwt doctor` skips Git inside unreadable checkouts and flags them as
`project_unreachable`, `kwt remove` and `kwt prune --expired` refuse unreadable
worktrees by name while still handling healthy siblings, and
`kwt prune --merged` fails closed when an unreadable directory under `BaseDir`
could hold a competing backlink.

`kwt list -g`, `kwt status -g`, `kwt open`, `kwt doctor`, and the dashboard give
each repository 12 seconds to respond. If it does not, all its worktrees under
`worktree.basedir` are listed as unreadable, without a branch, and the other
repositories list as usual. The background daemon, which serves the dashboard and
`kwt list`, then reports that repository without waiting for it again for one
minute. `kwt open`, `kwt exec`, `kwt cd`, and `kwt get` still select by name from
the rest and warn that the name could also exist in that repository. `kwt exec`
refuses to run in an unreadable worktree.

When another repository's checkout has taken over the path of a registered
worktree, such as a second clone that shares the same worktree directory, the
listing leaves that entry out and keeps the healthy worktrees. Commands in the
first repository cannot select the checkout by name. `kwt doctor` reports the
stale record as `replaced_worktree_registration`. When the `.git` file names
another repository that does not record this path, the file can simply be damaged.
The listing then fails, and `kwt doctor` keeps the record for manual review.

Core entries additionally report `workspace_runtime: "herdr-core"`,
`workspace_address`, and `workspace_created_ms`; they omit `tmux_socket_name`
and report `tmux_attach_mode: "none"`, or `"protected"` for an imported pull
request. Clients that do not recognize the mode must not attach with tmux.
An offline Core workspace has no address until an explicit open establishes
one. Treat the address and creation timestamp together as the exact observed
identity. Refresh does not start Core or create a terminal; an unreachable
configured socket produces a degraded inventory note on stderr and an offline
endpoint.
When a branch is switched or renamed while its session remains live,
`session_name` reports that verified live name even though its branch component
is stale. Otherwise it reports the canonical name kwt will use for the next
launch. Kwt verifies the worktree generation before associating a live session,
so a worktree recreated at the same path does not inherit the previous session.
`tmux_socket_name` selects the endpoint; `tmux_attach_mode` selects direct or
protected attachment behavior. For a stopped workspace, inventory
reports the intended `kwt`/`direct` endpoint. It reports the empty default
socket with `direct` only while a matching adopted session is live. Protected
pull-request worktrees report their workspace-specific socket with
`protected` once provenance verifies that endpoint. An unresolved protected
entry omits `tmux_socket_name`; clients must use `tmux_attach_mode` to
distinguish that unattachable state from an adopted default-server session.

Inventory is a snapshot. `kwt open <exact-path> --start-session --json` is the
authority for the immediately following direct attachment because it reports
the endpoint where the session was actually established. Run it before an
attach-only client, or use `kwt pr attach <path>` when
`tmux_attach_mode` is `protected`. This lets kwt create the session when needed
without a client creating it bare or bypassing protected attach policy. See
[Attaching from other tools](#attaching-from-other-tools) before using
`new-session`.

On macOS, a path in another letter case or Unicode form matches when the volume
treats it as the same directory. A case-sensitive volume keeps them distinct.

Automation clients that pass `--expected-session` supply the worktree's
`session_name` from inventory. A live session keeps the name of the branch it
was created on, so kwt compares the flag to the resolved live endpoint rather
than to a name derived from the current branch. If the open resolves any other
session, it fails with retryable `registration_changed` before kwt creates or
repairs a session. This includes a retained session that exits before the open,
because kwt would otherwise create a session under the current branch's name.
When the flag matches the current branch's name, kwt creates that session if it
is not running.
For a registered directory, pass its exact path and `--expected-session` alone,
using `session_name` from `kwt workspace list --json`. Kwt rejects a removed
registration or a different resolved session before creating or repairing it.
Git worktrees still require the complete repository, registration, generation,
and session guard together.
`kwt open` and dashboard open actions refuse protected pull-request imports
and direct the user through `kwt pr attach`.
`created_at` and `generation` are populated in both local and `-g` mode.

`--verbose` adds the commit, the worktree type, and `FOLDER CHANGED`. That column
is the worktree directory's modification time, not its creation time: adding or
deleting a file at its top level resets it. A worktree without a branch shows
`detached` in the table and `HEAD` in JSON.

## `kwt land`

```sh
kwt land --check ../feature --into . --json
```

Before bringing an agent's commits into your branch, check what would
come across and which local files overlap. Use two distinct worktree roots
registered with the same Git repository. Both need a commit and the target
must have a branch checked out. Root symlink aliases are accepted. All three
flags are required. Registration verification requires Git 2.31 or newer.

For example, the agent may still have an uncommitted note while your
untracked file `docs` occupies a path that needs to become a directory.

```json
{
  "source": {
    "common_dir": "/work/main/.git",
    "generation": "",
    "path": "/work/feature",
    "head": "db549a71b458d00df9a729dd3f9a25f25a4cb6a1",
    "branch": "feature"
  },
  "target": {
    "common_dir": "/work/main/.git",
    "generation": "",
    "path": "/work/main",
    "head": "cf6b3ed1613956a2900c96b4e01844350daae55f",
    "branch": "main"
  },
  "ancestry": "fast_forward",
  "source_changes": [{ "path": "notes.txt", "worktree": "untracked" }],
  "target_collisions": [
    { "path": "docs", "worktree": "untracked", "incoming_paths": ["docs/index.md"] }
  ],
  "target_unrelated": [{ "path": "scratch.txt", "worktree": "untracked" }],
  "observed_at": "2026-12-17T10:24:11Z"
}
```

- `fast_forward` means the target commit is an ancestor of the source.
  `equal` means both commits match. With `source_contained`, the target
  already contains the source. With `diverged`, both sides have new commits
  and Git cannot fast-forward.
- `operation_in_progress` is emitted (`"merge"`, `"cherry_pick"`, or `"revert"`)
  when the target has an unfinished `MERGE_HEAD`, `CHERRY_PICK_HEAD`, or
  `REVERT_HEAD` that blocks `git merge --ff-only`, even if there are no path
  collisions.
- `source_changes` lists edits outside the source commit. The target arrays
  use the same staged, working tree and untracked states as `kwt changes`.
  Ignored files are excluded.
- `target_collisions` lists possible blockers. Incoming paths are changes
  from the merge base to the source, or between the target and source trees
  when their histories are unrelated. Matching follows `core.ignorecase` and
  includes both sides of a rename and file/directory overlaps. Git may accept an
  overlap if the index already matches the incoming content. Unmerged index
  entries are listed here even with empty `incoming_paths`, because Git refuses
  to merge with an unmerged index.
- `target_unrelated` means no path overlap and no unmerged index entry.

The command reads Git directly without starting the daemon or creating a
generation marker. An empty `generation` means no marker exists. It rechecks
both registrations, branches and commits before returning. Changes that
revert between reads, a replacement with identical registration and HEAD,
and edits after inspection can escape detection. This is a snapshot. Run
Git separately to merge.

Exit 0 means inspection completed, including when it found blockers.
Invalid inputs and missing registrations return `invalid_request` or
`not_found` (exit 2). A detected change returns retryable
`registration_changed`. An incomplete check, including one containing
non-UTF-8 file paths, returns `inspection_failed`.
Both exit 1 and discard the snapshot.

## `kwt status`

`kwt status` shows the worktrees of the repository that contains the current
directory, and fails outside a repository. `--global` works anywhere and shows
the worktrees of every repository under `worktree.basedir`. It leaves out
checkouts elsewhere, such as a project's main checkout in another directory.

The table adds a `PATH` column with `--global`, or when a worktree has no branch,
as in the middle of a rebase; `BRANCH` then says `detached`, and JSON and CSV
say `HEAD`. It adds an `AHEAD/BEHIND` column when any count is
not zero, or with `--verbose`.

`--filter` selects worktrees by one of these names. Any other name is an error.

| Filter                    | Worktrees                                                                 |
| ------------------------- | ------------------------------------------------------------------------- |
| `changed` (`modified`)    | Any uncommitted change, including staged, untracked, and conflicted files |
| `staged`                  | At least one staged file                                                  |
| `conflicted` (`conflict`) | At least one unresolved file                                              |
| `clean` (`up to date`)    | No uncommitted changes, and recent activity                               |
| `inactive` (`stale`)      | No activity within `--stale-days`, with or without uncommitted changes    |

The three change filters ignore age, so an inactive worktree with old edits
matches both `changed` and `inactive`. Its status stays `inactive`, and its
change counts show what is uncommitted. An unresolved file counts only as a
conflict, as in `kwt changes`.

`--json` emits a `summary` and a `worktrees` array, which is empty when nothing
matches. The `summary` keys start with a capital letter, unlike all others:
`Total`, `Modified`, `Staged`, `Conflicted`, `Clean`, and `Stale`.
The summary counts each worktree once, by its status; an `unknown`
worktree counts only in `Total`. `is_current` marks only the innermost checkout
that contains the current directory.

`--csv` prints one row per worktree with its change counts, `repository`, and
`path`. `--watch` redraws the table every `--interval` seconds, which must be at
least 1. It cannot be combined with `--json` or `--csv`.

Ahead and behind counts compare a branch with the last fetched state of its
upstream, and are zero for a branch without one; `kwt status` never contacts the
network. `--no-fetch` is kept for existing scripts and changes nothing.

If a worktree folder is missing, `kwt status` warns on stderr, reports that
worktree as `unknown`, and still prints the others. The `AHEAD/BEHIND` column
also shows `unknown` for it. Reconnect the drive if the
folder is on one; otherwise run `kwt doctor`. `--global` finds worktrees by their
folders, so it does not list a missing one.

A folder without a valid `.git` file counts as missing too, for example one that an
editor recreated after you deleted the worktree. `kwt changes`, `kwt diff`,
`kwt exec`, `kwt cd`, `kwt get`, and opening a workspace refuse such a folder,
because Git run there could act on a checkout in a parent folder.
`kwt sync publish` leaves it out. If you moved the worktree's folder yourself,
run `git worktree repair <new-path>` in the repository.

## `kwt changes`

```sh
kwt changes
kwt changes /path/to/worktree
kwt changes /path/to/worktree --json
kwt changes /path/to/worktree \
  --expected-repository github.com/acme/widget \
  --expected-generation 0123456789abcdef0123456789abcdef \
  --json
```

`changes` returns one point-in-time local change set for one exact registered
worktree. The optional path defaults to the current directory. The foreground
CLI converts the literal path to an absolute path without resolving it to a
different spelling; inventory then applies the platform's native canonical
path comparison and returns the authoritative worktree path. A path that does
not exist returns `not_found`. An empty path or expected identity value returns
`invalid_request`.

Human output identifies the quoted repository and worktree path, durable
generation, and observation time before listing quoted changed paths. Each
path has separate `staged` and `working tree` states; `-` means that side has no
change, including an unmerged index slot that is not a staged change. Rename
output shows the quoted original and resulting paths. A clean worktree says
`No changed files`.

`--json` emits one `InspectionResult` object:

```json
{
  "worktree": {
    "repository": "github.com/acme/widget",
    "path": "/work/widget",
    "generation": "0123456789abcdef0123456789abcdef"
  },
  "changes": {
    "state": "modified",
    "summary": {
      "modified": 1,
      "added": 0,
      "deleted": 0,
      "untracked": 0,
      "staged": 0,
      "conflicts": 0
    },
    "files": [
      {
        "path": "README.md",
        "worktree": "modified"
      }
    ]
  },
  "observed_at": "2026-08-20T18:00:00Z"
}
```

`files` is always present, including `"files": []` for a clean worktree.
Paths are JSON strings, so valid UTF-8 names containing spaces, tabs, newlines,
and native Windows path forms do not require a secondary delimiter convention.
Ill-formed UTF-8 Unix filename bytes are not a lossless part of this JSON
contract. File order is deterministic. `index` and `worktree` describe the two
porcelain-v2 sides; `original_path` is present for a rename or copy.
`summary.staged` is orthogonal to the mutually exclusive semantic buckets and
does not include conflicted paths.

An untracked-only worktree has overall `state: "modified"`; use
`summary.untracked` and each file's `worktree: "untracked"` value to distinguish
it from tracked modifications. If the exact change list exceeds the bounded
status-output limit, the command returns non-retryable `inspection_failed` with
`worktree change list is too large to inspect` rather than returning partial
file records.

The optional expected repository and generation flags are independent
compare-and-fail guards. A mismatch returns retryable `registration_changed`;
the caller must refresh instead of presenting the discarded snapshot. The
other stable command codes are `invalid_request`, `not_found`, and
`inspection_failed`, plus the shared daemon and inventory codes that can occur
while obtaining current authoritative inventory. `invalid_request` and
`not_found` exit `2`; other domain failures exit `1`. With `--json`, failures
use the shared `{ "error": ... }` envelope. Error `code`, `retryable`, and
documented detail types are contractual; `message` remains explanatory prose.
Exhausting the command's internal Git budget returns retryable
`inspection_failed`; cancellation by the caller remains a context cancellation.

Inventory comes from the same-machine daemon, but both durable-generation
checks and the bounded porcelain-v2 status read execute in the invoking
foreground process. The command strips Kwt-protected credentials, disables
optional Git index writes, uses a locale-independent parser, and honors the
five-second Git-operation budget; cleanup is additionally bounded to 100
milliseconds when a descendant retains an output descriptor. `kwt changes`
fails closed if the inventory lacks the effective configuration. The command
does not fetch, calculate activity or
ahead/behind state, run diff or numstat, generate patches, discover siblings,
watch, or require tmux. The same command and JSON contract are available on
macOS, Linux, and Windows.

## `kwt diff`

```sh
kwt diff /path/to/worktree --from HEAD~2 --path internal/api --stat
kwt diff /path/to/worktree --from main --path internal/api --path docs --patch > changes.patch
```

`diff` resolves `--from` to a local commit without fetching. It compares that
commit with the current files, including committed, staged and unstaged changes.
A committed edit undone on disk disappears from the comparison. Use `kwt changes`
for the separate index and working-tree states.

Repeat `--path` for literal repository-relative files or directories, using
forward slashes. A trailing slash is ignored. Omit it to include everything. A selection of `internal/api`
includes its descendants and excludes `internal/api2`. Moves count as a deletion
and an addition, so a move across the boundary leaves one path outside it.

The default `--stat` shows the resolved commit, the number of distinct changed
paths outside the selection, quoted tracked and untracked names, and Git's
tracked diffstat. A staged deletion with an untracked replacement appears in
both lists but counts once when omitted. Ignored untracked files are excluded.
With `--patch`, stdout contains only Git's tracked patch, including binary
changes. The summary goes to stderr. Neither mode includes untracked contents.

The command uses the same exact registered root and generation checks as
`kwt changes`. The Git reads share a five-second budget, with a 1 MiB limit
per command output stream. A changed generation, timeout or overflow fails
without emitting a partial patch. Concurrent edits can still change files
between the name and content reads.
The unfiltered name lists also share the 1 MiB limit; `--path` cannot shrink them.

## `kwt tmux`

`kwt tmux list` temporarily unions Kwt-managed standalone and workspace
sessions from the dedicated `kwt` server and the default server during the
adoption window. Human,
picker, attach, and kill surfaces display `[kwt]` or `[default]` so equal-name
sessions remain distinguishable; JSON includes `tmux_socket_name` and
`tmux_attach_mode`. New standalone sessions are created only on the dedicated
server. Attach and kill retain the selected endpoint rather than inferring it
from the session name.

`kwt tmux run "command"` starts the command in the background and prints how to
attach. Pass `--no-detach` to attach immediately, which needs a terminal. When
the command ends, its session stays with the output and exit status until you
run `kwt tmux kill`. Pass `--auto-cleanup` to remove the session instead.
`kwt session snapshot` leaves finished sessions out. A folder whose path
contains `#[` is refused, because tmux cannot start there.
`--context` rejects `wt` and `workspace`, which are reserved for managed
worktree and directory-workspace session names.

`kwt tmux attach` and `kwt tmux kill` accept a session name, the `--id` given to
`kwt tmux run`, the `context/id` that `kwt tmux list` prints, or part of a name.
An exact match wins over partial matches. If several sessions still match, a
picker opens. If the picker cannot open, the command fails and lists the full
session names to pass.

When the command of a `kwt tmux run` session has ended, `kwt tmux list` shows
`finished` and the exit status in the `STATUS` column. JSON has `finished` and
`exit_status`, and CSV has the same two columns at the end. A command that a
signal ended has no exit status: JSON omits the field and CSV leaves it empty.
Every other session is `running`, and its `finished` is `false`.

`kwt tmux list --watch` refreshes the table until you press Ctrl+C. It cannot be
combined with `--json` or `--csv`.

`kwt tmux kill` asks for confirmation before terminating selected sessions.
Pass `--yes` to skip confirmation; `--force` remains supported as a compatible
alias. In a script, where standard input is not a terminal, it kills nothing and
exits 1 without `--yes`. Answering no also kills nothing, and exits 0.

## `kwt rex`

[Rex](https://www.superlogical.com/rex/docs) has no client that runs inside
another terminal. `kwt rex` fills that gap, so a terminal front end such as
Ghosthub can show Rex sessions, draw their windows and splits, read Program
Status records, and manage session and window lifecycles.

```sh
kwt rex ls --json
kwt rex attach [--session SESSION_ID] BLOCK_ID
kwt rex control WINDOW_ID
kwt rex control --session SESSION_ID
kwt rex new [--label LABEL] [--cwd DIR] [--session SESSION_ID]
kwt rex rename SESSION_ID -- LABEL
kwt rex rename --window WINDOW_ID [--session SESSION_ID] -- LABEL
kwt rex close WINDOW_ID [--session SESSION_ID]
kwt rex kill SESSION_ID
```

`ls` lists every terminal placed in a window on this account's Rex server. With
`--json`, top-level `sessions` lists every session (including sessions with no
windows) with `session_id`, `label`, optional `active_window_id` (omitted when
windowless), and `windows` array (`window_id`, `label`, `index` counting from
1, and `focused_block_id`, omitted when no block has focus). Each entry in
`terminals` carries its
session, window, label, the title its program set, its foreground program and
working directory, and `statuses` (a map from OSC 7501 record ID, with `""` for
the root record, to `state`, `kind`, `app`, `effective_app`, `title`, `msg`,
and RFC 3339 `updated_at`). `"statuses": {}` means the server supports Program
Status and reported zero records for that pane; `statuses` is omitted when an
older server does not implement `program_status` or the block vanished mid-read.
`name` is what Rex shows for the terminal: the title, or else the program and
directory, such as `zsh ~/src`. `status` is `running`, `not_installed`, or
`not_running`; the last two are normal and list empty `sessions` and `terminals`
arrays. None of these commands starts a Rex server. `REX_SERVER` selects the
server: `unix://PATH` on this machine, or `http://HOST:PORT` or `https://HOST`
for a server with a
[network listener](https://www.superlogical.com/rex/docs/linux/remote-access),
such as its tailnet address. Otherwise kwt asks the `rex` command on `PATH`, or
the one inside Rex for Mac, for its server. kwt gives up on a server that does
not finish connecting within 10 seconds. Once connected, an attach or control
connection stays open as long as the server does.

`attach` paints the terminal's current screen, then streams its output and
types your input into it. Pass `--session SESSION_ID` when the owning session
is already known to skip scanning every session. It takes the terminal's size
from yours, so Rex.app or another viewer showing the same terminal follows it.
Close your terminal to detach; the program keeps running. The attach ends when
the program exits. Rex owns the session's windows and splits. `attach` shows
only the selected terminal.

`control` is for a front end that draws panes itself: it attaches each pane
with `attach` and follows and changes the layout through `control`. It speaks
JSON, one object per line.

- `kwt rex control WINDOW_ID` follows one window's session view and emits a
  `terminals` map for that window's terminal blocks (`name`, `title`, `program`,
  `cwd`). It writes a view when it starts and again after each layout or pane
  name change.
- `kwt rex control --session SESSION_ID` (mutually exclusive with positional
  `WINDOW_ID`) follows the whole session: every window, `active_window_id`,
  labels, and a `terminals` map covering every window in the session with each
  pane's `statuses`. It re-reads on `program_status_changed` and
  `program_status_removed` events in addition to layout and pane name changes,
  and never changes focus on open or reconnect.

Changes that arrive while either mode reads cost one more read, not one each.

```json
{"type":"view","view":{"session_id":"session:...","active_window_id":"window:...","windows":[...]},"terminals":{"block:...":{"name":"zsh ~/src","statuses":{}}}}
```

Each request line names a method and its parameters; the command fills in
the session and writes a reply with the request's `id`:

```json
{"id":1,"method":"session.new_split","params":{"anchor_id":"block:...","direction":"horizontal","side":"after","focus":true,"layout":{"block":{"flavor":"com.superlogical.terminal.shell"}}}}
{"type":"reply","id":1,"result":{"block_ids":["block:..."]}}
{"type":"reply","id":2,"error":{"code":"block_not_found","message":"..."}}
```

Window mode accepts the tiled layout methods (`session.new_split`,
`session.resize_pane`, `session.focus_block`, `session.focus_direction`,
`session.focus_next_pane`, `session.focus_previous_pane`, `session.zoom_block`,
`block.close`, `session.move_block`, `session.swap_blocks`) and floating-layer
methods (`session.new_layer`, `session.float_block`, `session.resize_layer`,
`session.raise_layer`, `session.lower_layer`, `session.set_layer_state`,
`session.close_layer`). Session mode adds `session.focus_window`,
`session.focus_next_window`, `session.focus_previous_window`,
`session.new_window`, `session.close_window` (requiring an explicit
`window_id`), `session.set_window_label`, and `session.set_label`.
`session.destroy` is refused on the control stream; use `kwt rex kill` instead.
Any other method gets a `method_not_allowed` error. Rex ignores an
`idempotency_key` sent on this stream, so a `session.new_window` that failed in
transit may still have created the window: check the next view before sending
it again. The command writes
`{"type":"ended"}` and exits when the session ends, and exits when its input
closes.

`new` opens a shell in a new window and prints the window's session and
window IDs, so a front end can show it with `control`:

```json
{ "session_id": "session:...", "window_id": "window:..." }
```

Without `--session`, the window starts a new session, and `--label` names the
session; Rex chooses a name otherwise. With `--session`, the window joins that
session as its active window, and `--label` names the window. `--cwd` starts
the shell in that directory instead of Rex's default. A relative `--cwd` is
resolved from kwt's directory; for a Rex server at a network address, `--cwd`
must be an absolute path on the server's machine and is sent as given.

`rename`, `close`, and `kill` are one-shot lifecycle commands that take
explicit IDs only and never start a server:

- `kwt rex rename SESSION_ID -- LABEL` renames a session; `kwt rex rename
  --window WINDOW_ID [--session SESSION_ID] -- LABEL` renames a window. Pass
  `--` before `LABEL` so labels starting with `-` are not parsed as flags.
- `kwt rex close WINDOW_ID [--session SESSION_ID]` closes one window and ends
  the programs running in it.
- `kwt rex kill SESSION_ID` destroys a session and all of its windows.

Each one-shot verb accepts `--json` to print the affected IDs (`session_id`,
and `window_id` or effective `label` stored by Rex as applicable) and exits
with status `3` when the target session or window does not exist. `kwt rex
kill` exits with status `4` when `session.destroy` was sent to Rex but the
connection dropped before a reply arrived, signaling callers to reconcile
against a fresh `running` inventory. Once connected, these commands wait for
Rex's answer with no time limit of their own, so a caller that needs one sets
it.

## `kwt agent-hook`

Agent hooks let a terminal front end such as Ghosthub show which tmux, Rex, or
Herdr Core sessions have an agent waiting for you.

```sh
kwt agent-hook install                  # every agent set up on this host
kwt agent-hook install --agent codex
kwt agent-hook install --dry-run        # preview changes
kwt agent-hook install --replace        # take over hooks written by another manager
kwt agent-hook uninstall --dry-run --json # list hooks that would be removed
kwt agent-hook status --json
kwt agent-hook uninstall
```

`install` adds kwt's hooks to each agent's user config. Without `--agent`, it
updates every supported agent whose config directory already exists. Naming an
agent whose config directory is missing is an error. Reinstalling replaces
kwt's recorded hooks and leaves any agent holding hooks with kwt's marker
written by another manager (such as Skillshare or a dotfiles repo) skipped,
naming who owns them and exiting non-zero unless `--replace` is passed.
`uninstall` removes kwt's recorded hooks and leaves foreign marker entries
intact, naming who owns them and exiting non-zero unless `--replace` is passed.
When upgrading from an older `kwt` before ownership sidecars existed, exact
matches adopt automatically; hooks pointing at a moved `kwt` path need
`kwt agent-hook install --replace` once. Codex asks you to trust new hooks once
through `/hooks`.

Codex lists each hook by a name such as `kwt session start`; a reinstall keeps
names you changed and does not add names to hooks that are already current,
because Codex would ask you to review them again.

Use `--dry-run` with `install` or `uninstall` to preview config changes
without writing files, running hooks, or granting trust. Preview JSON includes
`dry_run: true`. With `--json`, install
lists each agent checked, its config path, whether it would change, and any
`foreign` marker hooks; uninstall lists agents with kwt hooks to remove or
foreign marker hooks that would be kept. An uninstall preview with nothing to
remove and no foreign hooks prints no text, or an empty agents list with
`--json`.

Each hook writes the tmux pane option `@kwt_agent` when running in tmux, or an
OSC 7501 Program Status child record (`id=kwt`) to the pane's controlling TTY
when running directly inside a Rex terminal (`TERM_PROGRAM=rex`, valid
`REX_BLOCK`, and `TMUX` unset) or a Herdr Core terminal (`HC_TERMINAL_ID` set
and `TMUX` unset):

| Event                               | tmux `@kwt_agent` value           | Rex / Core OSC 7501 (`id=kwt`)      |
| ----------------------------------- | --------------------------------- | ----------------------------------- |
| Prompt submitted, tool finished     | `working <unix-seconds> <agent>`  | `state=working:app=<agent>`         |
| Permission request or prompt        | `approval <unix-seconds> <agent>` | `state=blocked:kind=permission:...` |
| Question tool or elicitation dialog | `input <unix-seconds> <agent>`    | `state=blocked:kind=question:...`   |
| Turn finished (`Stop`)              | `done <unix-seconds> <agent>`     | `state=done:app=<agent>`            |
| Session start or end                | option removed                    | `id=kwt:state=clear` (root kept)    |

A session start that follows context compaction leaves the state unchanged,
because the turn may still be running.

In Rex and Herdr Core, clearing only targets the `id=kwt` child record so the
terminal's root Program Status record is never disturbed. When an agent spawns
hooks in a new session (`setsid`) with captured stdout, kwt walks ancestor
processes strictly below the nearest `rex` or `herdr-core` server process to
find the terminal's same-UID TTY character device, failing closed if no
server ancestor owns that TTY, if the hook runs beneath Codex's shared
`app-server` daemon, or if kwt cannot read an ancestor's command line to rule
that daemon out. Writes are nonblocking so a backpressured PTY drops the
best-effort report immediately instead of delaying the hook. Nested tmux inside
Rex or Herdr Core reports through tmux only. Rex and Core reporting works on
macOS, Linux, and other Unix systems; on Windows the hook reports nothing to
Rex or Core.

`agy` has no permission or session-end hooks, so its panes show only
`working` and `done`, and the state stays after `agy` exits.

Subagent events and Claude Code's `idle_prompt` reminder are ignored. Outside
tmux, Rex, and Herdr Core, or when none of those backends is available, the
hook does nothing. In tmux, it also does nothing when it runs outside the pane
its tmux environment names, as Codex's shared background server runs every
session's hooks with the environment of the pane that started the server. The
hook always exits successfully and ignores kwt configuration errors, so it
never interrupts the agent.

`status --json` reports each agent's `config_path`, whether it is `available`
(config directory exists), `installed` (any kwt-owned hook present), `current`
(hooks match this kwt executable and event set with no foreign marker hooks),
and any `foreign` marker hooks present in that config (`event`, `matcher`,
`command`, and `managed_by`). Pass `--executable` to install or compare a
different kwt path (recorded hooks pointing at another kwt path move on
reinstall; pre-sidecar hooks at a moved path need `--replace` once).

A plain `install` leaves Claude Code and Codex hooks that run another kwt
alone while that kwt still exists, so updating an app that ships its own kwt
does not make Codex ask you to trust the hooks again. With `--executable`,
`install` moves those hooks to the named kwt, and `status` reports them as not
current until it does. Codex then asks once in `/hooks` to trust the new
commands.

The same hooks keep [saved tmux sessions](#kwt-session) current. After writing
`@kwt_agent`, a hook records the pane's conversation and launch settings in
the pane option `@kwt_agent_resume`, then saves the pane's tmux server with
the time left in its 2-second budget. A busy lock or a spent budget skips the
save and keeps the last one.

## `kwt session`

`kwt session` brings tmux sessions back after a reboot or a tmux
`kill-server`, with each pane's Claude Code, Codex, or Antigravity CLI (`agy`)
conversation resumed in
the pane where it ran.

```sh
kwt session snapshot --json   # save now, list what can be restored
kwt session restore --all
kwt session restore ID...
kwt session restore --continue ID...  # also continue turns the restart cut short
kwt session dismiss ID...     # or --all
kwt session forget --socket PATH --session-id '$3' --server-pid PID --created TIME
```

kwt saves the default tmux server, kwt's own server, and every server it saved
before. [Agent hooks](#kwt-agent-hook) save as agents work, and
`snapshot` saves on demand. A hook saves when its pane's conversation changed,
when a turn starts or ends or the agent waits on you, or when the last save is
more than five seconds old, so an agent's tool calls do not each pay for a
save. Each save keeps the state the pane's hook last recorded (`working`,
`approval`, `input`, or `done`), which tells a restore whether a turn was
running. A session becomes restorable once the server it
ran on is gone: a save that finds no server, or a server with a new PID or
start time, turns the last saved state into restorable entries. A save that
cannot reach the server changes nothing.

A save also records agents that have no hook record, such as one started
before its hooks were installed. kwt looks among the processes of each pane
that is not at its shell prompt. A Claude Code process names its
conversation in `sessions/<pid>.json` under its configuration directory
(`CLAUDE_CONFIG_DIR`, or `~/.claude`). On Linux, a Codex process holds its
conversation's rollout file open. A Codex process with several rollout files
open, such as its shared app server, is skipped. A pane with two agents in
different conversations, such as one suspended in the shell, records
neither and drops the one recorded earlier. Once a hook reports on a
conversation found this way, kwt keeps what the hook reports. A
conversation found this way survives the same 10-second grace as a hook
record after its agent exits. One the person ended on purpose is not
recorded again from the process that ended it; a later process that resumes
it is. On macOS, kwt cannot see a Codex process's open files, so
Codex needs its hooks there.

`snapshot --json` prints `{"entries": [...]}`. Each entry has an opaque `id`,
its `socket` (`path`, and `name` for a `-L` socket), `session`, `saved_at`
(Unix milliseconds), `windows` and `panes` counts, the `agents` it will
resume, `interrupted` with the agent of each pane whose turn the server's loss
cut short, `name_taken` when a live session already uses the name, `worktree`
for a kwt worktree session, and `state` (`pending`, `creating`, or
`launching`). Entry IDs change each time a server is lost.

`restore` rebuilds each session on the server it came from:

- **Layout:** windows come back at their saved indexes with their names,
  pane geometry, active pane, and zoom. When tmux cannot reproduce the saved
  layout, the window is tiled and the report notes `layout differs`.
- **Environment:** restored panes do not see kwt's launcher-state variables
  or configured credentials, even on a server started outside kwt, as in
  kwt's workspace sessions.
- **Directories:** each pane starts in its saved directory. A pane whose
  directory is gone starts in your home directory, runs nothing, and is
  reported as `directory missing`.
- **Conversations:** a pane that ran Claude Code, Codex, or `agy` resumes that
  conversation with the launch settings kwt recognized, such as the model and
  permission mode. A Codex conversation resumes with the model and
  reasoning effort its last turn used, as recorded in its rollout file. If it
  was launched with a sandbox or approval flag, a stricter value from the last
  turn replaces that flag. A looser one does not, so after a restore Codex can ask
  again for what you allowed with `/permissions`. Without such a flag, the Codex
  config decides. A Claude Code conversation
  resumes with the model of its last reply, as recorded in its transcript. So a `/model` change after launch is kept. The report names any flags it dropped, never
  their values.
  Newer Codex versions refuse `-a untrusted`. The restored pane checks this when
  it starts, after the report, and leaves the flag out if Codex refuses it, is
  0.160 or later, and the conversation recorded that policy, because Codex then
  takes it from there. Otherwise the agent stops with Codex's error instead of
  running without the limit. Update Codex, or resume the conversation yourself.
  The agent starts as the program configured in `[agents]`, or by name from
  the pane's `PATH`, so an agent update between save and restore does not
  break the resume.
  A pane whose conversation file is gone runs nothing and is reported as
  `conversation not found`.
  When kwt does not know all of an agent's launch flags, it also leaves out
  those that let the agent act without asking, since an unknown flag can be what
  limited it. The agent then asks, unless its own configuration says otherwise.
  The report says so and names those flags.
- **Continuing interrupted turns:** with `--continue`, a conversation that was
  in the middle of a turn when its server was lost resumes with a message
  telling the agent the machine restarted, that its processes and temporary
  files may be gone, and to check its work before it continues. A Codex turn
  counts as interrupted when its rollout records the turn's start and neither
  its completion nor its abort, unless its hook last recorded it waiting for
  your approval or answer. A Claude Code turn counts when its hook last
  recorded `working`, unless its transcript ends with you stopping the turn
  with Esc. Hooks save each change of activity at once, and an
  agent that a shutdown ends before tmux stops keeps its saved activity.
  Agents that finished, were waiting on you, or that kwt cannot read resume
  without the message, as does `agy`. Without `--continue`, no conversation
  gets the message.
- **Preset agents:** a pane where a layout preset started a configured agent
  runs that agent's configured command again.
- **Worktree and directory workspace sessions** are created through
  `kwt open`'s path, so they keep kwt's environment cleanup and workspace
  markers. Opening one with `kwt open` also restores its saved session. A
  worktree matches by its path and checkout, so switching or renaming its
  branch does not matter; the session comes back under the current branch's
  name, reported in `live`. A directory must still be registered under the
  same name.
  `--layout` or `--select-layout` opens the chosen layout instead. When kwt
  cannot read the server to tell whether a saved session applies, `kwt open`
  fails rather than reuse the saved session's name. A
  worktree whose path now holds another checkout or none, or a directory that is no
  longer registered under the same name, is skipped as `worktree changed`.
- **Pull-request workspaces** are never saved, and no program starts in a
  pull-request checkout, including one moved to another path. While kwt
  cannot read its pull-request records, a save changes nothing and the last
  good snapshot stays.
- A session whose name is in use is skipped. Rename or kill the live session,
  or dismiss the saved one.
- **Saved sessions that share a name** are all kept, for example a session
  saved before a reboot and a fresh one that took its name afterward.
  `restore` and `kwt open` take the one saved last and skip the others as
  `a newer saved session has this name`. Sessions one worktree saved on
  different branches are treated the same way, and the older ones are skipped
  as `a newer saved session has this worktree`. Restore an older one by ID once the
  name is free, or dismiss it.

Each restored pane starts tmux's `default-shell` as a login shell, never
`default-command`, so no program runs before the layout is ready. Restore
types `kwt session exec` into each pane that resumes a conversation; the pane
starts the agent once and only in its own shell. `restore --json`
reports each entry's `outcome` (`restored`, `partially restored`, `skipped`,
`failed`, or `not found`), a `reason`, the new session's `live` endpoint, and
each pane's `status` (`none`, `waiting`, `started`, or `failed`) with its
`note`, and `continued` when it resumed with the continue message. `partially restored` means a pane is still starting or failed to
start. The command exits non-zero when an entry failed or an ID was not
found. Running `restore` again after an interruption cleans up the unfinished
session and starts over; a session whose launches were handed off is
reported as `already restored`. A restored entry stays saved until a save
records the restored session, so losing the server again before then leaves
it restorable.

`dismiss` deletes saved entries without restoring them. A session closed with
`kwt tmux kill` or `K` in the dashboard is not offered for restore. Front ends run
`forget` after they kill a session on purpose, so it is not offered for
restore. The server PID and `#{session_created}` time keep a reused session ID
from matching another session. `--socket-name NAME` names the socket as
`tmux -L NAME` does, in place of `--socket PATH`, so a front end can forget a
session after killing the server's last session, when tmux can no longer
report the path.

Saved state lives in `$KWT_HOME/tmux/` (or `~/.config/kwt/tmux/`): one live
snapshot and one restorable file per tmux socket, written atomically with mode
`0600`, because launch arguments can contain secrets. kwt uses a tmux socket
only when the socket belongs to your account, is not a symbolic link, and its
directory belongs to you or to root, so another account's server is never
saved or restored into.

Known limits:

- Conversations are recorded only on tmux 3.0 or newer, which added pane
  options.
- A pane in a submodule or nested checkout inside a pull-request checkout
  that has moved is not recognized as protected.
- A session killed with plain tmux commands stays saved until the next save
  while its server runs. Killing the last session stops the server unless
  tmux's `exit-empty` option is off. kwt cannot tell that stop apart from a
  reboot, so the session becomes restorable; dismiss it.
- A Codex session that joins Codex's shared background server is not
  recorded and comes back as a shell. The server runs that session's hooks in
  its own process, which does not tell kwt the session's pane, so kwt ignores
  them rather than record another pane. Start Codex with `--no-daemon` to
  keep its hooks in its own process; kwt keeps that flag on restore.
- Codex and `agy` do not report a deliberate exit, so kwt infers one from two
  saves. A reboot right after quitting either can resume the closed
  conversation, and
  a slow shutdown can drop a live one.
- kwt replays the Claude permission mode the last hook saw. A mode change
  after that is lost.
- A Claude Code `/model` change made after the last reply is lost, and so is
  a context-window choice such as `[1m]`, which the transcript does not
  record.
- A Codex `/model` change made after the last turn started is lost, as is
  any change in a compressed rollout file.
- `--continue` reads Claude Code's state from its hooks, so a Claude Code
  pane without kwt's hooks is never continued. A Claude Code turn the person
  stopped with Esc before any reply, which newer Claude Code versions do not
  record, or whose stop was followed by another entry in the conversation,
  such as a local command, still reads as `working` and is continued. Sessions that `kwt open` restores are never continued.
- kwt does not confirm that the agent started or found its conversation. A
  launch that fails right after its handoff can still be reported as
  `started`. The pane shows the error.
- When kwt could not read an agent's arguments, it resumes with the
  configured command split on spaces. A command that needs shell quoting or
  an `env` wrapper does not resume.
- A window linked into several sessions is rebuilt twice when only one of
  them is restored and the server is lost again before the others are.
- An ordinary checkout at a path kwt still records as a pull-request checkout
  is treated as one, so its sessions are not saved.
- The dashboard and daemon open worktrees without the restore step. Use
  `kwt session restore` for those sessions.
- A worktree or directory workspace session that ran on the default tmux
  server is skipped as `worktree changed`, because kwt opens workspace
  sessions on its own server.
- A workspace session whose working directory was changed with
  `tmux attach-session -c` is also skipped as `worktree changed`. Opening its
  workspace with `kwt open` still restores it, unless a session that was not
  moved is saved for that workspace too.
- kwt does not replay a `CLAUDE_CONFIG_DIR` or `CODEX_HOME` that was set for
  one launch. A conversation started that way does not resume.
- A restore that kwt was killed in the middle of leaves a half-built session.
  If the server is then lost before `restore` runs again, that session is
  saved as the newest one with its name. Restore the older entry by ID.
- When an agent has not started ten seconds after a restore, for example
  behind a slow login shell, and the server is lost again, that pane comes
  back without its conversation.
- Some tmux versions, such as 3.6, number panes by their place in the window.
  A restored window whose saved pane order differed from the panes' places,
  such as a main pane on the right, has the saved layout with renumbered
  panes.
- A restore stopped while it types the handoffs leaves the untyped panes
  `waiting`, and running `restore` again reports `already restored`. Dismiss
  the entry and resume those conversations by hand.
- A tab or newline in a directory or window name breaks saves of that tmux
  server.

## `kwt remove`

`kwt remove <pattern>` deletes without asking only when the pattern is one
worktree's exact branch name, including case, or its absolute path. A match on
part of a branch name or path, or on several worktrees, opens the picker.
Without a terminal on stdin the command deletes nothing, lists the candidates,
and exits `1`, so repeating a removal cannot delete a similarly named worktree.
`--dry-run` and `--force` follow the same rule. An empty pattern, such as an
unset variable in `kwt remove "$branch"`, is refused; omit the argument to open
the picker. Without a terminal, omitting it also deletes nothing and lists the
candidates.

With `-g`, `<repository>:<branch>` also counts as an exact name. An exact branch
name still asks when it is part of another worktree's name or path; pass the
absolute path to select one worktree unattended. Detached worktrees share the
label `HEAD`, so select them by path. While kwt cannot read a repository or
folder under `worktree.basedir`, no name counts as exact, because the same name
could exist there. A warning says which one, and an absolute path still works.

`--if-generation <id>` makes a single-worktree removal conditional on the
`generation` value returned by `kwt list --json`. Kwt stores this random
identity in the worktree's Git administrative directory and compares it while
holding the repository's worktree-mutation lock, so automation cannot delete a
replacement checkout created at the same path. Ordinary directory changes do
not alter the generation.

Removal is executed by the same-machine daemon through kwt's public Go service.
The daemon reopens the named repository and revalidates the exact path,
generation, main-worktree status, and lock state while holding the repository's
cross-process mutation lock. It also performs generation-safe registry cleanup.
Immediately before removal, it rejects a worktree used as the current working
directory of a visible live process, including a process whose working
directory is nested inside the worktree. The conflict lists the process IDs to
stop. If the worktree's kwt session is open, the error also gives the command
that closes it. If the operating system refuses
working-directory inspection for a live process whose effective user is the
current user, removal also fails closed with that PID.
Git then refuses a dirty worktree. Untracked files count as dirty even when
`status.showUntrackedFiles` is `no`.
Removal also refuses when a file marked `skip-worktree` or `assume-unchanged`
differs from the index, because Git reports that file as clean. The refusal names
the files and prints a `git diff` command that shows a change. Marked files that
are unchanged, or absent because of a sparse checkout, do not block removal.
`kwt status` and `kwt changes` do not show these changes. Confirming "discard
changes" in the dashboard does not delete them either.
`--force` bypasses both process checks, Git's dirty-worktree refusal, and the
refusal for these hidden changes.
Removal also refuses, even with `--force`, when another registered worktree of
the same repository lies inside the one being removed, and names it. Remove the
nested worktree first, or move it with `git worktree move`. If another repository
owns the inner folder, or kwt cannot confirm its owner, the refusal points to
`kwt doctor`. Do not remove that folder. A nested registration whose folder is
already gone does not block removal.
The same applies to a worktree of a different repository. kwt finds these in its
worktree registry and in Git's records of every registered project, and the
refusal names the repository. It does not search the folder, so it cannot detect
a worktree of a repository it does not know, or of a project whose folder it
cannot read or that does not answer within two seconds. Full clones do not block
removal.
The CLI and TUI retain selection, output, fleet publication, and tmux-session
cleanup; stale inventory alone never authorizes deletion.
`-b` deletes the branch when Git considers it merged. It also deletes a branch
that is still at the fetched `origin` commit where `kwt add -b` started it, even
if your local default branch is behind. kwt records that commit in
`branch.<name>.kwtbase` in the repository's Git configuration.
`--force-delete-branch` skips these checks. If files of the worktree cannot be
deleted, the branch stays, and the error names both.
When several worktrees are selected, kwt removes nested ones before the
worktrees that contain them, attempts each one, and prints each failure as it
happens. It exits `1` if any selected worktree was refused or not
fully removed, including a removed worktree whose `-b` branch deletion failed
and an indeterminate removal outcome.

`--force` also stops the worktree's own kwt session after the removal,
including the private session of an imported pull request. Other
sessions keep running. If the session cannot be stopped, kwt says so and exits
`1`; the worktree is still removed. Removal does not stop a live Herdr Core
workspace; it refuses instead.

A worktree with initialized submodules needs `--force`, because Git does not
remove it otherwise. The refusal prints a `kwt remove -g -f <path>` command that
works from any directory. Git does not check such a worktree for local changes
first, so look before you use it.

Without `--force`, removal also refuses while a rebase, merge, cherry-pick,
revert, bisect, or `git am` is in progress in the worktree, even if its files are
clean, and names the operation. Confirming "discard changes" in the dashboard
does not skip this check.

`--dry-run` shows the reason under a worktree that removal would refuse, such as
one that Git has locked or, without `--force`, one with a rebase in progress. It
does not check for local changes or running processes.
`--force-delete-branch` without `-b` is an error,
and nothing is removed. A pattern that matches only the primary checkout is also
an error, because kwt never removes that checkout.

Outside a Git repository, `kwt remove` selects from all worktrees, as with `-g`.

An absolute path selects exactly the checkout at that path, or fails and removes
nothing. It never matches a similar path. With `-g`, the checkout can be outside
the base directory. To remove a worktree whose folder is already gone but which
Git still lists, pass its path without `-g` inside its repository.

Automation that has confirmed terminal-session state can add
`--if-session-name` with `--if-session-absent`.
`--if-session-socket-directory` selects an explicit `TMUX_TMPDIR`.
`--if-session-socket-name` selects an exact named socket such as the
workspace-specific server used by an imported pull request. Supply both
selectors for a legacy named socket located under an explicit `TMUX_TMPDIR`;
otherwise omit the directory to use the canonical named-socket location.
These flags require `--if-generation`. Kwt revalidates absence while holding
the same project lifecycle fences used by guarded `kwt open`. A live-session
identity is rejected with a retryable conflict: callers must explicitly stop
the exact session, freshly confirm absence, and retry. Kwt does not claim an
atomic live-session freeze on a shared tmux server because tmux command queues
can continue changing topology while an external signal helper starts.
Known Git removal failures use the stable `removal_failed` code and preserve
their credential-sanitized message and partial-result fields across the daemon
boundary. Unexpected failures use `internal` and withhold their cause.
If a removal response is lost, the client requests a fresh bounded repository
inventory. A missing original generation is reported as an irreversible partial
result so fleet publication, TUI refresh, and session cleanup still run. If the
postcondition cannot be observed, the client reports an indeterminate transport
failure and requests fleet/UI refresh without claiming removal or killing tmux.

When opted in (`[recovery] enabled = true`, default `false`), `kwt remove` and
`kwt prune` move removed worktrees into a same-filesystem trash folder and pin
`HEAD` under `refs/kwt/trash/<id>` until expiry (default `14d`), preserving
uncommitted changes, ignored files, submodules, and imported pull-request
metadata intact.

## `kwt recover`

```sh
kwt recover
kwt recover list [--json]
kwt recover <id> [--to <path>] [--dry-run] [--json]
kwt recover delete <id>
kwt recover prune [--older-than <duration> | --all] [--dry-run] [--json]
```

Lists, restores, or purges worktrees moved to same-filesystem trash on removal.
Restoring moves the checkout and its Git administrative directory back into
place under the same creation lease and repository lock used by worktree
creation, recreates the deleted branch if absent (or detaches `HEAD` if the
branch moved or is checked out elsewhere), repairs submodule links, and
restores registry review flags and pull-request provenance. Expired entries
are purged automatically during `kwt recover list`, `kwt recover prune`, and
subsequent removals.

## `kwt disk`

List the largest Git-ignored folders and their disk sizes in each worktree so
you can decide what to remove yourself. This command deletes nothing.

```sh
kwt disk
kwt disk -g
kwt disk --top 0 --json
```

Inside a Git repository, `kwt disk` inspects that repository's worktrees unless
`-g` is passed. Outside a Git repository, it inspects worktrees across
`worktree.basedir`, the same as `kwt list`. `--top` limits how many ignored
folders are listed per worktree (default `5`; pass `0` for all). Symlinks are
not followed and hard-linked files are counted once per folder.

## `kwt doctor`

Requires Git 2.31 or newer.

```sh
kwt doctor          # inspect without changing anything
kwt doctor --fix    # apply only confirmed, unambiguous repairs
kwt doctor --json   # emit exact findings for automation
kwt doctor --quiet  # print nothing; use the exit status
```

Doctor reads project registrations, Git worktree metadata, filesystem
backlinks, the global worktree directory, and live registry paths. The human
report starts with a summary, lists **Ready to fix** findings before **Needs
review**, and omits healthy repositories. Long home and temporary paths are
shortened for display; `--json` keeps exact paths and versioned evidence.
After `--fix`, the report first lists each completed repair under **Fixed**,
followed by findings that remain after the rescan. JSON exposes the same
repairs in `fixed` and counts them in `summary.fixed_findings`. Use `--quiet`
when only the exit status matters; it cannot be combined with `--json`.

If `kwt add` is still creating a worktree, doctor prints `Worktree creation in
progress` with its path, and JSON has the path in the repository's
`creating_worktree`. This is not a finding and does not change the exit status.

Doctor reports its current phase on stderr while it loads inventory, inspects
worktrees, applies fixes, and verifies repairs. A terminal uses one updating
line; redirected stderr receives bounded milestones. `--json` still writes one
report document to stdout. `--quiet` suppresses both the report and progress.

If a registered project path is confirmed absent, doctor searches only its
bounded local inventory for the same credential-free repository identity:

- one matching main repository produces `project_path_moved` and `--fix`
  updates the registration to that verified absolute path;
- one matching main repository that is already registered produces
  `stale_project_registration` and `--fix` removes only the unchanged duplicate;
- multiple missing registrations that claim the same matching repository, when
  it is not registered yet, produce `ambiguous_project_relocation` and require
  you to choose which registration should remain;
- no match produces `stale_project_registration` and `--fix` removes the
  unchanged registration;
- multiple matching clones produce `ambiguous_project_relocation` and require
  a manual choice; and
- path-derived, malformed, or otherwise unsafe identities remain
  `project_unreachable` and are never changed automatically.

For an absent project with a path-derived identity or several matching clones,
the finding names the `kwt projects recover` or `kwt projects remove` command to
run.

Project changes use full-entry compare-and-swap, preserve the name and last
touched time, and become safe no-ops if the path, target, or global config
changes concurrently. A relocation is also a no-op if another project becomes
registered at the target before the config transaction commits. Doctor reloads
both global config and the registry before its final report, so a successful
fix can exit healthy while a no-op remains an
exit-`1` finding. Generation-less registry adoption also rechecks the live Git
generation while holding the repository mutation lock, so a replacement at the
same path is never assigned the inspected worktree's generation.

`kwt doctor --fix` repairs only uniquely owned backlinks and confirmed-absent
Git or registry records. It can adopt a generation-less registry record with
compare-and-swap after clearing inherited expiration metadata, including when
the registry path is a symlink alias for the live Git worktree. When you replace a
worktree with a new one at the same path, `--fix` replaces the old registry
record. The old expiration is not kept, and `kwt exec --on` needs a new
`kwt open` on the host first. If a Git record still has the old worktree, for
example because you moved it, the mismatch stays manual. It also stays manual
while doctor cannot check every registered project, for example because a drive is
disconnected.
On macOS and Linux, it also removes inactive `.creation-<hash>.lock` files left
by earlier kwt releases or processes that exited while holding creation
ownership. It leaves active locks and unrelated files unchanged. Restart kwt
processes after upgrading before using this cleanup; mixed old and new lock
protocols in one `KWT_HOME` are not supported. Windows retains creation lock
files after release.
Because Git can repair multiple backlinks in one operation, doctor
skips backlink repair for a repository unless every repairable backlink is in
the validated fix scope. Doctor repairs backlinks before pruning, prunes only
the missing records it reported as ready to fix, revalidates under each
repository's mutation lock, and rescans before reporting the final state.

A missing worktree stays under **Needs review**, together with its registry
record, when:

- its parent folder is missing too, for example because the drive is
  disconnected. If the worktree is gone for good, create the folder that
  doctor names and run `kwt doctor --fix`;
- it is locked. Doctor names the `git worktree unlock` command;
- its Git record holds staged changes, or a detached commit that no branch, tag,
  or remote ref contains. If you moved the folder, move it back. If you do not
  need the work, run the `git worktree remove` command that doctor prints; or
- another folder still uses its Git record because you moved the worktree. Doctor
  names the `git worktree repair` command. Do not delete the moved folder.

A worktree with an unusable `.git` gets a finding of its own, and doctor goes on
with the others. `--fix` writes a missing `.git` file again when Git still
records the worktree at that path. The finding is for review when `.git` is empty,
malformed, a link to a file, or not a file, because the folder can have another
use now. It is also for review when `.git` names a folder that does not exist and
that matches no Git record of this repository. Doctor then names
`git worktree repair`, or the line to put in the `.git` file when the command
would also change another worktree. Until you decide, `--fix` repairs no links in
that repository. A malformed `.git` in the worktree base directory itself still
stops doctor.

If you moved a repository that has linked worktrees, run `kwt doctor` in its new
location. Doctor prints the `kwt projects recover <old> --to <new>` command to run
before `kwt doctor --fix`. When the repository was deleted, doctor names the
worktree folders it left behind so you can save their files and delete them.

A linked worktree's administrative directory is accepted only
when a full scan of the repository's worktree metadata finds exactly one
reverse backlink to that path. Registry entries are not reported or changed
while their creator still holds the path lock. Tokens abandoned after a creator
exits are inspected and cleaned only after doctor acquires that same lock.
When another repository's checkout is at a recorded worktree path, `--fix`
removes only this repository's administrative record for that path. The files at
the path, the other repository, and the branch are kept. The record needs manual
review when the worktree is locked, the path is a symbolic link, or a known
checkout elsewhere still uses the record. It also stays when the path is inside
another worktree of this repository, because `kwt remove` needs the record to
refuse deleting the files inside. Move that checkout out first, then rerun
doctor. A record with staged changes, or with a detached commit that no branch,
tag, or remote ref contains, stays too, because the original worktree may have
been moved where kwt cannot find it. So does every record in a repository that
uses the reftable format, which kwt cannot lock against Git. While any such
record remains, doctor also reports the repository's outdated backlinks as
needing review.
Doctor groups registry paths by canonical filesystem identity. Equivalent
aliases for one live worktree appear under **Duplicate registry paths**, and `--fix`
atomically collapses the unchanged group to the path spelling recorded by Git.
Equivalent aliases for a worktree path confirmed absent are removed as one
unchanged group during the same fix run after absence is rechecked. Aliases with
different generations, expiration, source-review state, or other policy
metadata, incompletely inspectable groups, and aliases for an existing path
that is not a verified Git worktree remain under **Needs review**. It
normalizes legacy registry and configured project URLs before comparison and
output. Values that cannot be converted to credential-free identities are
redacted or omitted; reachable projects fall back to the canonical live origin
or local identity. Origin-based expiration records are valid when they match
the verified origin for that worktree, even when the configured project names
an upstream repository. It never removes a live worktree. A live worktree
without a valid Git generation is manual until a normal listing from the
verified repository (`kwt list`) adopts it; rerun `kwt doctor --fix` afterward
to reconcile a generation-less legacy registry record. Project registration
repair runs afterward, so Git, registry, and global-config locks are never
nested.

Exit status is `0` when healthy, `1` when findings remain, and `2` when
inspection or requested fixes cannot complete.

## `kwt prune`

Prune requires Git 2.31 or newer and exactly one live-removal policy:

```sh
kwt prune --expired --dry-run
kwt prune --expired
kwt prune --expired --force
kwt prune --merged --dry-run
kwt prune --merged
```

`--expired` evaluates registered expiration times. An expired entry whose path
is already absent reports `doctor_required` and points to `kwt doctor --fix`;
expiration pruning no longer silently unregisters it. `--force` is available
only for expiration policy and never bypasses the generation requirement.

Each outcome names the branch checked out now, or `detached_commit` when there
is none. A detached worktree is kept and reports `unreachable_commit`, even with
`--force`, when its commit is not in any branch, remote-tracking branch, tag, or
the latest stash, because removal could lose that work. Create a branch to keep
the commit, or discard the worktree with `kwt remove`.

Ignored build artifacts do not count as dirty for expiration policy and are
removed with the worktree; use `--dry-run` to preview the decision. Kwt
rechecks the complete expiration record before removal. If another command
extends or clears the expiration after inspection, the worktree is preserved
with `expiration_policy_changed`.

Both policies keep a worktree with an initialized submodule and report
`initialized_submodule`. `--expired --force` removes it, and so does confirming
the removal of a merged worktree with local files.

`--merged` inventories linked worktrees from configured projects, the global
worktree directory, and finalized registry entries, then confirms GitHub
pull-request evidence before any removal begins. Registry entries still owned
by a creation token remain doctor-only. Imported worktrees must match their
complete provenance, including canonical live workspace and main-repository
paths; an existing
symlink alias is equivalent to its resolved path. New imported-worktree
provenance also carries the durable generation, preventing an old record from
matching a replacement at the same path. A provenance-backed candidate also
requires its current alias-connected project registration. Kwt holds that
project authority while it probes the exact protected tmux endpoint, removes
the worktree, and compare-and-swap deletes provenance. A live endpoint reports
`protected_session_live`; an unavailable or indeterminate endpoint reports
`protected_endpoint_inventory_incomplete`. Both preserve the worktree and
provenance. Protected sessions created by released kwt versions under an
explicit `TMUX_TMPDIR` remain attachable and continue to block pruning when the
invoking client supplies that same directory; new sessions use kwt's canonical
owner-specific socket location. Ordinary worktrees must have
an exact configured upstream repository and branch read from that linked worktree,
and their current HEAD must exactly match one associated PR head SHA
with a non-null merged timestamp. GitHub repository redirects are resolved
before PR lookup and checked against imported provenance aliases. Redirects for
the upstream source repository are also resolved for PR matching and diagnostic
head lookup, while the observed upstream remains the lock-time removal
condition. This recognizes squash and rebase merges without using local
ancestry. A configured project remains the PR base when its local `origin` is a
fork; kwt reads the observed origin from each linked worktree separately and
revalidates it, the local branch, and the upstream under the repository lock.
If a configured project's repository identity is missing or invalid, the
candidate reports `doctor_required`; only unconfigured discovery roots may use
their live origin as the PR base. That fallback also requires every configured
project root to be inspectable. If one is stale or temporarily unavailable,
globally and registry-discovered candidates report `doctor_required` before
GitHub lookup, while candidates from healthy configured projects remain
eligible. Run `kwt doctor --fix` to repair or remove the stale registration and
restore unconfigured discovery.
When global discovery finds a repository that is not configured, each
worktree's own observed origin becomes its PR base; one worktree's origin is
never reused for a sibling. An expiration registry record may identify either
that verified origin or the configured project. A missing or noncanonical
origin preserves the worktree before provider lookup. Advanced heads, ambiguous matches,
closed-but-unmerged PRs, and missing generations are preserved with explicit
reasons. Removals execute from the resolved main repository,
so pruning one globally discovered worktree does not strand later candidates.
Multiple registry paths that resolve to the same worktree are ambiguous and
report `doctor_required` instead of allowing path-order-dependent removal.
Git commands run against candidate worktrees without kwt's GitHub or fleet
credentials in their environment, including during lock-scoped validation and
removal. This prevents worktree-selected filters, hooks, or filesystem monitors
from receiving those tokens.

If a contributor deleted the fork, an imported worktree can still be pruned when
the pull request number and head commit match its import record.

An imported worktree that is on another branch reports `import_branch_mismatch`
and names the branch to switch back to. A repository without a remote reports
`no_remote`: it has no pull requests to check, so it does not affect the exit
status.

### Worktrees in use

Before each removal, both policies run the same live-process check as
[`kwt remove`](#kwt-remove). A worktree that a process uses as its working
directory stays in place and reports `process_working_directory_live` with the
process IDs. If kwt cannot inspect a process of the current user, the worktree
reports `process_working_directory_indeterminate`. Neither `--force` nor
confirming the prompt skips this check. `kwt remove --force` does.

For a merged worktree with local files, kwt checks before it asks for
confirmation and again before removal, so interactive, JSON, and dry runs report
the same reason.

On Linux, the systemd user manager, the system's SSH server, `ssh-agent`, and
`gpg-agent` always hide their working directory. Neither command counts them.

### Merged worktree confirmation

Kwt proves that the associated pull request merged before it checks local
files. An interactive run asks before removing a confirmed merged worktree
that contains tracked, untracked, or ignored files. Approval removes the
complete worktree directory and all files added before removal. The prompt
defaults to no. A branch that advanced after the pull-request head remains a
hard stop.

`--dry-run` never prompts and reports `would_require_confirmation`. JSON and
redirected-input runs never prompt or remove a dirty candidate; they report
`confirmation_required` and exit `1`. A declined interactive prompt reports
`confirmation_declined`, continues to later candidates, and does not make an
otherwise successful run fail. There is no fleet-wide `--force` mode for
merged pruning; approval applies only to the candidate named by the prompt.

Prune JSON uses `schema_version: 2` for these outcomes. Human output groups
repeated reasons and remediations so large candidate sets remain readable.

An individual path under the global worktree directory that is no longer a
usable Git worktree reports `doctor_required`; it does not prevent other
repositories from being evaluated. An incomplete directory traversal still
stops inspection with exit status `2`, because kwt cannot know what was missed.
If Git deregisters a worktree but cannot remove every file, prune completes its
guarded registry and provenance cleanup, publishes the new fleet state, and
reports `cleanup_incomplete` with the residual path for manual inspection.

Both policies support `--dry-run` and `--json`. Exit status is `0` when all
confirmed candidates were handled or no candidate exists, `1` for safety skips,
provider failures, or incomplete cleanup, and `2` when inspection or command
usage cannot complete. Bare `kwt prune` is an exit-`2` usage error: run
`kwt doctor --fix` for the stale-metadata behavior that the bare command used to
perform. JSON result reports use stdout without duplicating human result
summaries on stderr. Progress always uses stderr: terminals show one updating
line, while redirected output receives bounded phase and count milestones.
Dry-runs revalidate Git's current inventory under the same
repository lock as removal and report `locked_worktree`, `main_worktree`, or
`nested_worktree` instead of claiming those paths would be removed.

A worktree with a rebase, merge, cherry-pick, revert, bisect, or `git am` in
progress reports `operation_in_progress` and names the operation. `--expired
--force` removes it, unless it is at a detached commit that no branch, tag, or
stash contains. Merged pruning keeps it without asking for confirmation. It can
report another reason during a rebase or bisect, because those detach the
worktree from its branch.

Neither policy removes a worktree that contains another registered worktree of
the same repository, even with `--force`. The candidate reports
`nested_worktree` and names the inner path, without asking for confirmation.
When both are eligible, the inner one is removed and the next run removes the
outer one. Worktrees of [other repositories that kwt knows](#kwt-remove) count
too.

Edits in files marked `skip-worktree` or `assume-unchanged` report
`hidden_changes` and name the files, because Git status does not show them.
`--expired --force` removes the worktree. Merged pruning keeps it without asking
for confirmation; save the edits, then use `kwt remove --force`.

## `kwt projects`

The list action obtains a current inventory snapshot from the same-machine
daemon. `projects add` remains a direct foreground mutation. `projects remove`
is an authenticated daemon-owned transaction so it can serialize registry
changes with worktree creation, pull-request import, and protected-session
establishment.

`--json` emits an array of the registered project repositories (`{repository,
name, path, last_touched, registration_fingerprint}`), so external automation
can discover main-repo paths that live outside the configured worktree base
directory without parsing the config file. `repository` uses the same
`host/owner/name` slug as `kwt list --json`'s `repository` field, so the two
surfaces can be joined. `registration_fingerprint` is an opaque observation
token for the complete persisted entry; callers must not parse or synthesize
it.

Entries whose configured paths are missing, inaccessible, or no longer Git
repositories remain visible. Their `path` is the exact persisted value and
their `repository` is a stable credential-free identity, allowing automation
to authorize metadata removal without inspecting the checkout. Pathless
entries are omitted. An absent folder has `path_issue: "missing"`; a path that
cannot be inspected or is not a directory has `path_issue: "unavailable"`.
Accessible directories omit `path_issue`; worktree inventory still verifies
their Git contents. Listing does not relocate projects. Running kwt in a
checkout, or using `kwt projects add <path>`, updates only the entry at that
path. Any other checkout of the same repository gets its own entry, even when an
existing entry's folder is missing, because that folder may be on an unmounted
drive. The table marks such an entry as `(missing)` or `(unavailable)`. After you
move a project, use `kwt projects recover` to keep its entry. If you already
registered the new folder, remove the old entry with `kwt projects remove`.

A project registered without a remote keeps its `local/<path>` identity in this
list, and listing does not run Git for it. If you add a remote later, run
`kwt projects add <path>` again to update the identity. Until then, commands
other than `kwt projects remove` refuse the listed identity in
`--expected-repository`.

A project whose root has a `.kwt.toml` carries `config_trust`: `trusted`,
`untrusted`, or `unsafe`. Projects without the file omit it. See
[Repository config trust](configuration.md#repository-config-trust).

`kwt projects recover <exact-registered-path>` looks for a moved checkout in
the repositories already known to kwt, using the same inspection as doctor.
It relocates one unambiguous match. With no match, inaccessible inventory, or
multiple matching clones, it leaves the registration in place. It never
removes registrations, prunes worktrees, repairs Git metadata, or changes
terminal sessions.

Use `--to /new/checkout` to select the new main checkout explicitly. Kwt
verifies its repository identity and preserves the project's name, last
touched time, and other registration settings. The old path must still be
missing; an inaccessible or restored path is left unchanged. For a repository
registered without a remote, kwt accepts the new folder only when a linked
worktree still points to the old one. Otherwise, run `kwt projects add` for the
new folder and `kwt projects remove` for the old entry.

Machine callers pass `--json --expected-repository <identity>
--expected-registration <fingerprint>` from the observed project. Success
returns `{status, project}` with the current inventory record. Status is
`recovered` after relocation, `available` if the original folder has returned,
or `unresolved` when the registration needs attention. Unresolved results exit
zero without changing the registration, including when automatic recovery
cannot read the worktree registry or traverse the configured worktree tree.
Invalid requests, including malformed expected identities or an invalid chosen
destination, and missing registrations exit `2`. Changed registrations,
malformed configuration or registry data, and other operational failures return a structured error and
exit `1`; cancellation also remains an error, even when no relocation is
needed. `SIGINT` and `SIGTERM` cancel recovery and exit `130` and `143`,
respectively. The existing guarded
registration transaction rechecks the complete entry before replacing it.
Recovery reports `recovered` only when that replacement succeeds and the
refreshed registration matches the exact intended record. A concurrent
replacement or edit returns `registration_changed` so callers can refresh.

`kwt projects add <path>` registers an existing Git checkout without opening
the dashboard. A linked-worktree path resolves to its main repository before
registration. For a bare-container layout, callers may pass the container
directory itself; Kwt registers its checked-out `main/` worktree and excludes
the `.bare/` control directory from worktree inventory. Repeating the command
updates the existing entry rather than adding a duplicate. If two entries already
use the same path, the command fails without changing either. Registration changes
serialize with protected project operations across both the old and new
repository identities. If the repository has remotes but none called `origin`,
registration succeeds and prints a warning on stderr that kwt needs one. Rename
the remote, then run `kwt projects add <path>` again to update the identity.

Machine callers use `kwt projects remove <exact-registered-path>
--expected-repository <identity> --expected-registration <fingerprint> --json`
to unregister exactly one observed project. Supply all three values from the
same current `kwt projects --json` entry; paths are matched byte-for-byte,
including trailing whitespace. A human invocation without `--json` may omit
both expected flags, in which case kwt performs one current exact-path lookup
before submitting the removal. Supplying only one flag is invalid. Kwt never
automatically refreshes and retries a `registration_changed` response.

Canonical stored identities are authoritative; legacy registrations use an
authoritative live Git identity when available and an exact-path local identity
otherwise. The checkout may no longer exist. The daemon validates the opaque
fingerprint before resolving identity, then verifies the project's durable
protected endpoints, including connected repository-transfer aliases, under
the shared project fence before performing a final raw registry
compare-and-swap. Any persisted-field change, including `last_touched`,
invalidates the fingerprint. A live protected tmux session or incomplete
endpoint authority fails closed. KWT/default-server tmux sessions do not
block removal and are never killed.

Unregistration is metadata-only: it never deletes repositories or worktrees
and never kills a tmux session. Concurrent registration changes are preserved
and reported as retryable. Worktree creation and pull-request import keep their
existing foreground status output; the daemon fence does not make these CLI
operations asynchronous or hide progress.

With `--json`, `projects add` returns `status: "registered"`; removal uses the
same project object with `status: "unregistered"`:

```json
{
  "status": "registered",
  "project": {
    "repository": "github.com/kenn-io/kwt",
    "name": "kwt",
    "path": "/code/kwt",
    "last_touched": "2026-07-27T11:16:16Z"
  }
}
```

Failures return a stable error envelope on stdout. `invalid_repository` exits
2; `registration_failed` exits 1. Project removal additionally reports
`project_not_found` with exit 2 and `unregistration_failed`,
`protected_session_live`, or `protected_endpoint_inventory_incomplete` with
exit 1. The retryable `registration_changed` also exits 1. Protected-session
errors expose only the sanitized session and protected-socket identity needed
to resolve the block:

```json
{
  "error": {
    "code": "invalid_repository",
    "message": "/missing is not an accessible Git repository",
    "retryable": false
  }
}
```

## `kwt pr`

`kwt pr list` and `kwt pr import` are the noninteractive, structured boundary
for pull-request clients. kwt owns provider calls, ref handling, branch and
workspace naming, normal worktree creation and setup, push configuration,
provenance, and session naming. See [Pull-request
automation](pull-requests.md) for the JSON and exit-status contract.
`kwt pr list` also reports the ordinary worktree on a pull request's source
branch, with `imported: false` and `tmux_attach_mode: "none"`; use `kwt open`
for it. See [Find the worktree of a pull request you
opened](pull-requests.md#find-the-worktree-of-a-pull-request-you-opened).
Every imported workspace record includes `tmux_attach_mode: "protected"`.
An attachable record also includes `tmux_socket_name`; an empty socket means the
protected endpoint is unresolved, not that the default tmux server should be
used.
With `workspace.backend = "herdr-core"`, `pr list` and `pr import` report
`workspace_runtime: "herdr-core"` and omit `tmux_socket_name`.
`workspace_address` and `workspace_created_ms` appear only for a verified live
Core terminal; neither command starts Core.
`pr import --start-session` additionally establishes a blank shell-only
session (a Core terminal under herdr Core) without attaching, for clients that
provide their own direct presentation. It does not execute configured layouts
or agent commands.
Automation clients may pass `--expected-repository` and
`--expected-registration` together to bind an import to the selected
`kwt projects --json` record. Kwt revalidates that authority under the project
lifecycle fence before creating the worktree; a mismatch fails with retryable
`registration_changed` and does not import anything.
Attach with `kwt pr attach <workspace.path>`, which verifies the persisted
identity, creates or repairs that protected blank session when needed, and
uses `attach-session -E`. This is an interactive exception to the PR JSON
contract: failures before attachment remain structured, but after a successful
Unix process replacement tmux owns terminal output and the final exit status.
Automation clients may additionally pass `--expected-repository`,
`--expected-registration`, `--expected-generation`, `--expected-session`, and
`--expected-socket` together. Kwt revalidates that exact inventory authority
under the project lifecycle fence before creating or repairing the protected
session; a mismatch fails with retryable `registration_changed` and does not
touch tmux. Omit all five flags for ordinary interactive attachment.
For a Core workspace, use `--expected-repository`, `--expected-registration`,
`--expected-generation`, and `--expected-session` together with
`--expected-runtime herdr-core`, `--expected-address`, and
`--expected-created-ms` from inventory instead of `--expected-socket`. This
guarded form attaches only to the same live Core terminal whose label matches
`--expected-session`; it does not create a replacement when the recorded
endpoint has exited.
Provenance with a durable generation applies only to that exact worktree
incarnation. If the path is later reused, stale provenance neither protects the
replacement from ordinary `kwt open` nor authorizes `kwt pr attach` or merged
pruning. Generation-less legacy provenance continues to match by its verified
path, branch, and repository identity.

### Repository identity fallback

A repository's `repository` slug is derived from its remote called `origin`
(`host/owner/name`). A repository without a usable `origin` instead gets a
deterministic path-based fallback of the form `local/<absolute-path>` (path
separators normalized to `/`). Every surface that reports repository identity,
including `kwt list --json`, `kwt list -g --json` discovery, and
`kwt projects --json`,
resolves it through the same code, so the fallback is identical across all
three and the surfaces remain joinable even for local-only repositories.

## Terminal client features

Embedding terminals can set `KWT_TMUX_CLIENT_FEATURES` to a comma-separated
list of tmux terminal features, for example `hyperlinks,RGB`. Kwt passes it
as one `tmux -T` argument when attaching a new client, including cross-server
and protected PR attachments. This requires tmux 3.2 or later; hyperlink
forwarding requires tmux 3.4 or later.

An empty or unset value keeps normal tmux detection. The hint does not change
server settings, inventory commands, or an existing client's features when
switching sessions. It is removed from child and pane environments, so a
workspace does not retain the launching terminal's capability hint.

## Workspace session bootstrap

Every workspace session kwt creates (`add`, `open`, and the TUI) applies the
same bootstrap so panes are indistinguishable regardless of which client
attaches. kwt sets `default-command` to the empty string, which tells tmux to
start its configured `default-shell` natively instead of passing a command
string through `$SHELL -c`. This supports valid non-POSIX shells such as fish
and tcsh and avoids running startup hooks in an extra non-login shell. For the
first pane, kwt queries the session's resolved `default-shell` and executes it
directly with `-l` after applying the session environment bootstrap. This
login-shell behavior is the parity mechanism across launchers; panes otherwise
see tmux's own `TERM_PROGRAM`/`TERM_PROGRAM_VERSION`, which tmux sets in every
pane regardless of what kwt does.

Session creation uses an inert first-pane placeholder to make that environment
ordering safe. `new-session` starts `sleep 2147483647` as separate argv words,
so no user shell or profile runs before the session exists. kwt then installs
the session remove-markers, resolves `default-shell`, and replaces the
placeholder with `<resolved-shell> -l`. Only after that respawn does it create
the remaining panes. Thus every real shell starts after launcher state has been
masked, and the first pane's startup files run exactly once.

kwt starts its tmux servers from the kwt home directory, so a server does not
keep the worktree you opened first in use. A new session starts at 161x49 until
a client attaches, which leaves room for the layout's panes.

kwt treats a canonical set of variables as launcher state, scoped to the
terminal, shell, or tool that launched kwt rather than the workspace session
tmux hosts, and applies it in two places that share a single definition with
one documented exception so they cannot drift apart:

- **Exec-time sanitization.** Every tmux invocation kwt makes execs tmux with
  these variables removed from its own environment, EXCEPT `EDITOR` and
  `VISUAL`. If no tmux server is running yet, the invocation that starts one
  is what seeds that server's GLOBAL environment table; sanitizing at exec
  time keeps launcher state out of that table in the first place instead of
  only masking it later per session. (`PWD`/`OLDPWD`/`SHLVL`/`_` are included
  even though they aren't terminal-integration variables: worktree
  directories are passed to tmux via `-c`, and shells re-derive these on
  their own.) `EDITOR`/`VISUAL` are kept here because tmux itself reads them
  at server start to choose its default key mode (`status-keys`/`mode-keys`:
  vi vs. emacs), and a user's `tmux.conf` may consult them too; stripping
  them from the server's own exec environment would silently flip that
  behavior for every kwt-started server.
- **Session remove-markers.** The same variables, including `EDITOR` and
  `VISUAL` with no exception, are also removed from each session with a
  session-scoped remove-marker (`set-environment -r`), which masks the
  global/server value for that session only without touching other sessions
  or the server-wide environment. This covers sessions created against an
  already-running server whose global table predates kwt's exec-time
  sanitization (e.g. a server another tool started), and it is what keeps
  `EDITOR`/`VISUAL` out of every pane's shell even though the server process
  itself now keeps them.

The full list: exact names `__CFBundleIdentifier`, `EDITOR`,
`GIT_COMMON_DIR`, `GIT_DIR`, `GIT_INDEX_FILE`, `GIT_NAMESPACE`,
`GIT_WORK_TREE`, `KWT_CREATING_WORKTREE`,
`KWT_FLEET_TOKEN`, `KWT_GITHUB_TOKEN`, `KWT_TMUX_CLIENT_FEATURES`, `OLDPWD`,
`PROMPT`, `PROMPT_COMMAND`,
`PWD`, `RPROMPT`, `SHLVL`, `TERM_PROGRAM`, `TERM_PROGRAM_VERSION`, `VISUAL`,
`WINDOWID`, `_`; and prefixes `ALACRITTY_`, `CONDA_`, `FZF_`, `ITERM`,
`KITTY_`, `NVM_`, `PYENV_`, `STARSHIP_`, `VIRTUAL_ENV`, `WEZTERM_`, `WT_`,
`VSCODE_`. Every kwt workspace also removes the exact variable named by
`fleet.token_env`, case-insensitively, both from tmux subprocesses and from
the session environment. Operational kwt variables such as `KWT_HOME` are
preserved. `EDITOR` and `VISUAL` are excluded from exec-time sanitization
only, per above; every other name in this list is treated identically by both
mechanisms.

`TERMINFO` is deliberately excluded from the whole list: it is functional
terminal configuration (a custom terminfo database path), not transient
launcher-integration state, and is needed for tmux attach rendering and for
pane applications resolving tmux's own `TERM`.

### Attaching from other tools

kwt applies this bootstrap when it _creates_ a session. A session that some
other tool created, for example with `tmux new-session -A -s <session_name>`,
which attaches if the session exists or creates it bare, starts
without the `default-command`, remove-markers, and identity markers. kwt
refuses to open a session without identity markers, because it cannot tell
which workspace the session belongs to.

The simplest way to create a session kwt accepts is
`kwt open <path> --start-session --json`.

Two rules keep external tools consistent with kwt:

- **When the session already exists, attach only:** for the canonical direct
  endpoint on POSIX, unset `TMUX_TMPDIR`, then run
  `tmux -L kwt attach-session -t <session_name>`.
  Use the empty/default endpoint only when the immediately preceding kwt JSON
  result returned `tmux_attach_mode: "direct"` with an empty
  `tmux_socket_name`. A protected result with an empty socket is unresolved and
  must not be attached. From a client
  on the same server, `switch-client -t <session_name>` is sufficient.
  Attach-only commands never create a bare session, so there is nothing to
  repair.
- **If your tool creates the session itself, apply the equivalent bootstrap:**
  set `default-command` to `""` and add a session-scoped remove-marker
  (`set-environment -r <name>`) for each launcher variable listed above,
  including `EDITOR` and `VISUAL` (the exec-time exception above applies only to
  how the tmux server process itself starts, not to session remove-markers).
  To keep the first pane clean as well, create it with an
  inert direct-argv placeholder, install the markers, resolve the session's
  `default-shell`, and respawn that pane with the resolved shell and `-l`.

  Then set the identity markers, which are tmux session options:

  - `@kwt-workspace-id`: the lowercase hex SHA-256 of the workspace's absolute
    path with symlinks resolved and no trailing newline.
  - `@kwt-workspace-generation`: the worktree's `generation` from
    `kwt list --json`. Leave it unset for a directory workspace.

  ```sh
  id=$(printf %s "$path" | sha256sum | cut -d ' ' -f 1)
  env -u TMUX_TMPDIR tmux -L kwt set-option -t "=$session_name:" @kwt-workspace-id "$id"
  env -u TMUX_TMPDIR tmux -L kwt set-option -t "=$session_name:" @kwt-workspace-generation "$generation"
  ```

  You can set the same options on a session that is already running, so you do
  not have to end it to open it with kwt. Only do this for a session that
  belongs to that workspace.

When kwt opens a running session that has these markers, it re-applies
`default-command` and the remove-markers for windows opened afterward. It never
adds missing identity markers.

The canonical endpoint ignores ambient `TMUX_TMPDIR`; this is why the manual
commands above explicitly unset it. A remote client must follow the same rule
as the remote Kwt process or it will address a different socket path.

An external client must also sanitize every attach and reconnect environment;
unsetting only `TMUX_TMPDIR` is insufficient because tmux can copy client
variables named by `update-environment` into session state. Apply the same
policy as Kwt's `AttachSanitizedEnviron`: remove every launcher variable listed
above, Kwt's GitHub and fleet token variables, and the dynamically configured
`fleet.token_env` name before executing tmux. This requirement applies to
shared `direct` endpoints as well as protected ones. A client that cannot
reproduce the current policy should delegate attachment to Kwt instead of
launching tmux directly.

PR imports use a stricter reuse boundary. Every import reports a deterministic,
workspace-specific socket. `pr import --start-session` and `pr attach` create
one blank shell session, record the canonical workspace path, and reuse only a
same-named session with that exact marker. They never execute configured layout
or agent commands. The isolated server starts without the provider or
configured fleet credential. The protected session also masks those names and
filters them from `update-environment`. Because tmux options are mutable,
`pr attach` enforces `attach-session -E` rather than trusting the current
option value.

The repair path deliberately does not rewrite panes in an externally created
session that is already running; it only makes future windows consistent. In a
session kwt creates itself, the inert-placeholder/respawn sequence also covers
the first pane, including when the tmux server was already running with
launcher variables in its global environment table.

## Exit behavior

Commands intended to launch the dashboard or attach to tmux require an
interactive terminal. In non-interactive contexts, use data-oriented commands
such as `list`, `status`, `get`, and `exec`.

## `kwt herdr`

Requires the Herdr Core CLI, `hc`, on `PATH`; this is separate from the older
`herdr` multiplexer. Commands operate on the current local Core session. By
default, `list` shows only terminals carrying `kwt.managed=true`; pass
`--include-unmanaged` to include personal local terminals started outside kwt.
Remote terminals are always excluded. `attach` and `kill` never act on
unmanaged terminals. kwt does not install Core or change its settings.

```sh
kwt herdr run [-w worktree] [--id identifier] [--context context] [--no-detach | --json] [--auto-cleanup] "command"
kwt herdr list [--all] [--include-unmanaged] [--json | --csv] [--agent-status] [--watch]
kwt herdr attach [--pattern] <address-or-pattern>
kwt herdr kill [[--pattern] <address-or-pattern> | --all] [--force] [--json]
kwt herdr rename [--pattern] [--json] <address-or-pattern> -- <identifier>
```

`run` executes a shell command in the current directory or a resolved worktree.
Quote a command containing shell syntax; use `--` before command arguments
that begin with a dash. kwt starts the terminal detached and allows it to
outlive its parent. `--no-detach` attaches immediately; Ctrl+\ detaches.
`--id` defaults to a command/directory identifier and `--context` to `run`.
They are labels, so identifiers do not need Core terminal-name syntax. The
contexts `workspace` and `protected-workspace` are reserved for workspace
terminals.

Before invoking the shell, kwt's internal helper removes the built-in GitHub
and fleet credential variables and the configured fleet token variable from
the environment inherited from Core. Core still supplies its own terminal
identity and environment. The helper runs from the same kwt executable that
created the terminal; leave that executable available during launch.

An ordinary command exit leaves Core's finished terminal record and history.
`--auto-cleanup` delegates removal to Core's `--rm` lifecycle (after exit is
observed). It does not restart a shell or retry a command. A launch error may
have an uncertain outcome: inspect `kwt herdr list --all` before retrying.

Use `run --json` to get the address from the launch reply, even when several
terminals share a label. It prints one object such as
`{"address":"t7","identifier":"dev","cwd":"/repo"}`. You cannot combine
`--json` and `--no-detach`. To rename that terminal, use
`kwt herdr rename --json t7 -- -api`. It prints
`{"address":"t7","identifier":"-api"}`.

`kill --json` prompts on stderr unless you pass `--force`. It prints an array
in selection order, such as
`[{"address":"t7","identifier":"-api","outcome":"removed"}]`.
An empty selection with `--all` prints `[]`. Declining leaves every address
`not_attempted`. After the first error, later addresses are also
`not_attempted`. The failing entry includes an `error` and an outcome of
`failed` for a known failure or `uncertain` if Core may have applied the
request. If this call stopped the terminal but record removal failed, the entry also
contains `"stopped":true`; the record may remain.

In JSON mode, failed launches and renames print no result. Exit status 4
means kwt lost confirmation of a change or could not write the result.
A signal can also interrupt a change (exit 130 or 143). Inspect
`kwt herdr list --all` before trying again. kwt never retries the change.

`list` shows address, identifier, context, process state, and launch directory.
Use `kwt herdr list --watch --agent-status` to follow an agent while its process
stays live. The table and CSV append `source`, `agent_state`, `kind`, `progress`,
and `message`. A `kwt` child record supplies all five columns when present.
Otherwise they show the `root` record, or stay blank if neither exists.
Progress is a percentage. A blank value means no percentage was reported.
Both formats escape control characters and literal backslashes in these new
agent columns. The original columns retain their values.

JSON includes agent status without `--agent-status`. It always includes
`reported`, which stays true if a program clears a previous report. When
available, `status_ms` gives the last change of the root status word in
milliseconds since the epoch. It does not timestamp child records or progress
updates. JSON includes the Core address, name, title, turn, labels,
argv, cwd, process state, creation timestamp, exit code, root `status` and
child `records` by ID. Each status can include `state`, `kind`, `app`, `title`,
`progress` (including zero) and the original `msg`. Terminals started by kwt
have `labels["kwt.managed"]` set to `"true"`. `--watch` prints the initial
listing and prints it again when Core reports a change that alters the output;
it stays quiet for heartbeats and stops on cancellation. Changes that arrive
while it reads cost one more read, not one each. If Core goes away or a
relist fails, it writes an error to stderr and exits non-zero. It does not
reconnect, so a front end can treat exit as the end of the stream. JSON and
CSV cannot be combined.

`attach`, `kill`, and `rename` treat Core addresses such as `t7` and `t1b` as
exact. If `t7` disappears, `kwt herdr kill t7` fails even if another terminal
has the identifier `build-t70`. Other text matches a case-insensitive substring
of the identifier, context, or name. Use `kwt herdr attach --pattern t7` to
search those fields even when an address `t7` exists. A pattern must match
exactly one terminal, with two exceptions. An exact identifier or name wins over
any other match, even if only the other one is live. If several terminals have
that exact identifier or name, the only live one wins: after you restart `dev`
under the same identifier, `kwt herdr kill dev` stops the running one and leaves
the finished record. Otherwise the error lists each match with its state.
For `attach`, a finished terminal counts only if the identifier or name matches
exactly. If `attach` selects one, it refuses and names the `hc read` command that
shows the output.

If Core reports a pending launch, `attach` and `kill` leave the terminal alone.
The process can still start. `kwt herdr attach t7` checks `t7` directly even
when it is absent from the live list. Check the address again with `hc get t7`,
replacing `t7` with the address in the error.

`kill` confirms unless `--force` is supplied. `--all` covers kwt-managed local
terminals, including finished records. Live terminals are killed before their
records are removed; finished records are removed directly. Errors stop that
operation and never trigger automatic retries. `kill --all` stops at the first
pending launch and preserves its record.

`rename` sets the `kwt.identifier` label through Core's `terminal.label` call.
The Core address and name do not change. Patterns resolve like `attach` and
`kill`; workspace terminals and empty identifiers are refused.

These standalone commands keep their command-and-exit behavior regardless of
`workspace.backend`. The optional [Core workspace
backend](../workflows/agent-workspaces.md#choose-herdr-core) routes ordinary
workspace launch and dashboard operations through Core, while retaining
protected PR provenance and credential policy. Stop live Core terminals before
removing their checkout.
