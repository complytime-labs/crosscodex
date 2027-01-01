# Releasing

How a crosscodex release is made, and what to do when it goes wrong. The workflow is `.github/workflows/release.yml`; this page is its procedure. What users get from a release is in the [README](../../README.md#1-get-the-binaries) and the [deployment guide](../../deploy/README.md#run-a-published-release).

## What a tag does

Pushing a tag `v*` starts the Release workflow, in three stages that run in order:

1. **`binaries`.** Builds, lints, runs `task dev:vulncheck` and the unit tests, then `task dev:build:release` (static `crosscodex` and `crosscodexd` for `linux` and `darwin` on `amd64` and `arm64`, named `<binary>-<os>-<arch>`, with `checksums.txt`; the tag is the version in the binaries). It attests the binaries (SLSA build provenance, by the digests in `checksums.txt`) and creates a **draft** release holding the binaries, the checksums and generated notes. A draft is visible to maintainers only.
2. **`images`.** Builds and pushes `crosscodexd`, `crosscodex-cli`, `crosscodex-db` and `crosscodex-litellm-tls` to `ghcr.io/complytime-labs/<image>:<tag>`, each with a BuildKit SBOM and provenance on the image index and a GitHub build-provenance attestation. `crosscodex-db` is `linux/amd64` only, because its base image, `apache/age`, is published for amd64 alone; the rest are `linux/amd64` and `linux/arm64`. Only the version tag is pushed. There is no `:latest`, so a deployment always names the release it runs.
3. **`publish`.** Runs only when both stages passed, and publishes the draft (`gh release edit --draft=false`).

So a failure leaves, at worst, a draft release and version-tagged images that no published release points to. Nothing a user can see is half-made.

`task dev:build:release` also runs in `ci.yml` on every change, so a platform-specific build break shows up before a tag, not on it. Run it yourself with `RELEASE_VERSION=v0.0.1 task dev:build:release` (output in `bin/release/`); without `RELEASE_VERSION` it uses `git describe`.

## Making a release

Do the steps in this order, because the deploy stack's default ingestion image names a release of the other repository.

1. **Tag crosscodex-ingestion first.** `deploy/compose.ingestion.yaml` defaults to `ghcr.io/complytime-labs/crosscodex-ingestion:<version>`, and `deploy/.env.example` names the same reference, so that image must exist before a crosscodex release points at it. Check that the version in both files is the one you just released. If the ingestion version differs from the one the files name, change both in a commit first.
2. **Confirm the ingestion image is public:** an anonymous `podman pull` of the reference both files name works (see "GHCR visibility" below).
3. **Check that CI passed on that image.** `.github/workflows/ingestion-integration.yml` pulls the release `deploy/compose.ingestion.yaml` names, so it must pass on `main` after that release was published. If it last ran before, start it by hand (`workflow_dispatch`). What the suite expects of an import follows the ingestion version: see [Expectations that follow the ingestion version](../../test/ingestion/testdata/README.md#expectations-that-follow-the-ingestion-version).
4. **Check `main`.** CI is green, including `proto-wire-compat` (`task dev:proto:wire-compat`; see [Compatibility with ingestion](service-runtime.md#compatibility-with-crosscodex-ingestion)), and the "Upgrading" section of the README lists every breaking change since the last release. The README, `deploy/README.md`, `deploy/.env.example`, `deploy/compose.yaml` and the messages in `.taskfiles/deploy.yml` name the release being made in their examples; `git grep` the previous version to find them.
5. **Tag crosscodex** from the commit on `main` you checked, and push the tag. The tag is the only input: the workflow does not read a version from a file.
6. **Watch the run.** When `publish` finishes, the release is public. Verify one binary and one image as a user would ([Verify a release](../../README.md#verify-a-release)).
7. **After the first release only: check that the GHCR packages are public** (see below).

## GHCR visibility

The first push of an image creates its package, and a new package in an organisation can start private, whatever the repository's visibility. A private package cannot be pulled without a login, so `deploy:up` with `CROSSCODEX_IMAGE_PREFIX=ghcr.io/complytime-labs/` would fail for every user. `crosscodex-ingestion` was public from its first push. After the first release, try an anonymous pull of each image (`crosscodexd`, `crosscodex-cli`, `crosscodex-db`, `crosscodex-litellm-tls`). If one is refused, an organisation owner opens the package under the organisation's Packages and sets its visibility to public. Later tags of a package keep its visibility.

## When a run fails

Decide by where it stopped. In every case, never move a published tag, and never edit the contents of a published release: ship a new patch version instead.

| Failed                                                                                 | State left                          | What to do                                                                                                                                                                                                                                                                       |
|----------------------------------------------------------------------------------------|-------------------------------------|----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `binaries`, before "Create draft release" (test, lint, vulnerability or build failure) | No release, no images               | Fix the cause on `main`. Delete the tag (`git push origin :refs/tags/<tag>`) and tag the fixed commit again, or, if the failure was transient (a runner or network fault), use "Re-run failed jobs"                                                                              |
| `binaries`, during "Create draft release"                                              | Possibly a draft with some assets   | Delete the draft (`gh release delete <tag>`; without `--cleanup-tag` the tag stays), then re-run the failed job. `gh release create` refuses a tag that already has a release                                                                                                    |
| `images`, any image                                                                    | A draft release; some images pushed | Fix the cause if it is real. If it was transient, "Re-run failed jobs": `binaries` is not run again, so the draft is not recreated. A re-pushed image replaces the version tag with a new digest and a new attestation; the old digest's attestation stays valid for that digest |
| `publish`                                                                              | A complete draft; all images pushed | "Re-run failed jobs", or publish by hand: `gh release edit <tag> --draft=false`                                                                                                                                                                                                  |
| A defect found after `publish`                                                         | A public release                    | Do not delete it. Fix, then tag the next patch version, and say in the notes that the earlier one is superseded                                                                                                                                                                  |

If a tag must be abandoned before anything was published, delete the draft and its tag (`gh release delete <tag> --cleanup-tag`) and the version-tagged images in GHCR, then start over from step 5. Deleting a tag, a release or an image is destructive and affects shared state: a maintainer does it, and only for a version that was never public.

## Artifacts and how they are checked

| Artifact    | Attestations                                                                                           | Verified with                                                                                         |
|-------------|--------------------------------------------------------------------------------------------------------|-------------------------------------------------------------------------------------------------------|
| Each binary | Sigstore-signed SLSA build provenance, by digest                                                       | `gh attestation verify <file> --repo complytime-labs/crosscodex`                                      |
| Each image  | The same, pushed to the registry; plus BuildKit's SPDX SBOM and max-mode provenance on the image index | `gh attestation verify oci://ghcr.io/complytime-labs/<image>:<tag> --repo complytime-labs/crosscodex` |

The signing identity is the Release workflow; `--repo` pins it to this repository. `gh attestation verify --help` lists the stricter flags (`--signer-workflow`, `--source-ref`).
