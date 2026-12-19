# Architecture

## Principles

1. **The agent never has to do anything.** Findings are pushed into its context by the
   harness. It never needs to remember to check, because "remember to" is the bug.
2. **Advisors never talk to the agent directly.** They see only the events the core sends
   them (edits, and the user's request if you share it) and return findings to it, in reply
   or later, unasked. The core alone decides what reaches the agent, and when.
3. **Advisors judge, users choose.** Each advisor decides what is worth saying; the audit
   shows users how each one does, so they keep the good ones. The core checks only what it
   alone knows: whether a finding's line still exists, whether it was already delivered, and
   the attention budget across advisors. A required finding must quote an added line.
4. **Disagree openly, in messages.** Every issue ends up resolved, declined over MCP with a
   reason, stale (fixed before it was shown), or still open. The agent disagrees through
   twocents, never through notes written into the code. A decline and its reason go to the
   audit, and to the advisor that raised the finding if it subscribes to `finding_outcome`
   (the reason only with `"context"` consent). Silently ignoring a required finding is not an
   available outcome.
5. **Fail open.** If twocents breaks, the agent keeps working without it. If the server cannot start, the agent and
   the user are told so, at the start of each task, instead of believing advisors are watching.

## Components

```
harness ──▶ adapter ──▶ core engine ──▶ advisors
                          │   ▲
                          ▼   │
                   findings store (per project, per session)
```

| Component | Package | Responsibility |
|---|---|---|
| Hook shim | `internal/hookshim` | `twocents hook claude <event>`: forwards stdin to the server, prints the reply, auto-starts the server, exits 0 even on errors (2 only to wake the agent) |
| Server | `internal/server` | unix socket (0600, one per user), one flock'd instance, idle exit, adapter routes |
| Engine | `internal/core` | diffs against snapshots or git HEAD; event dispatch; dedupe; finding lifecycle; delivery budget; Stop logic |
| Shell-edit scan | `internal/core/scan.go` | finds files changed by shell commands, from `git status` ([details](#edits-made-by-shell-commands)) |
| Rules advisor | `internal/advisor/rules` | reads rule files on every event; one model call per applicable rule file, in parallel |
| External advisors | `internal/advisor/external` | MCP client for advisor processes and HTTP services ([protocol](#advisor-protocol-mcp)) |
| Agent's MCP server | `internal/agentmcp` | `twocents mcp`: `share_context`, `consult` and `decline` for the driving agent ([details](#the-driving-agents-channel)) |
| Model | `internal/model` | Anthropic Messages API (gateway-aware), Claude Code, or your own command; reports tokens and cost |
| Audit | `internal/audit` | the JSON Lines record of every event, review, finding, delivery and outcome ([details](#audit-trail)) |
| Package manager | `internal/pkgmgr` | registry lookup, install, lockfile, updates ([details](#package-management)) |
| Connect | `internal/connect` | idempotent edits to the harness's settings file and `.mcp.json`; in a repo, plain `twocents` when it's on PATH, so the files can be committed |

## Event flow (hook mode)

0. **SessionStart / SessionEnd**: the engine sends `session_changed` with `lifecycle: {change, reason}`. SessionStart's
   source maps `startup` and `clear` to `started`, `resume` to `resumed`, `compact` to `compacted`; SessionEnd is
   `ended`, with its reason. `started` and `resumed` go to every subscribed advisor in the session's chain;
   `compacted` and `ended` only to advisors the session has already sent events to, so an unknown session's end
   sets up nothing. SessionEnd never starts the server, and an ended session stops being the fallback for unrouted
   agent tool calls. Neither hook waits for advisors or prints anything. `/clear` keeps no session id: Claude Code
   ends the old session (reason `clear`) and starts a new one (reason `clear`), so an advisor sees `ended` and then a
   fresh `started`. In `claude -p`, every run ends with reason `other`, and `--resume` arrives as `resumed`.
1. **PostToolUse(Edit/Write)**: the engine diffs the file against its last snapshot
   (git HEAD the first time), updates the snapshot, and sends `file_changed` to
   subscribed advisors **in the background**. The hook returns in milliseconds.
2. **PostToolUse(any tool)**: the engine re-checks pending findings against the current
   file and delivers what's still open, required findings first, capped by the budget.
   The shim prints `{"decision":"block","reason":...}`, which Claude Code shows to the agent.
3. **PreToolUse(twocents's MCP tools only)**: the engine records which session the
   tool-use ID belongs to, so the MCP call that follows is routed to it. Never blocks.
4. **Stop** runs two hooks at once, paired by a hash of their identical input:
   - `stop-required` waits up to `stop_wait_seconds` for reviews that may find a required
     violation (`Holder`), then blocks the stop if findings are already in, or required
     ones are still open. When the stop hook is already active, or the turn was started by
     a wake, only new findings can block again, so it can't loop.
   - `stop-rest` is an `asyncRewake` hook: it waits in the background for the other reviews
     and exits 2 to wake the agent if they found something. It stands down if the stop was
     blocked or the agent is working again, and after 3 wakes without a user message.
     `claude -p` runs `asyncRewake` hooks in the foreground, so there it simply waits. That is
     also why it's on Stop and not on every edit.

   The older `stop` event, which waits for every review, still works for other harnesses.

Advisors can hand over findings before their review ends (`core.Report`). The rules advisor
does so per rule file, so a slow rule doesn't delay the others.

An external advisor can also speak **after** its review has ended, unasked (`core.Push`):

- only to a session it has been sent events from. Its advice goes through the same checks as a
  review's. A required finding must quote a line that the session's last edit to that file added.
- it is delivered with the next tool call or prompt. Unasked findings never make `stop-rest` wake
  the agent: if the turn has ended, they wait for the next one.
- an advisor can say it is still working on a session. `stop-required` waits for it (up to
  `stop_wait_seconds`) if `stop_waits_for` or its `wait_at_stop` says so. By default it waits only
  for advisors whose findings are required. An advisor that exits stops counting as working.
- `max_unprompted_per_turn` caps an advisor per user request. By default there's no cap. The audit
  records each push as an `advice_pushed` event.

## Finding lifecycle

```
pending ──deliver──▶ delivered ──line gone──▶ resolved
   │                     └──decline(id, reason)──▶ declined
   └──line gone before delivery──▶ stale
```

This is the lifecycle of an issue. A note or an answer is delivered once and has no line
to watch.

An issue's ID is `hash(advisor, rule, file, evidence)`. A note's or an answer's is
`hash(kind, advisor, rule, text)`. Dedupe is per session, and an issue that was fixed and
then reintroduced is reported again.

IDs leave the session out, so the same advice in two sessions in one checkout has the same ID. When the agent
names an ID (`decline`, `reply`), only its own session's findings count. The one exception is a session that holds
no findings at all, which is how a session resumed under an ID its hooks never sent looks: it may use the one other
session holding that ID, and only if exactly one does. So one agent never declines or answers another's finding.

Each outcome is also sent, as a `finding_outcome` event, to the advisor that raised the finding,
if it subscribes. Outcomes for one advisor and session are sent one at a time, in order. Nothing
waits for them: they don't count as reviews in flight, so Stop never waits for one. Advice sent
in reply is treated like advice sent unasked.

**Across restarts.** Findings are the router's routing table: what `reply`, `decline` and outcomes need to reach
the advisor that raised each one. The server saves each session's findings, and the names of the advisors it sent
events to, under `~/.twocents/state/<hash of the project root>/<session>.json` (0600, in 0700 folders). It writes a
session within two seconds of a change, and on SIGTERM, SIGINT or an idle exit. A session not in memory is read back
the first time it is seen again. A finding read back has no advisor process attached, so outcomes and replies go to
the advisor of the same name, and "sent events from this session" (who may speak unasked, who hears compaction and
the end) is matched by name too. A session idle for an hour leaves memory once saved. Files untouched for
`state.keep_days` (default 7) are deleted. What is running, what waits to be sent, and the snapshots edits are
diffed against are not kept: after a restart, diffs start from git again.

These states are what the engine tracks. The audit records **outcomes**, which
`twocents audit stats` counts: `fixed` (the line is gone after the agent was told),
`declined`, `nearby` (the line is unchanged but the agent edited right next to it, so a
person has to judge), and `ignored` (the turn ended and the line is still there). An issue
with no outcome yet is counted as open.

## Edits made by shell commands

A harness reports that a command ran, not what it changed. `internal/core/scan.go` compares `git status` (path, mtime, size) with the last scan:

- `UserPromptSubmit` takes a **baseline**, with the content of files that already differ from HEAD, so the user's changes
  aren't reviewed. It is skipped while another session is working in the checkout, whose changes it would hide.
- `PostToolUse` for a shell tool and `Stop` **scan**. Each changed file becomes a `file_changed` event, compared with the last content
  reviewed. An edit made with an edit tool has no difference left by then, so nothing is reviewed twice.
- If HEAD moved, files in commits authored since the last scan count too, because a command can write and commit at once. Older
  author dates mean the work came from elsewhere.

## Advisor contract

```go
type Advisor interface {
    Name() string
    Events() []string                                   // subscription, e.g. file_changed
    Review(ctx context.Context, ev Event) ([]Finding, error) // return nil fast if irrelevant
}
```

Advisors decide **whether** to speak. The core decides **when** the agent hears it.

## Advisor protocol (MCP)

An external advisor is an MCP server (stdio) with one tool, `review`:

- **Subscriptions:** `inputSchema.properties.event.properties.type.enum` lists the event
  types the advisor handles. That schema is the only declaration; there's no manifest.
- **Arguments:** `{"event": Event}`.
- **Result:** `{"advice": [Advice]}`, as `structuredContent`, with the same JSON in a text block.
  Advice is `{"rule", "text", "evidence"?, "enforcement"?}`. Only what the core acts on has a
  field of its own; everything else is in `text`. The core infers the kind: advice that quotes
  a line of the edited file is an issue, anything else a note, and a note in reply to a consult
  an answer.
- **Consent:** set by the user per advisor (`share: ["prompt"]`). The core enforces it
  twice: when deciding subscriptions, and again before each call.
- **Debug mode:** with `"debug": true` in an advisor's config, the review call carries `"debug": true` next to the
  event, and the advisor may return `"debug": [lines]` beside its advice: why it spoke or kept quiet. The lines reach
  the engine through the review's context (`core.RecordDebug`, like `core.RecordCall`) and are stored on the audit's
  review record. They are never delivered to the agent. With debug on and no lines, the record says so.
- **Overrides:** the user's per-advisor `enforcement` setting wins over the advisor's own.
- **Speaking unasked:** the advisor sends `notifications/twocents/advice` with
  `{"session", "advice": [Advice]}`, where Advice may add `"file"`, and
  `notifications/twocents/status` with `{"session", "working": bool}`. twocents lists what it supports under
  `capabilities.experimental.twocents` when it connects (`advice`, `status`, `outcomes`, `wait_for_advice`, `reply`, `lifecycle`). Over HTTP, these come
  on the GET event stream twocents keeps open (a 405 means the advisor never pushes).
- **Lifecycle:** advisor processes start when a project is first seen, restart once on
  crash, and stop when the config changes.

## The driving agent's channel

`twocents mcp` is an MCP server that Claude Code launches. `connect` registers it in
`.mcp.json`, or at user scope through `claude mcp add`. It exposes five tools:
`wait_for_advice`, which waits (up to `wait_for_advice_seconds`) until no advisor says it's working on the session and
no review is in flight, then delivers what came in. Advisors use it to ask the agent to hold off, such as before it
builds something that may already exist. Also `share_context` and `consult`, which become `context_shared` and `consult` events, and
`decline`, which turns down a finding by id, with a reason, and `reply`, which sends the agent's message about one
finding or note to the advisor that raised it.

Notes sent in reply to a consult or a reply are answers, and are returned as the tool result. A reply is sent to
the advisor instance that raised the finding if the agent's scope still runs it, else to that scope's advisor of the
same name, and only if it subscribes to `reply`. Replies need no consent setting: unlike `share_context` and `consult`,
which go to every advisor, a reply is the agent's own answer, written for the one advisor whose advice it answers. It counts as a review in flight, so
`wait_for_advice` and Stop wait for the answer like any other.

MCP calls are routed by tool-use ID, so concurrent sessions in one checkout stay
separate. Claude Code sends no session ID with MCP requests, but each `tools/call`
carries `_meta["claudecode/toolUseId"]`. The PreToolUse hook (matcher
`mcp__twocents__.*`) receives the same `tool_use_id` together with the real
`session_id`, and runs before the call is made. The engine keeps that binding for ten
minutes, and the MCP server forwards the ID with each call.

`CLAUDE_CODE_SESSION_ID`, which Claude Code sets for stdio MCP servers, is only a
fallback: in a session resumed with `--continue`, the MCP server gets a new ID that the
hooks never send. Without either (older versions, other harnesses), calls go to the
project's most recently active session.

## Roots and scope chains

The project root is the git toplevel, the Perforce client root, the topmost
`.twocents/` folder, or the current directory, checked in that order and cached per
directory.

Config is a **chain** of scope directories: `~/.twocents` → `<root>/.twocents` → each
nested `.twocents/` on the way to a directory. Each event uses a chain:

- `file_changed`: the chain for the edited file's directory
- `task_started`, `task_clarified`, `consult`, `context_shared`: the chain for the session's directory
- `finding_outcome`: no chain. It goes to the advisor instance that raised the finding
- `reply`: the advisor that raised the finding, in the chain for the session's directory
- `session_changed`: the chain for the session's directory; `compacted` and `ended` only to advisors in it that the
  session already sent events to

The engine keeps one advisor set per chain:

- **Built-in advisors** are created per chain.
- **External advisors** are keyed by (scope dir, name, config) and shared across chains,
  so 50 packages don't start 50 processes. An advisor is stopped once no chain
  references it.
- **Approval:** settings in a repo's scopes that could run or send something are left out until the user approves them
  (`internal/core/trust.go`). `~/.twocents/trust.json` maps each scope folder to a digest of those settings, plus its lockfile if it
  uses packages. Any other digest means "not approved".
- **Reloads:** each chain reloads when any config or lockfile in it changes.

The `rules` advisor also reads `rules/` from every scope in the chain. `pattern-shift`
reads `shifts/` from every scope on the path. Nested shifts use paths and a canonical
file relative to their package.

## Transports and scopes

An advisor runs over stdio (`command` or `package`) or as an HTTP service (`url`). HTTP
advisors are reached through MCP streamable HTTP; the client handles both JSON and SSE
replies, the `Mcp-Session-Id` header, and headers filled from environment variables.
`pkg/advisorsdk` (`HTTPHandler`, `ListenAndServe`) and `sdk/python` (`run(http=...)`)
can both run advisors as services.

Subscriptions are read from the `review` tool's schema, following `$ref`, `allOf`,
`anyOf` and `const`. That is how pydantic and zod emit nested models.

Config follows the scope chain described [above](#roots-and-scope-chains): the user's
`~/.twocents/config.json`, then the repo's, then any nested package's. Each advisor
remembers which scope it came from, so its lockfile is resolved in the right place. The
engine reloads advisors when any config or lockfile in the chain changes.

## Package management

Twocents doesn't host anything. The MCP Registry is a catalog of `server.json`
documents, and the code lives on npm, PyPI or as `.mcpb` bundles. The package manager
(`internal/pkgmgr`) handles four things:

1. **Resolve:** `GET /v0.1/servers/{name}/versions[/{version|latest}]`, then pick the
   first installable stdio package in the order `mcpb` → `npm` → `pypi`.
2. **Install:** into `~/.twocents/advisors/<server>/<version>-<type>/`. It writes
   to a temporary directory and renames it into place, so a failed install never
   leaves a half-written copy. Each install records its launch command in `install.json`.
3. **Probe:** starts the advisor and runs the MCP handshake to read its declared
   events. A server without a `review` tool is rejected.
4. **Lock:** `.twocents/advisors.lock` holds the version, integrity, launch arguments
   and events. `install` reproduces it without the registry. At runtime, advisors are resolved from
   the lockfile and never installed on the fly, so a session can't stall on a download.

Updates are filtered by policy, and a change is held for review if it crosses a major
version or adds subscriptions. The engine reloads advisors whenever `config.json` or
`advisors.lock` changes. `install` touches the lockfile, so a running server also loads
advisors it had skipped as not installed.

What the integrity check covers:

- `.mcpb` bundles are fully verified against the SHA-256 published in the registry.
- For npm, the top-level package's SRI hash is locked and checked, but transitive
  dependencies are resolved at install time.
- PyPI packages are pinned by version only.

Locking the full dependency tree for npm and PyPI is future work.

## Audit trail

`internal/audit` appends JSON Lines to `~/.twocents/audit/<day>.jsonl`. The engine writes five record types:
`event` (an edit, task or question), `review` (one advisor's run, with each model call's raw response, tokens and cost),
`finding` (kept, or dropped and why), `delivery` (the exact text shown) and `outcome`. `Stories` joins them by id.

- The exact rule text is stored once per version, in `audit/rules/<hash>.md`, and reviews refer to it.
- Outcomes are observed, not inferred: an edit that removes a delivered finding's line is linked to it. A
  change made by a shell command is found by the scan after that command, or at Stop, and stored as a diff.
- Recording never changes what the agent is told. If it fails, the log says so once and the session carries on.
- Labels carry their own copy of the diff, so eval cases outlive the daily files.

## Roadmap

No version is tagged yet: `go install …@latest` builds the latest commit on `main`.

- **Done:** MCP advisors and `pkg/advisorsdk`; `task_started` (UserPromptSubmit);
  `pattern-shift` and the A/B demo; package management (registry, lockfile,
  mcpb/npm/pypi, review-gated updates); user-level advisors; HTTP advisors; the Python
  SDK; the driving agent's `share_context`, `consult` and `decline` tools; issue, note
  and answer kinds inferred by the core; the audit and `audit stats`; advisors that speak
  unasked (push), with Stop waiting for working advisors by setting; `finding_outcome`, so
  advisors hear what came of their findings, including decline reasons with consent.
- **Next:** OCI
  images; git-based rule packs; full dependency locking; pre-edit snapshots (accurate
  diffs without git).
- **Proxy mode:** the same server answers `/v1/messages`. `twocents run -- <agent>`
  chains to your existing gateway. Advice is appended to the latest tool result.
  Final turns are held back while required findings are open. Bedrock SigV4 is out of scope.
- **After that:** a `command_run` event (test and build failures); `turn_end`; arbitration
  between advisors (merging duplicates, resolving contradictions); `twocents explain <file>`.
- **Later:** an OpenAI-compatible proxy format (Codex, OpenCode), Windows, and a
  conformance suite that replays sessions in both modes.
