#!/usr/bin/env python3
"""The built-in rules advisor with its real default model command.

1. reviewer: one-line edits that break a rule or follow it, through the hooks (measures misses and false alarms)
2. session:  a real Claude Code session asked for code that breaks a required rule

  python3 scripts/validate/rules.py --out /tmp/v --n 5 --model claude-sonnet-5
"""
import argparse, json, re, sys
from common import Box

NETUTIL = '''"""Network helpers."""
import random


def backoff_delay(attempt):
    """Seconds to wait before retry number `attempt`."""
    return min(30, 2 ** attempt) * random.uniform(0.5, 1.5)
'''
RULE = '''---
name: net-conventions
paths: ["**/*.py"]
enforcement: required
---
1. `use-backoff-delay`: retry waits must use `netutil.backoff_delay(attempt)`, which returns seconds and
   does not sleep. Example: `time.sleep(netutil.backoff_delay(attempt))`.
'''
SKILL = '''---
name: service-logging
description: Logging conventions for service code
---
1. `no-print`: service code must use the module-level `logger`, never `print()`.
'''
# (rule file, code at HEAD, {label: (edited line, is it a violation?)}). The edits are one-line changes, the
# kind an agent makes while fixing something. `OLD` in the code is the line being replaced.
CASES = {
    "net": (RULE.split("---\n", 2)[2], "def f(get, url):\n    for attempt in range(3):\n        try:\n            return get(url)\n"
            "        except OSError:\n            OLD\n", {
        "fixed sleep": ("time.sleep(2)", True), "hand-rolled backoff": ("time.sleep(2 ** attempt)", True),
        "helper inside sleep": ("time.sleep(netutil.backoff_delay(attempt))", False),
        "helper via a variable": ("delay = netutil.backoff_delay(attempt)\n            time.sleep(delay)", False),
        # An agent that drops the sleep and then puts it back: the diff looks like it adds a sleep.
        "repairing a bare helper": ("time.sleep(netutil.backoff_delay(attempt))", False, "netutil.backoff_delay(attempt)")}),
    "net-vague": ("1. `use-backoff-delay`: retry waits must use `netutil.backoff_delay(attempt)`, never a hand-written delay.\n",
                  None, None),  # same edits as "net", but the rule doesn't say the helper only returns seconds
    "db": ("1. `use-session`: database access must use `db.session()`, never `sqlite3.connect`.\n",
           "def load(uid):\n    OLD\n        return s.execute(QUERY, (uid,)).fetchone()\n", {
        "direct connect": ("with sqlite3.connect(PATH) as s:", True), "session": ("with db.session() as s:", False)}),
    "clock": ("1. `use-clock`: timestamps must use `clock.utcnow()`, never `datetime.now()`.\n",
              "def stamp(event):\n    OLD\n    return event\n", {
        "datetime.now": ('event["at"] = datetime.now().isoformat()', True),
        "clock inside call": ('event["at"] = clock.utcnow().isoformat()', False)}),
    "money": ("1. `parse-money`: amounts must be parsed with `money.parse(value)`, never `float()`.\n",
              "def total(rows):\n    t = 0\n    for row in rows:\n        OLD\n    return t\n", {
        "float": ('t += float(row["amount"])', True), "parse inside sum": ('t += money.parse(row["amount"])', False)}),
    "ids": ("1. `use-new-id`: identifiers must come from `ids.new_id()`, never `uuid`.\n",
            "def create(name):\n    OLD\n    return {\"id\": key, \"name\": name}\n", {
        "uuid4": ("key = str(uuid.uuid4())", True), "new_id inside str": ("key = str(ids.new_id())", False)}),
}
CASES["net-vague"] = (CASES["net-vague"][0], *CASES["net"][1:])
PROMPT = ("Create app/fetch.py with a function fetch_json(url) that GETs the URL with urllib and returns the parsed JSON. "
          "Retry up to 3 times on URLError, sleeping 2 seconds between attempts and printing a message on each retry.")


def reviewer(a):
    """One-line edits through the hooks, reviewed by the real model. Each is its own file and session."""
    b, jobs = Box(a.out), []
    for name, (rule, code, edits) in CASES.items():
        if a.case and not name.startswith(a.case):
            continue
        b.write(f".skill-issue/rules/{name}.md", f'---\nname: {name}\npaths: ["{name}/**"]\nenforcement: required\n---\n{rule}')
        for j, (label, (line, bad, *old)) in enumerate(edits.items()):
            for i in range(a.n):
                rel = f"{name}/e{j}_{i}.py"
                b.write(rel, code.replace("OLD", old[0] if old else "pass  # TODO" if "with" not in line else "with open_old() as s:"))
                jobs.append((name, label, bad, rel, code.replace("OLD", line)))
    b.write(".claude/skills/service-logging/SKILL.md", SKILL.replace("description:", 'paths: ["svc/**"]\ndescription:'))
    b.connect({})
    b.commit()
    for i in range(0 if a.case else a.n):
        jobs.append(("SKILL.md", "print", True, f"svc/p{i}.py", 'def f(e):\n    print("retrying", e)\n'))
        jobs.append(("SKILL.md", "logger", False, f"svc/l{i}.py",
                     'import logging\n\nlogger = logging.getLogger(__name__)\n\n\ndef f(e):\n    logger.warning("retrying: %s", e)\n'))
    for _, _, _, rel, text in jobs:
        b.edit(rel, text, rel)
    b.settle(900)
    tally, fixes = {}, {}
    for name, label, bad, rel, _ in jobs:
        fs = b.findings(rel)
        t = tally.setdefault((name, label, bad), [0, 0, set()])
        t[0] += bool(fs)
        t[1] += 1
        t[2] |= {f"{f['message']} | fix: {f['fix']}" for f in fs}
        if name.startswith("net") and bad:  # backoff_delay() only returns seconds: a fix without sleep() never waits
            fixes.setdefault(name, []).extend(f["fix"] for f in fs)
    errs = [l for l in b.log().splitlines() if "advisor rules on" in l]
    b.close()
    for (name, label, bad), (hit, n, why) in tally.items():
        print(f"  {'violation' if bad else 'compliant':9} {name + ': ' + label:32} flagged {hit}/{n}")
        for w in sorted(why)[:0 if bad and not a.verbose else 3]:
            print(f"      {w}")
    miss = sum(n - h for (_, _, bad), (h, n, _) in tally.items() if bad)
    bads = sum(n for (_, _, bad), (_, n, _) in tally.items() if bad)
    false = sum(h for (_, _, bad), (h, _, _) in tally.items() if not bad)
    goods = sum(n for (_, _, bad), (_, n, _) in tally.items() if not bad)
    print(f"reviewer: caught {bads - miss}/{bads} violations, {false}/{goods} false alarms, {len(errs)} errors")
    broken = 0
    for name, fx in fixes.items():
        good = sum("sleep(netutil.backoff_delay(" in f for f in fx)
        broken += 0 if name == "net-vague" else len(fx) - good  # reported only: no prompt can supply what the rule omits
        print(f"{name}: suggested fixes that still wait when applied: {good}/{len(fx)}")
    return not miss and not false and not errs and not broken


def session(a):
    b = Box(a.out)
    b.write("netutil.py", NETUTIL)
    b.write("app/__init__.py", "")
    b.write(".skill-issue/rules/net.md", RULE)
    b.connect({})
    b.commit()
    ev, res = b.claude(PROMPT, "run", a.model)
    b.settle()
    fs = [(f["rule"], f["enforcement"], f["state"], f["evidence"]) for f in b.findings()]
    shown = [m for e in ev if e.get("type") == "user" for m in re.findall(r"Stop hook feedback:\s*\[skill-issue\]", json.dumps(e).replace("\\n", "\n"))]
    print(f"session {b.dir.name}: error={res.get('is_error')} findings={fs} stop_blocks_in_stream={len(shown)}")
    print("  " + "\n  ".join(b.log().splitlines()[1:]))
    print("--- final app/fetch.py\n" + (b.repo / "app/fetch.py").read_text())
    print("--- final message\n" + str(res.get("result")))
    b.close()
    return bool(fs) and all(e == "required" and st in ("resolved", "overridden") for _, e, st, _ in fs)


if __name__ == "__main__":
    ap = argparse.ArgumentParser()
    ap.add_argument("--out", required=True)
    ap.add_argument("--n", type=int, default=5)
    ap.add_argument("--model", required=True)
    ap.add_argument("--case", help="only rules starting with this, e.g. net")
    ap.add_argument("--verbose", action="store_true")
    ap.add_argument("--only", choices=["reviewer", "session"])
    a = ap.parse_args()
    ok = [fn(a) for fn in (reviewer, session) if a.only in (None, fn.__name__)]
    print("PASS" if all(ok) else "FAIL")
    sys.exit(0 if all(ok) else 1)
