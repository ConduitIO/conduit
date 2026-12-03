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
for bad in ackbytes-a-200t ackbytes-b-200t ackbytes-d-50t ackbytes-b-50t-aa ackbytes-e128-200t \
           ackbytes-g-200t ackbytes-e64-50t conduit-50t; do
  if spec "$bad" >/dev/null 2>&1; then fail "spec accepted $bad, which the design does not run"; fi
done

SHA_A=78fbaf7f0000000000000000000000000000000a
SHA_B=935619c62acc1d094416914e58588e975de51289
arms_check() { env -u ACKBYTES_CONTROL_REF -u ACKBYTES_IMPL_REF "$@"; }
if ! arms_check CONDUIT_ENGINE=v2 ACKBYTES_CONTROL_REF=$SHA_A ACKBYTES_IMPL_REF=$SHA_B \
     bash scripts/ackbytes-arms.sh check ackbytes-a-50t ackbytes-b-50t ackbytes-f-200t conduit 2>/dev/null; then
  fail "check refused a valid arm list"
fi
if arms_check CONDUIT_ENGINE=v2 ACKBYTES_CONTROL_REF=78fbaf7f ACKBYTES_IMPL_REF=$SHA_B \
   bash scripts/ackbytes-arms.sh check ackbytes-a-50t 2>/dev/null; then
  fail "check accepted an abbreviated control SHA"
fi
if arms_check CONDUIT_ENGINE=v2 ACKBYTES_CONTROL_REF=$SHA_A \
   bash scripts/ackbytes-arms.sh check ackbytes-d-200t 2>/dev/null; then
  fail "check accepted an implementation arm with no ACKBYTES_IMPL_REF"
fi
if arms_check CONDUIT_ENGINE=v2 ACKBYTES_CONTROL_REF=$SHA_A ACKBYTES_IMPL_REF=main \
   bash scripts/ackbytes-arms.sh check ackbytes-d-200t 2>/dev/null; then
  fail "check accepted a branch name for ACKBYTES_IMPL_REF"
fi
if arms_check CONDUIT_ENGINE=classic ACKBYTES_CONTROL_REF=$SHA_A ACKBYTES_IMPL_REF=$SHA_B \
   bash scripts/ackbytes-arms.sh check ackbytes-b-50t 2>/dev/null; then
  fail "check accepted the classic engine"
fi
if ! arms_check CONDUIT_ENGINE=classic bash scripts/ackbytes-arms.sh check conduit connect 2>/dev/null; then
  fail "check refused a run with no byte-cap arm"
fi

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

# Against #3471 itself, when this clone has it (CI's shallow checkout does not;
# run.sh applies with --check on every build regardless, and stops on failure).
IMPL=${ACKBYTES_TEST_IMPL_REF:-$SHA_B}
if git -C ../.. cat-file -e "$IMPL^{commit}" 2>/dev/null; then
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
  echo "skip: $IMPL is not in this clone, so the patches were not applied to it"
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
if len(arms) != 20:
    bad.append("bench.yml has %d ackbytes tools, want 20 (10 arms x 2 shapes)" % len(arms))
for a in arms:
    spec = subprocess.run(["bash", "scripts/ackbytes-arms.sh", "spec", a],
                          capture_output=True, text=True)
    if spec.returncode != 0:
        bad.append("bench.yml tool %s is not in scripts/ackbytes-arms.sh" % a)
        continue
    control = spec.stdout.split()[1] == "control"
    kafka = a.startswith("ackbytes-kafka-")
    want = "./tools/compose-conduit-%sackbytes.yml" % ("kafka-" if kafka else "")
    if tools[a]["compose"] != want:
        bad.append("%s runs %s, want %s" % (a, tools[a]["compose"], want))
    if control == (a in hooks["ackbytes-gauge-check"]):
        bad.append("%s %s on ackbytes-gauge-check (controls are exempt, every "
                   "implementation arm is checked)" % (a, "is" if control else "is not"))
    for h in ("ackbytes-release-load", "mark-before", "mark-after",
              "wait-and-count-before-kafka" if kafka else "wait-and-count-before",
              "count-after-kafka" if kafka else "count-after"):
        if a not in hooks[h]:
            bad.append("%s is missing from hook %s" % (a, h))
    if not kafka and a not in hooks["reset-sink"]:
        bad.append("%s is missing from hook reset-sink" % a)

# The gauge check must run before the gate is released, in the same step.
post = [h["name"] for h in steps["post-tool"]]
if post.index("ackbytes-gauge-check") > post.index("ackbytes-release-load"):
    bad.append("ackbytes-gauge-check runs after ackbytes-release-load: load would start unchecked")
# The verdict token must come from the script, never from hook text, because
# benchi logs every hook's command and run.sh greps benchi.log for it.
if "ACKBYTES_GAUGE_VERDICT" in open("bench.yml").read():
    bad.append("bench.yml spells out ACKBYTES_GAUGE_VERDICT; benchi logs hook text, so run.sh would read it as a verdict")

run_sh = open("run.sh").read()
for want in ("ackbytes-kafka-*)          loader_slots=conduit_kafka_mt_slot,ackbytes_load_gate",
             "ackbytes-*)                loader_slots=conduit_mt_slot,ackbytes_load_gate",
             "git -C \"$scratch\" apply --check",
             "ACKBYTES_IMAGE=\"$ab_image\""):
    if want not in run_sh:
        bad.append("run.sh is missing: %s" % want)
for path in ("tools/compose-conduit-ackbytes.yml", "tools/compose-conduit-kafka-ackbytes.yml"):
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

fails=$(wc -l < "$FAILS" | tr -d ' ')
if [ "$fails" -gt 0 ]; then
  echo "$fails check(s) failed" >&2
  exit 1
fi
echo "ok: the byte-cap gauge check, arm list, patches and hooks fail closed"
