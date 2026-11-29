"""Behavioral tests for scripts/private-data-scan.py.

Every test builds a throwaway git repository, plants one kind of private data,
and runs the scanner as a subprocess the way the hook and the workflow do. The
scanner's exit code and output are the contract under test, not its internals.

Run with:  python3 scripts/private-data-scan_test.py
"""
import os
import py_compile
import shutil
import subprocess
import sys
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
SCANNER = os.path.join(HERE, "private-data-scan.py")

ALLOWLIST = """\
# test allow-list
example.com
kipper.run
1.1.1.1
198.18.0.0/15
"""


def git(repo, *args, env=None):
    e = dict(os.environ)
    e.update({
        "GIT_AUTHOR_NAME": "Test Author", "GIT_AUTHOR_EMAIL": "author@example.com",
        "GIT_COMMITTER_NAME": "Test Author", "GIT_COMMITTER_EMAIL": "author@example.com",
        "GIT_CONFIG_GLOBAL": "/dev/null", "GIT_CONFIG_NOSYSTEM": "1",
    })
    if env:
        e.update(env)
    return subprocess.run(["git", "-C", repo, *args], check=True, capture_output=True, text=True, env=e).stdout.strip()


class Repo:
    def __init__(self):
        self.dir = tempfile.mkdtemp(prefix="pds-")
        git(self.dir, "init", "-q", "-b", "main")
        git(self.dir, "commit", "-q", "--allow-empty", "-m", "root")
        self.write(".private-data-allowlist", ALLOWLIST)
        self.commit("allow-list")

    def write(self, path, content, binary=False):
        full = os.path.join(self.dir, path)
        os.makedirs(os.path.dirname(full), exist_ok=True)
        with open(full, "wb" if binary else "w") as f:
            f.write(content)
        return full

    def commit(self, message, paths=None):
        git(self.dir, "add", "-A")
        git(self.dir, "commit", "-q", "-m", message)
        return git(self.dir, "rev-parse", "HEAD")

    def head(self):
        return git(self.dir, "rev-parse", "HEAD")

    def cleanup(self):
        shutil.rmtree(self.dir, ignore_errors=True)


def scan(repo, *args, env=None):
    e = dict(os.environ)
    e.pop("PRIVATE_NAME_PATTERN", None)
    if env:
        e.update(env)
    p = subprocess.run([sys.executable, SCANNER, *args], cwd=repo.dir, capture_output=True, text=True, env=e)
    return p.returncode, p.stdout + p.stderr


class ScannerTest(unittest.TestCase):
    def setUp(self):
        self.repo = Repo()
        self.base = self.repo.head()
        self.addCleanup(self.repo.cleanup)

    def plant(self, path, content, message="change", binary=False):
        self.repo.write(path, content, binary=binary)
        return self.repo.commit(message)

    def names_file(self, content):
        d = tempfile.mkdtemp(prefix="pds-names-")
        self.addCleanup(shutil.rmtree, d, True)
        path = os.path.join(d, "names.txt")
        with open(path, "w") as f:
            f.write(content)
        return path

    def assertFinding(self, out, kind, needle=None):
        self.assertIn(kind, out, out)
        if needle:
            self.assertIn(needle, out, out)

    # --- addresses -------------------------------------------------------

    def test_public_ipv4_fails(self):
        self.plant("notes.md", "the box is at 93.184.216.34 today\n")  # private-data-scan:allow
        rc, out = scan(self.repo, "--range", f"{self.base}..HEAD")
        self.assertEqual(rc, 1, out)
        self.assertFinding(out, "address", "notes.md:1")

    def test_documentation_private_and_loopback_ipv4_pass(self):
        self.plant("a.go", 'x := []string{"192.0.2.10", "198.51.100.7", "203.0.113.10", "10.42.0.1", "127.0.0.1", "169.254.1.1", "0.0.0.0", "224.0.0.1"}\n')
        rc, out = scan(self.repo, "--range", f"{self.base}..HEAD")
        self.assertEqual(rc, 0, out)

    def test_allowlisted_ipv4_and_cidr_pass(self):
        self.plant("dns.yaml", "resolvers: [1.1.1.1, 198.18.5.5]\n")
        rc, out = scan(self.repo, "--range", f"{self.base}..HEAD")
        self.assertEqual(rc, 0, out)

    def test_public_ipv6_fails_and_documentation_ipv6_passes(self):
        self.plant("v6.go", 'ok := "2001:db8::1"; alsoOk := "fe80::1"; bad := "2001:4860:4860::8888"\n')  # private-data-scan:allow
        rc, out = scan(self.repo, "--range", f"{self.base}..HEAD")
        self.assertEqual(rc, 1, out)
        self.assertFinding(out, "address", "2001:4860:4860::8888")  # private-data-scan:allow
        self.assertNotIn("2001:db8::1", out)

    def test_ipv4_embedded_ipv6_fails(self):
        self.plant("v6.go", 'bad := "2001:4860::192.0.2.1"\n')  # private-data-scan:allow
        rc, out = scan(self.repo, "--range", f"{self.base}..HEAD")
        self.assertEqual(rc, 1, out)
        self.assertFinding(out, "address", "2001:4860::192.0.2.1")  # private-data-scan:allow

    def test_times_macs_and_digests_are_not_addresses(self):
        self.plant("misc.txt", "at 12:30:45 mac aa:bb:cc:dd:ee:ff sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\n")
        rc, out = scan(self.repo, "--range", f"{self.base}..HEAD")
        self.assertEqual(rc, 0, out)

    # --- domains ---------------------------------------------------------

    def test_unknown_domain_fails(self):
        self.plant("docs/x.md", "log in at console.internal-corp.de first\n")  # private-data-scan:allow
        rc, out = scan(self.repo, "--range", f"{self.base}..HEAD")
        self.assertEqual(rc, 1, out)
        self.assertFinding(out, "domain", "console.internal-corp.de")  # private-data-scan:allow

    def test_allowlisted_domain_and_subdomains_pass(self):
        self.plant("docs/y.md", "see app.example.com and demo.kipper.run and console--demo.kipper.run\n")
        rc, out = scan(self.repo, "--range", f"{self.base}..HEAD")
        self.assertEqual(rc, 0, out)

    def test_uppercase_hostname_and_country_code_hosts_fail(self):
        self.plant("z.md", "reach SECRET.CORP.COM or server.client.fr\n")  # private-data-scan:allow
        rc, out = scan(self.repo, "--range", f"{self.base}..HEAD")
        self.assertEqual(rc, 1, out)
        self.assertFinding(out, "domain", "SECRET.CORP.COM")  # private-data-scan:allow
        self.assertFinding(out, "domain", "server.client.fr")  # private-data-scan:allow

    def test_marker_exempts_a_line_from_the_generic_checks_only(self):
        self.plant("f.go", 'peer := "93.184.216.34" // private-data-scan:allow\n')  # private-data-scan:allow
        rc, out = scan(self.repo, "--range", f"{self.base}..HEAD")
        self.assertEqual(rc, 0, out)
        self.plant("g.go", 'ns := "acmecorp" // private-data-scan:allow\n')
        rc, out = scan(self.repo, "--range", f"{self.base}..HEAD", env={"PRIVATE_NAME_PATTERN": r"\bacmecorp\b"})
        self.assertEqual(rc, 1, out)
        self.assertFinding(out, "name", "g.go")

    def test_code_identifiers_are_not_domains(self):
        self.plant("z.go", "v := ci.Status.Transition.To; w := cfg.route.host; u := foo.bar.baz; x := Foo.Bar.Com; y := main.py; z := args.ai\n")
        rc, out = scan(self.repo, "--range", f"{self.base}..HEAD")
        self.assertEqual(rc, 0, out)

    # --- names -----------------------------------------------------------

    def test_name_pattern_from_environment_fails(self):
        self.plant("svc.go", "ns := \"acmecorp-test\"\n")
        rc, out = scan(self.repo, "--range", f"{self.base}..HEAD", env={"PRIVATE_NAME_PATTERN": r"\bacmecorp\b|\bothername\b"})
        self.assertEqual(rc, 1, out)
        self.assertFinding(out, "name", "svc.go:1")

    def test_name_pattern_honours_word_boundaries(self):
        self.plant("svc.go", "func TestAppCannotBeCreated() {}\n")
        rc, out = scan(self.repo, "--range", f"{self.base}..HEAD", env={"PRIVATE_NAME_PATTERN": r"\bappcann\b"})
        self.assertEqual(rc, 0, out)

    def test_missing_pattern_is_reported_and_generic_checks_still_run(self):
        self.plant("svc.go", "host := \"93.184.216.34\"\n")  # private-data-scan:allow
        rc, out = scan(self.repo, "--range", f"{self.base}..HEAD")
        self.assertEqual(rc, 1, out)
        self.assertIn("PRIVATE_NAME_PATTERN", out)

    def test_require_pattern_fails_when_unset(self):
        self.plant("ok.md", "nothing here\n")
        rc, out = scan(self.repo, "--range", f"{self.base}..HEAD", "--require-pattern")
        self.assertEqual(rc, 2, out)

    def test_pattern_file_names_are_checked(self):
        names = self.names_file("# client names\n\\bacmecorp\\b\n\n\\bothername\\b\n")
        self.plant("svc.go", "// deployed for othername\n")
        rc, out = scan(self.repo, "--range", f"{self.base}..HEAD", "--pattern-file", names)
        self.assertEqual(rc, 1, out)
        self.assertFinding(out, "name", "svc.go:1")

    def test_pattern_file_with_a_byte_order_mark_still_checks_its_first_name(self):
        names = self.names_file("")
        with open(names, "wb") as f:
            f.write(b"\xef\xbb\xbf\\bacmecorp\\b\r\n")
        self.plant("svc.go", "// deployed for acmecorp\n")
        rc, out = scan(self.repo, "--range", f"{self.base}..HEAD", "--pattern-file", names)
        self.assertEqual(rc, 1, out)
        self.assertFinding(out, "name", "svc.go:1")

    def test_pattern_file_with_only_a_byte_order_mark_and_a_comment_is_a_scan_error(self):
        names = self.names_file("")
        with open(names, "wb") as f:
            f.write(b"\xef\xbb\xbf# nothing yet\n")
        self.plant("ok.md", "nothing here\n")
        rc, out = scan(self.repo, "--range", f"{self.base}..HEAD", "--pattern-file", names)
        self.assertEqual(rc, 2, out)

    def test_a_byte_order_mark_inside_a_pattern_file_does_not_disable_its_pattern(self):
        names = self.names_file("")
        with open(names, "wb") as f:
            f.write(b"\\bothername\\b\n\xef\xbb\xbf\\bacmecorp\\b\n")
        self.plant("svc.go", "// deployed for acmecorp\n")
        rc, out = scan(self.repo, "--range", f"{self.base}..HEAD", "--pattern-file", names)
        self.assertEqual(rc, 1, out)
        self.assertFinding(out, "name", "svc.go:1")

    def test_an_unexpected_failure_is_a_scan_error(self):
        with open(os.path.join(self.repo.dir, ".private-data-allowlist"), "wb") as f:
            f.write(b"m\xfcller\n")
        self.plant("ok.md", "nothing here\n")
        rc, out = scan(self.repo, "--range", f"{self.base}..HEAD", env={"PRIVATE_NAME_PATTERN": r"\bacmecorp\b"})
        self.assertEqual(rc, 2, out)
        self.assertNotIn("m\\xfcller", out)
        self.assertRegex(out, r"UnicodeDecodeError in \w+ \([\w.-]+\.py:\d+\)")

    def test_an_unexpected_failure_in_a_compiled_scanner_is_a_scan_error(self):
        out = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, out)
        compiled = os.path.join(out, "scan-compiled.pyc")
        py_compile.compile(SCANNER, cfile=compiled, doraise=True)
        with open(os.path.join(self.repo.dir, ".private-data-allowlist"), "wb") as f:
            f.write(b"m\xfcller\n")
        self.plant("ok.md", "nothing here\n")
        e = dict(os.environ, PRIVATE_NAME_PATTERN=r"\bacmecorp\b")
        p = subprocess.run([sys.executable, compiled, "--range", f"{self.base}..HEAD"],
                           cwd=self.repo.dir, capture_output=True, text=True, env=e)
        self.assertEqual(p.returncode, 2, p.stdout + p.stderr)
        self.assertRegex(p.stderr, r"UnicodeDecodeError in \w+ \(private-data-scan\.py:\d+\)")

    def test_pattern_file_adds_to_the_environment_pattern(self):
        names = self.names_file("\\bothername\\b\n")
        self.plant("svc.go", "// acmecorp and othername\n")
        rc, out = scan(self.repo, "--range", f"{self.base}..HEAD", "--pattern-file", names,
                       env={"PRIVATE_NAME_PATTERN": r"\bacmecorp\b"})
        self.assertEqual(rc, 1, out)
        self.assertIn("acmecorp", out)
        self.assertIn("othername", out)

    def test_file_and_environment_patterns_keep_their_own_flags_and_groups(self):
        names = self.names_file("(other)\\1\n")
        self.plant("svc.go", "// acmecorp and otherother\n")
        rc, out = scan(self.repo, "--range", f"{self.base}..HEAD", "--pattern-file", names,
                       env={"PRIVATE_NAME_PATTERN": r"(?i)(acme)corp"})
        self.assertEqual(rc, 1, out)
        self.assertIn("acmecorp", out)
        self.assertIn("otherother", out)

    def test_invalid_pattern_in_file_names_its_line(self):
        names = self.names_file("\\bacmecorp\\b\n\\b(unclosed\n")
        self.plant("ok.md", "nothing here\n")
        rc, out = scan(self.repo, "--range", f"{self.base}..HEAD", "--pattern-file", names)
        self.assertEqual(rc, 2, out)
        self.assertIn("names.txt:2", out)

    def test_pattern_file_that_is_not_utf8_is_a_scan_error(self):
        names = self.names_file("")
        with open(names, "wb") as f:
            f.write(b"m\xfcller\n")
        self.plant("ok.md", "nothing here\n")
        rc, out = scan(self.repo, "--range", f"{self.base}..HEAD", "--pattern-file", names)
        self.assertEqual(rc, 2, out)
        self.assertIn("UTF-8", out)

    def test_empty_pattern_file_argument_is_a_scan_error(self):
        self.plant("ok.md", "nothing here\n")
        rc, out = scan(self.repo, "--range", f"{self.base}..HEAD", "--pattern-file", "")
        self.assertEqual(rc, 2, out)

    def test_missing_pattern_file_is_a_scan_error(self):
        self.plant("ok.md", "nothing here\n")
        rc, out = scan(self.repo, "--range", f"{self.base}..HEAD", "--pattern-file", os.path.join(self.repo.dir, "absent.txt"))
        self.assertEqual(rc, 2, out)
        self.assertIn("absent.txt", out)

    def test_pattern_file_without_names_is_a_scan_error(self):
        names = self.names_file("# nothing yet\n\n")
        self.plant("ok.md", "nothing here\n")
        rc, out = scan(self.repo, "--range", f"{self.base}..HEAD", "--pattern-file", names)
        self.assertEqual(rc, 2, out)

    def test_malformed_pattern_is_a_scan_error(self):
        self.plant("ok.md", "nothing here\n")
        rc, out = scan(self.repo, "--range", f"{self.base}..HEAD", env={"PRIVATE_NAME_PATTERN": r"\b(unclosed"})
        self.assertEqual(rc, 2, out)

    # --- where private data hides ---------------------------------------

    def test_path_name_fails(self):
        self.plant("fixtures/acmecorp/config.yaml", "a: 1\n")
        rc, out = scan(self.repo, "--range", f"{self.base}..HEAD", env={"PRIVATE_NAME_PATTERN": r"\bacmecorp\b"})
        self.assertEqual(rc, 1, out)
        self.assertFinding(out, "path", "fixtures/acmecorp/config.yaml")

    def test_commit_message_fails(self):
        self.plant("ok.md", "clean\n", message="fix the acmecorp cluster at 93.184.216.34")  # private-data-scan:allow
        rc, out = scan(self.repo, "--range", f"{self.base}..HEAD", env={"PRIVATE_NAME_PATTERN": r"\bacmecorp\b"})
        self.assertEqual(rc, 1, out)
        self.assertFinding(out, "message")

    def test_author_mail_provider_is_not_a_domain_finding(self):
        self.repo.write("ok.md", "clean\n")
        git(self.repo.dir, "add", "-A")
        git(self.repo.dir, "commit", "-q", "-m", "contribution",
            env={"GIT_AUTHOR_NAME": "Outside Contributor", "GIT_AUTHOR_EMAIL": "someone@gmail.com"})  # private-data-scan:allow
        rc, out = scan(self.repo, "--range", f"{self.base}..HEAD")
        self.assertEqual(rc, 0, out)
        git(self.repo.dir, "commit", "-q", "--allow-empty", "-m", "see console.internal-corp.de")  # private-data-scan:allow
        rc, out = scan(self.repo, "--range", f"{self.base}..HEAD")
        self.assertEqual(rc, 1, out)
        self.assertFinding(out, "message")

    def test_value_introduced_then_removed_inside_the_range_fails(self):
        self.plant("f.go", 'ns := "acmecorp-test"\n', message="add fixture")
        self.plant("f.go", 'ns := "payroll-test"\n', message="rename fixture")
        rc, out = scan(self.repo, "--tree", "HEAD", env={"PRIVATE_NAME_PATTERN": r"\bacmecorp\b"})
        self.assertEqual(rc, 0, out)
        rc, out = scan(self.repo, "--range", f"{self.base}..HEAD", env={"PRIVATE_NAME_PATTERN": r"\bacmecorp\b"})
        self.assertEqual(rc, 1, out)
        self.assertFinding(out, "name", "f.go")

    def test_new_branch_scans_only_commits_not_on_the_remote(self):
        remote = tempfile.mkdtemp(prefix="pds-remote-")
        self.addCleanup(shutil.rmtree, remote, True)
        git(remote, "init", "-q", "--bare")
        git(self.repo.dir, "remote", "add", "origin", remote)
        self.plant("old.md", "already on the remote: 93.184.216.34\n", message="old")  # private-data-scan:allow
        git(self.repo.dir, "push", "-q", "origin", "main")
        git(self.repo.dir, "checkout", "-q", "-b", "feature")
        self.plant("new.md", "clean\n", message="new")
        rc, out = scan(self.repo, "--new", "HEAD", "--remote", "origin")
        self.assertEqual(rc, 0, out)
        self.plant("new2.md", "leak 93.184.216.34\n", message="new2")  # private-data-scan:allow
        rc, out = scan(self.repo, "--new", "HEAD", "--remote", "origin")
        self.assertEqual(rc, 1, out)
        self.assertNotIn("old.md", out)

    def test_force_pushed_branch_is_still_scanned(self):
        remote = tempfile.mkdtemp(prefix="pds-remote-")
        self.addCleanup(shutil.rmtree, remote, True)
        git(remote, "init", "-q", "--bare")
        git(self.repo.dir, "remote", "add", "origin", remote)
        git(self.repo.dir, "push", "-q", "origin", "main")
        git(self.repo.dir, "checkout", "-q", "-b", "feature")
        self.plant("new.md", "leak 93.184.216.34\n", message="new")  # private-data-scan:allow
        git(self.repo.dir, "push", "-q", "origin", "feature")
        rc, out = scan(self.repo, "--new", "HEAD", "--remote", "origin")
        self.assertEqual(rc, 1, out)
        self.assertFinding(out, "address", "new.md")

    def test_range_skips_commits_the_remote_already_has(self):
        remote = tempfile.mkdtemp(prefix="pds-remote-")
        self.addCleanup(shutil.rmtree, remote, True)
        git(remote, "init", "-q", "--bare")
        git(self.repo.dir, "remote", "add", "origin", remote)
        git(self.repo.dir, "push", "-q", "origin", "main")
        git(self.repo.dir, "checkout", "-q", "-b", "develop")
        git(self.repo.dir, "push", "-q", "origin", "develop")
        git(self.repo.dir, "checkout", "-q", "main")
        self.plant("old.md", "already public on main: 93.184.216.34\n", message="on main")  # private-data-scan:allow
        git(self.repo.dir, "push", "-q", "origin", "main")
        git(self.repo.dir, "checkout", "-q", "develop")
        git(self.repo.dir, "merge", "-q", "main")
        self.plant("new.md", "clean\n", message="rebuilt develop")
        rc, out = scan(self.repo, "--range", "origin/develop..HEAD")
        self.assertEqual(rc, 0, out)
        self.plant("new2.md", "leak 93.184.216.34\n", message="really new")  # private-data-scan:allow
        rc, out = scan(self.repo, "--range", "origin/develop..HEAD")
        self.assertEqual(rc, 1, out)
        self.assertNotIn("old.md", out)

    def test_commits_on_dependabot_branches_are_still_scanned(self):
        remote = tempfile.mkdtemp(prefix="pds-remote-")
        self.addCleanup(shutil.rmtree, remote, True)
        git(remote, "init", "-q", "--bare")
        git(self.repo.dir, "remote", "add", "origin", remote)
        git(self.repo.dir, "push", "-q", "origin", "main")
        git(self.repo.dir, "checkout", "-q", "-b", "dependabot/npm_and_yarn/example")
        self.plant("lock.json", '"acmecorp"\n', message="bump")
        leak = self.repo.head()
        self.plant("lock.json", '"payroll"\n', message="bump again")
        git(self.repo.dir, "push", "-q", "origin", "dependabot/npm_and_yarn/example")
        git(self.repo.dir, "checkout", "-q", "main")
        # Use an earlier commit to test the branch exclusion independently
        # of the exclusion for refs at the new tip.
        git(self.repo.dir, "merge", "-q", "--ff-only", leak)
        env = {"PRIVATE_NAME_PATTERN": r"\bacmecorp\b"}
        rc, out = scan(self.repo, "--range", f"{self.base}..HEAD", env=env)
        self.assertEqual(rc, 1, out)
        self.assertFinding(out, "name", "lock.json")
        rc, out = scan(self.repo, "--new", "HEAD", "--remote", "origin", env=env)
        self.assertEqual(rc, 1, out)
        self.assertFinding(out, "name", "lock.json")

    def test_tree_scan_covers_the_whole_tree(self):
        self.plant("deep/old.md", "leak 93.184.216.34\n", message="old")  # private-data-scan:allow
        base2 = self.repo.head()
        self.plant("new.md", "clean\n", message="new")
        rc, out = scan(self.repo, "--range", f"{base2}..HEAD")
        self.assertEqual(rc, 0, out)
        rc, out = scan(self.repo, "--tree", "HEAD")
        self.assertEqual(rc, 1, out)
        self.assertFinding(out, "address", "deep/old.md")

    def test_redact_hides_values_but_keeps_locations(self):
        self.plant("notes.md", "the box is at 93.184.216.34\n")  # private-data-scan:allow
        rc, out = scan(self.repo, "--range", f"{self.base}..HEAD", "--redact")
        self.assertEqual(rc, 1, out)
        self.assertIn("notes.md:1", out)
        self.assertNotIn("93.184.216.34", out)  # private-data-scan:allow

    def test_clean_range_exits_zero_and_says_so(self):
        self.plant("ok.md", "nothing to see, 203.0.113.10 and app.example.com\n")
        rc, out = scan(self.repo, "--range", f"{self.base}..HEAD")
        self.assertEqual(rc, 0, out)
        self.assertIn("clean", out.lower())

    # --- binaries --------------------------------------------------------

    def test_unscannable_binary_is_named(self):
        self.plant("blob.bin", b"\x00\x01\x02binary", binary=True)
        rc, out = scan(self.repo, "--range", f"{self.base}..HEAD")
        self.assertEqual(rc, 0, out)
        self.assertIn("blob.bin", out)

    @unittest.skipUnless(shutil.which("tesseract") and shutil.which("magick"), "tesseract and ImageMagick needed")
    def test_image_text_is_read_by_ocr(self):
        img = os.path.join(self.repo.dir, "docs", "shot.png")
        os.makedirs(os.path.dirname(img), exist_ok=True)
        subprocess.run(["magick", "-size", "600x80", "xc:white", "-fill", "black", "-pointsize", "28",
                        "-annotate", "+10+50", "Connecting to 93.184.216.34 ...", img], check=True)  # private-data-scan:allow
        self.repo.commit("add screenshot")
        rc, out = scan(self.repo, "--range", f"{self.base}..HEAD")
        self.assertEqual(rc, 1, out)
        self.assertFinding(out, "address", "docs/shot.png")

    @unittest.skipUnless(shutil.which("tesseract"), "tesseract needed")
    def test_unreadable_image_is_a_scan_error(self):
        self.plant("docs/broken.png", b"\x89PNG\r\n\x1a\n\x00garbage" * 10, binary=True)
        rc, out = scan(self.repo, "--range", f"{self.base}..HEAD")
        self.assertEqual(rc, 2, out)
        self.assertIn("broken.png", out)

    @unittest.skipUnless(shutil.which("tesseract") and shutil.which("magick"), "tesseract and ImageMagick needed")
    def test_clean_image_passes(self):
        img = os.path.join(self.repo.dir, "docs", "clean.png")
        os.makedirs(os.path.dirname(img), exist_ok=True)
        subprocess.run(["magick", "-size", "600x80", "xc:white", "-fill", "black", "-pointsize", "28",
                        "-annotate", "+10+50", "Connecting to 203.0.113.10 ...", img], check=True)
        self.repo.commit("add screenshot")
        rc, out = scan(self.repo, "--range", f"{self.base}..HEAD")
        self.assertEqual(rc, 0, out)


class HookTest(unittest.TestCase):
    """Run a copy of scripts/hooks/pre-push in a temporary repository with Git's arguments and input format."""

    def setUp(self):
        self.repo = Repo()
        self.addCleanup(self.repo.cleanup)
        os.makedirs(os.path.join(self.repo.dir, "scripts", "hooks"))
        shutil.copy(SCANNER, os.path.join(self.repo.dir, "scripts", "private-data-scan.py"))
        shutil.copy(os.path.join(HERE, "hooks", "pre-push"), os.path.join(self.repo.dir, "scripts", "hooks", "pre-push"))
        self.base = self.repo.commit("scripts")
        d = tempfile.mkdtemp(prefix="pds-names-")
        self.addCleanup(shutil.rmtree, d, True)
        self.names = os.path.join(d, "names.txt")

    def push(self, lines=None):
        e = dict(os.environ)
        e.pop("PRIVATE_NAME_PATTERN", None)
        e.update({"GIT_CONFIG_GLOBAL": "/dev/null", "GIT_CONFIG_NOSYSTEM": "1"})
        lines = lines or f"refs/heads/main {self.repo.head()} refs/heads/main {self.base}\n"
        p = subprocess.run(["sh", "scripts/hooks/pre-push", "origin", "unused"], cwd=self.repo.dir,
                           input=lines, capture_output=True, text=True, env=e)
        return p.returncode, p.stdout + p.stderr

    def test_a_review_command_that_reads_stdin_does_not_skip_later_refs(self):
        with open(self.names, "w") as f:
            f.write("\\bacmecorp\\b\n")
        git(self.repo.dir, "config", "kipper.privateNamePatternFile", self.names)
        review = os.path.join(os.path.dirname(self.names), "review.sh")
        with open(review, "w") as f:
            f.write("#!/bin/sh\ncat > /dev/null\n")
        os.chmod(review, 0o755)
        git(self.repo.dir, "config", "kipper.pushReview", review)
        self.repo.write("ok.md", "nothing here\n")
        clean = self.repo.commit("clean")
        self.repo.write("svc.go", "// for acmecorp\n")
        leak = self.repo.commit("leak")
        rc, out = self.push(f"refs/heads/a {clean} refs/heads/a {self.base}\n"
                            f"refs/heads/b {leak} refs/heads/b {clean}\n")
        self.assertEqual(rc, 1, out)
        self.assertIn("svc.go:1", out)

    def test_a_scan_that_cannot_run_says_so(self):
        git(self.repo.dir, "config", "kipper.privateNamePatternFile", self.names)
        self.repo.write("ok.md", "nothing here\n")
        self.repo.commit("change")
        rc, out = self.push()
        self.assertEqual(rc, 1, out)
        self.assertIn("could not run", out)
        self.assertNotIn("Fix the findings", out)

    def test_configured_pattern_file_catches_a_name(self):
        with open(self.names, "w") as f:
            f.write("\\bacmecorp\\b\n")
        git(self.repo.dir, "config", "kipper.privateNamePatternFile", self.names)
        self.repo.write("svc.go", "// for acmecorp\n")
        self.repo.commit("change")
        rc, out = self.push()
        self.assertEqual(rc, 1, out)
        self.assertIn("svc.go:1", out)

    def test_configured_pattern_file_that_is_missing_stops_the_push(self):
        git(self.repo.dir, "config", "kipper.privateNamePatternFile", self.names)
        self.repo.write("ok.md", "nothing here\n")
        self.repo.commit("change")
        rc, out = self.push()
        self.assertEqual(rc, 1, out)
        self.assertIn("names.txt", out)

    def test_configured_path_that_cannot_be_resolved_stops_the_push(self):
        git(self.repo.dir, "config", "kipper.privateNamePatternFile", "~no-such-user-pds/names.txt")
        self.repo.write("ok.md", "nothing here\n")
        self.repo.commit("change")
        rc, out = self.push()
        self.assertEqual(rc, 1, out)
        self.assertIn("kipper.privateNamePatternFile", out)

    def test_empty_configured_path_stops_the_push(self):
        git(self.repo.dir, "config", "kipper.privateNamePatternFile", "")
        self.repo.write("ok.md", "nothing here\n")
        self.repo.commit("change")
        rc, out = self.push()
        self.assertEqual(rc, 1, out)
        self.assertIn("kipper.privateNamePatternFile", out)

    def test_clean_push_with_a_pattern_file_passes(self):
        with open(self.names, "w") as f:
            f.write("\\bacmecorp\\b\n")
        git(self.repo.dir, "config", "kipper.privateNamePatternFile", self.names)
        self.repo.write("ok.md", "nothing here\n")
        self.repo.commit("change")
        rc, out = self.push()
        self.assertEqual(rc, 0, out)


if __name__ == "__main__":
    unittest.main(verbosity=1)
