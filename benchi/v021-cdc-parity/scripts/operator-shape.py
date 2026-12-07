#!/usr/bin/env python3
"""Report the DEPLOYMENT SHAPE each arm actually ran in, from the same run
directories summarize.py reads.

Usage: operator-shape.py RESULTS_DIR [RESULTS_DIR ...] [--json]

summarize.py answers "how fast was it". This answers "what did an operator have
to run to get it", measured rather than asserted: how many containers the arm's
tool stack brought up, how much memory they used at peak, and how much of that
is coordination infrastructure the job itself does not need.

The measurement is `docker-stats.csv`, which run.sh samples every 5 s for the
whole of every arm. Nothing here reads a compose file for a number; compose
files are read only to say what SHOULD have been running, which is this
script's first oracle.

WHY THIS NEEDS ORACLES AT ALL. A shape claim fails the same way a throughput
claim does: an arm whose tool never started still has containers in
docker-stats.csv, and "1 container" would be the honest reading of a run where
the one container crashed on boot. Every number below is therefore gated:

  O1 compose agreement  — the tool containers measured in a round must be
                          exactly the `container_name`s in that arm's compose
                          file. A missing one means something did not start; an
                          extra one means the arm is not the shape its file
                          describes.
  O2 liveness           — every round of the arm must have delivered records
                          (runs.csv rows_delta > 0). A dead arm's container
                          count describes nothing.
  O3 infra invariance   — the shared infrastructure set must be identical
                          across every arm being compared. If it is not, the
                          arms did not run against the same world and the
                          comparison is void.
  O4 round agreement    — an arm's tool container set must be the same in every
                          round.
  O5 endpoint attribution — a broker in the stack counts as overhead only when
                          it is not the arm's own destination. The
                          Kafka-destination arms need a broker because the JOB
                          needs one; the Postgres-, S3- and file-destination
                          Connect arms need one because CONNECT needs one. The
                          arm -> destination map is explicit and fails closed on
                          an arm it does not know, so a new arm cannot be
                          silently credited with someone else's overhead.
  O6 work equivalence   — a memory RATIO between two arms is an efficiency
                          claim, and an efficiency claim is void when the two
                          arms did not move comparable work. The paired table
                          therefore prints the ratio as an efficiency figure
                          only when the two delivered rates are within
                          RATE_MARGIN; otherwise it prints the rate gap in its
                          place. The absolute footprints are printed either way,
                          because what an operator has to provision does not
                          depend on how fast either system ran.

A failed oracle prints the reason and exits non-zero, except O6, which
downgrades one claim rather than voiding the run: the footprints it guards are
still facts. Nothing here prints a number with a caveat attached and hopes the
caveat travels with it — the lesson of this harness is that it does not.

ON RATES AND THE CEILING RULE. O6 compares DELIVERED rates to ask whether two
arms did the same amount of work. That is not a capacity claim, so the ceiling
rule (README.md) does not gate it: both arms were offered the same load by the
same loader, and what each delivered is a fact about this run whether or not it
was that system's own limit. A rate printed here is never a throughput result;
summarize.py owns those, and it is the thing that will tell you they are
UNQUALIFIED.
"""
import csv
import glob
import json
import os
import re
import statistics
import sys
import textwrap

# Shared infrastructure, read from infra/compose.yml at runtime. Declared here
# only as the fallback when the file cannot be read, which is itself an error.
INFRA_COMPOSE = "infra/compose.yml"

# Containers that are message brokers. O5 needs to tell a broker apart from any
# other container in a stack; it does not need to know what kind.
BROKERS = {"cdcparity-kafka", "cdcparity-redpanda"}

# arm -> what the arm's pipeline writes to. O5 uses this to decide whether a
# broker in the stack is the destination (the job's own endpoint) or
# coordination infrastructure. Unknown arm -> refuse, rather than guess from
# the name: a guess here is how an arm gets credited with the wrong overhead.
# The loader-ceiling arm is not a deployment shape. It runs the loader against
# Postgres with NO CDC tool attached, to measure what the source can emit; it
# has no destination, no tool compose file and nothing an operator would deploy.
# summarize.py labels it "ceiling (not an arm)" and lag.py excludes it by
# construction; this script does the same, rather than refusing a whole pass
# because a non-arm has no entry in DESTINATION.
EXCLUDED_ARMS = {"loader-ceiling"}

DESTINATION = {
    "conduit": "file", "conduit-aa": "file", "connect": "file",
    "redpanda-connect": "file",
    "conduit-pg": "postgres", "conduit-pg-aa": "postgres",
    "connect-pg": "postgres",
    "conduit-s3": "s3", "conduit-s3-aa": "s3", "connect-s3": "s3",
    "conduit-kafka": "kafka", "conduit-kafka-aa": "kafka",
    "connect-kafka": "kafka", "connect-kafka-aa": "kafka",
    "conduit-50t": "file", "conduit-50t-aa": "file", "connect-50t": "file",
    "conduit-kafka-50t": "kafka", "conduit-kafka-50t-aa": "kafka",
    "connect-kafka-50t": "kafka",
}
# Byte-cap arms (scripts/ackbytes-arms.sh): the conduit-<N>t and
# conduit-kafka-<N>t shapes, one image per arm.
for _arm in ("a-50t", "a-50t-aa", "b-50t", "c-200t", "c-200t-aa", "d-200t",
             "e64-200t", "e256-200t", "e512-200t", "f-200t"):
    DESTINATION["ackbytes-" + _arm] = "file"
    DESTINATION["ackbytes-kafka-" + _arm] = "kafka"
# ...and the Postgres-destination shape (conduit-pg.yml at one table; #3498).
for _arm in ("a-1t", "a-1t-aa", "b-1t"):
    DESTINATION["ackbytes-pg-" + _arm] = "postgres"

# arm -> its Kafka Connect counterpart, for the paired table. Kept separate
# from summarize.py's PAIRS on purpose: that map pairs arms whose THROUGHPUT is
# comparable, and an A/A twin belongs there but not here (an A/A twin is the
# same shape as its primary, so pairing it would print the same row twice).
PAIRS = {
    "conduit": "connect",
    "conduit-pg": "connect-pg",
    "conduit-s3": "connect-s3",
    "conduit-kafka": "connect-kafka",
    "conduit-50t": "connect-50t",
    "conduit-kafka-50t": "connect-kafka-50t",
}

UNITS = {
    "B": 1, "kB": 1000, "KB": 1000, "MB": 1000**2, "GB": 1000**3,
    "KiB": 1024, "MiB": 1024**2, "GiB": 1024**3, "TiB": 1024**4,
}

# O6: how far two arms' delivered rates may differ and still support a memory
# ratio as an efficiency claim. 5% matches summarize.py's CEILING_MARGIN, which
# is the margin this harness already treats as "the same" for a rate.
RATE_MARGIN = 0.05

# Wrap generated prose so the committed markdown passes the repo's 120-column
# line-length rule. Tables are exempt from it; paragraphs are not.
WRAP_COLS = 100


class Void(Exception):
    """An oracle failed: the measurement describes nothing and is not printed."""


def mem_bytes(field):
    """Parse docker stats' MemUsage ("136.2MiB / 15.33GiB") to bytes.

    Returns None for a value this function does not understand, which the
    caller must treat as missing rather than zero: a zero would quietly lower
    a peak.
    """
    m = re.match(r"\s*([0-9.]+)\s*([A-Za-z]+)\s*$", field.split("/")[0])
    if not m or m.group(2) not in UNITS:
        return None
    return float(m.group(1)) * UNITS[m.group(2)]


def compose_container_names(path):
    """The `container_name` values in a compose file, in file order.

    A regex, not a YAML parse: these files are checked in beside this script
    and the key is always written at one indent level under a service. Parsing
    them with a YAML library would pull a dependency into a harness whose whole
    point is that it runs anywhere.
    """
    names = []
    with open(path, encoding="utf-8") as fh:
        for line in fh:
            m = re.match(r"\s*container_name:\s*(\S+)\s*$", line)
            if m:
                names.append(m.group(1))
    if not names:
        raise Void(f"{path} declares no container_name; cannot say what should run")
    return names


def arm_compose_files(bench_yml):
    """arm -> compose path, read out of bench.yml's `tools:` block.

    Reading the harness's own config is what keeps this script from drifting
    away from the benchmark it describes: an arm added to bench.yml is an arm
    this script knows about, with no second list to update.
    """
    out = {}
    in_tools = False
    arm = None
    with open(bench_yml, encoding="utf-8") as fh:
        for line in fh:
            if re.match(r"^tools:\s*$", line):
                in_tools = True
                continue
            if in_tools and re.match(r"^\S", line):
                break
            if not in_tools:
                continue
            m = re.match(r"^  ([A-Za-z0-9_-]+):\s*$", line)
            if m:
                arm = m.group(1)
                continue
            m = re.match(r"^    compose:\s*(\S+)\s*$", line)
            if m and arm:
                out[arm] = m.group(1)
                arm = None
    if not out:
        raise Void(f"{bench_yml} lists no tools; cannot resolve any arm's compose file")
    return out


def round_dirs(results_dir):
    """(arm, path) for every non-warmup round directory under results_dir."""
    out = []
    for path in sorted(glob.glob(os.path.join(results_dir, "*"))):
        base = os.path.basename(path)
        if not os.path.isdir(path) or base.startswith("warmup-"):
            continue
        m = re.match(r"^r\d+-(.+)$", base)
        if m:
            out.append((m.group(1), path))
    return out


def peaks(stats_csv):
    """container -> peak memory in bytes, over every sample in one round.

    Raises Void when a container has samples but none of them parsed: that is a
    format change, and silently reporting the containers that did parse would
    understate the stack.
    """
    seen, peak = set(), {}
    with open(stats_csv, encoding="utf-8") as fh:
        for row in csv.reader(fh):
            if len(row) < 4:
                continue
            name = row[1]
            seen.add(name)
            value = mem_bytes(row[3])
            if value is not None:
                peak[name] = max(peak.get(name, 0.0), value)
    unparsed = seen - set(peak)
    if unparsed:
        raise Void(
            f"{stats_csv}: no parseable MemUsage for {sorted(unparsed)}; "
            "docker stats format changed"
        )
    return peak


def liveness(results_dirs):
    """arm -> list of (rows_delta, rate_per_s) per non-warmup round.

    O2's and O6's input. A round whose rows_delta is NA is kept as None rather
    than dropped, so an arm that failed to report is visible instead of absent.
    The rate uses the REAL window (ts_after_ms - ts_before_ms), the same way
    summarize.py does, and is None when either timestamp is missing.
    """
    out = {}
    for results_dir in results_dirs:
        path = os.path.join(results_dir, "runs.csv")
        if not os.path.exists(path):
            continue
        with open(path, encoding="utf-8") as fh:
            for row in csv.DictReader(fh):
                if row.get("label", "").startswith("warmup"):
                    continue
                try:
                    delta = int((row.get("rows_delta") or "").strip())
                except ValueError:
                    delta = None
                rate = None
                try:
                    window = int(row["ts_after_ms"]) - int(row["ts_before_ms"])
                    if delta is not None and window > 0:
                        rate = delta / (window / 1000.0)
                except (KeyError, TypeError, ValueError):
                    rate = None
                out.setdefault(row["tool"], []).append((delta, rate))
    return out


def measure(results_dirs, harness_dir):
    """Per-arm shape, with every oracle applied. Raises Void on the first failure."""
    composes = arm_compose_files(os.path.join(harness_dir, "bench.yml"))
    infra = set(compose_container_names(os.path.join(harness_dir, INFRA_COMPOSE)))
    delivered = liveness(results_dirs)

    rounds_by_arm = {}
    for results_dir in results_dirs:
        for arm, path in round_dirs(results_dir):
            rounds_by_arm.setdefault(arm, []).append(path)

    arms = {}
    infra_sets = {}
    for arm, paths in sorted(rounds_by_arm.items()):
        if arm in EXCLUDED_ARMS:
            continue
        if arm not in composes:
            raise Void(f"arm {arm!r} has a round directory but no entry in bench.yml tools")
        expected = set(compose_container_names(os.path.join(harness_dir, composes[arm])))

        # O2: liveness. Checked before the container sets, because a dead arm's
        # sets are not worth reporting even when they agree.
        results = delivered.get(arm)
        if not results:
            raise Void(f"arm {arm!r}: no runs.csv rows, so nothing shows it ran")
        dead = [i for i, (v, _) in enumerate(results, 1) if v is None or v <= 0]
        if dead:
            raise Void(
                f"arm {arm!r}: round(s) {dead} delivered no records "
                "(rows_delta NA or 0); a dead arm's shape describes nothing"
            )
        rates = [r for _, r in results if r is not None]
        median_rate = statistics.median(rates) if rates else None

        per_round_tool, per_round_peak = [], []
        for path in sorted(paths):
            stats = os.path.join(path, "docker-stats.csv")
            if not os.path.exists(stats):
                raise Void(f"{path}: no docker-stats.csv; the round measured no containers")
            peak = peaks(stats)
            measured = set(peak)
            tool = measured - infra
            # O1: compose agreement.
            if tool != expected:
                missing, extra = sorted(expected - tool), sorted(tool - expected)
                raise Void(
                    f"arm {arm!r} in {os.path.basename(path)}: tool containers "
                    f"{sorted(tool)} do not match {composes[arm]} "
                    f"({sorted(expected)}); missing={missing} unexpected={extra}"
                )
            per_round_tool.append(frozenset(tool))
            per_round_peak.append(peak)
            infra_sets.setdefault(frozenset(measured & infra), []).append(f"{arm}/{os.path.basename(path)}")

        # O4: round agreement.
        if len(set(per_round_tool)) != 1:
            raise Void(
                f"arm {arm!r}: tool container set differs between rounds: "
                f"{[sorted(s) for s in sorted(set(per_round_tool), key=sorted)]}"
            )

        # O5: endpoint attribution.
        if arm not in DESTINATION:
            raise Void(
                f"arm {arm!r} is not in DESTINATION; refusing to guess whether a "
                "broker in its stack is its destination or its overhead"
            )
        destination = DESTINATION[arm]
        tool = set(per_round_tool[0])
        endpoint = {c for c in tool if c in BROKERS} if destination == "kafka" else set()
        overhead = {c for c in tool if c in BROKERS} - endpoint

        arms[arm] = {
            "destination": destination,
            "rounds": len(per_round_peak),
            # O6's input. NOT a throughput result: see the module docstring,
            # "ON RATES AND THE CEILING RULE".
            "median_delivered_per_s": median_rate,
            "containers": sorted(tool),
            "container_count": len(tool),
            "endpoint_containers": sorted(endpoint),
            "overhead_containers": sorted(overhead),
            # Peak per container is the max over rounds of the per-round peak,
            # so one quiet round cannot lower it.
            "peak_bytes": {
                c: max(p.get(c, 0.0) for p in per_round_peak) for c in sorted(tool)
            },
        }
        arms[arm]["stack_peak_bytes"] = sum(arms[arm]["peak_bytes"].values())
        arms[arm]["overhead_peak_bytes"] = sum(
            arms[arm]["peak_bytes"][c] for c in arms[arm]["overhead_containers"]
        )

    # O3: infra invariance.
    if len(infra_sets) > 1:
        detail = "; ".join(
            f"{sorted(s)} in {v[:3]}{'...' if len(v) > 3 else ''}"
            for s, v in infra_sets.items()
        )
        raise Void(
            "the shared infrastructure set is not identical across rounds, so the "
            f"arms did not run against the same world: {detail}"
        )
    return arms, sorted(next(iter(infra_sets))) if infra_sets else []


def para(text):
    """One prose paragraph, wrapped to WRAP_COLS.

    render()'s output is committed as results-operator-shape.md and linted at
    120 columns, so the generator has to produce wrapped prose; hand-wrapping
    the file afterwards would be undone by the next regeneration.
    """
    return textwrap.fill(" ".join(text.split()), width=WRAP_COLS)


def mib(value):
    return f"{value / UNITS['MiB']:.0f}"


def render(arms, infra):
    out = []
    out.append("## Deployment shape")
    out.append("")
    out.append(para(
        "Measured from `docker-stats.csv`, sampled every 5 s for the whole of "
        f"every round. Shared infrastructure, identical in every arm: "
        f"{', '.join('`%s`' % c for c in infra)}. The counts and sizes below are "
        "the TOOL stack only — what an operator runs to get the CDC job done."
    ))
    out.append("")
    out.append("| arm | destination | containers | peak | of which coordination |")
    out.append("| --- | --- | --- | --- | --- |")
    for arm, a in sorted(arms.items()):
        parts = " + ".join(
            f"`{c.replace('cdcparity-', '')}` {mib(a['peak_bytes'][c])}"
            for c in a["containers"]
        )
        coord = (
            f"{mib(a['overhead_peak_bytes'])} MiB "
            f"({', '.join('`%s`' % c.replace('cdcparity-', '') for c in a['overhead_containers'])})"
            if a["overhead_containers"]
            else "none"
        )
        out.append(
            f"| `{arm}` | {a['destination']} | {a['container_count']} | "
            f"{mib(a['stack_peak_bytes'])} MiB — {parts} | {coord} |"
        )
    out.append("")

    pairs = [(c, k) for c, k in PAIRS.items() if c in arms and k in arms]
    if pairs:
        out.append("### Paired")
        out.append("")
        out.append(para(
            "`containers` and `peak memory` are absolute: what an operator has to "
            "provision, which does not depend on how fast either side ran. "
            "`memory ratio` is an efficiency claim, so O6 prints one only when the "
            "two arms delivered rates within "
            f"{RATE_MARGIN:.0%} of each other; otherwise it names the work gap "
            "instead, because a footprint ratio between arms that moved different "
            "amounts of data is not an efficiency result."
        ))
        out.append("")
        out.append(
            "| destination | Conduit | Kafka Connect | containers | memory ratio |"
        )
        out.append("| --- | --- | --- | --- | --- |")
        unequal = []
        for conduit, connect in sorted(pairs, key=lambda p: arms[p[0]]["destination"]):
            c, k = arms[conduit], arms[connect]
            ratio = k["stack_peak_bytes"] / c["stack_peak_bytes"]
            plural = "container" if c["container_count"] == 1 else "containers"
            cr, kr = c["median_delivered_per_s"], k["median_delivered_per_s"]
            if cr and kr and max(cr, kr) > 0:
                gap = abs(cr - kr) / max(cr, kr)
                comparable = gap <= RATE_MARGIN
            else:
                gap, comparable = None, False
            if comparable:
                cell = f"**{ratio:.1f}x** at equal work"
            elif gap is None:
                cell = "not an efficiency claim (no rate recorded)"
            else:
                faster = "Connect" if kr > cr else "Conduit"
                cell = (
                    f"{ratio:.1f}x, NOT an efficiency claim — {faster} delivered "
                    f"{max(cr, kr) / min(cr, kr):.1f}x the work "
                    f"({cr:,.0f} vs {kr:,.0f}/s)"
                )
                unequal.append(c["destination"])
            out.append(
                f"| {c['destination']} | {c['container_count']} {plural}, "
                f"{mib(c['stack_peak_bytes'])} MiB | {k['container_count']} containers, "
                f"{mib(k['stack_peak_bytes'])} MiB | "
                f"{k['container_count'] - c['container_count']:+d} | {cell} |"
            )
        out.append("")
        kafka_dest = [p for p in pairs if arms[p[0]]["destination"] == "kafka"]
        if kafka_dest:
            out.append(para(
                "The Kafka-destination row is the control: there the broker is the "
                "job's own endpoint, so both sides must run one and the container "
                "counts match. Every other row is a shape where Conduit needs no "
                "broker and Kafka Connect does."
            ))
            out.append("")
        if unequal:
            out.append(para(
                "O6 withheld an efficiency claim for: "
                + ", ".join(sorted(set(unequal)))
                + ". The container counts and absolute footprints in those rows "
                "still stand; the ratio between them does not."
            ))
            out.append("")
    return "\n".join(out)


def main(argv):
    as_json = "--json" in argv
    dirs = [a for a in argv if not a.startswith("--")]
    if not dirs:
        print(__doc__.strip().splitlines()[2], file=sys.stderr)
        print("usage: operator-shape.py RESULTS_DIR [RESULTS_DIR ...] [--json]", file=sys.stderr)
        return 2
    harness_dir = os.environ.get(
        "HARNESS_DIR", os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
    )
    try:
        arms, infra = measure(dirs, harness_dir)
    except Void as exc:
        print(f"VOID: {exc}", file=sys.stderr)
        return 1
    except OSError as exc:
        print(f"VOID: {exc}", file=sys.stderr)
        return 1
    if not arms:
        print("VOID: no round directories found", file=sys.stderr)
        return 1
    if as_json:
        print(json.dumps({"infrastructure": infra, "arms": arms}, indent=2, sort_keys=True))
    else:
        print(render(arms, infra))
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
