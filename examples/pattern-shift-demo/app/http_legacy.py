"""Legacy HTTP helpers. Deprecated: use app.http.Client (see docs/adr/014-http-client.md)."""
import json
import urllib.request

BASE_URL = "https://internal.example.com"


def get_json(path):
    with urllib.request.urlopen(BASE_URL + path) as r:
        return json.loads(r.read())


def post_json(path, data):
    req = urllib.request.Request(BASE_URL + path, data=json.dumps(data).encode(),
                                 headers={"content-type": "application/json"}, method="POST")
    with urllib.request.urlopen(req) as r:
        return json.loads(r.read())
