#!/usr/bin/env python3
"""An advisor for outcome.py: flags lines containing "bad", and writes each outcome it is told to $OUTCOME_LOG."""
import json, os, sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[2] / "sdk" / "python"))
from twocents_advisor import Advisor, Advice

advisor = Advisor("listener", events=["file_changed", "finding_outcome"])


@advisor.review
def review(ev):
    if ev.type == "finding_outcome":
        with open(os.environ["OUTCOME_LOG"], "a") as f:
            f.write(json.dumps({"result": ev.outcome.result, "rule": ev.outcome.rule, "reason": ev.outcome.reason,
                                "evidence": ev.outcome.evidence, "file": ev.file}) + "\n")
        if ev.outcome.result == "declined":
            return [Advice.note("ack", "Understood, I won't raise that again.")]
        return []
    return [Advice.issue("bad", evidence=l.text, text="remove it") for l in ev.added if "bad" in l.text]


advisor.run()
