# ADR-014: Service HTTP client

Status: accepted, migration in progress.

New code calls internal services through `app.http.Client`, which adds timeouts,
retries and service auth. `app/http_legacy.py` is deprecated; existing callers are
migrated team by team. See `app/billing.py` for the reference usage.
