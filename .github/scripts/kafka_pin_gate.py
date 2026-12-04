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

  1. the version that is COMPILED is at least the floor in
     .github/kafka-mirror-min-version.txt. It is read from the build graph
     (`go list -m -json`), never from the text of a `require` line: a replace, a
     workspace or an indirect bump makes the two differ. A module that resolves
     to a replace, or a build that uses a go.work workspace, fails. The loudly
     named `--i-accept-an-unverified-kafka-connector REASON` accepts a LOCAL-PATH
     replace only (never a fork or another version of the module): it skips the
     floor, still runs check 2 on the checkout and prints the reason;
  2. defence in depth, not the primary check: the source of that version wires
     both error codes in, not merely mentions them. Each code must be the
     argument of `errors.New` in non-test Go code (comments are skipped by a
     small Go lexer), and the variable it initialises must be returned, passed
     to `errors.Is`, or wrapped with `%w` in an `Errorf`; a bare mention does
     not count. A regex, not an AST: a control-flow check was considered and
     rejected as out of proportion to the threat (an accidental downgrade).

Anything that cannot be read fails (fail closed): a missing floor file, a module
that cannot be resolved or downloaded, an unparsable version.

Usage: kafka_pin_gate.py [--floor FILE] [--i-accept-an-unverified-kafka-connector REASON]
"""

import argparse
import json
import os
import re
import subprocess
import sys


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
        with open(path) as fh:
            text = fh.read()
    except OSError as e:
        raise GateError(f"cannot read the floor file {path}: {e}")
    lines = [l.split("#", 1)[0].strip() for l in text.splitlines()]
    lines = [l for l in lines if l]
    if len(lines) != 1:
        raise GateError(f"{path} must hold exactly one version, found {len(lines)}")
    parse_version(lines[0])
    return lines[0]


def run(*args):
    r = subprocess.run(list(args), capture_output=True, text=True)
    if r.returncode != 0:
        raise GateError(f"{' '.join(args)} failed: {(r.stdout + r.stderr).strip()}")
    return r.stdout


def resolve_from_build_graph():
    """The module the compiler will use, from the build graph: `go list -m -json`
    (after `go mod download`, so that Dir exists). Returns the decoded JSON."""
    if run("go", "env", "GOWORK").strip() not in ("", "off"):
        raise GateError("the build uses a go.work workspace, so go.mod does not say what is compiled")
    run("go", "mod", "download", MODULE)
    try:
        return json.loads(run("go", "list", "-m", "-json", MODULE))
    except ValueError as e:
        raise GateError(f"cannot read the build graph's answer for {MODULE}: {e}")


def _strip_comments(src):
    """Go source without comments. Strings, raw strings and rune literals are
    kept verbatim (a // inside a string is not a comment)."""
    out, i, n = [], 0, len(src)
    while i < n:
        c = src[i]
        if c == "/" and src.startswith("//", i):
            j = src.find("\n", i)
            i = n if j < 0 else j
        elif c == "/" and src.startswith("/*", i):
            j = src.find("*/", i + 2)
            i = n if j < 0 else j + 2
            out.append(" ")
        elif c == '"' or c == "'":
            j = i + 1
            while j < n and src[j] != c:
                j += 2 if src[j] == "\\" else 1
            out.append(src[i:j + 1])
            i = j + 1
        elif c == "`":
            j = src.find("`", i + 1)
            j = n - 1 if j < 0 else j
            out.append(src[i:j + 1])
            i = j + 1
        else:
            out.append(c)
            i += 1
    return "".join(out)


def go_sources(src):
    if not os.path.isdir(src):
        raise GateError(f"source directory {src} does not exist")
    texts = []
    for root, _dirs, files in os.walk(src):
        for name in files:
            if name.endswith(".go") and not name.endswith("_test.go"):
                try:
                    with open(os.path.join(root, name), encoding="utf-8", errors="replace") as fh:
                        raw = fh.read()
                except OSError as e:
                    raise GateError(f"cannot read {os.path.join(root, name)}: {e}")
                texts.append(_strip_comments(raw))
    return texts


# A "use" of an error variable, as a regex over comment-free source. No AST and no
# control-flow analysis: that was considered and is out of proportion to this
# gate's threat model (an accidental downgrade, not a hostile maintainer). A bare
# mention does not count; these three shapes do. _STMT bounds a statement: it
# does not cross a blank line or a closing brace at the start of a line.
_STMT = r"(?:(?!\n\s*\n|\n\}).)"


def _use_patterns(name):
    n = r"\b" + re.escape(name) + r"\b"
    return [
        re.compile(r"\breturn\b" + _STMT + r"{0,500}?" + n, re.S),  # return ...<name>
        re.compile(r"\berrors\.Is\([^)]*?" + n),  # errors.Is(..., <name>)
        re.compile(r"\bErrorf\(" + _STMT + r"{0,600}?%w" + _STMT + r"{0,600}?" + n, re.S),  # Errorf("...%w...", <name>)
    ]


def wired_codes(src):
    """The codes in CODES that are declared as errors.New("<code>") in non-test
    code, outside comments, and whose variable is used: returned, passed to
    errors.Is, or wrapped with %w in an Errorf."""
    joined = "\n".join(go_sources(src))
    found = set()
    for code in CODES:
        decl = re.compile(r'\b([A-Za-z_]\w*)\s*(?::=|=)\s*(?:errors|cerrors)\.New\(\s*"' + re.escape(code) + r'"\s*\)')
        for m in decl.finditer(joined):
            if any(pat.search(joined) for pat in _use_patterns(m.group(1))):
                found.add(code)
    return found


def is_local_path(path):
    """A filesystem path as `replace` writes it: ./x, ../x or absolute."""
    return path.startswith(("./", "../", "/")) or path in (".", "..")


def check(info, floor, accept=None):
    """info is the build graph's answer for the module (go list -m -json).
    Return (problems, version)."""
    version = info.get("Version", "")
    replace = info.get("Replace")
    problems = []
    if replace:
        where = replace.get("Path", "?") + (" " + replace["Version"] if replace.get("Version") else "")
        if not accept:
            problems.append(f"{MODULE} resolves to a replace ({where}): the version says nothing about the code that "
                            "ships. Remove the replace, or, for a local checkout only, accept the risk with "
                            "--i-accept-an-unverified-kafka-connector REASON")
        elif not is_local_path(replace.get("Path", "")):
            # Even with the accept flag: a fork, or another version of the module,
            # is not what the floor is about, and is the accidental downgrade.
            problems.append(f"{MODULE} is replaced by {where}, which is not a local path: the accept flag covers only "
                            "a local checkout, never a fork or another version")
        else:
            print(f"kafka pin gate: WARNING: {MODULE} is replaced by {where}; the version floor is NOT checked. "
                  f"Accepted by the release engineer: {accept}", file=sys.stderr)
        src = replace.get("Dir") or info.get("Dir")
    else:
        if not version or parse_version(version) < parse_version(floor):
            problems.append(f"{MODULE} is compiled at {version or '(no version)'}, below the floor {floor} "
                            "(the first release with both mirror refusals)")
        src = info.get("Dir")
    if not src:
        raise GateError(f"the build graph gives no source directory for {MODULE}")
    missing = [c for c in CODES if c not in wired_codes(src)]
    if missing:
        problems.append(f"the source of {MODULE} {version or ''} does not wire in {', '.join(missing)} "
                        "(each must be the argument of errors.New in non-test code, and the variable must be returned, passed to errors.Is, or wrapped with %w)")
    return problems, version


def main(argv=None, resolve=resolve_from_build_graph):
    ap = argparse.ArgumentParser()
    ap.add_argument("--floor", default=os.path.join(".github", "kafka-mirror-min-version.txt"))
    ap.add_argument("--i-accept-an-unverified-kafka-connector", dest="accept", default=None, metavar="REASON",
                    help="loud opt-in: accept a replaced connector (the version floor is then not checked)")
    a = ap.parse_args(argv)
    try:
        floor = read_floor(a.floor)
        problems, version = check(resolve(), floor, a.accept)
    except (GateError, OSError) as e:
        print(f"kafka pin gate: cannot decide (fail closed): {e}", file=sys.stderr)
        return 1
    if problems:
        for p in problems:
            print(f"kafka pin gate: {p}", file=sys.stderr)
        print("Bump conduit-connector-kafka to a release that carries KAFKA_TOPIC_CONFIG_UNREADABLE and "
              "KAFKA_MIRROR_RECOVERY_UNBOUNDED, raise the floor in the same PR, or do not release.", file=sys.stderr)
        return 1
    print(f"kafka pin gate: {MODULE} {version} >= {floor} and wires in {', '.join(CODES)}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
