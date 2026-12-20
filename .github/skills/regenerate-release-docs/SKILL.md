---
name: regenerate-release-docs
description: Use when regenerating, refreshing, or auditing Koperator gh-pages documentation for a GitHub release, including requests to sync documentation with main.
---

# Regenerate release documentation

Document a **published GitHub release**, not the moving `main` branch. Main can
help find changes, but every published claim must be verified at the selected
release tag. Updating version labels alone does not update the documentation.

## Select and preserve the source

1. Check the current branch, working tree, and applicable repository instructions.
   Preserve unrelated changes. Work on the docs branch, not an operator checkout.
2. Select the requested published release, or discover the latest stable release:

   ```bash
   TAG=$(gh api repos/adobe/koperator/releases/latest --jq .tag_name)
   gh release view "$TAG" --repo adobe/koperator \
     --json tagName,isDraft,isPrerelease
   git fetch origin tag "$TAG"
   git rev-parse "$TAG^{commit}"
   ```

3. Reject draft, prerelease, branch, and unpublished targets. Record the tag and
   commit in the handoff. Read release sources with `git show` or a temporary
   `git archive` snapshot; do not replace the docs worktree with main.
4. Set both `version` and `latest_version` in `config/_default/config.toml` to
   the selected tag. Pin source links, CRDs, samples, and install commands to it.

## Refresh the content

| Evidence at the release tag | Documentation to check |
| --- | --- |
| `api/v1beta1/kafkacluster_types.go`, image build files, `go.mod` | Image defaults and runtime versions |
| `config/kubernetes-versions.env`, CI workflows | Kubernetes policy and tested versions |
| Chart values, CRDs, release samples | Install, upgrade, complete YAML examples |
| Controllers and receiver implementations | KRaft, alert actions, monitoring, Cruise Control safety |

Use the release defaults, not newer image-build plans or unverified image tags.
Check required fields, field names, types, listener indentation, selectors, and
configuration relationships. Distinguish diagnostic alerts from action alerts.
Remove guidance for features absent from the selected release.

## Regenerate CRD references

Follow `.github/workflows/regenerate-crd-docs.yaml` as the local generation
recipe: use its pinned generator binary, configuration, and metadata entries.
Do not use `go install`; the generator module has replace directives.

The generator creates page metadata and a `crd-schema` shortcode. Every released
CRD needs a metadata entry and reference page. Keep the generated repository,
release tag, group, and plural name: Hugo uses them to download the unchanged
YAML from GitHub at build time. Do not commit duplicate schemas to `data/crds`.

Hugo's `layouts/_partials/crd/` templates render properties, array items, map
values, defaults, and constraints. Keep the flat `.property.depth-N` structure
used by `assets/js/crd-schema.js`. Do not hand-edit generated field lists or
add an HTML post-processing step. Builds need network access on a cold cache;
download failures must fail the build rather than publish an empty reference.

## Verify and deliver

```bash
python3 -m unittest discover -s .github/tests -p 'test_*.py'
node .github/tests/test_crd_tree.js
hugo --panicOnWarning
actionlint .github/workflows/ci-docs.yaml .github/workflows/regenerate-crd-docs.yaml
git diff --check
```

Also validate complete example manifests against the release CRDs, compare
rendered field coverage with the raw schemas, and check internal links and
anchors. Check the default first-level spec view, search, nested expand/collapse,
map fields, false defaults, and desktop
and narrow layouts in the browser. In Orca, use the `orca-cli` skill.

Stage the intended docs, templates, workflow, and schema changes together.
When a PR is requested, target `gh-pages` and preserve the repository's PR
template. Report the source release, checks, preview, and any validation not
performed; a docs build is not a live Kubernetes deployment test.
