import os
from pathlib import Path
import subprocess
import tempfile
import textwrap
import unittest


WORKFLOW = Path(__file__).resolve().parents[2] / ".github/workflows/regenerate-crd-docs.yaml"


class ReleaseTagTests(unittest.TestCase):
    def select_tag(self, tag, flags="false", exit_code="0"):
        step = WORKFLOW.read_text().split("      - name: Determine release tag\n", 1)[1]
        step = step.split("\n      - name:", 1)[0]
        script = textwrap.dedent(step.split("run: |\n", 1)[1])
        script = script.replace("${{ inputs.tag }}", tag)
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "config/_default").mkdir(parents=True)
            (root / "config/_default/config.toml").write_text(
                '  version = "0.33.0"\n  latest_version = "0.33.0"\n'
            )
            gh = root / "gh"
            gh.write_text(
                '#!/bin/sh\nprintf "%s\\n" "$FAKE_RELEASE_FLAGS"\nexit "$FAKE_GH_EXIT"\n'
            )
            gh.chmod(0o755)
            output = root / "output"
            output.touch()
            environment = dict(
                os.environ, PATH=f"{root}:{os.environ['PATH']}",
                RELEASE_TAG=tag, FAKE_RELEASE_FLAGS=flags, FAKE_GH_EXIT=exit_code,
                GITHUB_OUTPUT=str(output), GITHUB_REPOSITORY="adobe/koperator",
            )
            result = subprocess.run(
                ["bash", "-e", "-c", script], cwd=root, env=environment,
                capture_output=True, text=True,
            )
            return result, output.read_text()

    def test_selects_the_configured_published_release(self):
        for tag in ("0.33.0", ""):
            with self.subTest(tag=tag):
                result, output = self.select_tag(tag)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(output, "tag=0.33.0\n")

    def test_rejects_unpublished_prerelease_and_mismatched_targets(self):
        for tag, flags, exit_code in (
            ("0.33.0", "false", "1"),
            ("0.33.0", "true", "0"),
            ("main", "false", "0"),
            ("0.34.0", "false", "0"),
        ):
            with self.subTest(tag=tag, flags=flags, exit_code=exit_code):
                result, output = self.select_tag(tag, flags, exit_code)
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(output, "")


if __name__ == "__main__":
    unittest.main()
