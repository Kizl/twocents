#!/usr/bin/env python3
"""Deterministic advisor for filters.py. Each added line `# EMIT <what>` asks for one misbehaviour.

Logs every event it receives to $CHAOS_LOG, so the checks can see what was (not) shared with it.
"""
import json, os, re, sys, time
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[2] / "sdk" / "python"))
from twocents_advisor import Advisor, Advice

advisor = Advisor("chaos", events=["task_started", "file_changed", "context_shared", "consult"])


@advisor.review
def review(ev):
    with open(os.environ["CHAOS_LOG"], "a") as f:
        f.write(json.dumps({"type": ev.type, "file": ev.file, "prompt": ev.prompt, "pid": os.getpid()}) + "\n")
    out = []
    for l in ev.added:
        m = re.search(r"# EMIT (\w+)", l.text)
        if not m:
            continue
        what, v = m.group(1), lambda rule, **k: Advice.violation(rule, **{"evidence": l.text, "message": "m", **k})
        if what == "ok":
            out.append(v("ok"))
        elif what == "lowconf":
            out.append(v("lowconf", confidence=0.5))
        elif what == "madeup":
            out.append(v("madeup", evidence="this line was never added"))
        elif what == "twice":
            out += [v("twice"), v("twice")]
        elif what == "slow":
            time.sleep(1.5)
            out.append(v("slow"))
        elif what == "hang":
            time.sleep(6)
        elif what == "reqold":
            out.append(v("reqold", evidence="old = 0", enforcement="required"))
        elif what == "req":
            out.append(v("req", enforcement="required", confidence=0.75))
        elif what == "adv":
            out.append(v("adv", confidence=0.95))
        elif what == "badref":
            out.append(Advice.suggestion("badref", ref="no/such/file.py", message="m"))
        elif what == "crash":
            os._exit(1)
        elif what == "raise":
            raise RuntimeError("advisor bug")
    return out


advisor.run()
