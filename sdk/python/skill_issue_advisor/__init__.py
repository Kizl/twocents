"""Write a skill-issue advisor in Python with no dependencies.

    from skill_issue_advisor import Advisor, Advice

    advisor = Advisor("my-watcher", events=["task_started", "file_changed"])

    @advisor.review
    def review(event):
        if event.type == "file_changed":
            for line in event.added:
                if "TODO" in line.text:
                    return [Advice.violation("no-todo", evidence=line.text,
                                             message="TODO left in new code")]
        return []

    if __name__ == "__main__":
        advisor.run()          # stdio: skill-issue starts it per project
        # advisor.run(http=("127.0.0.1", 7600))  # one service for every session

An advisor is an MCP server with one tool, "review". This module speaks just
enough MCP (JSON-RPC over stdio, or streamable HTTP with JSON replies) to be
one. Advisors built with the official `mcp` SDK work too.

Reviews run at the same time, on threads: guard any state they share.
"""
from __future__ import annotations

import json
import sys
import threading
import uuid
from dataclasses import dataclass, field
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from typing import Callable, Iterable

__all__ = ["Advisor", "Advice", "Event", "AddedLine"]
__version__ = "0.3.0"

TASK_STARTED = "task_started"
TASK_CLARIFIED = "task_clarified"
FILE_CHANGED = "file_changed"
CONTEXT_SHARED = "context_shared"
CONSULT = "consult"


@dataclass
class AddedLine:
    line: int
    text: str


@dataclass
class Event:
    type: str
    project: str = ""
    session: str = ""
    file: str = ""
    diff: str = ""
    prompt: str = ""    # task_started: the request; task_clarified: what the user answered when asked about it (both only if the user shares prompts)
    context: str = ""   # context_shared: what the driving agent chose to tell advisors
    question: str = ""  # consult: what the driving agent asked
    added: list[AddedLine] = field(default_factory=list)

    @classmethod
    def from_dict(cls, d: dict) -> "Event":
        added = [AddedLine(int(a.get("line", 0)), a.get("text", "")) for a in d.get("added") or []]
        return cls(type=d.get("type", ""), project=d.get("project", ""), session=d.get("session", ""),
                   file=d.get("file") or "", diff=d.get("diff") or "", prompt=d.get("prompt") or "",
                   context=d.get("context") or "", question=d.get("question") or "", added=added)


@dataclass
class Advice:
    kind: str                 # violation | suggestion | context | guidance | answer
    rule: str
    message: str
    evidence: str = ""        # violation: an added line, copied exactly
    ref: str = ""             # suggestion/context: a repo-relative file that exists, or an https link
    fix: str = ""
    confidence: float = 0.9
    enforcement: str = ""     # "required" or "advisory" (violations only)

    @classmethod
    def violation(cls, rule, *, evidence, message, fix="", confidence=0.9, enforcement=""):
        return cls("violation", rule, message, evidence=evidence, fix=fix, confidence=confidence, enforcement=enforcement)

    @classmethod
    def suggestion(cls, rule, *, ref, message, fix="", confidence=0.9):
        return cls("suggestion", rule, message, ref=ref, fix=fix, confidence=confidence)

    @classmethod
    def context(cls, rule, *, ref, message, confidence=0.9):
        return cls("context", rule, message, ref=ref, confidence=confidence)

    @classmethod
    def guidance(cls, rule, *, message, fix, confidence=0.9):
        """How to approach a task, when there is no file to point to yet. `fix` must say what to do."""
        return cls("guidance", rule, message, fix=fix, confidence=confidence)

    @classmethod
    def answer(cls, rule, *, message, ref="", confidence=0.9):
        """A reply to the driving agent's `consult` question."""
        return cls("answer", rule, message, ref=ref, confidence=confidence)

    def to_dict(self) -> dict:
        return {k: v for k, v in self.__dict__.items() if v not in ("", None)}


class Advisor:
    def __init__(self, name: str, events: Iterable[str], version: str = "0.0.0", description: str = ""):
        self.name, self.version = name, version
        self.events = list(events)
        self.description = description or "skill-issue advisor: review an event from a coding agent session."
        self._review: Callable[[Event], Iterable] | None = None

    def review(self, fn: Callable[[Event], Iterable]):
        self._review = fn
        return fn

    # --- MCP ----------------------------------------------------------------

    def _schema(self) -> dict:
        return {"type": "object", "required": ["event"], "properties": {"event": {
            "type": "object", "required": ["type", "project"],
            "properties": {"type": {"type": "string", "enum": self.events}, "project": {"type": "string"},
                           "session": {"type": "string"}, "file": {"type": "string"}, "diff": {"type": "string"},
                           "prompt": {"type": "string"}, "context": {"type": "string"},
                           "question": {"type": "string"}, "added": {"type": "array"}}}}}

    def handle(self, msg: dict) -> dict | None:
        """Handle one JSON-RPC message; returns the response, or None for notifications."""
        if "id" not in msg:
            return None
        mid, method, params = msg["id"], msg.get("method"), msg.get("params") or {}
        try:
            if method == "initialize":
                result = {"protocolVersion": params.get("protocolVersion", "2025-06-18"),
                          "capabilities": {"tools": {}}, "serverInfo": {"name": self.name, "version": self.version}}
            elif method == "ping":
                result = {}
            elif method == "tools/list":
                result = {"tools": [{"name": "review", "description": self.description, "inputSchema": self._schema()}]}
            elif method == "tools/call" and params.get("name") == "review":
                if self._review is None:
                    raise RuntimeError("no @advisor.review function registered")
                event = Event.from_dict((params.get("arguments") or {}).get("event") or {})
                try:
                    out = [a.to_dict() if isinstance(a, Advice) else dict(a) for a in (self._review(event) or [])]
                except Exception as e:  # report advisor bugs as tool errors, keep serving
                    result = {"isError": True, "content": [{"type": "text", "text": f"{type(e).__name__}: {e}"}]}
                else:
                    payload = {"advice": out}
                    result = {"content": [{"type": "text", "text": json.dumps(payload)}], "structuredContent": payload}
            else:
                return {"jsonrpc": "2.0", "id": mid, "error": {"code": -32601, "message": f"method not found: {method}"}}
        except Exception as e:
            return {"jsonrpc": "2.0", "id": mid, "error": {"code": -32603, "message": str(e)}}
        return {"jsonrpc": "2.0", "id": mid, "result": result}

    def serve_stdio(self, stdin=None, stdout=None):
        stdin, stdout = stdin or sys.stdin, stdout or sys.stdout
        lock, calls = threading.Lock(), []

        def answer(msg):
            resp = self.handle(msg)
            if resp is not None:
                with lock:
                    stdout.write(json.dumps(resp) + "\n")
                    stdout.flush()

        for line in stdin:
            line = line.strip()
            if not line:
                continue
            try:
                msg = json.loads(line)
            except json.JSONDecodeError:
                continue
            if msg.get("method") == "tools/call":
                # Reviews run at once, as they do over HTTP, so a slow one doesn't hold up other sessions.
                calls = [t for t in calls if t.is_alive()]
                calls.append(threading.Thread(target=answer, args=(msg,), daemon=True))
                calls[-1].start()
            else:
                answer(msg)
        for t in calls:
            t.join()

    def serve_http(self, host: str = "127.0.0.1", port: int = 7600, path: str = "/mcp"):
        advisor = self

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, *args):
                pass

            def do_DELETE(self):
                self.send_response(200)
                self.end_headers()

            def do_POST(self):
                if self.path.split("?")[0] != path:
                    self.send_response(404)
                    self.end_headers()
                    return
                n = int(self.headers.get("content-length") or 0)
                try:
                    msg = json.loads(self.rfile.read(n))
                except json.JSONDecodeError:
                    self.send_response(400)
                    self.end_headers()
                    return
                resp = advisor.handle(msg)
                if resp is None:
                    self.send_response(202)
                    self.end_headers()
                    return
                body = json.dumps(resp).encode()
                self.send_response(200)
                self.send_header("content-type", "application/json")
                self.send_header("content-length", str(len(body)))
                if msg.get("method") == "initialize":
                    self.send_header("mcp-session-id", uuid.uuid4().hex)
                self.end_headers()
                self.wfile.write(body)

        server = ThreadingHTTPServer((host, port), Handler)
        print(f"{self.name}: serving on http://{host}:{port}{path}", file=sys.stderr, flush=True)
        server.serve_forever()

    def run(self, http: tuple[str, int] | None = None):
        """Serve on stdio, or over HTTP if http=(host, port) or --http HOST:PORT is passed."""
        if http is None and "--http" in sys.argv:
            host, _, port = sys.argv[sys.argv.index("--http") + 1].rpartition(":")
            http = (host or "127.0.0.1", int(port))
        if http:
            self.serve_http(*http)
        else:
            self.serve_stdio()
