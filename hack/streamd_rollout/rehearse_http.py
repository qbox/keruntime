"""Local HTTP integration check. Add the QoS repository to PYTHONPATH."""

import json
from pathlib import Path
from tempfile import TemporaryDirectory
from threading import Thread

from controller import Gateway
from flask import Flask
from rehearse import NEW, OLD, inventory, replace, sample
from shadow import Client
from streamd_api import register
from streamd_reports import Reports
from watch import watch
from werkzeug.serving import make_server

if __name__ == "__main__":
    with TemporaryDirectory() as d:
        d = Path(d)
        now = 1800000090
        nodes = inventory(506)
        store = Reports(
            d / "reports.db", lambda t: {n["machine"]: sample() for n in nodes}, lambda: now
        )
        app = Flask("shadow")
        register(app, store, "s" * 45)
        http = make_server("127.0.0.1", 0, app)
        Thread(target=http.serve_forever, daemon=True).start()
        c = Client("http://127.0.0.1:%s" % http.server_port, "s" * 45)
        plan = dict(
            id="httptest", ds_uid="lab", generation=1, baseline_end=now - 90, nodes=nodes, target=NEW
        )
        g = Gateway(d / "gateway.db", lambda: now)
        g.initialize(plan, c.freeze(plan))
        lease = ("test", g.lease("test"))
        replace(g, lease, nodes[0], now)
        stable = g.stabilize(lease)
        while now < 1800000690:
            now += 30
            g.lease("test")
        cond = [dict(type="Ready", status="True")]
        snap = dict(
            at=now,
            inventory=dict(
                nodes=[],
                pods=[],
                runtimes=[],
                evidence={},
                ds=dict(
                    metadata=dict(uid="lab", generation=1),
                    spec=dict(updateStrategy={"type": "OnDelete"}),
                ),
                images={"a": OLD, "b": NEW},
            ),
        )
        inv = snap["inventory"]
        for i, n in enumerate(nodes):
            inv["nodes"].append(
                dict(
                    metadata=dict(uid=n["uid"], name=n["name"]),
                    status=dict(conditions=cond, nodeInfo=dict(machineID=n["machine"])),
                )
            )
            pod = n["pod"] if i else "new-" + n["uid"]
            inv["pods"].append(
                dict(
                    metadata=dict(
                        uid=pod, ownerReferences=[dict(controller=True, kind="DaemonSet", uid="lab")]
                    ),
                    spec=dict(nodeName=n["name"]),
                    status=dict(
                        conditions=cond,
                        containerStatuses=[
                            dict(
                                name="miku-streamd",
                                imageID="a" if i else "b",
                                restartCount=0,
                                state={"running": {}},
                            )
                        ],
                    ),
                )
            )
            inv["runtimes"].append(dict(id=n["name"], machineId=n["machine"], runtimeStatus="Serving"))
            inv["evidence"][n["uid"]] = dict(
                pod=pod, restarts=0, since=stable - 60, until=now, probe=True, heartbeat=True
            )
        (d / "file").write_text(json.dumps(snap))
        assert watch(g, lease, c, d / "file")
        assert g.status()["stage"] == 2
        print("HTTP checkout passed")
        http.shutdown()
