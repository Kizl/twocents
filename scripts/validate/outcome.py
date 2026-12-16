#!/usr/bin/env python3
"""Advisors hear what came of their findings, end to end through the real server, hooks and decline tool.

    python3 scripts/validate/outcome.py --out DIR
"""
import argparse, json, sys, time
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
from common import Box, Checks

ADV = Path(__file__).resolve().parent / "outcome_advisor.py"


def outcomes(log, n, timeout=10):
    end = time.time() + timeout
    while time.time() < end:
        rows = [json.loads(l) for l in log.read_text().splitlines()] if log.exists() else []
        if len(rows) >= n:
            return rows
        time.sleep(0.1)
    return [json.loads(l) for l in log.read_text().splitlines()] if log.exists() else []


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--out", default="/tmp/twocents-outcome")
    out = ap.parse_args().out
    c = Checks()
    for share in (["context"], []):
        name = "shares context" if share else "no consent"
        b = Box(out)
        log = b.home / "outcomes.jsonl"
        b.write("a.py", "x = 0\n")
        b.commit()
        b.connect({"rules": {"enabled": False},
                   "advisors": {"listener": {"command": sys.executable, "args": [str(ADV)], "share": share,
                                             "env": {"OUTCOME_LOG": str(log)}}}})
        b.hook("user-prompt-submit", prompt="work on a.py")
        b.edit("a.py", "x = 0\nbad = 1\nbad_too = 2\n")
        b.settle()
        told, _, _ = b.tool()
        c(f"{name}: findings delivered", told.count("listener/bad") == 2, told)

        b.decline("bad", "kept on purpose: a fixture for the parser tests")
        rows = outcomes(log, 1)
        want = "kept on purpose: a fixture for the parser tests" if share else ""
        c(f"{name}: the advisor hears the decline" + (", with the reason" if share else ", without the reason"),
          rows[:1] and rows[0]["result"] == "declined" and rows[0]["reason"] == want and rows[0]["file"] == "a.py", rows)

        time.sleep(1)
        fixed, _, _ = b.edit("a.py", "x = 0\nbad = 1\n")  # the agent removes the other one
        rows = outcomes(log, 2)
        c(f"{name}: the advisor hears a fix", len(rows) == 2 and rows[1]["result"] == "fixed" and rows[1]["evidence"] == "bad_too = 2", rows)

        stop, _, _ = b.hook("stop-required", stop_hook_active=False)
        later, _, _ = b.tool()
        c(f"{name}: its reply arrives unasked, on the next tool call", "won't raise that again" in fixed, fixed)
        c(f"{name}: and only once", "won't raise" not in stop + later, stop + later)
        b.close()
    c.done()


if __name__ == "__main__":
    main()
