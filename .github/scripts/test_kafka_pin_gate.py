import os
import tempfile
import unittest

import kafka_pin_gate as g

MOD = g.MODULE


def gomod(version, extra=""):
    return f"module x\n\nrequire (\n\t{MOD} {version}\n)\n{extra}"


class Fixture(unittest.TestCase):
    def setUp(self):
        self.d = tempfile.TemporaryDirectory()
        self.addCleanup(self.d.cleanup)

    def src(self, *codes, test_only=()):
        root = tempfile.mkdtemp(dir=self.d.name)
        os.makedirs(os.path.join(root, "destination"))
        body = "package destination\n" + "".join(f'var _ = "{c}"\n' for c in codes)
        open(os.path.join(root, "destination", "errors.go"), "w").write(body)
        if test_only:
            open(os.path.join(root, "destination", "x_test.go"), "w").write(
                "package destination\n" + "".join(f'var _ = "{c}"\n' for c in test_only))
        return root


class TestCheck(Fixture):
    def test_accepts_a_release_with_both_codes(self):
        problems, pinned = g.check(gomod("v0.19.0"), "v0.18.1", self.src(*g.CODES))
        self.assertEqual(problems, [])
        self.assertEqual(pinned, "v0.19.0")

    def test_rejects_below_the_floor(self):
        problems, _ = g.check(gomod("v0.18.0"), "v0.18.1", self.src(*g.CODES))
        self.assertTrue(any("below the floor" in p for p in problems))

    def test_rejects_a_missing_code_whatever_the_floor(self):
        for missing in g.CODES:
            codes = [c for c in g.CODES if c != missing]
            problems, _ = g.check(gomod("v0.19.0"), "v0.18.1", self.src(*codes))
            self.assertTrue(any(missing in p for p in problems), missing)

    def test_codes_only_in_tests_do_not_count(self):
        problems, _ = g.check(gomod("v0.19.0"), "v0.18.1", self.src(test_only=g.CODES))
        self.assertEqual(len(problems), 1)
        self.assertIn("does not contain", problems[0])

    def test_rejects_a_replace(self):
        extra = f"replace {MOD} => ../conduit-connector-kafka\n"
        problems, _ = g.check(gomod("v0.19.0", extra), "v0.18.1", self.src(*g.CODES))
        self.assertTrue(any("replaces" in p for p in problems))

    def test_pseudo_version_below_the_release_is_below(self):
        problems, _ = g.check(gomod("v0.18.1-0.20261203000000-abcdef123456"), "v0.18.1", self.src(*g.CODES))
        self.assertTrue(any("below the floor" in p for p in problems))

    def test_missing_module_fails_closed(self):
        with self.assertRaises(g.GateError):
            g.check("module x\n", "v0.18.1", self.src(*g.CODES))

    def test_missing_source_fails_closed(self):
        with self.assertRaises(g.GateError):
            g.check(gomod("v0.19.0"), "v0.18.1", os.path.join(self.d.name, "nope"))

    def test_unparsable_version_fails_closed(self):
        with self.assertRaises(g.GateError):
            g.check(gomod("vNEXT"), "v0.18.1", self.src(*g.CODES))


class TestFloor(Fixture):
    def write(self, text):
        p = os.path.join(self.d.name, "floor.txt")
        open(p, "w").write(text)
        return p

    def test_reads_one_version_with_comments(self):
        self.assertEqual(g.read_floor(self.write("# why\nv0.18.1\n")), "v0.18.1")

    def test_missing_file_fails_closed(self):
        with self.assertRaises(g.GateError):
            g.read_floor(os.path.join(self.d.name, "missing"))

    def test_empty_or_many_fail_closed(self):
        for text in ("", "# only a comment\n", "v0.18.1\nv0.19.0\n", "latest\n"):
            with self.assertRaises(g.GateError):
                g.read_floor(self.write(text))


class TestMain(Fixture):
    def test_exit_codes(self):
        floor = os.path.join(self.d.name, "floor.txt")
        open(floor, "w").write("v0.18.1\n")
        mod = os.path.join(self.d.name, "go.mod")
        open(mod, "w").write(gomod("v0.19.0"))
        ok = g.main(["--gomod", mod, "--floor", floor, "--source-dir", self.src(*g.CODES)])
        bad = g.main(["--gomod", mod, "--floor", floor, "--source-dir", self.src(g.CODES[0])])
        unreadable = g.main(["--gomod", mod, "--floor", os.path.join(self.d.name, "nope")])
        self.assertEqual((ok, bad, unreadable), (0, 1, 1))


class TestShippedFloor(unittest.TestCase):
    def test_the_committed_floor_parses_and_is_above_v0_18_0(self):
        here = os.path.dirname(os.path.abspath(__file__))
        floor = g.read_floor(os.path.join(here, "..", "kafka-mirror-min-version.txt"))
        self.assertGreater(g.parse_version(floor), g.parse_version("v0.18.0"))


if __name__ == "__main__":
    unittest.main()
