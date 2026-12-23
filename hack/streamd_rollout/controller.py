"""Single-writer shadow release gateway. No kubeconfig or production write path."""

import hashlib
import json
import sqlite3
import time
from contextlib import closing, contextmanager


def canonical(data):
    return json.dumps(
        data, ensure_ascii=False, sort_keys=True, separators=(",", ":"), allow_nan=False
    ).encode()


def digest(data):
    return hashlib.sha256(canonical(data)).hexdigest()


class Blocked(Exception):
    """State transition denied. A rejected request does not authorize side effects."""


def require(ok, reason):
    if not ok:
        raise Blocked(reason)


class Gateway:
    """One persistent database per cluster / namespace / DaemonSet.

    Commit is the admission boundary for simulated operations. Only accepted
    operations may finish after pause. The shadow log is never a live work queue.
    """

    def __init__(self, path, clock=time.time):
        self.path, self.clock = path, clock
        with closing(sqlite3.connect(path)) as db:
            db.executescript("""
            CREATE TABLE IF NOT EXISTS release(singleton INTEGER PRIMARY KEY CHECK(singleton=1),
              plan BLOB, receipt BLOB, epoch INTEGER, holder TEXT, until_ts INTEGER,
              stage INTEGER, phase TEXT, first INTEGER, stable INTEGER, rev INTEGER,
              last_request TEXT, reason TEXT);
            CREATE TABLE IF NOT EXISTS pin(uid TEXT PRIMARY KEY, name TEXT UNIQUE,
              pos INTEGER UNIQUE, zone TEXT, original TEXT, image TEXT, pod TEXT UNIQUE,
              phase TEXT, changed INTEGER);
            CREATE TABLE IF NOT EXISTS event(seq INTEGER PRIMARY KEY, ts INTEGER,
              epoch INTEGER, action TEXT, details BLOB);
            CREATE TABLE IF NOT EXISTS consumed(stage INTEGER PRIMARY KEY, decision TEXT UNIQUE);
            """)

            db.execute("BEGIN IMMEDIATE")
            columns = {row[1] for row in db.execute("PRAGMA table_info(release)")}
            if "recheck_offset" not in columns:
                db.execute("ALTER TABLE release ADD COLUMN recheck_offset INTEGER")
            if "restart_baseline" not in columns:
                db.execute("ALTER TABLE release ADD COLUMN restart_baseline BLOB")
            db.commit()

    @contextmanager
    def tx(self):
        with closing(sqlite3.connect(self.path, timeout=10)) as db, db:
            db.row_factory = sqlite3.Row
            db.execute("BEGIN IMMEDIATE")
            yield db, int(self.clock())

    def initialize(self, plan, receipt):
        require(
            receipt["id"] == plan["id"]
            and receipt["plan_hash"] == digest(plan)
            and receipt["policy"] == "streamd-shadow-v1",
            "invalid preflight",
        )
        nodes = plan["nodes"]
        require(
            len(nodes) > 500 and all(n["old"] != plan["target"] for n in nodes),
            "nonzero rollout or too few nodes",
        )
        with self.tx() as (db, now):
            db.execute(
                """INSERT INTO release(singleton,plan,receipt,epoch,holder,until_ts,
                  stage,phase,first,stable,rev,last_request,reason) VALUES
                (1,?,?,0,'',0,1,'APPLY',0,0,0,'','')""",
                (canonical(plan), canonical(receipt)),
            )
            for i, n in enumerate(nodes + plan.get("excluded", [])):
                db.execute(
                    "INSERT INTO pin VALUES(?,?,?,?,?,?,?,?,?)",
                    (
                        n["uid"],
                        n["name"],
                        i,
                        n["group"],
                        n["old"],
                        n["old"],
                        n["pod"],
                        "OLD" if i < len(nodes) else "EXCLUDED",
                        now,
                    ),
                )

    def status(self):
        with self.tx() as (db, _):
            r = dict(db.execute("SELECT * FROM release").fetchone())
            r.pop("plan")
            r.pop("receipt")
            r.pop("restart_baseline")
            r["counts"] = dict(db.execute("SELECT phase,count(*) FROM pin GROUP BY phase"))
            return r

    @staticmethod
    def log(db, now, epoch, action, details):
        db.execute(
            "INSERT INTO event(ts,epoch,action,details) VALUES(?,?,?,?)",
            (now, epoch, action, canonical(details)),
        )

    def lease(self, holder):
        with self.tx() as (db, now):
            r = db.execute("SELECT * FROM release").fetchone()
            require(holder and (r["until_ts"] <= now or holder == r["holder"]), "lease busy")
            epoch = r["epoch"]
            if r["until_ts"] <= now:
                if epoch and r["phase"] not in ("DONE", "PAUSED", "ROLLED_BACK"):
                    self._pause(db, now, "lease lost")
                epoch += 1
            db.execute("UPDATE release SET holder=?,until_ts=?,epoch=?", (holder, now + 60, epoch))
            return epoch

    def fence(self, db, now, lease, phases):
        r = db.execute("SELECT * FROM release").fetchone()
        require((r["holder"], r["epoch"]) == lease and now < r["until_ts"], "stale lease")
        require(r["phase"] in phases, "not in " + str(phases))
        return r

    def _pause(self, db, now, reason):
        r = db.execute("SELECT epoch,phase FROM release").fetchone()
        require(r["phase"] not in ("DONE", "ROLLED_BACK") and reason, "invalid pause")
        db.execute("UPDATE release SET phase='PAUSED',reason=?", (reason,))
        db.execute("UPDATE pin SET phase='RESTORE' WHERE phase='DRAIN'")
        self.log(db, now, r["epoch"], "pause", reason)

    def pause(self, reason, lease=None):
        with self.tx() as (db, now):
            if lease:
                self.fence(db, now, lease, ("OBSERVE", "EVALUATE"))
            self._pause(db, now, reason)

    def resume(self, lease, reason, *, same_window=False):
        """Explicit operator action. A late-data recheck keeps the original observation."""

        with self.tx() as (db, now):
            r = self.fence(db, now, lease, ("PAUSED",))
            require(
                reason
                and not db.execute(
                    "SELECT 1 FROM pin WHERE phase IN ('RESTORE','INFLIGHT')"
                ).fetchone(),
                "reconcile before resume",
            )
            if r["last_request"]:
                pending = self._last_report_request(db)
                prior = self._last_decision(db, r)
                require(
                    prior
                    and pending["incident"]
                    and digest(pending) == r["last_request"]
                    and self._rejected_window(pending["stable"], pending["offset"], prior),
                    "reconcile outstanding report before resume",
                )
                # This incident could never have been committed by Reports.submit.
                self._cancel_report(db, now, r, "incident window rejected by report policy")
            last = db.execute(
                "SELECT action FROM event WHERE action IN ('resume','rollback') "
                "ORDER BY seq DESC LIMIT 1"
            ).fetchone()
            require(not last or last[0] != "rollback", "continue rollback only")
            if same_window:
                require(
                    r["rev"] and r["stable"] and r["restart_baseline"] and r["reason"].endswith("HOLD"),
                    "same-window recheck requires HOLD and a restart baseline",
                )
                previous = self._last_report_request(db)
                require(
                    previous["stage"] == r["stage"]
                    and previous["revision"] == r["rev"]
                    and previous["stable"] == r["stable"],
                    "previous window unavailable",
                )
                db.execute(
                    "UPDATE release SET phase='OBSERVE',reason='',recheck_offset=?",
                    (previous["offset"],),
                )
            else:
                db.execute(
                    "UPDATE release SET phase='APPLY',reason='',stable=0,recheck_offset=NULL,restart_baseline=NULL"
                )
            self.log(db, now, r["epoch"], "resume", reason)

    @staticmethod
    def target(db, stage):
        return (
            0,
            1,
            5,
            25,
            125,
            500,
            db.execute("SELECT count(*) FROM pin WHERE phase!='EXCLUDED'").fetchone()[0],
        )[stage]

    def drain(self, lease, uid, budget, *, rollback=False):
        """budget includes available slots AFTER natural faults, BEFORE pending drains."""
        with self.tx() as (db, now):
            mode = "ROLLBACK" if rollback else "APPLY"
            r = self.fence(db, now, lease, (mode,))
            if not rollback and r["stage"] > 1 and not r["first"]:
                last = json.loads(
                    db.execute(
                        "SELECT details FROM event WHERE action='decision' ORDER BY seq DESC LIMIT 1"
                    ).fetchone()[0]
                )
                if not last["created"] <= now < last["expires"]:
                    # No node in this stage has been touched. Require a fresh prior revision.
                    db.execute("DELETE FROM consumed WHERE stage=?", (last["stage"],))
                    db.execute(
                        "UPDATE release SET stage=?,first=?,rev=?,stable=?",
                        (last["stage"], last["first"], last["revision"], last["stable"]),
                    )
                    self._pause(db, now, "authorization expired before first drain")
                    return False
            n = db.execute("SELECT * FROM pin WHERE uid=?", (uid,)).fetchone()
            require(
                n
                and n["phase"] == ("NEW" if rollback else "OLD")
                and n["pos"] < self.target(db, r["stage"]),
                "not eligible",
            )
            pending = list(
                db.execute("SELECT zone FROM pin WHERE phase IN ('DRAIN','RESTORE','INFLIGHT')")
            )
            require(
                0 <= now - budget["at"] <= 15
                and len(pending) < min(5, budget["global"])
                and sum(p[0] == n["zone"] for p in pending) < budget["zones"].get(n["zone"], 0),
                "capacity unavailable",
            )
            db.execute("UPDATE pin SET phase='DRAIN',changed=? WHERE uid=?", (now, uid))
            db.execute("UPDATE release SET first=? WHERE first=0", (now,))
            self.log(db, now, r["epoch"], "drain", dict(uid=uid, pod=n["pod"], mode=mode))
            return True

    def replace(self, lease, uid, proof):
        with self.tx() as (db, now):
            r = self.fence(db, now, lease, ("APPLY", "ROLLBACK"))
            n = db.execute("SELECT * FROM pin WHERE uid=?", (uid,)).fetchone()
            require(n and n["phase"] == "DRAIN", "not draining or already accepted")
            plan = json.loads(r["plan"])
            if (
                proof.get("pod") != n["pod"]
                or proof.get("ds_uid") != plan["ds_uid"]
                or proof.get("generation") != plan["generation"]
                or proof.get("node_uid") != uid
                or type(proof.get("connections")) is not int
                or proof["connections"] != 0
                or not all(proof.get(k) is True for k in ("unscheduled", "edge_online", "capacity"))
                or not n["changed"] <= proof.get("at", 0) <= now
                or now - proof["at"] > 15
                or now - n["changed"] > 300
            ):
                self._pause(db, now, "drain proof invalid or timeout")
                return False
            image = n["original"] if r["phase"] == "ROLLBACK" else plan["target"]
            # Pin and accept the UID-conditional replacement in the same transaction.
            db.execute(
                "UPDATE pin SET phase='INFLIGHT',image=?,changed=? WHERE uid=?", (image, now, uid)
            )
            self.log(db, now, r["epoch"], "replace", dict(proof=proof, image=image))
            return True

    def reconcile(self, lease, uid, proof):
        with self.tx() as (db, now):
            r = self.fence(db, now, lease, ("APPLY", "PAUSED", "ROLLBACK"))
            n = db.execute("SELECT * FROM pin WHERE uid=?", (uid,)).fetchone()
            require(n, "unknown node")
            natural = n["phase"] in ("OLD", "NEW")
            if natural:
                require(r["phase"] in ("PAUSED", "ROLLBACK"), "pause before reconciling a rebuilt Pod")
            else:
                require(n["phase"] in ("RESTORE", "INFLIGHT"), "no pending action")
            rebuilt = proof.get("pod") != n["pod"]
            planned = n["phase"] == "INFLIGHT"
            if rebuilt and not planned:
                plan = json.loads(r["plan"])
                require(
                    proof.get("old_pod") == n["pod"]
                    and proof.get("ds_uid") == plan["ds_uid"]
                    and proof.get("generation") == plan["generation"],
                    "natural rebuild identity unproven",
                )
            if (
                proof.get("node_uid") != uid
                or proof.get("image") != n["image"]
                or not proof.get("pod")
                or ((natural or planned) and not rebuilt)
                or not n["changed"] <= proof.get("at", 0) <= now
                or now - proof["at"] > 15
                or (rebuilt and proof.get("old_exited") is not True)
                or not all(
                    proof.get(k) is True
                    for k in ("edge_online", "ready", "serving", "probe", "scheduled", "traffic")
                )
            ):
                self._pause(db, now, "replacement or traffic recovery unproven")
                return False
            phase = "OLD" if n["image"] == n["original"] else "NEW"
            db.execute(
                "UPDATE pin SET pod=?,phase=?,changed=? WHERE uid=?", (proof["pod"], phase, now, uid)
            )
            if rebuilt and not planned:
                db.execute("UPDATE release SET stable=0,recheck_offset=NULL,restart_baseline=NULL")
            self.log(db, now, r["epoch"], "reconcile", proof)
            return True

    def stabilize(self, lease, snapshot):
        with self.tx() as (db, now):
            r = self.fence(db, now, lease, ("APPLY",))
            target = self.target(db, r["stage"])
            require(
                not db.execute("SELECT 1 FROM pin WHERE pos<? AND phase!='NEW'", (target,)).fetchone(),
                "stage incomplete",
            )
            rows = self._observe(db, now, r, snapshot, latest_since=now)
            baseline = {uid: [row["pod"], row["restarts"]] for uid, row in rows.items()}
            prior = self._last_decision(db, r)
            stable = max(now + 60, prior["end"]) if prior else now + 60
            db.execute(
                "UPDATE release SET phase='OBSERVE',stable=?,restart_baseline=?",
                (stable, canonical(baseline)),
            )
            return stable

    @staticmethod
    def _last_decision(db, release):
        if not release["rev"]:
            return None
        row = db.execute(
            "SELECT details FROM event WHERE action='decision' ORDER BY seq DESC LIMIT 1"
        ).fetchone()
        prior = json.loads(row[0]) if row else None
        require(
            prior and (prior["stage"], prior["revision"]) == (release["stage"], release["rev"]),
            "prior decision missing",
        )
        return prior

    @staticmethod
    def _rejected_window(stable, offset, prior):
        # Keep the permanent recheck restrictions in sync with Reports.submit.
        start = ((stable + 299) // 300 + offset) * 300
        return (
            stable < prior["stable"]
            or start < prior["start"]
            or (prior["verdict"] == "FAIL" and start < prior["end"])
        )

    def _cancel_report(self, db, now, release, reason):
        self.log(
            db,
            now,
            release["epoch"],
            "cancel_report",
            {
                "request_hash": release["last_request"],
                "stage": release["stage"],
                "revision": release["rev"] + 1,
                "reason": reason,
            },
        )
        db.execute("UPDATE release SET last_request=''")

    @staticmethod
    def _last_report_request(db):
        row = db.execute(
            "SELECT details FROM event WHERE action='request' ORDER BY seq DESC LIMIT 1"
        ).fetchone()
        require(row, "report request unavailable")
        return json.loads(row[0])

    def pending_request(self, lease):
        with self.tx() as (db, now):
            release = self.fence(db, now, lease, ("EVALUATE", "PAUSED"))
            require(release["last_request"], "no pending report")
            req = self._last_report_request(db)
            require(digest(req) == release["last_request"], "request changed")
            return req

    def pause_evaluation(self, lease, req, reason):
        with self.tx() as (db, now):
            release = db.execute("SELECT * FROM release").fetchone()
            if (
                (release["holder"], release["epoch"]) == lease
                and now < release["until_ts"]
                and release["phase"] == "EVALUATE"
                and release["last_request"] == digest(req)
            ):
                self._pause(db, now, reason)

    @staticmethod
    def window(release, offset=None):
        fixed = release["recheck_offset"]
        if offset is None:
            offset = 0 if fixed is None else fixed
        require(
            type(offset) is int and 0 <= offset <= 3 and (offset == 0 or release["rev"] > 0),
            "invalid bucket",
        )
        require(fixed is None or offset == fixed, "same-window recheck cannot change offset")
        stable = release["stable"] or release["first"] + 60
        start = ((stable + 299) // 300 + offset) * 300
        return stable, offset, start + 300

    def inspect(self, lease, snapshot):
        with self.tx() as (db, now):
            release = self.fence(db, now, lease, ("OBSERVE",))
            rows = self._observe(db, now, release, snapshot, latest_since=release["stable"] - 60)
            self._check_restart_baseline(release, rows)
            _, _, end = self.window(release)
            return rows, now, end + 90

    @staticmethod
    def _observe(db, now, release, snapshot, *, latest_since):
        from identity import observe

        require(type(snapshot["at"]) is int and 0 <= now - snapshot["at"] <= 30, "stale snapshot")
        require(not snapshot.get("alarm"), "external alarm")
        rows = observe(json.loads(release["plan"]), **snapshot["inventory"])
        for pin in db.execute("SELECT * FROM pin WHERE phase!='EXCLUDED'"):
            row = rows[pin["uid"]]
            require(
                row["image"] == pin["image"]
                and row["pod"] == pin["pod"]
                and type(row["restarts"]) is int
                and row["restarts"] >= 0
                and row["since"] <= latest_since
                and snapshot["at"] - 30 <= row["until"] <= now
                and not row.get("fault")
                and all(row.get(k) is True for k in ("probe", "ready", "serving", "heartbeat")),
                "unstable node " + pin["uid"],
            )
        return rows

    @staticmethod
    def _check_restart_baseline(release, rows):
        require(release["restart_baseline"], "restart baseline missing")
        baseline = json.loads(release["restart_baseline"])
        require(rows.keys() == baseline.keys(), "observation does not cover the restart baseline")
        for uid, row in rows.items():
            require(
                [row.get("pod"), row.get("restarts")] == baseline[uid],
                "Pod or restart count changed during observation: " + uid,
            )

    def request(self, lease, observed, *, reason="", offset=None, incident=""):
        with self.tx() as (db, now):
            r = self.fence(db, now, lease, ("OBSERVE", "PAUSED") if incident else ("OBSERVE",))
            stable, offset, end = self.window(r, offset)
            if not incident:
                require(now >= end + 90, "window not complete")
                self._check_restart_baseline(r, observed)
                for n in db.execute("SELECT * FROM pin WHERE phase!='EXCLUDED'"):
                    row = observed.get(n["uid"], {})
                    if (
                        row.get("image") != n["image"]
                        or row.get("pod") != n["pod"]
                        or row.get("since", now) > stable - 60
                        or row.get("until", 0) < end
                        or row.get("fault")
                    ):
                        incident = "identity, stability or health drift: " + n["uid"]
                        break
            if incident:
                prior = self._last_decision(db, r)
                if not r["first"] or (
                    prior
                    and (
                        not r["stable"]
                        or now < end + 90
                        or self._rejected_window(stable, offset, prior)
                    )
                ):
                    self._pause(db, now, incident)
                    self.log(
                        db,
                        now,
                        r["epoch"],
                        "incident",
                        {"stage": r["stage"], "reason": reason, "fault": incident},
                    )
                    return None
            req = dict(
                json.loads(r["receipt"]),
                stage=r["stage"],
                revision=r["rev"] + 1,
                first=r["first"],
                stable=stable,
                offset=offset,
                observed=observed,
                reason=reason,
                operator=lease[0],
                incident=incident,
            )
            require(
                not r["last_request"] and r["first"] and (not r["rev"] or reason),
                "missing timestamp or review reason",
            )
            db.execute("UPDATE release SET phase='EVALUATE',last_request=?", (digest(req),))
            self.log(db, now, r["epoch"], "request", req)
            return req

    def decide(self, lease, summary, readable, *, read_snapshot=None):
        with self.tx() as (db, now):
            r = self.fence(db, now, lease, ("EVALUATE", "PAUSED"))
            receipt = json.loads(r["receipt"])
            require(
                all(summary[k] == v for k, v in receipt.items())
                and summary["shadow"] is True
                and summary["stage"] == r["stage"]
                and summary["revision"] == r["rev"] + 1
                and summary["request_hash"] == r["last_request"],
                "decision mismatch",
            )
            req = self._last_report_request(db)
            db.execute("UPDATE release SET rev=rev+1,last_request=''")
            self.log(db, now, r["epoch"], "decision", summary)
            if r["phase"] == "PAUSED":
                # Lost response after pause: reconcile its revision, never release.
                return False
            if (
                summary["verdict"] != "PASS"
                or not readable
                or not summary["created"] <= now < summary["expires"]
            ):
                self._pause(db, now, "report missing, expired or " + summary["verdict"])
                return False
            try:
                require(read_snapshot is not None and not req["incident"], "fresh snapshot required")
                snapshot = read_snapshot()
                now = int(self.clock())
                self.fence(db, now, lease, ("EVALUATE",))
                require(now < summary["expires"], "report expired")
                rows = self._observe(db, now, r, snapshot, latest_since=r["stable"] - 60)
                self._check_restart_baseline(r, rows)
                _, _, end = self.window(r, req["offset"])
                for uid, row in rows.items():
                    previous = req["observed"][uid]
                    require(
                        row["until"] >= max(end, previous["until"])
                        and row["restarts"] == previous["restarts"]
                        and row["since"] <= previous["until"],
                        "continuity changed: " + uid,
                    )
            except (Blocked, OSError, ValueError, KeyError, TypeError) as err:
                self._pause(db, now, "final observation failed: " + str(err))
                return False
            db.execute("INSERT INTO consumed VALUES(?,?)", (r["stage"], digest(summary)))
            if r["stage"] == 6:
                db.execute("UPDATE release SET phase='DONE'")
            else:
                db.execute("""UPDATE release SET phase='APPLY',stage=stage+1,first=0,
                           stable=0,rev=0,last_request='',recheck_offset=NULL,restart_baseline=NULL""")
            return True

    def rollback(self, lease, reason):
        with self.tx() as (db, now):
            r = self.fence(db, now, lease, ("PAUSED",))
            require(
                reason
                and not db.execute(
                    "SELECT 1 FROM pin WHERE phase IN ('INFLIGHT','RESTORE')"
                ).fetchone(),
                "rollback needs reconciliation and authorization",
            )
            if r["last_request"]:
                self._cancel_report(db, now, r, reason)
            db.execute("UPDATE release SET phase='ROLLBACK',recheck_offset=NULL,restart_baseline=NULL")
            self.log(db, now, r["epoch"], "rollback", reason)

    def finish_rollback(self, lease):
        with self.tx() as (db, now):
            self.fence(db, now, lease, ("ROLLBACK",))
            require(
                not db.execute(
                    "SELECT 1 FROM pin WHERE phase NOT IN ('OLD','EXCLUDED') OR image!=original"
                ).fetchone(),
                "rollback incomplete",
            )
            db.execute("UPDATE release SET phase='ROLLED_BACK'")

    def pinned(self, ds_uid, name, uid):
        with self.tx() as (db, _):
            plan = json.loads(db.execute("SELECT plan FROM release").fetchone()[0])
            row = db.execute("SELECT image FROM pin WHERE uid=? AND name=?", (uid, name)).fetchone()
            require(ds_uid == plan["ds_uid"] and row, "unknown daemonset or node identity")
            return row[0]
