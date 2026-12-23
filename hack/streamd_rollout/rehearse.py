"""End-to-end local rehearsal. No network, scheduler, Kubernetes or notification writes."""

import argparse
import sys
from pathlib import Path

from controller import Gateway
from shadow import deliver

OLD = "example.invalid/streamd@sha256:" + "1" * 64
NEW = "example.invalid/streamd@sha256:" + "2" * 64


def inventory(count):
    return [
        {
            "uid": f"uid-{i}",
            "name": f"node-{i}",
            "pod": f"old-{i}",
            "machine": f"m{i}",
            "old": OLD,
            "group": "lab",
        }
        for i in range(count)
    ]


def snapshot(nodes, limit, since, now, *, ds_uid="lab", generation=1):
    """Simulated snapshot with the same envelope and inventory as shadow.py expects."""
    condition = [{"type": "Ready", "status": "True"}]
    state = dict(
        nodes=[],
        pods=[],
        runtimes=[],
        evidence={},
        ds=dict(
            metadata=dict(uid=ds_uid, generation=generation),
            spec=dict(updateStrategy={"type": "OnDelete"}),
        ),
        images={"old": OLD, "new": NEW},
    )
    for i, node in enumerate(nodes):
        uid, name, machine = node["uid"], node["name"], node["machine"]
        pod = "new-" + uid if i < limit else node["pod"]
        state["nodes"].append(
            dict(
                metadata=dict(uid=uid, name=name),
                status=dict(conditions=condition, nodeInfo=dict(machineID=machine)),
            )
        )
        state["pods"].append(
            dict(
                metadata=dict(
                    uid=pod, ownerReferences=[dict(controller=True, kind="DaemonSet", uid=ds_uid)]
                ),
                spec=dict(nodeName=name),
                status=dict(
                    conditions=condition,
                    containerStatuses=[
                        dict(
                            name="miku-streamd",
                            imageID="new" if i < limit else "old",
                            restartCount=0,
                            state={"running": {}},
                        ),
                    ],
                ),
            )
        )
        state["runtimes"].append(dict(id=name, machineId=machine, runtimeStatus="Serving"))
        state["evidence"][uid] = dict(
            pod=pod, restarts=0, since=since, until=now, probe=True, heartbeat=True
        )
    return {"at": now, "inventory": state}


def sample(errors=0):
    return dict(
        complete=True,
        play={"200": 10000 - errors, "500": errors},
        relay={"200": 10000},
        latency={"0.01": 9800, "0.02": 10000, "+Inf": 10000},
    )


def replace(g, lease, node, now, rollback=False):
    uid = node["uid"]
    g.drain(lease, uid, dict(at=now, zones={"lab": 5}, **{"global": 5}), rollback=rollback)
    pod = "new-" + uid if rollback else node["pod"]
    proof = dict(
        ds_uid="lab",
        generation=1,
        node_uid=uid,
        pod=pod,
        connections=0,
        edge_online=True,
        capacity=True,
        unscheduled=True,
        at=now,
    )
    if not g.replace(lease, uid, proof):
        raise RuntimeError(g.status())
    ack = dict(
        node_uid=uid,
        pod=("back-" if rollback else "new-") + uid,
        old_exited=True,
        image=OLD if rollback else NEW,
        edge_online=True,
        at=now,
        ready=True,
        serving=True,
        probe=True,
        scheduled=True,
        traffic=True,
    )
    if not g.reconcile(lease, uid, ack):
        raise RuntimeError(g.status())


def run(directory, size=506, fault=0):
    from streamd_reports import Reports

    path = Path(directory)
    path.mkdir(parents=True, exist_ok=True)
    if (path / "gateway.db").exists():
        raise ValueError("use a fresh directory")
    now = 1800000090
    nodes = inventory(size)

    def fetch(t):
        return {
            n["machine"]: sample(800 if t == fault_window and i == 0 else 0)
            for i, n in enumerate(nodes)
        }

    fault_window = None
    g = Gateway(path / "gateway.db", lambda: now)
    reports = Reports(path / "reports.db", fetch, lambda: now)
    plan = dict(
        id="rehearsal", ds_uid="lab", generation=1, baseline_end=now - 90, nodes=nodes, target=NEW
    )
    g.initialize(plan, reports.freeze(plan))
    lease = ("lab", g.lease("lab"))
    previous = 0
    for stage, limit in enumerate([1, 5, 25, 125, 500, size], 1):
        for node in nodes[previous:limit]:
            replace(g, lease, node, now)
        stable = g.stabilize(lease, snapshot(nodes, limit, now, now))
        end = ((stable + 299) // 300) * 300 + 300
        if stage == fault:
            fault_window = end
        while now < end + 90:
            now = min(now + 30, end + 90)
            g.lease("lab")
        read_snapshot = lambda: snapshot(nodes, limit, stable - 60, now)
        observed, _, _ = g.inspect(lease, read_snapshot())
        req = g.request(lease, observed)
        passed = deliver(g, lease, reports, req, read_snapshot=read_snapshot)
        summary, page = reports.get(plan["id"], stage)
        (path / f"R{stage}.html").write_text(page, encoding="utf-8")
        print(f"R{stage} {limit}/{size} {summary['start']}..{end} {summary['verdict']}", flush=True)
        if not passed:
            break
        previous = limit
    return g.status()


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("qos_repo")
    parser.add_argument("directory")
    parser.add_argument("--size", type=int, default=506)
    parser.add_argument("--fault", type=int, choices=range(7), default=0)
    args = parser.parse_args()
    sys.path.insert(0, args.qos_repo)
    print(run(args.directory, args.size, args.fault))
