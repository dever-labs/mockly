# Releasing mockly-packs.dever.dk

How a Mockly release reaches the public pack registry that dever-labs runs at
`https://mockly-packs.dever.dk`, how to verify what was released, how to roll
it back, and what the security workflows around it do.

This page is for maintainers of `dever-labs/mockly`. If you run your own
registry, [Deployment](deployment.md) is the page you want; the only part that
concerns you here is [Verify a release](#verify-a-release).

The registry is the [`mockly-registry` Helm chart](deployment.md#kubernetes-the-helm-chart)
running the ordinary Mockly image. It is deployed by GitOps: the cluster
follows the `dever-labs/homelab` repository (private), and **no workflow in
this repository talks to the cluster**. A release ends in a pull request
there; a person merging it is what changes production. There is no staging
environment.

## How a release flows

```
feat:/fix: commits on main
   │  release-please.yml keeps a release PR up to date
   ▼
release PR merged ──► tag vX.Y.Z + GitHub release
   │  ci.yml (on the release): tests, then job "publish-release"
   ▼
goreleaser: binaries, packages, and the image ghcr.io/dever-labs/mockly:X.Y.Z
   │  last step: gh workflow run deploy.yml --ref vX.Y.Z
   ▼
deploy.yml (on the tag): sign + attest the image, push + sign the chart,
                         open or update the prod PR in dever-labs/homelab
   │  a person reviews and merges that PR
   ▼
Flux rolls prod: https://mockly-packs.dever.dk
```

| Step | Workflow | What happens |
|---|---|---|
| 1 | `release-please.yml` (push to `main`) | Maintains the release PR: version bumps (including `version` in the chart's `Chart.yaml`) and the changelog. Merging it creates the tag `vX.Y.Z` and the GitHub release. |
| 2 | `ci.yml` (release created) | Runs the tests, the build and the e2e tests, then `publish-release`: goreleaser publishes the release assets and pushes the image as `ghcr.io/dever-labs/mockly:X.Y.Z`, `:vX.Y.Z` and `:latest`. Its last step starts `deploy.yml` **on the tag**. |
| 3 | `deploy.yml` (dispatched on `vX.Y.Z`) | See below. |
| 4 | — (in `dever-labs/homelab`) | A person merges the prod PR; Flux applies it. |

`deploy.yml` is started on the tag rather than called from `ci.yml` because
of what the signatures must say: a keyless signature records the workflow and
ref that made it, and production only trusts
`…/.github/workflows/deploy.yml@refs/tags/vX.Y.Z`.

### What `deploy.yml` does

| Job | What it does |
|---|---|
| `version` | Takes the version from the tag. A real run must be on a `vX.Y.Z` tag; on a branch only a dry run is possible. |
| `validate` | `helm lint --strict` with every values file in the chart's `ci/` directory, and the *chart contract*: with `image.tag` unset, the chart must run `ghcr.io/dever-labs/mockly:<appVersion>`. |
| `sign-image` | Resolves the digest of `ghcr.io/dever-labs/mockly:X.Y.Z` and, with keyless cosign: signs it, attests a CycloneDX SBOM, and attests build provenance (a minimal SLSA v0.2 predicate naming the tag, the commit and the `ci.yml` run that built it). |
| `push-chart` | Packages the chart with `version` and `appVersion` both set to `X.Y.Z`, pushes it to `oci://ghcr.io/dever-labs/charts`, and signs it. |
| `prod-pr` | Opens — or rewrites — the **one standing pull request** in `dever-labs/homelab` (branch `deploy/mockly-prod`). It changes two lines of the prod HelmRelease, the chart version and the image tag, both marked `# updated by CI`. The PR body carries the release notes of every version between what prod runs and this one. |
| `dast` | A [ZAP baseline scan](#dast-dastyml) of prod. Report-only. |

So a chart `X.Y.Z` always runs the image `X.Y.Z`, and both are signed by the
same run.

Things to know:

- **Nothing is deployed until the homelab PR is merged.** Until then prod
  keeps running the previous release, and each new release rewrites the same
  PR. Skipping a release is just not merging until the next one.
- **The run is repeatable.** To redo a release, run `deploy.yml` by hand on
  the tag with "dry run" off; every step can be repeated safely. To redo the
  image and assets as well, run `ci.yml` by hand with the tag and the
  `release-assets` target — it ends by starting `deploy.yml` again.
- **Dry run.** Actions → Deploy → Run workflow, with "dry run" on (the
  default): lints the chart, checks the contract and renders it as the
  release would. It signs and pushes nothing and opens no PR.
- The workflow reaches the homelab repository with a short-lived GitHub App
  token obtained through OIDC; no long-lived credential for it is stored in
  this repository.

## Verify a release

Signatures are keyless (Sigstore): there is no public key to distribute. A
signature is valid if it was made by the expected **workflow identity** — for
release `X.Y.Z`:

```
https://github.com/dever-labs/mockly/.github/workflows/deploy.yml@refs/tags/vX.Y.Z
```

issued by `https://token.actions.githubusercontent.com`.

Verify the image and the chart with [cosign](https://docs.sigstore.dev/cosign/system_config/installation/)
(here for `0.18.0`; note the escaped dots in the regular expression):

```sh
VERSION=0.18.0
IDENTITY="^https://github\.com/dever-labs/mockly/\.github/workflows/deploy\.yml@refs/tags/v${VERSION//./\\.}$"

# The image
cosign verify "ghcr.io/dever-labs/mockly:${VERSION}" \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  --certificate-identity-regexp "${IDENTITY}"

# The Helm chart
cosign verify "ghcr.io/dever-labs/charts/mockly-registry:${VERSION}" \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  --certificate-identity-regexp "${IDENTITY}"
```

These are the same two checks, with the same identity expression, that
`rollback.yml` runs before it will roll back to a version.

To accept any release rather than one specific version, loosen only the tag
part:

```sh
--certificate-identity-regexp '^https://github\.com/dever-labs/mockly/\.github/workflows/deploy\.yml@refs/tags/v[0-9]+\.[0-9]+\.[0-9]+$'
```

Keep the expression anchored (`^…$`) and the dots escaped; an unanchored
pattern also matches a look-alike repository or a branch.

The attestations are verified the same way, by predicate type:

```sh
# SBOM (CycloneDX)
cosign verify-attestation "ghcr.io/dever-labs/mockly:${VERSION}" --type cyclonedx \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  --certificate-identity-regexp "${IDENTITY}"

# Build provenance (SLSA v0.2)
cosign verify-attestation "ghcr.io/dever-labs/mockly:${VERSION}" --type slsaprovenance \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  --certificate-identity-regexp "${IDENTITY}"
```

Notes:

- The signature is attached to the image **digest**. `deploy.yml` signs the
  digest behind `:X.Y.Z`; `:vX.Y.Z` normally points at the same digest and
  then verifies too. `:latest` moves.
- Only releases made by this flow are signed. Images from before `deploy.yml`
  existed (v0.17.0 and earlier) have no signature.
- The provenance says where and from what the image was built; it does not
  claim a hermetic or reproducible build.
- Production enforces the same identity twice: at the homelab pull request,
  and at admission in the cluster.

Signatures cover the **registry software**. They say nothing about the packs
stored in a registry — for those, see
[Trust on first use, then the lockfile](index.md#trust-on-first-use-then-the-lockfile).

## Roll back

Production is pinned by the two `# updated by CI` lines. Rolling back means
setting them to an earlier version — again through a pull request that a
person merges.

**Actions → Rollback → Run workflow**, on `main`, with the version to return
to (without `v`, e.g. `0.18.0`).

`rollback.yml` then:

1. checks that it runs from `main`, that the version looks like `X.Y.Z`, and
   that release `vX.Y.Z` exists;
2. verifies with cosign that the chart **and** the image of that version are
   signed by that version's `deploy.yml` run — the same proof a release needs;
3. opens or updates a pull request in `dever-labs/homelab` from the branch
   `rollback/mockly-prod` that sets both lines to that version. The link is in
   the run summary.

Merge it, and Flux rolls prod back on its next reconciliation.

What to keep in mind:

- **Only a version this flow released can be rolled back to** — its chart and
  image must exist and be signed.
- **The data volume is not touched.** Packs published since the bad release
  stay published. A release that changed the storage layout may need a
  [restore](index.md#back-up-and-restore) as well.
- **The standing release PR is still there.** The next release rewrites
  `deploy/mockly-prod` as usual. Do not merge it until that release contains
  the fix.
- A rollback uses its own branch because the gate on the homelab side only
  accepts a *newer* version on `deploy/*` branches.
- Release and rollback runs share one concurrency group, so they never
  overlap.
- If GitHub Actions or the token service is down, the same two-line change
  can be made by hand in the homelab repository.

A registry rollback changes the server only. Clients are unaffected as long
as it serves the same packs: what they verify is pack digests, not the
registry's version.

Rolling *forward* is usually the better fix when it is quick: a `fix:` commit,
the release PR, merge, and the prod PR.

## Security workflows

Two workflows scan the code and the running site. Some of their gates fail
the check; others only report. Findings go to the **job summary and to report
artifacts**, not to the repository's Security tab.

### `security.yml`

Runs on every pull request and every push to `main`. It calls
`reusable-scan.yml`, a copy of the dever-labs shared scanning workflow.

| Job | Tool | Scans | Gate |
|---|---|---|---|
| Secrets | gitleaks | The commits of the push or pull request (not the whole history) | **Blocking** |
| Config + Helm | Trivy config; `helm lint`, `helm template` and kubeconform | The Dockerfiles and the Helm chart, HIGH and CRITICAL findings | **Blocking** |
| SAST | Semgrep (`p/default`) | The source tree; ERROR-severity findings | Report-only |
| SCA | Trivy fs | Dependencies, HIGH and CRITICAL advisories | Report-only |
| SCA | OSV-Scanner | Dependencies (overlaps Trivy) | Report-only |
| Image | Trivy image | The image built from `Dockerfile` (built, not pushed); HIGH and CRITICAL with a fix available | Report-only |
| SBOM | Syft | A CycloneDX SBOM of the repository, uploaded as an artifact | Informational |

The three report-only gates (`sast-blocking`, `sca-blocking`,
`image-blocking` in `security.yml`) are off until their existing findings are
cleared; the baseline is recorded in a comment in that file. A report-only job
still shows its failing step and lists the findings — it just does not fail
the check. Flip each input to `true` once its baseline is clean.

`ci.yml` additionally runs the chart's own checks (`scripts/helm-check.sh`,
also `make helm-check`) as a job of its own on every pull request.

### DAST: `dast.yml`

An [OWASP ZAP](https://www.zaproxy.org/) **baseline** scan of the running
registry: it spiders the site for a couple of minutes and checks the responses
passively — headers, cookies, CORS, information leaks. It sends no attack
traffic, so it is safe to run against production.

- **Target:** the prod URL in `.zap/targets.json`. There is no staging
  environment to scan first.
- **Rules:** `.zap/rules.tsv`. Rules marked `FAIL` fail the job; every other
  finding is a warning in the summary and the uploaded report.
- **After a release** it runs from `deploy.yml` with `non-blocking` set: the
  result is reported but **never fails the release run**. At that point prod
  still runs the previous release (the prod PR is not merged yet), so this is
  a regular check of the live site, not a gate on the new release.
- **By hand:** Actions → DAST → Run workflow, against prod or any `https` URL.
  Run this way it is blocking unless `non-blocking` is ticked.

The rule list was inherited from another dever-labs service and is not yet
tuned to the registry; until it is, treat `FAIL` results as items to triage
(fix the response header, or downgrade the rule with a reason), not as proof
of a vulnerability.

### Summary of gates

| Gate | Where | Blocks |
|---|---|---|
| Tests, build, e2e | `ci.yml` | The pull request check, and `publish-release` on a release |
| Chart checks (`helm-check.sh`) | `ci.yml` | The pull request check |
| Secrets, config + Helm scans | `security.yml` | The pull request check |
| SAST, dependency and image scans | `security.yml` | Nothing yet (report-only) |
| Chart lint and contract | `deploy.yml` | Signing, chart push and the prod PR |
| Signature identity | homelab PR gate, cluster admission, `rollback.yml` | Deploying an unsigned or wrongly signed image or chart |
| Human review | the homelab PR | Production |
| ZAP baseline after release | `deploy.yml` → `dast.yml` | Nothing (report-only) |
