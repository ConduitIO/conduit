"""tier1_status.sh against a fake `gh`: a verdict that lands between the fetch and
the post must never leave a stale `success` standing over a newer failure.

The race (the backfill and a per-PR run overlap, in different concurrency
groups): run A reads comments, a `Review: changes-needed` lands and run B posts
`failure`, then run A posts the `success` it computed from the older read. A
status has no compare-and-swap, so the script re-decides immediately before
posting and again after posting.
"""
import json
import os
import shutil
import stat
import subprocess
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
HEAD = "abcdef0123456789abcdef0123456789abcdef01"

FAKE_GH = r'''#!/usr/bin/env python3
import json, os, sys
d = os.environ["FAKE_GH_DIR"]
a = sys.argv[1:]
def load(n):
    with open(os.path.join(d, n)) as f:
        return json.load(f)
def log(line):
    with open(os.path.join(d, "calls.log"), "a") as f:
        f.write(line + "\n")
if a[:2] == ["label", "create"] or a[:2] == ["pr", "edit"]:
    sys.exit(0)
assert a[0] == "api", a
if "-X" in a:
    path = a[a.index("POST") + 1]
    f = dict(x.split("=", 1) for x in a if "=" in x and not x.startswith("repos/"))
    log("POST %s %s" % (f["state"], f["description"]))
    with open(os.path.join(d, "statuses.json"), "a") as fh:
        fh.write(json.dumps({"state": f["state"], "description": f["description"]}) + "\n")
    # A POST is "the moment" for the second injection point.
    sys.exit(0)
path = [x for x in a if x.startswith("repos/")][0]
if path.endswith("/comments"):
    n = int(open(os.path.join(d, "fetches")).read() or 0) + 1 if os.path.exists(os.path.join(d, "fetches")) else 1
    open(os.path.join(d, "fetches"), "w").write(str(n))
    cs = load("comments.json")
    inject_after = int(os.environ.get("INJECT_AFTER", "0"))
    # Serve this fetch from the state as it stands, THEN let the verdict land.
    if inject_after and n == inject_after:
        open(os.path.join(d, "comments.json"), "w").write(json.dumps(load("late.json")))
    for c in cs:
        print(json.dumps(c))
elif path.endswith("/files"):
    pass
elif "/commits/" in path and path.endswith("/status"):
    p = os.path.join(d, "statuses.json")
    if os.path.exists(p):
        last = [json.loads(l) for l in open(p) if l.strip()][-1]
        print(last["state"] + "\x1f" + last["description"])
elif "/pulls/" in path:
    print(json.dumps(load("pr.json")))
else:
    sys.exit(1)
'''


def comment(i, body, who, at):
    return {"id": i, "body": body, "created_at": at, "updated_at": at,
            "author_association": "MEMBER", "user": {"login": who}}


APPROVED = [
    comment(1, "Review: approve @ " + HEAD[:7], "reviewer", "2026-10-21T00:00:01Z"),
    comment(2, "Sign-off @ " + HEAD, "devarismeroxa", "2026-10-21T00:00:02Z"),
]
CHANGES = APPROVED + [comment(3, "Review: changes-needed @ " + HEAD[:7], "reviewer", "2026-10-21T00:00:03Z")]


class StatusRace(unittest.TestCase):
    def run_status(self, inject_after):
        d = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, d, True)
        bindir = os.path.join(d, "bin")
        os.mkdir(bindir)
        gh = os.path.join(bindir, "gh")
        with open(gh, "w") as f:
            f.write(FAKE_GH)
        os.chmod(gh, os.stat(gh).st_mode | stat.S_IXUSR)
        pr = {"body": "Risk tier: Tier 1", "labels": [], "head": {"sha": HEAD},
              "user": {"login": "devarismeroxa", "type": "User"}}
        for name, data in (("pr.json", pr), ("comments.json", APPROVED), ("late.json", CHANGES)):
            with open(os.path.join(d, name), "w") as f:
                json.dump(data, f)
        env = dict(os.environ, PATH=bindir + os.pathsep + os.environ["PATH"], FAKE_GH_DIR=d,
                   REPO="o/r", SIGNERS="devarismeroxa", RUNNER_TEMP=d,
                   INJECT_AFTER=str(inject_after))
        r = subprocess.run(["bash", os.path.join(HERE, "tier1_status.sh"), "7"], env=env,
                           capture_output=True, text=True)
        posts = []
        p = os.path.join(d, "statuses.json")
        if os.path.exists(p):
            posts = [json.loads(l)["state"] for l in open(p) if l.strip()]
        return r, posts

    def test_no_race_posts_once(self):
        r, posts = self.run_status(0)
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(posts, ["success"])

    def test_verdict_landing_after_the_first_read_never_posts_success(self):
        # The comment lands right after the first fetch: the pre-post re-decide
        # sees it, so `success` is never posted at all.
        r, posts = self.run_status(1)
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertNotIn("success", posts)
        self.assertEqual(posts[-1], "failure")
        self.assertIn(" failure ", r.stdout)

    def test_verdict_landing_between_the_recheck_and_the_post_is_overwritten(self):
        # The narrowest window: after the pre-post re-decide, before the POST.
        # A status has no compare-and-swap, so the success is posted and the
        # post-POST re-decide replaces it. The last status standing is failure.
        r, posts = self.run_status(2)
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(posts[-1], "failure")
        self.assertEqual(posts, ["success", "failure"])
        # The line the backfill reads its head and state from is the LAST decision.
        self.assertIn(" failure ", r.stdout.strip().splitlines()[-1])
        self.assertEqual(len(r.stdout.strip().splitlines()), 1)

    def test_leading_zero_pr_number_is_refused(self):
        r = subprocess.run(["bash", os.path.join(HERE, "tier1_status.sh"), "012"],
                           capture_output=True, text=True, env=dict(os.environ, REPO="o/r", SIGNERS="x"))
        self.assertEqual(r.returncode, 1)
        self.assertIn("not a PR number", r.stderr)
        r = subprocess.run(["bash", os.path.join(HERE, "tier1_backfill.sh"), "012"],
                           capture_output=True, text=True, env=dict(os.environ, REPO="o/r", SIGNERS="x"))
        self.assertEqual(r.returncode, 1)


if __name__ == "__main__":
    unittest.main()
