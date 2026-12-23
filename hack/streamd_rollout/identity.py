"""Read-only KE snapshot join and shadow Pod admission checks."""

from collections import defaultdict

from controller import require


def target_name(spec):
    if spec.get("nodeName"):
        return spec["nodeName"]
    terms = spec["affinity"]["nodeAffinity"]["requiredDuringSchedulingIgnoredDuringExecution"][
        "nodeSelectorTerms"
    ]
    names = set()
    for term in terms:
        fields = [f for f in term.get("matchFields", []) if f["key"] == "metadata.name"]
        require(
            len(fields) == 1 and fields[0]["operator"] == "In" and len(fields[0]["values"]) == 1,
            "ambiguous target",
        )
        names.add(fields[0]["values"][0])
    require(len(names) == 1, "no unique node")
    return names.pop()


def owner(pod):
    controllers = [
        o
        for o in pod["metadata"]["ownerReferences"]
        if o.get("controller") and o["kind"] == "DaemonSet"
    ]
    require(len(controllers) == 1, "unknown owner")
    return controllers[0]["uid"]


def admission(gateway, pod, node_uid, validate=False):
    """Called ONLY for scoped streamd admissions. Caller supplies authoritative UID lookup.
    Deny on unresolvable identity or unavailable pin store, even for a legacy Pod.
    """
    try:
        spec = pod["spec"]
        name = target_name(spec)
        image = gateway.pinned(owner(pod), name, node_uid(name))
        (idx,) = (i for i, c in enumerate(spec["containers"]) if c["name"] == "miku-streamd")
        if spec["containers"][idx]["image"] == image:
            return {"allowed": True}
        require(not validate, "wrong image")
        return {
            "allowed": True,
            "patch": [{"op": "replace", "path": f"/spec/containers/{idx}/image", "value": image}],
        }
    except Exception:
        return {"allowed": False, "reason": "unverified identity or version"}


def ready(obj):
    return not obj["metadata"].get("deletionTimestamp") and any(
        c["type"] == "Ready" and c["status"] == "True" for c in obj["status"].get("conditions", [])
    )


def observe(plan, ds, nodes, pods, runtimes, evidence, images):
    """Join full Kubernetes lists with Runtime and independently timed streamd evidence.
    images maps verified runtime imageIDs to immutable registry digests.
    """
    require(
        ds["metadata"]["uid"] == plan["ds_uid"]
        and ds["metadata"]["generation"] == plan["generation"]
        and ds["spec"]["updateStrategy"]["type"] == "OnDelete",
        "DaemonSet drift",
    )
    by_name = {n["metadata"]["name"]: n for n in nodes}
    by_id = {row["id"]: row for row in runtimes}
    require(len(by_id) == len(runtimes) and len(by_name) == len(nodes), "ambiguous inventory")
    by_node = defaultdict(list)
    for p in pods:
        if any(o.get("uid") == plan["ds_uid"] for o in p["metadata"].get("ownerReferences", [])):
            require(owner(p) == plan["ds_uid"], "owner drift")
            by_node[target_name(p["spec"])].append(p)
    result = {}
    targets = {n["uid"] for n in plan["nodes"]}
    expected = plan["nodes"] + plan.get("excluded", [])
    require(set(by_node) <= {n["name"] for n in expected}, "unexpected node")
    for n in expected:
        name, uid = n["name"], n["uid"]
        if uid not in targets and name not in by_node:
            continue
        node = by_name[name]
        require(node["metadata"]["uid"] == uid and len(by_node[name]) == 1, "node or pod drift")
        pod = by_node[name][0]
        (container,) = (c for c in pod["status"]["containerStatuses"] if c["name"] == "miku-streamd")
        image = images[container["imageID"]]
        if uid not in targets:
            require(image == n["old"], "excluded node changed")
            continue
        machine = node["status"]["nodeInfo"]["machineID"]
        rt = by_id[name]
        require(machine == rt["machineId"] == n["machine"] and machine, "identity mismatch")
        proof = evidence[uid]
        require(
            proof["pod"] == pod["metadata"]["uid"] and proof["restarts"] == container["restartCount"],
            "stale continuity proof",
        )
        result[uid] = dict(
            proof,
            machine=machine,
            image=image,
            ready=ready(node) and ready(pod) and "running" in container["state"],
            serving=rt["runtimeStatus"] == "Serving",
        )
    return result
