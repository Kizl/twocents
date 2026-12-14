# skill issue

**One coding agent drives. Specialist advisor agents pair with it while it works.**

*Your agent didn't load the skill? That's a skill issue, and this is the fix.*

Skill Issue runs pluggable advisors next to your coding agent (Claude Code, Cursor, and
others over time). Advisors see what the agent is doing as it happens: the user's
request, each edit, and the end of each turn. They speak up only when they have
something concrete. Their advice reaches the agent when it's most useful: before it
writes code, on the next tool call, or when it tries to finish. The agent never has
to remember to ask.

Advisors are ordinary MCP servers, so anyone can write one in any language. Two ship
with skill-issue:

- **rules** (built in): enforces your markdown rules and existing `SKILL.md` files
  against every diff.
- **pattern-shift** (external, `cmd/skill-issue-pattern-shift`): knows which patterns the
  codebase is migrating away from. Existing code shows the old way, so agents copy it.
  This advisor tells them the direction of travel before they write a line.
  [See the A/B demo.](examples/pattern-shift-demo/README.md)

```
agent edits app.py ──▶ skill-issue (local server) ──▶ advisors review the diff in parallel
        │                                                   │
next tool call ◀── "[skill-issue] 1 issue: app.py:17 ..." ◀── findings that survive filtering
agent finishes first ◀── woken only if a review still running finds something
required rules       ◀── the agent waits for these, and must fix or override what they find
```

## Quick start (Claude Code / Cursor)

```bash
go install github.com/Kizl/skill-issue/cmd/skill-issue@latest
cd your-repo
skill-issue init              # creates .skill-issue/rules/example.md
skill-issue connect claude    # adds five hook entries to .claude/settings.json
```

That's it. The server starts itself on the first hook call and exits when idle.
Existing skills in `.claude/skills/*/SKILL.md` are enforced too, with no changes.

## Rules

A rule file is markdown. Frontmatter is optional:

```markdown
---
name: net-conventions
paths: ["**/*.py"]          # default: all files
enforcement: required       # default: advisory
model: claude-sonnet-5-5    # default: the configured model
---
1. `use-backoff-delay`: retry waits must use `netutil.backoff_delay(attempt)`, which returns seconds and
   does not sleep. Example: `time.sleep(netutil.backoff_delay(attempt))`.
```

Write rules that can be checked from a diff alone, and give each one a short id. The
reviewer sees only the diff, so say what your helpers do: without "returns seconds", it
suggests fixes that never wait. Give the correct line as an example, not as the only form
allowed, or it will flag equivalent code.

## What reaches the agent

A finding is delivered only if:

- its confidence is ≥ `threshold` (0.7)
- it quotes a line that was actually **added** (so made-up findings are dropped)
- that line is **still in the file** at delivery time (so stale findings are dropped)
- it hasn't already been delivered this session
- it fits the **attention budget** (5 per tool call, required findings first)

Messages explain themselves, so you don't need to change AGENTS.md or CLAUDE.md.

## When the agent waits

By default it doesn't. Reviews run in the background while the agent works:

| | What happens |
|---|---|
| The agent is still working | a finding arrives with its next tool call, as soon as that rule's check is done |
| The agent finished first | the turn ends at once. If a review then finds something, the agent is woken to deal with it; if not, nothing happens |
| You've already sent the next message | findings arrive with that message or the next tool call |
| A `required` rule applies to an edit | the agent can't finish until that review is in, for up to `stop_wait_seconds` |

So `enforcement: required` is also the choice between "check before you finish" and "steer me along the way".

After three wakes without a message from you, later findings wait for your next one, so an unattended agent
and a reviewer can't go back and forth forever. `claude -p "..."` exits when it's done and can't be woken, so
there the agent waits for every review. If you connected a repo before this behaviour existed, run
`skill-issue connect claude` again.

## Disagreeing is allowed, silently ignoring a finding is not

When the agent has a good reason not to follow a rule (for example, the user explicitly
asked for it), it leaves the code and adds a marker on that line, or in a comment directly
above or below it:

```python
time.sleep(2)  # skill-issue: allow use-backoff-delay — upstream rate limiter needs a fixed interval
```

- **Advisory findings** are delivered once.
- **Required findings** are raised again when the agent tries to finish, until the line
  is fixed or carries the marker. This happens once per stop, so it can't loop forever.

The marker stays in the diff, so whoever reviews the PR sees every exception.

## Auditing your reviewers

Every review is recorded on your machine, so you can see what each reviewer did and whether it helped:

```bash
skill-issue audit                 # findings in this project, and what came of each
skill-issue audit show <id>       # the diff reviewed, the raw answer, what the agent was told, the change that followed
skill-issue audit edits           # every reviewed edit, including the ones nobody flagged
skill-issue audit stats           # per rule file: errors, speed, tokens, cost, dropped, fixed, overridden, ignored
```

Add `--all` for every project, or filter with `--since 7d`, `--session` and `--rule`.

| Outcome | Meaning |
|---|---|
| `fixed` | the line is gone; linked to the edit that did it |
| `overridden` | the agent left it with a `skill-issue: allow` marker |
| `nearby` | the line is unchanged, but the agent edited right next to it. Judge this one yourself |
| `ignored` | the agent finished and the line is still there |
| `stale` | the line was gone before the agent was told, so it isn't credited to the reviewer |
| `delivered` | told, and the turn hasn't ended. Notes and answers stay here, as they have no line to check |

`fixed` means the line changed after the agent was told. It doesn't prove the advice was right, so
give your own verdict. Verdicts become eval cases:

```bash
skill-issue audit label <finding> right|wrong [note]
skill-issue audit miss <edit> <rule> "<line it should have flagged>"
skill-issue audit export > cases.jsonl
skill-issue eval cases.jsonl --n 5      # after editing a rule: what it catches, misses and wrongly flags
```

`eval` calls the model once per case per repeat, and exits 1 on any miss, false alarm or error. You can
also write cases by hand, one JSON object per line: `rule`, `file`, `diff`, `flag` (lines it must flag)
and `pass` (lines it must not, or `["*"]` for all others). It covers the built-in rules reviewer, not
external advisors.

Records are in `~/.skill-issue/audit/`, readable only by you. They contain your code, and your prompts if you
share those with an advisor. They're deleted after 90 days; verdicts are kept. To change that, set
`{"audit": {"keep_days": 30}}` or `{"audit": {"disabled": true}}` in `~/.skill-issue/config.json`. It takes
effect when the server next starts.

## Opening a repo you don't trust

A repo can bring its own `.skill-issue/` folder, written by whoever wrote the repo. Its rules and limits apply straight away. Anything that
could run a program, send data somewhere or read files outside the repo is **ignored until you approve it**: `advisors`,
`model.command`, `model.base_url`, `registry`, and `rules.dirs` that point outside the repo. Claude Code shows you a message when that happens.

```bash
skill-issue trust            # shows exactly what this repo asks for, then asks you
```

It only takes an answer typed in a terminal, so the agent can't approve it in passing. You're asked again when those settings
or the pinned packages change. Advisors you add yourself with `skill-issue add` are approved already; teammates approve them once. Approvals are kept in
`~/.skill-issue/trust.json`. Your own `~/.skill-issue/config.json` never needs approval.

## Advice an agent can receive

| Kind | Must be grounded in | When |
|---|---|---|
| `violation` | a line the agent just added, quoted exactly | next tool call; required ones are raised again at Stop |
| `suggestion` | a file that exists, e.g. a canonical example | before coding (task start) or the next tool call |
| `context` | a file that exists | lowest priority in the attention budget |
| `guidance` | the task itself: there may be no file yet, so it must say what to do | when a task starts, or the user answers a question about it |

## Adding advisors

In your own `~/.skill-issue/config.json`, or in the repo's `.skill-issue/config.json` followed by `skill-issue trust`:

```json
{
  "advisors": {
    "pattern-shift": { "command": "skill-issue-pattern-shift", "share": ["prompt"] },
    "my-advisor":    { "command": "node", "args": ["advisor.js"], "enforcement": "required" }
  }
}
```

- **What an advisor receives:** diffs by default. It gets the user's request (`task_started`), and what the user
  answers when the agent asks about it (`task_clarified`), only if you list `"prompt"` in `share`.
- **What it subscribes to:** the event types it declares in its `review` tool schema.
  There's no manifest.
- **Writing one in Go:** use `pkg/advisorsdk`. Any MCP SDK works for other languages.

## The driving agent stays in charge

Advisors only send messages. skill-issue has no way for an advisor to change a file: all it accepts back is advice, and the driving
agent decides what to do with it. An external advisor is still a program running as you, so skill-issue can't stop one from
writing files by itself. Only install advisors you trust.

`skill-issue connect claude` also gives the agent two MCP tools. Using them is optional:

- **`share_context(summary)`:** tells advisors what it's doing and why. Advisors use this
  to avoid false alarms and to give relevant guidance.
- **`consult(question)`:** asks advisors a question, and their answers come back as the
  tool result.

Advice is input, not orders. The agent can override any finding with a visible
`skill-issue: allow <rule>` comment that gives its reason. The only thing that can block
the agent from finishing is a rule a human marked `required`.

## Watching every session from one advisor

Advisors can be configured per user, not just per repo, and can run as long-lived HTTP
services. One process then sees every Claude Code session on the machine:

```bash
python3 sdk/python/examples/watcher.py --http 127.0.0.1:7600
skill-issue connect claude --user          # hooks + MCP tools for every project
```

```json
// ~/.skill-issue/config.json
{"advisors": {"watcher": {"url": "http://127.0.0.1:7600/mcp", "share": ["prompt", "context"],
                          "headers": {"Authorization": "Bearer ${WATCHER_TOKEN}"}}}}
```

The repo's `.skill-issue/config.json` is layered on top of the user config, and a repo
advisor with the same name replaces the user one. `skill-issue add --user` installs
packaged advisors at user level, with a lockfile in `~/.skill-issue/`.

**Consent** (`share`, per advisor):

| | |
|---|---|
| (default) | diffs of the agent's edits |
| `"prompt"` | the user's requests (`task_started`) and answers (`task_clarified`) |
| `"context"` | what the agent chooses to share or ask (`context_shared`, `consult`) |

## Monorepos and non-git workspaces

**Project root.** skill-issue looks for, in order: the git toplevel; the Perforce client
root (`p4 info`, given 2 seconds at most); the topmost folder containing `.skill-issue/`;
and finally the current directory.

**Per-package advisors.** Any directory can have its own `.skill-issue/`, created with
`skill-issue init services/billing`. Its config, `rules/` and `shifts/` apply only to
files under that directory, layered on the user and root configs.

Which advisors apply depends on **the file being edited**, not where the session
started. An advisor configured in several scopes still runs as a single process.
Package commands (`add`, `list`, `update`) act on the nearest `.skill-issue/` above
the current directory.

```
monorepo/
  .skill-issue/config.json                       # org-wide advisors
  services/billing/.skill-issue/config.json      # billing's own advisors
  services/billing/.skill-issue/shifts/http.md   # paths and canonical are relative to services/billing
```

**Concurrent sessions in one checkout.** Calls to the driving agent's tools are routed to
the exact session that made them. A PreToolUse hook on skill-issue's own tools records
each call's tool-use ID with its session, and the MCP server passes the same ID along.
This also covers sessions resumed with `--continue`, where Claude Code gives the MCP
server a new `CLAUDE_CODE_SESSION_ID` that its hooks never report. Without the hook,
skill-issue falls back to `CLAUDE_CODE_SESSION_ID`, then to the most recently active
session in the project. Projects connected before this change should re-run
`skill-issue connect claude` to add the hook.

**Files written by shell commands.** Agents often write files with `cat >`, `sed -i` or a script. In a git checkout,
skill-issue notices: after each shell command, and when the turn ends, it asks git what changed and has those files
reviewed like any other edit. `skill-issue audit edits` marks them `(shell)`. What it leaves out:

- what you had changed before your message, and commits that were fetched, checked out, merged or rebased;
- ignored files, lockfiles, minified and binary files, `.env*`, `*.pem` and `*.key`, and anything over 512 KB;
- commands that change more than 40 files at once, which is generated code. The log says when this happens.

If you edit a file while the agent is working, that change counts as the agent's. Where `git status` takes more than
two seconds, it checks only when the turn ends. Only the repo the session was opened in is watched.

**Known limitation without git:** files written by shell commands aren't noticed at all. Also, before the agent's first edit to a pre-existing file,
skill-issue has no baseline, so that first diff treats the whole file as new. For now,
edits through a git checkout give accurate diffs. Snapshotting files before each edit is
planned.

## Writing advisors in Python

Use the zero-dependency package (`sdk/python`):

```python
from skill_issue_advisor import Advisor, Advice

advisor = Advisor("my-watcher", events=["task_started", "file_changed", "consult"])

@advisor.review
def review(event):
    if event.type == "consult":
        return [Advice.answer("team", message="...")]
    return [Advice.violation("no-todo", evidence=l.text, message="TODO in new code")
            for l in event.added if "TODO" in l.text]

advisor.run()   # stdio; or advisor.run(http=("127.0.0.1", 7600))
```

Reviews run at the same time, on threads, so guard any state they share.

The official `mcp` SDK also works, in either version (`MCPServer` in 2.x, `FastMCP` in
1.x). Declare `type: Literal[...]` on your event model; skill-issue reads it from the
generated schema.

## Installing and updating advisors

Advisors are published like any MCP server, to the [MCP Registry](https://registry.modelcontextprotocol.io).
skill-issue installs them, pins exact versions in a lockfile you commit, and keeps them current:

```bash
skill-issue add io.github.acme/pattern-shift --share prompt --update minor
skill-issue list                 # what's pinned, and whether it's installed on this machine
skill-issue outdated             # current vs. allowed-by-policy vs. latest
skill-issue update               # move within each advisor's policy
skill-issue update --check       # CI: exits 1 when updates exist
skill-issue install              # teammates: install exactly what the lockfile says, then run `skill-issue trust`
```

- **Lockfile:** `.skill-issue/advisors.lock` holds the exact version, integrity hash and
  declared subscriptions of each advisor. Commit it, and everyone runs identical advisors.
  `install` needs only the lockfile and the package host. It never contacts the registry.
- **Update policies** (per advisor): `pin` (the default), `patch`, `minor`, `latest`.
- **Review gates:** an update that crosses a major version, or that **subscribes to new
  events** (for example, it starts asking for your prompts), is held until you re-run it
  with `--yes`.
- **Package types:** `.mcpb` bundles (a published SHA-256 is required), npm (installed
  with `--ignore-scripts`), and PyPI (through `uv`, or `python3 -m venv` as a fallback).
  OCI, NuGet and Cargo are not supported yet.
- **Picking up changes:** a running session switches to updated advisors the next time it
  handles an event. Nothing changes in the middle of an advisor call.
- **Other registries:** point at your company's internal registry with `--registry URL`,
  `"registry"` in config, or `SKILL_ISSUE_REGISTRY`. Any registry that implements the MCP
  Registry API works.

Keeping advisors current like Dependabot does, with a scheduled CI job:

```yaml
# .github/workflows/skill-issue-update.yml
on: { schedule: [{ cron: "0 9 * * 1" }], workflow_dispatch: {} }
jobs:
  update:
    runs-on: ubuntu-latest
    permissions: { contents: write, pull-requests: write }
    steps:
      - uses: actions/checkout@v4
      - run: go install github.com/Kizl/skill-issue/cmd/skill-issue@latest
      - run: skill-issue update        # within policy; review-gated changes are left for a human
      - uses: peter-evans/create-pull-request@v7
        with: { title: "Update skill-issue advisors", branch: skill-issue/update-advisors }
```

## Configuration: `.skill-issue/config.json` (optional)

```json
{
  "threshold": 0.7,
  "max_per_delivery": 5,
  "stop_wait_seconds": 90,
  "rules": { "dirs": [".skill-issue/rules", ".claude/skills"], "default_enforcement": "advisory" },
  "model": { "provider": "auto", "name": "claude-haiku-5-5" }
}
```

`provider: auto` calls the Anthropic API when `ANTHROPIC_API_KEY` or `ANTHROPIC_AUTH_TOKEN` is
set. It respects `ANTHROPIC_BASE_URL`, so the call goes through your gateway, and it tags
requests with `x-skill-issue-advisor`. Otherwise it runs Claude Code (`claude -p`) with your login, without
the tools, MCP servers and agent prompt that a review doesn't need.

### Models and cost

Each edit costs one model call per rule file that applies to it. To spend less, narrow a rule's `paths` first.

- `model.name` sets the model for every rule.
- `model:` in a rule file's frontmatter sets it for that rule. In a `SKILL.md` it's ignored, because there it's
  Claude Code's own setting.
- `model.command` runs something else instead of Claude Code, with the prompt on stdin. Put `{model}` where the
  model name goes; without it, rules that set `model:` report an error.

`skill-issue audit stats` shows what each rule has used, and `skill-issue eval` shows cost per review next to
accuracy, so you can compare models before switching. Cost is Claude Code's own figure, at API prices. Calls
made directly to the API or through your own command show `-` for cost.

## Commands

| | |
|---|---|
| `skill-issue connect claude [--user] [--remove] [dir]` | install or remove hooks (idempotent; leaves your other hooks alone) |
| `skill-issue init [dir]` | create `.skill-issue/rules/` with an example |
| `skill-issue trust [dir]` | see and approve what a repo's config wants to run or send |
| `skill-issue status` | findings and their states, per project and session |
| `skill-issue serve` | run the server in the foreground (normally started automatically) |

State lives in `~/.skill-issue/` (socket, lock, `skill-issue.log`). Override it with `SKILL_ISSUE_HOME`.

## License

[Apache-2.0](LICENSE).

## Status

v0.3-dev. Hook mode (Claude Code; Cursor reads the same hooks), macOS and Linux.
Includes the MCP advisor protocol (stdio and HTTP), advice kinds, task-start advice, the
driving agent's tools (`share_context`, `consult`), user-level advisors, Python
SDKs, `pattern-shift`, and advisor package management.
See [ARCHITECTURE.md](ARCHITECTURE.md) for the design and roadmap.
