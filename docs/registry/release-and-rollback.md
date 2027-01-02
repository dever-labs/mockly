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
   │  job "start-deploy": gh workflow run deploy.yml --ref vX.Y.Z
   │                      with the pushed image's digest and this run's id
   ▼
deploy.yml (on the tag): check the tags against that digest, sign + attest it,
                         push + sign the chart, open or update the prod PR in
                         dever-labs/homelab, start the DAST run
   │  a person reviews and merges that PR
   ▼
Flux rolls prod: https://mockly-packs.dever.dk
```

| Step | Workflow | What happens |
|---|---|---|
| 1 | `release-please.yml` (push to `main`) | Maintains the release PR: version bumps (including `version` in the chart's `Chart.yaml`) and the changelog. Merging it creates the tag `vX.Y.Z` and the GitHub release. |
| 2 | `ci.yml` (release created) | Runs the tests, the build, the e2e tests and the chart checks, then `publish-release`: goreleaser publishes the release assets and pushes the image as `ghcr.io/dever-labs/mockly:X.Y.Z`, `:vX.Y.Z` and `:latest`, and the job notes the digest it pushed. The job `start-deploy` then starts `deploy.yml` **on the tag**, passing that digest and the run's id. |
| 3 | `deploy.yml` (dispatched on `vX.Y.Z`) | See below. |
| 4 | — (in `dever-labs/homelab`) | A person merges the prod PR; Flux applies it. |

`deploy.yml` is started on the tag rather than called from `ci.yml` because
of what the signatures must say: a keyless signature records the workflow and
ref that made it, and production only trusts
`…/.github/workflows/deploy.yml@refs/tags/vX.Y.Z`.

`start-deploy` is a job of its own, holding nothing but the permission to
start a workflow: `publish-release` has the release credentials and cannot
start workflows, and if starting the deploy fails, *Re-run failed jobs*
repeats only that job — not goreleaser.

### What `deploy.yml` does

It takes three inputs: `dry_run`, and — required for anything but a dry run —
`image_digest` and `build_run_id`. `ci.yml` supplies both.

| Job | What it does |
|---|---|
| `version` | Takes the version from the tag and checks the inputs' form (`sha256:` + 64 hex digits; digits only). A real run must be on a `vX.Y.Z` tag and must be given both the digest and the run id; on a branch only a dry run is possible. |
| `validate` | `helm lint --strict` with every values file in the chart's `ci/` directory, and the *chart contract*: packaged with an app version and `image.tag` unset, the chart must run `ghcr.io/dever-labs/mockly:<appVersion>`. |
| `sign-image` | Checks that `:X.Y.Z` **and** `:vX.Y.Z` both resolve to exactly `image_digest`, and that `build_run_id` is this tag's `ci.yml` run (below). Either check failing stops the run before anything is signed. Then, with keyless cosign: signs the digest, attests a CycloneDX SBOM, and attests build provenance (a minimal SLSA v0.2 predicate). |
| `push-chart` | Packages the chart with `version` and `appVersion` both set to `X.Y.Z`, pushes it to `oci://ghcr.io/dever-labs/charts` and signs it — once per version (below). |
| `prod-pr` | Opens — or rewrites — the **one standing pull request** in `dever-labs/homelab` (branch `deploy/mockly-prod`). It changes two lines of the prod HelmRelease, the chart version and the image tag, both marked `# updated by CI`. The PR body carries the release notes of every version between what prod runs and this one. Forward only (below). |
| `start-dast` | Starts a [ZAP baseline scan](#dast-dastyml) of prod as a separate run. |

So a chart `X.Y.Z` always runs the image `X.Y.Z`, and both are signed by the
same run.

**The digest comes from the build, not from the tag.** A tag in a registry can
be moved. The job that pushed the image records which digest it pushed;
`deploy.yml` signs that digest and refuses to run if either release tag points
anywhere else.

**The build run is checked too.** `build_run_id` ends up in a signed
attestation, so `deploy.yml` asks GitHub about it first: it must be a run of
this repository's `ci.yml` whose job *Publish release assets* succeeded, and
it must belong to this tag — started by the release (its commit is the tag's),
or started by hand to re-publish the tag, on the tag itself or on `main`. The
provenance names the builder as `ci.yml` at the ref that run really had
(`…/ci.yml@refs/heads/main` for a re-publish from `main`), with the workflow's
commit as `configSource` and the tag's commit as the source in `materials`.

**A chart version is pushed once.** Two runs do not package the same bytes
(the archive carries file times, the pushed manifest its creation time), so
pushing `X.Y.Z` a second time would put a different digest under a version
that is already signed and perhaps deployed. A repeated run
looks in the registry first: a chart that is there and signed by this release
is left alone; one that is there but unsigned (an earlier run died between
push and sign) is compared file by file with the chart at the tag and, if
identical, that existing digest is signed. If it differs, the run fails and
nothing is signed or replaced.

**The prod PR only moves forward.** The job leaves the PR alone, and succeeds
with a notice, when `X.Y.Z` is not newer than the version on the homelab's
`main`, or when an open prod PR already proposes a newer version. A run for an
older release therefore never overwrites the real release PR with one the
homelab's gate would reject.

Things to know:

- **Nothing is deployed until the homelab PR is merged.** Until then prod
  keeps running the previous release, and each new release rewrites the same
  PR. Skipping a release is just not merging until the next one.
- **Redoing a release.** Run `deploy.yml` by hand on the tag with "dry run"
  off, and give it `image_digest` and `build_run_id`; both are in the summary
  of the `ci.yml` run that published the tag (job *Publish release assets*).
  The image's digest is signed and attested again — that adds signatures next
  to the existing ones and changes nothing else; the chart is not pushed
  again; the prod PR is rewritten only if it would move forward. To redo the
  image and assets as well, run `ci.yml` by hand with the tag and the
  `release-assets` target — goreleaser then pushes a new image under the same
  tags, and `start-deploy` starts `deploy.yml` with the new digest.
- **Dry run.** Actions → Deploy → Run workflow, with "dry run" on (the
  default): lints the chart, checks the contract and renders it as the
  release would. On a tag it also prints what `:X.Y.Z` and `:vX.Y.Z` resolve
  to, and fails if `image_digest` was given and they are not it. It signs and
  pushes nothing and opens no PR.
- **The scan does not hold the release up.** The run ends when the prod PR is
  open; the DAST scan is a run of its own (Actions → DAST).
- The workflow reaches the homelab repository with a short-lived GitHub App
  token obtained through OIDC; no long-lived credential for it is stored in
  this repository.

### First release

The homelab side is set up in two pull requests, in this order:

1. **The OpenBao role `cd-mockly`** (`clusters/minas-tirith/configs/openbao/auth/jwt-role.cd-mockly.json`
   in `dever-labs/homelab`), merged and applied before anything is released.
   `deploy.yml` logs in with it on every real run, before it can even tell
   whether prod exists yet.
2. **A Mockly release.** `deploy.yml` signs and publishes the image and the
   chart. The prod PR step finds that prod is not onboarded and skips with a
   notice; the DAST run is not started.
3. **The onboarding PR** in `dever-labs/homelab`, pinned to that released
   version. Its merge is what first deploys the registry.

From the next release on, every release opens or rewrites the prod PR.

### If the OpenBao login fails

The `prod-pr` job fails with *OpenBao login failed (role cd-mockly)*. By then
the image and the chart are already signed and published; only the pull
request is missing. The usual cause on a first release is that the role does
not exist yet (step 1 above): merge the role PR in `dever-labs/homelab`, check
that its `openbao-configure` job ran, then re-run the failed job. Nothing is
signed or pushed twice by the re-run. If the role exists, the login step's log
says which claim was refused (the workflow file and the ref must be
`deploy.yml` on `main` or a `v*` tag).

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

- The signature is attached to the image **digest**: the one goreleaser
  pushed. `deploy.yml` signs it only after checking that `:X.Y.Z` and
  `:vX.Y.Z` both point at it, so both verify. `:latest` moves.
- Only releases made by this flow are signed. Images from before `deploy.yml`
  existed (v0.17.0 and earlier) have no signature.
- The provenance says where and from what the image was built — the
  `ci.yml` run, checked against GitHub, at the ref it ran on — and does not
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
- A rollback does not wait for a release run. Release runs queue in one
  concurrency group and rollbacks in another; they write different branches
  (`deploy/mockly-prod`, `rollback/mockly-prod`), so they cannot collide.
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
`reusable-scan.yml`, a copy of the dever-labs shared scanning workflow, and
adds one job of its own.

| Job | Tool | Scans | Gate |
|---|---|---|---|
| Secrets | gitleaks | The commits of the push or pull request (not the whole history) | **Blocking** |
| Config + Helm | Trivy config; `helm lint`, `helm template` and kubeconform | The Dockerfiles, and the Helm chart with `ci/default-values.yaml`; HIGH and CRITICAL findings | **Blocking** |
| Config (rendered Helm chart) | Trivy config | The chart rendered with each values file in its `ci/` directory; HIGH and CRITICAL findings | **Blocking** |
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

The second chart job exists because the chart refuses to render without an
image version, and Trivy's own Helm scan — which uses the chart's defaults —
then skips the chart instead of failing.

A change that touches only documentation (Markdown, `docs/`, `mkdocs.yml`)
still runs the secrets, SAST and dependency scans, but skips the image build
and scan, both config jobs and the SBOM: those cannot be affected by it.

`ci.yml` additionally runs the chart's own checks (`scripts/helm-check.sh`,
also `make helm-check`) as a job of its own on every pull request, and
`publish-release` waits for it: a release is not published with a chart that
fails them. The script also loads the `registry.yaml` each `ci/` values file
renders with the server's config loader. `helm-kind.yml` installs the chart
into a kind cluster with the image built from the checkout and runs
`helm test`, on pull requests that touch the chart, the image or the registry,
on `main` and weekly; it is not a required check. Helm is pinned in `ci.yml` and `deploy.yml` (`HELM_VERSION`) to
the version the homelab's Flux helm-controller is built with.

### DAST: `dast.yml`

An [OWASP ZAP](https://www.zaproxy.org/) **baseline** scan of the running
registry: it spiders the site for a couple of minutes and checks the responses
passively — headers, cookies, CORS, information leaks. It sends no attack
traffic, so it is safe to run against production.

- **Target:** the prod URL in `.zap/targets.json`. There is no staging
  environment to scan first.
- **Rules:** `.zap/rules.tsv`. Rules marked `FAIL` fail the job; every other
  finding is a warning in the summary and the uploaded report.
- **After a release** `deploy.yml` starts it as a separate run with
  `non-blocking` set. It is not part of the release run: it neither delays
  nor fails it, and its findings are reported as warnings on a green run. At
  that point prod still runs the previous release (the prod PR is not merged
  yet), so this is a regular check of the live site, not a gate on the new
  release. It is not started until prod exists in the homelab.
- **By hand:** Actions → DAST → Run workflow, against prod or any `https` URL.
  Run this way it is blocking unless `non-blocking` is ticked.

The rule list was inherited from another dever-labs service, an HTML
application. The rules about how a browser renders a page — a missing
Content-Security-Policy, anti-clickjacking header or Permissions-Policy — are
set to `IGNORE` there with the reason: the registry serves JSON and pack
archives, never a page. The remaining `FAIL` rules are not yet tuned against
the running registry; until they are, treat a `FAIL` as an item to triage (fix
the response header, or downgrade the rule with a reason), not as proof of a
vulnerability.

### Summary of gates

| Gate | Where | Blocks |
|---|---|---|
| Tests, build, e2e | `ci.yml` | The pull request check, and `publish-release` on a release |
| Chart checks (`helm-check.sh`) | `ci.yml` | The pull request check, and `publish-release` on a release |
| Secrets, config + Helm scans | `security.yml` | The pull request check |
| SAST, dependency and image scans | `security.yml` | Nothing yet (report-only) |
| Chart lint and contract | `deploy.yml` | Signing, chart push and the prod PR |
| Release tags are the pushed digest; build run is this tag's | `deploy.yml` | Signing, chart push and the prod PR |
| Forward only | `deploy.yml` (`prod-pr`), homelab PR gate | Replacing the prod PR with an older release |
| Signature identity | homelab PR gate, cluster admission, `rollback.yml` | Deploying an unsigned or wrongly signed image or chart |
| Human review | the homelab PR | Production |
| ZAP baseline after release | `dast.yml`, started by `deploy.yml` | Nothing (report-only) |
