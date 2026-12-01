#!/usr/bin/env python3
"""operator-shape.py's oracles must FIRE, not merely exist.

Every number operator-shape.py prints is gated by one of six oracles, and an
oracle nobody has seen fail is a comment. This builds a synthetic harness and
results tree, proves the happy path prints the shape, then breaks each oracle
in turn and requires a non-zero exit naming the reason.

The fixture is built here rather than committed because each case needs a
one-line mutation of the same tree, and a directory of nine near-identical
copies is harder to read than the code that makes them.

Usage: test-operator-shape.py   (run from anywhere; exits non-zero on failure)
"""
import json
import os
import shutil
import subprocess
import sys
import tempfile

SCRIPT = os.path.join(os.path.dirname(os.path.abspath(__file__)), "operator-shape.py")

# Three real arm names, because DESTINATION in the script under test is keyed
# on the arms the harness actually defines: one Conduit arm whose destination
# is Postgres (no broker), its Connect counterpart (broker as overhead), and a
# Kafka-destination Conduit arm (broker as the job's own endpoint).
TOOLS = {
    "conduit-pg": ("tools/compose-conduit-pg.yml", ["cdcparity-conduit-pg"]),
    "connect-pg": ("tools/compose-connect-pg.yml", ["cdcparity-kafka", "cdcparity-connect-pg"]),
    "conduit-kafka": ("tools/compose-conduit-kafka.yml", ["cdcparity-kafka", "cdcparity-conduit-kafka"]),
}
INFRA = ["cdcparity-postgres", "cdcparity-loader", "cdcparity-counter"]
MEM = {
    "cdcparity-conduit-pg": "136MiB",
    "cdcparity-connect-pg": "2094MiB",
    "cdcparity-conduit-kafka": "135MiB",
    "cdcparity-kafka": "940MiB",
    "cdcparity-postgres": "512MiB",
    "cdcparity-loader": "8MiB",
    "cdcparity-counter": "4MiB",
}
ROUNDS = 2

failures = []


def check(name, condition, detail=""):
    if condition:
        return True
    failures.append(f"{name}: {detail}")
    return False


def write(path, text):
    os.makedirs(os.path.dirname(path), exist_ok=True)
    with open(path, "w", encoding="utf-8") as fh:
        fh.write(text)


def build(root):
    """A harness directory and a results directory that every oracle passes."""
    harness = os.path.join(root, "harness")
    lines = ["infrastructure:\n", "  postgres:\n", "    compose: ./infra/compose.yml\n", "tools:\n"]
    for arm, (compose, _) in TOOLS.items():
        lines.append(f"  {arm}:\n")
        lines.append(f"    compose: ./{compose}\n")
    lines.append("metrics:\n  docker:\n    collector: docker\n")
    write(os.path.join(harness, "bench.yml"), "".join(lines))

    write(
        os.path.join(harness, "infra/compose.yml"),
        "services:\n"
        + "".join(
            f"  {c.replace('cdcparity-', '')}:\n    container_name: {c}\n" for c in INFRA
        ),
    )
    for arm, (compose, containers) in TOOLS.items():
        write(
            os.path.join(harness, compose),
            "services:\n"
            + "".join(
                f"  {c.replace('cdcparity-', '')}:\n    container_name: {c}\n"
                for c in containers
            ),
        )

    results = os.path.join(root, "results")
    rows = ["label,tool,rows_before,rows_after,rows_delta,ts_before_ms,ts_after_ms,src_before,src_after\n"]
    for arm in TOOLS:
        rows.append(f"warmup-{arm},{arm},0,10,10,0,1000,10,10\n")
        for r in range(1, ROUNDS + 1):
            rows.append(f"r{r}-{arm},{arm},0,500000,500000,0,60000,500000,500000\n")
    write(os.path.join(results, "runs.csv"), "".join(rows))

    for arm, (_, containers) in TOOLS.items():
        for r in range(1, ROUNDS + 1):
            stats = []
            for ts in (100, 105, 110):
                for c in containers + INFRA:
                    stats.append(f"{ts},{c},3.0%,{MEM[c]} / 15.33GiB,1kB / 2kB,0B / 0B\n")
            write(os.path.join(results, f"r{r}-{arm}", "docker-stats.csv"), "".join(stats))
            # A warmup round exists on disk and must be ignored.
            write(os.path.join(results, f"warmup-{arm}", "docker-stats.csv"), "".join(stats))
    return harness, results


def run(harness, results, as_json=False):
    cmd = [sys.executable, SCRIPT, results] + (["--json"] if as_json else [])
    env = dict(os.environ, HARNESS_DIR=harness)
    return subprocess.run(cmd, capture_output=True, text=True, env=env, check=False)


def case(name, mutate, expect_void, expect_in_stderr=None):
    """Build a fresh tree, mutate it, run, and check the verdict."""
    with tempfile.TemporaryDirectory() as root:
        harness, results = build(root)
        mutate(harness, results)
        proc = run(harness, results)
        if expect_void:
            if not check(name, proc.returncode != 0, f"expected non-zero exit, got 0 and:\n{proc.stdout}"):
                return
            check(name, "VOID:" in proc.stderr, f"stderr did not say VOID: {proc.stderr!r}")
            if expect_in_stderr:
                check(
                    name,
                    expect_in_stderr in proc.stderr,
                    f"stderr did not mention {expect_in_stderr!r}: {proc.stderr!r}",
                )
        else:
            check(name, proc.returncode == 0, f"expected exit 0, got {proc.returncode}: {proc.stderr}")


def noop(_harness, _results):
    pass


def main():
    if not os.path.exists(SCRIPT):
        print(f"missing {SCRIPT}", file=sys.stderr)
        return 1

    # The happy path, and what it actually says.
    with tempfile.TemporaryDirectory() as root:
        harness, results = build(root)
        proc = run(harness, results)
        check("happy path exits 0", proc.returncode == 0, proc.stderr)
        out = proc.stdout
        check("happy path names the Conduit arm's single container",
              "| `conduit-pg` | postgres | 1 |" in out, out)
        check("happy path names the Connect arm's two containers",
              "| `connect-pg` | postgres | 2 |" in out, out)
        check("happy path reports the broker as coordination for a Postgres destination",
              "940 MiB (`kafka`)" in out, out)
        check("happy path reports NO coordination for a Kafka destination",
              "| `conduit-kafka` | kafka | 2 | 1075 MiB — `conduit-kafka` 135 + `kafka` 940 | none |" in out,
              out)
        check("happy path pairs the two Postgres arms",
              "| postgres | 1 container, 136 MiB | 2 containers, 3034 MiB | +1 |" in out, out)
        # Every arm in the fixture delivers the same rows over the same window,
        # so O6 must grant the efficiency claim.
        check("O6 grants an efficiency claim when both arms moved the same work",
              "**22.3x** at equal work" in out, out)
        check("O6 says nothing was withheld when every pair is comparable",
              "O6 withheld" not in out, out)

        proc = run(harness, results, as_json=True)
        check("--json exits 0", proc.returncode == 0, proc.stderr)
        try:
            data = json.loads(proc.stdout)
        except json.JSONDecodeError as exc:
            data = None
            failures.append(f"--json did not emit JSON: {exc}")
        if data:
            check("--json lists the shared infrastructure",
                  sorted(data["infrastructure"]) == sorted(INFRA), data["infrastructure"])
            pg = data["arms"]["conduit-pg"]
            check("--json counts the Conduit arm's containers", pg["container_count"] == 1, pg)
            check("--json records both rounds", pg["rounds"] == ROUNDS, pg)
            check("--json credits the Conduit arm with no overhead",
                  pg["overhead_peak_bytes"] == 0, pg)
            kafka = data["arms"]["conduit-kafka"]
            check("--json treats a Kafka destination's broker as an endpoint",
                  kafka["endpoint_containers"] == ["cdcparity-kafka"]
                  and kafka["overhead_containers"] == [],
                  kafka)
            connect = data["arms"]["connect-pg"]
            check("--json treats a Connect broker as overhead",
                  connect["overhead_containers"] == ["cdcparity-kafka"]
                  and connect["endpoint_containers"] == [],
                  connect)

    # O1: a tool container that the compose file declares but that never ran.
    def drop_container(_harness, results):
        path = os.path.join(results, "r1-connect-pg", "docker-stats.csv")
        kept = [l for l in open(path, encoding="utf-8") if "cdcparity-kafka" not in l]
        write(path, "".join(kept))

    case("O1 fires on a container that never started", drop_container, True,
         "missing=['cdcparity-kafka']")

    # O1: a container nobody declared.
    def add_container(_harness, results):
        path = os.path.join(results, "r1-conduit-pg", "docker-stats.csv")
        with open(path, "a", encoding="utf-8") as fh:
            fh.write("120,cdcparity-stowaway,1.0%,64MiB / 15.33GiB,0B / 0B,0B / 0B\n")

    case("O1 fires on an undeclared container", add_container, True,
         "unexpected=['cdcparity-stowaway']")

    # O2: an arm that delivered nothing. This is the oracle that separates a
    # one-container stack from a one-container stack that crashed.
    def zero_rows(_harness, results):
        path = os.path.join(results, "runs.csv")
        out = []
        for line in open(path, encoding="utf-8"):
            if line.startswith("r2-conduit-pg,"):
                line = line.replace(",0,500000,500000,", ",0,0,0,")
            out.append(line)
        write(path, "".join(out))

    case("O2 fires on an arm that delivered no records", zero_rows, True,
         "delivered no records")

    def na_rows(_harness, results):
        path = os.path.join(results, "runs.csv")
        out = []
        for line in open(path, encoding="utf-8"):
            if line.startswith("r1-conduit-pg,"):
                line = "r1-conduit-pg,conduit-pg,NA,NA,NA,NA,NA,NA,NA\n"
            out.append(line)
        write(path, "".join(out))

    case("O2 fires on a round that reported NA", na_rows, True, "delivered no records")

    def no_runs_csv(_harness, results):
        os.remove(os.path.join(results, "runs.csv"))

    case("O2 fires when no runs.csv shows the arm ran", no_runs_csv, True, "no runs.csv rows")

    # O3: the arms did not run against the same world.
    def shift_infra(_harness, results):
        path = os.path.join(results, "r1-connect-pg", "docker-stats.csv")
        kept = [l for l in open(path, encoding="utf-8") if "cdcparity-counter" not in l]
        write(path, "".join(kept))

    case("O3 fires when the infrastructure set differs between arms", shift_infra, True,
         "same world")

    # O4: one round of an arm brought up a different stack.
    def differ_between_rounds(harness, results):
        # Declare a second container for conduit-pg, and let only r2 run it, so
        # r1 is missing it. O1 fires first for r1 - which is the point: the two
        # oracles overlap and either one catching this is correct. Assert on the
        # arm, not on which oracle spoke.
        write(
            os.path.join(harness, "tools/compose-conduit-pg.yml"),
            "services:\n"
            "  conduit:\n    container_name: cdcparity-conduit-pg\n"
            "  sidecar:\n    container_name: cdcparity-sidecar\n",
        )
        path = os.path.join(results, "r2-conduit-pg", "docker-stats.csv")
        with open(path, "a", encoding="utf-8") as fh:
            fh.write("120,cdcparity-sidecar,1.0%,32MiB / 15.33GiB,0B / 0B,0B / 0B\n")

    case("O4/O1 fire when an arm's stack differs between rounds", differ_between_rounds, True,
         "conduit-pg")

    # O5: an arm the destination map does not know. Fail closed, never guess.
    def unknown_arm(harness, results):
        with open(os.path.join(harness, "bench.yml"), "a", encoding="utf-8") as fh:
            pass
        text = open(os.path.join(harness, "bench.yml"), encoding="utf-8").read()
        text = text.replace(
            "tools:\n", "tools:\n  conduit-mystery:\n    compose: ./tools/compose-mystery.yml\n"
        )
        write(os.path.join(harness, "bench.yml"), text)
        write(
            os.path.join(harness, "tools/compose-mystery.yml"),
            "services:\n  conduit:\n    container_name: cdcparity-conduit-mystery\n",
        )
        src = os.path.join(results, "r1-conduit-pg", "docker-stats.csv")
        dst = os.path.join(results, "r1-conduit-mystery", "docker-stats.csv")
        os.makedirs(os.path.dirname(dst), exist_ok=True)
        text = open(src, encoding="utf-8").read().replace(
            "cdcparity-conduit-pg", "cdcparity-conduit-mystery"
        )
        write(dst, text)
        with open(os.path.join(results, "runs.csv"), "a", encoding="utf-8") as fh:
            fh.write("r1-conduit-mystery,conduit-mystery,0,500000,500000,0,60000,500000,500000\n")

    case("O5 fires on an arm whose destination is unknown", unknown_arm, True,
         "refusing to guess")

    # A round directory with no stats at all.
    def no_stats(_harness, results):
        os.remove(os.path.join(results, "r1-conduit-pg", "docker-stats.csv"))

    case("a round with no docker-stats.csv is void", no_stats, True, "no docker-stats.csv")

    # A docker stats format change must not be read as a smaller stack.
    def break_mem_format(_harness, results):
        path = os.path.join(results, "r1-connect-pg", "docker-stats.csv")
        out = []
        for line in open(path, encoding="utf-8"):
            if "cdcparity-kafka" in line:
                line = line.replace("940MiB / 15.33GiB", "940 mebibytes of 15.33 gibibytes")
            out.append(line)
        write(path, "".join(out))

    case("an unparseable MemUsage is void, not a zero", break_mem_format, True,
         "format changed")

    # A results directory with nothing in it.
    def empty_results(_harness, results):
        shutil.rmtree(results)
        os.makedirs(results)

    case("an empty results directory is void", empty_results, True)

    # O6: the ratio is withheld when the two arms did not move the same work.
    # This is the one oracle that downgrades a claim instead of voiding the run,
    # so it is checked on stdout of a SUCCESSFUL run, not on a non-zero exit.
    with tempfile.TemporaryDirectory() as root:
        harness, results = build(root)
        path = os.path.join(results, "runs.csv")
        out_lines = []
        for line in open(path, encoding="utf-8"):
            if line.startswith(("r1-connect-pg,", "r2-connect-pg,")):
                # Same window, three times the rows: Connect moved 3x the work.
                line = line.replace(",0,500000,500000,", ",0,1500000,1500000,")
            out_lines.append(line)
        write(path, "".join(out_lines))
        proc = run(harness, results)
        check("O6 case still exits 0 (it downgrades a claim, it does not void the run)",
              proc.returncode == 0, proc.stderr)
        out = proc.stdout
        check("O6 withholds the efficiency claim when the work differs",
              "NOT an efficiency claim" in out and "3.0x the work" in out, out)
        check("O6 names which destinations it withheld for",
              "O6 withheld an efficiency claim for: postgres" in out, out)
        # The fixture has exactly one pair, so a withheld claim means no "equal
        # work" cell survives. The absolute footprints must still be printed:
        # that is the whole point of O6 downgrading rather than voiding.
        check("O6 still prints the absolute footprints it did not withhold",
              "2 containers, 3034 MiB" in out, out)
        check("O6 withheld the only pair's claim, so no equal-work cell remains",
              "at equal work" not in out, out)

    # THE CEILING ARM. `loader-ceiling` is a bench.yml tool with its own compose
    # file and its own round directories, but it is not a deployment shape: it
    # runs the loader against Postgres with no CDC tool attached, so it has no
    # destination and nothing an operator would deploy. Before this case, every
    # thirteen-arm pass voided the WHOLE report with "arm 'loader-ceiling' is
    # not in DESTINATION" — a non-arm's absence from a map suppressed twelve
    # real arms' footprints. The arm must be skipped and the rest reported.
    with tempfile.TemporaryDirectory() as root:
        harness, results = build(root)
        # A tool entry in bench.yml, a compose file, rounds and samples: exactly
        # the shape the real harness writes.
        bench = os.path.join(harness, "bench.yml")
        text = open(bench, encoding="utf-8").read().replace(
            "metrics:\n", "  loader-ceiling:\n    compose: ./ceiling.yml\nmetrics:\n", 1
        )
        write(bench, text)
        write(
            os.path.join(harness, "ceiling.yml"),
            "services:\n  ceiling:\n    container_name: cdcparity-ceiling\n",
        )
        rows = open(os.path.join(results, "runs.csv"), encoding="utf-8").read()
        extra = [f"warmup-loader-ceiling,loader-ceiling,0,10,10,0,1000,10,10\n"]
        for r in range(1, ROUNDS + 1):
            extra.append(
                f"r{r}-loader-ceiling,loader-ceiling,0,500000,500000,0,60000,500000,500000\n"
            )
        write(os.path.join(results, "runs.csv"), rows + "".join(extra))
        stats = []
        for ts in (100, 105, 110):
            stats.append(f"{ts},cdcparity-ceiling,3.0%,100MiB / 15.33GiB,1kB / 2kB,0B / 0B\n")
            for c in INFRA:
                stats.append(f"{ts},{c},3.0%,{MEM[c]} / 15.33GiB,1kB / 2kB,0B / 0B\n")
        for d in [f"r{r}-loader-ceiling" for r in range(1, ROUNDS + 1)] + ["warmup-loader-ceiling"]:
            write(os.path.join(results, d, "docker-stats.csv"), "".join(stats))

        proc = run(harness, results)
        check("a loader-ceiling arm does not void the report", proc.returncode == 0, proc.stderr)
        check("the ceiling arm is not reported as a deployment shape",
              "loader-ceiling" not in proc.stdout, proc.stdout)
        check("the real arms are still reported alongside it",
              "conduit-pg" in proc.stdout and "connect-pg" in proc.stdout, proc.stdout)

    # An arm that is NOT the ceiling and NOT in DESTINATION must still void: the
    # exclusion is one named non-arm, not a licence to guess at any new arm.
    def unknown_real_arm(harness, results):
        bench = os.path.join(harness, "bench.yml")
        text = open(bench, encoding="utf-8").read().replace(
            "metrics:\n", "  conduit-mystery:\n    compose: ./mystery.yml\nmetrics:\n", 1
        )
        write(bench, text)
        write(
            os.path.join(harness, "mystery.yml"),
            "services:\n  mystery:\n    container_name: cdcparity-mystery\n",
        )
        rows = open(os.path.join(results, "runs.csv"), encoding="utf-8").read()
        extra = []
        for r in range(1, ROUNDS + 1):
            extra.append(
                f"r{r}-conduit-mystery,conduit-mystery,0,500000,500000,0,60000,500000,500000\n"
            )
        write(os.path.join(results, "runs.csv"), rows + "".join(extra))
        stats = []
        for ts in (100, 105, 110):
            stats.append(f"{ts},cdcparity-mystery,3.0%,100MiB / 15.33GiB,1kB / 2kB,0B / 0B\n")
            for c in INFRA:
                stats.append(f"{ts},{c},3.0%,{MEM[c]} / 15.33GiB,1kB / 2kB,0B / 0B\n")
        for r in range(1, ROUNDS + 1):
            write(os.path.join(results, f"r{r}-conduit-mystery", "docker-stats.csv"), "".join(stats))

    case("an arm with no destination entry is still void", unknown_real_arm, True, "DESTINATION")

    # Every arm the REAL bench.yml defines must have a DESTINATION entry. The
    # script voids on an unknown arm by design, so an arm added to bench.yml
    # without one here would void every operator-shape pass that includes it;
    # catch that statically, the day the arm is added. The multi-table arms
    # (conduit-50t, conduit-kafka-50t, their -aa twins and Connect counterparts)
    # are the reason this check exists.
    import importlib.util
    spec = importlib.util.spec_from_file_location("operator_shape", SCRIPT)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    real_bench = os.path.join(os.path.dirname(os.path.dirname(SCRIPT)), "bench.yml")
    real_arms = set(mod.arm_compose_files(real_bench)) - mod.EXCLUDED_ARMS
    missing = sorted(real_arms - set(mod.DESTINATION))
    check("every bench.yml arm has a DESTINATION entry", not missing, f"missing: {missing}")
    unknown = sorted((set(mod.PAIRS) | set(mod.PAIRS.values())) - real_arms)
    check("every PAIRS arm is defined in bench.yml", not unknown, f"not in bench.yml: {unknown}")
    for arm in ("conduit-50t", "conduit-50t-aa", "connect-50t",
                "conduit-kafka-50t", "conduit-kafka-50t-aa", "connect-kafka-50t"):
        check(f"multi-table arm {arm} is defined in bench.yml", arm in real_arms)
    check("conduit-50t is a file arm paired with connect-50t",
          mod.DESTINATION.get("conduit-50t") == "file"
          and mod.PAIRS.get("conduit-50t") == "connect-50t")
    check("conduit-kafka-50t is a kafka arm paired with connect-kafka-50t",
          mod.DESTINATION.get("conduit-kafka-50t") == "kafka"
          and mod.PAIRS.get("conduit-kafka-50t") == "connect-kafka-50t")

    # And a multi-table pair runs through the whole report, not just the map:
    # the Kafka arm's broker is its endpoint, as for conduit-kafka.
    def multitable_arms(harness, results):
        text = open(os.path.join(harness, "bench.yml"), encoding="utf-8").read()
        text = text.replace(
            "tools:\n",
            "tools:\n"
            "  conduit-kafka-50t:\n    compose: ./tools/compose-conduit-kafka-50t.yml\n"
            "  connect-kafka-50t:\n    compose: ./tools/compose-connect-kafka.yml\n",
        )
        write(os.path.join(harness, "bench.yml"), text)
        write(
            os.path.join(harness, "tools/compose-conduit-kafka-50t.yml"),
            "services:\n  kafka:\n    container_name: cdcparity-kafka\n"
            "  conduit:\n    container_name: cdcparity-conduit-kafka-50t\n",
        )
        write(
            os.path.join(harness, "tools/compose-connect-kafka.yml"),
            "services:\n  kafka:\n    container_name: cdcparity-kafka\n"
            "  connect:\n    container_name: cdcparity-connect-kafka\n",
        )
        extra = []
        for arm, conts in (("conduit-kafka-50t", ["cdcparity-kafka", "cdcparity-conduit-kafka-50t"]),
                           ("connect-kafka-50t", ["cdcparity-kafka", "cdcparity-connect-kafka"])):
            for r in range(1, ROUNDS + 1):
                extra.append(f"r{r}-{arm},{arm},0,500000,500000,0,60000,500000,500000\n")
                stats = []
                for ts in (100, 105, 110):
                    for c in conts + INFRA:
                        stats.append(f"{ts},{c},3.0%,{MEM.get(c, '700MiB')} / 15.33GiB,1kB / 2kB,0B / 0B\n")
                write(os.path.join(results, f"r{r}-{arm}", "docker-stats.csv"), "".join(stats))
        with open(os.path.join(results, "runs.csv"), "a", encoding="utf-8") as fh:
            fh.write("".join(extra))

    with tempfile.TemporaryDirectory() as root:
        harness, results = build(root)
        multitable_arms(harness, results)
        proc = run(harness, results, as_json=True)
        if check("the multi-table Kafka pair is reported, not voided", proc.returncode == 0, proc.stderr):
            report = json.loads(proc.stdout)
            arms = report.get("arms", report)
            got = arms.get("conduit-kafka-50t", {})
            check("conduit-kafka-50t's broker is its endpoint",
                  got.get("endpoint_containers") == ["cdcparity-kafka"], str(got))
            check("connect-kafka-50t is reported", "connect-kafka-50t" in arms, str(list(arms)))

    # The baseline must still pass after all that, so the cases above are
    # mutations and not a broken fixture.
    case("the unmutated fixture still passes", noop, False)

    if failures:
        print("FAIL", file=sys.stderr)
        for f in failures:
            print(f"  {f}", file=sys.stderr)
        return 1
    print(
        "ok: operator-shape.py prints the shape, and all six oracles fire — "
        "a container that never started, an undeclared one, an arm that "
        "delivered nothing, a shifted infrastructure set, a stack that differs "
        "between rounds, an unknown destination, a missing sample file and a "
        "changed docker stats format are each refused"
    )
    return 0


if __name__ == "__main__":
    sys.exit(main())
