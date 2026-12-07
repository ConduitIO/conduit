import contextlib
import io
import os
import re
import tempfile
import unittest

import kafka_mirror_release_gate as g

HERE = os.path.dirname(os.path.abspath(__file__))
REPO = os.path.join(HERE, "..", "..")

TABLE_SRC = '''package emit

// kafkaMirrorFirstRelease maps a connector version. "v9.9.9": "v9.9.9" in a comment is ignored.
var kafkaMirrorFirstRelease = map[string]string{
	// Bumped in go.mod by #3650 after v0.22.2.
	"v0.20.0": "v0.23.0",
	"v0.21.0": "v0.24.0", // a trailing comment
}

func other() {}
'''


def info(version="v0.20.0", replace=None):
    d = {"Path": g.pin.MODULE, "Version": version}
    if replace:
        d["Replace"] = replace
    return d


class TestParseTable(unittest.TestCase):
    def test_reads_entries_and_ignores_comments(self):
        self.assertEqual(g.parse_table(TABLE_SRC), {"v0.20.0": "v0.23.0", "v0.21.0": "v0.24.0"})

    def test_no_table_in_the_file_is_none(self):
        self.assertIsNone(g.parse_table("package emit\n\nfunc f() {}\n"))
        # a mention in a comment only is not a table
        self.assertIsNone(g.parse_table("package emit\n\n// kafkaMirrorFirstRelease is gone\n"))

    def test_an_empty_table_is_a_table_with_no_entries(self):
        self.assertEqual(g.parse_table("var kafkaMirrorFirstRelease = map[string]string{\n}\n"), {})

    def test_a_table_that_is_not_a_plain_literal_fails_closed(self):
        for src in (
            "var kafkaMirrorFirstRelease = loadTable()\n",
            'var kafkaMirrorFirstRelease = map[string]string{\n\t"v0.20.0": release,\n}\n',
            'var kafkaMirrorFirstRelease = map[string]string{\n\t"v0.20.0": "v0.23.0"\n}\n',  # no comma
            'var kafkaMirrorFirstRelease = map[string]string{\n\t"v0.20.0": "v0.23.0",\n',  # not closed
        ):
            with self.subTest(src=src), self.assertRaises(g.GateError):
                g.parse_table(src)

    def test_duplicate_unparsable_and_prerelease_entries_fail_closed(self):
        for body in (
            '"v0.20.0": "v0.23.0",\n"v0.20.0": "v0.24.0",',
            '"latest": "v0.23.0",',
            '"v0.20.0": "v0.23.0-rc.1",',
            '"v0.20.0": "next",',
        ):
            with self.subTest(body=body), self.assertRaises(g.GateError):
                g.parse_table("var kafkaMirrorFirstRelease = map[string]string{\n" + body + "\n}\n")

    def test_the_real_table_parses_and_covers_the_gomod_pin(self):
        with open(os.path.join(REPO, g.FINISH), encoding="utf-8") as fh:
            table = g.parse_table(fh.read())
        self.assertTrue(table)
        with open(os.path.join(REPO, "go.mod")) as fh:
            pin = re.search(r"^\s*" + re.escape(g.pin.MODULE) + r" (v\S+)", fh.read(), re.M).group(1)
        self.assertIn(pin, table)


class TestCheck(unittest.TestCase):
    table = {"v0.20.0": "v0.23.0"}

    def test_entry_at_the_tag_passes(self):
        problems, notes = g.check(self.table, "v0.20.0", "v0.23.0")
        self.assertEqual(problems, [])
        self.assertTrue(notes)

    def test_entry_before_the_tag_passes(self):
        self.assertEqual(g.check(self.table, "v0.20.0", "v0.24.1")[0], [])

    def test_a_prerelease_of_the_named_release_counts_as_that_release(self):
        self.assertEqual(g.check(self.table, "v0.20.0", "v0.23.0-rc.1")[0], [])

    def test_entry_after_the_tag_fails(self):
        problems, _ = g.check(self.table, "v0.20.0", "v0.22.3")
        self.assertEqual(len(problems), 1)
        self.assertIn("earlier", problems[0])

    def test_a_patch_of_the_same_line_before_the_entry_fails(self):
        self.assertEqual(len(g.check({"v0.20.0": "v0.23.1"}, "v0.20.0", "v0.23.0")[0]), 1)

    def test_a_pin_without_an_entry_fails(self):
        # The pin moved to v0.21.0 before the cut and the table kept v0.20.0.
        problems, _ = g.check(self.table, "v0.21.0", "v0.23.0")
        self.assertEqual(len(problems), 1)
        self.assertIn("no entry", problems[0])

    def test_no_table_states_no_minimum_and_passes(self):
        problems, notes = g.check(None, "v0.17.0", "v0.22.2")
        self.assertEqual(problems, [])
        self.assertIn("no minimum", notes[0])

    def test_an_unparsable_tag_fails_closed(self):
        with self.assertRaises(g.GateError):
            g.check(self.table, "v0.20.0", "release-1")


class TestPinnedVersion(unittest.TestCase):
    def test_plain(self):
        self.assertEqual(g.pinned_version(info("v0.20.0")), "v0.20.0")

    def test_a_replace_fails_closed(self):
        with self.assertRaises(g.GateError):
            g.pinned_version(info("v0.20.0", {"Path": "../conduit-connector-kafka"}))

    def test_no_version_fails_closed(self):
        with self.assertRaises(g.GateError):
            g.pinned_version({"Path": g.pin.MODULE})


class TestMain(unittest.TestCase):
    def setUp(self):
        self.d = tempfile.TemporaryDirectory()
        self.addCleanup(self.d.cleanup)

    def finish(self, src):
        p = os.path.join(self.d.name, "finish.go")
        with open(p, "w") as fh:
            fh.write(src)
        return p

    def run_main(self, tag, src, version="v0.20.0", replace=None):
        err = io.StringIO()
        with contextlib.redirect_stderr(err), contextlib.redirect_stdout(io.StringIO()):
            rc = g.main([tag, "--finish", self.finish(src)], resolve=lambda: info(version, replace))
        return rc, err.getvalue()

    def test_passes_at_the_named_release(self):
        self.assertEqual(self.run_main("v0.23.0", TABLE_SRC)[0], 0)

    def test_fails_on_a_patch_release_that_bundles_it(self):
        rc, err = self.run_main("v0.22.3", TABLE_SRC)
        self.assertEqual(rc, 1)
        self.assertIn("earlier", err)

    def test_fails_when_the_pin_moved_without_an_entry(self):
        rc, err = self.run_main("v0.23.0", TABLE_SRC, version="v0.22.0")
        self.assertEqual(rc, 1)
        self.assertIn("no entry", err)

    def test_a_tree_without_the_table_passes(self):
        self.assertEqual(self.run_main("v0.22.2", "package emit\n", version="v0.17.0")[0], 0)

    def test_a_replace_fails_closed(self):
        rc, err = self.run_main("v0.23.0", TABLE_SRC, replace={"Path": "../k"})
        self.assertEqual(rc, 1)
        self.assertIn("fail closed", err)

    def test_a_broken_table_fails_closed(self):
        rc, err = self.run_main("v0.23.0", "var kafkaMirrorFirstRelease = nil\n")
        self.assertEqual(rc, 1)
        self.assertIn("fail closed", err)

    def test_a_missing_finish_file_is_an_older_tree(self):
        err = io.StringIO()
        with contextlib.redirect_stderr(err), contextlib.redirect_stdout(io.StringIO()):
            rc = g.main(["v0.22.2", "--finish", os.path.join(self.d.name, "absent.go")], resolve=lambda: info())
        self.assertEqual(rc, 0)


if __name__ == "__main__":
    unittest.main()
