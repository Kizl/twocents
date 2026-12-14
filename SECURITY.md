# Security model

**What skill-issue sees.** In hook mode, it sees the hook payloads (tool name, file path, session
id) and reads the files the agent edits in the project. In a git checkout it also runs `git status` and reads the changed files it lists. In proxy mode (v0.2), it will
see full model traffic, including auth headers. It forwards those headers unchanged and
never logs them.

**Where data goes.** Diffs are sent to the configured model provider. That's the Anthropic
API (through `ANTHROPIC_BASE_URL` / your gateway when set) or a local CLI command. Nothing
else leaves the machine. There is no telemetry.

**Local access.** The server listens only on a unix socket with mode 0600 in `~/.skill-issue/`.
No TCP port is opened in v0.1.

**Advisor isolation.** Built-in advisors run in-process. External advisors (v0.3) run as
separate processes and can read anything the user can. Skill Issue controls what it *sends*
them, not what they can *access*. Only install advisors you trust.

**Installing advisors.** Advisors run with your user's permissions and see your code, so
skill-issue takes these precautions:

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
writes, and only to advisors you've given `"context"` consent.

**Failure behavior.** Every error path exits 0 and prints nothing, so a broken skill-issue
never blocks the agent.

Please report vulnerabilities privately via GitHub security advisories.
