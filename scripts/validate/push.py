#!/usr/bin/env python3
"""Advisors that speak without being asked, end to end: a Python and a Go advisor, over stdio and over HTTP, through
the real server and hooks. Each says nothing when reviewing, then pushes advice DELAY seconds later.

    python3 scripts/validate/push.py --out DIR
"""
import argparse, os, socket, subprocess, sys, time
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
from common import BIN, ROOT, Box, Checks, sh

DELAY = 1.5
PY = Path(__file__).resolve().parent / "push_advisor.py"


def free_port():
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def wait_port(port, timeout=10):
    end = time.time() + timeout
    while time.time() < end:
        with socket.socket() as s:
            if s.connect_ex(("127.0.0.1", port)) == 0:
                return True
        time.sleep(0.1)
    return False


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--out", default="/tmp/twocents-push")
    out = ap.parse_args().out
    goadv = Path(out) / "pushadvisor"
    r = sh(["go", "build", "-o", goadv, "./testdata/pushadvisor"], ROOT)
    assert r.returncode == 0, r.stderr
    env = dict(os.environ, DELAY=str(DELAY))
    c = Checks()
    servers = []
    try:
        for lang, cmd in (("python", [sys.executable, str(PY)]), ("go", [str(goadv)])):
            for transport in ("stdio", "http"):
                name = f"{lang}/{transport}"
                if transport == "stdio":
                    adv = {"command": cmd[0], "args": cmd[1:], "env": {"DELAY": str(DELAY)}}
                else:
                    port = free_port()
                    arg = ["--http", f"127.0.0.1:{port}"] if lang == "python" else [f"127.0.0.1:{port}"]
                    servers.append(subprocess.Popen(cmd + arg, env=env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL))
                    assert wait_port(port), f"{name}: advisor never listened"
                    adv = {"url": f"http://127.0.0.1:{port}/mcp"}
                b = Box(out)
                b.write("a.py", "x = 0\n")
                b.commit()
                b.connect({"rules": {"enabled": False}, "stop_wait_seconds": 10,
                           "advisors": {"talker": dict(adv, wait_at_stop=True)}})
                b.hook("user-prompt-submit", prompt="work on a.py")

                # 1. It speaks later, on its own; the next tool call carries it.
                told, _, _ = b.edit("a.py", "x = 0\nfirst = 1\n")
                c(f"{name}: the review itself says nothing", "said later" not in told, told)
                time.sleep(DELAY + 1.5)
                later, _, _ = b.tool()
                c(f"{name}: advice sent unasked arrives with the next tool call",
                  "said later, unasked" in later and "a.py:2" in later and "offending: first = 1" in later, later or b.log()[-1500:])

                # 2. Stop waits for it while it says it's working (wait_at_stop).
                b.edit("a.py", "x = 0\nfirst = 1\nsecond = 2\n")
                stop, _, took = b.hook("stop-required", stop_hook_active=False)
                c(f"{name}: stop waits for a working advisor, then passes on what it said",
                  "offending: second = 2" in stop and took >= DELAY - 0.3, f"{took:.1f}s {stop[:300]}")

                stats = sh([BIN, "audit", "stats", "--by", "advisor"], b.repo, b.env).stdout
                row = next((l for l in stats.splitlines() if l.startswith("talker")), "")
                cols = row.split()
                c(f"{name}: audit counts it as unasked", len(cols) > 8 and cols[8] == "2", stats)
                b.close()
    finally:
        for p in servers:
            p.terminate()
    c.done()


if __name__ == "__main__":
    main()
