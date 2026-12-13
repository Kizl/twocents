#!/usr/bin/env python3
"""Deterministic advisor for scopes.py: flags every added line under a rule named $TAG and logs each event."""
import json, os, sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[2] / "sdk" / "python"))
from skill_issue_advisor import Advisor, Advice

advisor = Advisor("tag", events=["task_started", "file_changed"])


@advisor.review
def review(ev):
    with open(os.environ["TAG_LOG"], "a") as f:
        f.write(json.dumps({"tag": os.environ["TAG"], "type": ev.type, "file": ev.file, "pid": os.getpid()}) + "\n")
    return [Advice.violation(os.environ["TAG"], evidence=l.text, message="m", confidence=0.8) for l in ev.added]


advisor.run()
