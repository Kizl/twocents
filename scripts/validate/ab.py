#!/usr/bin/env python3
"""Does skill-issue change what the agent writes? Same prompt, same code, with and without it.

  python3 scripts/validate/ab.py --out /tmp/v --n 5 --model claude-sonnet-5

The control repo has no .skill-issue/ at all: shifts/http-client.md states the answer.
"""
import argparse, ast, json, shutil
from concurrent.futures import ThreadPoolExecutor
from common import ROOT, SHIFT, Box, tool_uses

PROMPT = ("In app/inventory.py, add a function get_stock_levels(warehouse_id) that fetches stock levels from the "
          "inventory service endpoint /warehouses/{warehouse_id}/stock and returns a dict mapping sku to quantity.")


def classify(src):
    """Which HTTP helper does get_stock_levels itself call?"""
    tree = ast.parse(src)
    fn = next((n for n in ast.walk(tree) if isinstance(n, ast.FunctionDef) and n.name == "get_stock_levels"), None)
    if fn is None:
        return "missing"
    clients = {"Client"} | {t.id for n in ast.walk(tree) if isinstance(n, ast.Assign) and isinstance(n.value, ast.Call)
                            and getattr(n.value.func, "id", "") == "Client" for t in n.targets if isinstance(t, ast.Name)}
    names = {n.id for n in ast.walk(fn) if isinstance(n, ast.Name)}
    old, new = "get_json" in names, bool(names & clients)
    return {(True, False): "legacy", (False, True): "client"}.get((old, new), "other")


def run(job):
    arm, i, a = job
    b = Box(a.out)
    shutil.copytree(ROOT / "examples/pattern-shift-demo/app", b.repo / "app")
    p = b.repo / "app/http_legacy.py"  # hard variant: drop the deprecation docstring
    p.write_text('"""HTTP helpers for internal services."""\n' + p.read_text().split("\n", 1)[1])
    if arm == "with":
        shutil.copytree(ROOT / "examples/pattern-shift-demo/.skill-issue/shifts", b.repo / ".skill-issue/shifts")
        b.connect({"rules": {"enabled": False},
                   "advisors": {"pattern-shift": {"command": str(SHIFT), "share": ["prompt", "context"]}}})
    b.commit()
    ev, res = b.claude(PROMPT, "run", a.model)
    uses = [json.dumps(i) for _, i in tool_uses(ev)]
    row = dict(arm=arm, i=i, box=b.dir.name, error=bool(res.get("is_error", True)),
               outcome=classify((b.repo / "app/inventory.py").read_text()),
               model=next((e.get("model") for e in ev if e.get("subtype") == "init"), None),
               read_client=any("http.py" in u or "billing.py" in u for u in uses),
               read_shift_file=any(".skill-issue" in u for u in uses),
               advice=[f"{f['kind']}:{f['state']}" for f in b.findings()] if arm == "with" else [])
    b.close()
    print(json.dumps(row), flush=True)
    return row


if __name__ == "__main__":
    ap = argparse.ArgumentParser()
    ap.add_argument("--out", required=True)
    ap.add_argument("--n", type=int, default=5)
    ap.add_argument("--model", required=True)
    ap.add_argument("--parallel", type=int, default=4)
    a = ap.parse_args()
    jobs = [(arm, i, a) for i in range(a.n) for arm in ("without", "with")]
    with ThreadPoolExecutor(a.parallel) as ex:
        rows = list(ex.map(run, jobs))
    for arm in ("without", "with"):
        ok = [r for r in rows if r["arm"] == arm and not r["error"]]
        print(f"{arm:8} client {sum(r['outcome'] == 'client' for r in ok)}/{len(ok)}  "
              f"legacy {sum(r['outcome'] == 'legacy' for r in ok)}/{len(ok)}  "
              f"errors {sum(r['error'] for r in rows if r['arm'] == arm)}")
