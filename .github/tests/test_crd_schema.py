import json
from functools import partial
from http.server import SimpleHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
import shutil
import subprocess
import tempfile
import threading
import tomllib
import unittest


ROOT = Path(__file__).resolve().parents[2]


class CRDSchemaTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        temporary = tempfile.TemporaryDirectory()
        cls.addClassCleanup(temporary.cleanup)
        source = Path(temporary.name)
        for directory in ("content", "remote/raw/refs/tags/fixture/config/base/crds", "layouts/_default", "layouts/_markup", "layouts/shortcodes"):
            (source / directory).mkdir(parents=True)
        partials = ROOT / "layouts/_partials/crd"
        if partials.is_dir():
            shutil.copytree(partials, source / "layouts/_partials/crd")
        shortcode = ROOT / "layouts/shortcodes/crd-schema.html"
        if shortcode.is_file():
            shutil.copy(shortcode, source / "layouts/shortcodes/crd-schema.html")
        (source / "hugo.toml").write_text(
            'baseURL = "https://example.org/"\n'
            'disableKinds = ["taxonomy", "term", "RSS", "sitemap"]\n'
            '[markup.goldmark.renderer]\nunsafe = true\n'
            '[markup.goldmark.extensions.passthrough]\nenable = true\n'
            '[markup.goldmark.extensions.passthrough.delimiters]\n'
            'block = [["$$", "$$"]]\ninline = [["$", "$"]]\n'
            "[security.http]\nurls = ['^http://127\\.0\\.0\\.1:[0-9]+/raw/refs/tags/']\n"
        )
        (source / "layouts/_default/single.html").write_text("{{ .Content }}")
        (source / "layouts/index.html").write_text("{{ .Content }}")
        (source / "layouts/_markup/render-passthrough.html").write_text(
            '{{ errorf "Schema text was parsed as mathematics" }}'
        )
        schema = {
            "type": "object",
            "properties": {
                "spec": {
                    "type": "object",
                    "properties": {
                        "enabled": {"type": "boolean", "default": False},
                        "groups": {
                            "type": "object",
                            "additionalProperties": {
                                "type": "object",
                                "required": ["roles"],
                                "properties": {
                                    "roles": {
                                        "type": "array",
                                        "description": "Use **broker** roles. Double $$ become a single $, as in $$(NAME).",
                                        "minItems": 1,
                                        "items": {
                                            "type": "string",
                                            "enum": ["broker", "controller"],
                                        },
                                    }
                                },
                            },
                        },
                        "quantity": {"pattern": r"([eE])(\+|-)<.*>"},
                    },
                }
            },
        }
        crd = {
            "metadata": {"name": "examples.example.io"},
            "spec": {
                "group": "example.io",
                "names": {"kind": "Example", "plural": "examples", "singular": "example"},
                "scope": "Namespaced",
                "versions": [
                    {"name": "v1beta1", "storage": True, "schema": {"openAPIV3Schema": schema}}
                ]
            }
        }
        (source / "remote/raw/refs/tags/fixture/config/base/crds/example.io_examples.yaml").write_text(json.dumps(crd))
        next_release = json.loads(json.dumps(crd))
        next_release["spec"]["scope"] = "Cluster"
        next_release["spec"]["versions"][0]["name"] = "v2beta1"
        next_release["spec"]["versions"][0]["schema"]["openAPIV3Schema"]["description"] = "Second release schema."
        next_path = source / "remote/raw/refs/tags/next/config/base/crds/example.io_examples.yaml"
        next_path.parent.mkdir(parents=True)
        next_path.write_text(json.dumps(next_release))

        class Handler(SimpleHTTPRequestHandler):
            def log_message(self, format, *args):
                pass

        server = ThreadingHTTPServer(
            ("127.0.0.1", 0), partial(Handler, directory=str(source / "remote"))
        )
        cls.addClassCleanup(server.server_close)
        cls.addClassCleanup(server.shutdown)
        threading.Thread(target=server.serve_forever, daemon=True).start()
        configuration = source / "hugo.toml"
        configuration.write_text(
            configuration.read_text() + '[params]\nversion = "fixture"\n'
            f'source_repository = "http://127.0.0.1:{server.server_port}"\n'
        )
        (source / "content/reference.md").write_text(
            '---\ntitle: Reference\n---\n{{< crd-schema "examples.example.io" >}}\n'
        )
        cls.source = source
        cls.result = subprocess.run(
            ["hugo", "--source", str(source), "--panicOnWarning"],
            capture_output=True, text=True,
        )

    def page(self):
        self.assertEqual(self.result.returncode, 0, self.result.stdout + self.result.stderr)
        return (self.source / "public/reference/index.html").read_text()

    def test_renders_nested_map_and_array_items_in_the_existing_dom(self):
        page = self.page()
        self.assertIn('id="v1beta1-.spec.groups.*.roles[*]"', page)
        self.assertIn('class="property depth-4"', page)
        self.assertIn("<strong>broker</strong>", page)

    def test_renders_required_fields_and_validation_constraints(self):
        page = self.page()
        self.assertIn('class="property-required">Required</span>', page)
        self.assertIn("Minimum items: <code>1</code>", page)
        self.assertIn("Allowed values:", page)
        self.assertIn("controller", page)

    def test_preserves_false_defaults(self):
        self.assertIn("Default: <code>false</code>", self.page())

    def test_escapes_typeless_constraints_without_creating_markdown_links(self):
        page = self.page()
        self.assertIn("Pattern: <code>", page)
        self.assertNotIn("<.*>", page)
        constraint = page.split("Pattern: <code>", 1)[1].split("</code>", 1)[0]
        self.assertNotIn('href=', constraint)

    def test_preserves_environment_variable_syntax_as_text_not_mathematics(self):
        self.assertIn("Double $$ become a single $, as in $$(NAME).", self.page())

    def test_missing_download_fails_instead_of_publishing_an_empty_schema(self):
        with tempfile.TemporaryDirectory() as directory:
            source = Path(directory)
            shutil.copytree(self.source, source, dirs_exist_ok=True)
            configuration = source / "hugo.toml"
            configuration.write_text(configuration.read_text().replace('version = "fixture"', 'version = "missing"'))
            result = subprocess.run(
                ["hugo", "--source", str(source), "--panicOnWarning"],
                capture_output=True, text=True,
            )
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("Unable to get released CRD schema", result.stdout + result.stderr)
            self.assertNotIn("access denied", result.stdout + result.stderr)

    def test_renders_metadata_and_links_from_the_configured_release(self):
        page = self.page()
        self.assertIn('class="fullname">examples.example.io</dd>', page)
        self.assertIn('class="scope">Namespaced</dd>', page)
        self.assertIn("Example/v1beta1@fixture", page)
        self.assertIn("/blob/fixture/config/base/crds/example.io_examples.yaml", page)

    def test_version_change_updates_schema_metadata_and_links_without_editing_pages(self):
        with tempfile.TemporaryDirectory() as directory:
            source = Path(directory)
            shutil.copytree(self.source, source, dirs_exist_ok=True)
            configuration = source / "hugo.toml"
            configuration.write_text(configuration.read_text().replace('version = "fixture"', 'version = "next"'))
            result = subprocess.run(
                ["hugo", "--source", str(source), "--panicOnWarning"],
                capture_output=True, text=True,
            )
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
            page = (source / "public/reference/index.html").read_text()
            self.assertIn('class="scope">Cluster</dd>', page)
            self.assertIn("Example/v2beta1@next", page)
            self.assertIn("/blob/next/config/base/crds/example.io_examples.yaml", page)
            self.assertIn("Second release schema.", page)
            self.assertIn('id="v2beta1-.spec.groups.*.roles[*]"', page)
            self.assertNotIn("@fixture", page)


class ReleaseReferenceTests(unittest.TestCase):
    def test_generated_page_renders_the_release_schema_and_links(self):
        with tempfile.TemporaryDirectory() as directory:
            result = subprocess.run(
                ["hugo", "--source", str(ROOT), "--destination", directory, "--panicOnWarning"],
                capture_output=True, text=True,
            )
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
            page = (
                Path(directory)
                / "docs/configurations/crd/kafkaclusters.kafka.banzaicloud.io/index.html"
            ).read_text()
            self.assertTrue(
                'id="v1beta1-.spec.brokerConfigGroups.*.nodePortNodeAddressType"' in page,
                "The generated page did not render the released map-value schema.",
            )
            version = tomllib.loads((ROOT / "config/_default/config.toml").read_text())["params"]["version"]
            self.assertIn(f"v1beta1@{version}", page)
            self.assertNotIn("{{&lt; crd-schema", page)
            self.assertRegex(page, r'<script defer src="[^"]*/js/crd-schema[^"]*\.js"')


if __name__ == "__main__":
    unittest.main()
