"""Shadow-only release client. Reads JSON from stdin, emits JSON to stdout."""

import argparse
import hashlib
import json
import os
import sys
from pathlib import Path
from urllib.parse import urlsplit
from urllib.request import Request, urlopen

from controller import Gateway, canonical, require


class Client:
    def __init__(self, url, token):
        parsed = urlsplit(url)
        require(
            parsed.scheme == "https"
            or (parsed.scheme == "http" and parsed.hostname in ("localhost", "127.0.0.1", "::1")),
            "TLS required",
        )
        self.url = url.rstrip("/") + "/v2/streamd/"
        self.headers = {"Authorization": "Bearer " + token, "Content-Type": "application/json"}

    def call(self, path, data=None):
        req = Request(self.url + path, None if data is None else canonical(data), self.headers)
        with urlopen(req, timeout=300) as response:
            return response.read()

    def freeze(self, plan):
        return json.loads(self.call("plans", plan))

    def submit(self, req):
        return json.loads(self.call("reports", req))

    def get(self, key, stage):
        path = f"reports/{key}/{stage}"
        latest = json.loads(self.call(path))
        return latest, self.call(path + f"?revision={latest['revision']}&html=1")


def deliver(gateway, lease, reports, req, *, read_snapshot=None):
    if req is None:
        return False
    try:
        summary = reports.submit(req)
        latest, page = reports.get(req["id"], req["stage"])
        require(latest == summary, "superseded revision")
        verified_page = readable(latest, page)
    except Exception:
        gateway.pause_evaluation(lease, req, "could not submit or read the report")
        raise
    return gateway.decide(lease, latest, verified_page, read_snapshot=read_snapshot)


def load_snapshot(path):
    return json.loads(Path(path).read_bytes())


def run_report(gateway, lease, reports, action, data):
    path = data.pop("snapshot_path", None)
    read_snapshot = (lambda: load_snapshot(path)) if path else None
    if action == "retry":
        req = gateway.pending_request(lease)
    else:
        if not data.get("incident"):
            require(read_snapshot, "snapshot_path is required for rechecking at release")
            snapshot = data.pop("snapshot", None)
            try:
                rows, _, _ = gateway.inspect(
                    lease, snapshot if snapshot is not None else read_snapshot()
                )
            except Exception:
                gateway.pause("KE observation mismatch", lease)
                raise
            data["observed"] = rows
        req = gateway.request(lease, **data)
    return deliver(gateway, lease, reports, req, read_snapshot=read_snapshot)


def readable(latest, page):
    if isinstance(page, str):
        page = page.encode()
    return bool(page) and hashlib.sha256(page).hexdigest() == latest["page_hash"]


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("db")
    parser.add_argument(
        "action",
        choices=[
            "init",
            "status",
            "lease",
            "drain",
            "replace",
            "reconcile",
            "stabilize",
            "pause",
            "resume",
            "rollback",
            "finish_rollback",
            "report",
            "retry",
        ],
    )
    args = parser.parse_args()
    os.umask(0o077)
    g = Gateway(args.db)
    action = args.action
    if action == "status":
        return g.status()
    data = json.load(sys.stdin)
    if action in ("init", "report", "retry"):
        client = Client(os.environ["STREAMD_SHADOW_URL"], os.environ["STREAMD_SHADOW_TOKEN"])
    if action == "init":
        g.initialize(data, client.freeze(data))
    elif action == "lease":
        return {"epoch": g.lease(data["holder"])}
    elif action == "pause":
        g.pause(data["reason"])
    else:
        lease = (data.pop("holder"), data.pop("epoch"))
        if action in ("report", "retry"):
            run_report(g, lease, client, action, data)
        elif action == "stabilize":
            g.stabilize(lease, load_snapshot(data["snapshot_path"]))
        else:
            getattr(g, action)(lease, **data)
    return g.status()


if __name__ == "__main__":
    print(json.dumps(main(), ensure_ascii=False))
