#!/usr/bin/env bash
# Asserts the byte-cap arms (#3446; README.md, "Byte-cap arms") fail closed:
#
#   1. scripts/ackbytes-gauge-check.sh, against /metrics fixtures: every way the
#      design's rules 1-4 can be broken (a missing series, one gauge without the
#      other, more than one distinct value, a mismatch, an extra source, an
#      empty expectation) fails, and only an exact match passes.
#   2. scripts/ackbytes-arms.sh: each arm's build, patch and expected gauges, and
#      `check` refusing an abbreviated ref, a missing ref and a classic engine.
#   3. patches/: each changes one line of pkg/connector/source.go and nothing
#      else, and the line it changes is the one its arm names. When #3471's head
#      is in this clone, each also applies to it with `git apply --check`.
#   4. bench.yml and run.sh agree with the arm list: every arm is a tool, the
#      gauge check runs on every implementation arm and on no control, and every
#      arm's loader waits for the load gate.
#   5. the gauge-check hook as benchi runs it, against a stub wget.
#   6. the pipeline wait that precedes it: the gauge check execs into the Conduit
#      container only once Postgres shows that container's slot active.
#
# No Docker, no AWS, no network.
#
# Usage: scripts/test-ackbytes.sh
set -euo pipefail
cd "$(dirname "$0")/.."

# Failures are counted in a file, not a variable: most checks below run on the
# right of a pipe, in a subshell, where an incremented variable is lost.
FAILS=$(mktemp)
trap 'rm -f "$FAILS"' EXIT
fail() { echo "FAIL: $*" >&2; echo x >> "$FAILS"; }

CHECK=scripts/ackbytes-gauge-check.sh
MIB128=134217728

# gauge <cap> <flush> [component_id] — two exposition lines as Conduit writes
# them (client_golang formats 134217728 as 1.34217728e+08).
gauge() {
  local id=${3:-cdc-parity-mt:pg-src}
  printf 'conduit_source_ack_backlog_bytes_cap{component_id="%s"} %s\n' "$id" "$1"
  printf 'conduit_source_ack_flush_on_wait{component_id="%s"} %s\n' "$id" "$2"
}
noise() {
  printf '# HELP conduit_source_ack_backlog_bytes_cap Byte bound.\n'
  printf '# TYPE conduit_source_ack_backlog_bytes_cap gauge\n'
  printf 'conduit_source_ack_backlog_bytes{component_id="cdc-parity-mt:pg-src"} 4.2e+07\n'
  printf 'conduit_source_ack_backlog{component_id="cdc-parity-mt:pg-src"} 12\n'
}

# expect_check <want-rc> <want-verdict> <what> <args...> < metrics
expect_check() {
  local want_rc=$1 want=$2 what=$3 out rc
  shift 3
  out=$(sh "$CHECK" "$@") && rc=0 || rc=$?
  if [ "$rc" != "$want_rc" ] || [[ $out != *"ACKBYTES_GAUGE_VERDICT=$want"* ]]; then
    fail "$what: want exit $want_rc and verdict $want, got exit $rc: $out"
  fi
}

# -- 1. the gauge check ---------------------------------------------------------
{ noise; gauge 1.34217728e+08 1; } | expect_check 0 pass "default cap, flush on" "$MIB128" 1 1 poll
gauge 134217728 1 | expect_check 0 pass "integer formatting" "$MIB128" 1 1 final
gauge 6.7108864e+07 1 | expect_check 0 pass "64 MiB" 67108864 1 1 final
gauge 1.34217728e+08 0 | expect_check 0 pass "flush-on-wait off" "$MIB128" 0 1 final

gauge 1.34217728e+08 1 | expect_check 1 fail "arm asked for 64 MiB, binary runs 128 MiB" 67108864 1 1 final
gauge 1.34217728e+08 1 | expect_check 1 fail "arm asked for flush off, binary has it on" "$MIB128" 0 1 final
gauge 1.34217728e+08 0 | expect_check 1 fail "arm asked for flush on, binary has it off" "$MIB128" 1 1 final

# Rule 1, missing series: nothing yet is "try again" while polling and a failure
# once the wait is over.
noise | expect_check 2 incomplete "no series yet (poll)" "$MIB128" 1 1 poll
noise | expect_check 1 fail "no series at all (final)" "$MIB128" 1 1 final
gauge 1.34217728e+08 1 | head -1 | expect_check 1 fail "cap without flush_on_wait (final)" "$MIB128" 1 1 final
gauge 1.34217728e+08 1 | tail -1 | expect_check 2 incomplete "flush_on_wait without cap (poll)" "$MIB128" 1 1 poll

# Rule 1, more than one distinct value across sources (arm G's shape).
{ gauge 1.34217728e+08 1 src-a; gauge 6.7108864e+07 1 src-b; } |
  expect_check 1 "fail more than one distinct value" "two sources, two caps" "$MIB128" 1 2 final
{ gauge 1.34217728e+08 1 src-a; gauge 1.34217728e+08 0 src-b; } |
  expect_check 1 "fail more than one distinct value" "two sources, two flush modes" "$MIB128" 1 2 final
{ gauge 1.34217728e+08 1 src-a; gauge 1.34217728e+08 1 src-b; } |
  expect_check 0 pass "two sources, both as requested" "$MIB128" 1 2 final
gauge 1.34217728e+08 1 src-a | expect_check 2 incomplete "one of two sources open (poll)" "$MIB128" 1 2 poll
gauge 1.34217728e+08 1 src-a | expect_check 1 fail "one of two sources open (final)" "$MIB128" 1 2 final
{ gauge 1.34217728e+08 1 src-a; gauge 1.34217728e+08 1 src-b; } |
  expect_check 1 fail "more sources than the arm opens" "$MIB128" 1 1 final

# An expectation that did not reach the container fails; it never passes.
gauge 1.34217728e+08 1 | expect_check 1 fail "empty cap" "" 1 1 final
gauge 1.34217728e+08 1 | expect_check 1 fail "empty flush" "$MIB128" "" 1 final
gauge 1.34217728e+08 1 | expect_check 1 fail "empty sources" "$MIB128" 1 "" final
gauge 1.34217728e+08 1 | expect_check 1 fail "bad mode" "$MIB128" 1 1 ""

# A similarly named series must not be read as the cap.
{ printf 'conduit_source_ack_backlog_bytes{component_id="x"} 1.34217728e+08\n'
  printf 'conduit_source_ack_flush_on_wait{component_id="x"} 1\n'; } |
  expect_check 1 fail "backlog_bytes is not backlog_bytes_cap" "$MIB128" 1 1 final

# -- 2. the arm list ------------------------------------------------------------
spec() { bash scripts/ackbytes-arms.sh spec "$1"; }
want_spec() {
  local got
  got=$(spec "$1" 2>/dev/null) || got="<refused>"
  [ "$got" = "$2" ] || fail "spec $1: want '$2', got '$got'"
}
want_spec ackbytes-a-50t        "ackbytes-a control - - -"
want_spec ackbytes-a-50t-aa     "ackbytes-a control - - -"
want_spec ackbytes-kafka-a-50t  "ackbytes-a control - - -"
want_spec ackbytes-b-50t        "ackbytes-b impl - $MIB128 1"
want_spec ackbytes-c-200t-aa    "ackbytes-c control - - -"
want_spec ackbytes-d-200t       "ackbytes-d impl - $MIB128 1"
want_spec ackbytes-e64-200t     "ackbytes-e64 impl e64 67108864 1"
want_spec ackbytes-e256-200t    "ackbytes-e256 impl e256 268435456 1"
want_spec ackbytes-kafka-e512-200t "ackbytes-e512 impl e512 536870912 1"
want_spec ackbytes-f-200t       "ackbytes-f impl f $MIB128 0"
want_spec ackbytes-pg-a-1t      "ackbytes-a control - - -"
want_spec ackbytes-pg-a-1t-aa   "ackbytes-a control - - -"
want_spec ackbytes-pg-b-1t      "ackbytes-b impl - $MIB128 1"
for bad in ackbytes-a-200t ackbytes-b-200t ackbytes-d-50t ackbytes-b-50t-aa ackbytes-e128-200t \
           ackbytes-g-200t ackbytes-e64-50t conduit-50t; do
  if spec "$bad" >/dev/null 2>&1; then fail "spec accepted $bad, which the design does not run"; fi
done

# Format-only SHAs: `check` never resolves them. The real refs move (#3471's
# head is not final), so no test here pins one.
SHA_A=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
SHA_B=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
# arms_check [VAR=value...] ARM... — `check` with a valid baseline environment
# (v2, both refs, the design's 60,000 offered, TABLES from the caller), where any
# VAR=value given overrides it. Nothing inherited from the caller leaks in.
arms_check() {
  local envs=(CONDUIT_ENGINE=v2 "ACKBYTES_CONTROL_REF=$SHA_A" "ACKBYTES_IMPL_REF=$SHA_B" LOADER_RATE=60000)
  while [[ ${1:-} == *=* ]]; do envs+=("$1"); shift; done
  env -u ACKBYTES_CONTROL_REF -u ACKBYTES_IMPL_REF -u LOADER_RATE -u TABLES -u CONDUIT_ENGINE \
    "${envs[@]}" bash scripts/ackbytes-arms.sh check "$@" 2>/dev/null
}
arms_check TABLES=50 ackbytes-a-50t ackbytes-a-50t-aa ackbytes-b-50t ackbytes-kafka-b-50t conduit-50t ||
  fail "check refused a valid 50-table arm list"
arms_check TABLES=200 ackbytes-c-200t ackbytes-d-200t ackbytes-e64-200t ackbytes-kafka-f-200t ||
  fail "check refused a valid 200-table arm list"
arms_check TABLES=50 ACKBYTES_CONTROL_REF=78fbaf7f ackbytes-a-50t &&
  fail "check accepted an abbreviated control SHA"
arms_check TABLES=200 ACKBYTES_IMPL_REF= ackbytes-d-200t &&
  fail "check accepted an implementation arm with no ACKBYTES_IMPL_REF"
arms_check TABLES=200 ACKBYTES_IMPL_REF=main ackbytes-d-200t &&
  fail "check accepted a branch name for ACKBYTES_IMPL_REF"
arms_check TABLES=50 CONDUIT_ENGINE=classic ackbytes-b-50t &&
  fail "check accepted the classic engine"
# Offered load: the arms are defined at 60,000 records/s. run-aws.sh defaults
# LOADER_RATE to 20000 before it calls check, so a forgotten export is refused
# before an instance is paid for.
arms_check TABLES=50 LOADER_RATE=20000 ackbytes-a-50t &&
  fail "check accepted LOADER_RATE=20000 (the harness default)"
arms_check TABLES=50 LOADER_RATE= ackbytes-b-50t &&
  fail "check accepted an unset LOADER_RATE"
# TABLES: refused before provisioning, not only on the instance by run.sh.
arms_check TABLES=50 ackbytes-d-200t &&
  fail "check accepted ackbytes-d-200t at TABLES=50"
arms_check TABLES=200 ackbytes-kafka-a-50t-aa &&
  fail "check accepted ackbytes-kafka-a-50t-aa at TABLES=200"
arms_check TABLES=1 ackbytes-pg-a-1t ackbytes-pg-a-1t-aa ackbytes-pg-b-1t ||
  fail "check refused a valid Postgres-destination arm list"
arms_check TABLES=50 ackbytes-pg-b-1t &&
  fail "check accepted ackbytes-pg-b-1t at TABLES=50"
arms_check TABLES=1 ackbytes-pg-a-1t ackbytes-b-50t &&
  fail "check accepted a one- and a 50-table arm in one run"
arms_check TABLES=1 CONDUIT_ENGINE=classic ackbytes-pg-b-1t &&
  fail "check accepted the classic engine on the Postgres shape"
arms_check TABLES=1 LOADER_RATE=20000 ackbytes-pg-a-1t &&
  fail "check accepted LOADER_RATE=20000 on the Postgres shape"
arms_check TABLES=50 ackbytes-a-50t ackbytes-c-200t &&
  fail "check accepted a 50- and a 200-table arm in one run"
env -u ACKBYTES_CONTROL_REF -u ACKBYTES_IMPL_REF -u LOADER_RATE -u TABLES CONDUIT_ENGINE=classic \
  bash scripts/ackbytes-arms.sh check conduit connect 2>/dev/null ||
  fail "check refused a run with no byte-cap arm"

# The connector-version guard: a control and implementation pair that pin two
# different conduit-connector-postgres versions must be refused, because A/B
# would then measure the connector change too. Two commits in a throwaway repo.
gm=$(mktemp -d)
git init -q "$gm"
mkgomod() {
  printf 'module x\n\nrequire (\n\tgithub.com/conduitio/conduit-connector-postgres %s\n)\n' "$1" > "$gm/go.mod"
  git -C "$gm" add go.mod
  git -C "$gm" -c user.name=t -c user.email=t@t commit -q -m "$1"
  git -C "$gm" rev-parse HEAD
}
v0240=$(mkgomod v0.24.0)
v0241=$(mkgomod v0.24.1)
printf 'module x\n' > "$gm/go.mod"
git -C "$gm" add go.mod
git -C "$gm" -c user.name=t -c user.email=t@t commit -q -m none
none=$(git -C "$gm" rev-parse HEAD)
pair() { bash scripts/ackbytes-arms.sh connector-pair "$gm" "$1" "$2" 2>/dev/null; }
pair "$v0241" "$v0241" || fail "connector-pair refused two refs on the same connector"
pair "$v0240" "$v0241" && fail "connector-pair accepted v0.24.0 against v0.24.1 (the design's 78fbaf7f against #3471)"
pair "$none" "$none" && fail "connector-pair accepted refs that pin no Postgres connector"
pair "$v0241" "$none" && fail "connector-pair accepted an implementation that pins no Postgres connector"
rm -rf "$gm"
# ...and run.sh must call it, unconditionally once both refs are set, and stop
# on a refusal.
grep -qxF '  ackbytes_connector_pair ../.. "$ACKBYTES_CONTROL_REF" "$ACKBYTES_IMPL_REF" || exit 1' run.sh ||
  fail "run.sh does not stop on ackbytes_connector_pair"

# -- 3. the patches -------------------------------------------------------------
# want_patch <patch> <removed line> <added line>
want_patch() {
  local p=patches/$1.patch files minus plus
  [ -f "$p" ] || { fail "$p is missing"; return; }
  files=$(grep -E '^(---|\+\+\+) ' "$p" | awk '{print $2}' | sort -u | tr '\n' ' ')
  [ "$files" = "a/pkg/connector/source.go b/pkg/connector/source.go " ] ||
    fail "$p touches $files; it may change pkg/connector/source.go only"
  minus=$(grep -E '^-[^-]' "$p" || true)
  plus=$(grep -E '^\+[^+]' "$p" || true)
  [ "$minus" = "-$2" ] || fail "$p removes '$minus', want '-$2'"
  [ "$plus" = "+$3" ] || fail "$p adds '$plus', want '+$3'"
}
CONST='const DefaultSourceAckBacklogBytes = 128 << 20'
want_patch e64 "$CONST" 'const DefaultSourceAckBacklogBytes = 64 << 20'
want_patch e256 "$CONST" 'const DefaultSourceAckBacklogBytes = 256 << 20'
want_patch e512 "$CONST" 'const DefaultSourceAckBacklogBytes = 512 << 20'
want_patch f 'func (s *Source) ackFlushOnWait() bool { return !s.ackFlushOnWaitOff }' \
  'func (s *Source) ackFlushOnWait() bool { return false }'
for p in patches/*; do
  case "${p#patches/}" in e64.patch|e256.patch|e512.patch|f.patch) ;; *) fail "patches/ holds $p, which no arm applies" ;; esac
done

# Against #3471 itself, on request: ACKBYTES_TEST_IMPL_REF=<its head> (#3471's
# head moves, so no ref is pinned here, and CI's shallow checkout has none).
# run.sh applies with --check on every build regardless, and stops on failure.
IMPL=${ACKBYTES_TEST_IMPL_REF:-}
if [ -z "$IMPL" ]; then
  echo "skip: ACKBYTES_TEST_IMPL_REF unset, so the patches were not applied to #3471"
elif git -C ../.. cat-file -e "$IMPL^{commit}" 2>/dev/null; then
  tmp=$(mktemp -d)
  trap 'rm -rf "$tmp" "$FAILS"' EXIT
  here=$PWD
  # Its own repository, so git apply cannot pick up an enclosing one.
  git init -q "$tmp"
  mkdir -p "$tmp/pkg/connector"
  git -C ../.. show "$IMPL:pkg/connector/source.go" > "$tmp/pkg/connector/source.go"
  for p in e64 e256 e512 f; do
    git -C "$tmp" apply --check "$here/patches/$p.patch" ||
      fail "patches/$p.patch does not apply to $IMPL"
  done
  echo "patches apply to $IMPL"
else
  fail "ACKBYTES_TEST_IMPL_REF=$IMPL is not in this clone"
fi

# -- 4. bench.yml and run.sh agree with the arm list ----------------------------
python3 - <<'PY' || fail "bench.yml or run.sh disagrees with the arm list (above)"
import subprocess, sys
import yaml

cfg = yaml.safe_load(open("bench.yml"))
tools = cfg["tools"]
steps = cfg["tests"][0]["steps"]
hooks = {h["name"]: set(h.get("tools") or []) for s in steps.values() for h in s}
arms = [a for a in tools if a.startswith("ackbytes-")]
bad = []
if len(arms) != 23:
    bad.append("bench.yml has %d ackbytes tools, want 23 (10 arms x 2 shapes, 3 Postgres)" % len(arms))
for a in arms:
    spec = subprocess.run(["bash", "scripts/ackbytes-arms.sh", "spec", a],
                          capture_output=True, text=True)
    if spec.returncode != 0:
        bad.append("bench.yml tool %s is not in scripts/ackbytes-arms.sh" % a)
        continue
    control = spec.stdout.split()[1] == "control"
    kafka = a.startswith("ackbytes-kafka-")
    pg = a.startswith("ackbytes-pg-")
    want = "./tools/compose-conduit-%sackbytes.yml" % ("kafka-" if kafka else "pg-" if pg else "")
    if tools[a]["compose"] != want:
        bad.append("%s runs %s, want %s" % (a, tools[a]["compose"], want))
    if control == (a in hooks["ackbytes-gauge-check"]):
        bad.append("%s %s on ackbytes-gauge-check (controls are exempt, every "
                   "implementation arm is checked)" % (a, "is" if control else "is not"))
    for h in ("ackbytes-release-load", "mark-before", "mark-after",
              "ackbytes-wait-pipeline",
              "wait-and-count-before-kafka" if kafka else
              "wait-and-count-before-pg" if pg else "wait-and-snapshot-before",
              "count-after-kafka" if kafka else "count-after-pg" if pg else "count-after"):
        if a not in hooks.get(h, set()):
            bad.append("%s is missing from hook %s" % (a, h))
    if not kafka and not pg and a not in hooks["reset-sink"]:
        bad.append("%s is missing from hook reset-sink" % a)

# The gauge check must run before the gate is released, in the same step.
post = [h["name"] for h in steps["post-tool"]]
if post.index("ackbytes-gauge-check") > post.index("ackbytes-release-load"):
    bad.append("ackbytes-gauge-check runs after ackbytes-release-load: load would start unchecked")
# ...and after a wait for the arm's pipeline, run from OUTSIDE the Conduit
# container. benchi reads the Kafka shape's Conduit container, held in
# `created` by depends_on until Kafka is healthy, as a finished init container
# and runs post-tool at once, so an exec into it raced its start ("container
# ... is not running", 3 of 4 kafka-b rounds on 2026-12-03).
wait = {h["name"]: h for h in steps["post-tool"]}.get("ackbytes-wait-pipeline")
if wait is None:
    bad.append("no ackbytes-wait-pipeline hook: the gauge check would exec into a Conduit "
               "container benchi never waited for")
else:
    if post.index("ackbytes-wait-pipeline") > post.index("ackbytes-gauge-check"):
        bad.append("ackbytes-wait-pipeline runs after ackbytes-gauge-check")
    if wait["container"] == "cdcparity-conduit-ackbytes":
        bad.append("ackbytes-wait-pipeline execs into the Conduit container it waits for")
    missing = hooks["ackbytes-gauge-check"] - set(wait["tools"])
    if missing:
        bad.append("ackbytes-wait-pipeline does not cover %s" % sorted(missing))
# The verdict token must come from the script, never from hook text, because
# benchi logs every hook's command and run.sh greps benchi.log for it.
if "ACKBYTES_GAUGE_VERDICT" in open("bench.yml").read():
    bad.append("bench.yml spells out ACKBYTES_GAUGE_VERDICT; benchi logs hook text, so run.sh would read it as a verdict")

run_sh = open("run.sh").read()
for want in ("ackbytes-kafka-*)          loader_slots=conduit_kafka_mt_slot,ackbytes_load_gate",
             "ackbytes-pg-*)             loader_slots=$(slot_list conduit_slot),ackbytes_load_gate",
             "conduit-pg|connect-pg|conduit-pg-aa|ackbytes-pg-*) key=SRC_NET",
             "ackbytes-*)                loader_slots=conduit_mt_slot,ackbytes_load_gate",
             "git -C \"$scratch\" apply --check",
             "ACKBYTES_IMAGE=\"$ab_image\""):
    if want not in run_sh:
        bad.append("run.sh is missing: %s" % want)
for path in ("tools/compose-conduit-ackbytes.yml", "tools/compose-conduit-kafka-ackbytes.yml",
             "tools/compose-conduit-pg-ackbytes.yml"):
    svc = yaml.safe_load(open(path))["services"]["conduit"]
    if not svc["image"].startswith("${ACKBYTES_IMAGE:?"):
        bad.append("%s does not require ACKBYTES_IMAGE (an unset one must refuse, not fall back)" % path)
    if svc["container_name"] != "cdcparity-conduit-ackbytes":
        bad.append("%s container is %s, the gauge-check hook execs into cdcparity-conduit-ackbytes"
                   % (path, svc["container_name"]))
for m in bad:
    print("FAIL: " + m, file=sys.stderr)
sys.exit(1 if bad else 0)
PY

# -- 5. the gauge-check hook itself --------------------------------------------
# bench.yml's hook text, run as benchi runs it (sh -c), with a stub wget serving
# a fixture and the wait shortened. Its exit code and the verdict it prints must
# agree: run.sh records the printed verdict, benchi acts on the exit code.
hk=$(mktemp -d)
python3 -c '
import sys, yaml
d = yaml.safe_load(open("bench.yml"))
h = [h for h in d["tests"][0]["steps"]["post-tool"] if h["name"] == "ackbytes-gauge-check"][0]
sys.stdout.write(h["run"])' > "$hk/hook.sh"
grep -q -- '-ge 180' "$hk/hook.sh" || fail "the gauge-check hook no longer waits 180 polls; update this test"
sed -i.bak -e "s|/ackbytes/gauge-check.sh|$PWD/scripts/ackbytes-gauge-check.sh|" -e 's/-ge 180/-ge 2/' "$hk/hook.sh"
# The stub serves metrics.late from its LATE-th call on, and metrics before it,
# so a source that opens only at the final scrape can be modelled.
cat > "$hk/wget" <<EOF
#!/bin/sh
n=\$(( \$(cat "$hk/calls" 2>/dev/null || echo 0) + 1 ))
echo "\$n" > "$hk/calls"
if [ -f "$hk/metrics.late" ] && [ "\$n" -ge "\${LATE:-999}" ]; then cat "$hk/metrics.late"; else cat "$hk/metrics"; fi
EOF
chmod +x "$hk/wget"
# run_hook <fixture> <cap> [late fixture] — prints "<exit> <verdict>"
run_hook() {
  local out rc
  rm -f "$hk/calls" "$hk/metrics.late"
  printf '%s' "$1" > "$hk/metrics"
  [ -z "${3:-}" ] || printf '%s' "$3" > "$hk/metrics.late"
  out=$(PATH="$hk:$PATH" ACKBYTES_EXPECT_CAP=$2 ACKBYTES_EXPECT_FLUSH=1 ACKBYTES_EXPECT_SOURCES=1 \
        sh -c "$(cat "$hk/hook.sh")" 2>&1) && rc=0 || rc=$?
  echo "$rc $(printf '%s\n' "$out" | grep -oE 'ACKBYTES_GAUGE_VERDICT=[a-z]+' | tail -1 | cut -d= -f2)"
}
[ "$(run_hook "$(gauge 1.34217728e+08 1)" "$MIB128")" = "0 pass" ] ||
  fail "hook: a matching scrape did not exit 0 with pass"
[ "$(run_hook "$(gauge 1.34217728e+08 1)" 67108864)" = "1 fail" ] ||
  fail "hook: a mismatching scrape did not exit 1 with fail"
[ "$(run_hook "$(noise)" "$MIB128")" = "1 fail" ] ||
  fail "hook: no series after the wait did not exit 1 with fail"
# The source opens only by the final scrape (the third call: two polls, then
# final). A pass there must exit 0; it used to print pass and exit 1, so run.sh
# recorded `pass` for a round benchi voided.
[ "$(LATE=3 run_hook "$(noise)" "$MIB128" "$(gauge 1.34217728e+08 1)")" = "0 pass" ] ||
  fail "hook: a pass at the final scrape did not exit 0 (verdict and exit disagree)"
rm -rf "$hk"

# -- 6. the pipeline wait ------------------------------------------------------
# bench.yml's ackbytes-wait-pipeline hook, run as benchi runs it, with a stub psql
# that reports no active logical slot for its first N-1 calls and then one. It
# must wait through the inactive calls, exit 0 once the slot is active, and exit
# 1 (never 0) when the slot never becomes active.
wk=$(mktemp -d)
python3 -c '
import sys, yaml
d = yaml.safe_load(open("bench.yml"))
h = [h for h in d["tests"][0]["steps"]["post-tool"] if h["name"] == "ackbytes-wait-pipeline"]
sys.stdout.write(h[0]["run"] if h else "exit 0\n")' > "$wk/hook.sh"
if grep -q -- '-ge 180' "$wk/hook.sh"; then
  sed -i.bak -e 's/-ge 180/-ge 3/' -e 's/sleep 1/sleep 0/' "$wk/hook.sh"
else
  fail "the pipeline-wait hook does not wait 180 polls; update this test"
fi
cat > "$wk/psql" <<EOF
#!/bin/sh
n=\$(( \$(cat "$wk/calls" 2>/dev/null || echo 0) + 1 ))
echo "\$n" > "$wk/calls"
if [ "\$n" -ge "\${ACTIVE_FROM:-999}" ]; then echo 1; else echo 0; fi
EOF
chmod +x "$wk/psql"
run_wait() { rm -f "$wk/calls"; PATH="$wk:$PATH" ACTIVE_FROM=$1 sh -c "$(cat "$wk/hook.sh")" >/dev/null 2>&1 && echo 0 || echo 1; }
[ "$(run_wait 2)" = 0 ] || fail "wait hook: a slot active on the second poll did not exit 0"
[ "$(cat "$wk/calls" 2>/dev/null)" = 2 ] || fail "wait hook: it did not poll until the slot was active"
[ "$(run_wait 999)" = 1 ] || fail "wait hook: no active slot after the wait did not exit 1"
rm -rf "$wk"

fails=$(wc -l < "$FAILS" | tr -d ' ')
if [ "$fails" -gt 0 ]; then
  echo "$fails check(s) failed" >&2
  exit 1
fi
echo "ok: the byte-cap gauge check, arm list, patches and hooks fail closed"
