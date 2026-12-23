"""Monitor one shadow stage from a refreshed, atomic KE snapshot file."""

import argparse
import json
import os
from pathlib import Path
from threading import Event, Thread

from controller import Blocked, Gateway
from shadow import Client, deliver, load_snapshot


def watch(gateway, lease, reports, path, reason=""):
    stop = Event()

    def renew():
        while not stop.wait(15):
            try:
                with gateway.tx() as (db, now):
                    gateway.fence(db, now, lease, ("OBSERVE", "EVALUATE"))
                    db.execute("UPDATE release SET until_ts=?", (now + 60,))
            except Exception:
                stop.set()

    keeper = Thread(target=renew, daemon=True)
    keeper.start()
    try:
        while not stop.is_set():
            try:
                rows, now, due = gateway.inspect(lease, load_snapshot(path))
            except Exception as err:
                gateway.pause("observation failed: " + str(err), lease)
                req = gateway.request(
                    lease,
                    {},
                    incident=str(err) or "observation lost",
                    reason=reason or "observation failed",
                )
                return deliver(gateway, lease, reports, req)
            if now >= due:
                req = gateway.request(lease, rows, reason=reason)
                return deliver(gateway, lease, reports, req, read_snapshot=lambda: load_snapshot(path))
            stop.wait(min(10, due - now))
        raise Blocked("lease lost")
    finally:
        stop.set()
        keeper.join()


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("db")
    parser.add_argument("snapshot", type=Path)
    parser.add_argument("holder")
    parser.add_argument("epoch", type=int)
    parser.add_argument("--reason", default="")
    args = parser.parse_args()
    g = Gateway(args.db)
    client = Client(os.environ["STREAMD_SHADOW_URL"], os.environ["STREAMD_SHADOW_TOKEN"])
    passed = watch(g, (args.holder, args.epoch), client, args.snapshot, args.reason)
    print(json.dumps(g.status(), ensure_ascii=False))
    raise SystemExit(0 if passed else 1)
