#!/usr/bin/env python3
"""An advisor for push.py: says nothing when asked, works for $DELAY seconds, then speaks about the first added line."""
import os, sys, threading, time
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[2] / "sdk" / "python"))
from twocents_advisor import Advisor, Advice

advisor = Advisor("talker", events=["file_changed"])


@advisor.review
def review(ev):
    def later():
        with advisor.working(ev.session):
            time.sleep(float(os.environ.get("DELAY", "1.5")))
            advisor.say(ev.session, Advice.issue("later", file=ev.file, evidence=ev.added[0].text, text="said later, unasked"))

    threading.Thread(target=later, daemon=True).start()
    return []


advisor.run()
