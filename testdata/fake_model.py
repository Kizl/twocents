#!/usr/bin/env python3
"""Deterministic stand-in model for end-to-end tests. Reads the rules prompt on stdin."""
import json, re, sys
prompt = sys.stdin.read()
name = re.search(r"## Rules: (\S+)", prompt).group(1)
diff = prompt.split("```diff", 1)[1].split("```", 1)[0]
added = [l[1:] for l in diff.splitlines() if l.startswith("+") and not l.startswith("+++")]
out = []
for l in added:
    if "skill-issue: allow" in l:
        continue
    if name == "net-conventions" and "time.sleep(" in l and "backoff_delay" not in l:
        out.append({"rule": "use-backoff-delay", "evidence": l.strip(), "confidence": 0.9,
                    "message": "retry wait hand-rolls its delay instead of using the team helper",
                    "fix": "from netutil import backoff_delay; time.sleep(backoff_delay(attempt))"})
out.append({"rule": "made-up", "evidence": "this line is not in the diff", "confidence": 0.99, "message": "", "fix": ""})
print("Here you go:\n" + json.dumps(out))
