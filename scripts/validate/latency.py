#!/usr/bin/env python3
"""Real Claude sessions: does steering arrive without making the agent wait? Costs model calls.

  passive   one edit, advisory rule: the turn ends at once, and Claude is woken if the review finds something
  clean     one edit that breaks no rule: the turn ends at once and nothing follows
  busy      several files in one turn: findings arrive while Claude is still working
  required  one edit, required rule: the turn is held until the review is in
  oneshot   `claude -p`, where nothing can wake Claude later: the turn is held
"""
import argparse, json, subprocess, threading, time
from datetime import datetime
from pathlib import Path
from common import BIN, TOOLS, Box, Checks

RULE = """---
paths: ["**/*.py"]
enforcement: %s
---
1. `injected-clock`: functions must not read the wall clock themselves (`time.time()`, `datetime.now()`).
   Take a `now` argument instead, e.g. `def age(created, now): return now - created`.
"""
ONE = "Write age.py with one function, age_days(created_ts), that returns how many whole days ago a unix timestamp was. No tests."
CLEAN = "Write add.py with one function, add(a, b), that returns the sum. No tests."
MANY = ("Create these five files one at a time, in this order, with a separate Write call for each: age.py with age_days(created_ts), whole days "
        "since a unix timestamp; slug.py with slugify(text); clamp.py with clamp(x, lo, hi); chunk.py with chunks(items, n); "
        "words.py with word_count(text). After each Write, run `python3 -m py_compile <file>` in Bash before the next. No tests.")


def session(out, prompt, enforcement, model, oneshot=False, quiet=25):
    """Runs one session the way the desktop app does: stdin stays open after Claude finishes a turn."""
    b = Box(out)
    b.write(".skill-issue/rules/clock.md", RULE % enforcement)
    b.write("README.md", "utils\n")
    b.commit()
    b.connect({})
    args = ["claude", "-p", "--model", model, "--permission-mode", "acceptEdits", "--allowedTools", TOOLS + ",Bash(python3:*)",
            "--output-format", "stream-json", "--verbose", "--strict-mcp-config"]
    args += [prompt] if oneshot else ["--input-format", "stream-json"]
    p = subprocess.Popen(args, cwd=b.repo, env=b.env, text=True, stdout=subprocess.PIPE,
                         stdin=subprocess.DEVNULL if oneshot else subprocess.PIPE)
    last = [time.time()]
    if not oneshot:
        p.stdin.write(json.dumps({"type": "user", "message": {"role": "user", "content": prompt}}) + "\n")
        p.stdin.flush()

        def close_when_quiet():
            done = False
            while p.poll() is None and not done:
                time.sleep(1)
                done = r["ends"] and time.time() - last[0] > quiet
            p.stdin.close()
    r = {"ends": [], "said": None}
    if not oneshot:
        threading.Thread(target=close_when_quiet, daemon=True).start()
    for line in p.stdout:
        last[0] = time.time()
        e = json.loads(line)
        if e["type"] == "assistant":
            r["said"] = last[0]  # the last thing it wrote before the turn ended
        elif e["type"] == "result":
            r["ends"].append((last[0], last[0] - r["said"]))
    b.settle()
    recs = [json.loads(l) for f in (b.home / "audit").glob("2*.jsonl") for l in f.read_text().splitlines()]
    at = lambda x: datetime.fromisoformat(x["time"]).timestamp()
    r["edits"] = [at(x) for x in recs if x["t"] == "event" and x["kind"] == "file_changed"]
    r["reviews"] = [x.get("ms", 0) / 1000 for x in recs if x["t"] == "review" and x.get("file")]
    r["told"] = [(x["via"], at(x)) for x in recs if x["t"] == "delivery"]
    r["outcomes"] = [x["outcome"] for x in recs if x["t"] == "outcome"]
    r["box"] = b.dir
    b.close()
    t0 = r["edits"][0] if r["edits"] else 0
    print(f"   first edit at 0s; told: {[(v, round(t - t0, 1)) for v, t in r['told']]}; turn ended: "
          f"{[(round(t - t0, 1), f'held {h:.1f}s') for t, h in r['ends']]}; reviews took {[round(x, 1) for x in r['reviews']]}; "
          f"{r['outcomes']}  {b.dir}", flush=True)
    return r


def main(a):
    check, run = Checks(), lambda *x, **k: session(a.out, *x, model=a.model, **k)
    via = lambda r: [v for v, _ in r["told"]]
    want = set(a.only.split(",")) if a.only else None
    for i in range(a.n):
        if not want or "passive" in want:
            r = run(ONE, "advisory")
            check("passive: Claude finishes without waiting for the review", r["told"] and r["ends"][0][0] < r["told"][0][1], r)
            check("passive: it is then woken, and fixes the line or says why not", via(r)[:1] == ["wake"] and set(r["outcomes"]) & {"fixed", "overridden"}, r)
        if not want or "clean" in want:
            r = run(CLEAN, "advisory")
            check("clean: one turn, nothing said", len(r["ends"]) == 1 and not r["told"], r)
        if not want or "busy" in want:
            r = run(MANY, "advisory")
            check("busy: told during the work, not after it", via(r)[:1] == ["tool"] and r["told"][0][1] < r["edits"][-1], r)
            check("busy: the line is fixed, or kept with a stated reason", set(r["outcomes"]) & {"fixed", "overridden"}, r)
        if not want or "required" in want:
            r = run(ONE, "required")
            check("required: Claude can't finish before the review is in", via(r)[:1] == ["stop"] and r["told"][0][1] < r["ends"][0][0]
                  and set(r["outcomes"]) & {"fixed", "overridden"}, r)
        if not want or "oneshot" in want:
            r = run(ONE, "advisory", oneshot=True)
            check("oneshot: the finding still arrives and is dealt with", r["told"] and set(r["outcomes"]) & {"fixed", "overridden"} and len(r["ends"]) == 1, r)
    check.done()


if __name__ == "__main__":
    ap = argparse.ArgumentParser()
    ap.add_argument("--out", required=True)
    ap.add_argument("--n", type=int, default=1)
    ap.add_argument("--only", help="comma-separated scenario names")
    ap.add_argument("--model", default="claude-sonnet-5-5")
    main(ap.parse_args())
