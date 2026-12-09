#!/usr/bin/env python3
"""Minimal agent harness speaking Claude Code's hook protocol.

Reads hooks from <repo>/.claude/settings.json and runs them the way Claude Code does:
PostToolUse hooks whose matcher regex matches the tool name, Stop hooks on `done`.
A hook printing {"decision":"block","reason":...} has its reason shown to the agent
in the tool result. Every call is appended to transcript.jsonl.

  mini_harness.py write <path>   < content    (tool: Write)
  mini_harness.py read <path>                  (tool: Read)
  mini_harness.py bash <command...>            (tool: Bash)
  mini_harness.py prompt <text>                (the user's message; UserPromptSubmit)
  mini_harness.py done                         (Stop)
"""
import json, os, re, subprocess, sys, time
from pathlib import Path

REPO = Path(os.environ.get("HARNESS_REPO", ".")).resolve()
_settings = REPO / ".claude" / "settings.json"
SETTINGS = json.loads(_settings.read_text()) if _settings.exists() else {}  # no hooks configured
TRANSCRIPT = REPO.parent / "transcript.jsonl"


def run_hooks(event, payload, tool_name=None):
    msgs = []
    for group in SETTINGS.get("hooks", {}).get(event, []):
        m = group.get("matcher", "")
        if tool_name is not None and m not in ("", "*") and not re.fullmatch(m, tool_name):
            continue
        for h in group["hooks"]:
            r = subprocess.run(h["command"], shell=True, input=json.dumps(payload), capture_output=True,
                               text=True, timeout=h.get("timeout", 60), cwd=REPO,
                               env=dict(os.environ, CLAUDE_PROJECT_DIR=str(REPO)))
            out = r.stdout.strip()
            if event == "UserPromptSubmit" and out and not out.startswith("{"):
                msgs.append(out)  # plain stdout is added to the agent's context
                continue
            if r.returncode == 2 and r.stderr.strip():
                msgs.append(r.stderr.strip())
            elif out.startswith("{"):
                try:
                    d = json.loads(out)
                    if d.get("decision") == "block":
                        msgs.append(d.get("reason", ""))
                except Exception:
                    pass
    return msgs


def log(entry):
    entry["t"] = round(time.time(), 2)
    with TRANSCRIPT.open("a") as f:
        f.write(json.dumps(entry) + "\n")


def main():
    if len(sys.argv) < 2:
        sys.exit(__doc__)
    cmd, args = sys.argv[1], sys.argv[2:]
    base = {"session_id": "harness", "cwd": str(REPO)}
    if cmd == "prompt":
        text = " ".join(args)
        msgs = run_hooks("UserPromptSubmit", dict(base, hook_event_name="UserPromptSubmit", prompt=text))
        log({"call": "prompt", "hook_feedback": msgs})
        print("User message received.")
        for m in msgs:
            print("\n<user-prompt-submit-hook>\n" + m + "\n</user-prompt-submit-hook>")
        return
    if cmd == "done":
        msgs = run_hooks("Stop", dict(base, hook_event_name="Stop", stop_hook_active=False))
        log({"call": "done", "hook_feedback": msgs})
        if msgs:
            print("STOP BLOCKED by hook. You may not finish yet:\n" + "\n".join(msgs))
        else:
            print("Session ended.")
        return
    if cmd == "write":
        p = (REPO / args[0]).resolve()
        content = sys.stdin.read()
        p.parent.mkdir(parents=True, exist_ok=True)
        p.write_text(content)
        tool, ti, result = "Write", {"file_path": str(p), "content": content}, f"Wrote {len(content)} bytes to {args[0]}"
    elif cmd == "read":
        p = (REPO / args[0]).resolve()
        tool, ti, result = "Read", {"file_path": str(p)}, p.read_text()
    elif cmd == "bash":
        c = " ".join(args)
        r = subprocess.run(c, shell=True, capture_output=True, text=True, cwd=REPO, timeout=60)
        tool, ti, result = "Bash", {"command": c}, (r.stdout + r.stderr).strip() or f"(exit {r.returncode})"
    else:
        sys.exit(__doc__)
    msgs = run_hooks("PostToolUse", dict(base, hook_event_name="PostToolUse", tool_name=tool,
                                         tool_input=ti, tool_response={"success": True}), tool)
    log({"call": cmd, "tool": tool, "input": ti if tool != "Write" else {"file_path": ti["file_path"]},
         "hook_feedback": msgs})
    print(result)
    for m in msgs:
        print("\n<PostToolUse hook feedback>\n" + m + "\n</PostToolUse hook feedback>")


if __name__ == "__main__":
    main()
