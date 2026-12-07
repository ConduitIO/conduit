#!/usr/bin/env python3
"""Fail a release tag whose Kafka mirror first-release table does not hold for it.

pkg/kcmigrate/emit/finish.go carries `kafkaMirrorFirstRelease`, which maps a
conduit-connector-kafka version to the first Conduit release whose built-in Kafka
connector is that version (#3675). The migration report states the mapping as
fact ("Minimum Conduit version: vX.Y.Z, the first release whose built-in Kafka
connector is ..."), and for a version without an entry it says that no published
release bundles it yet. Nothing checked either statement when a release was cut
(#3680). The table goes wrong when:

  - the connector pin moves before a cut and the new pin has no entry (the
    go.mod unit test catches a missing entry on a PR, not one that became stale
    on a release branch), so the report says "no published release bundles
    this" about the release that does; or
  - the pin is backported to a patch release, so an earlier release than the
    one the table names bundles it.

For the tag being cut and the connector version its go.mod compiles, this gate
requires that the table has an entry for that version and that the entry names a
release at or before the tag. A release branch that bundles a version whose
entry names a later release fails the second half: its tag is before the entry.
Comparison is on major.minor.patch, so v0.23.0-rc.1 counts as v0.23.0.

A tag whose finish.go has no table (a release before #3675) states no minimum
and passes, with a notice. Anything that cannot be read fails closed: a table
that is present but not a plain map of string literals, an unparsable version or
tag, a module that resolves to a replace (the version then says nothing about
the code that ships; kafka_pin_gate.py refuses it too), a go.mod that cannot be
resolved.

Usage: kafka_mirror_release_gate.py TAG [--finish FILE]
"""

import argparse
import json
import os
import re
import sys

import kafka_pin_gate as pin

FINISH = os.path.join("pkg", "kcmigrate", "emit", "finish.go")
TABLE = "kafkaMirrorFirstRelease"
_CORE = re.compile(r"^v(\d+)\.(\d+)\.(\d+)(?:-[0-9A-Za-z.\-]+)?(?:\+[0-9A-Za-z.\-]+)?$")
_STABLE = re.compile(r"^v(\d+)\.(\d+)\.(\d+)$")
_ENTRY = re.compile(r'"([^"\n]*)"\s*:\s*"([^"\n]*)"\s*,')


class GateError(Exception):
    pass


def core(v, what):
    m = _CORE.match(v.strip())
    if not m:
        raise GateError(f"cannot parse {what} {v!r} as a version")
    return tuple(int(x) for x in m.groups())


def parse_table(src):
    """The table in finish.go source as {connector version: release}, or None
    when the source does not mention it. Present but not a plain map of string
    literals is a GateError (fail closed)."""
    text = pin._strip_comments(src)
    if TABLE not in text:
        return None
    m = re.search(r"\b" + TABLE + r"\s*=\s*map\[string\]string\{", text)
    if not m:
        raise GateError(f"{TABLE} is in finish.go but not declared as `{TABLE} = map[string]string{{...}}`")
    # Literals are masked for the brace search so a brace in a string is not code.
    masked = pin._mask_literals(text)
    depth, i = 1, m.end()
    while i < len(masked) and depth:
        depth += {"{": 1, "}": -1}.get(masked[i], 0)
        i += 1
    if depth:
        raise GateError(f"the {TABLE} literal is not closed")
    body = text[m.end():i - 1]
    table = {}
    for k, v in _ENTRY.findall(body):
        if k in table:
            raise GateError(f"{TABLE} has {k} twice")
        table[k] = v
    leftover = _ENTRY.sub("", body)
    if leftover.strip():
        raise GateError(f"{TABLE} holds something other than \"version\": \"release\" entries: {leftover.strip()[:80]!r}")
    for k, v in table.items():
        core(k, "a connector version in the table")
        if not _STABLE.match(v):
            raise GateError(f"{TABLE}[{k}] = {v!r} is not a stable release (vX.Y.Z)")
    return table


def pinned_version(info):
    """The version the build compiles, from `go list -m -json`."""
    if info.get("Replace"):
        raise GateError(f"{pin.MODULE} resolves to a replace: the version says nothing about the code that ships")
    v = info.get("Version", "")
    if not v:
        raise GateError(f"the build graph gives no version for {pin.MODULE}")
    return v


def check(table, version, tag):
    """Return (problems, notes) for the compiled connector version and the tag."""
    if table is None:
        return [], [f"finish.go has no {TABLE}: this release states no minimum Conduit version for a Kafka mirror file"]
    entry = table.get(version)
    if entry is None:
        return [f"{TABLE} has no entry for {pin.MODULE} {version}, which this tag compiles. The migration report would "
                f"say that no published release bundles {version}, about the release that does. Add \"{version}\": "
                f"\"<first release that bundles it>\" in the PR that bumps the pin"], []
    if core(entry, "the table's release") > core(tag, "the tag"):
        return [f"{TABLE} says the first release that bundles {pin.MODULE} {version} is {entry}, but this tag, {tag}, "
                f"compiles it and is earlier. Either the table is wrong or the pin was backported to a release the "
                f"table does not name; fix the entry, or take the bump out of this release"], []
    return [], [f"{TABLE}[{version}] = {entry}, at or before {tag}"]


def main(argv=None, resolve=None):
    ap = argparse.ArgumentParser()
    ap.add_argument("tag")
    ap.add_argument("--finish", default=FINISH)
    a = ap.parse_args(argv)
    try:
        core(a.tag, "the tag")
        try:
            with open(a.finish, encoding="utf-8") as fh:
                src = fh.read()
        except FileNotFoundError:
            src = ""  # no finish.go at all: an older tree, no table
        except OSError as e:
            raise GateError(f"cannot read {a.finish}: {e}")
        table = parse_table(src)
        if table is None:
            problems, notes = check(None, "", a.tag)
        else:
            if resolve is None:
                if pin.run("go", "env", "GOWORK").strip() not in ("", "off"):
                    raise GateError("the build uses a go.work workspace, so go.mod does not say what is compiled")
                info = json.loads(pin.run("go", "list", "-m", "-json", pin.MODULE))
            else:
                info = resolve()
            problems, notes = check(table, pinned_version(info), a.tag)
    except (GateError, pin.GateError, ValueError, OSError) as e:
        print(f"kafka mirror release gate: cannot decide (fail closed): {e}", file=sys.stderr)
        return 1
    for n in notes:
        print(f"kafka mirror release gate: {n}")
    for p in problems:
        print(f"kafka mirror release gate: {p}", file=sys.stderr)
    return 1 if problems else 0


if __name__ == "__main__":
    sys.exit(main())
