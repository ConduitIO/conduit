#!/usr/bin/env python3
"""Fail a release whose go.mod pins a Kafka connector without both mirror refusals.

Kafka mirror design (docs/design-documents/20261012-kafka-mirror-passthrough.md,
"Drift check (2026-12-03)", "Release pin"; tracked in #3564). `mirror` mode of
conduit-connector-kafka v0.14.0 to v0.18.0 shipped without two fail-closed
refusals: KAFKA_TOPIC_CONFIG_UNREADABLE (a destination whose retention cannot be
read can delete mirrored records right after acknowledging them) and
KAFKA_MIRROR_RECOVERY_UNBOUNDED (an unbounded recovery loop re-produces a batch
without end). A connector fix that is merged but not pinned protects nobody
running the Conduit binary, so the pin is part of the fix.

Two checks, both must pass:

  1. the pinned version is at least the floor in .github/kafka-mirror-min-version.txt
     (a `replace` of the module fails: the version then says nothing about the
     code that ships);
  2. the source of the pinned version contains both error codes. This is the
     check that cannot be gamed by a wrong floor: it reads the code that ships.

Anything that cannot be read fails (fail closed): a missing floor file, a
module that cannot be downloaded, an unparsable version.

Usage: kafka_pin_gate.py [--gomod go.mod] [--floor FILE] [--source-dir DIR]
"""

import argparse
import json
import os
import re
import subprocess
import sys

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from release_fixes import gomod_versions  # noqa: E402

MODULE = "github.com/conduitio/conduit-connector-kafka"
CODES = ("KAFKA_TOPIC_CONFIG_UNREADABLE", "KAFKA_MIRROR_RECOVERY_UNBOUNDED")
_VER = re.compile(r"^v(\d+)\.(\d+)\.(\d+)(?:-([0-9A-Za-z.\-]+))?(?:\+[0-9A-Za-z.\-]+)?$")


class GateError(Exception):
    pass


def parse_version(v):
    m = _VER.match(v.strip())
    if not m:
        raise GateError(f"cannot parse version {v!r}")
    pre = m.group(4)
    # A pre-release sorts below its release (semver); () sorts above any tuple
    # of identifiers is not needed, so use a flag instead.
    return (int(m.group(1)), int(m.group(2)), int(m.group(3)), 0 if pre else 1, pre or "")


def read_floor(path):
    try:
        text = open(path).read()
    except OSError as e:
        raise GateError(f"cannot read the floor file {path}: {e}")
    lines = [l.split("#", 1)[0].strip() for l in text.splitlines()]
    lines = [l for l in lines if l]
    if len(lines) != 1:
        raise GateError(f"{path} must hold exactly one version, found {len(lines)}")
    parse_version(lines[0])
    return lines[0]


def download(version):
    r = subprocess.run(["go", "mod", "download", "-json", f"{MODULE}@{version}"],
                       capture_output=True, text=True)
    if r.returncode != 0:
        raise GateError(f"cannot download {MODULE}@{version}: {(r.stdout + r.stderr).strip()}")
    try:
        d = json.loads(r.stdout)
    except ValueError as e:
        raise GateError(f"cannot read the download result of {MODULE}@{version}: {e}")
    if not d.get("Dir"):
        raise GateError(f"{MODULE}@{version} has no source directory in the download result")
    return d["Dir"]


def source_has_codes(src):
    found = set()
    if not os.path.isdir(src):
        raise GateError(f"source directory {src} does not exist")
    for root, _dirs, files in os.walk(src):
        for name in files:
            if not name.endswith(".go") or name.endswith("_test.go"):
                continue
            try:
                text = open(os.path.join(root, name), encoding="utf-8", errors="replace").read()
            except OSError as e:
                raise GateError(f"cannot read {os.path.join(root, name)}: {e}")
            for c in CODES:
                if c in text:
                    found.add(c)
    return found


def check(gomod_text, floor, source_dir=None):
    """Return a list of problems; empty means the pin is acceptable."""
    reqs, repls = gomod_versions(gomod_text)
    if MODULE not in reqs:
        raise GateError(f"{MODULE} is not required in go.mod")
    pinned = reqs[MODULE]
    problems = []
    if MODULE in repls:
        problems.append(f"go.mod replaces {MODULE} ({repls[MODULE][0]}): the pinned version says nothing about the code that ships")
    if parse_version(pinned) < parse_version(floor):
        problems.append(f"{MODULE} is pinned at {pinned}, below the floor {floor} (the first release with both mirror refusals)")
    src = source_dir or download(pinned)
    missing = [c for c in CODES if c not in source_has_codes(src)]
    if missing:
        problems.append(f"the source of {MODULE}@{pinned} does not contain {', '.join(missing)}")
    return problems, pinned


def main(argv=None):
    ap = argparse.ArgumentParser()
    ap.add_argument("--gomod", default="go.mod")
    ap.add_argument("--floor", default=os.path.join(".github", "kafka-mirror-min-version.txt"))
    ap.add_argument("--source-dir", default=None, help="check this source tree instead of downloading the pinned module")
    a = ap.parse_args(argv)
    try:
        floor = read_floor(a.floor)
        problems, pinned = check(open(a.gomod).read(), floor, a.source_dir)
    except (GateError, OSError) as e:
        print(f"kafka pin gate: cannot decide (fail closed): {e}", file=sys.stderr)
        return 1
    if problems:
        for p in problems:
            print(f"kafka pin gate: {p}", file=sys.stderr)
        print("Bump conduit-connector-kafka to a release that carries KAFKA_TOPIC_CONFIG_UNREADABLE and "
              "KAFKA_MIRROR_RECOVERY_UNBOUNDED, raise the floor in the same PR, or do not release.", file=sys.stderr)
        return 1
    print(f"kafka pin gate: {MODULE} {pinned} >= {floor} and carries {', '.join(CODES)}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
