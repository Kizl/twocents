"""Shared helpers: isolated repos, isolated twocents servers, hook and Claude runs."""
import json, os, pty, signal, subprocess, tempfile, time, uuid
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
BIN = Path(os.environ.get("TWOCENTS_BIN", ROOT / "bin" / "twocents"))  # override to compare builds
SHIFT = ROOT / "bin" / "twocents-pattern-shift"
TOOLS = "Read,Edit,Write,Bash,mcp__twocents__consult,mcp__twocents__share_context,mcp__twocents__decline"


def sh(args, cwd, env=None, **kw):
    return subprocess.run([str(a) for a in args], cwd=cwd, env=env, capture_output=True, text=True, **kw)


class Box:
    """One throwaway repo plus its own twocents home (socket, server, log)."""

    project = "."  # where Claude Code was opened, relative to the repo

    def __init__(self, out):
        # Neutral random names: the path must not tell the agent what is being tested.
        self.dir = Path(out).resolve() / uuid.uuid4().hex[:6]
        self.repo, self.home = self.dir / "svc", self.dir / "h"
        self.repo.mkdir(parents=True)
        self.home.mkdir()
        assert len(str(self.home / "twocents.sock")) < 100, "unix socket path too long; use a shorter --out"
        self.env = dict(os.environ, TWOCENTS_HOME=str(self.home))
        self.env.pop("CLAUDECODE", None)

    def write(self, rel, text):
        p = self.repo / rel
        p.parent.mkdir(parents=True, exist_ok=True)
        p.write_text(text)

    def commit(self):
        for a in (["init", "-q"], ["add", "-A"],
                  ["-c", "user.name=dev", "-c", "user.email=dev@example.com", "commit", "-qm", "init"]):
            r = sh(["git", *a], self.repo)
            assert r.returncode == 0, r.stderr

    def trust(self, where="."):
        """Approve a config written by hand. It takes a terminal, so give it one."""
        main, side = pty.openpty()
        p = subprocess.Popen([str(BIN), "trust", str(self.repo / where)], cwd=self.repo, env=self.env, stdin=side,
                             stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
        os.write(main, b"y\n" * 5)
        out = p.communicate(timeout=20)[0]
        os.close(main), os.close(side)
        return out

    def connect(self, config):
        self.write(".twocents/config.json", json.dumps(config, indent=1))
        self.trust()
        r = sh([BIN, "connect", "claude", "."], self.repo, self.env)
        assert r.returncode == 0, r.stderr

    def claude(self, prompt, name, model, *extra, timeout=600):
        args = ["claude", "-p", prompt, "--model", model, "--permission-mode", "acceptEdits",
                "--allowedTools", TOOLS, "--output-format", "stream-json", "--verbose", "--strict-mcp-config", *extra]
        if (self.repo / ".mcp.json").exists():
            args += ["--mcp-config", ".mcp.json"]
        r = sh(args, self.repo, self.env, stdin=subprocess.DEVNULL, timeout=timeout)
        (self.dir / f"{name}.jsonl").write_text(r.stdout)
        ev = [json.loads(l) for l in r.stdout.splitlines() if l.startswith("{")]
        res = next((e for e in ev if e.get("type") == "result"), {})
        return ev, res

    def hook(self, event, session="s1", cwd=".", **payload):
        t = time.time()
        body = dict(session_id=session, cwd=str(self.repo / cwd), **payload)
        r = sh([BIN, "hook", "claude", event], self.repo, dict(self.env, CLAUDE_PROJECT_DIR=str(self.repo / self.project)),
               input=json.dumps(body), timeout=130)
        out = r.stdout.strip()
        if out.startswith("{"):
            out = json.loads(out).get("reason", "")
        return out, r.returncode, time.time() - t

    def edit(self, rel, text, session="s1", cwd="."):
        self.write(rel, text)
        return self.hook("post-tool-use", session, cwd, tool_name="Write", tool_input={"file_path": str(self.repo / rel)})

    def tool(self, session="s1"):
        return self.hook("post-tool-use", session, tool_name="Read", tool_input={})

    def mcp(self, tool, session="s1", **arguments):
        """Call one of the agent's MCP tools through `twocents mcp`, as the agent would; returns its text."""
        msgs = [{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {"protocolVersion": "2025-06-18"}},
                {"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": {"name": tool, "arguments": arguments}}]
        r = sh([BIN, "mcp"], self.repo, dict(self.env, CLAUDE_PROJECT_DIR=str(self.repo / self.project), CLAUDE_CODE_SESSION_ID=session),
               input="".join(json.dumps(m) + "\n" for m in msgs), timeout=60)
        res = next(m for m in map(json.loads, r.stdout.splitlines()) if m.get("id") == 2)["result"]
        return res["content"][0]["text"]

    def decline(self, rule, reason, session="s1"):
        """Decline the open finding for rule, by the id the agent was shown."""
        f = next(f for f in self.findings(session) if rule in (f["rule"], f["rule"].split("/")[-1]) and f["state"] == "delivered")
        return self.mcp("decline", session, finding=f["id"], reason=reason)

    def status(self):
        r = sh([BIN, "status"], self.repo, self.env)
        try:
            return json.loads(r.stdout)
        except ValueError:
            return {}

    def findings(self, session=None):
        out = []
        for ss in (self.status().get("projects") or {}).values():
            for sid, fs in ss.items():
                if session in (None, sid):
                    out += fs
        return out

    def settle(self, timeout=120):
        end = time.time() + timeout
        while time.time() < end and self.status().get("inflight"):
            time.sleep(0.1)

    def log(self):
        p = self.home / "twocents.log"
        return p.read_text() if p.exists() else ""

    def close(self):
        """Stop only the server this box started."""
        pid = self.status().get("pid")
        if pid:
            os.kill(pid, signal.SIGTERM)


def tool_uses(events):
    for e in events:
        if e.get("type") == "assistant":
            for c in e["message"].get("content", []):
                if c.get("type") == "tool_use":
                    yield c["name"], c["input"]


class Checks:
    def __init__(self):
        self.results = []

    def __call__(self, name, ok, detail=""):
        self.results.append(bool(ok))
        print(f"{'PASS' if ok else 'FAIL'}  {name}" + (f"  [{detail}]" if not ok else ""), flush=True)

    def done(self):
        print(f"{sum(self.results)}/{len(self.results)} passed")
        raise SystemExit(0 if all(self.results) else 1)
