# Contributing to CrossCodex

## Prerequisites

- **Go**, the version in the `go` line of [go.mod](go.mod)
- **Task** ([taskfile.dev](https://taskfile.dev)) - build automation; use `task` for every build, test and lint command, not raw `go build` or `go test`
- **Podman or Docker**, with Compose - required for integration tests
- Optional, by suite: **Venom**, **psql**, **pg_isready** and **jq** for the e2e and tooling suites, and **Git LFS** for `task test:integration:ingestion`. The README lists which task needs which.

Protobuf tooling needs no install: `task generate` runs `buf` with `go tool buf`.

## Getting Started

1. Fork the repository and clone your fork:
   ```bash
   git clone git@github.com:<your-user>/crosscodex.git
   cd crosscodex
   ```

2. Install dependencies:
   ```bash
   task dev:deps
   ```

## Development Workflow

1. Open an issue first for large features or architectural changes.
2. Create a branch from `main` named `feature/<issue-number>-<short-description>`:

   ```bash
   git checkout -b feature/123-short-description main
   ```

   Worktrees go in `.worktrees/` (gitignored).
3. Write tests first (TDD): test, see it fail, implement, see it pass.
4. Run the quality gates before submitting:

   ```bash
   task check
   ```

   `task check` runs `task lint`, then the unit tests (`task test`, an alias of `task test:unit`), then `task test:race` (the unit tests of the concurrency-heavy packages under the race detector), one after another.

## Commit Messages

Use imperative mood, max 72 characters for the subject line.

```
feat(config): add profile selection
fix(db): close idle connections on shutdown
test(natsbus): add TLS integration coverage
docs(readme): update build instructions
```

## Pull Requests

- Reference the related issue (e.g., "Closes #123").
- Describe **what** changed and **why**.
- Keep PRs focused -- one logical change per PR.
- All CI checks must pass before review.

## Testing

[AGENTS.md](AGENTS.md) is the full rulebook for code, tests and design, and applies to contributors as much as to coding agents. This is the short version.

- **Framework:** Ginkgo v2 and Gomega only. Do not write table-driven loops or plain `testing` tests; parameterise with `DescribeTable` and `Entry`. Standard `testing` appears only in suite bootstraps, `export_test.go` bridge files and fuzz tests.
- **File names:** `*_bdd_test.go` for specs, `*_property_test.go` for property-based specs (`pgregory.net/rapid`), `*_fuzz_test.go` for fuzz targets, `export_test.go` for bridges.
- **Required tests:**
  - Unit tests for every change: `task test:unit`.
  - Property tests for every `pkg/` package: `task test:property`.
  - Concurrency-sensitive code also passes `task test:race`.
  - Integration tests for infrastructure changes: `task test:integration:<name>` (see `task --list`).
  - Negative tests for every safety mechanism: it returns an error, the message says what to do, and the data is unchanged.
- **Proto contract with crosscodex-ingestion:** crosscodex and [crosscodex-ingestion](https://github.com/complytime-labs/crosscodex-ingestion) each keep their own copy of `api/proto/crosscodex/v1/common.proto` and `ingestion.proto`. The copies must stay wire-compatible, not identical, and the repositories release independently. After changing either file, run `task dev:proto:wire-compat` (needs network; CI runs it as `proto-wire-compat`). It compares both copies with `buf breaking` in each direction and catches a changed field type or cardinality, a changed RPC signature, and an RPC crosscodex calls that ingestion lacks. It does not distinguish an enum value rename from a reuse of its number, so review enum edits yourself. By default it checks ingestion's `main` branch; `INGESTION_PROTO=<buf input>` points it at a tag or a local checkout. See [Compatibility with crosscodex-ingestion](docs/dev/service-runtime.md#compatibility-with-crosscodex-ingestion).
- **Test doubles:** use the shared fakes (`pkg/graphdb/memdriver`, `pkg/db/dbtest`, `pkg/natsbus/natsbustest` and the others AGENTS.md lists) instead of writing a new one.
- **Fuzzing is for humans, not for routine runs.** `task test:fuzz` runs a worker per CPU core and saturates the machine, so run it deliberately, with `PKGS` and `FUZZ_TIME` narrowing it. A change that needs fuzzing should say which targets to run. CI fuzzes only in the nightly workflow.
- **Fixtures:** never commit test fixtures that contain credentials or secrets.

## Releases

Maintainers release by pushing a `v*` tag; the procedure, its order across the two repositories and the recovery steps are in [docs/dev/releasing.md](docs/dev/releasing.md). `task dev:build:release` cross-compiles the release binaries (`crosscodex` and `crosscodexd` for linux and darwin on amd64 and arm64) into `bin/release/` with a `checksums.txt`; `RELEASE_VERSION=<tag>` names the version, and `PLATFORMS` narrows the list. CI runs it on every change, so run it yourself after touching build flags, `cmd/` entry points or anything platform-specific.

## Dependency Updates

- **GitHub Actions** are updated by Dependabot.
- **Go modules** are updated by the `Go dependency updates` workflow (`.github/workflows/deps-update.yml`), weekly or on demand from the Actions tab. Dependabot cannot do it: resolving `go.mod` needs the generated protobuf packages, which are not committed.
  - The workflow runs `task dev:deps:update` and keeps one pull request open from the `deps/go-modules` branch. It rebuilds that branch from `main` on every run, so do not push to it.
  - It starts `CI` on the branch itself, because a pull request opened with the workflow token does not start workflows. Close and reopen the pull request to run the others.
  - It needs the repository setting **Settings > Actions > General > Allow GitHub Actions to create and approve pull requests**.
- To update by hand, run `task dev:deps:update` on a branch.

## Code Style

- Follow existing patterns in the codebase. Read surrounding code before editing.
- Run `task lint` and fix any issues before submitting.
- Do not introduce new linters or formatters without discussion.

## License

By contributing, you agree that your contributions will be licensed under the [Apache License 2.0](LICENSE).
