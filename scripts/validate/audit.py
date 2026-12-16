#!/usr/bin/env python3
"""The audit trail: every step of a finding's life is recorded and can be read back. No model calls.

  python3 scripts/validate/audit.py --out /tmp/v
"""
import argparse, json, os, stat, sys
from pathlib import Path
from common import BIN, Box, Checks, sh

# A stand-in reviewer: flags BAD lines, BADLY at low confidence, quotes a line that isn't there for GHOST, fails on CRASH.
FAKE = '''import json, re, sys
p = sys.stdin.read()
if "CRASH" in p: print("model is down"); sys.exit(1)  # on stdout, like claude -p
out = []
for l in p.split("```diff")[1].split("```")[0].splitlines():
    if l.startswith("+") and not l.startswith("+++"):
        l = l[1:]
        for word, conf, ev in (("BADLY", .3, l), ("BAD", .9, l), ("GHOST", .9, "not in the file")):
            if word in l:
                out.append({"rule": "no-bad", "evidence": ev, "message": "bad line", "fix": "good()", "confidence": conf})
                break
print(json.dumps(out))
'''
check = Checks()


def main(a):
    b = Box(a.out)
    (b.dir / "model.py").write_text(FAKE)
    (b.home / "config.json").write_text(json.dumps({"model": {"provider": "cli", "command": f"{sys.executable} {b.dir / 'model.py'}"}}))
    old = b.home / "audit/2020-01-01.jsonl"
    old.parent.mkdir()
    old.write_text("{}\n")
    b.write(".twocents/rules/style.md", "---\npaths: [\"**/*.py\"]\n---\n1. `no-bad`: no BAD.\n")
    b.write("base.py", "x = 0\n")
    b.commit()

    def cli(*args, ok=True):
        r = sh([BIN, *args], b.repo, b.env)
        assert not ok or r.returncode == 0, (args, r.stdout, r.stderr)
        return r.stdout if ok else (r.returncode, r.stdout + r.stderr)

    def stories(session):
        return json.loads(cli("audit", "list", "--json", "--session", session) or "null") or []

    def run(session, *steps):
        """steps: (file, text) edits; each is reviewed, then its advice is delivered by an unrelated tool call."""
        out = []
        for rel, text in steps:
            b.edit(rel, text, session)
            b.settle()
            out.append(b.tool(session)[0])
        return out

    told = run("fix", ("a.py", "BAD = 1\n"), ("a.py", "good = 1\n"))
    s = stories("fix")[0]
    edit = list(s["Edits"].values())[0] if s["Edits"] else {}
    check("a fix is linked to the edit that made it", s["Outcomes"][-1]["outcome"] == "fixed" and "+good = 1" in edit.get("diff", ""), s)
    check("the exact text the agent saw is kept", s["Deliveries"][0]["text"].strip() == told[0].strip() and told[0], s["Deliveries"])
    call = s["Review"]["calls"][0]
    check("the raw answer and the rule text used are kept", "no-bad" in call["response"] and
          (b.home / f"audit/rules/{call['rule_sha']}.md").read_text() == (b.repo / ".twocents/rules/style.md").read_text(), call)
    b.hook("stop", "fix")
    check("finishing the turn does not record the fix twice", len(stories("fix")[0]["Outcomes"]) == 1, stories("fix")[0]["Outcomes"])
    shown = cli("audit", "show", s["Finding"]["finding"][:6])
    check("show tells the whole story", all(t in shown for t in ("+BAD = 1", "bad line", "[twocents]", "fixed by edit", "+good = 1")), shown)

    run("shell", ("b.py", "BAD = 2\n"))
    b.write("b.py", "good = 2\n")  # changed by a shell command: no edit hook
    b.hook("stop", "shell")
    s = stories("shell")[0]
    o = s["Outcomes"][-1]
    check("a fix made outside the edit tools is recorded with its diff", o["outcome"] == "fixed" and "+good = 2" in s["Edits"].get(o.get("event"), {}).get("diff", ""), s)

    run("ignore", ("c.py", "BAD = 3\n"))
    b.hook("stop", "ignore")
    check("advice the agent ignored is recorded", stories("ignore")[0]["Outcomes"][-1]["outcome"] == "ignored", stories("ignore"))

    run("allow", ("d.py", "BAD = 4\n"))
    b.decline("no-bad", "needed here", "allow")
    o = stories("allow")[0]["Outcomes"][-1]
    shown = cli("audit", "show", stories("allow")[0]["Finding"]["finding"])
    check("a decline is recorded with its reason", o["outcome"] == "declined" and o.get("text") == "needed here"
          and "declined, because:" in shown and "needed here" in shown, (stories("allow"), shown[-300:]))

    run("near", ("n.py", "try:\n    f()\nexcept BAD:\n    pass\n"), ("n.py", "try:\n    f()\nexcept BAD:\n    raise\n"))
    b.hook("stop", "near")
    got = [o["outcome"] for o in stories("near")[0]["Outcomes"]]
    check("a change right beside an unchanged line is not called ignored", got == ["nearby"], got)

    run("back", ("e.py", "BAD = 5\n"), ("e.py", "good = 5\n"), ("e.py", "BAD = 5\n"))
    b.hook("stop", "back")
    got = [o["outcome"] for o in stories("back")[0]["Outcomes"]]
    check("a fix that was undone is recorded", got == ["fixed", "reopened", "ignored"], got)

    b.edit("f.py", "BAD = 6\n", "early")
    b.settle()
    b.edit("f.py", "good = 6\n", "early")
    s = stories("early")[0]
    check("a problem gone before the agent was told is not credited as a fix", s["Outcomes"][-1]["outcome"] == "stale" and not s["Deliveries"], s)

    run("drop", ("g.py", "BADLY = 1\n"), ("h.py", "GHOST = 1\n"), ("i.py", "CRASH = 1\n"), ("j.py", "fine = 1\n"), ("k.txt", "BAD\n"))
    ids = {l.split()[4]: l for l in cli("audit", "edits", "--session", "drop").splitlines()}
    show = {f: cli("audit", "show", l.split()[0]) for f, l in ids.items()}
    check("what the rules advisor holds back is still in the model's reply", all("0 raised" in ids[f] for f in ("g.py", "h.py"))
          and '"confidence": 0.3' in show["g.py"] and "not in the file" in show["h.py"], {f: (ids[f], show[f][-300:]) for f in ("g.py", "h.py")})
    check("a failed review is recorded, not silent", "model is down" in show["i.py"] and "ERROR" in ids["i.py"], ids)
    check("an edit nobody flagged is recorded", "0 raised  by: style" in ids["j.py"] and "[]" in show["j.py"], ids)
    check("so is one no rule applied to", "no reviewer applied" in ids["k.txt"], ids)

    stats = json.loads(cli("audit", "stats", "--json"))[0]
    want = dict(Rule="style", Errors=1, Dropped=1, Told=6, Fixed=2, Declined=1, Nearby=1, Ignored=2, Open=0)
    check("stats add up", {k: stats[k] for k in want} == want, stats)

    # Verdicts become eval cases, and eval replays them.
    fid = {x: stories(x)[0]["Finding"]["finding"] for x in ("fix", "ignore")}
    cli("audit", "label", fid["fix"], "right")
    cli("audit", "label", fid["ignore"], "right")
    cli("audit", "label", fid["ignore"], "wrong", "changed", "my", "mind")
    clean = ids["j.py"].split()[0]
    cli("audit", "miss", clean, "style", "fine = 1")
    rc, txt = cli("audit", "miss", clean, "style", "no such line", ok=False)
    check("a missed line must be one the edit added", rc != 0 and "did not add" in txt, txt)
    for f in (b.home / "audit").glob("20*.jsonl"):
        f.rename(f.with_suffix(".gone"))  # the daily records expire; verdicts must not
    cases = [json.loads(l) for l in cli("audit", "export").splitlines()]
    got = sorted((c["file"], c.get("flag"), c.get("pass")) for c in cases)
    check("verdicts export as eval cases, the last one wins, and they outlive the records",
          got == [("a.py", ["BAD = 1"], None), ("c.py", None, ["BAD = 3"]), ("j.py", ["fine = 1"], None)], got)
    (b.dir / "cases.jsonl").write_text("".join(json.dumps(c) + "\n" for c in cases))
    rc, txt = cli("eval", str(b.dir / "cases.jsonl"), "--n", "2", ok=False)
    check("eval replays them: caught, missed and false alarms", rc == 1 and "2/4 problems" in txt and "2/2 reviews" in txt, txt)

    d = b.home / "audit"
    modes = {p.name: stat.S_IMODE(os.stat(p).st_mode) for p in [d / "labels.jsonl", *d.glob("*.gone"), *d.glob("rules/*")]}
    check("records are readable only by their owner", all(m == 0o600 for m in modes.values()), modes)
    check("old daily records are deleted", not old.exists())

    b.close()
    for f in d.glob("*.gone"):
        f.unlink()
    (b.home / "config.json").write_text(json.dumps({"audit": {"disabled": True}, "rules": {"enabled": False}}))
    b.settle()
    while b.status().get("pid"):
        pass
    b.edit("z.py", "BAD = 9\n", "off")
    check("auditing can be turned off", not list(d.glob("20*.jsonl")) and "z.py changed" in b.log())
    b.close()

    c = Box(a.out)  # an audit folder that can't be written must not affect the session
    (c.home / "audit").write_text("a file, not a folder")
    c.write("a.py", "x = 0\n")
    c.commit()
    out, rc, _ = c.edit("a.py", "x = 1\n")
    check("if records can't be written, the session carries on and the log says so",
          rc == 0 and out == "" and "records are being lost" in c.log(), c.log())
    c.close()


if __name__ == "__main__":
    ap = argparse.ArgumentParser()
    ap.add_argument("--out", required=True)
    main(ap.parse_args())
    check.done()
