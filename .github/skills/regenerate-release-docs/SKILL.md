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

## Refresh CRD references

No generator or regeneration commit is needed. Each page under
`content/docs/configurations/crd/` is a thin wrapper that calls the
`crd-schema` shortcode with the CRD's `<plural>.<group>` name. At build time
the shortcode downloads
`<params.source_repository>/raw/refs/tags/<params.version>/config/base/crds/<group>_<plural>.yaml`
and renders the metadata summary, description, version links, source and
doc.crds.dev links, and the full schema from it. Changing `version` refreshes
all of them; do not put release refs, scope, versions, or CRD descriptions in
page front matter, and do not commit copied schemas to `data/crds`.

If the release adds or removes a CRD under `config/base/crds`, add or remove the
matching wrapper page (title, `linkTitle`, stable description, weight, alias,
`## <Kind>` heading, and shortcode call).

Hugo's `layouts/_partials/crd/` templates render properties, array items, map
values, defaults, and constraints. Keep the flat `.property.depth-N` structure
used by `assets/js/crd-schema.js`, which loads on pages that use the shortcode.
Do not hand-edit field lists or add an HTML post-processing step. Builds need
network access on a cold cache; a failed download, including HTTP 404, fails
the build instead of publishing an empty reference.

## Verify and deliver

```bash
.github/scripts/validate-docs-release.sh
python3 -m unittest discover -s .github/tests -p 'test_*.py'
node .github/tests/test_crd_tree.js
hugo --panicOnWarning
actionlint .github/workflows/ci-docs.yaml .github/workflows/publish-docs.yaml
git diff --check
```

Also validate complete example manifests against the release CRDs, compare
rendered field coverage with the raw schemas, and check internal links and
anchors. Check the default first-level spec view, search, nested expand/collapse,
map fields, false defaults, and desktop
and narrow layouts in the browser. In Orca, use the `orca-cli` skill.

The CI and publishing workflows both run `validate-docs-release.sh`, so a
version that is not a published, non-prerelease release fails the build.
Stage the intended docs, templates, and workflow changes together.
When a PR is requested, target `gh-pages` and preserve the repository's PR
template. Report the source release, checks, preview, and any validation not
performed; a docs build is not a live Kubernetes deployment test.
