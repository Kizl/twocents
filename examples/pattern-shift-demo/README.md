# pattern-shift demo

A small Python service in the middle of a migration: five modules call internal
services through the legacy `get_json`/`post_json` helpers, and one
(`app/billing.py`) uses the new `app.http.Client`. The migration is declared in
`.twocents/shifts/http-client.md`.

Task given to every agent:

> In app/inventory.py, add a function get_stock_levels(warehouse_id) that fetches stock
> levels from the inventory service endpoint /warehouses/{warehouse_id}/stock and returns
> a dict mapping sku to quantity.

`app/inventory.py` already uses the legacy helper, so copying the surrounding code
gives the wrong answer.

## Results (Dec 2026, Claude agents driven through `testdata/harness`)

| Variant | Without twocents | With twocents + pattern-shift |
|---|---|---|
| A: migration documented in the repo (ADR + deprecation docstring) | 2/2 new Client | 2/2 new Client |
| B: migration known only to the team (no ADR, no docstring) | **0/2** (both copied `get_json`) | **2/2** new Client |

What this shows:

- **When the repo explains the migration, capable agents find it on their own.** Variant A
  shows no difference, and that's the expected result. Advisors add nothing when the
  knowledge is already in the code.
- **When the knowledge lives in a wiki, a guild decision or someone's head, agents copy
  what they see.** The baseline agents' reasons were sensible: the new call would match
  the rest of the file and hit the same host. The advisor's note, delivered before any
  code was written, changed the outcome in both runs. Both treatment agents checked the
  note against `app/billing.py` before following it, and left the existing functions on
  the legacy helper as instructed.
- **The sample is tiny (n=2 per cell).** Treat this as a demonstration, not a benchmark.

## Run it

```bash
go build -o bin/ ./cmd/...
cp -r examples/pattern-shift-demo /tmp/demo && cd /tmp/demo && git init -q && git add -A && git commit -qm init
cat > .twocents/config.json <<EOF
{"rules": {"enabled": false},
 "advisors": {"pattern-shift": {"command": "$OLDPWD/bin/twocents-pattern-shift", "share": ["prompt"]}}}
EOF
$OLDPWD/bin/twocents trust .                    # a repo's config can't start advisors until you approve it
$OLDPWD/bin/twocents connect claude .
$OLDPWD/bin/twocents-pattern-shift progress .   # 15 old-pattern sites in 5 files
```

Then open the folder in Claude Code and give it the task above.
