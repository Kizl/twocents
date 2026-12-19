# twocents

**One coding agent drives. Specialist advisor agents pair with it while it works.**

*Advisors give their two cents while your coding agent works. It decides what to do with them.*

![A real Claude Code session: advisors flag three issues, the agent fixes one and declines two with reasons, and the audit records the outcome.](docs/demo.gif)

<sub>A replay of a real session, about 30 seconds. [MP4](docs/demo.mp4) · rendered by
[`scripts/demo/render.py`](scripts/demo/render.py)</sub>

Twocents runs pluggable advisors next to your coding agent (Claude Code, Cursor, and
others over time). Advisors see what the agent is doing as it happens: the user's
request, each edit, and the end of each turn. They speak up only when they have
something concrete. Their advice reaches the agent when it's most useful: before it
writes code, on the next tool call, or when it tries to finish. The agent never has
to remember to ask.

Advisors are ordinary MCP servers, so anyone can write one in any language. Two ship
with twocents:

- **rules** (built in): enforces your markdown rules and existing `SKILL.md` files
  against every diff.
- **pattern-shift** (external, `cmd/twocents-pattern-shift`): knows which patterns the
  codebase is migrating away from. Existing code shows the old way, so agents copy it.
  This advisor tells them the direction of travel before they write a line.
  [See the A/B demo.](examples/pattern-shift-demo/README.md)

```
agent edits app.py ──▶ twocents (local server) ──▶ advisors review the diff in parallel
        │                                                   │
next tool call ◀── "[twocents] 1 issue: app.py:17 ..." ◀── findings that survive filtering
agent finishes first ◀── woken only if a review still running finds something
required rules       ◀── the agent waits for these, and must fix or decline what they find
```

## Why twocents

Skills have two problems when they're used as rules. First, they aren't applied
consistently: the agent decides whether to load a skill and how closely to follow it,
so the same guidance gets used on one change and forgotten on the next. Loading on
demand is a fair trade, since it keeps the agent's context small, but it means nothing
guarantees the check happens. Second, there's no feedback from real use. Evals can
test a skill offline, but nothing records whether it helped, was ignored, or got in
the way in an actual session, so improving it is guesswork. Software factories solved
both problems. Every change goes through the same checks, and the results are
recorded, so the checks can be improved over time.

I don't think those benefits should only exist in software factories. A lot of
tooling works better on your own machine, against your own checkout, inside the
session you're already driving, and some of it may always work better there.

Factories are also rigid. They usually build software as a graph or pipeline of
checks, and each step runs in its own separate context. I'm curious whether those
steps could do better in a shared workspace. In that setup, each advisor can keep its
own context and watch the work as it happens. Advisors help a principal agent that
is driving toward a goal while it works, instead of grading the result once it's done.

twocents is an experiment in that direction:

- **Advisors run on every edit,** not only when the agent remembers to call them.
- **Every finding's outcome is recorded:** fixed, declined with a reason, or left in
  place. That shows which advisors earn their place.
- **Advisors only send messages.** The principal agent stays in charge, and it can
  decline a finding, with its reason recorded.

### Rigid only where it fails

A skill is a prompt, not a workflow. The agent decides when to load it, which parts apply right now, what order to
do them in, and whether it's done. All of that happens in the same context as the task, the conversation and every
other instruction. When the output is wrong, there's nothing concrete to fix except the wording.

A factory gets that concreteness back by making every step explicit. A bad result points at the step that produced
it, and you fix that step. But the whole process becomes rigid, including the parts that were going fine. Usually I
only want to be strict about the one thing that keeps going wrong.

So twocents makes strictness a choice per concern, not per process. The agent stays free-form, and each concern sits
on whichever step its error rate calls for:

| Step | How | When it goes wrong, you fix |
|---|---|---|
| Instruction | a line in `CLAUDE.md`, or a skill | the wording, and hope it holds |
| Watched | an advisor, set up as advisory: code decides when it looks, not the agent | that advisor's rule or prompt, which has its own evals and audit |
| Must answer | an advisor with `enforcement: required`: the agent can't finish until the finding is fixed or declined with a reason | the rule, or the reason, which you can read in the audit |
| Gate | the turn can't end until the check passes, and declining isn't enough | *not built yet* |

Integration tests might need a gate, module boundaries might only need watching, and everything else can stay as an
instruction and keep its flexibility. From the second step up, a bad result points at one advisor's rule, its audit
trail and its debug output, not at the whole process.

### Why this keeps mattering

I think agents will keep benefiting from some workflows hardening into a known best way. Which workflows harden will
keep changing. A check exists because models keep making a certain mistake, and it can go once a newer model stops
making it. Meanwhile a new kind of work brings new mistakes, and checks form there instead. Some checks never go,
because they're about consistency, not ability: your house style, how you deploy, which pattern the codebase is moving
away from. A smarter model doesn't know your organization's decisions any better.

So the total amount of hardening may stay about the same while where it sits keeps moving. That means removing a check
has to be as easy as adding one, and has to be based on evidence. Otherwise you end up with a factory full of checks
that made sense two model generations ago. In twocents:

- **Moving a concern between steps is a config change,** whether it's getting stricter or looser.
- **`twocents audit stats --by advisor` shows whether a check still earns its place.** Findings that keep getting
  fixed mean it's still needed. A check that rarely finds anything, or gets declined for reasons you agree with, is
  ready to step down.
- **A check in its own advisor can be compared against no check.** When a new model comes out, run the same task with
  and without it and see whether the mistake still happens.

At the same time, models keep getting smarter and people use them for an ever wider range of work, and that needs a
general agent able to do whatever the task calls for, working locally in your own checkout. That's why twocents
attaches to the agent you already drive instead of replacing it with a pipeline. The agent keeps the open-ended work,
and the fixed parts get added, tightened, loosened and removed around it, one concern at a time.

Both kinds of work will continue, and the toolchain that improves both will be the most valuable. So a known best way
shouldn't have to be built twice, once as a pipeline step and once as an instruction for interactive sessions. In
twocents it's built once, as an advisor, and runs in both: in a session you're driving, and in a headless agent run as
one step of a pipeline (twocents works the same under `claude -p`, which is how its trials run). The same rule, the
same audit and the same evals apply wherever the work happens.

## Quick start (Claude Code / Cursor)

```bash
go install github.com/Kizl/twocents/cmd/twocents@latest
cd your-repo
twocents init              # creates .twocents/rules/example.md
twocents connect claude    # adds seven hook entries to .claude/settings.json
```

That's it. The server starts itself on the first hook call and exits when idle.
Existing skills in `.claude/skills/*/SKILL.md` are enforced too, with no changes.

`connect` also registers twocents's MCP tools in `.mcp.json`. Both files name plain
`twocents` when it's on your PATH, so you can commit them and they work for teammates who
have it installed. If it isn't on your PATH, they name the full path and `connect` says so.
`connect claude --user` sets it up for every project instead, in your own settings.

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

Each advisor decides what is worth saying, and you decide which advisors to keep: `twocents audit stats --by advisor`
shows how often each one spoke, and what came of it. twocents only checks what it alone can know:

- the line a finding quotes is **still in the file** at delivery time, so findings about code that's gone are dropped
- it hasn't already been delivered this session
- it fits the **attention budget**: at most 5 per tool call (`max_per_delivery`), required findings first
- a **required** finding, which keeps the agent from stopping, quotes a line the edit **added**. One that doesn't is passed on as advice

The built-in rules also pass on only findings that quote an added line, at a confidence of at least `rules.threshold` (0.7).

Messages explain themselves, so you don't need to change AGENTS.md or CLAUDE.md.

## When the agent waits

By default it doesn't. Reviews run in the background while the agent works:

| | What happens |
|---|---|
| The agent is still working | a finding arrives with its next tool call, as soon as that rule's check is done |
| The agent finished first | the turn ends at once. If a review then finds something, the agent is woken to deal with it; if not, nothing happens |
| You've already sent the next message | findings arrive with that message or the next tool call |
| A `required` rule applies to an edit | the agent can't finish until that review is in, for up to `stop_wait_seconds` |
| An advisor says it's still working | for one whose findings are `required`, the agent waits for it at Stop, for up to `stop_wait_seconds`. Others don't hold it up ([details](#speaking-without-being-asked)) |

So `enforcement: required` is also the choice between "check before you finish" and "steer me along the way".

After three wakes without a message from you, later findings wait for your next one, so an unattended agent
and a reviewer can't go back and forth forever. `claude -p "..."` exits when it's done and can't be woken, so
there the agent waits for every review. If you connected a repo before this behaviour existed, run
`twocents connect claude` again.

## Disagreeing is allowed, silently ignoring a finding is not

Each finding the agent is told about comes with an id. When the agent has a good reason not to
follow it (for example, the user explicitly asked for it), it leaves the code and says so over
MCP, not in a code comment:

```
decline(finding: "3f9a1c0e7b2d4a61", reason: "upstream rate limiter needs a fixed interval")
```

- **Advisory findings** are delivered once.
- **Required findings** are raised again when the agent tries to finish, until the line
  is fixed or the finding is declined. This happens once per stop, so it can't loop forever.

The code stays free of notes to the tooling. Every decline and its reason is in the audit
(`twocents audit show <id>`), where you can see which advisors are often turned down, and why.

**Advisors hear back.** An advisor that subscribes to `finding_outcome` is told what came of each
finding it raised: `fixed`, `declined`, `nearby` (the agent edited right next to it), `ignored`
(still there when the turn ended) or `reopened`. Only the advisor that raised it is told. The agent's reason for
declining is included only if you share `"context"` with that advisor. An advisor can use this to stop repeating
advice that was turned down, or to follow up. Anything it says in reply is passed on unasked: with the next
tool call or turn, never waking the agent.

**The agent can answer an advisor.** Every finding and note shows an id, and the agent's `reply` tool sends a
message about it to the advisor that raised it, and to no other. The advisor gets a `reply` event, under the session
the finding belongs to, and what it says back is returned to the agent as the tool result. The agent can explain a
choice the advisor misread, say it will do something differently, or ask what the advisor means. A reply needs no
consent setting: it is the agent's own short answer, written for that one advisor about its own advice, and the agent
is told to leave out your request and code. What goes to every advisor (plans, questions, decline reasons) still
needs `"context"`.

**Advisors hear about the session itself.** An advisor that subscribes to `session_changed` is told when the agent's
session starts (new, or after the user clears it), resumes, has its history compacted, or ends. It decides what to
remember or forget: a cleared session knows nothing said before, a resumed one knows everything, and after compaction
the agent may no longer have earlier advice in front of it. A new or resumed session is announced to every advisor
that subscribes; compaction and the end only to advisors already sent events from that session. The event carries no
content, so it needs no consent setting.

## Auditing your reviewers

Every review is recorded on your machine, so you can see what each reviewer did and whether it helped:

```bash
twocents audit                 # findings in this project, and what came of each
twocents audit show <id>       # the diff reviewed, the raw answer, what the agent was told, the change that followed
twocents audit edits           # every reviewed edit, including the ones nobody flagged (--debug: why advisors kept quiet)
twocents audit stats           # per rule file (or --by advisor): errors, speed, tokens, cost, unasked, dropped, fixed, declined, ignored
```

Add `--all` for every project, or filter with `--since 7d`, `--session` and `--rule`.

| Outcome | Meaning |
|---|---|
| `fixed` | the line is gone; linked to the edit that did it |
| `declined` | the agent turned it down with the `decline` tool; its reason is kept |
| `nearby` | the line is unchanged, but the agent edited right next to it. Judge this one yourself |
| `ignored` | the agent finished and the line is still there |
| `stale` | the line was gone before the agent was told, so it isn't credited to the reviewer |
| `delivered` | told, and the turn hasn't ended. Notes and answers stay here, as they have no line to check |

`fixed` means the line changed after the agent was told. It doesn't prove the advice was right, so
give your own verdict. Verdicts become eval cases:

```bash
twocents audit label <finding> right|wrong [note]
twocents audit miss <edit> <rule> "<line it should have flagged>"
twocents audit export > cases.jsonl
twocents eval cases.jsonl --n 5      # after editing a rule: what it catches, misses and wrongly flags
```

`eval` calls the model once per case per repeat, and exits 1 on any miss, false alarm or error. You can
also write cases by hand, one JSON object per line: `rule`, `file`, `diff`, `flag` (lines it must flag)
and `pass` (lines it must not, or `["*"]` for all others). It covers the built-in rules reviewer, not
external advisors.

Records are in `~/.twocents/audit/`, readable only by you. They contain your code, and your prompts if you
share those with an advisor. They're deleted after 90 days; verdicts are kept. To change that, set
`{"audit": {"keep_days": 30}}` or `{"audit": {"disabled": true}}` in `~/.twocents/config.json`. It takes
effect when the server next starts.

The server also keeps each session's open findings in `~/.twocents/state/`, readable only by you, so the agent can
still `reply` to or `decline` advice it was shown after the server restarts or exits when idle. A session's file is
deleted 7 days after it last changed; set `{"state": {"keep_days": 3}}` to change that.

## Opening a repo you don't trust

A repo can bring its own `.twocents/` folder, written by whoever wrote the repo. Its rules and limits apply straight away. Anything that
could run a program, send data somewhere or read files outside the repo is **ignored until you approve it**: `advisors`,
`model.command`, `model.base_url`, `registry`, and `rules.dirs` that point outside the repo. Claude Code shows you a message when that happens.

```bash
twocents trust            # shows exactly what this repo asks for, then asks you
```

It only takes an answer typed in a terminal, so the agent can't approve it in passing. You're asked again when those settings
or the pinned packages change. Advisors you add yourself with `twocents add` are approved already; teammates approve them once. Approvals are kept in
`~/.twocents/trust.json`. Your own `~/.twocents/config.json` never needs approval.

## Advice an agent can receive

An advisor sends very little: a `rule` name and its `text`, said in its own words (what is wrong,
what to do, where to look). If the advice is about one line, it also sends that line, quoted
exactly, as `evidence`, and can mark it `required`.

Twocents works out the rest:

| It is | When | What twocents does |
|---|---|---|
| an **issue** | it quotes a line of the edited file | watches the line: fixed, declined, or still there. A `required` issue is raised again at Stop, but only if the line was added by this edit |
| a **note** | anything else: a task is starting, a pointer to a canonical example, a migration in progress | delivered once, after issues |
| an **answer** | a note sent in reply to `consult` | returned as the tool result |

Twocents only gives structure to what code acts on, or what you count in the audit. Everything
else is text for the agent to read, and checking that a file or link mentioned in it is real is
the advisor's job.

## Adding advisors

In your own `~/.twocents/config.json`, or in the repo's `.twocents/config.json` followed by `twocents trust`:

```json
{
  "advisors": {
    "pattern-shift": { "command": "twocents-pattern-shift", "share": ["prompt"] },
    "my-advisor":    { "command": "node", "args": ["advisor.js"], "enforcement": "required" }
  }
}
```

- **What an advisor receives:** diffs by default. It gets the user's request (`task_started`), and what the user
  answers when the agent asks about it (`task_clarified`), only if you list `"prompt"` in `share`.
- **What it subscribes to:** the event types it declares in its `review` tool schema.
  There's no manifest.
- **Writing one in Go:** use `pkg/advisorsdk`. Any MCP SDK works for other languages.
- **Examples:** [specialists](https://github.com/Kizl/specialists) is a working set of
  advisors you can install or copy from: markdown rules plus multi-step Python agents,
  each built around one engineering principle. They're examples, not recommended defaults.

## The driving agent stays in charge

Advisors only send messages. twocents has no way for an advisor to change a file: all it accepts back is advice, and the driving
agent decides what to do with it. An external advisor is still a program running as you, so twocents can't stop one from
writing files by itself. Only install advisors you trust.

`twocents connect claude` also gives the agent five MCP tools:

- **`share_context(summary)`:** tells advisors what it's doing and why. Advisors use this
  to avoid false alarms and to give relevant guidance. When any advisor gets what's shared, twocents asks the agent
  at the start of each task to share its plan before it writes code.
- **`consult(question)`:** asks advisors a question, and their answers come back as the
  tool result.
- **`wait_for_advice()`:** waits for advisors still working on the session, and returns what they found. An advisor can
  ask the agent to use it, for example to hear about existing libraries before it builds its own. It waits at most
  `wait_for_advice_seconds` (120).
- **`reply(finding, message)`:** answers one advisor about one of its findings or notes, by id. Only that advisor hears
  it, and its answer comes back as the tool result.
- **`decline(finding, reason)`:** turns down a finding the agent won't fix, and says why.

Advice is input, not orders. The agent can decline any finding, giving its reason. The only
thing that can block the agent from finishing is a rule a human marked `required`, and then
only until it is fixed or declined.

## Watching every session from one advisor

Advisors can be configured per user, not just per repo, and can run as long-lived HTTP
services. One process then sees every Claude Code session on the machine:

```bash
python3 sdk/python/examples/watcher.py --http 127.0.0.1:7600
twocents connect claude --user          # hooks + MCP tools for every project
```

```json
// ~/.twocents/config.json
{"advisors": {"watcher": {"url": "http://127.0.0.1:7600/mcp", "share": ["prompt", "context"],
                          "headers": {"Authorization": "Bearer ${WATCHER_TOKEN}"}}}}
```

The repo's `.twocents/config.json` is layered on top of the user config, and a repo
advisor with the same name replaces the user one. `twocents add --user` installs
packaged advisors at user level, with a lockfile in `~/.twocents/`.

**Consent** (`share`, per advisor):

| | |
|---|---|
| (default) | diffs of the agent's edits |
| `"prompt"` | the user's requests (`task_started`) and answers (`task_clarified`) |
| `"context"` | what the agent chooses to share with or ask every advisor (`context_shared`, `consult`), and its reasons for declining (in `finding_outcome`) |

Replies (`reply`) need no setting: an advisor always gets the agent's answer to its own finding, and nothing else the
agent wrote. Neither does `session_changed`, which says only that a session started, resumed, was compacted or ended.

## Monorepos and non-git workspaces

**Project root.** twocents looks for, in order: the git toplevel; the Perforce client
root (`p4 info`, given 2 seconds at most); the topmost folder containing `.twocents/`;
and finally the current directory.

**Per-package advisors.** Any directory can have its own `.twocents/`, created with
`twocents init services/billing`. Its config, `rules/` and `shifts/` apply only to
files under that directory, layered on the user and root configs.

Which advisors apply depends on **the file being edited**, not where the session
started. An advisor configured in several scopes still runs as a single process.
Package commands (`add`, `list`, `update`) act on the nearest `.twocents/` above
the current directory.

```
monorepo/
  .twocents/config.json                       # org-wide advisors
  services/billing/.twocents/config.json      # billing's own advisors
  services/billing/.twocents/shifts/http.md   # paths and canonical are relative to services/billing
```

**Concurrent sessions in one checkout.** Calls to the driving agent's tools are routed to
the exact session that made them. A PreToolUse hook on twocents's own tools records
each call's tool-use ID with its session, and the MCP server passes the same ID along.
This also covers sessions resumed with `--continue`, where Claude Code gives the MCP
server a new `CLAUDE_CODE_SESSION_ID` that its hooks never report. Without the hook,
twocents falls back to `CLAUDE_CODE_SESSION_ID`, then to the most recently active
session in the project. Projects connected before this change should re-run
`twocents connect claude` to add the hook.

**Files written by shell commands.** Agents often write files with `cat >`, `sed -i` or a script. In a git checkout,
twocents notices: after each shell command, and when the turn ends, it asks git what changed and has those files
reviewed like any other edit. `twocents audit edits` marks them `(shell)`. What it leaves out:

- what you had changed before your message, and commits that were fetched, checked out, merged or rebased;
- ignored files, lockfiles, minified and binary files, `.env*`, `*.pem` and `*.key`, and anything over 512 KB;
- commands that change more than 40 files at once, which is generated code. The log says when this happens.

If you edit a file while the agent is working, that change counts as the agent's. Where `git status` takes more than
two seconds, it checks only when the turn ends. Only the repo the session was opened in is watched.

**Known limitation without git:** files written by shell commands aren't noticed at all. Also, before the agent's first edit to a pre-existing file,
twocents has no baseline, so that first diff treats the whole file as new. For now,
edits through a git checkout give accurate diffs. Snapshotting files before each edit is
planned.

## Writing advisors in Python

Use the zero-dependency package (`sdk/python`):

```python
from twocents_advisor import Advisor, Advice

advisor = Advisor("my-watcher", events=["task_started", "file_changed", "consult"])

@advisor.review
def review(event):
    if event.type == "consult":
        return [Advice.note("team", "...")]
    return [Advice.issue("no-todo", evidence=l.text, text="TODO in new code. Resolve it, or link a ticket.")
            for l in event.added if "TODO" in l.text]

advisor.run()   # stdio; or advisor.run(http=("127.0.0.1", 7600))
```

Reviews run at the same time, on threads, so guard any state they share.

### Debug mode, for developing advisors

A review that returns nothing looks the same in the audit whether the advisor checked and found nothing or never
looked. While you work on an advisor, turn on `"debug": true` in its entry in `~/.twocents/config.json`. twocents then
asks it to explain each review, and the advisor says why with `event.trace("skipped: not a git repo")` in Python,
or `advisorsdk.Trace(ctx, ...)` in Go. What it says goes only to the audit, never to the agent:

```bash
twocents audit edits --debug   # each edit, with what every advisor in debug mode said about it
twocents audit show <edit>     # the same, beside the diff
```

An advisor in debug mode that explains nothing is shown as `(it gave no reason)`. Leave debug off otherwise: it is
there to check an advisor's silences, not for everyday use.

### Speaking without being asked

An advisor doesn't have to answer within the review. It can return nothing, keep working, and say something
when it's ready: after reading more of the code, say, or once it has seen a few edits.

```python
@advisor.review
def review(event):
    def later():
        with advisor.working(event.session):     # the agent may wait for you at Stop while you work
            ...                                  # read code, call a model, take your time
            advisor.say(event.session, Advice.issue("dup", file="app/orders.py", evidence="def load_orders():",
                                                    text="load_orders() repeats app/io.py's read_all(). Use that."))
    threading.Thread(target=later, daemon=True).start()
    return []
```

In Go, take a `Speaker` from the review's context (`advisorsdk.SpeakerFrom(ctx)`) or from `Advisor.Start`, and call
`Say` and `Working`. Over MCP, it's two notifications: `notifications/twocents/advice` with `{session, advice}`,
and `notifications/twocents/status` with `{session, working}`.

- **Who it can speak to:** only sessions it has been sent events from. The advice goes through the same checks
  as any other: with `file` and `evidence` it's an issue about that line, and it's dropped if the line is gone.
- **When the agent hears it:** with its next tool call, within the attention budget. If the agent has already
  finished its turn, the advice waits for the next one. It never wakes the agent.
- **Stop:** while an advisor says it's working, the agent waits for it before finishing if its findings are
  `required`. Change that with `stop_waits_for` (`required`, `all` or `none`), or per advisor with `wait_at_stop`.
  Say you're done (or let the `with` block end) even when you have nothing to say.
- **How much:** there's no limit by default. `audit stats` shows what each advisor sent unasked (`UNASKED`), and
  `max_unprompted_per_turn` caps an advisor per request from the user.

For full advisors built on this SDK, see
[`prior-art`](https://github.com/Kizl/specialists/tree/main/agents/prior-art), which
sends notes, and [`review`](https://github.com/Kizl/specialists/tree/main/agents/review),
a multi-step agent that sends issues.

The official `mcp` SDK also works, in either version (`MCPServer` in 2.x, `FastMCP` in
1.x). Declare `type: Literal[...]` on your event model; twocents reads it from the
generated schema.

## Installing and updating advisors

Advisors are published like any MCP server, to the [MCP Registry](https://registry.modelcontextprotocol.io).
twocents installs them, pins exact versions in a lockfile you commit, and keeps them current:

```bash
twocents add io.github.acme/pattern-shift --share prompt --update minor
twocents list                 # what's pinned, and whether it's installed on this machine
twocents outdated             # current vs. allowed-by-policy vs. latest
twocents update               # move within each advisor's policy
twocents update --check       # CI: exits 1 when updates exist
twocents install              # teammates: install exactly what the lockfile says, then run `twocents trust`
```

- **Lockfile:** `.twocents/advisors.lock` holds the exact version, integrity hash and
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
  `"registry"` in config, or `TWOCENTS_REGISTRY`. Any registry that implements the MCP
  Registry API works.

Keeping advisors current like Dependabot does, with a scheduled CI job:

```yaml
# .github/workflows/twocents-update.yml
on: { schedule: [{ cron: "0 9 * * 1" }], workflow_dispatch: {} }
jobs:
  update:
    runs-on: ubuntu-latest
    permissions: { contents: write, pull-requests: write }
    steps:
      - uses: actions/checkout@v4
      - run: go install github.com/Kizl/twocents/cmd/twocents@latest
      - run: twocents update        # within policy; review-gated changes are left for a human
      - uses: peter-evans/create-pull-request@v7
        with: { title: "Update twocents advisors", branch: twocents/update-advisors }
```

## Configuration: `.twocents/config.json` (optional)

```json
{
  "max_per_delivery": 5,
  "stop_wait_seconds": 90,
  "rules": { "dirs": [".twocents/rules", ".claude/skills"], "default_enforcement": "advisory", "threshold": 0.7 },
  "model": { "provider": "auto", "name": "claude-haiku-5-5" }
}
```

Other settings, with their defaults. You'll rarely need them:

| Key | Default | What it does |
|---|---|---|
| `max_parallel` | 4 | advisor calls running at once, per project |
| `wait_for_advice_seconds` | 120 | the most the agent's `wait_for_advice` tool waits for advisors still working |
| `stop_waits_for` | `"required"` | which advisors that say they're still working the agent waits for at Stop: `required`, `all` or `none` |
| `advisors.<name>.wait_at_stop` | (from `stop_waits_for`) | `true` or `false` for this advisor |
| `advisors.<name>.max_unprompted_per_turn` | 0 (no limit) | most advice this advisor may send unasked, per request from you |
| `task_start_wait_ms` | 3000 | how long a new request waits for early advice before the agent starts |
| `consult_wait_ms` | 20000 | how long `consult` waits for answers |
| `max_diff_chars` | 20000 | longest diff sent to an advisor |
| `rules.max_rules_per_event` | 8 | most rule files reviewed for one edit |
| `model.timeout_seconds` | 120 | how long one model call may take |
| `audit.keep_days`, `audit.disabled` | 90, false | see [Auditing your reviewers](#auditing-your-reviewers) |

`provider: auto` calls the Anthropic API when `ANTHROPIC_API_KEY` or `ANTHROPIC_AUTH_TOKEN` is
set. It respects `ANTHROPIC_BASE_URL`, so the call goes through your gateway, and it tags
requests with `x-twocents-advisor`. Otherwise it runs Claude Code (`claude -p`) with your login, without
the tools, MCP servers and agent prompt that a review doesn't need.

### Models and cost

Each edit costs one model call per rule file that applies to it. To spend less, narrow a rule's `paths` first.

- `model.name` sets the model for every rule.
- `model:` in a rule file's frontmatter sets it for that rule. In a `SKILL.md` it's ignored, because there it's
  Claude Code's own setting.
- `model.command` runs something else instead of Claude Code, with the prompt on stdin. Put `{model}` where the
  model name goes; without it, rules that set `model:` report an error.

`twocents audit stats` shows what each rule has used, and `twocents eval` shows cost per review next to
accuracy, so you can compare models before switching. Cost is Claude Code's own figure, at API prices. Calls
made directly to the API or through your own command show `-` for cost.

## Commands

| | |
|---|---|
| `twocents connect claude [--user] [--remove] [dir]` | install or remove hooks (idempotent; leaves your other hooks alone) |
| `twocents init [dir]` | create `.twocents/rules/` with an example |
| `twocents trust [dir]` | see and approve what a repo's config wants to run or send |
| `twocents status` | findings and their states, per project and session |
| `twocents audit [list\|edits\|show\|stats\|label\|miss\|export]` | what advisors saw, said and changed ([details](#auditing-your-reviewers)) |
| `twocents eval <cases.jsonl> [--n N] [--rule NAME]` | replay labelled cases against the current rules |
| `twocents add`, `install`, `list`, `outdated`, `update`, `remove` | manage packaged advisors ([details](#installing-and-updating-advisors)) |
| `twocents serve` | run the server in the foreground (normally started automatically) |
| `twocents version` | print the version |

State lives in `~/.twocents/` (socket, lock, `twocents.log`). Override it with `TWOCENTS_HOME`.

## License

[Apache-2.0](LICENSE).

## Status

Early and experimental. 0.10.0 is the latest tagged release ([CHANGELOG.md](CHANGELOG.md)). Hook mode (Claude Code; Cursor reads
the same hooks), macOS and Linux. Includes the MCP advisor protocol (stdio and HTTP),
advisors that speak unasked and hear what came of their findings, task-start advice, the driving agent's tools
(`share_context`, `consult`, `wait_for_advice`, `reply`, `decline`), user-level advisors, the Python and Go SDKs, `pattern-shift`, advisor
package management, and the audit.
See [ARCHITECTURE.md](ARCHITECTURE.md) for the design and roadmap.
