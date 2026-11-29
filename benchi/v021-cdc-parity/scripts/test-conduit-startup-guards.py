#!/usr/bin/env python3
"""Asserts that every Conduit container in this harness starts with the flags
Conduit's own startup guards require, and that a tool container which refuses to
start leaves its reason in the run directory.

This is the test that would have caught the 2026-11-28 defect. Three guards
landed in Conduit after this harness was written, and each refuses to start
rather than run unsafely:

  api.token_required         the image binds the HTTP and gRPC APIs to 0.0.0.0,
                             which is network-reachable with no token
  connectors.file.allowed-dirs  the file destination's path policy refuses /sink
                             unless the directory is allowed
  uid 10001 vs root-owned volumes  (a compose-level ownership question, not a
                             flag, so it is not checked here)

The compose files predated all three. Every Conduit arm of a twelve-arm,
2.3-hour run died at startup on `code: api.token_required` while Debezium's arms
ran fine, and the harness reported it as `exited 1` with no reason: run.sh sent
benchi's output to /dev/null, and although benchi does write each tool
container's stderr to <round>/<pipeline>/tool_<tool>.log, where the refusal was
sitting, nothing pointed at that file. #3409 had already fixed the same guards
in the archv2-gate harness; this harness was never fixed. So this test also
checks that a failing round reports its reason.

The flags must be LITERAL, not ${ENV:-} references: an unset variable would drop
a guard silently, which is the failure mode itself.

The compose file list is derived from the tree, never a hardcoded copy, so a new
Conduit arm is covered the day it is added.

No Docker, no AWS, no network.

Usage: scripts/test-conduit-startup-guards.py
"""
import glob, os, re, sys

import yaml

os.chdir(os.path.join(os.path.dirname(os.path.abspath(__file__)), ".."))

fails = []


def fail(msg):
    fails.append(msg)
    print("FAIL: " + msg, file=sys.stderr)


def command_of(svc):
    for key in ("command", "entrypoint"):
        v = svc.get(key)
        if v is None:
            continue
        return " ".join(v) if isinstance(v, list) else str(v)
    return ""


composes = sorted(glob.glob("tools/compose-conduit*.yml"))
if not composes:
    fail("no tools/compose-conduit*.yml files found; the derivation is broken")

checked = 0
for path in composes:
    doc = yaml.safe_load(open(path)) or {}
    for name, svc in (doc.get("services") or {}).items():
        cmd = command_of(svc)
        if "/app/conduit run" not in cmd:
            continue
        checked += 1
        where = "%s (service %s)" % (path, name)

        # api.token_required: both APIs must bind to loopback, literally.
        for flag in ("--api.http.address", "--api.grpc.address"):
            m = re.search(re.escape(flag) + r"[= ](\S+)", cmd)
            if not m:
                fail("%s does not pass %s; Conduit refuses to start with "
                     "code: api.token_required" % (where, flag))
                continue
            value = m.group(1)
            if "${" in value:
                fail("%s passes %s from an environment variable (%s); an unset "
                     "variable drops the guard silently" % (where, flag, value))
            elif not value.startswith("127.0.0.1:"):
                fail("%s binds %s to %s, which is network-reachable with no "
                     "token" % (where, flag, value))

        # connectors.file.allowed-dirs: required by, and only by, the arms whose
        # file destination writes to the mounted /sink volume.
        mounts_sink = any("/sink" in str(v) for v in (svc.get("volumes") or []))
        allowed = re.search(r"--connectors\.file\.allowed-dirs[= ](\S+)", cmd)
        if mounts_sink and not allowed:
            fail("%s mounts /sink but does not pass "
                 "--connectors.file.allowed-dirs; the file destination's path "
                 "policy refuses the write" % where)
        if allowed and "${" in allowed.group(1):
            fail("%s passes --connectors.file.allowed-dirs from an environment "
                 "variable (%s); an unset variable drops the guard silently"
                 % (where, allowed.group(1)))

if checked == 0:
    fail("found %d compose file(s) but no /app/conduit run command in any of "
         "them; the derivation is broken" % len(composes))

# A start-time refusal prints its reason on the tool container's stderr and
# nowhere else. Without these two, the guard failure above is invisible: that is
# what turned a one-line fix into a lost 2.3-hour run.
# Comment lines are stripped first: run.sh explains this failure in a comment
# that names `code: api.token_required`, so a check against the raw file would
# stay green after the code that surfaces it was deleted.
run_sh = "\n".join(
    line for line in open("run.sh").read().splitlines()
    if not line.lstrip().startswith("#")
)
if "level=ERROR" not in run_sh:
    fail("run.sh does not report benchi's error line when a round fails")
# The failure report's own pattern, run against the ERROR lines benchi really
# writes. Checking only that a grep EXISTS is not enough: the first version of
# this report used a single `level=ERROR[^"]*error="..."` pattern, which cannot
# cross the quote in `msg="..."`, so it printed nothing for the commonest ERROR
# line benchi logs and the reason stayed hidden a second time.
real_error_lines = [
    'time=2026-11-28T17:27:09.245-08:00 level=ERROR msg="Error initializing" '
    'error="failed to build test runners: failed to find infrastructure '
    'container names for postgres"',
    'time=2026-11-28T11:30:01.001-08:00 level=ERROR msg="run failed" '
    'error="container /cdcparity-conduit is dead (exit code: 2)"',
]
m = re.search(r"grep -h(?:oE)? '(level=ERROR[^']*)'", run_sh)
if not m:
    fail("run.sh does not select benchi's ERROR lines at all")
else:
    for line in real_error_lines:
        if not re.search(m.group(1), line):
            fail("run.sh's ERROR-line pattern %r does not match a line benchi "
                 "actually writes: %r" % (m.group(1), line[:90]))
    # The report must then extract the quoted reason from such a line.
    if not re.search(r"grep -oE 'error=\\?\"", run_sh):
        fail("run.sh selects ERROR lines but never extracts the error= reason "
             "from them")

if not re.search(r"code: .*tool_\*\.log", run_sh):
    fail("run.sh does not grep benchi's per-round tool_<tool>.log for a coded "
         "refusal when a round fails; the reason stays in a file nothing "
         "points at")
if not re.search(r"exited \$rc", run_sh):
    fail("run.sh does not report a failing round's exit code")

# Every Kafka Connect connector registration must fail the step rather than be
# ignored, and must be required to reach RUNNING. A 400 from Connect's REST API
# used to be swallowed — `wget` ran unchecked in a step with no `set -e` — while
# the step printed "connectors registered". The arm then moved no records and
# read as a slow one, which is this directory's recurring defect class.
bench = open("bench.yml").read()
posts = re.findall(r"wget[^\n]*--post-file=\S+[^\n]*", bench)
if not posts:
    fail("no connector registration POSTs found in bench.yml; the derivation is broken")
for post in posts:
    # The POST must be the condition of an `if !`, not a bare command.
    i = bench.index(post)
    line_start = bench.rindex("\n", 0, i) + 1
    if not bench[line_start:i].lstrip().startswith("if ! "):
        fail("a connector registration in bench.yml is not checked (%s...); a 400 from "
             "Connect would be swallowed" % post[:60])
for host in ("cdcparity-connect", "cdcparity-connect-pg",
             "cdcparity-connect-s3", "cdcparity-connect-kafka"):
    if '"state":"RUNNING"' not in bench:
        fail("bench.yml never requires a Connect connector to reach RUNNING; a task that "
             "dies on its first poll leaves a connector that moves nothing")
        break
if "connectors registered (N=" in bench:
    fail("bench.yml still prints \"connectors registered\" without having verified RUNNING")

if fails:
    print("%d check(s) failed" % len(fails), file=sys.stderr)
    sys.exit(1)
print("ok: %d Conduit container(s) across %d compose file(s) carry the startup "
      "guards, and run.sh captures a refusal's reason" % (checked, len(composes)))
