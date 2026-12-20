import os
from pathlib import Path
import subprocess
import tempfile
import unittest


SCRIPT = Path(__file__).resolve().parents[2] / ".github/scripts/validate-docs-release.sh"


class ReleaseTagTests(unittest.TestCase):
    def validate_release(self, version="0.33.0", latest="0.33.0", flags="false", exit_code="0"):
        self.assertTrue(SCRIPT.is_file(), "Builds need a shared published-release validation step")
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "config/_default").mkdir(parents=True)
            (root / "config/_default/config.toml").write_text(
                f'  version = "{version}"\n  latest_version = "{latest}"\n'
            )
            gh = root / "gh"
            gh.write_text(
                '#!/bin/sh\nprintf "%s\\n" "$FAKE_RELEASE_FLAGS"\nexit "$FAKE_GH_EXIT"\n'
            )
            gh.chmod(0o755)
            environment = dict(
                os.environ, PATH=f"{root}:{os.environ['PATH']}",
                FAKE_RELEASE_FLAGS=flags, FAKE_GH_EXIT=exit_code,
                GITHUB_REPOSITORY="adobe/koperator",
            )
            result = subprocess.run(
                ["bash", str(SCRIPT)], cwd=root, env=environment,
                capture_output=True, text=True,
            )
            return result

    def test_selects_the_configured_published_release(self):
        result = self.validate_release()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("Validated published release 0.33.0", result.stdout)

    def test_rejects_unpublished_prerelease_and_mismatched_targets(self):
        for version, latest, flags, exit_code in (
            ("0.33.0", "0.33.0", "false", "1"),
            ("0.33.0", "0.33.0", "true", "0"),
            ("main", "main", "false", "1"),
            ("0.33.0", "0.34.0", "false", "0"),
            ("", "", "false", "0"),
        ):
            with self.subTest(version=version, latest=latest, flags=flags, exit_code=exit_code):
                result = self.validate_release(version, latest, flags, exit_code)
                self.assertNotEqual(result.returncode, 0)
                self.assertNotIn("Validated published release", result.stdout)


if __name__ == "__main__":
    unittest.main()
