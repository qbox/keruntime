"""Local HTTP integration check. Add the QoS repository to PYTHONPATH."""

import json
from pathlib import Path
from tempfile import TemporaryDirectory
from threading import Thread

from controller import Gateway
from flask import Flask
from rehearse import NEW, inventory, replace, sample, snapshot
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
        stable = g.stabilize(lease, snapshot(nodes, 1, now, now))
        while now < 1800000690:
            now += 30
            g.lease("test")
        (d / "file").write_text(json.dumps(snapshot(nodes, 1, stable - 60, now)))
        assert watch(g, lease, c, d / "file")
        assert g.status()["stage"] == 2
        print("HTTP checkout passed")
        http.shutdown()
