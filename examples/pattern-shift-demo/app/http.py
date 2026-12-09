"""HTTP client with timeouts, retries and service auth."""
import json
import os
import time
import urllib.error
import urllib.request


class Client:
    def __init__(self, service, timeout=5.0, retries=3):
        self.base_url = f"https://{service}.internal.example.com"
        self.timeout = timeout
        self.retries = retries
        self.token = os.environ.get("SERVICE_TOKEN", "")

    def _send(self, req):
        req.add_header("authorization", f"Bearer {self.token}")
        for attempt in range(self.retries):
            try:
                with urllib.request.urlopen(req, timeout=self.timeout) as r:
                    return json.loads(r.read())
            except urllib.error.URLError:
                if attempt == self.retries - 1:
                    raise
                time.sleep(0.2 * 2 ** attempt)

    def get(self, path):
        return self._send(urllib.request.Request(self.base_url + path))

    def post(self, path, data):
        return self._send(urllib.request.Request(
            self.base_url + path, data=json.dumps(data).encode(),
            headers={"content-type": "application/json"}, method="POST"))
