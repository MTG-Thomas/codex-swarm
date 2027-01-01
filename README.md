# codex-swarm

`codex-swarm` is a local coordination layer for Codex work. It keeps worker
identity, ownership claims, messages, handoffs, validation evidence, GitHub
links, and task history in one machine-local SQLite ledger so parallel agents
can detect overlap before Git becomes the only place conflicts are visible.

[![ci](https://github.com/MTG-Thomas/codex-swarm/actions/workflows/ci.yml/badge.svg)](https://github.com/MTG-Thomas/codex-swarm/actions/workflows/ci.yml)

It does not replace Codex, Git, GitHub, or the systems being operated. It makes
their work inspectable and gives agents a small, durable coordination protocol.

## Why it exists

Several Codex tasks can share a repository, an issue queue, or a live system
without sharing a conversation. Git records the eventual source changes, but
it cannot answer important questions while work is in progress:

- Who is already working on this file, issue, or live resource?
- Can this worker receive a message now, or should it be queued?
- What thread, worktree, branch, issue, and pull request belong to this task?
- Which checks actually ran, against which commit?
- What should another agent know before resuming the work?
- Did closeout release the task's claims and preserve its final evidence?

`codex-swarm` records those answers locally. Claims and conflict notices are
warnings, not locks: they make overlap visible without turning coordination
state into a second permission system.

## Operating model

```text
Codex tasks and other workers
            |
          cs CLI
            |
     SQLite coordination ledger
            |
          csd daemon
       /       |        \
 messages   status API   Codex app-server
```

The `cs` CLI is the normal operator surface. `csd` keeps an optional loopback
service available for status, durable message delivery, file-touch events,
completion forwarding, readiness, and explicit idempotent dispatch.

The machine-global ledger is authoritative and stored in SQLite. New
installations use `%AppData%\codex-swarm\state.db` on Windows. For a safe
upgrade, an existing `state.json` ledger remains the default until it is
migrated while the daemon is stopped; if both files exist, `state.db` wins.
Use `--state` or `CODEX_SWARM_STATE` only when an intentionally isolated ledger
is required.

Every worker retains its engine identity, while runtime behavior is described
by stable capabilities:

- `live_message`: an active turn can receive steering immediately
- `resume`: the recorded execution can be resumed
- `managed_worktree`: swarm owns an isolated Git worktree for the worker
- `host_worktree`: Codex owns an isolated Git worktree bound to the worker
- `automatic_completion`: completion can be recorded by the runtime
- `external_tracker`: execution is owned by another system
- `native_steering_bridge`: an active externally owned turn can be injected by its Codex host
- `native_followup_bridge`: an idle attached task can be resumed by its owning Codex host

This keeps coordination logic independent of any one agent runtime.

## Install

On Windows, download the `*-setup.exe` for your architecture from the
[latest GitHub release](https://github.com/MTG-Thomas/codex-swarm/releases/latest)
and run it. The installer is per-user, installs into
`%LocalAppData%\Programs\codex-swarm`, registers with Windows Installed Apps,
and can add that directory to your user `PATH`. Run a newer installer to
upgrade in place; uninstall from **Settings > Apps > Installed apps**. It is
built with [NSIS](https://nsis.sourceforge.io/License), whose open-source
license permits commercial use.

The installer manages only `cs.exe`, `csd.exe`, and the PATH entry it created.
It does not install or remove the optional daemon service, and it does not
remove swarm state under `%AppData%\codex-swarm`. Manage the service explicitly
with `csd install` or `csd uninstall`. Stop a running daemon before an upgrade
if Windows reports that `csd.exe` is in use.

For a portable Windows install, or on macOS and Linux, download the archive for
your operating system, extract `cs` and `csd`, and place them on `PATH`.

On Linux, prefer the current user's systemd manager so the daemon shares that
user's Codex credentials and coordination state:

```bash
csd install --user
systemctl --user start codex-swarm-daemon.service
export CODEX_SWARM_DAEMON_URL=http://127.0.0.1:8787
csd status
```

`csd install --user` writes
`$XDG_CONFIG_HOME/systemd/user/codex-swarm-daemon.service`, falling back to
`~/.config/systemd/user`, and enables it for `default.target`. The existing
unflagged `csd install` remains the root/system service path. Enable systemd
user lingering separately when the daemon must start at boot and remain
available without an interactive login.

To build from source:

```powershell
go build -trimpath -o cs.exe ./cmd/cs
go build -trimpath -o csd.exe ./cmd/csd
```

Confirm the installation before relying on it:

```powershell
cs version
cs doctor
```

Release archives are published for Windows, macOS, and Linux on amd64 and
arm64. Windows amd64 and arm64 releases also include installers. Windows
executables and installers are not currently Authenticode-signed.

## Start coordinating work

### Track an existing Codex task

Use `attach` when a Codex task already exists and should join the ledger:

```powershell
cs attach --repo . --thread <thread-id> --prompt "Refresh repository documentation"
```

The default tracker records identity and queued communication without claiming
that swarm owns the runtime. When an existing Codex task has an active turn,
attach its thread and turn IDs explicitly so `cs message` can use Codex-native
same-turn steering:

```powershell
cs attach --worker <worker-id> --engine appserver `
  --thread <thread-id> --turn <turn-id> --host-id <host-id>
```

### Create a Codex-hosted task

When the coordinator is already running in Codex Desktop or another Codex host,
prefer the host's native task API for task and worktree creation. Swarm reserves
the durable coordination identity first, then binds the identity returned by
Codex:

```powershell
cs dispatch prepare --json --repo . --parent <coordinator-worker-id> `
  --role implementer --prompt "Implement the bounded change and run the checks"

cs dispatch bind --worker <reserved-worker-id> --host-id <host-id> `
  --thread <thread-id> --turn <active-turn-id> --cwd <task-cwd> `
  --branch <task-branch>
```

`dispatch prepare` is an idempotent reservation. Its JSON contains a
`native_task_create` envelope with the exact prompt, repository, requested
`worktree` or `local` environment, ledger path, and stable bind request ID. The
owning Codex host resolves the repository through its project list, calls its
native task-creation tool, waits for a real `threadId`, reads the task's active
turn and cwd, and supplies those values to `dispatch bind`. A temporary
`clientThreadId` returned during worktree setup is not a task identity and must
not be bound.

The task prompt carries its pre-reserved worker and parent IDs plus the required
identity-readback gate and `cs close --json` callback path, preventing a fast
child from closing before the host identity is bound. Codex remains
authoritative for the task, runtime, and worktree; swarm records their returned
identity and coordinates claims, messages, handoffs, and completion. Use
`--environment local` only when the task should work directly in the saved
project checkout.

### Start a cs-owned worker

Use the deterministic mock engine for coordination tests and the app-server
engine for a real Codex thread:

```powershell
cs spawn --repo . --role reviewer --prompt "Review the current change"

cs spawn --engine appserver --repo . --worktree `
  --prompt "Implement the bounded change and run the repository checks"
```

Pass `--model <model-id>` to select a model for a newly created app-server
thread. Omit it to use Codex's configured default.

`--worktree` creates and records an isolated branch and worktree. Conversation
isolation alone does not isolate filesystem writes. `cs spawn` returns after a
`csd` runtime has durably recorded the host, thread, turn, and worktree
identity, while that runtime continues to own the first turn. A matching
user-session daemon is preferred. A privileged Windows service or root daemon
refuses to launch Codex, so `cs` starts a listener-free, detached `csd` runtime
under the caller's identity instead. A caller timeout does not mark that
resumable task failed; inspect the recorded worker before retrying.

Keep `cs spawn --engine appserver` for headless, SSH, CI, and daemon-owned flows
where no Codex host task API is available. It is a fallback runtime path, not
the preferred way for one Codex Desktop task to create another.

### Claim scope before editing

```powershell
cs claim create --repo . --scope README.md --worker <worker-id> `
  --note "Rewrite operator documentation"

cs claim conflicts --repo . --scope README.md
```

Scopes can represent repository paths, tasks, or live resources. Conflicts are
reported, but they never reject an edit or Git operation.

### Communicate and hand off

```powershell
cs message --wait 5s <from-worker-id> <to-worker-id> "README is ready for review"
cs inbox <worker-id>
cs inbox --json <worker-id>
cs handoff <from-worker-id> <to-worker-id> "Checks pass; review the release notes"
cs workpacket --worker <worker-id>
cs transcript <worker-id>
```

Messages are stored before delivery. A worker owned by `cs` polls that durable
queue over its existing app-server connection. An active task owned by Codex
Desktop or another Codex host instead produces a `native_steering` request in
`cs message --json`, containing the ledger path, host, thread, turn, exact
prompt, and delivery ID. The owning Codex host injects that prompt with its native task
message tool, then records verified readback:

```powershell
cs message confirm-steered --state <state-path> --worker <worker-id> `
  --thread <thread-id> --turn <turn-id> <delivery-id>
```

Confirmation is refused if the worker, thread, or turn no longer matches and is
idempotent after success. Until confirmation, the delivery remains queued and
is returned again on an idempotent message replay. `--wait` performs bounded
readback so the sender sees the resulting `queued`, `steered`, or `delivered`
state. Inbox JSON includes the message ID, request ID, delivery ID, timestamps,
and append-only state history. A completed app-server response is also retained
in the worker transcript as acknowledgement evidence.

An idle attached task produces `native_followup` instead. That envelope carries
the owning host and task thread, but no turn ID, because the host must start the
task's next turn. After the native task-message call succeeds, acknowledge it:

```powershell
cs message confirm-followup --state <state-path> --worker <worker-id> `
  --thread <thread-id> <delivery-id>
```

Use `cs message followup-failed ... --error <error>` when the host call fails.
The delivery remains queued with the error and continues to appear in inbox and
attention readback.

When the desktop-native task-message tool is unavailable, a terminal/SSH
operator can deliver the same envelope explicitly with
`codex queue` (Codex CLI 0.149.0 or newer) instead:

```powershell
cs message deliver-followup --via codex-queue --state <state-path> `
  --worker <worker-id> --thread <thread-id> <delivery-id>
```

Delivery targets the recorded thread UUID, runs locally or through the
worker's recorded SSH transport without shell-interpolating the prompt, and
reuses the same durable transitions: success confirms the follow-up, definite
failure records `followup-failed`, and an uncertain outcome leaves the
delivery queued without retry. It never applies to `native_steering`
envelopes and never replaces direct app-server messaging for cs-owned
workers.

### Close the work

```powershell
cs close --json --note "Merged, released, and verified" <worker-id>
```

`close` is the normal terminal operation. It atomically marks the worker done
or failed, releases active claims, refreshes attached pull-request state,
clears blocker fields, and forwards completion to the parent worker. Use
`report` only when a lifecycle update is needed without releasing claims. The
JSON close response includes any `native_steering` or `native_followup` callback
that the owning Codex host must inject and acknowledge.

## Cross-host mailbox (opt-in)

A [Worker + D1 relay](docs/cross-host-relay.md) adds shared task enrollment,
durable handoffs and advisory resource claims across machines. `cs relay` is
the operator API; a configured user-owned `csd serve` delivers through the destination user's local
`codex queue`. Lost responses reuse request IDs, and uncertain submissions are
not automatically repeated. Existing local coordination remains available.
See the guide for configuration, explicit enrollment, receipt verification,
testing and deployment. Use [fleet messaging](docs/fleet-messaging.md) for host
onboarding and agent enrollment. This does not replicate the local swarm database.

## Common workflows

### Inspect current activity

```powershell
cs status --repo .
cs status --issues
cs attention --repo .
cs attention --json
cs show --snapshot <worker-id>
cs worker check <worker-id> --repo .
cs janitor stale
```

`status` reports both engine identity and capability coverage. Snapshots,
transcripts, and work packets provide progressively richer handoff context.
`attention` is a read-only projection over the same SQLite authority. It
surfaces queued messages, blocked claims, stale non-terminal workers, validator
rejections, current failed gates, and recorded pull-request next actions. It
does not refresh GitHub or create a second open-loop ledger; use `cs pr status`
when a recorded pull-request state needs live readback.

### Retain Codex task discovery beyond the host window

Codex hosts can submit each `list_threads` observation to a durable discovery
index. This preserves task identity after a task falls outside a host's newest
task window without attaching the task as a swarm worker. For recurring
coordinator heartbeats, stage each host-owned page as it arrives and finish the
observation without waiting on any task:

```powershell
cs tasks collect page --host desktop --observation heartbeat-20260722T1800Z `
  --page 1 --next-cursor page-2 --file page-1.json
cs tasks collect status --host desktop --observation heartbeat-20260722T1800Z
cs tasks collect page --host desktop --observation heartbeat-20260722T1800Z `
  --page 2 --cursor page-2 --file page-2.json
cs tasks collect finish --host desktop --observation heartbeat-20260722T1800Z `
  --coverage window
cs tasks list --limit 100 --json
cs tasks status --stale-for 24h
```

Each page file uses a deliberately narrow metadata-only shape:

```json
{
  "tasks": [
    {
      "thread_id": "019f84c9-84e0-7b43-ab2f-a0de6287c627",
      "title": "Coordinator",
      "project": "codex-swarm",
      "cwd": "C:\\Users\\ThomasBray\\src\\codex-swarm",
      "status": "active",
      "unread": false,
      "wait_cursor": "opaque-host-cursor",
      "coordinator": true
    }
  ]
}
```

`--host` may come from `CODEX_HOST_ID`; connected hosts must use distinct,
stable IDs. For example, a collector running on the connected remote
workstation uses its own identity and loopback daemon:

```powershell
$env:CODEX_HOST_ID = "codex-remote-workstation-01"
$env:CODEX_SWARM_DAEMON_URL = "http://127.0.0.1:8787"
cs tasks collect page --observation remote-heartbeat-20260722T1800Z `
  --page 1 --file remote-page-1.json
cs tasks collect status --observation remote-heartbeat-20260722T1800Z
```

Do not expose `csd` beyond loopback to centralize collection. A connected host
either submits to its own local daemon or passes the same metadata-only page to
the coordinator, which records it under that host's stable ID.

The first page fixes the observation timestamp. Page and finish
retries are idempotent, while changed content under the same observation/page
identity is rejected. `finish` validates contiguous pages, the opaque cursor
chain, duplicate task IDs, and the 1,000-task bound before one atomic ingest.
Use `coverage: window` whenever the owning host has only a bounded view. Use
`complete` only after the final page returned no next cursor; only then can
absence mark an older task missing. Explicit `tombstoned: true` remains the
only deletion-like observation.

The collector is a hook for the Codex host that already owns `list_threads`.
It does not call Codex, scrape session files, launch app-server, or infer task
lifecycle from swarm worker state. Existing `tasks list` and `tasks status`
provide immediate nonblocking daemon readback after `finish`. Opaque listing
and wait cursors are preserved byte-for-byte.

After an interruption, `tasks collect status` reports the staged page count
and the last page's exact next cursor. An empty next cursor or the 1,000-page
limit stops paging. Status then shows `next_page=0` in text and omits
`next_page` from JSON. The observation stays open until `tasks collect finish`
publishes it. Use `window` if the page limit leaves a nonempty cursor.

Unfinished collections older than seven days are pruned when a new observation
starts, and the daemon refuses to exceed 1,000 simultaneously open
observations.

For bootstrap, classification updates, or another trusted producer that
already owns a complete envelope, direct ingestion remains available:

```powershell
cs tasks ingest --file codex-task-snapshot.json
```

### Group related coordination as one operation

`cs operation` derives one logical view across existing worker ancestry, issue
links, claims, message deliveries, gate evidence, recorded pull requests, and
indexed Codex tasks:

```powershell
cs operation list
cs operation list --issue MTG-Thomas/codex-swarm#75 --json
cs operation show issue:mtg-thomas/codex-swarm#75
```

Issue-backed work uses a case-normalized `issue:owner/repo#number` key. Other
worker trees use `worker:<root-worker-id>`. Missing parents, parent cycles,
invalid issue references, and unlinked records remain visible and keyless; the
projection never guesses an operation from a repository path or task title.
It is read-only and does not create an operation ledger or change claim
warning semantics.

The metadata-only snapshot contract is:

```json
{
  "request_id": "local-20260722T170000Z",
  "host_id": "local",
  "source": "codex.list_threads",
  "observed_at": "2026-07-22T17:00:00Z",
  "coverage": "window",
  "tasks": [
    {
      "thread_id": "019f84c9-84e0-7b43-ab2f-a0de6287c627",
      "title": "Coordinator",
      "project": "codex-swarm",
      "cwd": "C:\\Users\\ThomasBray\\src\\codex-swarm",
      "status": "active",
      "unread": false,
      "wait_cursor": "opaque-host-cursor",
      "coordinator": true,
      "classification": {
        "tier": "P0",
        "last_meaningful_outcome": "Implementation is under review",
        "unresolved_loop": "PR has not merged",
        "smallest_next_action": "Read review findings"
      }
    }
  ]
}
```

Use `coverage: "window"` for bounded `list_threads` results. Absence from a
window never means complete or deleted. `coverage: "complete"` may mark an
older record `missing_since`, and an explicit task `tombstoned: true` records a
host-observed tombstone. The index keeps titles, paths, status, unread state,
timestamps, discovery source, and opaque cursors; it does not accept prompt,
final-message, or transcript bodies. Optional coordinator classification keeps
P0-P3 tier, last outcome, unresolved loop, operator decision, smallest next
action, and classification time. Omitting `wait_cursor` preserves the last
cursor; supplying an empty string clears it. Walk every result page with
`next_cursor`; the default page size is 50, but the retained inventory is not
limited to 50.

The cache begins with what a host explicitly ingests. It prevents future
forgetting and can bootstrap older known task IDs, but it does not scrape Codex
session files or claim to discover pre-index history on its own.

Indexed `status` is the Codex host's observation, independent of an attached
swarm worker lifecycle. A task may therefore remain `active` and resumable even
when a synchronous launch request timed out and its worker record says failed.

When `CODEX_SWARM_DAEMON_URL` or `--daemon` is set, the CLI uses the typed
loopback API. Collector pages and finish requests use
`POST /v1/codex-tasks/collections/pages` and
`POST /v1/codex-tasks/collections/finish`. Trusted producers may still post a
full envelope to `POST /v1/codex-tasks/ingest`. Readback uses
`GET /v1/codex-tasks` or `GET /v1/codex-tasks/status`. All mutation routes are
loopback-only. Collector and direct-ingest replay records have bounded
retention.

### Coordinate issue and pull-request work

```powershell
cs issue ready --issue owner/repo#123 --repo .
cs issue dispatch --issue owner/repo#123 --repo . `
  --prompt "Implement issue 123" --gate test
cs pr attach --worker <worker-id> --url https://github.com/owner/repo/pull/456
cs pr status <worker-id>
```

GitHub reads and writes are explicit. Local state remains authoritative;
issue-marker comments are a synchronization and audit surface, not the
coordination database. `pr status` observes and records pull-request state but
does not merge it.

### Record validation evidence

Repositories can advertise commands and quality gates in
`codex-swarm.hints.json`:

```powershell
cs repo hints --repo .
cs gate list --repo .
cs gate record --worker <worker-id> --gate test `
  --exit-code 0 --output "go test ./... passed"
```

Run each command in the worker's checkout before recording its result.
With `--worker`, recording and reporting use the confirmed managed or host
worktree, falling back to the project root only for workers without one.
Git must identify a confirmed worktree as the checkout root, even when
no gates are visible. A missing worktree can hide its local requirements.
An explicit `--repo` must point to the same directory. Directory aliases
resolve to one checkout. The default gate list includes both checkout and
project requirements. Conflicting commands for one gate ID block reuse.

Recorded evidence includes the command, result, commit, timestamp, and worker.
Recording a gate does not run the command for you. With `--worker`, each
`quality.gate` event counts as recent activity when `cs status` filters workers
and when janitor checks workers and claims. The worker's `updated_at` still
reflects the last work change.

You can record the required gates in sequence for `cs issue report`. Workers
sharing a checkout use the last result recorded for each gate, including
results recorded without `--worker`. A worker edit invalidates earlier results
for that worker. When the ledger records the order of the edit and the pass,
the pass can follow the edit even if the clock moves backwards. A pass must
still be timestamped strictly after any failure.

Older clients may write results without a sequence. Those records stay in
history and block reuse for that gate and checkout. Results recorded before
the ledger began tracking worker edits also need a refresh, even if they
already have a sequence. Rerun the command and record a fresh result with
the current CLI after the older timestamps.
`cs attention` uses the same failure rule within each worker and scope.

Record each result against the same Git HEAD and worktree contents. The CLI
hashes tracked and non-ignored untracked files at recording and reporting time.
The digest includes the project's path relative to the Git root. A result
from a subdirectory cannot stand in for a checkout restored at the same path.
Refresh older proofs that lack this directory identity.
Staging unchanged files or deletions preserves the digest. Keep build outputs
outside that set. This repository ignores the `cs` and `csd` binaries at its
root. Source files in directories with those names still count. Other
projects use their own Git ignore rules.

Relative symlinks, including directory links within a target path, must
resolve within the same checkout’s file list. The digest includes the link
text and the visible target contents.
External, ignored, missing or cyclic targets block verification. Initialized
submodules contribute their checked-out HEAD and their own tracked and
visible untracked files. The CLI never initializes or fetches submodules.
It checks at most 128 worktrees including the root, eight submodule levels
and 32 link hops. Older proofs without a hash and results from unverifiable
trees cannot satisfy a gate.

### Preserve coordination decisions

Record an explicit decision against the logical operation derived by
`cs operation`, along with its rationale and bounded evidence references:

```powershell
cs decision record --request-id decide-76-retention `
  --author <worker-id> --issue owner/repo#76 `
  --summary "Keep decision history in SQLite" `
  --rationale "Supersession must preserve the evidence used at the time" `
  --evidence gate:<gate-evidence-id> `
  --dissent "Revisit retention after measuring use"

cs decision list --issue owner/repo#76 --current
cs decision show <decision-id>
cs decision supersede <decision-id> --request-id decide-76-retention-v2 `
  --summary "Keep bounded decision history" `
  --rationale "Observed volume supports retaining explicit records"
```

`record` and `supersede` are narrow, request-ID-idempotent SQLite writes.
Supersession creates a new record, timestamps the prior record, and keeps both
readable. Use `--clear-evidence` or `--clear-dissent` when a replacement should
not inherit those fields. Local `worker:`, `gate:`, `claim:`, `decision:`, and `operation:`
evidence references are checked when written. Missing authors or evidence stay
visible as provenance gaps; external references are retained without fetching
their content. Decision records never ingest prompts, transcripts, or tool
output.

### Run the daemon

```powershell
csd serve --addr 127.0.0.1:8787
csd status --addr 127.0.0.1:8787
csd install
```

The daemon binds to loopback by default. On first start it creates an
owner-only bearer token next to the selected state file and requires it for
every route except the liveness-only `/healthz`. `cs` and `csd status` load the
default token automatically. For a non-default location, set
`CODEX_SWARM_DAEMON_TOKEN_FILE` for clients and pass
`--auth-token-file <private-path>` to `csd serve`. The client refuses to send
the token anywhere except a loopback HTTP endpoint. Mutation routes remain
deliberately narrow and require idempotency keys. Service installation is
explicit and uses the native Windows service,
macOS LaunchAgent, or Linux systemd surface. Linux supports both the existing
system service and the preferred user-owned service through
`csd install --user` and `csd uninstall --user`. Windows user scope uses a
logon task instead of the LocalSystem service; see the
[relay setup](docs/cross-host-relay.md) before migrating an existing service.

The daemon persists messages but does not launch Codex on behalf of an HTTP
caller. Externally owned turns are steered only by their owning Codex host; this
avoids elevating agent execution into a SYSTEM or root service or opening a
competing app-server connection that cannot see the in-flight turn.

### Use remote or platform-specific execution

- [Remote Git sessions](docs/remote-sessions.md) run an isolated Codex and Git
  checkout on an SSH host while keeping the coordination ledger local.
- [Bifrost remote development](docs/bifrost.md) keeps Bifrost authoritative
  for workspace changesets, validation, activation, and platform conflicts.
  Swarm records ownership and evidence; it is not a second Bifrost editor.

## Command map

| Area | Commands |
| --- | --- |
| Health and identity | `doctor`, `version`, `agent`, `status` |
| Codex task discovery | `tasks ingest`, `tasks list`, `tasks status` |
| Logical operations and decisions | `operation list`, `operation show`, `decision record`, `decision list`, `decision show`, `decision supersede` |
| Worker lifecycle | `spawn`, `attach`, `send`, `resume`, `show`, `close`, `report` |
| Coordination | `claim`, `message`, `inbox`, `touch`, `handoff`, `worker check` |
| Handoff context | `workpacket`, `transcript`, `show --snapshot` |
| GitHub | `issue`, `pr` |
| Validation | `repo hints`, `gate`, `validate` |
| Operations | `trace`, `janitor`, `schedule`, `legacy` |
| Platform adapters | `bifrost`, remote options on `spawn` |

Run `cs` or `cs <command> --help` for the current command contract.

## Boundaries and safety

- Local state is authoritative; GitHub is not used as a lock database.
- Claims and file-touch conflicts are warnings, never hard locks.
- Worktree creation, GitHub writes, service changes, and platform mutations
  require explicit commands.
- The daemon exposes only narrow worker operations; it does not expose
  arbitrary command or filesystem execution. App-server spawn accepts an
  existing persisted worker and an idempotent worker-bound request ID.
- Privileged service identities never launch Codex. The caller-owned runtime
  receives its prompt over stdin, not the process command line, and opens no
  listener.
- Tokens, private keys, and platform credentials do not belong in the ledger.
- Remote Git credentials remain on the remote host.
- Schedules are persisted control-plane records; they do not execute workers
  until daemon-owned scheduling is implemented.

## Development

Read [AGENTS.md](AGENTS.md) before changing the repository. The main design and
planning references are:

- [Architecture and invariants](docs/design.md)
- [Current maturity baseline](docs/maturity.md)
- [Roadmap](docs/roadmap.md)
- [Repo-local skill policy](docs/skills.md)

Routine verification:

```powershell
$files = gofmt -l .; if ($files) { $files; exit 1 }
go vet ./...
go test ./...
go build -trimpath ./cmd/cs
go build -trimpath ./cmd/csd
```

Run `go test -race ./...` for concurrency, lifecycle, daemon, store, message,
or cancellation changes. Run `govulncheck ./...` for dependency, command,
path, GitHub, or daemon-security changes.

The project prefers the Go standard library until a dependency removes real
cross-platform risk or stabilizes a durable boundary. See
[docs/mature-go-cli-lessons.md](docs/mature-go-cli-lessons.md) for the current
borrow/defer/avoid guidance.
