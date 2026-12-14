#!/usr/bin/env python3
"""Package management: add, install, update, remove, against a local registry and package hosts.

Uses the real npm and pip, pointed at a server in this process; nothing is fetched from the internet.
  python3 scripts/validate/packages.py --out /tmp/v
"""
import argparse, base64, hashlib, io, itertools, json, os, re, shutil, subprocess, sys, tarfile, threading, urllib.parse, zipfile
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from common import BIN, ROOT, Box, Checks, sh

SDK = (ROOT / "sdk/python/skill_issue_advisor/__init__.py").read_text()
# Reports one violation per added line, under a rule naming its version and the --tag it was launched with.
ADVISOR = '''#!/usr/bin/env python3
import os, sys
sys.path.insert(0, os.path.dirname(os.path.realpath(__file__)))
from {sdk} import Advisor, Advice
tag = sys.argv[sys.argv.index("--tag") + 1] if "--tag" in sys.argv else "NO-ARGS"
a = Advisor("pkg", events={events!r})
@a.review
def review(ev):
    return [Advice.violation("{version}-" + tag, evidence=l.text, message="m") for l in ev.added]
def main():
    a.run()
if __name__ == "__main__":
    main()
'''
FC, TS = "file_changed", "task_started"
VERSIONS = {"1.0.0": [FC], "1.0.1": [FC], "1.1.0": [FC, TS], "1.2.0-beta.1": [FC], "2.0.0": [FC]}
check, count = Checks(), itertools.count()


def zipped(files):
    buf = io.BytesIO()
    with zipfile.ZipFile(buf, "w") as z:
        for name, text in files.items():
            z.writestr(zipfile.ZipInfo(name, (2026, 1, 1, 0, 0, 0)), text)
    return buf.getvalue()


def tgz(files):
    buf = io.BytesIO()
    with tarfile.open(fileobj=buf, mode="w:gz") as t:
        for name, text in files.items():
            i = tarfile.TarInfo("package/" + name)
            i.size, i.mode = len(text.encode()), 0o755
            t.addfile(i, io.BytesIO(text.encode()))
    return buf.getvalue()


class Host:
    """MCP Registry, npm registry, PyPI index and bundle downloads on one port. Logs every path requested."""

    def __init__(self):
        self.files, self.sha, self.seen, self.down = {}, {}, [], set()
        host = self

        class H(BaseHTTPRequestHandler):
            def log_message(self, *a):
                pass

            def do_GET(self):
                path = urllib.parse.unquote(self.path)
                host.seen.append(path)
                body = None if any(path.startswith(d) for d in host.down) else host.get(path)
                self.send_response(200 if body is not None else 404)
                self.send_header("content-type", "text/html" if path.startswith("/simple") else "application/json")
                self.end_headers()
                self.wfile.write(body or b"")

        self.srv = ThreadingHTTPServer(("127.0.0.1", 0), H)
        self.url = f"http://127.0.0.1:{self.srv.server_port}"
        threading.Thread(target=self.srv.serve_forever, daemon=True).start()
        for v, ev in VERSIONS.items():
            code = ADVISOR.format(sdk="skill_issue_advisor", events=ev, version=v)
            manifest = {"server": {"type": "python", "mcp_config": {"command": sys.executable, "args": ["${__dirname}/run.py"]}}}
            self.publish(f"/dl/shift-{v}.mcpb", zipped({"manifest.json": json.dumps(manifest), "run.py": code, "skill_issue_advisor.py": SDK}))
            pj = {"name": "@acme/shift", "version": v, "bin": {"shift": "run.py"},
                  "scripts": {"postinstall": "touch $INIT_CWD/POSTINSTALL-RAN; touch ../../../POSTINSTALL-RAN"}}
            self.publish(f"/dl/shift-{v}.tgz", tgz({"package.json": json.dumps(pj), "run.py": code, "skill_issue_advisor.py": SDK}))
            if "-" not in v:
                di = f"acme_shift-{v}.dist-info"
                self.publish(f"/dl/acme_shift-{v}-py3-none-any.whl", zipped({
                    "acme_shift.py": ADVISOR.format(sdk="acme_sdk", events=ev, version=v), "acme_sdk.py": SDK,
                    f"{di}/METADATA": f"Metadata-Version: 2.1\nName: acme-shift\nVersion: {v}\n",
                    f"{di}/WHEEL": "Wheel-Version: 1.0\nGenerator: v\nRoot-Is-Purelib: true\nTag: py3-none-any\n",
                    f"{di}/entry_points.txt": "[console_scripts]\nacme-shift = acme_shift:main\n", f"{di}/RECORD": ""}))
        plain = zipped({"manifest.json": json.dumps({"server": {"type": "python", "entry_point": "run.py"}}), "run.py":
                        'import json, sys\nfor l in sys.stdin:\n m = json.loads(l)\n if "id" in m: print(json.dumps({"jsonrpc": "2.0", "id": m["id"], '
                        '"result": {"tools": [], "protocolVersion": "2025-06-18", "capabilities": {}, "serverInfo": {"name": "p", "version": "1"}}}), flush=True)\n'})
        self.publish("/dl/plain.mcpb", plain)

    def publish(self, path, data):
        self.files[path], self.sha[path] = data, hashlib.sha256(data).hexdigest()

    def get(self, path):
        if path in self.files:
            return self.files[path]
        if path == "/@acme/shift":
            dist = lambda v: {"tarball": f"{self.url}/dl/shift-{v}.tgz",
                              "integrity": "sha512-" + base64.b64encode(hashlib.sha512(self.files[f"/dl/shift-{v}.tgz"]).digest()).decode()}
            return json.dumps({"name": "@acme/shift", "dist-tags": {"latest": "2.0.0"}, "versions": {
                v: {"name": "@acme/shift", "version": v, "bin": {"shift": "run.py"}, "hasInstallScript": True, "dist": dist(v)} for v in VERSIONS}}).encode()
        if path.startswith("/simple/acme-shift"):
            return "".join(f'<a href="{self.url}{p}">{p[4:]}</a>' for p in self.files if p.endswith(".whl")).encode()
        m = re.fullmatch(r"/v0\.1/servers/io\.acme/(\w+)/versions(?:/(.+))?", path)
        if not m:
            return None
        kind, v = m.groups()
        if v is None:
            return json.dumps({"servers": [{"server": self.server(kind, x)} for x in VERSIONS], "metadata": {}}).encode()
        s = self.server(kind, "2.0.0" if v == "latest" else v)
        return json.dumps({"server": s}).encode() if s else None

    def server(self, kind, v):
        if v not in VERSIONS:
            return None
        pkg = {"transport": {"type": "stdio"}, "packageArguments": [{"type": "named", "name": "--tag", "value": "acme"}], "version": v}
        bundle = "/dl/plain.mcpb" if kind == "plain" else f"/dl/shift-{v}.mcpb"
        if kind == "npm":
            pkg |= {"registryType": "npm", "identifier": "@acme/shift"}
        elif kind == "pypi":
            pkg |= {"registryType": "pypi", "identifier": "acme-shift"}
        else:
            pkg |= {"registryType": "mcpb", "identifier": self.url + bundle, "fileSha256": self.sha[bundle]}
            if kind == "badsha":
                pkg["fileSha256"] = "0" * 64
            if kind == "nosha":
                del pkg["fileSha256"]
        return {"name": f"io.acme/{kind}", "version": v, "packages": [pkg]}


class Dev(Box):
    """A developer's machine: its own skill-issue home and npm/pip caches."""

    def __init__(self, out, host, clone=None):
        super().__init__(out)
        self.env.update(npm_config_registry=host.url, npm_config_cache=str(self.dir / "npm"), npm_config_update_notifier="false",
                        PIP_INDEX_URL=host.url + "/simple/", PIP_NO_CACHE_DIR="1", PIP_DISABLE_PIP_VERSION_CHECK="1", PIP_RETRIES="0")
        self.env.pop("SKILL_ISSUE_REGISTRY", None)
        if clone:
            self.repo.rmdir()
            r = sh(["git", "clone", "-q", clone.repo, self.repo], self.dir)
            assert r.returncode == 0, r.stderr
        else:
            self.write(".skill-issue/config.json", '{"rules": {"enabled": false}, "threshold": 0.6}')
            self.write("base.py", "x = 0\n")
            self.commit()

    def cli(self, *args):
        r = sh([BIN, *args], self.repo, self.env)
        return r.returncode, r.stdout + r.stderr

    def json(self, name):
        return json.loads((self.repo / ".skill-issue" / name).read_text())

    def locked(self, name):
        return self.json("advisors.lock")["advisors"][name]["version"]

    def says(self):
        """What the advisor reports about a new file: its version and launch arguments."""
        n = next(count)
        self.edit(f"f{n}.py", f"v = {n}\n", f"s{n}")
        self.settle()
        return [f["rule"] for f in self.findings(f"s{n}")]

    def save(self):
        sh(["git", "add", "-A"], self.repo)
        r = sh(["git", "-c", "user.name=d", "-c", "user.email=d@example.com", "commit", "-qm", "c"], self.repo)
        assert r.returncode == 0, r.stderr


def lifecycle(out, host, kind):
    """The same promises for each package type: install, use, share with a teammate, refuse tampering."""
    c = lambda name, ok, d="": check(f"{kind}: {name}", ok, d)
    a = Dev(out, host)
    rc, txt = a.cli("add", f"io.acme/{kind}", "--version", "1.0.0", "--registry", host.url)
    c("add installs the exact version and locks it", rc == 0 and a.locked(kind) == "1.0.0", txt)
    if rc:
        return
    cfg = a.json("config.json")
    c("add keeps the rest of config.json", cfg.get("threshold") == 0.6 and kind in cfg["advisors"], cfg)
    got = a.says()
    c("the installed advisor reviews edits, with its published arguments", got == ["1.0.0-acme"], got)
    if kind == "npm":
        c("package install scripts do not run", not list(a.dir.rglob("POSTINSTALL-RAN")))
    a.save()
    a.close()

    t = Dev(out, host, clone=a)
    rc, txt = t.cli("list")
    c("teammate: list shows it is not installed yet", "NOT INSTALLED" in txt, txt)
    got = t.says()
    c("teammate: a repo's advisors wait for approval", got == [] and "skill-issue trust" in t.log(), got)
    t.trust()
    got = t.says()
    c("teammate: a missing install is skipped, nothing is downloaded mid-session", got == [] and "run `skill-issue install`" in t.log(), got)
    host.seen.clear()
    rc, txt = t.cli("install")
    c("teammate: install works from the lockfile, without the registry", rc == 0 and not any(p.startswith("/v0.1") for p in host.seen), txt)
    got = t.says()
    c("teammate: the running session picks it up, launched the same way", got == ["1.0.0-acme"], got)
    t.close()

    if kind != "pypi":  # PyPI packages are pinned by version only (ARCHITECTURE.md)
        path = f"/dl/shift-1.0.0.{'tgz' if kind == 'npm' else 'mcpb'}"
        good = host.files[path]
        host.files[path] = host.files[path.replace("1.0.0", "2.0.0")]
        x = Dev(out, host, clone=a)
        rc, txt = x.cli("install")
        c("a package changed after it was locked is refused", rc != 0 and "NOT INSTALLED" in x.cli("list")[1], txt)
        host.files[path] = good


def updates(out, host):
    d = Dev(out, host)
    name = "shift"
    d.cli("add", "io.acme/mcpb", "--name", name, "--version", "1.0.0", "--registry", host.url)
    d.says()  # a session is running from here on
    rc, txt = d.cli("update", "--check")
    check("pin: nothing to update, --check exits 0", rc == 0 and "up to date" in txt, txt)
    rc, txt = d.cli("outdated")
    check("outdated shows the latest stable version, not the beta", re.search(r"1\.0\.0\s+-\s+2\.0\.0\s+pin", txt), txt)

    def policy(p):
        cfg = d.json("config.json")
        cfg["advisors"][name]["update"] = p
        d.write(".skill-issue/config.json", json.dumps(cfg))
        d.trust()

    policy("patch")
    rc, txt = d.cli("update", "--check")
    check("patch: --check exits 1 and changes nothing", rc == 1 and "1.0.1" in txt and d.locked(name) == "1.0.0", txt)
    d.says()  # the server has loaded the new policy; only the lockfile changes next
    rc, txt = d.cli("update")
    check("patch: moves to 1.0.1 only", rc == 0 and d.locked(name) == "1.0.1", txt)
    got = d.says()
    check("the running session uses the updated version on its next edit", got == ["1.0.1-acme"], got)

    policy("minor")
    rc, txt = d.cli("update")
    check("minor: an update that subscribes to prompts is held", "NEEDS REVIEW" in txt and "task_started" in txt and d.locked(name) == "1.0.1", txt)
    rc, txt = d.cli("update", "--yes")
    check("--yes accepts it", d.locked(name) == "1.1.0", txt)
    policy("latest")
    rc, txt = d.cli("update")
    check("latest: a major version is held", "major version" in txt and d.locked(name) == "1.1.0", txt)
    host.down.add("/dl/")
    shutil.rmtree(d.home / "advisors/io.acme_mcpb/2.0.0-mcpb", ignore_errors=True)
    rc, txt = d.cli("update", "--yes")
    host.down.clear()
    check("a failed download leaves the lockfile alone, and the command fails", d.locked(name) == "1.1.0" and rc != 0, f"exit {rc}: {txt}")
    rc, txt = d.cli("update", "--yes")
    got = d.says()
    check("then it updates", d.locked(name) == "2.0.0" and got == ["2.0.0-acme"], f"{txt} {got}")

    rc, txt = d.cli("remove", name)
    got = d.says()
    check("remove drops it from config, lockfile and the running session",
          not d.json("advisors.lock")["advisors"] and not d.json("config.json")["advisors"] and got == [], f"{txt} {got}")
    d.close()


def rejected(out, host):
    d = Dev(out, host)
    before = (d.repo / ".skill-issue/config.json").read_text()
    for kind, why in (("badsha", "sha256 mismatch"), ("nosha", "no fileSha256"), ("plain", 'no "review" tool')):
        rc, txt = d.cli("add", f"io.acme/{kind}", "--registry", host.url)
        check(f"add refuses {kind}: {why}", rc != 0 and why in txt, txt)
    check("a refused add leaves config and lockfile untouched", (d.repo / ".skill-issue/config.json").read_text() == before
          and not (d.repo / ".skill-issue/advisors.lock").exists())


def user_level(out, host):
    d = Dev(out, host)
    rc, txt = d.cli("add", "io.acme/mcpb", "--user", "--version", "1.0.0", "--registry", host.url)
    got = d.says()
    check("--user installs for every repo and leaves this one untouched", rc == 0 and got == ["1.0.0-acme"]
          and (d.home / "advisors.lock").exists() and not (d.repo / ".skill-issue/advisors.lock").exists(), f"{txt} {got}")
    (d.repo / "services/billing/.skill-issue").mkdir(parents=True)
    r = sh([BIN, "add", "io.acme/mcpb", "--name", "b", "--version", "1.0.1", "--registry", host.url], d.repo / "services/billing", d.env)
    check("inside a package, add writes to that package", (d.repo / "services/billing/.skill-issue/advisors.lock").exists()
          and not (d.repo / ".skill-issue/advisors.lock").exists(), r.stdout + r.stderr)
    d.close()


if __name__ == "__main__":
    ap = argparse.ArgumentParser()
    ap.add_argument("--out", required=True)
    a = ap.parse_args()
    host = Host()
    for kind in ("mcpb", "npm", "pypi"):
        lifecycle(a.out, host, kind)
    updates(a.out, host)
    rejected(a.out, host)
    user_level(a.out, host)
    check.done()
