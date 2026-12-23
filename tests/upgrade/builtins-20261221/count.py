#!/usr/bin/env python3
"""Counts the sinks of the built-in connector upgrade test. Prints one JSON object.

p3: Kafka topic `pgcdc`, rows by payload.after.id.
p4: S3 prefix `p4/` of bucket `upgbucket`, records by payload (the destination's
    Open probe objects under `.conduit-probe/` are skipped).
p6: Kafka topic `s3cdc`, records by key (the S3 object key).
Usage: count.py <compose project>
"""
import collections, json, re, subprocess, sys

project = sys.argv[1]
S3 = ["curl", "-s", "--aws-sigv4", "aws:amz:us-east-1:s3", "--user", "upgkey:upgsecret1234"]
BASE = "http://127.0.0.1:56833"


def consume(topic):
    out = subprocess.run(
        ["docker", "exec", f"{project}-kafka-1", "/opt/kafka/bin/kafka-console-consumer.sh",
         "--bootstrap-server", "localhost:9092", "--topic", topic, "--from-beginning", "--timeout-ms", "8000",
         "--property", "print.key=true", "--property", "key.separator=\t"],
        capture_output=True, text=True).stdout
    for line in out.splitlines():
        parts = line.split("\t", 1)
        if len(parts) == 2:
            yield parts


ids, unparsed = collections.Counter(), 0
for _, value in consume("pgcdc"):
    try:
        v = json.loads(value)
    except ValueError:
        unparsed += 1
        continue
    after = (v.get("payload") or {}).get("after") or {}
    ids[after.get("id")] += 1

s6 = collections.Counter(key for key, _ in consume("s3cdc"))

keys, tok = [], None
while True:
    url = f"{BASE}/upgbucket?list-type=2&prefix=p4/" + (f"&continuation-token={tok}" if tok else "")
    x = subprocess.run(S3 + [url], capture_output=True, text=True).stdout
    keys += [k for k in re.findall(r"<Key>([^<]+)</Key>", x) if ".conduit-probe/" not in k]
    m = re.search(r"<NextContinuationToken>([^<]+)", x)
    if not m:
        break
    tok = m.group(1)
payloads = collections.Counter()
dec = json.JSONDecoder()
for k in keys:
    body = subprocess.run(S3 + [f"{BASE}/upgbucket/" + k], capture_output=True, text=True).stdout.strip()
    i = 0
    while i < len(body):
        o, i = dec.raw_decode(body, i)
        while i < len(body) and body[i] in " \n\r\t,":
            i += 1
        for r in (o if isinstance(o, list) else [o]):
            payloads[r["Payload"]] += 1

print(json.dumps({
    "p3_messages": sum(ids.values()), "p3_unique_ids": len(ids),
    "p3_duplicate_ids": sorted(i for i, n in ids.items() if n > 1), "p3_unparsed": unparsed,
    "p4_records": sum(payloads.values()), "p4_unique_payloads": len(payloads),
    "p4_duplicates": sum(n - 1 for n in payloads.values() if n > 1),
    "p6_records": sum(s6.values()), "p6_unique_keys": len(s6),
    "p6_duplicates": sum(n - 1 for n in s6.values() if n > 1),
}))
