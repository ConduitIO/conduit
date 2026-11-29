#!/usr/bin/env python3
"""Asserts that this harness READS benchi's own per-round output instead of
re-capturing it with `docker logs`.

This is the regression test for a mistake made twice in one week, both times
costing a wrong conclusion rather than a crash:

  #3417  run.sh grew a watcher streaming every tool container into
         container-<name>.log. benchi already writes each tool container's
         stderr to <round>/<pipeline>/tool_<tool>.log. The duplicate added about
         40 MB per run and was deleted before merge.

  this   run.sh grew a watcher streaming the loader into loader.log. benchi
         already writes it, prefixed `cdcparity-loader |`, to
         <round>/<pipeline>/infra_postgres.log. The duplicate wrote an EMPTY
         file in all 152 rounds of every published AWS run, and the emptiness
         was then read as "the loader-side admissibility check is missing from
         this data" and written into a results document. The data was in
         benchi's file the whole time.

Both followed from the same unchecked premise — "benchi discards this" — and
both are catchable by a rule rather than by care: the harness does not run
`docker logs` for a container benchi already records, and benchi records every
service of every compose project it is given.

The rule is deliberately blunt. A future case that genuinely needs `docker logs`
fails this test, and the author has to say why in the same breath as adding an
allowlist entry. That friction is the point.

No Docker, no AWS, no network, no run directory.

Usage: scripts/test-output-contract.py
"""
import os
import re
import sys

os.chdir(os.path.join(os.path.dirname(os.path.abspath(__file__)), ".."))

fails = []


def fail(msg):
    fails.append(msg)
    print("FAIL: " + msg, file=sys.stderr)


def code_lines(path):
    """The file's executable lines: comments and blank lines dropped, so an
    explanation that NAMES `docker logs` does not trip the rule."""
    out = []
    for n, line in enumerate(open(path).read().splitlines(), 1):
        stripped = line.strip()
        if not stripped or stripped.startswith("#"):
            continue
        out.append((n, line))
    return out


# Containers this harness brings up, derived from the compose tree rather than
# listed: a new service is covered the day it is added.
compose_files = ["infra/compose.yml"] + sorted(
    os.path.join("tools", f) for f in os.listdir("tools") if f.endswith(".yml")
)
containers = set()
for path in compose_files:
    containers.update(re.findall(r"^\s*container_name:\s*(\S+)", open(path).read(), re.M))
if not containers:
    fail("no container_name found in the compose tree; the derivation is broken")

# benchi writes one file per round per infrastructure entry and per tool, and
# every container of that compose project appears in it, prefixed with its name.
# This is the format the rest of the harness must read.
sample = open("scripts/testdata/infra_postgres.log.sample").read()
recorded = set(re.findall(r"^(cdcparity-[a-z0-9-]+)\s*\|", sample, re.M))
if not recorded:
    fail("the infra_postgres.log sample carries no `<container> |` lines; either "
         "the sample is wrong or benchi's format changed")
for name in ("cdcparity-loader", "cdcparity-postgres"):
    if name not in recorded:
        fail("the infra_postgres.log sample does not show %s's output, so the "
             "format assertion below proves nothing about it" % name)

# THE RULE. No executed `docker logs` against a container benchi records.
# Allowlist is empty on purpose; adding an entry is a deliberate, reviewable act.
ALLOWLIST = {}  # path -> reason, for a capture benchi genuinely does not make
for path in ("run.sh", "scripts/smoke.sh"):
    if not os.path.exists(path):
        continue
    for n, line in code_lines(path):
        if "docker logs" not in line:
            continue
        if path in ALLOWLIST:
            continue
        hit = next((c for c in sorted(containers) if c in line), None)
        fail("%s:%d runs `docker logs`%s — benchi already records every compose "
             "service's output per round (tool_<tool>.log, infra_<entry>.log). "
             "Read benchi's file; do not re-capture it."
             % (path, n, " for %s" % hit if hit else ""))

# And the harness must actually read benchi's loader capture somewhere, or the
# loader-side admissibility check is unavailable whatever else is true.
smoke = open("scripts/smoke.sh").read() if os.path.exists("scripts/smoke.sh") else ""
if "infra_postgres.log" not in smoke:
    fail("scripts/smoke.sh never reads infra_postgres.log, so nothing checks "
         "that the loader delivered the offered load (see ../README.md, "
         "'The ceiling rule')")
if not re.search(r"cdcparity-loader", smoke):
    fail("scripts/smoke.sh does not select the loader's lines out of benchi's "
         "infra log")

# The README table is the thing that stops the next session guessing. Keep it
# honest: every per-round file the harness reads must appear in it.
readme = open("README.md").read()
for f in ("infra_postgres.log", "tool_<tool>.log", "benchi.log"):
    if f not in readme:
        fail("README.md does not document %s in the benchi output table; both "
             "duplicate-capture mistakes were 'I did not know where benchi puts "
             "things'" % f)

if fails:
    print("%d check(s) failed" % len(fails), file=sys.stderr)
    sys.exit(1)
print("ok: the harness reads benchi's own output for %d containers, and the "
      "output table is documented" % len(containers))
