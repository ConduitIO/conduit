#!/usr/bin/env python3
"""Helpers for run.sh: pipelines through the Conduit HTTP API, and the file sinks.

Pipelines are created through the API, not `conduit pipelines apply`: a pipeline
provisioned from a config file cannot be deleted through the API, and deleting
sources is part of the test. Pipeline and connector IDs are kept in
<work>/ids/<name>.json.

  pgu.py create <http> <work> <name> <table> <slot> <publication> [key=value...]
  pgu.py update <http> <work> <name> <table> <slot> <publication> [key=value...]
  pgu.py start|stop|status|error|delete <http> <work> <name>
  pgu.py plugins <http>
  pgu.py count <file>       {"unique": n, "duplicates": [...]} by payload.after.id
"""
import json
import os
import sys
import urllib.error
import urllib.request

PGURL = "postgres://postgres:pw@127.0.0.1:56851/src?sslmode=disable"


def call(method, url, body=None, ok_codes=()):
    data = json.dumps(body).encode() if body is not None else None
    req = urllib.request.Request(url, data=data, method=method, headers={"Content-Type": "application/json"})
    try:
        with urllib.request.urlopen(req, timeout=120) as r:
            raw = r.read()
    except urllib.error.HTTPError as e:
        if e.code in ok_codes:
            return {}
        raise SystemExit(f"{method} {url}: HTTP {e.code}: {e.read().decode()[:400]}")
    return json.loads(raw) if raw else {}


def ids_path(work, name):
    return os.path.join(work, "ids", name + ".json")


def ids(work, name):
    with open(ids_path(work, name)) as f:
        return json.load(f)


def src_settings(table, slot, pub, extra):
    s = {"url": PGURL, "tables": table, "cdcMode": "logrepl",
         "logrepl.slotName": slot, "logrepl.publicationName": pub}
    for kv in extra:
        k, v = kv.split("=", 1)
        s[k] = v
    return s


def create(http, work, name, table, slot, pub, *extra):
    base = f"http://{http}/v1"
    p = call("POST", f"{base}/pipelines", {"config": {"name": name, "description": "postgres v0.28.5 upgrade test"}})
    pid = p["id"]
    src = call("POST", f"{base}/connectors", {
        "type": "TYPE_SOURCE", "plugin": "builtin:postgres", "pipelineId": pid,
        "config": {"name": "src", "settings": src_settings(table, slot, pub, extra)}})
    dst = call("POST", f"{base}/connectors", {
        "type": "TYPE_DESTINATION", "plugin": "builtin:file", "pipelineId": pid,
        "config": {"name": "dst", "settings": {"path": os.path.join(work, "out", name + ".jsonl")}}})
    os.makedirs(os.path.join(work, "ids"), exist_ok=True)
    with open(ids_path(work, name), "w") as f:
        json.dump({"pipeline": pid, "src": src["id"], "dst": dst["id"]}, f)


def main():
    cmd, args = sys.argv[1], sys.argv[2:]
    if cmd == "plugins":
        names = sorted(p["name"] for p in call("GET", f"http://{args[0]}/v1/connectors/plugins")
                       if p["name"].split("@")[0] in ("builtin:postgres", "builtin:file"))
        print(" ".join(names))
        return
    if cmd == "count":
        seen = {}
        try:
            with open(args[0]) as f:
                for line in f:
                    if line.strip():
                        after = (json.loads(line).get("payload") or {}).get("after") or {}
                        seen[after.get("id")] = seen.get(after.get("id"), 0) + 1
        except FileNotFoundError:
            pass
        print(json.dumps({"unique": len(seen), "duplicates": sorted(k for k, n in seen.items() if n > 1)}))
        return
    if cmd == "create":
        create(*args)
        return
    http, work, name = args[:3]
    base = f"http://{http}/v1"
    i = ids(work, name)
    if cmd == "update":
        table, slot, pub, *extra = args[3:]
        call("PUT", f"{base}/connectors/{i['src']}",
             {"config": {"name": "src", "settings": src_settings(table, slot, pub, extra)}})
    elif cmd == "start":
        call("POST", f"{base}/pipelines/{i['pipeline']}/start", {})
    elif cmd == "stop":
        # A pipeline whose source failed to open has no running node; a forced
        # stop moves it to a stopped state either way.
        call("POST", f"{base}/pipelines/{i['pipeline']}/stop", {"force": True}, ok_codes=(400, 409, 500))
    elif cmd in ("status", "error"):
        st = call("GET", f"{base}/pipelines/{i['pipeline']}")["state"]
        print(st["status"] if cmd == "status" else st.get("error", ""))
    elif cmd == "delete":
        for c in ("src", "dst"):
            call("DELETE", f"{base}/connectors/{i[c]}")
        call("DELETE", f"{base}/pipelines/{i['pipeline']}")
        os.remove(ids_path(work, name))
    else:
        raise SystemExit(f"unknown command {cmd}")


if __name__ == "__main__":
    main()
