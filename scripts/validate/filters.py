#!/usr/bin/env python3
"""Delivery filters, Stop behaviour, consent and fail-open, through the real binary and hook protocol.

No model calls: hooks are fed the payloads Claude Code sends. Runs over stdio and HTTP.
  python3 scripts/validate/filters.py --out /tmp/v
"""
import argparse, json, os, re, signal, socket, subprocess, sys, time
from pathlib import Path
from common import Box

CHAOS = Path(__file__).with_name("chaos_advisor.py")
results = []


def check(name, ok, detail=""):
    results.append(bool(ok))
    print(f"{'PASS' if ok else 'FAIL'}  {name}" + (f"  [{detail}]" if detail and not ok else ""), flush=True)


def rules_in(text):
    return re.findall(r"^- \[chaos/(\w+)\]", text, re.M)


def suite(out, http):
    b = Box(out)
    log = b.dir / "chaos.log"
    log.touch()
    env, svc = {"CHAOS_LOG": str(log)}, None
    adv = {"command": sys.executable, "args": [str(CHAOS)], "env": env}
    if http:
        with socket.socket() as s:
            s.bind(("127.0.0.1", 0))
            port = s.getsockname()[1]
        svc = subprocess.Popen([sys.executable, str(CHAOS), "--http", f"127.0.0.1:{port}"],
                               env=dict(os.environ, **env), stderr=subprocess.DEVNULL)
        adv = {"url": f"http://127.0.0.1:{port}/mcp"}
        time.sleep(1)
    tag = "http" if http else "stdio"
    b.write("base.py", "x = 0\n")
    b.connect({"rules": {"enabled": False}, "advisors": {"chaos": adv}})
    b.commit()
    c = lambda name, ok, d="": check(f"{tag}: {name}", ok, d)
    events = lambda: [json.loads(l) for l in log.read_text().splitlines()]
    try:
        def after(rel, text, sess):
            """Edit, let the review finish, and return what the next tool call tells the agent."""
            first, _, _ = b.edit(rel, text, sess)
            b.settle()
            return first + b.tool(sess)[0]

        c("a valid finding is delivered on the next tool call", rules_in(after("a.py", "a = 1  # EMIT ok\n", "ok")) == ["ok"])
        c("a finding the advisor isn't sure of is delivered: that's its call", rules_in(after("b.py", "b = 1  # EMIT lowconf\n", "low")) == ["lowconf"])
        c("a finding about a line that isn't in the file is not delivered", not after("c.py", "c = 1  # EMIT madeup\n", "mad"))
        c("a suggestion is delivered with what it points to, checked or not", "see: no/such/file.py" in after("d.py", "d = 1  # EMIT badref\n", "ref"))
        after("k.py", "old = 0\n", "old")
        told = after("k.py", "old = 0\nk = 1  # EMIT reqold\n", "old")
        stop = b.hook("stop", "old", stop_hook_active=False)[0]
        c("a required finding about a line the edit didn't add arrives as advice, and doesn't hold the agent",
          rules_in(told) == ["reqold"] and "(required)" not in told and not stop and "passed on as advice" in b.log(), f"{told[:120]} {stop[:80]}")

        got = rules_in(after("e.py", "e = 1  # EMIT twice\n", "dup"))
        again = after("e.py", "e = 1  # EMIT twice\nz = 2\ne = 1  # EMIT twice\n", "dup")  # same line added again
        c("a repeated finding is delivered once", got == ["twice"] and not again, f"{got} {again[:80]}")

        b.edit("f.py", "f = 1  # EMIT slow\n", "stale")
        b.write("f.py", "f = 2\n")
        b.settle()
        txt, st = b.tool("stale")[0], [f["state"] for f in b.findings("stale")]
        c("a line removed before delivery is marked stale, not delivered", not txt and st == ["stale"], f"{txt[:80]} {st}")

        first = rules_in(after("g.py", "".join(f"g{i} = 1  # EMIT adv\n" for i in range(6))
                               + "h1 = 1  # EMIT req\nh2 = 1  # EMIT req\n", "bud"))
        second = rules_in(b.tool("bud")[0])
        c("budget: 8 findings arrive as 5 then 3, required first despite lower confidence",
          first == ["req", "req", "adv", "adv", "adv"] and second == ["adv"] * 3, f"{first} {second}")

        after("i.py", "i = 1  # EMIT req\nj = 1  # EMIT adv\n", "stop")
        s1 = b.hook("stop", "stop", stop_hook_active=False)[0]
        s2 = b.hook("stop", "stop", stop_hook_active=True)[0]
        c("Stop re-raises an open required finding, not the advisory one", rules_in(s1) == ["req"], s1[:120])
        c("Stop does not loop when already continuing", not s2, s2[:120])
        said = b.decline("req", "fixed interval needed", "stop")
        s3 = b.hook("stop", "stop", stop_hook_active=False)[0]
        st = {f["rule"]: (f["state"], f.get("reason")) for f in b.findings("stop") if f["rule"] == "req"}
        c("declining over MCP settles it, with the reason kept and the code untouched", "Declined [chaos/req]" in said and not s3
          and st == {"req": ("declined", "fixed interval needed")} and "EMIT req\n" in (b.repo / "i.py").read_text(), f"{said} {s3[:120]} {st}")

        b.hook("user-prompt-submit", "priv", prompt="SECRET-PROMPT")
        b.settle()
        c("without consent the advisor never sees the prompt", "SECRET-PROMPT" not in log.read_text()
          and not any(e["type"] == "task_started" for e in events()))
        b.connect({"rules": {"enabled": False}, "advisors": {"chaos": dict(adv, share=["prompt"])}})
        b.hook("user-prompt-submit", "priv", prompt="SHARED-PROMPT")
        b.settle()
        c("with share: [prompt] it does", any(e["prompt"] == "SHARED-PROMPT" for e in events()))

        _, rc, dt = b.edit("k.py", "k = 1  # EMIT hang\n", "hang")
        c("a hanging advisor does not slow the tool call", rc == 0 and dt < 2, f"{dt:.1f}s")
        txt, rc, _ = b.edit("l.py", "l = 1  # EMIT raise\n", "err")
        b.settle()
        c("an advisor exception stays away from the agent", rc == 0 and not txt and not b.tool("err")[0]
          and "advisor bug" in b.log())
        if not http:
            txt, rc, _ = b.edit("m.py", "m = 1  # EMIT crash\n", "crash")
            b.settle()
            c("an advisor crash stays away from the agent", rc == 0 and not txt and not b.tool("crash")[0])
            c("the advisor is restarted for the next edit", rules_in(after("n.py", "n = 1  # EMIT ok\n", "crash")) == ["ok"],
              b.log()[-300:])
            pid = b.status()["pid"]
            os.kill(pid, signal.SIGKILL)
            time.sleep(0.5)
            got, rc, _ = b.edit("o.py", "o = 1  # EMIT ok\n", "kill")
            b.settle()
            got += b.tool("kill")[0]
            c("after SIGKILL the next hook restarts the server and advice flows", rc == 0 and b.status().get("pid") not in (None, pid)
              and rules_in(got) == ["ok"], got[:120])
        else:
            svc.kill(); svc.wait()
            txt, rc, _ = b.edit("m.py", "m = 1  # EMIT ok\n", "down")
            b.settle()
            c("an HTTP advisor going away stays away from the agent", rc == 0 and not txt and not b.tool("down")[0])
    finally:
        b.close()
        if svc:
            svc.kill()


def unavailable(out):
    b = Box(out)
    b.write("a.py", "a = 1\n")
    (b.dir / "file").write_text("")
    b.env["TWOCENTS_HOME"] = str(b.dir / "file")  # a file, so the server can never start
    for ev in ("user-prompt-submit", "pre-tool-use", "post-tool-use", "stop"):
        txt, rc, dt = b.hook(ev, tool_name="Write", tool_input={"file_path": str(b.repo / "a.py")}, prompt="hi")
        check(f"server cannot start: {ev} exits 0 and says nothing", rc == 0 and not txt and dt < 5, f"{rc} {txt[:80]} {dt:.1f}s")


if __name__ == "__main__":
    ap = argparse.ArgumentParser()
    ap.add_argument("--out", required=True)
    a = ap.parse_args()
    suite(a.out, http=False)
    suite(a.out, http=True)
    unavailable(a.out)
    print(f"{sum(results)}/{len(results)} passed")
    sys.exit(0 if all(results) else 1)
