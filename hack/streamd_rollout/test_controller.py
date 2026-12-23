import hashlib
import json
import tempfile
import unittest
from pathlib import Path
from unittest.mock import Mock

from controller import Blocked, Gateway, digest
from identity import admission, observe
from rehearse import NEW, OLD, inventory, replace, snapshot
from shadow import deliver, run_report
from watch import watch


class GateTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.path = Path(tmp.name) / "ke.db"
        self.now = 1800000090
        self.g = Gateway(self.path, lambda: self.now)
        self.nodes = inventory(506)
        self.plan = dict(
            id="test",
            ds_uid="lab",
            generation=1,
            baseline_end=self.now - 90,
            nodes=self.nodes[:505],
            excluded=self.nodes[505:],
            target=NEW,
        )
        self.receipt = dict(id="test", plan_hash=digest(self.plan), policy="streamd-shadow-v1")
        self.g.initialize(self.plan, self.receipt)
        self.lease = ("a", self.g.lease("a"))
        self.uid = self.nodes[0]["uid"]
        self.budget = {"at": self.now, "global": 5, "zones": {"lab": 1}}
        self.proof = dict(
            ds_uid="lab",
            generation=1,
            node_uid=self.uid,
            pod="old-0",
            connections=0,
            edge_online=True,
            capacity=True,
            unscheduled=True,
            at=self.now,
        )

    def test_preaccept_pause_and_restore(self):
        g = self.g
        g.drain(self.lease, self.uid, self.budget)
        g.pause("alarm")
        with self.assertRaises(Blocked):
            g.replace(self.lease, self.uid, self.proof)
        self.assertEqual(g.pinned("lab", "node-0", self.uid), OLD)
        with self.assertRaises(Blocked):
            g.resume(self.lease, "check")
        g.reconcile(
            self.lease,
            self.uid,
            dict(
                self.proof,
                image=OLD,
                scheduled=True,
                traffic=True,
                ready=True,
                probe=True,
                serving=True,
            ),
        )
        g.resume(self.lease, "verified")
        self.assertEqual(g.status()["phase"], "APPLY")

    def test_accepted_lost_response_takeover(self):
        g = self.g
        g.drain(self.lease, self.uid, self.budget)
        self.assertTrue(g.replace(self.lease, self.uid, self.proof))
        self.now += 61
        new = Gateway(self.path, lambda: self.now)
        lease = ("b", new.lease("b"))
        self.assertEqual(new.status()["phase"], "PAUSED")
        for worker in (lease, self.lease):
            with self.assertRaises(Blocked):
                new.replace(worker, self.uid, self.proof)
        self.assertEqual(new.pinned("lab", "node-0", self.uid), NEW)
        self.assertFalse(new.reconcile(lease, self.uid, dict(self.proof, image=NEW)))
        self.assertTrue(
            new.reconcile(
                lease,
                self.uid,
                dict(
                    self.proof,
                    at=self.now,
                    image=NEW,
                    pod="new",
                    scheduled=True,
                    traffic=True,
                    ready=True,
                    probe=True,
                    serving=True,
                    old_exited=True,
                ),
            )
        )
        with new.tx() as (db, _):
            self.assertEqual(
                db.execute("SELECT count(*) FROM event WHERE action='replace'").fetchone()[0], 1
            )

    def test_unproven_drain(self):
        self.g.drain(self.lease, self.uid, self.budget)
        self.assertFalse(self.g.replace(self.lease, self.uid, dict(self.proof, connections=1)))
        self.assertEqual(self.g.status()["counts"]["RESTORE"], 1)

    def test_quota_and_capacity(self):
        for uid, budget in (("uid-1", self.budget), (self.uid, dict(self.budget, zones={"lab": 0}))):
            with self.assertRaises(Blocked):
                self.g.drain(self.lease, uid, budget)

    def test_rollback(self):
        replace(self.g, self.lease, self.nodes[0], self.now)
        self.g.pause("fault")
        self.g.rollback(self.lease, "approved rehearsal")
        replace(self.g, self.lease, self.nodes[0], self.now, rollback=True)
        self.g.finish_rollback(self.lease)
        self.assertEqual(self.g.pinned("lab", "node-0", self.uid), OLD)

    def test_rebuild_and_dependency_outage(self):
        replace(self.g, self.lease, self.nodes[0], self.now)
        self.g.pause("test rebuild")
        for index, expected in [(0, NEW), (1, OLD), (505, OLD)]:
            node = self.nodes[index]
            spec = dict(containers=[dict(name="miku-streamd", image="unexpected")])
            pod = dict(
                spec=spec,
                metadata={"ownerReferences": [dict(controller=True, kind="DaemonSet", uid="lab")]},
            )
            spec["affinity"] = {
                "nodeAffinity": {
                    "requiredDuringSchedulingIgnoredDuringExecution": {
                        "nodeSelectorTerms": [
                            {
                                "matchFields": [
                                    {"key": "metadata.name", "operator": "In", "values": [node["name"]]}
                                ]
                            }
                        ]
                    }
                }
            }
            lookup = lambda name: node["uid"]
            self.assertEqual(admission(self.g, pod, lookup)["patch"][0]["value"], expected)
            self.assertFalse(admission(self.g, pod, lookup, validate=True)["allowed"])
            self.assertFalse(admission(self.g, pod, lambda _: "wrong")["allowed"])
            self.assertFalse(admission(None, pod, lookup)["allowed"])
            spec["containers"][0]["image"] = expected
            self.assertTrue(admission(self.g, pod, lookup, validate=True)["allowed"])

    def test_snapshot_join(self):
        node = self.nodes[0]
        cond = [dict(type="Ready", status="True")]
        nodes = [
            dict(
                metadata=dict(uid=self.uid, name=node["name"]),
                status=dict(conditions=cond, nodeInfo=dict(machineID=node["machine"])),
            )
        ]
        pods = [
            dict(
                metadata=dict(
                    uid="new", ownerReferences=[dict(controller=True, kind="DaemonSet", uid="lab")]
                ),
                spec=dict(nodeName=node["name"]),
                status=dict(
                    conditions=cond,
                    containerStatuses=[
                        dict(
                            name="miku-streamd", imageID="actual", restartCount=1, state={"running": {}}
                        )
                    ],
                ),
            )
        ]
        ds = dict(
            metadata=dict(uid="lab", generation=1), spec=dict(updateStrategy={"type": "OnDelete"})
        )
        rt = [dict(id=node["name"], machineId=node["machine"], runtimeStatus="Serving")]
        args = (
            dict(self.plan, nodes=[node], excluded=[]),
            ds,
            nodes,
            pods,
            rt,
            {self.uid: dict(pod="new", restarts=1)},
            {"actual": NEW},
        )
        self.assertEqual(observe(*args)[self.uid]["image"], NEW)
        rt[0]["machineId"] = "changed"
        with self.assertRaises(Blocked):
            observe(*args)

    def ready_to_report(self):
        replace(self.g, self.lease, self.nodes[0], self.now)
        stable = self.g.stabilize(self.lease, snapshot(self.nodes, 1, self.now, self.now))
        observed = {
            n["uid"]: dict(pod=n["pod"], image=OLD, since=self.now, until=self.now + 600)
            for n in self.nodes[:505]
        }
        observed[self.uid].update(image=NEW, pod="new-" + self.uid)
        with self.assertRaises(Blocked):
            self.g.request(self.lease, observed)
        while self.now < stable + 540:
            self.now += 30
            self.g.lease("a")
        self.snapshot = snapshot(self.nodes, 1, stable - 60, self.now)
        return stable

    def decision(self):
        stable = self.ready_to_report()
        observed, _, _ = self.g.inspect(self.lease, self.snapshot)
        req = self.g.request(self.lease, observed)
        return dict(
            self.receipt,
            request_hash=digest(req),
            first=req["first"],
            stable=stable,
            end=((stable + 299) // 300 + 1) * 300,
            start=((stable + 299) // 300) * 300,
            stage=1,
            revision=1,
            verdict="PASS",
            shadow=True,
            created=self.now,
            expires=self.now + 300,
        )

    def test_once(self):
        d = self.decision()
        self.assertTrue(self.g.decide(self.lease, d, True, read_snapshot=lambda: self.snapshot))
        with self.assertRaises(Blocked):
            self.g.decide(self.lease, d, True, read_snapshot=lambda: self.snapshot)
        self.assertEqual(self.g.status()["stage"], 2)

    def test_pause_during_report(self):
        d = self.decision()
        self.g.pause("cancel")
        self.assertFalse(self.g.decide(self.lease, d, True, read_snapshot=lambda: self.snapshot))
        self.assertEqual(self.g.status()["stage"], 1)
        self.assertEqual(self.g.status()["phase"], "PAUSED")

    def test_expired(self):
        d = self.decision()
        self.assertFalse(self.g.decide(self.lease, dict(d, expires=self.now), True))
        self.assertEqual(self.g.status()["phase"], "PAUSED")

    def test_expired_before_drain(self):
        decision = self.decision()
        self.g.decide(self.lease, decision, True, read_snapshot=lambda: self.snapshot)
        for _ in range(10):
            self.now += 30
            self.g.lease("a")
        self.assertFalse(self.g.drain(self.lease, "uid-1", dict(self.budget, at=self.now)))
        self.assertEqual(self.g.status()["stage"], 1)
        self.assertEqual(self.g.status()["phase"], "PAUSED")
        self.assertEqual(self.g.status()["counts"]["NEW"], 1)

    def test_cli_report_reads_documented_snapshot(self):
        self.ready_to_report()
        reports = self.reports()
        source = self.path.with_suffix(".json")
        source.write_text(json.dumps(self.snapshot))
        self.assertTrue(
            run_report(
                self.g,
                self.lease,
                reports,
                "report",
                {
                    "snapshot": self.snapshot,
                    "snapshot_path": source,
                },
            )
        )
        self.assertEqual(self.g.status()["stage"], 2)

    def reports(self, after_submit=None):
        reports = Mock()
        page = b"<html>test</html>"

        def submit(req):
            if after_submit:
                after_submit()
            summary = dict(
                self.receipt,
                stage=req["stage"],
                revision=req["revision"],
                request_hash=digest(req),
                shadow=True,
                verdict="PASS",
                created=self.now,
                expires=self.now + 300,
                first=req["first"],
                stable=req["stable"],
                end=((req["stable"] + 299) // 300 + req["offset"] + 1) * 300,
                start=((req["stable"] + 299) // 300 + req["offset"]) * 300,
                page_hash=hashlib.sha256(page).hexdigest(),
            )
            reports.get.return_value = summary, page
            return summary

        reports.submit.side_effect = submit
        return reports

    def test_cli_retry_rechecks_snapshot_after_http(self):
        self.decision()
        source = self.path.with_suffix(".json")
        source.write_text(json.dumps(self.snapshot))

        def alarm_after_submit():
            source.write_text(json.dumps(dict(self.snapshot, alarm="new alarm")))

        self.assertFalse(
            run_report(
                self.g, self.lease, self.reports(alarm_after_submit), "retry", {"snapshot_path": source}
            )
        )
        status = self.g.status()
        self.assertEqual((status["stage"], status["phase"]), (1, "PAUSED"))
        self.assertIn("external alarm", status["reason"])

    def test_pass_without_snapshot_is_rejected(self):
        d = self.decision()
        self.assertFalse(self.g.decide(self.lease, d, True))
        self.assertEqual(self.g.status()["phase"], "PAUSED")

    def test_rebuilt_old_and_new_pods_keep_their_pins(self):
        replace(self.g, self.lease, self.nodes[0], self.now)
        self.g.pause("natural rebuild")
        for index, image in ((0, NEW), (1, OLD)):
            node = self.nodes[index]
            uid = node["uid"]
            current = "new-" + uid if index == 0 else node["pod"]
            ack = dict(
                node_uid=uid,
                ds_uid="lab",
                generation=1,
                old_pod=current,
                pod="rebuilt-" + uid,
                image=image,
                at=self.now,
                edge_online=True,
                ready=True,
                serving=True,
                probe=True,
                scheduled=True,
                traffic=True,
                old_exited=True,
            )
            with self.assertRaises(Blocked):
                self.g.reconcile(self.lease, uid, dict(ack, ds_uid="other"))
            self.assertFalse(self.g.reconcile(self.lease, uid, dict(ack, image="wrong-image")))
            self.assertTrue(self.g.reconcile(self.lease, uid, ack))
            self.assertEqual(self.g.pinned("lab", node["name"], uid), image)
        self.g.rollback(self.lease, "revert")
        self.assertTrue(self.g.drain(self.lease, self.uid, self.budget, rollback=True))
        self.assertTrue(self.g.replace(self.lease, self.uid, dict(self.proof, pod="rebuilt-uid-0")))

    def test_rollback_cancels_pending_evaluation(self):
        pending = self.decision()
        reports = Mock()
        reports.submit.side_effect = TimeoutError("QoS service unavailable")
        with self.assertRaises(TimeoutError):
            run_report(self.g, self.lease, reports, "retry", {})
        self.assertEqual(self.g.status()["phase"], "PAUSED")
        with self.assertRaisesRegex(Blocked, "reconcile outstanding report"):
            self.g.resume(self.lease, "response may have been lost")
        self.g.rollback(self.lease, "revert while QoS service is unavailable")
        self.assertEqual(self.g.status()["last_request"], "")
        with self.assertRaises(Blocked):
            self.g.decide(self.lease, pending, True)
        with self.g.tx() as (db, _):
            canceled = json.loads(
                db.execute("SELECT details FROM event WHERE action='cancel_report'").fetchone()[0]
            )
        self.assertEqual(canceled["request_hash"], pending["request_hash"])
        replace(self.g, self.lease, self.nodes[0], self.now, rollback=True)
        self.g.finish_rollback(self.lease)

    def test_watch_reuses_nonzero_offset_after_hold(self):
        d = self.decision()
        self.assertFalse(self.g.decide(self.lease, dict(d, verdict="HOLD"), True))
        self.g.resume(self.lease, "new observation")
        stable = self.g.stabilize(self.lease, snapshot(self.nodes, 1, self.now, self.now))
        offset = 2
        end = ((stable + 299) // 300 + offset + 1) * 300
        while self.now < end + 90:
            self.now = min(self.now + 30, end + 90)
            self.g.lease("a")
        snap = snapshot(self.nodes, 1, stable - 60, self.now)
        rows, _, _ = self.g.inspect(self.lease, snap)
        pending = self.g.request(self.lease, rows, reason="new window", offset=offset)
        self.assertFalse(
            self.g.decide(
                self.lease,
                dict(
                    d,
                    revision=2,
                    request_hash=digest(pending),
                    stable=stable,
                    end=end,
                    verdict="HOLD",
                ),
                True,
            )
        )
        self.g.resume(self.lease, "late samples landed", same_window=True)
        rows, _, due = self.g.inspect(self.lease, snap)
        self.assertEqual(due, end + 90)
        with self.assertRaises(Blocked):
            self.g.request(self.lease, rows, reason="wrong window", offset=0)
        path = self.path.with_suffix(".json")
        path.write_text(json.dumps(snap))
        reports = self.reports()
        self.assertTrue(watch(self.g, self.lease, reports, path, reason="check late data"))
        req = reports.submit.call_args.args[0]
        self.assertEqual((req["revision"], req["stable"], req["offset"]), (3, stable, offset))

    def test_restart_during_observation_pauses_even_if_counts_agree(self):
        self.ready_to_report()
        path = self.path.with_suffix(".json")
        initial, _, _ = self.g.inspect(self.lease, self.snapshot)
        self.assertEqual(initial[self.uid]["restarts"], 0)
        self.snapshot["inventory"]["pods"][0]["status"]["containerStatuses"][0]["restartCount"] = 1
        self.snapshot["inventory"]["evidence"][self.uid]["restarts"] = 1
        path.write_text(json.dumps(self.snapshot))
        reopened = Gateway(self.path, lambda: self.now)
        self.assertFalse(watch(reopened, self.lease, self.reports(), path))
        self.assertEqual(reopened.status()["phase"], "PAUSED")
        with reopened.tx() as (db, _):
            self.assertEqual(db.execute("SELECT count(*) FROM consumed").fetchone()[0], 0)
            request = json.loads(
                db.execute("SELECT details FROM event WHERE action='request'").fetchone()[0]
            )
        self.assertIn("restart count changed", request["incident"])

    def test_second_fault_before_stabilize_does_not_occupy_revision(self):
        d = self.decision()
        self.assertFalse(self.g.decide(self.lease, dict(d, verdict="FAIL"), True))
        self.g.resume(self.lease, "first fault fixed")
        self.g.pause("second fault")
        rejected = self.g.request(self.lease, {}, reason="second fault", incident="fault again")
        self.assertIsNone(rejected)
        self.assertEqual(self.g.status()["rev"], 1)
        self.assertEqual(self.g.status()["last_request"], "")

        self.g.resume(self.lease, "second fault fixed")
        stable = self.g.stabilize(self.lease, snapshot(self.nodes, 1, self.now, self.now))
        due = ((stable + 299) // 300 + 1) * 300 + 90
        while self.now < due:
            self.now = min(self.now + 30, due)
            self.g.lease("a")
        report_snapshot = snapshot(self.nodes, 1, stable - 60, self.now)
        rows, _, _ = self.g.inspect(self.lease, report_snapshot)
        req = self.g.request(self.lease, rows, reason="new stable window")
        self.assertEqual(req["revision"], 2)
        with self.assertRaises(Blocked):
            self.g.decide(self.lease, d, True)
        self.assertTrue(
            deliver(self.g, self.lease, self.reports(), req, read_snapshot=lambda: report_snapshot)
        )
        self.assertEqual(self.g.status()["stage"], 2)

    def test_resume_discard_only_legacy_incident_with_permanently_invalid_window(self):
        d = self.decision()
        original = self.g.pending_request(self.lease)
        self.g.decide(self.lease, dict(d, verdict="FAIL"), True)
        self.g.resume(self.lease, "fixed")
        self.g.pause("again")
        # Recreate the f311f996 request shape that the report service always rejects.
        invalid = dict(original, revision=2, reason="again", incident="second fault", observed={})
        with self.g.tx() as (db, now):
            self.g.log(db, now, self.lease[1], "request", invalid)
            db.execute("UPDATE release SET last_request=?", (digest(invalid),))
        self.g.resume(self.lease, "new attempt")
        self.assertEqual(self.g.status()["last_request"], "")
        self.assertEqual(self.g.status()["rev"], 1)
        with self.g.tx() as (db, _):
            event = json.loads(
                db.execute("SELECT details FROM event WHERE action='cancel_report'").fetchone()[0]
            )
        self.assertEqual(event["request_hash"], digest(invalid))
