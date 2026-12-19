# Changelog

## 0.10.0 (2026-12-19)

Install it with `go install github.com/Kizl/twocents/cmd/twocents@v0.10.0`.

- **Deep `TWOCENTS_HOME` works:** when `<home>/twocents.sock` is too long for a unix socket address (104 bytes on
  macOS), the server listens in `/tmp/twocents-<uid>-<hash of home>/` instead, a directory only you can enter. The
  server, hooks, MCP tools and `twocents status` all find it the same way. Before, the server could not bind and
  advisors were silently off. The server lock is now always `<home>/server.lock`.
- **A server that can't start says so:** it records why in `<home>/server-error`. The UserPromptSubmit and
  SessionStart hooks then tell the agent (and show the user) that twocents advisors are unavailable and why, the MCP
  server's instructions say the same, and `twocents status` reports it and exits 1. Other hooks stay quiet.
- **Findings survive restarts:** the server saves each session's findings, and which advisors it sent events to, in
  `~/.twocents/state/` (readable only by you), and reads a session back when it's seen again. After a restart or an
  idle exit, the agent can still `reply` to or `decline` advice it was shown, and outcomes still reach the advisor.
  Sessions idle for an hour leave memory once saved; files are deleted 7 days after they last changed
  (`{"state": {"keep_days": N}}`). The server saves on SIGTERM and SIGINT too.

## 0.9.0 (2026-12-19)

Install it with `go install github.com/Kizl/twocents/cmd/twocents@v0.9.0`.

- **Debug mode for developing advisors:** `"debug": true` on an advisor asks it to explain each review, including
  why it said nothing. The explanation is kept in the audit only (`twocents audit show`, `twocents audit edits
  --debug`), never shown to the agent. Python SDK: `event.debug` and `event.trace(text)`; Go SDK:
  `advisorsdk.Trace(ctx, ...)` and `advisorsdk.Debugging(ctx)`.

## 0.8.0 (2026-12-19)

Install it with `go install github.com/Kizl/twocents/cmd/twocents@v0.8.0`, then rerun `twocents connect claude`
(with `--user` if that's how you installed it) to add the two new hooks.

- **`session_changed`:** a new event. twocents now installs SessionStart and SessionEnd hooks (rerun
  `twocents connect claude`), and tells advisors when the agent's session starts (`reason: clear` after `/clear`),
  resumes, is compacted or ends, as `lifecycle: {change, reason}`. Advisors use it to manage what they remember of
  each session. A new or resumed session is announced to every subscribed advisor; compaction and the end only to
  advisors already sent events from the session. It carries no content and needs no consent. twocents announces it
  as the `lifecycle` capability. Python and Go SDKs: `Lifecycle`.

## 0.7.0 (2026-12-19)

Install it with `go install github.com/Kizl/twocents/cmd/twocents@v0.7.0`.

- **`reply`:** a new tool for the agent. Every finding and note now shows an id, and `reply(finding, message)` sends
  the agent's message to the advisor that raised it, and no other, as a `reply` event under the finding's session.
  The advisor's answer is returned as the tool result. Unlike `consult`, it needs no `"context"` consent: the agent
  writes it for that one advisor, and is told to keep it short and leave out the user's request and code. twocents
  announces it as the `reply` capability.
- Python and Go SDKs: `Reply` events. Go SDK: `Speaker.Supports(session, feature)`.
- **Fixed:** with two agents in one checkout, `decline` could turn down the other agent's finding, since the same
  advice gets the same id in every session. Only the agent's own session counts now, except for a resumed session
  that holds no findings, which may use the one other session holding that id.

## 0.6.0 (2026-12-16)

Install it with `go install github.com/Kizl/twocents/cmd/twocents@v0.6.0`.

- **`wait_for_advice`:** a new tool for the agent. It waits for advisors still working on the session (up to
  `wait_for_advice_seconds`, default 120) and returns what they found. An advisor can ask the agent to use it, for
  example before it builds something that may already exist. twocents announces it as the `wait_for_advice` capability.
- **Plans:** when a task starts and any advisor gets what the agent shares (`context_shared`), the agent is asked to
  share its plan before it writes code, so advisors can point out problems before the code exists.
- Python SDK: `supports(session, feature)`.
- **Fixed:** with twocents connected both for the user and in a repo, Claude Code runs every hook twice. twocents now
  answers the first copy and ignores the second, so prompts and edits aren't reviewed twice.
- **Fixed:** notes the app adds to a prompt (`<system-reminder>` and the like) are no longer shown to advisors as part
  of the request. A message relayed from another session reaches them without the wrapper.

## 0.5.0 (2026-12-16)

The first tagged release. Install it with `go install github.com/Kizl/twocents/cmd/twocents@v0.5.0`.

**Advisors speak without being asked.** An advisor can keep working after a review and send advice when it's ready
(`notifications/twocents/advice`), and say whether it's still working on a session (`notifications/twocents/status`),
over stdio or HTTP.

- It can speak only to sessions it has had events from, and its advice goes through the same checks as a reply.
- The agent hears it with its next tool call or turn. It is never woken for it.
- Stop waits for working advisors whose findings are required. Change that with `stop_waits_for` or `wait_at_stop`.
  `max_unprompted_per_turn` caps an advisor; there's no limit by default.
- `audit stats` has an `UNASKED` column.

**Advisors hear what came of their findings.** An advisor that subscribes to `finding_outcome` is told when its
finding is fixed, declined, edited around (`nearby`), ignored or reopened. The agent's reason for declining is
included if you share `"context"` with that advisor.

**Advisors know what twocents supports.** twocents sends its version, and `capabilities.experimental.twocents` lists
`advice`, `status` and `outcomes`, when it connects. Advisors can do their work within the review under an older twocents.

**SDKs.** Python 0.5.0: `say()`, `working()`, `can_say()`, `Event.outcome`. Go: `Speaker` (`Say`, `Working`),
`FindingOutcome` and `Event.Outcome`.

**Also in this release:**
- In a repo, `twocents connect claude` writes plain `twocents` into `.claude/settings.json` and `.mcp.json` when it's
  on PATH, so they can be committed.
- The agent declines findings over MCP (`decline`), not with comments in the code.
- Each advisor decides what's worth saying, and findings carry only what code acts on.
- `twocents trust` is required before a repo's own config can run advisors or change settings.
