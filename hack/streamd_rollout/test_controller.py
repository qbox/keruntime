import tempfile
import unittest
from pathlib import Path

from controller import Blocked, Gateway, digest
from identity import admission, observe
from rehearse import NEW, OLD, inventory, replace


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

    def decision(self):
        replace(self.g, self.lease, self.nodes[0], self.now)
        stable = self.g.stabilize(self.lease)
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
        req = self.g.request(self.lease, observed)
        return dict(
            self.receipt,
            request_hash=digest(req),
            first=req["first"],
            stable=stable,
            end=self.now - 90,
            stage=1,
            revision=1,
            verdict="PASS",
            shadow=True,
            created=self.now,
            expires=self.now + 300,
        )

    def test_once(self):
        d = self.decision()
        self.assertTrue(self.g.decide(self.lease, d, True))
        with self.assertRaises(Blocked):
            self.g.decide(self.lease, d, True)
        self.assertEqual(self.g.status()["stage"], 2)

    def test_pause_during_report(self):
        d = self.decision()
        self.g.pause("cancel")
        self.assertFalse(self.g.decide(self.lease, d, True))
        self.assertEqual(self.g.status()["stage"], 1)
        self.assertEqual(self.g.status()["phase"], "PAUSED")

    def test_expired(self):
        d = self.decision()
        self.assertFalse(self.g.decide(self.lease, dict(d, expires=self.now), True))
        self.assertEqual(self.g.status()["phase"], "PAUSED")

    def test_expired_before_drain(self):
        decision = self.decision()
        self.g.decide(self.lease, decision, True)
        for _ in range(10):
            self.now += 30
            self.g.lease("a")
        self.assertFalse(self.g.drain(self.lease, "uid-1", dict(self.budget, at=self.now)))
        self.assertEqual(self.g.status()["stage"], 1)
        self.assertEqual(self.g.status()["phase"], "PAUSED")
        self.assertEqual(self.g.status()["counts"]["NEW"], 1)
