#!/usr/bin/env python3
"""Config layering: user -> repo -> package. Real binary and hook protocol, no model calls.

  python3 scripts/validate/scopes.py --out /tmp/v
"""
import argparse, itertools, json, shutil, sys, tempfile
from pathlib import Path
from common import SHIFT, Box, Checks

TAG = Path(__file__).with_name("tag_advisor.py")
FAKE_MODEL = '''import json, re, sys
p = sys.stdin.read()
line = [l[1:] for l in p.split("```diff")[1].splitlines() if l.startswith("+") and not l.startswith("+++")][0]
print(json.dumps([{"rule": "r", "evidence": line, "message": "m", "fix": "f", "confidence": 0.9}]))
'''
SHIFT_MD = '''---
name: {name}
from: {old}
to: new_call
canonical: good.py
paths: ["*.py"]
detect: ["\\\\b{old}\\\\("]
---
'''
check, count = Checks(), itertools.count()


class Repo(Box):
    def __init__(self, out, git=True):
        super().__init__(out)
        self.tags = self.dir / "tags.log"
        self.tags.touch()
        for d in ("services/billing", "services/web"):
            self.write(f"{d}/base.py", "x = 0\n")
        self.git = git

    def adv(self, tag, **k):
        return dict(command=sys.executable, args=[str(TAG)], env={"TAG": tag, "TAG_LOG": str(self.tags)}, **k)

    def user(self, cfg):
        (self.home / "config.json").write_text(json.dumps(cfg))

    def scope(self, where, cfg):
        self.write(f"{where}/.twocents/config.json", json.dumps(cfg))
        self.trust(where)

    def start(self):
        if self.git:
            self.commit()

    def rules(self, where, cwd="."):
        """Rules reported for a fresh one-line file in `where`, in a fresh session."""
        n = next(count)
        self.edit(f"{where}/f{n}.py", f"v{n} = old_web() + old_billing()\n", f"s{n}", cwd)
        self.settle()
        return sorted(f["rule"] for f in self.findings(f"s{n}"))

    def told(self, where):
        """How many findings the next tool call tells the agent about, for a fresh one-line file in `where`."""
        n = next(count)
        first = self.edit(f"{where}/f{n}.py", f"v{n} = old_web() + old_billing()\n", f"s{n}")[0]
        self.settle()
        return (first + self.tool(f"s{n}")[0]).count("\n- [")

    def events(self):
        return [json.loads(l) for l in self.tags.read_text().splitlines()]


def advisors(out):
    b = Repo(out)
    b.user({"rules": {"enabled": False}, "advisors": {"mine": b.adv("user-mine"), "team": b.adv("user-team"), "noisy": b.adv("user-noisy")}})
    b.start()
    got = b.rules(".")
    check("user advisors apply in a repo with no config", got == ["user-mine", "user-noisy", "user-team"], got)

    b.scope(".", {"advisors": {"team": b.adv("repo-team"), "noisy": b.adv("off", disabled=True)}})
    got = b.rules(".")
    check("repo advisor replaces the user's one of the same name; the repo can disable another", got == ["repo-team", "user-mine"], got)

    b.scope("services/billing", {"advisors": {"team": b.adv("billing-team"), "ledger": b.adv("billing-ledger")}})
    got = b.rules("services/billing"), b.rules("services/billing/api/v1")
    check("package advisors apply in the package and below", got == (["billing-ledger", "billing-team", "user-mine"],) * 2, got)
    got = b.rules("services/web"), b.rules(".")
    check("package advisors do not apply outside it", got == (["repo-team", "user-mine"],) * 2, got)
    got = b.rules("services/billing", cwd="services/web"), b.rules("services/web", cwd="services/billing")
    check("the edited file decides, not where the session runs",
          got == (["billing-ledger", "billing-team", "user-mine"], ["repo-team", "user-mine"]), got)
    pids = {e["pid"] for e in b.events() if e["tag"] == "user-mine"}
    check("an advisor used by several scopes runs as one process", len(pids) == 1, pids)

    b.scope("services/billing", {"advisors": {"team": b.adv("billing-team", share=["prompt"])}})
    for s, d in (("pb", "services/billing"), ("pw", "services/web")):
        b.hook("user-prompt-submit", s, d, prompt="hi")
    b.settle()
    got = [e["tag"] for e in b.events() if e["type"] == "task_started"]
    check("a prompt goes to the advisors of the session's package", got == ["billing-team"], got)
    got = b.rules("services/billing")
    check("editing a config takes effect on the next edit", got == ["billing-team", "user-mine"], got)

    b.write("services/billing/.twocents/config.json", "{ not json")
    got = b.rules("services/billing"), b.rules("services/web")
    check("a broken package config falls back to the outer scopes", got == (["repo-team", "user-mine"],) * 2 and "bad config" in b.log(), got)
    shutil.rmtree(b.repo / "services/billing/.twocents")
    (b.home / "config.json").unlink()  # older than the repo config
    got = b.rules("services/web")
    check("deleting a config takes effect on the next edit", "user-mine" not in got and "repo-team" in got, got)
    b.close()


def settings(out):
    b = Repo(out)
    b.user({"rules": {"enabled": False}, "max_per_delivery": 0, "advisors": {"a": b.adv("a")}})
    b.start()
    got = [b.told(".")]
    b.scope(".", {"max_per_delivery": 5})
    got.append(b.told("."))
    b.scope("services/billing", {"max_per_delivery": 0})
    got += [b.told("services/billing"), b.told("services/web")]
    check("settings layer: the repo's over the user's. The attention budget is the session's, so a package can't change it", got == [0, 1, 1, 1], got)
    b.close()


def rules(out):
    b = Repo(out)
    (b.dir / "model.py").write_text(FAKE_MODEL)
    b.user({"model": {"provider": "cli", "command": f"{sys.executable} {b.dir / 'model.py'}"}})
    (b.home / "rules").mkdir()
    (b.home / "rules/user.md").write_text("1. `r`: x\n")
    b.write(".twocents/rules/repo.md", "1. `r`: x\n")
    b.write("services/billing/.twocents/rules/billing.md", "1. `r`: x\n")
    b.start()
    got = b.rules("services/billing"), b.rules("services/web")
    check("rule files layer the same way", got == (["billing/r", "repo/r", "user/r"], ["repo/r", "user/r"]), f"{got} {b.log()[-300:]}")
    b.close()


def shifts(out):
    b = Repo(out)
    b.scope(".", {"rules": {"enabled": False}, "advisors": {"pattern-shift": {"command": str(SHIFT)}}})
    for d, n in (("services/billing", "billing"), ("services/web", "web")):
        b.write(f"{d}/.twocents/shifts/{n}.md", SHIFT_MD.format(name=n, old=f"old_{n}"))
        b.write(f"{d}/good.py", "new_call()\n")
    b.start()
    got = b.rules("services/billing"), b.rules("services/web"), b.rules(".")
    refs = {f["rule"]: next(w.strip(".()") for w in f["text"].split() if w.strip(".()").endswith("good.py")) for f in b.findings()}
    check("a package's shift, its paths and its canonical file are relative to the package",
          got == (["billing"], ["web"], []) and refs == {d: f"services/{d}/good.py" for d in ("billing", "web")}, f"{got} {refs}")
    b.close()


def no_git(out):
    # Outside any git checkout, so root detection has to rely on .twocents/.
    b = Repo(tempfile.mkdtemp(prefix="v", dir="/tmp"), git=False)
    b.scope(".", {"rules": {"enabled": False}, "advisors": {"top": b.adv("top")}})
    b.scope("services/billing", {"advisors": {"in": b.adv("in")}})
    b.project = "services/billing"
    got = b.rules("services/billing", cwd="services/billing")
    root = list(b.status()["projects"])
    check("without git, the topmost .twocents/ is the root", got == ["in", "top"] and root == [str(b.repo)], f"{got} {root}")
    b.close()
    shutil.rmtree(b.dir.parent)


if __name__ == "__main__":
    ap = argparse.ArgumentParser()
    ap.add_argument("--out", required=True)
    a = ap.parse_args()
    for f in (advisors, settings, rules, shifts, no_git):
        f(a.out)
    check.done()
