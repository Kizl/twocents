# Security model

**What twocents sees.** The hook payloads: tool names, file paths, session ids, your messages, and your answers when the agent asks you
something. It reads the files the agent edits. In a git checkout it also runs `git status` and reads the changed files it lists.

**Where data goes.** There is no telemetry. Code leaves your machine only through what you turn on:

- **The built-in rules reviewer** sends each diff, with your rules, to your model provider: the Anthropic API (or the gateway in
  `ANTHROPIC_BASE_URL`), Claude Code with your login, or the command you configured.
- **External advisors** get diffs, and your messages only if you share them (`"share": ["prompt"]`). What an advisor then does with them is up to it. Many call a
  model, and some search the web. HTTP advisors get all of it over the network.
- **Package commands** (`add`, `update`, `install`) contact the registry and the package host. They send no code.

**On your disk.** Every review is recorded in `~/.twocents/audit/`, readable only by you, for 90 days. That includes your code, and your messages if you share
them. See "Auditing your reviewers" in the README to turn it off. Each session's findings (the quoted lines of code,
the advice, and the agent's reasons for declining) are also kept in `~/.twocents/state/`, readable only by you, for 7
days after the session last changed, so they survive a server restart.

**Repos you don't trust.** A repo's own `.twocents/config.json` can't run programs, send data anywhere, change where packages come from or
read rules from outside the repo until you approve it with `twocents trust`, at a terminal. A change needs approval again. Some limits:

- Approval covers the command, not the contents of a script it runs. If the script is in the repo, a later change to it isn't
  noticed.
- A repo's rules apply without approval. They're text in a reviewer's prompt, and can only produce advice for the agent. A hostile
  repo could use them to give bad advice, as it could with its own `CLAUDE.md`.
- It stops a repo, not an agent: an agent that can already run any command as you can also edit `~/.twocents/`.

**Local access.** The server listens only on a unix socket with mode 0600 in `~/.twocents/`. When that path is too
long for a unix socket (a deep `TWOCENTS_HOME`), the socket goes in `/tmp/twocents-<uid>-<hash>/` instead, a
directory of mode 0700; the server and its clients refuse it unless it is yours and closed to other users.
No TCP port is opened.

**Advisor isolation.** Built-in advisors run in-process. External advisors run as
separate processes and can read anything the user can. Twocents controls what it *sends*
them, not what they can *access*. Only install advisors you trust.

**Advice sent unasked.** An advisor can send advice at any time, but only into sessions it has
been sent events from, and only through the same checks as a reply: a file outside the project
turns it into a plain note, and only a line the session just added can make it required. It is
delivered with the agent's next tool call or turn and never wakes an agent that has stopped.
`max_unprompted_per_turn` caps how much one advisor can send.

**Installing advisors.** Advisors run with your user's permissions and see your code, so
twocents takes these precautions:

- `.mcpb` bundles are refused unless they have a published SHA-256, and they are
  checked against it. Archive entries that would escape the install folder, and
  symlinks, are rejected.
- npm packages are installed with `--ignore-scripts`.
- Locked integrity is checked on every install.
- Updates that subscribe to new events, or cross a major version, need an explicit `--yes`.
- Sharing prompts is always your decision in `config.json`, and an update can never
  grant it.

**HTTP advisors.** An HTTP advisor receives your diffs, and whatever else you share, over
the network. Run it on localhost, or use HTTPS. Keep tokens in environment variables
(`"Authorization": "Bearer ${TOKEN}"`), not in committed config.

**The driving agent's tools.** `share_context` and `consult` send only what the agent
writes, and only to advisors you've given `"context"` consent. `reply` needs no consent: it sends the
agent's answer to one finding only to the advisor that raised it, under the session that finding belongs
to. The agent writes it for that advisor and is told to leave out the user's request and code, but nothing
enforces that: what it writes is its judgment, and every reply is kept in your local audit. `decline` tells the advisor that
raised the finding that it was declined, if it subscribes to `finding_outcome`. The agent's reason
goes with it only if you've given that advisor `"context"` consent; it is always kept in your local audit.

**Session changes.** `session_changed` needs no consent: it holds the session id, whether the session started,
resumed, was compacted or ended, and Claude Code's one-word reason (such as `clear` or `logout`). No request, code or
text from the agent goes with it.

**Failure behavior.** Every error path exits 0 and prints nothing, so a broken twocents
never blocks the agent.

Please report vulnerabilities privately via GitHub security advisories.
