"""Write a twocents advisor in Python with no dependencies.

    from twocents_advisor import Advisor, Advice

    advisor = Advisor("my-watcher", events=["task_started", "file_changed"])

    @advisor.review
    def review(event):
        if event.type == "file_changed":
            for line in event.added:
                if "TODO" in line.text:
                    return [Advice.issue("no-todo", evidence=line.text,
                                         text="TODO left in new code")]
        return []

    if __name__ == "__main__":
        advisor.run()          # stdio: twocents starts it per project
        # advisor.run(http=("127.0.0.1", 7600))  # one service for every session

An advisor can also speak without being asked. Keep working after a review returns, and send advice when it is
ready; twocents passes it on with the agent's next tool call or turn, and never wakes an agent that has stopped:

    with advisor.working(event.session):      # the agent may wait for you at Stop while you work
        ...
        advisor.say(event.session, Advice.issue("dup", file="app/x.py", evidence="def load():",
                                                text="load() repeats app/io.py's read_all()."))

An advisor is an MCP server with one tool, "review". This module speaks just
enough MCP (JSON-RPC over stdio, or streamable HTTP with JSON replies) to be
one. Advisors built with the official `mcp` SDK work too.

Reviews run at the same time, on threads: guard any state they share.
"""
from __future__ import annotations

import contextlib
import json
import queue
import sys
import threading
import uuid
from dataclasses import dataclass, field
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from typing import Callable, Iterable

__all__ = ["Advisor", "Advice", "Event", "AddedLine", "Outcome", "Reply", "Lifecycle"]
__version__ = "0.10.0"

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
class Outcome:
    """finding_outcome: what came of a finding you raised. Advice you return in reply is passed on unasked."""
    finding: str  # the id the agent was shown
    rule: str
    text: str
    result: str  # fixed, declined, nearby (edited next to it), ignored (still there at the end of the turn) or reopened
    evidence: str = ""
    reason: str = ""  # declined: the agent's reason, if the user shares "context" with you


@dataclass
class Reply:
    """reply: the driving agent answered one of your findings or notes. Advice you return is your answer, handed straight
    back to the agent. Sent only to you, under that finding's session. It needs no consent: the agent wrote it for you."""
    finding: str  # the id the agent was shown
    rule: str
    text: str  # what you said
    message: str  # what the agent said back
    evidence: str = ""  # the line it was about, for an issue


@dataclass
class Lifecycle:
    """session_changed: the driving agent's session started, resumed, was compacted or ended. Use it to decide what to keep
    or forget of the session; it carries no content and needs no consent. started and resumed go to every subscribed advisor,
    compacted and ended only to advisors that were sent events from the session.

    change: "started" (a new conversation; reason "clear" if the user cleared the last one), "resumed" (an earlier one is
    back, with what it knew), "compacted" (its history was summarized: what you told it earlier may be gone from it) or
    "ended" (it closed; it may still be resumed later). reason: the harness's own word, if it gave one."""
    change: str
    reason: str = ""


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
    outcome: Outcome | None = None  # finding_outcome only
    reply: Reply | None = None  # reply only
    lifecycle: Lifecycle | None = None  # session_changed only
    # debug: the user turned on debug mode for this advisor ("debug": true in its twocents config). See trace().
    debug: bool = False
    _trace: list = field(default_factory=list, repr=False, compare=False)

    def trace(self, text: str) -> None:
        """In debug mode, say why this review did what it did, above all why it said nothing ("skipped: not a git repo").
        For developing advisors: twocents keeps it in the audit (`twocents audit show`) and never shows it to the coding
        agent. Outside debug mode it does nothing. Only what is said before the review returns is kept."""
        if self.debug:
            self._trace.append(str(text))

    @classmethod
    def from_dict(cls, d: dict) -> "Event":
        added = [AddedLine(int(a.get("line", 0)), a.get("text", "")) for a in d.get("added") or []]
        o = d.get("outcome")
        outcome = Outcome(finding=o.get("finding", ""), rule=o.get("rule", ""), text=o.get("text", ""),
                          result=o.get("result", ""), evidence=o.get("evidence") or "",
                          reason=o.get("reason") or "") if isinstance(o, dict) else None
        r = d.get("reply")
        reply = Reply(finding=r.get("finding", ""), rule=r.get("rule", ""), text=r.get("text", ""),
                      message=r.get("message", ""), evidence=r.get("evidence") or "") if isinstance(r, dict) else None
        lc = d.get("lifecycle")
        lifecycle = Lifecycle(change=lc.get("change", ""), reason=lc.get("reason") or "") if isinstance(lc, dict) else None
        return cls(type=d.get("type", ""), project=d.get("project", ""), session=d.get("session", ""),
                   file=d.get("file") or "", diff=d.get("diff") or "", prompt=d.get("prompt") or "",
                   context=d.get("context") or "", question=d.get("question") or "", added=added, outcome=outcome, reply=reply,
                   lifecycle=lifecycle)


@dataclass
class Advice:
    """Something to tell the driving agent, in your own words: what is wrong, what to do, where to look.

    Quote a line of the edited file in `evidence` and it is an issue about that line: twocents watches whether it
    is fixed, and `enforcement="required"` keeps the agent from stopping until it is fixed or declined. Without
    `evidence` it is a note, delivered once. A note returned for a `consult` event is your answer."""
    rule: str
    text: str
    evidence: str = ""
    enforcement: str = ""
    file: str = ""  # with say(): the file `evidence` is in (in a review's reply it's the event's)

    @classmethod
    def issue(cls, rule, *, evidence, text, enforcement="", file=""):
        return cls(rule, text, evidence=evidence, enforcement=enforcement, file=file)

    @classmethod
    def note(cls, rule, text):
        return cls(rule, text)

    def to_dict(self) -> dict:
        return {k: v for k, v in self.__dict__.items() if v not in ("", None)}


class Advisor:
    def __init__(self, name: str, events: Iterable[str], version: str = "0.0.0", description: str = ""):
        self.name, self.version = name, version
        self.events = list(events)
        self.description = description or "twocents advisor: review an event from a coding agent session."
        self._review: Callable[[Event], Iterable] | None = None
        self._send = None  # how say() reaches twocents, once serving
        self._streams: dict[str, queue.Queue] = {}  # HTTP: by Mcp-Session-Id
        self._route: dict[str, str] = {}  # HTTP: agent session -> the Mcp-Session-Id its events came from
        self._http = False
        self._host: dict = {}  # stdio: what twocents said it supports when it connected
        self._hosts: dict[str, dict] = {}  # HTTP: the same, by Mcp-Session-Id
        self._lock = threading.Lock()

    def review(self, fn: Callable[[Event], Iterable]):
        self._review = fn
        return fn

    # --- speaking without being asked ------------------------------------------

    def supports(self, session: str, feature: str) -> bool:
        """Whether the twocents that sent this session's events said it supports feature: "advice", "status",
        "outcomes", "wait_for_advice" (the coding agent has a tool to wait for advisors still working), "reply" (the
        coding agent can answer one of your findings or notes, which reaches you as a reply event) or "lifecycle"
        (session_changed events are sent)."""
        with self._lock:
            caps = self._hosts.get(self._route.get(session, ""), {}) if self._http else self._host
        return isinstance(((caps.get("experimental") or {}).get("twocents") or {}).get(feature), dict)

    def can_say(self, session: str) -> bool:
        """Whether the twocents that sent this session's events takes advice sent unasked. An older one drops it:
        an advisor that would rather answer late than not at all can then do its work within the review."""
        return self.supports(session, "advice")

    def say(self, session: str, *advice: Advice) -> bool:
        """Send advice to a session you have had events from, whenever it's ready. Returns whether it could be sent."""
        if not advice or self._send is None:
            return False
        return self._send(session, "notifications/twocents/advice",
                          {"session": session, "advice": [a.to_dict() if isinstance(a, Advice) else dict(a) for a in advice]})

    def set_working(self, session: str, working: bool) -> bool:
        """Tell twocents whether you are still working on session. If the user lets you hold the agent, it waits
        for you at Stop (up to stop_wait_seconds) while you are."""
        if self._send is None:
            return False
        return self._send(session, "notifications/twocents/status", {"session": session, "working": bool(working)})

    @contextlib.contextmanager
    def working(self, session: str):
        """Mark session as being worked on for the duration of a with-block."""
        self.set_working(session, True)
        try:
            yield
        finally:
            self.set_working(session, False)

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
                self._host = params.get("capabilities") or {}
                result = {"protocolVersion": params.get("protocolVersion", "2025-06-18"),
                          "capabilities": {"tools": {}}, "serverInfo": {"name": self.name, "version": self.version}}
            elif method == "ping":
                result = {}
            elif method == "tools/list":
                result = {"tools": [{"name": "review", "description": self.description, "inputSchema": self._schema()}]}
            elif method == "tools/call" and params.get("name") == "review":
                if self._review is None:
                    raise RuntimeError("no @advisor.review function registered")
                args = params.get("arguments") or {}
                event = Event.from_dict(args.get("event") or {})
                event.debug = args.get("debug") is True
                try:
                    out = [a.to_dict() if isinstance(a, Advice) else dict(a) for a in (self._review(event) or [])]
                except Exception as e:  # report advisor bugs as tool errors, keep serving
                    result = {"isError": True, "content": [{"type": "text", "text": f"{type(e).__name__}: {e}"}]}
                else:
                    payload = {"advice": out}
                    if event.debug:
                        payload["debug"] = list(event._trace)
                    result = {"content": [{"type": "text", "text": json.dumps(payload)}], "structuredContent": payload}
            else:
                return {"jsonrpc": "2.0", "id": mid, "error": {"code": -32601, "message": f"method not found: {method}"}}
        except Exception as e:
            return {"jsonrpc": "2.0", "id": mid, "error": {"code": -32603, "message": str(e)}}
        return {"jsonrpc": "2.0", "id": mid, "result": result}

    def serve_stdio(self, stdin=None, stdout=None):
        stdin, stdout = stdin or sys.stdin, stdout or sys.stdout
        lock, calls = threading.Lock(), []

        def write(msg):
            with lock:
                stdout.write(json.dumps(msg) + "\n")
                stdout.flush()

        def send(_session, method, params):
            try:
                write({"jsonrpc": "2.0", "method": method, "params": params})
                return True
            except (OSError, ValueError):
                return False

        self._send = send

        def answer(msg):
            resp = self.handle(msg)
            if resp is not None:
                write(resp)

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
        self._http = True

        def send(session, method, params):
            with advisor._lock:
                q = advisor._streams.get(advisor._route.get(session, ""))
            if q is None:
                return False
            q.put(json.dumps({"jsonrpc": "2.0", "method": method, "params": params}))
            return True

        self._send = send

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, *args):
                pass

            def do_DELETE(self):
                with advisor._lock:
                    advisor._streams.pop(self.headers.get("mcp-session-id", ""), None)
                self.send_response(200)
                self.send_header("content-length", "0")
                self.end_headers()

            def do_GET(self):
                sid = self.headers.get("mcp-session-id", "")
                if self.path.split("?")[0] != path or not sid:
                    self.send_response(400)
                    self.send_header("content-length", "0")
                    self.end_headers()
                    return
                q: queue.Queue = queue.Queue()
                with advisor._lock:
                    advisor._streams[sid] = q
                self.send_response(200)
                self.send_header("content-type", "text/event-stream")
                self.send_header("cache-control", "no-cache")
                self.end_headers()
                try:
                    self.wfile.write(b": open\n\n")
                    self.wfile.flush()
                    while True:
                        try:
                            data = q.get(timeout=15)
                            self.wfile.write(f"data: {data}\n\n".encode())
                        except queue.Empty:
                            self.wfile.write(b": keepalive\n\n")
                        self.wfile.flush()
                except (BrokenPipeError, ConnectionResetError, OSError):
                    pass
                finally:
                    with advisor._lock:
                        if advisor._streams.get(sid) is q:
                            del advisor._streams[sid]
                    self.close_connection = True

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
                sid = self.headers.get("mcp-session-id", "")
                if sid and msg.get("method") == "tools/call":
                    session = (((msg.get("params") or {}).get("arguments") or {}).get("event") or {}).get("session")
                    if session:
                        with advisor._lock:
                            advisor._route[session] = sid
                resp = advisor.handle(msg)
                if resp is None:
                    self.send_response(202)
                    self.send_header("content-length", "0")
                    self.end_headers()
                    return
                body = json.dumps(resp).encode()
                self.send_response(200)
                self.send_header("content-type", "application/json")
                self.send_header("content-length", str(len(body)))
                if msg.get("method") == "initialize":
                    new = uuid.uuid4().hex
                    with advisor._lock:
                        advisor._hosts[new] = (msg.get("params") or {}).get("capabilities") or {}
                    self.send_header("mcp-session-id", new)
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
