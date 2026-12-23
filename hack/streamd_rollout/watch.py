"""Monitor one shadow stage from a refreshed, atomic KE snapshot file."""

import argparse
import json
import os
from pathlib import Path
from threading import Event, Thread

from controller import Blocked, Gateway, require
from identity import observe
from shadow import Client, deliver, readable


def inspect(gateway, lease, snapshot, phase="OBSERVE"):
    """Recheck inventory, actual images and continuity every poll, including ingestion lag."""
    with gateway.tx() as (db, now):
        r = gateway.fence(db, now, lease, (phase,))
        plan = json.loads(r["plan"])
        pins = {n["uid"]: n for n in db.execute("SELECT * FROM pin WHERE phase!='EXCLUDED'")}
    require(0 <= now - snapshot["at"] <= 30, "stale snapshot")
    require(not snapshot.get("alarm"), "external alarm")
    rows = observe(plan, **snapshot["inventory"])
    for uid, n in pins.items():
        row = rows[uid]
        require(
            row["image"] == n["image"]
            and row["pod"] == n["pod"]
            and row["since"] <= r["stable"] - 60
            and snapshot["at"] - 30 <= row["until"] <= now
            and not row.get("fault")
            and all(row.get(k) is True for k in ("probe", "ready", "serving", "heartbeat")),
            "unstable node " + uid,
        )
    return rows, now, ((r["stable"] + 299) // 300) * 300 + 390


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
                rows, now, due = inspect(gateway, lease, json.loads(path.read_bytes()))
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
                try:
                    summary = reports.submit(req)
                    latest, page = reports.get(req["id"], req["stage"])
                    require(latest == summary, "stale report")
                    # Catch changes while VM queries or publishing were in flight.
                    inspect(gateway, lease, json.loads(path.read_bytes()), "EVALUATE")
                except Exception:
                    gateway.pause("report publication or final inventory check failed", lease)
                    raise
                return gateway.decide(lease, latest, readable(latest, page))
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
