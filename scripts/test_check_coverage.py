import unittest
from contextlib import redirect_stdout
from io import StringIO

from check_coverage import MINIMUM, Coverage, measure, report


class CoverageTest(unittest.TestCase):
    def test_statement_weights_and_exact_package_after_rename(self):
        profile = StringIO(
            "mode: atomic\n"
            "example.org/team/api/main.go:1.1,2.1 4 0\n"
            "example.org/team/api/internal/auth/a.go:1.1,3.1 9 42\n"
            "example.org/team/api/internal/auth/b.go:1.1,2.1 1 0\n"
            "example.org/team/api/internal/auth/sub/c.go:1.1,2.1 3 0\n"
            "example.org/team/api/internal/service/auth/d.go:1.1,2.1 2 1\n"
        )
        result = measure(profile, "example.org/team/api")
        self.assertEqual(result["total"], Coverage(11, 19))
        self.assertEqual(result["internal/auth"], Coverage(9, 10))
        self.assertEqual(result["internal/service/auth"], Coverage(2, 2))
        self.assertFalse(result["internal/oauth"].meets(85))

    def test_each_scope_can_fail_independently(self):
        passing = {name: Coverage(limit, 100) for name, limit in MINIMUM.items()}
        with redirect_stdout(StringIO()):
            self.assertEqual(report(passing), 0)
        for name, limit in MINIMUM.items():
            output = StringIO()
            with self.subTest(scope=name), redirect_stdout(output):
                self.assertEqual(report({**passing, name: Coverage(limit - 1, 100)}), 1)
                self.assertIn(f"::error::Coverage failed: {name}", output.getvalue())

    def test_no_rounding_at_threshold(self):
        self.assertTrue(Coverage(7, 10).meets(70))
        self.assertFalse(Coverage(69999, 100000).meets(70))

    def test_empty_or_zero_statement_scope_fails(self):
        for body in ("", "backend/internal/auth/a.go:1.1,2.1 0 1\n"):
            result = measure(StringIO("mode: atomic\n" + body), "backend")
            self.assertFalse(result["total"].meets(70))
            self.assertFalse(result["internal/auth"].meets(85))

    def test_invalid_profile_fails(self):
        for text in ("", "mode: unknown\n", "mode: atomic\ninvalid\n",
                     "mode: atomic\nbackend2/main.go:1.1,2.1 2 1\n",
                     "mode: atomic\nbackend/main.go:1.1,2.1 2 -1\n"):
            with self.subTest(text=text), self.assertRaises(ValueError):
                measure(StringIO(text), "backend")
