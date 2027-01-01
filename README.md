# CrossCodex

A Go-first, multi-service compliance mapping platform that compares compliance standards, maps relationships between requirements, and stores the complete graph with full traceability.

CrossCodex delivers composable microservices, provider-agnostic LLM integration, and multi-tenant security with defense-in-depth.

The premise: a person mapping two standards by hand gets a large share of it wrong or misses it, and no two people agree fully. CrossCodex aims to do that first pass at least as well as a careful person does, on models a team can run itself, and to prove it with a recorded measurement on every release. [Goals](#goals) gives the bars and the evidence behind them.

______________________________________________________________________

> LLM WARNING: This project was written with LLM (AI) assistance.

______________________________________________________________________

## Contents

- [Status](#status)
- [Goals](#goals)
- [Quick Start](#quick-start): [prerequisites](#prerequisites), [install](#1-get-the-binaries), [local stack](#2-start-the-local-stack), [import](#5-import-a-compliance-catalog), [analysis](#7-start-an-analysis), [results](#8-read-a-jobs-mappings), [crosswalks](#9-sharing-crosswalks), [embedded mode](#embedded-mode-no-daemon)
- [Upgrading](#upgrading)
- [Architecture](#architecture) and [Deployment Modes](#deployment-modes)
- [Configuration](#configuration): [resolution order](#configuration-resolution-order), [examples](#key-configuration-examples), [environment variables](#environment-variables)
- [Development](#development): [build and test](#build-commands), [crosswalk evaluation](#evaluating-crosswalk-quality)
- [Security & Compliance](#security--compliance): [TLS](#transport-security-tls), [roles](#roles-and-job-access), [unimplemented API methods](#unimplemented-api-methods)
- [Storage Architecture](#storage-architecture) and [Observability](#observability)
- [Retention, Review and Administration](#retention-review-and-administration)
- [Uninstall](#uninstall)
- [Documentation index](docs/README.md), [deployment guide](deploy/README.md), [contributing](CONTRIBUTING.md)

## Status

v0.0.2 is the current release. It fixes defects found in v0.0.1, some of which can lose data or leave a connection unprotected; every deployment should upgrade (see [Upgrading](#upgrading)). CrossCodex is pre-1.0: the CLI flags and output, the configuration keys, the Connect/gRPC API and the database schema may change in any release, and each breaking change is listed under [Upgrading](#upgrading).

What works today:

- Import OSCAL catalogs. With the separate [ingestion service](#document-ingestion), import PDF, HTML and DOCX documents too.
- Run an analysis that maps one catalog's controls onto another's (classification, embeddings, candidate pairing, `relationship` and `requires` panels, critique) through an LLM gateway, then read, export and review the mappings (JSON, CSV, OSCAL mapping collection, crosswalk tables, votes, determinations, edge cleaning).
- Run a single-host stack with mutual TLS on Podman or Docker Compose (`task deploy:local` to try it offline, `task deploy:up` for the production layout), with retention, legal holds, backups, multi-tenant isolation and signed attestations.

What is not supported yet:

- Analysis does not run in the embedded (single-process) mode; it needs the `crosscodexd` daemon.
- Multi-host deployment is not supported or tested ([Deployment Modes](#deployment-modes)).
- Some API methods exist in the protobuf definitions but return `Unimplemented` ([Unimplemented API methods](#unimplemented-api-methods)).

Mappings are LLM output. Treat them as proposals for a human reviewer, not as compliance findings. To check how well your own models do, see [Checking your results](docs/validating-results.md).

## Goals

CrossCodex exists so that people review crosswalks instead of writing them. The aim is to remove about 90% of the manual mapping work: the pipeline proposes the mappings, says which ones it is sure of, and points a reviewer at the rest.

The core premise is that a single human pass is the baseline to beat, and that beating it has to be shown, not asserted. Individual runs vary because the pipeline is built on language models; the claim is made about measured scores on fixed catalog pairs, which either meet the bar or do not.

The work is measured against three targets, on at least three catalog pairs, one of them never used for tuning:

| Target | Goal | v0.0.1 |
| --- | --- | --- |
| Accepted mappings that are correct | at least 80% | 88% to 100% |
| Real mappings that are found and accepted | at least 80% | about a third to three-quarters |
| Models | open-weight models on hardware a team can own, with no catalog text leaving it | met by the default panel and critic |

Why 80%: published measurements of people doing comparable matching work in one pass range from below 60% to above 95%, depending on how tightly the task is defined. We found no study that measures experts mapping security controls directly, so the evidence is from neighbouring work:

| Task | What one human pass achieved | Source |
| --- | --- | --- |
| Managed first-level legal document review, scored against a subject-matter expert | 64% recall, 39% precision; the same expert re-coding their own work later overlapped 0.60 to 0.81 with themselves | [1], 2026 |
| Blinded re-curation of expert-built crosswalks between cell type vocabularies | 65% to 97% initial agreement across eight crosswalks | [2], 2026 |
| Two annotators validating requirement trace links with written industrial guidelines | Cohen's kappa 0.96 before resolving disagreements | [3], 2025 |
| Analysts vetting candidate requirement trace links | about 75% recall, under 60% precision | [4], 2012 |
| Exhaustive manual legal document review | 59% recall, 32% precision on average; one assessor scored against another tops out near 65% on both | [5], 2011 |

On this project's own evaluation pairs, two independent judges agreed on whether a pair is related at all for 68% to 93% of rows, depending on the catalog pair.

Two things follow. 80% sits inside the range people reach, toward the upper end for loosely defined tasks, so it is a demanding bar for a single automated pass and not a trivial one. And people are not consistent either: agreement is highest where the task comes with precise written guidelines ([3]) and lowest where the judgement is left open ([1], [5]), which is why the relationship type definitions matter as much as the models.

1. G. V. Cormack, M. R. Grossman and J. Pickens, "Comparing GenAI to Machine Learning and Manual Review for eDiscovery", 2026. <https://arxiv.org/abs/2610.16925>
2. N. Vasilevsky et al., "Compiling, Validating, and Using Human Reference Atlas Cell Type Annotation Crosswalks", 2026. <https://arxiv.org/abs/2611.05888>
3. F. Niu, R. Pan, L. C. Briand and H. Hu, "TVR: Automotive System Requirement Traceability Validation and Recovery Through Retrieval-Augmented Generation", 2025. <https://arxiv.org/abs/2504.15427>
4. W.-K. Kong, J. H. Hayes, A. Dekhtyar and O. Dekhtyar, "Process Improvement for Traceability: A Study of Human Fallibility", IEEE RE 2012. <http://selab.netlab.uky.edu/homepage/publications/re2012-fallibility.pdf>
5. M. R. Grossman and G. V. Cormack, "Technology-Assisted Review in E-Discovery Can Be More Effective and More Efficient Than Exhaustive Manual Review", Richmond Journal of Law and Technology 17(3), 2011. <https://jolt.richmond.edu/jolt-archive/v17i3/article11.pdf>

How the project holds itself to this:

- Every release records its scores for the targets above, on the same catalog pairs, under [`test/eval/crosswalk/results/`](test/eval/crosswalk/results/). The v0.0.1 column is the starting line. v0.0.2 does not change the analysis, so the v0.0.1 scores apply to it.
- A change to the analysis defaults (prompts, models, stages, thresholds) is adopted on measurement: it has to hold every bar already met and should move one that is not.
- The bars only go up. Once a release clears 80% on a target, the next goal for that target is set above it.
- The human figures are evidence, not a fixed number. When better measurements of people mapping controls appear, the table and the bars are updated to match.

So the bars are a floor for a single run, not a ceiling. We expect further passes and more capable models to raise the figures, and will report it when measured.

A mapping counts here when evidence for the target requirement counts toward the source requirement (`EQUIVALENT`, `SUPERSET_OF`, `SUBSET_OF`, `CONTRIBUTES_TO`). Requirements that belong together without one covering the other (`COMPLEMENTS`) are a separate, weaker signal.

So v0.0.1 is a reviewer's first pass: what it accepts is reliable, but it does not yet find everything, and a person still has to look for the rest. Closing that gap is tracked in [#341](https://github.com/complytime-labs/crosscodex/issues/341) and [#342](https://github.com/complytime-labs/crosscodex/issues/342).

Results are not identical from run to run. The pipeline is built on language models, so two runs over the same catalogs can accept slightly different rows, and scores move by a few points. Every result records the inputs, prompts and models that produced it; treat the output as suggestions to review, not as a deterministic answer. The v0.0.1 figures come from three catalog pairs judged by two independent models, counting only rows both agree on, and are recorded in [the 2026-12-20 results](test/eval/crosswalk/results/2026-12-20-typed-judges-and-held-out-pair.md). The second figure is a share of the mappings the pipeline proposed, so it overstates the share of all real mappings found. [Evaluating crosswalk quality](#evaluating-crosswalk-quality) describes the harness.

## Quick Start

There are two ways to run CrossCodex. Pick one before you start.

| Path                                                         | What you get                                                                                            | Use it to                                                                                   |
|--------------------------------------------------------------|---------------------------------------------------------------------------------------------------------|---------------------------------------------------------------------------------------------|
| **Local stack** (steps 1-9, recommended)                     | The `crosscodexd` daemon, its database, message bus and an offline model, in containers on your machine | Import catalogs, run an analysis, read mappings, export crosswalks                          |
| **Embedded mode** ([last section](#embedded-mode-no-daemon)) | The CLI alone, with a development database                                                              | Import, list, inspect and validate catalogs, and render prompts. It cannot run an analysis. |

Only the local stack produces an analysis result. The steps below follow it from a fresh checkout to an exported crosswalk.

### Prerequisites

To run it (the local stack):

- **Git**, to clone the repository.
- **Task** ([taskfile.dev](https://taskfile.dev)) 3.x. Every build and test command goes through `task`.
- **Go**, the version in the `go` line of [go.mod](go.mod). `task build` and `task deploy:local` compile the CLI, and `task deploy:local` runs the certificate generator with `go run`.
- **A container engine with Compose**: Podman with `podman-compose` (or the `podman compose` plugin), or Docker with the `docker compose` plugin. Podman is the default; set `CONTAINER_ENGINE=docker` for Docker.
- **curl**, which the tasks use to poll the stack's health, and to download catalogs.
- **python3**, for `scripts/fetch-oscal-docs.sh` (`task fetch:oscal-docs`). PyYAML is used when installed; without it the script falls back to a simpler parser.
- **openssl**, or any other way to make 48 random hex characters, for the passwords in `deploy/.env`.
- Network access for the first run, which downloads base images and builds the stack's images (the offline model image is large).

To develop it, add:

- **Git LFS**, only for the four PDFs under `test/ingestion/testdata/` that the ingestion integration tests (`task test:integration:ingestion`) import. Without it they are small pointer files.
- **Venom** ([github.com/ovh/venom](https://github.com/ovh/venom)) for `task test:tooling`, `task test:e2e:venom` and the stress suite; **psql** and **pg_isready** (the PostgreSQL client package) for `task test:e2e:venom`; **jq** for `task test:e2e:venom:llm` and `task eval:crosswalk`.

Protobuf tooling is not a prerequisite: `task generate` runs `buf` with `go tool buf`.

### 1. Get the binaries

Each tagged release attaches static `crosscodex` and `crosscodexd` binaries for Linux and macOS (amd64 and arm64) and a `checksums.txt` to its page on the [GitHub releases page](https://github.com/complytime-labs/crosscodex/releases). The files are named `<binary>-<os>-<arch>`, for example `crosscodex-linux-amd64`. They are bare executables, so mark them executable and install them under the plain names:

```sh
chmod +x crosscodex-linux-amd64 crosscodexd-linux-amd64
install -m 0755 crosscodex-linux-amd64 ~/.local/bin/crosscodex
install -m 0755 crosscodexd-linux-amd64 ~/.local/bin/crosscodexd
```

Check the download against `checksums.txt` (`sha256sum --check --ignore-missing checksums.txt`) and, with the [GitHub CLI](https://cli.github.com/), [verify its provenance](#verify-a-release). A tagged release also publishes the container images the production stack runs ([Run a published release](deploy/README.md#run-a-published-release)).

Step 2 also needs a checkout, for the compose files and tasks that run the stack. Check out the release you downloaded, so the configuration matches it; `main` may already have moved on:

```sh
git clone https://github.com/complytime-labs/crosscodex.git
cd crosscodex
git checkout v0.0.2
```

To build the binaries from the checkout instead of downloading them, run `task build` there.

`task build` writes `bin/crosscodex` and `bin/crosscodexd`. Put them on your `PATH`, either for this shell or permanently:

```sh
export PATH="$PWD/bin:$PATH"
# or copy them somewhere already on PATH
install -m 0755 bin/crosscodex bin/crosscodexd ~/.local/bin/
```

Check them with `crosscodex version` and `crosscodexd version` (`--version` works on both too).

#### Verify a release

Every release binary and container image carries a build-provenance attestation, signed through Sigstore by the release workflow, that ties it to this repository and to the tag's commit. Verify a downloaded file, or an image, with the GitHub CLI:

```sh
gh attestation verify crosscodex-linux-amd64 --repo complytime-labs/crosscodex
gh attestation verify oci://ghcr.io/complytime-labs/crosscodexd:v0.0.2 --repo complytime-labs/crosscodex
```

`--repo` is required (or `--owner`): it is the identity the attestation must name. The command fails if the file or image does not match an attestation from that repository. The images (`crosscodexd`, `crosscodex-cli`, `crosscodex-db`, `crosscodex-litellm-tls`) also carry an SPDX SBOM and BuildKit's own provenance, attached to the image index; read them with a BuildKit-aware tool such as `docker buildx imagetools inspect`. `crosscodex-db` is published for `linux/amd64` only; the other images also have `linux/arm64`. There is no `:latest` tag: name the release.

The local stack in step 2 builds its own copy of the CLI from the checkout, and steps 3 to 9 use that copy. You need `bin/` for embedded mode, for `crosscodexd migrate` and `crosscodexd admin`, and to run the CLI outside the checkout.

### 2. Start the local stack

The stack is persistent and offline: a small local model, its own ports, volumes and certificates (see [Try it locally](deploy/README.md#try-it-locally)). Create `deploy/.env` and set the three database passwords. They go into `postgres://` URLs, so use hex:

```sh
cp deploy/.env.example deploy/.env
openssl rand -hex 24   # run three times; set POSTGRES_PASSWORD, APP_USER_PASSWORD and GRAPH_USER_PASSWORD in deploy/.env
task deploy:local
```

The other values in `deploy/.env.example` can stay as they are for the local stack. To run the release's published images instead of building them from the checkout, also uncomment `CROSSCODEX_IMAGE_PREFIX` and `TAG` before `task deploy:local` ([Try a release offline](deploy/README.md#try-a-release-offline)).

The first run builds several images (with the published ones, only the offline model's) and takes a while. The task ends by building the CLI into `.local/crosscodex/bin/crosscodex` and printing how to call it with the stack's client certificate.

The stack listens on port `50251` with mutual TLS. Define a shell function so the commands that follow can be typed as `crosscodex ...`; it adds the endpoint and certificate flags to every call. Run this from the repository root:

```sh
crosscodex() {
  command "$PWD/.local/crosscodex/bin/crosscodex" --endpoint https://localhost:50251 \
    --tls-ca "$PWD/.local/crosscodex/pki/ca.pem" \
    --tls-cert "$PWD/.local/crosscodex/pki/client.pem" \
    --tls-key "$PWD/.local/crosscodex/pki/client-key.pem" "$@"
}
crosscodex catalog list    # an empty list is the expected answer on a new stack
```

The function lives in that shell only. It shadows a `crosscodex` on your `PATH` until you close the shell or run `unset -f crosscodex`.

`task deploy:local:down` stops the stack and keeps its data; `task deploy:local:down VOLUMES=1` also drops the data, key volumes and PKI. To restart only the daemon under Podman, run `podman stop` and then `podman start` on the `crosscodexd` container, or run `task deploy:local` again; `podman restart` refuses with `dependencies ... are not started`, because the `migrate` container the daemon depends on runs once and exits. For a stack with a real LLM provider, or the production layout, see [deploy/README.md](deploy/README.md).

### 3. Download OSCAL catalogs

```sh
task fetch:oscal-docs
```

This downloads official NIST OSCAL catalogs (SP 800-53 rev 5, SP 800-171 rev 3, CSF 2.0 and SP 800-218) to the `catalogs/` directory.

### 4. (Optional) Initialize a project

```sh
crosscodex project init
```

This creates `.crosscodex/config.yaml` and a `.crosscodex/prompts/` directory in the current directory, for project-level configuration and custom prompt templates. Nothing below needs it.

### 5. Import a compliance catalog

```sh
crosscodex catalog import catalogs/NIST_SP-800-53_rev5_catalog.json
```

Import stores and parses the catalog and prints its catalog ID. It does not start analysis. If some controls that are not withdrawn have no requirement text (none of the parts in `catalog.requirement_part_names`) and no usable title, import lists them: they will not be analysed.

To track editions of one document, import each under the same slug. The newest import becomes the document's current version, and the output counts the controls added, removed and changed against the version it superseded (`--json` lists their identifiers):

```sh
crosscodex catalog import --document nist-800-53 --version-label "Rev 5" catalogs/NIST_SP-800-53_rev5_catalog.json
```

A slug is 1-63 characters of `a-z`, `0-9` and `-`. Without `--version-label` the label is the catalog's own version (OSCAL `metadata.version`, or a structured source's `catalog_version`), else the import date and a short content hash. Re-importing content the document already holds keeps its version and label; giving it a different `--version-label` is refused (relabelling is not supported). `catalog list` then shows `slug @ label (date · hash)` with the current version marked; catalogs imported without `--document` list as before.

Retire old versions you no longer need (admin role; the server must run role `all` or `gateway` with `database.purge_dsn` and `retention.archive` set):

```sh
crosscodex catalog retire --yes "nist-800-53@Rev 3" "nist-800-53@Rev 4"
```

Without `--yes` the command refuses and lists the `<slug>@<label>` versions it would retire; run `crosscodex catalog list` to review them first. Each version is archived, then deleted with its controls, embeddings and cached results. **Retiring cannot be undone from the CLI:** there is no restore command, and the archive copy is the only one left. The version that superseded it is linked to its predecessor. Versions named in one command are retired together or not at all. Retire refuses, naming the blocker, a document's current version, a version a legal hold covers, and a version used by a job that is still pending or running, is under a legal hold or has attestations. Graph nodes are left in place. See [docs/dev/retention.md](docs/dev/retention.md#retiring-a-catalog-version) and, for the lineage model and limits, [docs/dev/catalog-versions.md](docs/dev/catalog-versions.md).

#### Import a document (PDF, HTML, DOCX)

With the ingestion service configured (`ingestion.address`, see [Document ingestion](#document-ingestion)), `catalog import` also takes a PDF, HTML, DOCX or text document; no flag is needed. The CLI sends a file that is OSCAL JSON as OSCAL and lets the server detect the format of any other file (or of every file, with `--raw`). It also sends the file's extension as the content type (`.pdf`, `.docx`, `.html`, `.htm`, `.xhtml`, `.txt`, `.json`, `.csv`, `.xlsx`): the server reads PDF, DOCX and most HTML from the bytes, but recognises plain text, and XHTML that opens with an XML declaration (EUR-Lex pages, for example), only by that type, so name such a file `.txt`, `.html` or `.xhtml`. An API client sets `content_metadata.mime_type` for the same effect. The document is converted by [crosscodex-ingestion](https://github.com/complytime-labs/crosscodex-ingestion) (Docling), which also structures it into controls; only a document it finds no structure in has its controls extracted by an LLM here (see [LLM extraction](#llm-extraction-of-a-document-with-no-structure) below):

```sh
crosscodex catalog import --document sp800-171 --version-label "Rev 3" nist-sp800-171r3.pdf
```

A document with no title needs `--name`. Converted output carries a title (`metadata.title`) only when the converter finds one; a PDF, DOCX or text document often has none, and a catalog with no name would show as a blank in prompts, `run status` and crosswalk exports, so the import is refused (`InvalidArgument`) and nothing is stored:

```text
the document has no title and no catalog name was given, so the catalog would have no name. Import it again with a name (crosscodex catalog import --name "<name>" <file>, API field catalog_name). Nothing was stored
```

```sh
crosscodex catalog import --name "NIST SP 800-171 Rev. 3" nist-sp800-171r3.pdf
```

`--name` (at most 200 bytes) also overrides a title the document has.

Conversion can take minutes for a long PDF. The import fails and no catalog is stored when:

- the document is larger than `ingestion.max_document_bytes` (50 MiB by default; `ResourceExhausted`, refused before upload to the service);
- conversion takes longer than `ingestion.convert_timeout` (10 minutes by default);
- the ingestion service refuses the document for exceeding one of its own limits: pages, extracted output size, CPU or conversion time (`ResourceExhausted`; split the document, or ask an operator to raise the limit; the error reference leads to the service's reason in the server log);
- the converted output carries no element roles, which is output from an ingestion service older than schema 1.4, or declares a schema major other than 1 (`FailedPrecondition`, nothing stored: the message names the accepted schema, and you upgrade or downgrade the ingestion service and convert the document again; see [Which ingestion service to run](#which-ingestion-service-to-run));
- the ingestion service refuses the document as invalid (`InvalidArgument`). The message names the reason ingestion gave and what to do, for example for a document with no structure when LLM extraction was not used: `no controls were found: the document has no headings, tables or numbered lines the service recognises, and LLM extraction was not used for this import (catalog.llm_extraction.enabled is false for this tenant, or the import asked to refuse it). Ask an operator to enable it, import without --no-llm-extraction, or import with a document mapping (--mapping <id>)`.

A failed import can still leave objects in the tenant's storage; see the orphaned-output limitation under [Document ingestion](#document-ingestion).

For converted documents the import prints a `Structure:` line (and `--json` an `ingestion_structure_method` field) saying how the controls were found. Output from ingestion schema 1.4 or later says `guessed by ingestion` with the method (`heading`, `table` or `pattern`) when ingestion read the structure from the document's layout, so the control IDs are not the document's own; a mapped import says `from mapping <id>`; an LLM extraction says `extracted by LLM` (see below). Older output prints no line.

#### LLM extraction of a document with no structure

When ingestion (schema 1.8 or later) finds no headings, tables or numbered lines in a document imported without `--mapping`, and `catalog.llm_extraction` is enabled for the tenant, the gateway asks ingestion for the document's layout and an LLM picks which paragraphs form each control. The model only points at paragraphs: each control's text is those paragraphs of the document, joined, and only its short title is model-written. An ID is kept only when the document prints it in the control's first paragraph; otherwise the control gets `llm-<n>`. The output says it is best effort:

```text
Structure: extracted by LLM (model default, prompt structured-extract@2.0.0), best effort: controls 12, chunks 3, LLM calls 3; paragraphs in no control 2. Review the controls before analysis (crosscodex catalog controls 3f2a9c0d1b7e4a55); for the document's own IDs import it with --mapping <id>
Warning: document text is in no extracted control (paragraphs: 2). That text was not imported; compare the catalog with the document before relying on it.
```

A `Model answers dropped or repaired:` line follows when the model cited unknown, overlapping or non-consecutive paragraphs, or an ID the document does not print. `--json` carries the report as `llm_extraction` (model, revision, prompt and template hash, `recipe_hash`, `ingestion_content_hash`, chunk, call and control counts, `unassigned_elements`, `rejected`, `reused`, observed models and deployments), and `ingestion_structure_method` is `none`.

- **Cost.** One LLM call per chunk of `catalog.llm_extraction.chunk_chars` characters (a malformed answer is asked once more). A call that outlasts `llm.timeout` fails the import unless `catalog.llm_extraction.timeout_retries` (0 by default, at most 3, tenant-overridable) allows re-sending it; the other chunks' answers are kept, so only that chunk is asked again. A timed-out call may already have been billed by the model's provider, so each re-send may bill it again, which is why it is off by default; turn it on for a model server that is sometimes busy with other work (such as an analysis job) and costs nothing per call. At most chunks x (2 + `timeout_retries`) calls per import. The summary line counts every call, and `LLM calls 7 (1 re-sent after a timeout)` shows the re-sends (`--json`: `llm_extraction.timeout_retries`). A document needing more than `catalog.llm_extraction.max_chunks` calls is refused before any call (`InvalidArgument`): split it, import it with a mapping, or ask an operator to raise the cap. The whole extraction is bounded by `catalog.llm_extraction.timeout`, on top of the conversion's `ingestion.convert_timeout`.
- **Reuse.** The extraction is stored in the tenant's object storage under its recipe hash (converted document, prompt and template, model and `llm.model_revisions` entry, temperature, max_tokens, chunk_chars, max_controls_per_chunk). Importing the same converted document again with the same recipe reuses it, makes no call, and keeps the catalog ID (`reused from an earlier import`). `--re-extract` asks the model again and replaces it; a different answer makes a different catalog. A stored extraction that does not check out (another recipe, a digest mismatch, text that is no longer the document's) is ignored and extracted again. A tenant keeps at most `catalog.llm_extraction.max_stored` records (256 by default): when a new record takes it over the limit, the oldest records are deleted, first in and first out. Reusing a record does not refresh it. Once a document's record is deleted, importing it again calls the LLM again, and because model output can differ, the catalog may get a new ID (a new version under `--document`). Controls already stored in a catalog are not affected.
- **Refusals.** `--no-llm-extraction`, or extraction disabled for the tenant, refuses the document through ingestion with the `no_structure` message above. A document with no title needs `--name` before any call. An unusable answer twice, one call outlasting `llm.timeout` (the model server busy with other work, such as an analysis job), or the whole extraction outlasting `catalog.llm_extraction.timeout` stores nothing; retrying may succeed. The error says which of these happened and what to do, followed by an error reference for an operator, who finds the cause in the gateway log under it. The embedded CLI daemon has no LLM client and never extracts.
- **Content hash.** The catalog's content hash covers the recipe and the extracted controls, so a reuse keeps the catalog ID and a different answer does not. `crosscodex catalog content-hash` therefore refuses such converted output, naming the file's own content hash (the report's `ingestion_content_hash`); read the catalog's with `crosscodex catalog inspect <id>`, which also says the catalog was extracted by an LLM.
- **Retention.** Stored extractions are bounded per tenant by `catalog.llm_extraction.max_stored`, oldest deleted first (see Reuse). Each import that deletes records logs one INFO line (tenant, how many, the limit), so a re-import that calls the LLM again can be traced to an eviction. Retiring or purging a catalog does not delete its stored extraction early, just as it does not delete the converted document; see the orphaned-output limitation under [Document ingestion](#document-ingestion).

To import a document under its own IDs, name a document mapping with `--mapping` (API field `ingestion_mapping`), the ID of a mapping registered on the ingestion server:

```sh
crosscodex catalog import --document asvs --mapping owasp-asvs-5.0.0-pdf asvs.pdf
```

A document mapping is a reviewed file on the ingestion server that says where a publisher's document prints its IDs, titles and text. crosscodex-ingestion README "Document mappings" lists the packaged ones; which exist depends on the ingestion release you run. The import prints `Structure: from mapping <id>`, and the controls and groups carry the document's own IDs. A document the mapping does not fit is refused (`InvalidArgument`) and no catalog is created. The mapping ID rules, the other refusals and the attestation fields are those of a [structured source](#import-a-structured-source).

A converted document can lose content. The import prints what the conversion left out, as ingestion reported it, and a verdict on whether content was lost. For example, a mapped import in which the converter could not read one row and one whole table:

```text
Structure: from mapping <id>
Warning: the converter lost content it could not read or export (unreadable: 2). That content was not imported; compare the catalog with the document before relying on it.
Rows in tables dropped whole: 31 (rows of the document, not controls)
Left out during conversion:
  furniture: 3
    page 1 (page_furniture): <reason>
    page 2 (page_furniture): <reason>
    page 3 (page_furniture): <reason>
  row: 1
    page 1 (unreadable): <reason>
  table: 1
    page 2 (unreadable, 31 body rows): <reason>
Conversion warnings: mapping_rows_dropped
```

`Left out during conversion:` lists every type ingestion dropped (`heading`, `table`, `row`, `furniture`, `paragraph`, `section`, or a type this server does not know) with its exact count, then up to 3 entries of that type with the page and, in parentheses, the cause the converter gave, then `... and N more`. A table dropped whole also shows its body rows. The entries are parts of the converted document (lines, rows, tables), not controls: one dropped table can hold any number of controls, so no count here says how many controls are missing. `Rows in tables dropped whole` is likewise a count of rows of the document, not of controls. `Conversion warnings:` lists the converter's structuring warning codes.

The line after `Structure:` is the verdict, decided from the causes (ingestion schema 1.7 or later), for every structure method:

- `Warning: the converter lost content it could not read or export (...)` means some entry has a cause that is not routine, or the converter warned `mapping_rows_dropped`. The parentheses list the causes that lost content with their counts. Compare the catalog with the document.
- No line means every cause is routine (`rejoin_header`, `page_furniture`, `declared_drop`, `empty`, `too_short`) and there was no such warning. This is not proof that nothing needed was removed: `page_furniture` and `too_short` are the converter's heuristics and can remove content that mattered. A mapped excerpt of OWASP ASVS, whose only drops are three repeated header rows rejoined, prints no verdict line.
- `Note: this import has no per-entry causes ...` means the converter output is below schema 1.7 or the server predates causes, so there is no cause-based verdict. For such output the older rule applies: a `Warning: the converter reported content the mapping could not read` line replaces the note when the import used a mapping and the converter reported a table, unreadable rows (the `mapping_rows_dropped` warning), or a dropped type this version of crosscodex does not know. No such line is not proof that the import is complete: output from a converter that predates the `mapping_rows_dropped` warning reports an unreadable row only as a `row` entry. Upgrade the ingestion service and convert the document again.

`--json` carries the same data as `ingestion_conversion_report` (`dropped_counts`, `dropped_entries` with at most 20 entries per type and, from 1.7, a `cause` and for a table dropped whole a `body_row_count` on each, `dropped_entries_truncated`, `structure_warnings`, `content_loss`, `dropped_cause_counts`, `unreadable_table_body_rows`, `mapping_content_dropped`). The object is present, with empty arrays, for every converted document and absent for OSCAL and Gemara imports. `content_loss` is `reported`, `not_reported` or `undetermined`; `undetermined` means no cause-based verdict exists, and each `dropped_cause_counts` entry has `cause`, `count` and `loss`. The exit code stays 0; a script checks `content_loss`, not `mapping_content_dropped`, which covers mapped imports only. The import's ingest attestation records the totals and the verdict (see `docs/dev/attestation.md`).

Without ingestion configured, a document that is not OSCAL JSON is rejected as before.

#### Import a structured source

A structured source (JSON, CSV or xlsx such as OWASP ASVS, NIST CSF 2.0, SP 800-53 xlsx or ATT&CK xlsx) is converted by crosscodex-ingestion through a mapping, which marks each element with a `role`. Output with roles (ingestion schema 1.3 or later) imports by the source's own IDs. Name the mapping with `--mapping` (API field `ingestion_mapping`), the ID of a mapping registered on the ingestion server (crosscodex-ingestion's `docs/usage/structured-sources.md` lists the packaged ones):

```sh
crosscodex catalog import --document asvs --mapping owasp-asvs-5.0.0-json asvs.json
```

A mapping ID is 1-128 lowercase letters and digits separated by single `.` or `-`; a malformed one is refused before upload. With `--mapping` the server detects the format even of a file that looks like OSCAL JSON, and the ingestion service reads it through the mapping. A request the ingestion server refuses, for an unregistered ID or other request checks, is refused (`InvalidArgument`) with an error reference whose log entry gives the service's reason, such as the registered IDs; the import's attestation records the mapping ID and the mapping file's SHA-256 (`ingestion_mapping_sha256`), and an output naming a different mapping than requested is refused with `FAILED_PRECONDITION` and nothing is stored; a server without `ingestion.address` refuses any mapping (`FailedPrecondition`). Importing a JSON, CSV or XLSX structured source without `--mapping`, or with a mapping that does not fit the file, is refused (`InvalidArgument`) and nothing is stored. The ingestion service reports every input problem the same way, so the message lists the likely causes: without a mapping, a damaged or unaccepted file or a structured source that needs `--mapping <id>`; with one, a file that does not fit the mapping, is malformed or exceeds the limits for structured sources. Its error reference leads to the service's exact reason in the server log. The import yields:

- one control per `role: control` element, under the source's ID, with its title, text and properties;
- one group (container) per `role: group` element, with the hierarchy taken from `parent_id`;
- the catalog name is `metadata.title` unless the request names one (`--name`, API field `catalog_name`), and the catalog version is `metadata.source.catalog_version`.

With ingestion schema 1.4 the import also prints `Structure: from mapping <id>` and the output's `metadata.structure_method` is `mapping`. The mapping is the authority. Output without roles is refused (`FailedPrecondition`, see [Import a document](#import-a-document-pdf-html-docx)). Output that breaks the role contract (an id without role, an unknown role, a group without children, a group without a title, a group under a control, a blank title or id) is refused as an internal error and nothing is stored.

### 6. List and inspect catalogs

```sh
# List all imported catalogs
crosscodex catalog list

# Inspect a specific catalog (use the ID from the list output)
crosscodex catalog inspect <catalog-id>

# List a catalog's controls with the title and statement analysis gives each analyzer
crosscodex catalog controls <catalog-id>

# Print the content hash an import of a file records, without a daemon
crosscodex catalog content-hash structured.json
```

`catalog list` cuts a catalog name longer than 60 characters with `…` in its text table so CONTROLS, FORMAT and VERSION stay on screen; IDs are never cut, and `--json` and `catalog inspect` show the full name.

`catalog list` and `catalog inspect` show the format of a catalog converted from a document (PDF, DOCX, HTML, text, or an LLM extraction) as `converted document`, because the server records no OSCAL or Gemara format for it; `--json` keeps the enum name `CATALOG_FORMAT_UNSPECIFIED`. `catalog inspect` prints `Version: not recorded` when the catalog has no version. `catalog validate` checks only OSCAL JSON, locally; PDF, DOCX, HTML and text documents are checked by the server on `catalog import` when the deployment has ingestion.

`catalog content-hash <file>` runs locally; compare its output with the `content_hash` that `catalog inspect` shows to confirm a catalog came from that file. For a converted PDF, DOCX or HTML, run it on the converted output (`structured.json`), not the uploaded source: a source file reports kind `bytes`, which never equals the catalog's `content_hash`. The text output says so for any `bytes` file that is not an OSCAL catalog. The source file's SHA-256 is the ingest link's `content_hash` byproduct instead. `--json` prints `path`, `kind` (`ingestion` or `bytes`) and `content_hash`; malformed ingestion output exits with the adapter's error, so re-run the conversion. `catalog controls` shows each control as the analyzers see it: a statement part carries its parents' lead-ins, a title that only repeats the control's label is dropped, and a title-only control's title becomes its statement. Use it to find the control IDs that `prompt render` takes. The whole catalog arrives in one response, so a large catalog is one large reply. The text is the catalog's own and untrusted: text output strips control and invisible format characters, `--json` returns it unchanged and JSON-escaped; render neither as markup (HTML, Markdown). `catalog list --json` and `catalog inspect --json` carry `content_hash`, the catalog's content identity: the SHA-256 of the imported bytes for OSCAL, the ingestion content hash for a converted document (recompute it with `crosscodex catalog content-hash`); `""` when none was recorded.

`crosscodex results query "<cypher>"` runs a Cypher query against the tenant's graph and prints one line per row, then the row count (`No rows` when empty); a node prints as `(id:Label {property: value})` and an edge as `(source)-[id:LABEL {property: value}]->(target)`. The result carries no column names. Cells are cleaned of control characters and cut at 1000 bytes; `--json` returns every value in full.

### 7. Start an analysis

Analysis runs in the `crosscodexd` daemon of the stack from step 2, so import the catalogs into that stack (step 5, with the `crosscodex` function from step 2 defined) and use their IDs from `crosscodex catalog list`. The commands from here on use the same function.

CPU-only inference on the stack's small model is slow. For a first run, pick the two smallest catalogs, `NIST_SP800-218_ver1_catalog.json` as the source and `NIST_CSF_v2.0_catalog.json` as the target, and read the **Cost** note below before pairing SP 800-53 with anything.

An analysis maps the controls of a source catalog onto a target catalog (a crosswalk, for example CSF 2.0 onto SP 800-53):

```sh
crosscodex run start --source <catalog-id> --target <catalog-id>
crosscodex run status <job-id>
```

- **Direction.** Pairs run source to target: each source control is compared with its most similar target controls. NIST IR 8477 relationship types are directional ("A is a subset of B" is not "B is a subset of A"). `--bidirectional` also maps the target's controls onto the source's. For target to source only, swap `--source` and `--target`.
- **`--target` is required.** To analyse within one catalog (for example to find overlaps and REQUIRES dependencies in a catalog that carries no links of its own), pass its ID to both: `crosscodex run start --source <id> --target <id>`. Within one catalog, controls are already paired in both directions, so `--bidirectional` is refused there.
- **What runs.** The job classifies and embeds the controls of both catalogs (and extracts their artifacts when `analysis.artifacts.enabled` is true; it is off by default), then runs the pair analyzers (`requires`, `relationship`) over the candidate pairs, then the critique, in which one critique model (the gateway alias `critic`) re-reads each verdict they accepted from the two requirements alone, reasons, and vetoes the ones it judges wrong: a vetoed pair is not a mapping, but stays listed with the critic's reason by `results export --stage analyzer --include-vetoed` (with `analysis.critique.veto: false` it is kept as a mapping flagged `rejected` instead). Each pair prompt names both requirements' frameworks, taken from the catalog names. A crosswalk whose target has no non-section, non-withdrawn control with a statement fails before any analyzer runs.
- **Cost.** Groups (stored as containers, not controls), sections and withdrawn controls (OSCAL `status` prop `withdrawn`, stored as the control prop `status`; their `incorporated-into` / `moved-to` targets are kept too) make no LLM calls, and `embedding` also skips controls without a statement. For every other control of both catalogs (a job within one catalog counts it once), each enabled per-control analyzer makes: `classify` 1 call, `embedding` 1 per model in `analysis.embedding.models`, `artifacts` `models` × `samples_per_model`. Pair calls ≤ source controls × `max_per_source` (`analysis.candidates.max_per_source`, default 10) × panel size (`models` × `samples_per_model`), summed over the enabled pair analyzers (`analysis.requires`, `analysis.relationship`). The critique (`analysis.critique`, on by default) adds `models` × `samples_per_model` (default 1: the single `critic` alias) calls per critiqued verdict: a relationship other than `NO_RELATIONSHIP`, or a REQUIRES `YES`. A pair proposed as both kinds is critiqued twice. The critic reasons before it answers, so each critique call takes longer and uses more tokens than a panel call (`analysis.critique.max_tokens` bounds it). Each panel stage also makes one probe call per alias before its calls, to check that the aliases are different models, and at most one read of the gateway's `/v1/model/info`, only when an alias's reply echoes the alias itself and gives a deployment ID. `--bidirectional` adds the reverse direction, whose sources are the target's controls, so pair calls become ≤ (source + target controls) × `max_per_source` × panel size, summed over the same analyzers: mapping CSF (about 100 controls) onto SP 800-53 (about 1,000) costs about 11 times the one-way pair calls, not twice. `crosscodex catalog list` and `catalog inspect` show each catalog's control count (sections and withdrawn controls included, so an upper bound; SP 800-53 rev 5 has about 200 withdrawn) before you start; `run status` shows both sides' while the job runs.
- **Reuse.** LLM results are reused across your tenant's jobs; other tenants never see them. A request identical to one an earlier job sent is answered from the cache instead of the model. Identical means the same rendered prompt, model alias, temperature, token limit and sample, answered by the same model and gateway deployment at the same `llm.model_revisions` revision.
  - **Which model.** Before analysis, each job makes one probe call per distinct model alias and kind (a completion with `max_tokens: 1`, or one short embedding) to learn which model the gateway serves. The model name the gateway returns and its deployment ID (LiteLLM's `x-litellm-model-id` response header, which changes when the model behind the alias changes) are part of every cache key, so a model change is a miss. A result is stored only when its call reports the same model and deployment as the probe. So an alias load-balanced across several gateway deployments is cached only for the deployment the job's probe reached: results from the others are sent to the model and not stored. To cache every deployment, give each its own alias. An alias is not cached in that job when its probe returns no model name, or returns only the alias itself and no deployment ID: a change of the model behind it could not be detected. To cache such an alias, set `llm.model_revisions.<alias>` and change it whenever the model behind the alias changes.
  - **Trust.** A result is reused only through a signed cache checkpoint. When a stage stops, the daemon signs one checkpoint over everything that stage run stored and reused, with the job's attestation key. Before reusing a result, the stage verifies the signature of the producing run and checks that its records still match what was signed. A result edited after it was stored, even by a database superuser, is never used: the stage fails as `result_cache_corrupt`. A run with no checkpoint supplies nothing, so its requests are sent to the model again. That covers a crashed run, a tenant without attestation, and a checkpoint signed by a key the daemon no longer trusts.
  - **Cost.** An unchanged re-run sends no analysis call. It costs:
    - one probe per distinct alias and kind, per run or resume
    - one signature and one object-storage write each time a stage of a cached analyzer stops
    - for each distinct earlier job whose results a stage reuses, once per stage: one object-storage listing, plus one object read and signature check per checkpoint stored for that job and analyzer (one per stopped stage run)
    - in each lookup batch (`analysis.result_cache.lookup_batch_size` keys) that reads results of such a job, one database re-read of the records of its signed attempts, which the batch checks against their checkpoints
    - on each resume or `retry --from-failure`: one object-storage listing per analyzer that kept no cache records
    - each `run status` (the only command that reads cache summaries): at most one signed object read per analyzer (a checkpoint, or the analyzer's attestation link), plus one read of the stored results when an analyzer kept no cache records
  - **Seeing reuse.** `run status` shows, per analyzer, the results reused against the calls sent, and the model behind each alias. It names the earlier jobs you created that supplied results, and only counts other users' jobs. It shows only figures a signed record vouches for. An analyzer without one shows as not attested, or as in progress while the job runs; one that completed in an earlier run that recorded no cache attempt shows `cache use not recorded for this stage (signed as unrecorded)`. If object storage cannot be read, `run status` still shows the job, with the affected analyzers not attested. In embedded mode, `run status` prints `Result cache: shown only when connected to crosscodexd` instead of the lines.
  - **Fresh runs and the kill switch.**
    - `--no-cache` sends every call to the model for a fresh, reproducible run, and still stores its results. The job's attested config records the flag.
    - Operators can turn reuse off with `analysis.result_cache.enabled: false`, per tenant through `tenant_overrides`.
    - A model update that the gateway's model name and deployment ID cannot show, such as an Ollama re-pull of the same tag, does not cause misses by itself. Change `llm.model_revisions` to force them.
  - **Failures.** Each message ends with the command to run and a trace ID for your operator.
    - The cache cannot be read: the stage stops before any LLM call (`result_cache_unavailable`, retryable).
    - A cached result fails its integrity check: it is never used and the stage stops (`result_cache_corrupt`). Start a new job with `--no-cache`, which replaces the cached results.
    - The model gateway cannot be reached for the probe: the job stops before analysis (`llm_unavailable`, retryable).
    - The gateway stops answering, or the model's answers fail, mid-stage: once the stage has received only failed results, and no successful one, for `analysis.engine.success_timeout` (default 10m) while its failures keep arriving, the stage stops (`llm_unavailable`, retryable). See [Troubleshooting](deploy/README.md#a-stage-stops-it-received-only-failed-task-results).
  - **Retention.** Cached results are purged with the job that produced them, and with either catalog whose text they carried.
- **Seeing what ran.** `crosscodex run status <job-id>` shows the source and target catalogs (name, version, ID and control count) and the direction. `crosscodex results export` carries the catalogs (ID, name, version) and direction: JSON under `analysis`, CSV in the `job_*` columns, which describe the job, not the row (in a bidirectional job a row's source control can come from the job's target catalog). Names and versions are the ones recorded when the job was created; for a job that did not record them they are the catalog's current ones, which `run status` marks "(current name; not recorded when the job was created)" and export marks with `snapshot: false` / `job_*_catalog_snapshot` `false`. A version shows as "not recorded" when import stored none. For a catalog imported under `--document`, `run status` adds `document version slug @ label (date · hash)` to the catalog's line and `--json` adds `version_display` and `supersedes_catalog_id`; `results export` and crosswalk export JSON carry `versionDisplay` and `supersedesCatalogId` in each catalog summary (empty outside a document). The CSV columns are unchanged. A CSV cell taken from a catalog that would start with `=`, `+`, `-` or `@` gets a leading `'` so a spreadsheet does not run it as a formula. JSON key names differ between the two commands: `run status --json` uses snake_case (`source_catalog`), while `results export` renders `analysis` and each mapping as proto JSON, in camelCase (`sourceCatalog`, `mappingId`); only its top-level `job_id` is snake_case.

`run start` prints the job ID. Analysis runs in the `crosscodexd` daemon; embedded mode refuses it (see [Deployment Modes](#deployment-modes)).

**Seeing progress.** While a job runs, `run status` shows each stage that dispatched tasks as one row:

```text
stage  status  done/total  ok N  cached N  failed N  retried N  last success 42s ago
```

- `total` is the tasks the stage dispatched. `done` is `ok` plus `failed`: the tasks that finished.
- `ok` includes the `cached` tasks, which the result cache answered instead of the model.
- `retried` counts retry attempts, not tasks: a task retried twice adds 2. It includes re-sends of tasks whose result was lost (see [Task retries](#task-retries)).
- `last success` is the time since a worker last completed a task, or `never`. A cache hit does not move it, so a stage served from the cache can show `never` while `done` rises.
- A stage that runs again in the same job (`run retry --from-failure`, or a restart of `crosscodexd` that resumes the job) shows only its latest run: its counts start over, and a run re-dispatches every task of the stage, with the result cache answering the ones it can, so they show as `cached`. `done` never exceeds `total`. Stages that were not run again keep their own counts.
- A stage with no recorded progress (not started, or run before this was recorded) has no row, and no `progress` object in `--json`. `--json` lists `tasks_total`, `tasks_done`, `tasks_succeeded`, `tasks_failed`, `tasks_retried`, `tasks_cache_hits`, `last_success_at`, `last_waiting_at` and `failures` under `stages[].progress`.
- A stage with failed tasks is listed under a further section, with its failures counted by reason and by the model the task was sent to (the alias in the daemon's config; `default model` when the task named none, as classify's do):

  ```text
  Failed tasks:
    classify      1 rate_limited (default model)
    requires      2 timeout (model panel-2)
    relationship  1 output_truncated (model panel-2)
    classify: completed; the controls of its failed tasks were left unclassified.
    requires: completed; the pairs of its failed tasks were judged on the other votes, or skipped where more than analysis.requires.max_error_rate of a pair's votes failed.
    relationship: stopped and produced no results; the job's Error line says why.
    For timeouts, see "Tuning a self-hosted model server" in deploy/README.md.
  ```

  A line per listed stage says what its failures mean, from the stage's status. A stage that completed with failed tasks built its results from its other tasks, so a job can complete without some answers: check this section before relying on a completed job's results. A stage that failed or was cancelled produced no results; the job's `Error` line says why. A stage stops when more than `analysis.engine.max_truncated_rate` (default 0.05) of its tasks got no answer within `max_tokens` (`output_truncated`), when every task failed, or when its tasks keep failing with no success for `analysis.engine.success_timeout`; at or below that rate, truncated tasks are failed tasks like timed-out ones, and the stage completes without them. The reason is one of `timeout` (no answer within `llm.timeout`, or the gateway or provider timed out), `output_truncated` (no answer within the stage's `max_tokens`), `rate_limited`, `invalid_payload`, `audit_failed`, `tenant_mismatch`, `llm_error` (the LLM call failed for another reason: a refused connection, an HTTP error from the gateway or provider, an unusable response), `invalid_result` (a worker's result could not be read), `redispatch_failed` (a retry could not be sent) or `other` (any other worker error; the daemon log's `task failed` line has its `error_category`). A retried task counts once, with its last reason. The last line appears only when a task timed out; see [Tuning a self-hosted model server](deploy/README.md#tuning-a-self-hosted-model-server). When a completed stage had `output_truncated` tasks, a line after it says to turn the model's reasoning off in the LLM gateway or raise the stage's `max_tokens`; see [the max_tokens entry](deploy/README.md#a-stage-stops-tasks-got-no-answer-from-the-model-within-their-max_tokens-budget). In `--json` this is `failures`: a list of `{"reason", "model", "count"}` ordered by count, then reason, then model, whose counts sum to `tasks_failed`, and `[]` when none failed. Only counts are kept, never error text. If the daemon cannot read a stage's stored breakdown (a row an older `crosscodexd` wrote, or one changed outside crosscodexd), the stage's row reads `N failed; breakdown unavailable (see the daemon log)`, `--json` has `failures_unavailable: true` with `failures: []` (which then does not mean that no task failed), and the daemon logs why; the rest of `run status` is unaffected.
- Jobs running at the same time take turns on the workers (`worker.tasks_per_turn` tasks per turn; tenants take turns first, then each tenant's jobs), so a small job started behind a large one is not held until the large one finishes. A stage is seen waiting when, over one flush interval (below), the workers finished only other work and the stage got no result. A running stage with unfinished tasks, seen waiting since its last success, is listed under a second section:

  ```text
  Waiting for workers:
    classify  6 tasks unfinished, no result while the workers ran other work, last seen 12s ago (other jobs, or this job's other stages); jobs take turns on the workers
  ```

  "Other work" is any task that is not this stage's: another job's, of any user or tenant, or another stage of this job. Nothing else about it is shown or stored. In `--json` it is `last_waiting_at` (`""` until the stage is seen waiting); the stage is waiting when its status is `RUNNING`, `tasks_done` is below `tasks_total`, and `last_waiting_at` is later than `last_success_at` (or `last_success_at` is `""`). It is recorded one flush interval late.
- Counts reach the database every `analysis.engine.progress_flush_interval` (default 10s), so they lag the stage by up to that long, and again when the stage ends. If the database refuses a write the figures can stay behind until the next one; the daemon logs it.

How the counts are written and what they cannot show: [docs/dev/stage-progress.md](docs/dev/stage-progress.md).

**Seeing a prompt.** `crosscodex prompt render` prints the messages the `relationship`, `requires` or `critique` analyzer sends its models for one control pair, built by the analyzer's own prompt code from the stored controls. It calls no model:

```sh
crosscodex prompt render --analyzer relationship --source r3/SR-03.01.01 --target ssdf/PO.1.1 \
  --source-catalog r3 --target-catalog ssdf
crosscodex prompt render --analyzer requires --job <job-id> --source r3/SR-03.01.01 --target ssdf/PO.1.1
crosscodex prompt render --analyzer critique --job <job-id> --source r3/SR-03.01.01 --target ssdf/PO.1.1
```

- **The messages are untrusted text.** They carry catalog text. The text output prints them verbatim between `--- <role> ---` fences and `--json` JSON-escapes them. Never render either as markup.
- **It shows the current configuration, not the job's.** The prompt templates and analysis settings (statement length bounds) are those of the daemon, or of embedded mode, running now. If they changed since the job ran, the prompt differs from the one the job sent.
- **Without `--job`** the controls' types and levels are absent, and each framework is the catalog's current name. With `--job` the job's catalogs, the catalog names it recorded and its stored classify result are used, and `--source-catalog` and `--target-catalog` default to the job's.
- **`critique` reviews one verdict.** Give exactly one of `--job` and `--verdict`. `--job` uses the verdict that job accepted for the pair, and is refused when the job accepted none, or accepted both a relationship and a REQUIRES for it (its critique stage reviewed each with its own prompt, and a render shows one): then use `--verdict` instead of `--job`, naming a relationship type such as `EQUIVALENT` or `REQUIRES`, with the job's justifications as repeatable `--justification`. The default critique prompt judges the pair blind: it names the kind of link claimed (a relationship or a prerequisite) and shows neither the verdict nor the justifications; a prompt override that uses `${proposed_verdict}` or `${justifications}` does. `--verdict` and `--justification` apply to `critique` only. `--justification` needs `--verdict` and cannot be combined with `--job`.
- **Access.** Rendering from catalogs alone is open to any user of the tenant, as reading the catalogs is. With `--job` it shows the job's classifications and verdicts, so only the job's owner or an admin may use it. Anyone else gets the same `NotFound` as for an unknown job, another tenant's job or an unknown control (see [Roles and job access](#roles-and-job-access)).
- **`--tenant`** names the tenant to act on. It must be the tenant your client certificate authenticates; by default that tenant is used.
- **Limits.** IDs are limited to 256 bytes and `--justification` to 64 entries.
- It works in embedded mode, which renders from the local database. How it works: [docs/dev/prompt-render.md](docs/dev/prompt-render.md).

`crosscodex run cancel <job-id>` asks for confirmation. When stdin is not a terminal (a script, pipe or CI job) it refuses and cancels nothing, even if `y` is piped in; pass `--yes` to cancel without the prompt. Embedded mode refuses it: only the daemon running the job can stop it.

A cancelled job ends with status `CANCELLED`, and the stages that were running end `cancelled`; it is not resumed automatically. `crosscodex run retry --from-failure <job-id>` resumes a cancelled job from its first cancelled stage, as it resumes a failed job from its first failed one, keeping the stages that completed. A failed or cancelled job with no failed or cancelled stage, such as one whose attestation bundle could not be stored, resumes from where it stopped. A job whose failure a retry cannot fix (its attestation does not verify, its analyzers changed, its config names no catalog, its target catalog has no control with a statement, a cached result it reused failed its integrity check) is refused, unchanged, with the reason, the error as the job recorded it, and the command that starts a new job. Without `--from-failure`, `run retry` starts a new job with the same config and prints its ID, except for a job whose target catalog has no control with a statement or whose cached result failed its integrity check, which it refuses because the new job would fail the same way. The remedy for the second is a new job with `--no-cache`, which `run retry` does start for a job that already had it. A job stored as `bidirectional` within one catalog runs without the flag, whether resumed or retried as a new job. `run retry` asks for no confirmation: it deletes nothing and re-runs only stages that did not complete. A cancelled job keeps writing its cancellation for a moment after `run cancel` returns; until it stops, `run retry` is refused, saying to retry once `crosscodex run status <job-id>` shows it is no longer running. Embedded mode refuses it, as it refuses `run start`. A job is `COMPLETED` only once its attestation bundle is stored, so a cancel during that last step still cancels it; once the job is being recorded as completed, `run cancel` is refused (`FailedPrecondition`) and says to check `crosscodex run status`. A job interrupted by a `crosscodexd` shutdown is not cancelled: it stays `RUNNING` and resumes from its completed stages when the daemon starts again, including one stopped while its bundle was being stored.

### 8. Read a job's mappings

Once a job has completed, read its control mappings. Both commands take the job ID and the same filters:

```sh
# Count mappings by relationship type
crosscodex results summary <job-id>

# Export viable synthesized mappings as proto JSON (enum names, all fields)
crosscodex results export <job-id> --output mappings.json

# Export one control's high-confidence EQUIVALENT mappings as CSV
crosscodex results export <job-id> --format csv --control <control-id> --type equivalent --min-confidence 0.8

# Export a completed job as an OSCAL mapping collection (see docs/oscal-mapping-export.md)
crosscodex results export <job-id> --format oscal-mapping --output mapping.json
```

`--format oscal-mapping` writes an OSCAL 1.2.3 mapping collection, marked `draft`. [What it contains, what it leaves out and when it refuses](docs/oscal-mapping-export.md).

| Flag | Applies to | Meaning |
|------|------------|---------|
| `--stage synthesized\|analyzer` | both | `synthesized` (default) is the output after synthesis's confidence threshold and per-control cap, with a viability score per mapping. `analyzer` is the raw relationship analyzer consensus, with no viability: `export` omits `viabilityScore` and `isViable` from JSON and leaves the `viability_score` and `is_viable` CSV cells empty. |
| `--min-confidence <0-1>` | both | Only mappings at or above this confidence. |
| `--type <type>` | both | Only this relationship type; repeat for several. Case-insensitive. `NO_RELATIONSHIP` is excluded unless named here. |
| `--control <id>` | both | Only mappings whose source or target is this control. Pass its full ID as `export` lists it (`<catalog-id>/<identifier>`), or the identifier `crosswalk` shows (`ac-2`) if only one of the job's catalogs has it. An ID in neither catalog is an error, so an empty result means the control has no matching mappings. |
| `--include-non-viable` | both | Also return pairs synthesis filtered out (`synthesized` stage only). By default only viable mappings are returned. |
| `--include-vetoed` | `export` | Also list pairs the critique stage vetoed (`analyzer` stage only; synthesis never receives them). By default a vetoed pair is not a mapping, and `summary` refuses the flag because it counts only mappings. Their `critique` CSV cell reads `vetoed: 0 upheld, 3 rejected, 0 failed; <reasons>`. Every analyzer-stage CSV export has that `critique` column (followed by `cleaning_state`), whose cell starts with the outcome (`rejected: ...`, `split: ...`) and is empty for an unreviewed mapping; JSON carries every reviewed mapping's `critique` with its outcome, votes and reasons. |
| `--exclude-rejected` | `export`, `summary` | Leave out pairs the critique rejected without veto (outcome `rejected`, from a job run with `analysis.critique.veto: false`), for the strict view of that job (`analyzer` stage only; synthesized mappings are listed without their critique). Combines with `--include-vetoed`, which selects a different outcome. |
| `--format json\|csv` | `export` | Output format (default `json`). |
| `--output <file>` | `export` | Write to a file instead of stdout. |
| `--json` | `summary` | Structured output. |

To see which pairs candidate generation proposed to the relationship analyzer, whether or not they ended up mapped, export the job's candidates:

```sh
crosscodex results candidates <job-id> --output candidates.json
crosscodex results candidates <job-id> --format csv --control <control-id>
```

`--format json|csv` (default `json`), `--output <file>` and `--control <id>` (source or target) work as in `export`. JSON has `job_id`, `analysis` and `candidates` (proto JSON, camelCase: `sourceControlId`, `targetControlId`, `similarityScore`, `contributions`). CSV has the columns `source_control_id`, `target_control_id`, `similarity_score` and `generators`, where `generators` joins the proposing generators with `;`. `similarityScore` is the embedding cosine similarity on a 0 to 100 scale, and 0 when no embedding exists for the pair. `contributions` (one per proposing generator, with its score and fusion weight) is empty unless the candidate strategy is rank fusion. `run status --json` also lists each stage's `name`, `status`, `started_at` and `completed_at` (RFC 3339; empty until set) under `stages`.

A job that is still pending or running returns an error saying mappings are available once it completes. A failed or cancelled job never produces mappings; start a new job. An unknown job ID returns not found. `mapping_id` equals the ID of the mapping's `SEMANTIC_MATCH` graph edge. `REQUIRES` is not a mapping and is not returned.

**Cleaning state.** A mapping that [edge cleaning](docs/edge-cleaning.md) or a reviewer's [determination](docs/mapping-feedback.md) changed is marked, and the stored results are unchanged. `export` JSON adds a `cleaning` object (`state` `retired`, `restored` or `stale`; `source` `finding` or `determination`; `refId`, the finding or determination ID; `changedAt`; `graphApplied`) only on such mappings. CSV ends with a `cleaning_state` column, empty for a mapping nothing changed. `crosscodex results debug <job-id> <control-id|mapping-id>` prints a `Cleaning: retired: finding 1a2b3c4d5e6f` line under such a mapping, with the ID cut to 12 characters; it shows the synthesized stage only. `results debug` takes a control ID (every mapping of that control) or a mapping ID of the form `semantic-match_<job>_<source>_<target>` (that one mapping); it prints each mapping's consensus relationship, confidence, viability and cleaning state, not per-analyzer contributions (the server leaves `contributions` empty; see `results candidates --control` for the generators that proposed a pair). When nothing matches it says what was looked up and points at `crosscodex results export <job-id>`. The latest change wins. A restored mapping lives under new edge IDs, but `mapping_id` is a stable key for the verdict and is unchanged.

**Confidence.** A mapping's confidence (0 to 1) is the relationship panel's agreement times how sure the agreeing votes said they were: (votes for the winning type / valid votes) × the mean of `analysis.relationship.confidence_weights` over the winning votes' reported `CONFIDENCE` (HIGH 1.0, MEDIUM 0.67, LOW 0.33 by default; a vote that reports none counts as LOW). Three samples that agree, all HIGH, give 1.0; two of three, HIGH and MEDIUM, give 0.557; a one-sample panel gives exactly its vote's weight. The winning type is still chosen by vote count alone, except that EQUIVALENT needs more (below). `--min-confidence` and `synthesis.confidence_threshold` (default 0.5) filter on this value, so with the default weights a one-sample panel's LOW mappings fall below the threshold. The agreement alone is kept as the `agreement_fraction` property of each `SEMANTIC_MATCH` graph edge.

**When a mapping says EQUIVALENT.** It means either requirement satisfies the other, so by default it is published only when every panel vote says so (`analysis.relationship.equivalent_min_agreement`, default 1.0; a failed vote counts against it). When fewer do, the mapping is kept with the same confidence but as `CONTRIBUTES_TO` without a contribution type, and its `SEMANTIC_MATCH` graph edge records the panel's choice as `panel_relationship_type: EQUIVALENT`. The share is not rounded, so to accept two votes of three set 0.66; 0.67 still needs all three.

### 9. Sharing crosswalks

`crosscodex crosswalk` exports the mappings between catalogs as one table a reviewer can read in a spreadsheet: each row names both controls (framework, identifier, parent, title, statement) and the relationship, so nobody has to decode IDs. The mode follows the arguments:

```sh
# Two catalogs: every pair judged between them, from any completed job in either direction, merged
crosscodex crosswalk <catalog-a> <catalog-b> --output crosswalk.csv

# One job: that job's verdicts
crosscodex crosswalk --job <job-id> --format json

# One catalog against every catalog it has completed jobs with (rows name the other framework)
crosscodex crosswalk <catalog-a> --all --output a-everywhere.csv

# Transitive: A to C derived through the hub catalog's controls (direction "derived"), plus the direct A to C rows ("direct")
crosscodex crosswalk <catalog-a> <catalog-c> --via <hub-catalog> --min-confidence 0.7
```

`--stage synthesized|analyzer` (default `synthesized`), `--min-confidence <0-1>`, `--type <type>` (repeatable) and `--include-non-viable` filter as in `results export`: the `synthesized` stage serves only the mappings synthesis judged viable unless `--include-non-viable` adds the pairs it filtered out (a flag the `analyzer` stage refuses, since analyzer mappings have no viability). `--type no_relationship` is refused: the relationship analyzer omits "no relationship" verdicts, so a crosswalk lists related pairs only.

Every format has these columns, in this order: `source_framework`, `source_id`, `source_label`, `source_parent`, `source_parent_label`, `source_context`, `source_title`, `source_text`, `relationship`, `confidence`, `direction`, `hub_id`, `hub_label`, `paths_supporting`, `paths_total`, `target_framework`, `target_id`, `target_label`, `target_parent`, `target_parent_label`, `target_context`, `target_title`, `target_text`, `jobs_judged`, `jobs_agreeing`, `other_verdicts`, `review`, `latest_job`, `source_node_id`, `target_node_id`.

- `*_label` columns hold the label the catalog publishes for a control (`source_parent_label` and `target_parent_label` for its parent), empty when it publishes none; `hub_label` is positional with `hub_id` (one label per hub control, `; `-joined, a hub control with no label leaves its slot empty) and is empty on rows that are not derived. Labels pass through the same spreadsheet and Markdown neutralising as every other cell.
- `relationship` is read from source to target (every word reads from the source to the target: `equivalent`, `subset of`, `superset of`, `is advanced by` (the target advances the source), `complements`, `partial`, `conflicts with`; a derived row whose composition has no named type reads `related (derived, type unknown)`). `direction` is `direct`, `derived` (through the hub controls in `hub_id`) or `reverse` (a target-to-source verdict with no named inverse, reported as stored).
- `source_title` and `target_title` are the control's own title and are empty when it has none (a sub-item such as `pl-2_smt.a.13` usually has none); a title is never borrowed from another control. `source_context` and `target_context` give the control's titled ancestors, root first, as `<title> (<label>)`, else `<title> (<identifier>)` (just `<title>` for an ancestor with neither, such as an ID-less group) joined by ` > ` (for example `Planning (PL) > System Security and Privacy Plans (PL-2)`); untitled ancestors are left out, and the cell is empty when no ancestor has a title.
- `review` flags verdicts a reviewer should check; it is empty when nothing is flagged and several notes are joined by `; `. A note only reports: the verdict, confidence and row are unchanged. The kinds are `one of <n> 'equivalent' targets for <id>: <ids>` (and `... sources for <id>: ...`), on direct rows, when one control is `equivalent` to several controls of the other catalog; `paths disagree: <relationship> via <hub id>, <relationship> via <hub id>`, on a derived row whose paths compose to different named relationships; and `'<relationship>' rests on <k> of <n> paths`, on a derived row whose named relationship is supported by fewer than half of its paths. When the job ran the critique stage, a kept verdict some critics rejected adds `critique split: <r> of <n> rejected — <model> s<N>: <first reject reason>`, one the critics rejected without veto adds `critique rejected: <r> of <n> rejected — <model> s<N>: <first reject reason>`, and one whose critique failed adds `critique failed: <f> of <n> votes invalid`; a vetoed verdict has no row. Notes are computed over the whole result, so every page of a large export agrees.
- A `--via` crosswalk has one `derived` row per source and target control pair, however many hub controls link them. `hub_id` lists every hub control on the pair's paths, sorted and joined by `; `. `paths_supporting` is the number of those paths whose composed relationship is the row's (all of them when the row reads `related (derived, type unknown)`) and `paths_total` the number of all the pair's paths, so `1` of `4` marks a weakly supported inference; both are `0` on rows that are not derived. The row's `relationship` is the one named relationship its paths agree on, ignoring paths that compose to no named type; `related (derived, type unknown)` when none do, and also when two paths give different named relationships (the `review` note says which).
- `jobs_judged` counts the completed jobs that judged the pair (a bidirectional job counts once), `jobs_agreeing` those whose verdict equals the row's once read source to target, and `other_verdicts` lists every other verdict, newest first, as `<word>@<confidence> (<job>)`. `latest_job` is the job that decided the row: the newest job's verdict. If one bidirectional job's two directions disagree, its higher-confidence verdict decides (then the greater relationship type) and the other direction appears in `other_verdicts`. On a `derived` row, `confidence` is the highest supporting path's, a path's being the product of its two legs' confidences; `jobs_judged` is the number of distinct jobs across every leg of every path, `jobs_agreeing` the distinct jobs across the legs of the supporting paths, and `latest_job` the newest deciding job among the supporting paths; `other_verdicts` is empty.
- Rows are grouped by source control, then target. Each side (sources, targets) is ordered by the controls' published sort-id only when every control on that side in the result has one, else naturally by identifier (digit runs compare numerically). `--min-confidence` and `--type` filter before that choice, so they can change which order a side uses.
- `--format csv` (default) starts with a UTF-8 byte order mark so spreadsheets read the encoding. Line breaks stay inside the quoted cell; terminal escapes and other control characters, bidirectional overrides and isolates, and tag characters are removed, while script joiners (ZWJ, ZWNJ) and other format characters are kept. A cell that would start with `=`, `+`, `-` or `@` gets a leading `'` so it is not run as a formula.
- `--format xlsx` writes an Excel workbook (needs `--output <file>.xlsx`: it is binary, so without `--output` the command refuses and says so). Sheet `crosswalk` has every row with the same columns, a frozen header and a filter; `provenance` lists the mode, stage, row count, skipped mappings, server version, generation time, catalogs, contributing job IDs (`job_id`) and selected job IDs (`selected_job_id`) as field/value rows; `disagreements` has the rows where `jobs_agreeing` is below `jobs_judged`, the ones to review first. Every cell is text, never a formula, and gets the same leading `'` rule as CSV. Cells are cleaned and keep line breaks as in CSV, and a cell is capped at the 32,767 characters a sheet cell holds: longer text is cut and ends with `…`.
- `--format md` writes a Markdown table with these columns and no provenance (use JSON or XLSX for that). Cell text is cleaned like CSV (terminal escapes and other control characters, bidirectional overrides and isolates, and tag characters are removed; script joiners are kept), then `&`, `<` and `>` are written as HTML entities and `\ [ ] ( ) ! * _` and the backtick are backslash-escaped, so uploaded text cannot form HTML, links, images or emphasis; `|` is written `\|`, and each line break is written `<br>` so a row stays on one line. Text over 200 characters is cut and ends with `…`; use JSON for the text exactly as stored (XLSX cuts a cell at 32,767 characters).
- `--format json` writes `{"provenance": {...}, "rows": [...]}`. Row keys are the column names; `confidence` (two decimals), `paths_supporting`, `paths_total`, `jobs_judged` and `jobs_agreeing` are numbers. `provenance` records the mode, stage, catalogs (with whether their names are job snapshots), `job_ids` (the completed jobs that judged at least one row of the result, after `--min-confidence` and `--type`; for a derived row, the jobs of every leg of every path), `selected_job_ids` (every completed job the request selected, a superset of `job_ids`: a job that was selected but produced no row appears only here), row count, mappings skipped because a control is gone, server version and generation time, so a result can be traced to its inputs.
- `--output <file>` writes to a file instead of stdout. stderr reports, for example, `184 rows from 1 job (2 selected)`: the rows came from one job and two completed jobs were selected (`job` is `jobs` unless the count is 1); when no completed job was selected for the catalogs the crosswalk is empty and stderr says which `crosscodex run start` to run, and when jobs exist but no row remains stderr suggests `--include-non-viable` and `--stage analyzer`. Large exports are read in pages of 1000 rows; if a job completes or is removed while paging, the command fails with "the crosswalk changed while paging" and you re-run it, so a file never mixes two job sets.

Crosswalks are read from the graph, which embedded mode does not run: connect to a `crosscodexd` daemon with `--endpoint <host:port>`, or the command exits with that advice.

Run `crosscodex --help` to see all available commands, or `crosscodex <command> --help` for command-specific usage.

### Embedded mode (no daemon)

With no endpoint set (no `--endpoint`, no `CROSSCODEX_ENDPOINT`, no `cli.endpoint`) and nothing listening on `localhost:50051`, the CLI starts a daemon inside its own process and talks to that. It needs only a development database, so it is the quickest way to try catalog import and inspection. It cannot run an analysis: `crosscodex run start` fails with an error that says to start `crosscodexd` and set `cli.endpoint`, and no job is stored. Crosswalks, graph queries and edge cleaning need the daemon too. See [Deployment Modes](#deployment-modes).

Embedded mode needs the binaries from step 1 on your `PATH`, plus Go and a container engine with Compose. Do not use it in the shell where you defined the `crosscodex` function in step 2 (run `unset -f crosscodex` first). It shares the steps for downloading, importing and inspecting catalogs, but sends them to the development database instead of the stack.

```sh
task dev:up          # PostgreSQL with AGE and pgvector on localhost:15432
```

`task dev:up` builds the database image, generates test certificates in `.test-output/certs/` and prints a DSN. The dev database requires mutual TLS, so copy the full DSN it prints:

```sh
<!-- secretlint-disable-next-line @secretlint/secretlint-rule-database-connection-string -- documentation example with dev-only credentials (user: postgres, password: integration, host: localhost) -->
crosscodex config set database.dsn "postgres://postgres:integration@localhost:15432/crosscodex_test?sslmode=verify-full&sslrootcert=.test-output/certs/ca.pem&sslcert=.test-output/certs/client.pem&sslkey=.test-output/certs/client-key.pem"
```

Then download the catalogs (step 3) and run `catalog import`, `catalog list`, `catalog inspect`, `catalog controls`, `catalog validate` and `prompt render` as in steps 5 and 6. When you are done:

```sh
task dev:down                          # removes the development database container
crosscodex config unset database.dsn  # stop pointing the CLI at it
```

## Upgrading

v0.0.1 was the first release. Every breaking change since (CLI flags and output, configuration keys, API fields, schema migrations that need manual steps) is listed here under the release that made it, with what to do.

**v0.0.2**

- **Local and smoke tasks ignore stack variables in your shell.** In v0.0.1, an exported `COMPOSE_PROJECT_NAME`, `CERTS_DIR`, `CROSSCODEX_GATEWAY_PORT` or `CROSSCODEX_*_VOLUME` made `task deploy:local*` and `task deploy:smoke*` act on the stack it named, and a teardown could delete that stack's data. They now always use their own names, port and certificates. If you relied on those variables to rename or move the local stack, that no longer works. While you still run v0.0.1, unset them first.
- **An unknown control ID is an error.** `results summary`, `export`, `candidates` and `debug` returned nothing, with exit code 0, for a control ID the job does not know, the bare identifier included (`--control ac-2`). The identifier now works when only one of the job's catalogs has it. An ID in neither catalog fails with `NotFound`, and an identifier in both fails with `InvalidArgument` and the full IDs to choose from. The same holds for `control_id` in `ListJobMappings` and `ListJobCandidates`. If you filtered by identifier in v0.0.1 and got nothing, run it again. `results debug` with a mapping ID needs the v0.0.2 CLI against a v0.0.2 server.
- **`database.ssl_mode` now takes effect.** v0.0.1 ignored it, so a deployment that set `verify-full` there and no `sslmode` in its DSNs could connect without TLS. The mode now applies to every database DSN, and to `backup.dsn`, that names no `sslmode`. A DSN that names a weaker mode is refused at startup, with its key: remove `sslmode` from that DSN, or lower `database.ssl_mode`. `verify-ca` and `verify-full` need `sslrootcert` in the DSN unless the system already trusts the server's CA. The compose stack sets all of this already.
- **A legal hold on a job covers what the job used.** In v0.0.1, `admin hold create --job` kept only the job's results: a scan could still purge its attestations and its catalogs. It now keeps those, and the signed import records of all the tenant's catalogs. If you have a job hold and `retention` purges on, upgrade before the next scan. A scan now reports more items as held.
- **Restoring a backup of a restored database no longer loses changes.** In v0.0.1, once you had restored a database with `--target-time`, a later backup of it kept that target. Restoring that backup without `--target-time` started normally but, with no error, left out every change made after the backup was taken. If you restored a database twice this way, check it for missing changes. The fix is in the `crosscodex-db` image, and it also restores backups you already have correctly.
- **The retention archive must be a separate store.** v0.0.1 accepted a `retention.archive` in the same directory or bucket as `storage.objects`, and a purge then deleted the only copy of each object. The configuration is now refused at startup, and so is one directory inside the other. Give the archive a directory or bucket of its own; if the old one was inside the object store, move its files there. The compose stack already keeps them apart.
- **A client certificate needs a common name (CN).** In v0.0.1, a certificate without one that matched an `auth.x509_mappings` entry by another field, such as its organization, could read every job in its tenant without being an admin. It is now refused, and the gateway logs why any certificate is refused. Issue a certificate with a CN to anyone who has none.
- **The gateway limits what it reads.** A caller with no client certificate is refused before its request is read, and no request may be much larger than `server.max_upload_size` (128 MiB by default). In v0.0.1 only streamed uploads had that limit, so raise it if you send larger documents in one message.
- **Building from source needs Go 1.27.5.** v0.0.1 needed Go 1.26. This includes `task deploy:local`, which builds the CLI.

**v0.0.1**

If you ran a development build, note these defaults changed before v0.0.1:

- **One critic, vetoing.** `analysis.critique` now defaults to `models: [critic]`, `samples_per_model: 1`, `allow_shared_panel_models: true` and `veto: true`, with a new prompt (`critique` 2.0.0) that judges the pair without the panel's verdict or justifications and asks for the reason before the verdict. A rejected verdict is no longer a mapping; list it with `results export --stage analyzer --include-vetoed`, or set `veto: false` to keep the old flagging behaviour. Results cached under the old prompt are not reused.
- **Every gateway config must define `critic`.** The shipped LiteLLM and Praxis configs and templates do, mapped to panel-3's model with reasoning left on. A gateway config of your own needs a `critic` alias, or set `analysis.critique.models` to aliases it has. Without it `crosscodexd` refuses to start when the gateway publishes its model list, and otherwise a job's critique stage fails at its model probe.
- **New variables for rendered gateway configs.** `OPENAI_COMPAT_CRITIC_MODEL` and `OLLAMA_CRITIC_MODEL` choose the critic's model (default: the third panel model).
- **Longer LLM timeout.** `deploy/config.yaml` sets `llm.timeout: 600`, `analysis.engine.task_timeout: 15m`, `analysis.engine.success_timeout: 30m` and `analysis.critique.max_tokens: 8192`, because a reasoning critic's call can take minutes.
- **EQUIVALENT needs every vote.** A mapping most of the panel, or one vote in a tie, called `EQUIVALENT` is now `CONTRIBUTES_TO`, so filters on `EQUIVALENT` return fewer mappings and none is lost. `crosswalk --via` rows through such a mapping can read `related (derived, type unknown)` instead of a named relationship, and one judged target-to-source is listed with direction `reverse` instead of as `equivalent`. `analysis.relationship.equivalent_min_agreement` (default 1.0) sets the share needed.

The changes made while CrossCodex was developed before the first release are kept in [Development history before v0.0.1](docs/pre-0.0.1-history.md). They matter only if you ran a development build.

## Architecture

CrossCodex is seven services in one Go module. `crosscodexd` runs them together in one process (role `all`, the layout v0.0.2 ships and tests end to end), or as separate processes selected with `--role` (see [Deployment Modes](#deployment-modes) for what is supported). Shared infrastructure lives in `pkg/` (`config`, `db`, `storage`, `natsbus`, `tlsconfig`, `authn`, `tenant`, `telemetry`, `llmclient`) and domain packages in `pkg/` (`analyzer`, `attestation`, `oscal`, `graphdb`, `vectordb`, `prompt`). The services are in `internal/`: `worker` (LLM task execution), `synthesis` (viability ranking and quality diagnostics), `graph` (compliance relationship graph), `analysis` (analysis engine), `catalog` (OSCAL catalog management), `gateway` (API gateway), `pipeline` (job orchestration), and the analyzer plugins (`internal/analyzer/`: `classify`, `embedding`, `relationship`, `requires`, `critique` and `artifacts`).

```mermaid
%%{init: {'theme': 'base', 'themeVariables': {
  'primaryColor': '#2f6dab',
  'primaryTextColor': '#1e1e1e',
  'primaryBorderColor': '#7c8ba1',
  'lineColor': '#7c8ba1',
  'edgeLabelBackground': '#eef2f8',
  'tertiaryColor': 'transparent',
  'tertiaryTextColor': '#7c8ba1',
  'tertiaryBorderColor': '#7c8ba1',
  'clusterBkg': 'transparent',
  'clusterBorder': '#7c8ba1',
  'titleColor': '#7c8ba1',
  'noteBkgColor': '#eef2f8',
  'noteTextColor': '#1e1e1e',
  'fontFamily': 'system-ui, sans-serif'
}, 'themeCSS': '.node .nodeLabel{color:#ffffff!important;fill:#ffffff!important;}'}}%%
flowchart TD
    subgraph external ["External Sources"]
        docs["Documents<br/>PDF, DOCX, HTML"]
    end
    subgraph processing ["Processing Pipeline"]
        ingestion["Ingestion Service<br/>Python + Docling<br/>separate repo"]
        catalog["Catalog Service<br/>Go + OSCAL"]
        analysis["Analysis Engine<br/>Go + Plugins"]
        llm["LLM Workers<br/>Go + AI Models"]
    end
    subgraph orchestration ["Orchestration"]
        synthesis["Synthesis<br/>Quality Ranking"]
        pipeline["Pipeline<br/>Go + NATS"]
    end
    subgraph datalayer ["Data Layer"]
        graphdb["Graph Store<br/>PostgreSQL + AGE"]
        vectordb["Vector Store<br/>pgvector"]
    end
    subgraph infra ["Infrastructure"]
        tenant["Tenant Isolation"]
        tls["TLS / mTLS"]
        authn["Authentication"]
        telemetry["Telemetry<br/>OpenTelemetry"]
        attestation["Attestation<br/>in-toto"]
    end
    docs -.-> ingestion -.-> catalog
    catalog --> analysis --> llm
    llm --> synthesis --> graphdb
    pipeline --> analysis
    pipeline --> synthesis
    graphdb --> pipeline
    analysis --> vectordb
    infra -.-> processing
    infra -.-> orchestration
    infra -.-> datalayer

    classDef sysA fill:#2f6dab,color:#ffffff,stroke:#7c8ba1
    classDef sysB fill:#1d7848,color:#ffffff,stroke:#7c8ba1
    classDef sysC fill:#7457b8,color:#ffffff,stroke:#7c8ba1
    classDef sysD fill:#2d747e,color:#ffffff,stroke:#7c8ba1
    classDef sysF fill:#5c6a82,color:#ffffff,stroke:#7c8ba1
    class catalog,analysis,llm sysA
    class synthesis,pipeline sysB
    class graphdb,vectordb sysC
    class tenant,tls,authn,telemetry,attestation sysD
    class docs,ingestion sysF
```

### Service Responsibilities

| Service             | Purpose                                            | Technology          |
|---------------------|----------------------------------------------------|---------------------|
| **Ingestion**       | Docling conversion; optional, own repo             | Python gRPC service |
| **Catalog**         | OSCAL parsing, ingestion output import, validation | Go                  |
| **Analysis Engine** | Host for analyzer plugins, DAG execution           | Go                  |
| **LLM Workers**     | Horizontally scalable LLM task execution           | Go                  |
| **Synthesis**       | Ranking, viability weighting, quality metrics      | Go                  |
| **Graph**           | openCypher queries via Apache AGE on PostgreSQL    | Go                  |
| **Pipeline**        | Job orchestration, state tracking, retry logic     | Go                  |

The Ingestion service lives in its own repository, [complytime-labs/crosscodex-ingestion](https://github.com/complytime-labs/crosscodex-ingestion). When `ingestion.address` is set, the gateway sends every upload except OSCAL JSON to it and the Catalog service imports the result as controls; without it, uploads are stored unchanged and the Catalog service imports only OSCAL JSON. See [Document ingestion](#document-ingestion).

### Deployment Modes

| Mode                                                                         | Status in v0.0.2           | What it is                                                                                                                                         |
|------------------------------------------------------------------------------|----------------------------|----------------------------------------------------------------------------------------------------------------------------------------------------|
| Embedded                                                                     | Supported, limited         | The CLI runs the services in its own process. Catalog import, list and inspect work; analysis, crosswalks, graph queries and edge cleaning do not. |
| Single host, compose, role `all`                                             | **Supported**              | One `crosscodexd` process plus PostgreSQL, NATS and an LLM gateway in containers, with mutual TLS. This is the layout to deploy.                   |
| Single host, LLM gateway Praxis (`LLM_GATEWAY=praxis`)                       | Experimental               | A spike on alpha software with known differences from LiteLLM; see [deploy/README.md](deploy/README.md#praxis-gateway).                            |
| Separate roles (`--role gateway`, `pipeline`, `worker`, `graph`)             | Implemented, not supported | The daemon starts each role, and the tests exercise them, but no deployment recipe ships for them.                                                 |
| Multi-host, external PostgreSQL and NATS clusters, FIPS 140 container images | Planned                    | Tracked in issue [#17](https://github.com/complytime-labs/crosscodex/issues/17). Nothing in v0.0.2 provides it.                                    |

- **Embedded** -- All services in one process with auto-bootstrapped mTLS. Requires PostgreSQL with AGE and pgvector extensions (start with `task dev:up`). Local filesystem for object storage. Catalog import, list, and inspect work for OSCAL JSON documents. Analysis does not run in embedded mode: `crosscodex run start` fails with an error that says to start `crosscodexd` and set `cli.endpoint`, and no job is stored. Run `crosscodexd migrate` before starting `crosscodexd` against a database. `crosscodexd` (default `--role=all`) bootstraps a DB pool and NATS client and runs the graph, worker, and gateway/pipeline roles together in one process; analysis result persistence is durable end-to-end at the library layer (`internal/pipeline`, `pkg/analyzer`).
- **Single host, compose** -- Full mutual TLS across all services (PostgreSQL, NATS, the LLM gateway, CrossCodex gateway). One-command bring-up via `task deploy:up` after populating `deploy/.env` and generating certificates with `task deploy:certs`; `task deploy:local` is the offline variant for trying it. The default LiteLLM gateway runs behind a stunnel sidecar to provide end-to-end mTLS. Every container drops all Linux capabilities (one-shot `backup-init` keeps the four it needs), runs with no-new-privileges and memory and pids limits, and all but `db-restore` have a read-only root filesystem. See [deploy/README.md](deploy/README.md) for setup, first-use CLI commands, and operations.

See [Service Runtime Guide](docs/dev/service-runtime.md) for the `--role` flag, role precedence, health-check wiring, the shared `nats.url` every split role must set, and gateway startup preconditions.

## Configuration

CrossCodex follows XDG Base Directory conventions:

```
$XDG_CONFIG_HOME/crosscodex/
  config.yaml                    # User-level defaults
  profiles/
    local.yaml                   # Single-node overrides
    distributed.yaml             # Cluster overrides
  credentials/                   # API keys, certificates (mode 0600)
  tenants/                       # Per-tenant configuration

Project directory:
  .crosscodex/
    config.yaml                  # Project-specific overrides
    prompts/                     # Custom prompt templates

Additional XDG directories:
  $XDG_DATA_HOME/crosscodex/
    prompts/                     # User prompt template layers
  $XDG_STATE_HOME/crosscodex/
    pki/                         # Embedded daemon auto-generated TLS certificates
    daemon.pid                   # Embedded daemon PID and port
```

The embedded daemon generates `pki/` on first use and replaces it whole when it is invalid or within a day of expiry; concurrent CLI invocations share one set. To use your own certificates instead, put `ca.pem`, `ca-key.pem`, `server.pem` (with a `localhost` SAN), `server-key.pem`, `client.pem` and `client-key.pem` in `pki/` without a `.fingerprint` file. The CLI then uses them as long as they verify and never replaces them; if they don't, it stops with the reason. Remove the directory to go back to a generated set.

The embedded daemon signs an attestation of every catalog import (see [Cryptographic Attestation](#cryptographic-attestation)). With `attestation.enabled: true` (the default) and neither `attestation.private_key_path` nor `attestation.public_key_path` set, it uses `pki/attestation-key.pem` and `pki/attestation-pub.pem`, which a generated set includes. A set you supply has no key pair, so either put an ECDSA key pair at those two paths, set both key paths, or set `attestation.enabled: false`; otherwise the daemon refuses to start and names the missing file.

### Configuration Resolution Order

Values merge in ascending priority (last wins):

1. Compiled defaults
1. System config (`/etc/crosscodex/config.yaml`)
1. System drop-ins (`/etc/crosscodex/conf.d/*.yaml`)
1. User config (`$XDG_CONFIG_HOME/crosscodex/config.yaml`)
1. User drop-ins (`$XDG_CONFIG_HOME/crosscodex/conf.d/*.yaml`)
1. Profile (`--profile local`)
1. Project config (`.crosscodex/config.yaml`)
1. Environment variables (`CROSSCODEX_*`)
1. CLI flags (highest priority)

### Key Configuration Examples

<!-- secretlint-disable @secretlint/secretlint-rule-database-connection-string -- the sample's database DSN comments are documentation examples with a placeholder password -->

```yaml
# LLM Gateway
llm:
  gateway_url: "http://localhost:4000"  # roles pipeline, worker and all refuse to start if this doesn't answer
  default_model: "qwen3:8b"
  timeout: 30  # seconds per LLM request; 0 means the 30s default. Raise it for a self-hosted server that loads models on demand or reasons before answering (see "Tuning a self-hosted model server" in deploy/README.md)
  probe_timeout: 0  # seconds for the per-job model probe, the first call to reach the model; 0 means llm.timeout. Raise it to cover a cold model load without stretching every analysis call's timeout (global-only)
  model_revisions:                      # alias → revision label, part of every result-cache key (global-only); change it to force cache misses. Required to cache an alias the gateway names only by itself, with no deployment ID
    default: "2026-11-01"

# Gateway request size (roles gateway and all)
server:
  max_upload_size: 134217728  # bytes, default 128 MiB: the largest document one upload may carry. A larger one, or a larger request of any kind, is refused with ResourceExhausted

# Storage (crosscodexd only: embedded mode always stores objects under its data directory)
storage:
  objects:
    backend: local                # local | s3; each tenant's objects go under its own <tenant>/ directory or key prefix
    base_path: /var/lib/crosscodex/objects  # local: required by crosscodexd, objects at <base_path>/<tenant>/
    bucket: ""                    # s3: required; objects at s3://<bucket>/<tenant>/
    region: ""                    # s3: optional; the AWS SDK's default region otherwise
    endpoint: ""                  # s3: optional; an S3-compatible server (path-style), e.g. MinIO

# Database
database:
  dsn: "${DATABASE_DSN}"          # app_user, e.g. postgres://app_user:example-password@localhost:5432/crosscodex
  migration_dsn: "${MIGRATION_DSN}"  # schema owner, used only by `crosscodexd migrate`, e.g. postgres://owner:example-password@localhost:5432/crosscodex
  ssl_mode: verify-full           # PostgreSQL sslmode for every database.*_dsn and backup.dsn that names none; a DSN that names a weaker one is refused. The default, prefer, connects without TLS when the server has none. A private CA goes in the DSN: ?sslrootcert=/path/to/ca.crt
  extensions: [age, vector]

# TLS (Global Default)
tls:
  mode: "mutual"                  # off | server-only | mutual. The default is "off", but every role that serves RPCs needs "mutual" with a CA (see "Transport security")
  ca: /etc/crosscodex/tls/ca.crt
  cert: /etc/crosscodex/tls/server.crt
  key: /etc/crosscodex/tls/server.key

# Attestation (roles all, pipeline and gateway, and the embedded daemon, refuse to start if an enabled scope's keys are missing or do not load)
attestation:
  enabled: true                   # false: jobs and catalog imports complete unattested (jobs: logged at startup)
  private_key_path: /etc/crosscodex/attestation-key.pem   # ECDSA (SEC1 "EC PRIVATE KEY")
  public_key_path: /etc/crosscodex/attestation-pub.pem    # PKIX "PUBLIC KEY" of the same key
  expiry_duration: 8760h          # layout validity; `results verify` rejects an expired layout
  storage_retries: 3              # retries of a failed attestation write, [0, 10]; global-only
  storage_retry_delay: 2s         # wait before each retry, [0, 1m]; global-only
  tenant_overrides:
    sandbox:
      enabled: false              # this tenant's jobs and imports run unattested

# X.509 client certificate -> tenant and roles. Required by roles all and
# gateway: the first mapping a certificate matches decides; a certificate that
# matches none is refused. Roles: admin, reviewer. Match fields are globs
# (cn, organization, org_unit, san_email, san_dns, san_uri), ANDed.
tenants:
  enabled: true                   # false: omit tenant (or set tenants.default_tenant); every caller is in tenants.default_tenant
auth:
  x509_mappings:
    - match:
        cn: "ops-admin"
        organization: "Acme"
        org_unit: "Engineering"
      tenant: acme-engineering
      roles: [admin]
    # A reviewer gets a certificate of their own: admin does not include
    # reviewer, and one certificate holding both would let one person apply a
    # cleaning pass and decide its findings.
    - match:
        san_email: "alice@acme.example"
      tenant: acme-engineering
      roles: [reviewer]

# Analysis
analysis:
  engine:
    task_timeout: 5m                     # (0, 30m]; fail a stage when neither its own results nor any worker progress arrive for this long; keep it above llm.timeout (deploy/config.yaml: 15m)
    success_timeout: 10m                 # (0, 24h], >= task_timeout, <= pipeline.stage_timeout; fail a stage (llm_unavailable) that receives only failed results for this long (deploy/config.yaml: 30m)
    progress_flush_interval: 10s         # (0, 1h]; how often a running stage's task progress is saved (global only)
    max_retries: 3                       # Redispatches of a failed task
    retry_backoff: 1s                    # Base delay before a redispatch
    retry_on_timeout: false              # Re-send a timed-out LLM call (it may already be billed); tenant-overridable via tenant_overrides
    max_truncated_rate: 0.05             # [0.0, 1.0]; stop a stage (llm_output_truncated) when more than this share of its tasks got no answer within max_tokens; 0 stops on any (global only)
    sequential_stages: true              # Run stages that could run together (relationship and requires) one after another, so the queue asks for one stage's models at a time; false runs them concurrently, for a server that holds all their models at once (global only)
  classification:
    enabled: true                 # Runs the classify analyzer; embedding needs it
    model: ""                     # Inherits from llm.default_model
    max_text_length: 2000
    temperature: 0.0
    max_tokens: 20
  embedding:
    enabled: true                        # Runs the embedding analyzer; needs classification; requires and relationship need it
    models: ["snowflake-arctic-embed2"]  # Embedding model names; storage is model-agnostic (see docs/dev/embeddings.md), switching models needs no schema migration
    max_chars: 1500                      # Max runes before truncation
    batch_size: 50                       # Controls per batch call
  relationship:                          # The analyzer whose results are a job's mappings
    enabled: false                       # Off in the compiled defaults (deploy/config.yaml turns it on); needs embedding and an enabled candidates generator
    models: []                           # Panel models, each a different alias; required when enabled (deploy/config.yaml: panel-1..3)
    allow_shared_panel_models: false     # Run although the panel has one alias, two aliases answer as one upstream model, or one's model is unknown; for single-model and offline stacks (global-only)
    confidence_weights:                  # Weight of each vote's reported CONFIDENCE in a mapping's confidence; each (0, 1], high >= medium >= low (global-only)
      high: 1.0
      medium: 0.67
      low: 0.33                          # Also used for a vote that reports no CONFIDENCE
    equivalent_min_agreement: 1.0        # Share of all panel votes that must say EQUIVALENT to publish it; below it the mapping is kept as CONTRIBUTES_TO; 0.66 accepts 2 of 3, 0.67 does not; (0, 1] (global-only)
  requires:
    enabled: false                       # Off in the compiled defaults (deploy/config.yaml turns it on); needs embedding and an enabled candidates generator; finds REQUIRES edges, which are not mappings
    models: []                           # Panel models, each a different alias; required when enabled (deploy/config.yaml: panel-1..3)
    allow_shared_panel_models: false     # As under relationship (global-only)
    samples_per_model: 1                 # Votes per model per pair; odd unless allow_even_samples
    allow_even_samples: false            # Allow an even samples_per_model
    sampling_temperature: 0.3            # [0, 2]
    max_tokens: 300                      # Max tokens per LLM reply
    consensus_threshold: 0.66            # [0.5, 1]; minimum confidence fraction
    max_error_rate: 0.34                 # [0, 1]; maximum fraction of votes that can fail
    max_source_chars: 1500               # Max runes of source control text
    max_target_chars: 800                # Max runes of target control text
  critique:                              # A critic re-reads each verdict relationship and requires accepted, from the two requirements alone, and drops (or, without veto, flags) the ones it rejects
    enabled: true                        # On by default; registered only while relationship or requires is enabled. false makes their verdicts final
    models: [critic]                   # Gateway aliases, each different; required when enabled. critic is one model whose reasoning the gateway leaves on
    allow_shared_panel_models: true      # true: a single alias, or aliases answering as one model, are accepted (the critique is a single-critic second pass). false: refused as under relationship (global-only)
    samples_per_model: 1                 # Votes per model per pair; odd unless allow_even_samples
    allow_even_samples: false            # Allow an even samples_per_model
    sampling_temperature: 0.3            # [0, 2]
    max_tokens: 300                      # Max tokens per LLM reply, reasoning included (deploy/config.yaml: 8192 for the reasoning critic)
    consensus_threshold: 0.66            # [0.5, 1]; a verdict is rejected when REJECT votes / valid votes reach it
    veto: true                           # true drops a rejected verdict (vetoed: no mapping, no edge; listed with --include-vetoed); false keeps it, flagged with outcome "rejected". Global-only
    max_error_rate: 0.34                 # [0, 1]; more failed votes than this fails the critique, which keeps the verdict
    max_source_chars: 1500               # Max runes of source control text
    max_target_chars: 800                # Max runes of target control text
  artifacts:                             # Extracts the artifacts (policies, procedures, records, mechanisms, ...) each control demands, as Artifact nodes linked to the control by DEMANDS edges
    enabled: false                       # Off unless true
    models: ["panel-1", "panel-2", "panel-3"]  # Gateway aliases of the panel; must not be empty when enabled. One LLM call per analysable control, model and sample
    samples_per_model: 1                 # Votes per model per control; positive
    sampling_temperature: 0.3            # [0, 2]; ignored (0 is used) when samples_per_model is 1
    max_tokens: 1000                     # Max tokens per LLM reply; one reply lists all of a control's artifacts
    max_text_chars: 1500                 # Max runes of control text
    fuzzy_threshold: 0.6                 # (0, 1]; token overlap at which two voters' artifact names count as the same artifact
  candidates:
    min_embedding_coverage: 0.8          # Minimum fraction of a job's non-section controls that have a statement and must have an embedding before candidate generation runs; below this, the candidate_generation stage fails the job (fail-closed)
    embed_model: "snowflake-arctic-embed2"  # Embedding model candidate generation reads; must be one of analysis.embedding.models
    max_per_source: 10                   # Candidate pairs kept per source control after rank fusion, and so the pairs each pair analyzer (requires, relationship) analyses per source; positive integer (default 10); each enabled semantic or lexical top_k must not exceed it
    generators:                          # Candidate generators; none by default, and with none enabled no candidate pairs are produced. Enabled generators are fused per source: each ranks its targets by score (best is 1; tied scores share the mean of the positions they span), a target's fused score is the sum of weight / (60 + rank) over the generators that found it, and the top max_per_source by fused score are kept (ties broken by target ID, ascending)
      - name: semantic                   # Most-similar controls by embedding
        enabled: true
        weight: 1.0                      # [0, 1] in rank fusion; 0 or unset means 1.0
        config:                          # Optional; unknown keys are rejected at load
          top_k: 10                      # Most-similar targets kept per source control; positive integer (default 10)
          min_similarity: 0              # Drop targets below this cosine similarity x 100; [0, 100] (default 0)
      - name: lexical                    # Targets ranked by BM25 over control text
        enabled: false
        weight: 1.0
        config:
          top_k: 10                      # Most-similar targets kept per source control; positive integer (default 10)
      - name: keyword                    # Targets whose text contains a keyword (case-insensitive substring)
        enabled: false
        weight: 1.0
        config:
          keywords: [policy, procedure]  # Non-empty list of non-empty strings; omit to use the built-in list below
          # Built-in list: policy, procedure, plan, program, framework,
          # establish, define, designate, inventory, baseline, register, catalogue, catalog, architecture,
          # strategy, governance, charter
      - name: level                      # Targets at a higher abstraction level; takes no config keys
        enabled: false
        weight: 1.0
  artifact_adjudication:                 # `crosscodexd admin adjudicate artifacts`
    enabled: false                       # The command refuses to run until true
    models: []                           # Panel models; required when enabled
    samples_per_model: 3                 # Votes per model per pair; odd unless allow_even_samples
    allow_even_samples: false            # Allow an even samples_per_model
    sampling_temperature: 0.3            # [0, 2]; 0 is used with one sample per model
    max_tokens: 200                      # Max tokens per panel reply
    consensus_threshold: 0.66            # [0.5, 1]; below it (or on a split) the pair is undecided
    max_error_rate: 0.34                 # [0, 1]; more failed votes than this fails the panel (0 disables)
    max_attempts: 5                      # Failed panels before a pair is abandoned
    lease_duration: 15m                  # How long a run holds each leased pair, and each verdict it or `decide` projects; must be positive even when enabled is false
    lease_batch: 10                      # Pairs leased per round trip
    panel_concurrency: 4                 # Completions in flight per pair
    retry_base_delay: 1m                 # Wait after a pair's first failed panel, doubling per failure
    retry_max_delay: 24h                 # Cap on that wait; at least retry_base_delay
  result_cache:                          # LLM result reuse across a tenant's jobs; needs attestation for the tenant
    enabled: true                        # Kill switch; per tenant via tenant_overrides. run start --no-cache skips lookups for one job
    lookup_batch_size: 1000              # [1, 10000]; cache keys per lookup query
    tenant_overrides: {}                 # tenant ID → {enabled, lookup_batch_size}

worker:
  max_abandoned_collections: 10000        # [1, 100000]; abandoned stages each worker remembers so it can drop their queued LLM tasks; raise it if more stages are abandoned within one stage_timeout; per worker host (global-only)
  max_in_flight: 1                        # [1, 256]; tasks each worker runs at once; match the model server's parallel slots, and keep llm.timeout covering the time a request queues there; cuts wall time, not LLM calls; per worker host (global-only)
  tasks_per_turn: 8                       # [1, 1024]; tasks a worker starts from one job before the next job with waiting tasks gets a turn (tenants take turns, then jobs within a tenant); lower is fairer to small jobs, higher swaps models less often (global-only)
  max_queued_bytes: 67108864              # [1 MiB, 1 GiB]; bytes of received tasks a worker holds to share out by turns; beyond it tasks wait in arrival order (global-only)

pipeline:
  stage_timeout: 24h                      # (0, 168h]; hard cap on each analyzer stage, which worker progress never extends; fails a stage whose task was lost; worker hosts must set the same or a larger value (they keep abandons that long)
  graph_materialize_timeout: 30m          # (0, stage_timeout]; how long a job's graph stage waits for a graph role to confirm the job's graph is written before failing the job (global-only)

graph:
  max_bulk_edges: 1000                    # Most edges per BulkCreateEdges request, range [1, 10000]; larger requests are rejected (global-only)
  max_similarity_catalogs: 100            # Most catalogs per SimilaritySearch request, range [1, 10000]; requests naming more are rejected (global-only)
  max_similarity_limit: 1000              # Largest per-catalog limit a SimilaritySearch request may ask for, range [1, 10000]; larger limits are rejected (global-only)
  addr: ""                               # host:port the standalone graph role listens on for the gateway (mutual TLS, target graph-server); required by role graph, empty otherwise (global-only)
  endpoint: ""                            # host:port the gateway role dials to reach the graph role (mutual TLS, target graph-client); required by role gateway, empty otherwise (global-only)

ingestion:                                # Document conversion service; see "Document ingestion"
  address: ""                             # host:port; empty = not configured (global-only)
  poll_interval: 2s                       # > 0 (global-only)
  convert_timeout: 10m                    # >= poll_interval (global-only)
  max_document_bytes: 52428800            # > 0; 50 MiB (global-only)

catalog:
  requirement_part_names: [statement]     # Ordered OSCAL part names that hold a control's requirement text; the first a control has wins; at least one, each an OSCAL token (global-only)
  llm_extraction:                         # LLM extraction of the controls of a document with no structure; see "LLM extraction of a document with no structure"
    enabled: true                         # Off: such a document is refused. On for any tenant: the gateway role needs the LLM
    model: default                        # LLM model alias that extracts controls; checked against the gateway's model list at startup
    chunk_chars: 4000                     # 1000-100000; characters of document text per LLM call
    max_chunks: 48                        # 1-200; most LLM calls one import may need; more is refused before any call
    max_controls_per_chunk: 200           # 1-1000; most controls one answer may hold
    max_tokens: 4096                      # 256-65536; most tokens one answer may use
    temperature: 0.0                      # 0-2
    max_stored: 256                       # 1-100000; most extraction records a tenant keeps; past it the oldest is deleted, and importing its document again calls the LLM again
    timeout_retries: 0                    # 0-3; times one chunk's call is re-sent after it outlasted llm.timeout; each re-send may bill the call again
    concurrency: 1                        # 1-16; chunks sent at once (global-only); match the model server's parallel slots, as for worker.max_in_flight
    timeout: 10m                          # 10s-2h; bounds one import's whole extraction (global-only)
    tenant_overrides: {}                  # <tenant>: any field above except concurrency and timeout

synthesis:
  confidence_threshold: 0.5               # Minimum confidence for viable mappings (see "Confidence" under "Read a job's mappings")
  max_mappings_per_control: 10            # Maximum mappings per source control
  viability:
    type_mismatch_factor: 0.8             # Penalty for different classification types
    skip_level_factor: 0.7                # Penalty for non-adjacent abstraction levels
    integral_to_factor: 1.1               # Boost for INTEGRAL_TO contribution type
  assessment:
    iqr_good: 20.0                        # IQR threshold for good embedding spread
    iqr_poor: 10.0                        # IQR threshold for poor embedding spread
    no_rel_high: 0.97                     # NO_RELATIONSHIP rate upper bound
    no_rel_low: 0.80                      # NO_RELATIONSHIP rate lower bound
    contested_warn: 0.20                  # Contested pairs warning threshold
    actionable_warn: 0.30                 # Actionable coverage warning threshold
```

<!-- secretlint-enable @secretlint/secretlint-rule-database-connection-string -->

#### Task retries

The collector retries a failed LLM task by the result code the worker reports. A rate limit that outlasts the gateway's own retries, and any other failure, are re-sent after `analysis.engine.retry_backoff` (doubling each attempt), at most `analysis.engine.max_retries` times, so one task makes at most (1 + `analysis.engine.max_retries`) × A upstream calls, where A is `1 + llm.max_retries` when `llm.gateway_mode` is false (the default), and otherwise 1 + the retries the gateway itself is configured with (the client makes one attempt per call and ignores `llm.max_retries`, as `deploy/config.yaml` sets `gateway_mode: true`). A task that timed out (the client's deadline, or HTTP 408 or 504 from the gateway or provider) is sent once unless `analysis.engine.retry_on_timeout` is true, because the provider may already have billed the call. A truncated answer (`max_tokens` too small) and a malformed payload are never re-sent: the same request fails the same way. `analysis.tasks.retried` counts re-sends by `cause` (`timeout`, `rate_limit`, `other`, `lost_result`).

A task result can also be lost: results travel on core NATS, which delivers at most once, so a NATS stall or reconnect can drop one. When the whole worker pool has sent no result or progress tick for `analysis.engine.task_timeout` while some of a stage's tasks are unanswered, nothing is running them (a task's LLM call must end within `task_timeout`), so the stage re-sends each unanswered task, logging `re-sending a task whose result never arrived` with its task ID. Each re-send uses one of the task's `analysis.engine.max_retries` attempts, counts in `retried` (cause `lost_result`) and costs one more LLM call: the lost answer never reached the result cache. The first answer to arrive counts; a late answer to the lost attempt is used if it is a success and ignored if it is an error. When an unanswered task has no attempts left, the stage fails with the idle-timeout error. A stage whose workers are all gone therefore fails after up to (1 + `max_retries`) × `task_timeout` (20m with the defaults) instead of `task_timeout`. While other stages or jobs keep the workers busy, a lost result is not re-sent until the pool goes quiet; `pipeline.stage_timeout` still bounds that wait. If a single task can outlast `task_timeout` (raise it then), a re-send can run alongside the original: at most `max_retries` extra calls per unanswered task, and copies still queued when the stage completes are dropped.

#### Document ingestion

The `ingestion` block points the gateway at the [crosscodex-ingestion](https://github.com/complytime-labs/crosscodex-ingestion) service, which converts PDF, HTML, DOCX and text to structured JSON.

```yaml
ingestion:
  address: ""                             # host:port of the ingestion service, for example ingestion.internal:8090; empty (default) = not configured, so documents that are not OSCAL JSON are rejected as before (global-only)
  poll_interval: 2s                       # > 0; how often a running conversion is checked (global-only)
  convert_timeout: 10m                    # >= poll_interval; longest wait for one document (global-only)
  max_document_bytes: 52428800            # > 0; largest document sent for conversion, 50 MiB by default; larger is refused before any call (global-only)
```

All four fields are global-only (no `tenant_overrides`): the service and its capacity are shared by every tenant. The connection follows `tls.targets.ingestion` merged over the global `tls` settings; a resolved mode of `off` dials plaintext (dev and tests only). `CROSSCODEX_INGESTION_ADDRESS` sets the address. A bad value fails config loading with a message naming the field.

- **Routing.** OSCAL JSON of any OSCAL model is stored unchanged, as before; every other document goes to ingestion. Known limitation: with ingestion configured, OSCAL XML and YAML also go to ingestion, so the advice to convert them with `oscal-cli` is no longer shown. Convert them to JSON first.
- **Shared storage.** Ingestion writes its output to storage the gateway also reads: the same directory at the same absolute path (`storage.objects.base_path`, which must exist) or the same S3 bucket (`storage.objects.bucket`). The gateway accepts only output inside the calling tenant's own path and refuses any other URI. The embedded daemon shares its data directory.
- **Structuring.** crosscodex-ingestion structures the document; crosscodex imports the output's elements by the IDs and groups the converter declares. Output without element roles (ingestion schema below 1.4), or of a schema major other than 1, is refused with `FailedPrecondition` and a message naming the accepted schema; convert the document again with a compatible ingestion service ([Which ingestion service to run](#which-ingestion-service-to-run)). The one exception is a document ingestion finds no structure in (schema 1.8 `structure_method: none`): its controls are extracted by an LLM under `catalog.llm_extraction` (below). No `catalog.structuring` setting exists any more; see "Upgrading".
- **Provenance.** A stored catalog's `source_uri` is the converted document's storage key, and its extractor is `crosscodex-ingestion` at the output's `schema_version`.
- **Groups.** Every import has the groups the converter declares: output with `group` elements produces group containers and a nested hierarchy, and output with none is flat. See [Import a structured source](#import-a-structured-source).
- **Errors.** The ingestion service's error text is logged on the server and never returned. The caller gets a generic message with an error reference, to give to an operator, who finds the cause in the server log.
- **Known limitation: orphaned output.** A conversion that fails, times out or is cancelled can leave files in the shared storage that CrossCodex does not remove. When the converted document is refused (`InvalidArgument`, `FailedPrecondition`) the gateway deletes the converted output, but when structuring or storing it fails with an internal error the output stays in the tenant's storage. With its attestation enabled, the ingestion service also writes a second object per conversion (`attestation.link`, next to the output), which CrossCodex never deletes. The ingestion service has no cancel or delete call, so CrossCodex cannot reclaim any of these; clear them from storage when it matters.
- **Cost.** A conversion can take minutes on CPU; `ingestion.convert_timeout` and `ingestion.max_document_bytes` bound it, and `crosscodex.ingestion.conversion.duration_ms` shows how long conversions take. Conversion makes no LLM calls; extracting the controls of a document with no structure does (`catalog.llm_extraction`, one call per chunk).

To try it locally, `task deploy:local INGESTION=1` (or `INGESTION=rustfs`) starts the service; see [deploy/README.md](deploy/README.md#document-ingestion-ingestion). How it works is in the [Service Runtime Guide](docs/dev/service-runtime.md#document-ingestion).

#### Which ingestion service to run

crosscodex requires a crosscodex-ingestion whose gRPC API (the `crosscodex/v1` `IngestionService`, `common.proto`) is wire-compatible with crosscodex's copy, and whose output uses schema major 1, minor 1.4 or later. The first is checked in CI by `task dev:proto:wire-compat`. The repositories release independently: no ingestion version matches a crosscodex version, and the `.proto` files need not be identical, only wire-compatible.

The schema minor decides what an import can do:

| Output schema                                                         | What crosscodex does with it                                                                      |
|-----------------------------------------------------------------------|---------------------------------------------------------------------------------------------------|
| 1.0 to 1.3 without element roles                                      | Refused: the output names no controls. `FailedPrecondition`, nothing stored                       |
| a major other than 1, or a `schema_version` that is not `MAJOR.MINOR` | Refused the same way                                                                              |
| 1.4 or later                                                          | Imported by the IDs and groups the converter declares                                             |
| 1.7 or later                                                          | Also states whether the conversion lost content, which the import prints                          |
| 1.8 or later                                                          | Also extracts the controls of a document with no structure with an LLM (`catalog.llm_extraction`) |

An unsupported schema is refused before anything is stored, with a message saying which `schema_version` the service sent (at most 32 characters of it) and which schema this crosscodex reads. The deploy stack runs the release named in `compose.ingestion.yaml` by default; [deploy/README.md](deploy/README.md#document-ingestion-ingestion) says how to run another release or an unreleased build.

#### Analyzer `enabled` settings

`analysis.classification.enabled`, `analysis.embedding.enabled`, `analysis.artifacts.enabled`, `analysis.requires.enabled` and `analysis.relationship.enabled` decide which analyzers a job runs. A disabled analyzer gets no job stage, never runs and makes no LLM calls. The defaults enable classification and embedding only, so a stock deployment classifies and embeds controls but produces **no mappings**: mappings come from the relationship analyzer, which is off until you set `analysis.relationship.enabled: true`, its `models`, and at least one enabled `analysis.candidates.generators` entry. The compose stack's `deploy/config.yaml` turns mapping on: it enables `relationship` and `requires`, each asking the gateway aliases `panel-1..3` once, with the `semantic` generator (see [deploy/README.md](deploy/README.md#what-an-analysis-runs-and-what-it-costs)). `crosscodex run status <job-id>` lists the analyzers a job runs and says when it has no relationship analyzer.

`analysis.critique.enabled` is the exception to "off until you enable it": it defaults to `true` but registers the `critique` stage only while `relationship` or `requires` is enabled (the daemon logs that it did not register it otherwise), so a stock deployment is unchanged. Turning it on or off therefore changes a job's analyzer set, and a job created under the other setting fails on resume as described below.

The configuration does not load if an enabled analyzer cannot run: embedding without classification, requires or relationship without embedding, or requires or relationship with no enabled candidate generator (it would analyse zero pairs). Each error names the setting to change.

A job runs the analyzers enabled when it was created. If they change before the job is resumed (after a daemon restart), the job fails before any analyzer runs, and no stage is left running. The error names each analyzer whose setting differs from when the job was created. A failed job is not resumed, so start a new job with `crosscodex run start --source <catalog-id> --target <catalog-id>`; to give it the analyzers the old job had, first change the settings the error names.

### Environment Variables

The CLI recognizes these environment variables:

| Variable              | Purpose                                    | Default              |
|-----------------------|--------------------------------------------|----------------------|
| `CROSSCODEX_ENDPOINT` | daemon address                             | `localhost:50051`    |
| `CROSSCODEX_COLOR`    | Force color output (`1`) or disable (`0`)  | Auto-detect (isatty) |
| `CROSSCODEX_LOGLEVEL` | Log level (`debug`/`info`/`warn`/`error`)  | `warn`               |
| `NO_COLOR`            | Disable color output (standard convention) | —                    |

### Daemon health check

Before each command the CLI asks the daemon for its health and waits at most `cli.health_timeout` for the answer (default `5s`, must be positive). A daemon that is busy, for example right after a job started, can answer more slowly than that. The error then says the daemon "did not answer its health check within 5s", that it may be busy, and to retry or raise `cli.health_timeout`. A refused connection is reported separately as "cannot connect to crosscodexd", with the endpoint sources to check (`--endpoint`, `CROSSCODEX_ENDPOINT`, `cli.endpoint`). The two are told apart by the RPC's error code.

### Verbosity

Persistent flags override the configured log level for a single invocation:

- `-v`, `--verbose` — set log level to `info` (repeat `-vv` for `debug`)
- `--debug` — set log level to `debug` (implies `--verbose`; wins if combined)

Precedence (highest first): `--debug`/`-vv` → `-v` → `logging.level`
(config file or `CROSSCODEX_LOGLEVEL`) → default `warn`. The resolved level
applies to both the CLI and the auto-started embedded daemon.

## Development

### Repository Structure

CrossCodex uses a Go monorepo with separate repositories for Python ingestion and TypeScript UI:

```
crosscodex/                      # Main monorepo
  api/proto/                     # Protobuf definitions
  pkg/                           # Public SDK packages
  cmd/                           # CLI and daemon binaries
  internal/                      # Service implementations
  deploy/                        # Deployment manifests (compose stack, see deploy/README.md)
```

### Prerequisites

The [Quick Start prerequisites](#prerequisites) cover building and running. To run the tests, add what the tasks you use need:

- **Container engine with Compose** (Podman or Docker) for the integration and e2e suites.
- **Venom** ([github.com/ovh/venom](https://github.com/ovh/venom)) for `task test:tooling`, `task test:e2e:venom` and `task test:stress:e2e`; **psql** and **pg_isready** for `task test:e2e:venom`; **jq** for `task test:e2e:venom:llm` and `task eval:crosswalk`.
- **Git LFS** only for `task test:integration:ingestion`, whose four test PDFs are LFS objects.

The Go version is the `go` line of [go.mod](go.mod). `task generate` runs `buf` with `go tool buf`, and `task dev:lint:proto` fetches `protolint` with `go run`, so neither needs installing.

### Build Commands

```bash
# Build all binaries into bin/
task build

# Unit tests (`task test` is an alias)
task test:unit

# Property-based tests only
task test:property

# Unit tests of the concurrency-heavy packages with the race detector
task test:race

# Every quality gate: lint, then unit tests, then the race tests
task check

# Lint
task lint

# Generate protobuf code (output in the gitignored api/gen/)
task generate
```

Integration, e2e, stress and tooling suites are separate tasks (below). Run `task --list` for all of them.

### Testing Strategy

| Test Type       | Framework                              | Task                                                                   |
|-----------------|----------------------------------------|------------------------------------------------------------------------|
| **Unit**        | Ginkgo v2 and Gomega (BDD)             | `task test:unit`                                                       |
| **Property**    | `pgregory.net/rapid`, inside Ginkgo    | `task test:property`                                                   |
| **Race**        | The unit specs, with the race detector | `task test:race`                                                       |
| **Integration** | Ginkgo and containers                  | `task test:integration:all`, or one `task test:integration:<name>`     |
| **E2E**         | Venom                                  | `task test:e2e:venom` (hermetic), `task test:e2e:venom:llm` (real LLM) |
| **Tooling**     | Venom                                  | `task test:tooling`                                                    |
| **Fuzz**        | Go native fuzzing                      | `task test:fuzz`, human-run only (see below)                           |

See [Sources of Test Material](docs/dev/test-sources.md) for where the catalogs, PDFs and HTML that evals and smoke runs use come from.

#### Fuzz Tests

Fuzzing is a human task: it saturates the machine, and coding agents must not run it.

`task test:fuzz` fuzzes every `Fuzz*` target for `FUZZ_TIME` each (default `10s`). It runs one worker per CPU core, so expect it to occupy the machine. Narrow it with `PKGS`, for example `task test:fuzz PKGS=./pkg/backup FUZZ_TIME=1m`.

`task test` already replays every target's seed corpus and committed `testdata/fuzz/` inputs, so known crashers are regression-tested on every run. CI does not fuzz pull requests or pushes, because fuzzing takes too long for a PR workflow. The nightly `Fuzz (nightly)` workflow fuzzes every target for 2m each, uploads any new crash inputs as the `fuzz-crashers` artifact, and (scheduled runs only) opens or comments on a "Nightly fuzz run failed" issue, which is closed by hand once a run passes. GitHub disables scheduled workflows in public repositories after 60 days without repository activity; re-enable it from the Actions tab.

#### Stress Tests

Gateway stress tests verify concurrent upload handling, resource limits, data integrity, and throughput under load.

```bash
# Run in-process stress tests
task test:stress        # alias for test:stress:unit
task test:stress:unit

# Run throughput benchmark
task test:stress:bench

# Run full-stack round-trip integration suite
task test:stress:e2e
```

**Build tag:** Stress tests compile only under `-tags stress` and are excluded from the default `task test` / `go build ./...` path.

**E2E requirements:** `task test:stress:e2e` requires a podman runtime (rootless mode). The taskfile sets `TMPDIR=/workspace/.test-output/buildtmp` for build scratch. The container storage driver is taken from your podman configuration (`storage.conf`), matching the rest of the integration suite; if your environment has no overlay support, select vfs via `storage.conf` or `STORAGE_DRIVER=vfs` rather than relying on the taskfile.

#### Embedded E2E Tests

Embedded daemon end-to-end tests exercise startup (PKI, migrations, tenant provisioning, mTLS server), a full catalog round-trip over the mTLS gateway, graceful shutdown, and error paths.

```bash
# Run the embedded daemon e2e suite (starts a PostgreSQL container)
task test:integration:embedded
```

**Build tag:** Embedded e2e tests compile only under `-tags integration` and require `TEST_DATABASE_DSN`; the suite skips cleanly when it is unset. The podman `TMPDIR` / storage-driver notes under **Stress Tests** apply here too (environment-only, not baked into the Taskfile).

#### Venom E2E Tests

Venom E2E suites exercise the `crosscodexd` daemon as a black box: they start the daemon and its PostgreSQL container, drive inline OSCAL through the mTLS gateway, and assert the resulting AGE graph.

```bash
# Run the hermetic E2E suite (Tier A, no LLM required)
task test:e2e            # alias for test:e2e:venom
task test:e2e:venom

# Run the opt-in suite that adds real LLM analysis (Tier B)
task test:e2e:venom:llm
```

**Tiers:** `test:e2e:venom` (Tier A) is hermetic and asserts the OSCAL-to-AGE structural surface without an LLM. `test:e2e:venom:llm` (Tier B) is opt-in and additionally spins up Ollama and LiteLLM to exercise real LLM analysis.

**Requirements:** both suites need `venom`, `psql`, and `pg_isready` on the host plus a podman (or docker) runtime; the LLM tier also needs `jq`. The podman `TMPDIR` / storage-driver notes under **Stress Tests** apply here too.

#### Tooling Tests

Venom suites in `test/tooling/` check the repo's own scripts and Taskfile behaviour: the e2e daemon is stopped before its database is torn down, and the deploy tasks fail with an actionable message when `deploy/.env` is missing. They need only `venom` and `task`, start no containers, and never touch your `deploy/.env`. CI runs them in the `e2e-venom` job.

```bash
task test:tooling
```

### Evaluating crosswalk quality

`task eval:crosswalk` measures how well a deployment's crosswalk analysis finds the cross-framework references that an OSCAL catalog itself cites (for example, the SP 800-53 controls SSDF lists for each of its tasks). It runs a small, fixed set of source controls through a gateway you already run, so its cost is set by the profile and by the size of the catalogs, as the cost notes under Limits explain. It is for tuning models, prompts and retrieval settings; it is not a CI gate. For what scores to expect from your own models, and how to check your own catalogs, see [Checking that your setup gives reasonable results](docs/validating-results.md).

```bash
task deploy:smoke:up OPENAI_COMPAT_HOST=<host:port>
task eval:crosswalk PROFILE=ssdf-to-sp800-53r5 LABEL=baseline
task eval:crosswalk PROFILE=ssdf-to-sp800-53r5 LABEL=new \
  BASELINE=.test-output/eval/crosswalk/ssdf-to-sp800-53r5/baseline/report.json
task deploy:smoke:down
```

Requires `jq` on the host (the runner reads job status with it). Variables: `PROFILE` (required), `LABEL` (default: UTC timestamp), `BASELINE` (an earlier `report.json`), `MODE=llm` (print only the summary line and errors), `NO_CACHE=1`, `JOB=<id>` (score an existing job instead of starting one; refused unless its catalogs are byte-identical to the profile's subset and target, see the [package README](test/eval/crosswalk/README.md#scoring-an-existing-job)), `LABEL_INPUT=1` (also dump both catalogs' controls for labelling; see "Labels" in the same README), `EVAL_TIMEOUT` and `EVAL_POLL` (seconds, defaults 86400 and 10; a mapping run on a local model takes hours). `EVAL_ENDPOINT`, `EVAL_CA`, `EVAL_CERT` and `EVAL_KEY` default to the `deploy:smoke:up` stack; set them to evaluate another gateway. The model, panel and retrieval come from the daemon's configuration; the eval has no model settings.

Shipped profiles (references are the resolved pairs the score uses):

| Profile | Source controls | References |
|---|---|---|
| `ssdf-to-sp800-53r5` | 10 SSDF tasks, every practice group | 36 |
| `sp800-171r3-to-sp800-53r5` | 10 SP 800-171r3 requirements, 8 families | 28 |

Each run writes `.test-output/eval/crosswalk/<profile>/<LABEL>/` with `report.md` (what the task prints), `report.json` and the raw exports. The report names the job, the catalog IDs, SHA-256 hashes of the profile and catalogs, and the tool's git commit (`-dirty` when it was built from a tree with uncommitted changes), plus each model's deployment hash and, for a profile that names a `references.csv`, that file's hash; each reference carries its citation. A run directory is never overwritten: reuse of a `LABEL` is an error.

Limits to keep in mind:

- The references are what a framework chose to cite, which is sparse. The report measures recall (how many cited pairs the analysis found or could reach) and is not proof of precision: a pair absent from the references may still be correct. Its Precision section reports the share of produced rows that share a base control with a reference row for the same source (the recall rule, in both directions) as a lower bound, and, when `test/eval/crosswalk/labels/<profile>.yaml` exists, the share of labelled rows judged related and how much of the output the labels cover (see the package README, "Labels").
- "Found exact" counts a reference when the analysis related its source control to the referenced target control, where a statement item the importer derives from a control (for example `sa-15_smt.b` from `sa-15`) counts for the control that contains it, on both sides. "Base" also credits a mapping to a control the profile's `base_level` rolls up to the same base as the referenced one: `root` (default) the outermost control of its tree, so an enhancement and its base control match; `parent` its immediate parent control; `none` no roll-up, so Base equals Exact. The report prints the level beside the Base figures. The source subset keeps each listed control's ancestor controls (with their params) as context, so the importer analyses them too and the run costs slightly more; only the listed controls are scored. Candidates are scored the same way as "reachable".
- The summary line and the report count chat calls only (`chat calls`: classify, relationship and requires), taken from `run status`; embedding calls are listed per analyzer in the report table and left out of that total. A figure is shown only when every analyzer's cache summary is attested and was run with the cache enabled or bypassed.
- Cost is not bounded by the profile; it has two parts. Figures are as measured on these runs, not guarantees. (1) Classify and embedding run over every control or item of both catalogs, so on a cold cache they dominate and do not depend on the profile: SP 800-53r5 plus the subset gave 2,290 classify tasks, 1,740 dispatched in the first SSDF run. The result cache keeps those results, so later runs mostly reuse them (the SP 800-171r3 run dispatched 44 of 2,339). (2) Relationship and requires tasks per analyzer are candidate pairs times the panel size (3), and candidate pairs are the decomposed source items times candidates per item, so the number of controls alone does not predict them. SSDF: 10 controls, 10 source items with candidates, 100 candidates, 300 tasks per analyzer. SP 800-171r3: 10 controls, 46 requirement items with candidates, 460 candidates, 1,380 tasks per analyzer (the imported subset has 59 rows, which include the 10 parent sections and other non-requirement rows that the analyzers skip). The chat calls the report counts are classify plus relationship plus requires dispatched (embedding excluded): 2,340 for SSDF and 2,804 for SP 800-171r3. Wall time on qwen3.8-flash-next behind an OpenAI-compatible server was about 3,650 s cold for SSDF and about 10,350 s for SP 800-171r3, which is relationship-bound (relationship and requires took about 10,250 s each).
- The result cache is on by default, because a crosswalk run otherwise re-sends thousands of classification calls that have nothing to do with the mappings being measured. A repeat of an unchanged configuration therefore reuses earlier relationship results; the report states how many, and agreement with a baseline is then labelled "not independent" because the two runs share answers. Use `NO_CACHE=1` (passes `--no-cache` to `run start`) to measure run-to-run variance, at the full chat-call cost.

To add a profile, see [test/eval/crosswalk/README.md](./test/eval/crosswalk/README.md).

### Contributing

See [CONTRIBUTING.md](./CONTRIBUTING.md) for development workflow, PR process, and coding standards.

## CI Security

All GitHub Actions workflows follow least-privilege principles:

- Default to no permissions (`permissions: {}`) with explicit per-job grants
- MegaLinter runs actionlint and other YAML-aware linters for workflow validation

## Security & Compliance

### Multi-tenant Isolation (Defense-in-Depth)

Every layer enforces tenant isolation independently:

| Layer            | Mechanism                                    | Purpose               |
|------------------|----------------------------------------------|-----------------------|
| **Gateway**      | mTLS client certificates, RBAC               | Identity verification |
| **Services**     | Request metadata validation                  | Context propagation   |
| **NATS**         | Tenant-scoped subjects and ACLs              | Message isolation     |
| **PostgreSQL**   | Row-Level Security policies                  | Data isolation        |
| **Object Store** | Tenant-prefixed paths, bucket policies       | Artifact isolation    |
| **Graph (AGE)**  | Separate graph per tenant                    | Traversal isolation   |

### Authentication Methods

| Method                | Use Case                            | How It Works                            | Status                   |
|-----------------------|-------------------------------------|-----------------------------------------|--------------------------|
| **X.509 (mTLS)**      | CLI, service-to-service, automation | Client certificate during TLS handshake | Supported                |
| **GSSAPI (Kerberos)** | Enterprise SSO, Active Directory    | Kerberos ticket via SPNEGO              | Planned, not implemented |
| **SAML**              | Web UI, browser SSO                 | SAML assertion from IdP                 | Planned, not implemented |

X.509 client certificates are the only way to sign in today. The GSSAPI and SAML authenticators refuse every request.

### Transport security (TLS)

`tls.mode` is `off`, `server-only` or `mutual`. The compiled default is `off`, but a daemon cannot run on it:

- Every `crosscodexd` role that serves RPCs (`all`, `gateway`, `pipeline` and `graph`) refuses to start unless its TLS target resolves to `mutual` with a CA configured (`tls.ca`, or the target's own override under `tls.targets`). These roles have no plaintext or server-only fallback, because clients are identified by their certificate. The `worker` role serves no RPCs.
- The embedded daemon the CLI starts uses mutual TLS too, with a certificate set it generates under `$XDG_STATE_HOME/crosscodex/pki`.
- The configuration accepts `off` and `server-only`, but they cannot run a serving role. For the connections a daemon makes, `off` is for development and tests only: a resolved mode of `off` makes the ingestion client dial plaintext.

**The health endpoint is the one plaintext listener.** The `graph`, `pipeline` and `worker` roles each serve `GET /healthz` over plain, unauthenticated HTTP on `health.addr`. It defaults to `:9091`, which is every network interface. The reply is a status only (`healthy`, or `unhealthy` with the name of the failing dependency); errors are logged, not returned. Set `health.addr` to a loopback address (`127.0.0.1:9091`) or an address on an internal network that only your orchestrator and monitoring can reach, and do not publish the port. Two split roles on one host need different `health.addr` values. The `gateway` and `all` roles serve `/healthz` on `server.addr` under the gateway's TLS instead, and ignore `health.addr`. `crosscodexd healthcheck` probes the right one for the role. See [Service Runtime](docs/dev/service-runtime.md#health-checks).

### Roles and job access

A certificate gets its tenant and roles from `auth.x509_mappings` (see [Key Configuration Examples](#key-configuration-examples)). The roles are `admin` and `reviewer`; neither includes the other. Whatever field a mapping matches, the certificate needs a common name (CN): it is the user's name, and a certificate without one is refused. Give each person a different CN, because certificates of one tenant that share a CN are one user. Every mapped certificate of a tenant is a user of that tenant, whatever its roles: today any user may import catalogs and start analysis jobs, and only the calls below that name a role check one. A finer authorization model is planned ([#288](https://github.com/complytime-labs/crosscodex/issues/288)).

A job belongs to the user who started it. An admin of the tenant may read, cancel and retry every job of the tenant; any other user only its own. Asking about another user's job answers exactly as for a job that does not exist (`NOT_FOUND`), so the answer does not reveal that the job exists. Reviewer calls are the exception: they act on any completed job of the tenant.

| CLI command | RPC | Who may |
|---|---|---|
| `catalog import` | `SubmitDocument`, `StreamDocument` | any user of the tenant |
| `catalog list`, `catalog inspect`, `catalog controls` | `ListCatalogs`, `GetCatalog`, `ListCatalogControls`, `SearchControls`, `GetControl` | any user |
| `catalog retire` | `RetireCatalogVersion` | `admin` |
| `run start` | `StartAnalysis` | any user; the job is theirs |
| `run status` | `GetJob` | the job's owner, or an `admin` |
| `run cancel` | `CancelJob` | the job's owner, or an `admin` |
| `run retry` | `RetryJob` | the job's owner, or an `admin` |
| (no command) | `ListJobs` | an `admin` lists every job of the tenant; anyone else, their own |
| `results summary`, `results export`, `results debug` | `ListJobMappings` | the job's owner, or an `admin` |
| `results candidates` | `ListJobCandidates` | the job's owner, or an `admin` |
| (no command) | `GetControlMappings` | any user; it lists the mappings of the jobs the caller may read |
| `crosswalk` | `GetCrosswalk` | any user; it draws on the completed jobs the caller may read (`--job` of another user's job finds nothing) |
| `prompt render` | `RenderPrompt` | any user from catalogs alone; with `--job`, the job's owner or an `admin` |
| `results review` | `GetReviewQueue` | `reviewer` or `admin`, for any job of the tenant |
| `results vote` | `SubmitVote` | `reviewer`, for any job of the tenant |
| `results determine` | `RecordDetermination` | `reviewer` who is an active registered reviewer, for any job of the tenant |
| `results query` | `QueryGraph` | `admin` |
| `admin cleaning run` / `findings`, `show` / `decide` | `EdgeCleaningService` | `admin` / `reviewer` or `admin` / active registered `reviewer` |
| `admin retention`, `admin hold` | `AdminService` (retention and legal-hold methods) | `admin` |

The owner rule is enforced twice: the gateway checks the caller before answering, and the `jobs` row-level security policy shows a non-admin only the jobs whose `created_by` is that user (`app.current_user`). For an admin of the tenant `pkg/db` leaves `app.current_user` unset, so the policy confines the admin to its tenant only.

### Unimplemented API methods

The protobuf files declare some methods the server does not implement. They answer with the Connect code `Unimplemented`, and no CLI command calls them. Do not build on them:

| Service                            | Not implemented                                                                                                                                                                  | Use instead                                                                                                                                                                                                                                                                                                                                                                                                                                                 |
|------------------------------------|----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|-------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `AdminService`                     | `CreateTenant`, `GetTenant`, `ListTenants`, `UpdateTenant`, `DeleteTenant`; `HealthCheck`, `GetServiceStatus`; `IssueCertificate`, `RevokeCertificate`, `ListCertificates`       | On the host: `crosscodexd admin tenant` and `crosscodexd admin identity` ([Tenant administration](docs/daemon-administration.md#tenant-administration)); the gateway's `Health` method or `/healthz`; the certificate tooling in [deploy/README.md](deploy/README.md#2-generate-tls-certificates). Only the retention and legal-hold methods (`ScanRetention`, `GetRetentionStats`, `ApplyRetentionPolicy`, `CreateHold`, `ReleaseHold`, `ListHolds`) work. |
| `FeedbackService`                  | `GetVotes`, `GetUserVotes`, `EscalateMapping`                                                                                                                                    | Escalating is a vote: `crosscodex results vote --vote escalate`. `results review` lists what needs review.                                                                                                                                                                                                                                                                                                                                                  |
| `PipelineService`                  | `GetJobTrace`                                                                                                                                                                    | `crosscodex run status <job-id>`; traces are in your OpenTelemetry backend ([Observability](#observability)).                                                                                                                                                                                                                                                                                                                                               |
| `GraphService` on the `graph` role | everything except `Traverse`, `Query` and `SimilaritySearch` (for example `GetNode`, `GetEdge`, `TemporalQuery`, `CreateNode`, `CreateEdge`, `BulkCreateEdges`, `SupersedeFact`) | Graph writes happen only through the materializers that follow the NATS events; read with `crosscodex results query`.                                                                                                                                                                                                                                                                                                                                       |
| Document ingestion                 | `source_uri` in `SubmitDocumentRequest` and `ConvertDocumentRequest`                                                                                                             | Send the document's bytes as `content`; `crosscodex catalog import <file>` does. A URL is never fetched.                                                                                                                                                                                                                                                                                                                                                    |

### FIPS 140 Support

CrossCodex supports dual builds (standard and FIPS) from the same source:

- **FIPS build**: BoringCrypto, approved cipher suites only (container image planned — Red Hat UBI base)
- **Standard build**: Go stdlib crypto (container image planned — distroless base)
- **Runtime enforcement**: `tls.fips.enabled: true` validates FIPS compliance

### Cryptographic Attestation

When attestation is enabled for a job's tenant (`attestation.enabled`, `attestation.tenant_overrides`), the pipeline records an in-toto attestation of the job in object storage under `attestation/<job-id>/` in the tenant's object store (for the `local` backend, `<storage.objects.base_path>/<tenant>/attestation/<job-id>/`), the prefix retention's `attestation` class collects:

- **Layout** (`layout.json`): signed before any analyzer runs; one step per enabled analyzer, then `synthesis` and `graph`.
- **Links** (`links/<step>.json`): one signed link per step. Every link records the job, `job:<tenant>/<job-id>`, with the SHA-256 of the job's stored config, and every layout step expects it, so an attestation cannot be passed off as another job's. An analyzer's link records the SHA-256 of its stored result and of the results it consumed; synthesis records every analyzer's result and its own output (the SHA-256 of the JSON of the result it computed, not of rows an auditor can read back from the database); graph records the synthesis output. `candidate_generation` has no link.
- **Bundle** (`bundle.json`): the layout and every link, stored only after the chain verifies. The job is `COMPLETED` only once it is stored.

The job fails instead of completing unattested. Every error names the step and object:

| Failure | Job | What to do |
|---|---|---|
| Layout or a link cannot be signed | Fails (the step's stage too, for synthesis and graph); a layout failure fails it before any analyzer runs | Fix the key pair and restart `crosscodexd`, then `crosscodex run retry --from-failure <job-id>` or start a new job. If you fixed it by rotating to a new key pair, start a new job: the links the job already stored were signed with the old key and no longer verify, so a retry fails |
| Object storage refuses a write after `attestation.storage_retries` retries | Fails | Fix storage, then `crosscodex run retry --from-failure <job-id>` or start a new job |
| A stored link is missing, does not verify, or is for another job on resume, or the chain does not verify | Fails, with every stored object left as it was; `run retry --from-failure` refuses it | Start a new job; check whether objects under `attestation/` were changed |

Publishing the bundle to the audit stream waits for the stream to store it: if it does not, the job fails (the stored bundle is kept, and `crosscodex run retry --from-failure` finalizes again). When attestation is disabled, no signer is built, no attestation object is written, and the daemon logs at startup that jobs are unattested.

Every catalog import (`crosscodex catalog import`, RPCs `SubmitDocument` and `StreamDocument`) of a tenant with attestation enabled is attested too, by the gateway (roles `all` and `gateway`) or the embedded daemon, with the same key pair as that tenant's jobs. So roles `gateway` and `all`, not only `pipeline`, need `attestation.private_key_path` and `attestation.public_key_path` whenever `attestation.enabled` is true (or set `attestation.enabled: false`); otherwise they refuse to start. It stores one signed in-toto link at `attestation/ingest/<document-id>` in the tenant's object store, where `<document-id>` is the `document_id` the import returns, the uploaded document's own storage key (today `documents/<uuid>.json`, so the link is `attestation/ingest/documents/<uuid>.json`). The link's step is `gateway.SubmitDocument` or `gateway.StreamDocument`; its material is `document://<tenant>/<document-id>` with the SHA-256 of the uploaded bytes as its digest; its product is `catalog://<tenant>/<catalog-id>`; its byproducts are `content_hash` (the same SHA-256 of the uploaded source bytes; for a converted document this differs from the catalog's own `content_hash`, which is the ingestion content hash), `trace_id`, `catalog_format` and `catalog_name` (always present; `attestation.include_byproducts: false` only drops the generator's `span_id`, `timestamp` and `hostname`). Conditional keys: `document_slug`, `version_label` and `version` appear only for an import into a document (`--document`), and `ingestion_mapping` (the mapping ID) with `ingestion_mapping_sha256` (the SHA-256 of the mapping file, read from the converted output whose mapping ID the catalog service checked against the one requested) only for an import converted through a mapping. If the link cannot be signed or stored, the import fails with `Unavailable`: the catalog was imported but not attested, and the message names the catalog and an error reference the daemon logged the cause under. Re-run the same import to attest it: the catalog ID derives from the content, so the catalog is updated in place.

To verify a job offline, copy its `bundle.json` out of object storage and run:

```sh
crosscodex results verify bundle.json --public-key deploy/certs/attestation-pub.pem --tenant <tenant> --job-id <job-id>
```

It checks that the bundle is bound to that job, the layout's signature and expiry, every link's signature, one link per layout step, and every digest one step passes to another, and prints the job's config digest the links record. It does not read the database.

When the signature does not verify, `results verify` says so first: a signature made by another key than `--public-key` (for example the deployment's attestation key was rotated or regenerated since the job ran) is reported as "not made by the key in --public-key" (`attestation.ErrUntrustedKey`), and a signature that does not match its content as "altered or damaged". Verify with the public key that was current when the job ran; the library's own cause follows after `Cause:`. `VerifyLayout` now returns `ErrUntrustedKey` (still wrapping `ErrVerificationFailed`) for a layout signed by another key, as `Verify` already did for a link.

See [Cryptographic Attestation Guide](docs/dev/attestation.md) for the attestation model, trace correlation, and how the pipeline builds the chain.

## Storage Architecture

PostgreSQL with extensions handles all data:

| Store          | Extension  | Purpose                                                     |
|----------------|------------|-------------------------------------------------------------|
| **Relational** | PostgreSQL | Job metadata, catalogs, classifications, tenant config      |
| **Graph**      | Apache AGE | Relationship graph, openCypher queries, temporal attributes |
| **Vector**     | pgvector   | Embedding similarity search                                 |

Additional storage:

| Store            | Technology     | Purpose                                                |
|------------------|----------------|--------------------------------------------------------|
| **Object Store** | Local FS / S3  | Documents, embeddings, attestation bundles             |
| **Message Bus**  | NATS JetStream | Audit trails, work distribution, service communication |

## Observability

### OpenTelemetry Integration

Built-in observability with OTLP export:

- **Traces**: Span per stage, span per LLM call, cross-service correlation
- **Metrics**: Job duration, LLM latency, worker utilization, queue depth
- **Logs**: Structured logging correlated to trace IDs. `crosscodexd` writes logs to stderr at `logging.level` (default `warn`) in `logging.format` (`text` or `json`, default `text`)

See [Telemetry Guide](docs/dev/telemetry.md) for configuration, Jaeger setup, metrics reference, and instrumentation status.

### Audit Trails

JetStream provides persistent audit streams:

| Stream        | Retention  | Content                                 |
|---------------|------------|-----------------------------------------|
| **Decisions** | Indefinite | Final compliance determinations         |
| **LLM Calls** | 90 days    | Full prompts, responses, model versions |
| **Events**    | 30 days    | Pipeline lifecycle, debugging           |

See [Audit Streams Guide](docs/dev/audit-streams.md) for provenance headers, message inspection, and trace correlation.

## Retention, Review and Administration

These commands have their own guides. Each lists the commands, options, roles needed and refusals.

- **[Data retention and legal holds](docs/retention-and-legal-holds.md)** (`crosscodex admin retention`, `crosscodex admin hold`). Expired data is archived and then purged per tenant, unless a legal hold covers it. `crosscodex admin retention scan --dry-run` previews a purge without changing data. Needs an admin certificate; purges need `database.purge_dsn` and `retention.archive` on the daemon.
- **[Mapping feedback](docs/mapping-feedback.md)** (`crosscodex results review`, `vote`, `determine`). Reviewers vote on a completed job's mappings and mark wrong ones invalid. Needs the `reviewer` role.
- **[Edge cleaning](docs/edge-cleaning.md)** (`crosscodex admin cleaning`). Finds redundant, contradictory and stale mapping verdicts, previews a retire plan, and records reviewer decisions. Nothing is deleted: retiring supersedes graph edges. Needs the daemon.
- **[Daemon administration](docs/daemon-administration.md)** (`crosscodexd migrate`, `crosscodexd admin ...`). Schema migration, retention scans, artifact reconciliation, backups, and tenant and identity administration, run on the daemon's host, and cron examples for scheduling them.

The user documentation index is [docs/README.md](docs/README.md).

## Uninstall

Remove what the flows you used created.

1. **Stop and remove the stacks.** Dropping volumes deletes the database, object store, and the attestation and TLS key volumes; keep a backup first if you need the data.

   ```sh
   task deploy:local:down VOLUMES=1   # the local stack from the Quick Start; also removes .local/crosscodex (its PKI and CA key)
   task deploy:down VOLUMES=1         # the production stack, if you brought it up with deploy:up
   task dev:down                      # the embedded-mode development database container
   ```

   Pass the same `INGESTION=`, `RETENTION=` and `LLM_GATEWAY=` values you used to bring a stack up (see [deploy/README.md](deploy/README.md)). For the production stack also delete `deploy/certs/` (its PKI) and, if you no longer need it, `deploy/.env`. `task test:integration:clean` removes every integration-test container and volume. Container images, built or pulled ([Run a published release](deploy/README.md#run-a-published-release)), stay in your container engine's storage; remove them with `podman image rm` (or `docker image rm`) when you no longer need them.

2. **Remove the binaries** from where you put them: `bin/` in the checkout (`task clean` removes it), or the directory you installed a download or a copy into, for example:

   ```sh
   rm -f ~/.local/bin/crosscodex ~/.local/bin/crosscodexd
   ```

3. **Remove configuration** (written by `crosscodex config set`):

   ```sh
   rm -rf "${XDG_CONFIG_HOME:-$HOME/.config}/crosscodex"
   ```

4. **Remove data** (the embedded daemon's object storage under `data/`, and prompt layers):

   ```sh
   rm -rf "${XDG_DATA_HOME:-$HOME/.local/share}/crosscodex"
   ```

5. **Remove state** (daemon PID, embedded TLS certificates and attestation keys, embedded NATS data):

   ```sh
   rm -rf "${XDG_STATE_HOME:-$HOME/.local/state}/crosscodex"
   ```

6. **Remove project-level configuration** (run in each directory where you ran `crosscodex project init`):

   ```sh
   rm -rf .crosscodex/
   ```

7. **Remove shell completions** (if you ran `crosscodex completion bash --install`):

   ```sh
   rm -f ~/.bash_completion.d/crosscodex
   ```

8. **Remove the checkout**, which holds the downloaded `catalogs/*.json`, `.test-output/` and the gitignored build output.

- **Issues**: [github.com/complytime-labs/crosscodex/issues](https://github.com/complytime-labs/crosscodex/issues)
- **Discussions**: [github.com/complytime-labs/crosscodex/discussions](https://github.com/complytime-labs/crosscodex/discussions)
- **License**: [Apache 2.0](./LICENSE)

### Related Projects

- [CrossCodex Ingestion](https://github.com/complytime-labs/crosscodex-ingestion) - Python document conversion service
- [CrossCodex UI](https://github.com/complytime-labs/crosscodex-ui) - React web interface
- [Docling](https://github.com/DS4SD/docling) - Document extraction library
- [Apache AGE](https://github.com/apache/age) - Graph extension for PostgreSQL
- [NATS](https://nats.io/) - Cloud native messaging system
- [in-toto](https://in-toto.io/) - Supply chain attestation framework
