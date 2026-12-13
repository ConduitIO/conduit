#!/usr/bin/env python3
"""Counts the sinks of the v0.23.0 upgrade test. Prints one JSON object.

p3: the Kafka topic `pgcdc` (rows by payload.after.id, drift markers, the raw
form of the first marker). p4: the S3 prefix `p4/` (records by payload).
Usage: count.py <compose project>
"""
import collections, json, re, subprocess, sys

project = sys.argv[1]
S3 = ["curl", "-s", "--aws-sigv4", "aws:amz:us-east-1:s3", "--user", "upgkey:upgsecret1234"]

out = subprocess.run(
    ["docker", "exec", f"{project}-kafka-1", "/opt/kafka/bin/kafka-console-consumer.sh",
     "--bootstrap-server", "localhost:9092", "--topic", "pgcdc", "--from-beginning", "--timeout-ms", "8000",
     "--property", "print.key=true", "--property", "print.headers=true", "--property", "key.separator=\t",
     "--property", "headers.separator=;"],
    capture_output=True, text=True).stdout
ids, markers, other = collections.Counter(), [], 0
for line in out.splitlines():
    parts = line.split("\t")
    if len(parts) != 3:
        continue
    headers, key, value = parts
    try:
        v = json.loads(value)
    except ValueError:
        other += 1
        continue
    if (v.get("metadata") or {}).get("postgres.schema.drift") == "true":
        markers.append({"headers": headers, "key": key, "value": value[:400]})
        continue
    after = (v.get("payload") or {}).get("after") or {}
    ids[after.get("id")] += 1

keys, tok = [], None
while True:
    url = "http://127.0.0.1:56813/upgbucket?list-type=2&prefix=p4/" + (f"&continuation-token={tok}" if tok else "")
    x = subprocess.run(S3 + [url], capture_output=True, text=True).stdout
    keys += re.findall(r"<Key>([^<]+)</Key>", x)
    m = re.search(r"<NextContinuationToken>([^<]+)", x)
    if not m:
        break
    tok = m.group(1)
payloads = collections.Counter()
dec = json.JSONDecoder()
for k in keys:
    body = subprocess.run(S3 + ["http://127.0.0.1:56813/upgbucket/" + k], capture_output=True, text=True).stdout.strip()
    i = 0
    while i < len(body):
        o, i = dec.raw_decode(body, i)
        while i < len(body) and body[i] in " \n\r\t,":
            i += 1
        for r in (o if isinstance(o, list) else [o]):
            payloads[r["Payload"]] += 1

print(json.dumps({
    "p3_messages": sum(ids.values()), "p3_unique_ids": len(ids),
    "p3_max_id": max((i for i in ids if isinstance(i, int)), default=0),
    "p3_duplicate_ids": sorted(i for i, n in ids.items() if n > 1),
    "p3_markers": len(markers), "p3_first_marker": markers[0] if markers else None, "p3_unparsed": other,
    "p4_records": sum(payloads.values()), "p4_unique_payloads": len(payloads),
    "p4_duplicates": sum(n - 1 for n in payloads.values() if n > 1),
}))
