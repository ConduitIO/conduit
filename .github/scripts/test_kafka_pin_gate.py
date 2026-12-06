import os
import subprocess
import tempfile
import unittest

import kafka_pin_gate as g

MOD = g.MODULE
A, B = g.CODES


def info(version="v0.19.0", src="", replace=None):
    d = {"Path": MOD, "Version": version, "Dir": src}
    if replace:
        d["Replace"] = replace
    return d


class Fixture(unittest.TestCase):
    def setUp(self):
        self.d = tempfile.TemporaryDirectory()
        self.addCleanup(self.d.cleanup)

    def src(self, files):
        root = tempfile.mkdtemp(dir=self.d.name)
        for name, body in files.items():
            path = os.path.join(root, name)
            os.makedirs(os.path.dirname(path), exist_ok=True)
            with open(path, "w") as fh:
                fh.write(body)
        return root

    def wired(self, *codes):
        """A source tree that declares each code with errors.New and uses it."""
        decl = "package destination\n\nimport \"errors\"\n\nvar (\n"
        use = "package destination\n\nfunc f() error {\n"
        for i, c in enumerate(codes):
            decl += f'\tErrCode{i} = errors.New("{c}")\n'
            use += f"\tif false {{\n\t\treturn ErrCode{i}\n\t}}\n"
        return self.src({"destination/errors.go": decl + ")\n", "destination/use.go": use + "\treturn nil\n}\n"})


class TestVersionFromTheBuildGraph(Fixture):
    def test_plain_require_at_or_above_the_floor_passes(self):
        problems, version = g.check(info("v0.20.0", self.wired(A, B)), "v0.19.0")
        self.assertEqual(problems, [])
        self.assertEqual(version, "v0.20.0")

    def test_released_v0_18_1_without_the_refusals_is_below_the_committed_floor(self):
        here = os.path.dirname(os.path.abspath(__file__))
        floor = g.read_floor(os.path.join(here, "..", "kafka-mirror-min-version.txt"))
        problems, _ = g.check(info("v0.18.1", self.wired(A, B)), floor)
        self.assertTrue(any("below the floor" in p for p in problems))

    def test_plain_require_below_the_floor_fails(self):
        problems, _ = g.check(info("v0.18.0", self.wired(A, B)), "v0.19.0")
        self.assertTrue(any("below the floor" in p for p in problems))

    def test_replace_to_an_older_version_fails(self):
        # go.mod text may say v0.19.0 while the build compiles v0.17.0.
        rep = {"Path": MOD, "Version": "v0.17.0", "Dir": self.wired(A, B)}
        problems, _ = g.check(info("v0.20.0", "", rep), "v0.19.0")
        self.assertTrue(any("resolves to a replace" in p for p in problems))

    def test_replace_to_a_local_path_fails(self):
        rep = {"Path": "../conduit-connector-kafka", "Dir": self.wired(A, B)}
        problems, _ = g.check(info("v0.20.0", "", rep), "v0.19.0")
        self.assertTrue(any("resolves to a replace" in p for p in problems))

    def test_replace_to_a_fork_fails(self):
        rep = {"Path": "github.com/someone/conduit-connector-kafka", "Version": "v0.19.0", "Dir": self.wired(A, B)}
        problems, _ = g.check(info("v0.20.0", "", rep), "v0.19.0")
        self.assertTrue(any("resolves to a replace" in p for p in problems))

    def test_the_allow_flag_never_accepts_a_fork_or_another_version(self):
        for rep in (
            {"Path": "github.com/someone/conduit-ecosystem-fork", "Version": "v0.19.0"},
            {"Path": MOD, "Version": "v0.17.0"},
        ):
            rep["Dir"] = self.wired(A, B)
            problems, _ = g.check(info("v0.20.0", "", rep), "v0.19.0", accept="trust me")
            self.assertTrue(any("not a local path" in p for p in problems), rep)

    def test_the_loud_allow_accepts_a_replace_but_still_checks_the_code(self):
        rep = {"Path": "../k", "Dir": self.wired(A)}  # only one code wired
        problems, _ = g.check(info("v0.20.0", "", rep), "v0.19.0", accept="testing a fix branch")
        self.assertEqual(len(problems), 1)
        self.assertIn(B, problems[0])
        rep = {"Path": "../k", "Dir": self.wired(A, B)}
        problems, _ = g.check(info("v0.20.0", "", rep), "v0.19.0", accept="testing a fix branch")
        self.assertEqual(problems, [])

    def test_pseudo_version_below_the_release_is_below(self):
        problems, _ = g.check(info("v0.19.0-0.20261203000000-abcdef123456", self.wired(A, B)), "v0.19.0")
        self.assertTrue(any("below the floor" in p for p in problems))

    def test_no_version_or_no_source_fails_closed(self):
        problems, _ = g.check(info("", self.wired(A, B)), "v0.19.0")
        self.assertTrue(problems)
        with self.assertRaises(g.GateError):
            g.check(info("v0.20.0", ""), "v0.19.0")


class TestRealGoResolution(Fixture):
    """The resolver against the real go tool, in throwaway modules."""

    def module(self, gomod, extra_files=None):
        root = tempfile.mkdtemp(dir=self.d.name)
        files = {"go.mod": gomod, "main.go": f'package main\n\nimport _ "{MOD}"\n\nfunc main() {{}}\n'}
        files.update(extra_files or {})
        for n, b in files.items():
            with open(os.path.join(root, n), "w") as fh:
                fh.write(b)
        return root

    def local_connector(self):
        root = self.wired(A, B)
        for n, b in (("go.mod", f"module {MOD}\n\ngo 1.21\n"), ("doc.go", "package kafka\n")):
            with open(os.path.join(root, n), "w") as fh:
                fh.write(b)
        return root

    def resolve_in(self, root):
        old = os.getcwd()
        os.chdir(root)
        try:
            return g.resolve_from_build_graph()
        finally:
            os.chdir(old)

    def test_replace_to_a_local_path_is_seen_whatever_the_require_says(self):
        local = self.local_connector()
        root = self.module(f"module x\n\ngo 1.21\n\nrequire {MOD} v0.19.0\n\nreplace {MOD} => {local}\n")
        got = self.resolve_in(root)
        self.assertEqual(got["Replace"]["Path"], local)
        problems, _ = g.check(got, "v0.19.0")
        self.assertTrue(any("resolves to a replace" in p for p in problems))

    def test_a_workspace_fails_closed(self):
        local = self.local_connector()
        root = self.module(f"module x\n\ngo 1.21\n\nrequire {MOD} v0.0.0\n",
                           {"go.work": f"go 1.21\n\nuse (\n\t.\n\t{local}\n)\n"})
        with self.assertRaises(g.GateError):
            self.resolve_in(root)

    def test_the_repository_resolves_from_the_build_graph(self):
        repo = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "..")
        try:
            got = self.resolve_in(repo)
        except g.GateError as e:  # offline and not cached
            self.skipTest(str(e))
        self.assertEqual(got["Path"], MOD)
        self.assertRegex(got["Version"], r"^v\d+\.\d+\.\d+")


class TestCodesAreWiredNotMentioned(Fixture):
    def test_wired_in_passes(self):
        self.assertEqual(g.wired_codes(self.wired(A, B)), {A, B})

    def test_a_code_only_in_a_comment_fails(self):
        src = self.src({"destination/errors.go": (
            f'package destination\n\n// {A} is raised when the config cannot be read.\n'
            f'/* ErrX = errors.New("{A}") */\n'
            f'// ErrY = errors.New("{B}")\nfunc f() {{}}\n')})
        self.assertEqual(g.wired_codes(src), set())
        problems, _ = g.check(info("v0.20.0", src), "v0.19.0")
        self.assertTrue(any("does not wire in" in p for p in problems))

    def test_a_code_only_in_a_plain_string_fails(self):
        src = self.src({"destination/log.go": (
            f'package destination\n\nvar msg = "{A} and {B}"\n')})
        self.assertEqual(g.wired_codes(src), set())

    def test_a_bare_second_mention_does_not_count(self):
        src = self.src({"destination/errors.go": (
            'package destination\n\nimport "errors"\n\n'
            f'var ErrA = errors.New("{A}")\nvar ErrB = errors.New("{B}")\n'
            'var all = []error{ErrA, ErrB}\nfunc f() { _ = ErrA; _ = ErrB }\n')})
        self.assertEqual(g.wired_codes(src), set())

    def test_each_of_the_three_use_shapes_counts(self):
        decl = f'package d\n\nimport (\n\t"errors"\n\t"fmt"\n)\n\nvar ErrA = errors.New("{A}")\n\n'
        for name, body in {
            "return": "func f() error {\n\treturn ErrA\n}\n",
            "return wrapped in a literal": "func f() (int, error) {\n\treturn 0, &T{\n\t\tcode: ErrA,\n\t}\n}\n",
            "errors.Is": "func f(err error) bool {\n\tx := errors.Is(err, ErrA)\n\treturn x\n}\n",
            "Errorf %w": "func f() {\n\terr := fmt.Errorf(\"%w: gone\",\n\t\tErrA)\n\t_ = err\n}\n",
        }.items():
            src = self.src({"d/e.go": decl + body})
            self.assertEqual(g.wired_codes(src), {A}, name)

    def test_errorf_without_w_does_not_count(self):
        src = self.src({"d/e.go": (
            f'package d\n\nimport (\n\t"errors"\n\t"fmt"\n)\n\nvar ErrA = errors.New("{A}")\n\n'
            'func f() {\n\terr := fmt.Errorf("%v: gone", ErrA)\n\t_ = err\n}\n')})
        self.assertEqual(g.wired_codes(src), set())

    def test_a_declared_but_unused_error_fails(self):
        src = self.src({"destination/errors.go": (
            f'package destination\n\nimport "errors"\n\nvar ErrUnused = errors.New("{A}")\n')})
        self.assertEqual(g.wired_codes(src), set())

    def test_a_comment_marker_inside_a_string_does_not_hide_code(self):
        src = self.src({"destination/errors.go": (
            'package destination\n\nimport "errors"\n\nvar url = "http://x"\n'
            f'var ErrA = errors.New("{A}")\nfunc f() error {{ return ErrA }}\n')})
        self.assertEqual(g.wired_codes(src), {A})

    def test_codes_only_in_tests_do_not_count(self):
        src = self.src({"destination/errors_test.go": (
            f'package destination\n\nvar ErrA = errors.New("{A}")\nvar _ = ErrA\n')})
        self.assertEqual(g.wired_codes(src), set())

    def test_a_commented_out_declaration_is_not_a_declaration(self):
        # The live var has another code and is returned. Only the commented
        # declaration names A, so A counts only if comment stripping is removed.
        src = self.src({"d/e.go": (
            'package d\n\nimport "errors"\n\n'
            f'// ErrA = errors.New("{A}")\nvar ErrA = errors.New("other")\n\n'
            'func f() error {\n\treturn ErrA\n}\n')})
        self.assertEqual(g.wired_codes(src), set())

    def test_a_declaration_in_a_test_file_is_not_a_declaration(self):
        # The test file declares and returns ErrA; non-test code has its own
        # unrelated ErrA. A counts only if the _test.go filter is removed.
        src = self.src({
            "d/e_test.go": (
                'package d\n\nimport "errors"\n\n'
                f'var ErrA = errors.New("{A}")\n\nfunc g() error {{\n\treturn ErrA\n}}\n'),
            "d/e.go": 'package d\n\nfunc f() error {\n\treturn nil\n}\n'})
        self.assertEqual(g.wired_codes(src), set())

    def test_a_mention_after_an_unrelated_return_does_not_count(self):
        src = self.src({"d/e.go": (
            'package d\n\nimport (\n\t"errors"\n\t"fmt"\n)\n\n'
            f'var ErrA = errors.New("{A}")\n\n'
            'func f(x bool, err error) {\n\tif x {\n\t\treturn\n\t}\n'
            '\t_ = ErrA\n\tlog(fmt.Errorf("%w", err), ErrA)\n}\n')})
        self.assertEqual(g.wired_codes(src), set())

    def test_a_return_inside_a_string_literal_does_not_count(self):
        decl = f'package d\n\nimport "errors"\n\nvar ErrA = errors.New("{A}")\n\n'
        for name, body in {
            "string": 'func f() {\n\tmsg := "please return ErrA properly"\n\t_ = msg\n}\n',
            "raw string": 'func f() {\n\tmsg := `please return ErrA properly`\n\t_ = msg\n}\n',
            "errors.Is in a string": 'func f() {\n\tmsg := "errors.Is(err, ErrA)"\n\t_ = msg\n}\n',
        }.items():
            self.assertEqual(g.wired_codes(self.src({"d/e.go": decl + body})), set(), name)

    def test_errorf_counts_only_the_argument_the_w_verb_consumes(self):
        decl = f'package d\n\nimport (\n\t"errors"\n\t"fmt"\n)\n\nvar ErrA = errors.New("{A}")\n\n'
        wrapped = decl + 'func f(err error) {\n\t_ = fmt.Errorf("%v: %w", ErrA, err)\n}\n'
        self.assertEqual(g.wired_codes(self.src({"d/e.go": wrapped})), set())
        ok = decl + 'func f(err error) {\n\t_ = fmt.Errorf("%v: %w", err, ErrA)\n}\n'
        self.assertEqual(g.wired_codes(self.src({"d/e.go": ok})), {A})

    def test_errors_is_counts_only_as_the_target(self):
        decl = f'package d\n\nimport "errors"\n\nvar ErrA = errors.New("{A}")\n\n'
        first = decl + 'func f(err error) bool {\n\tx := errors.Is(ErrA, err)\n\treturn x\n}\n'
        self.assertEqual(g.wired_codes(self.src({"d/e.go": first})), set())

    def test_one_missing_code_is_named(self):
        problems, _ = g.check(info("v0.20.0", self.wired(A)), "v0.19.0")
        self.assertEqual(len(problems), 1)
        self.assertIn(B, problems[0])


class TestFloor(Fixture):
    def write(self, text):
        p = os.path.join(self.d.name, "floor.txt")
        with open(p, "w") as fh:
            fh.write(text)
        return p

    def test_reads_one_version_with_comments(self):
        self.assertEqual(g.read_floor(self.write("# why\nv0.19.0\n")), "v0.19.0")

    def test_missing_empty_or_many_fail_closed(self):
        with self.assertRaises(g.GateError):
            g.read_floor(os.path.join(self.d.name, "missing"))
        for text in ("", "# only a comment\n", "v0.19.0\nv0.20.0\n", "latest\n"):
            with self.assertRaises(g.GateError):
                g.read_floor(self.write(text))

    def test_the_committed_floor_is_above_v0_18_1(self):
        # v0.18.1 was released with the ack-loss fix but neither mirror refusal.
        here = os.path.dirname(os.path.abspath(__file__))
        floor = g.read_floor(os.path.join(here, "..", "kafka-mirror-min-version.txt"))
        self.assertGreater(g.parse_version(floor), g.parse_version("v0.18.1"))


class TestMain(Fixture):
    def floor(self):
        p = os.path.join(self.d.name, "floor.txt")
        with open(p, "w") as fh:
            fh.write("v0.19.0\n")
        return p

    def test_exit_codes(self):
        ok = g.main(["--floor", self.floor()], resolve=lambda: info("v0.20.0", self.wired(A, B)))
        below = g.main(["--floor", self.floor()], resolve=lambda: info("v0.18.1", self.wired(A, B)))
        mention = g.main(["--floor", self.floor()], resolve=lambda: info("v0.20.0", self.src(
            {"d/e.go": f'package d\n// {A} {B}\n'})))
        unresolvable = g.main(["--floor", self.floor()], resolve=lambda: (_ for _ in ()).throw(g.GateError("no network")))
        no_floor = g.main(["--floor", os.path.join(self.d.name, "nope")], resolve=lambda: info())
        self.assertEqual((ok, below, mention, unresolvable, no_floor), (0, 1, 1, 1, 1))

    def test_the_allow_flag_is_loudly_named(self):
        rep = {"Path": "../k", "Dir": self.wired(A, B)}
        argv = ["--floor", self.floor()]
        self.assertEqual(g.main(argv, resolve=lambda: info("v0.20.0", "", rep)), 1)
        self.assertEqual(g.main(argv + ["--i-accept-an-unverified-kafka-connector", "fix branch"],
                                resolve=lambda: info("v0.20.0", "", rep)), 0)


if __name__ == "__main__":
    unittest.main()
