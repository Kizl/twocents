---
name: http-client
from: the legacy get_json/post_json helpers in app/http_legacy.py
to: app.http.Client
canonical: app/billing.py
why: Client adds timeouts, retries and service auth (docs/adr/014-http-client.md)
paths: ["app/**/*.py", "app/*.py"]
exclude: ["app/http_legacy.py"]
detect: ["from app\\.http_legacy import", "http_legacy\\.", "\\bget_json\\(", "\\bpost_json\\("]
triggers: ["http", "api", "fetch", "fetches", "endpoint", "request", "service"]
enforcement: required
---
Create one module-level Client per service, e.g. `_inventory = Client("inventory")`.
Don't migrate existing functions unless the user asks.
