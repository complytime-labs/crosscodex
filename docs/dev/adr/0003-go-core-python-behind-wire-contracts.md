---
status: proposed
date: 2026-12-20
deciders: crosscodex maintainer
---

# Go core, with Python only behind wire contracts

## Context and Problem Statement

CrossCodex maps one standard onto another with LLM analysis. Most LLM tooling is written in Python, so the project keeps being asked why it is a Go service with its own orchestration when Langflow, LangChain or LlamaIndex already exist.

CrossCodex is built for people in regulated industries. They deploy onto hardened hosts, often with no network, and have to account for every dependency they install. Their auditors must be able to prove which inputs, config and direction produced a mapping. The LLM calls are a small part of that job, and an orchestration framework supplies none of the rest: tenant isolation, provenance, attestation and a measured quality score.

Python is already part of a deployment. Document conversion is a Python service built on Docling, kept in its own repository, and the default LLM gateway is LiteLLM. Both sit behind a network contract and are optional or replaceable. This decision covers the core, meaning the `crosscodexd` daemon and the `crosscodex` CLI.

Without a recorded decision each new framework reopens the argument, and the Python already in a deployment looks like an inconsistency when it is a deliberate boundary.

## Decision Drivers

- Portability to regulated hosts. The maintainer's judgement is that a Python runtime is hard to carry into these environments. The interpreter version, the virtualenv and the native wheels all have to match each host, and an offline install needs a mirrored package index.
- A dependency set small enough to review, with an SBOM a security team can read in one sitting.
- A single cryptography stack, so a FIPS build comes from the same source as the standard one.
- Every result has to trace back to versioned config, content hashes and a signed attestation.
- Tenant isolation that fails closed in the same process that builds the prompts, because catalog text is untrusted input.
- A change to how analysis runs has to hold the bars the crosswalk evaluation already meets.
- People who work in Python should still be able to integrate and contribute.

## Considered Options

- Option A: Go core, with Python only behind wire contracts (the status quo).
- Option B: Build the product on a Python LLM framework such as Langflow, LangChain or LlamaIndex.
- Option C: Write the service in Python with in-house orchestration and no framework.
- Option D: Keep the Go core and run the analysis stages in a Python sidecar.

## Decision Outcome

Chosen: **Option A**, because it is the only option that ships the core as a static binary with a FIPS build and a dependency set small enough to review. Regulated hosts need each of those, and the frameworks would only replace the orchestration.

None of the alternatives was built or trialled. The assessment is based on the scope each tool documents, which shows what a tool leaves out but says nothing about how well any of them performs. The descriptions were checked against each project's own documentation on 2026-12-21.

Python is still acceptable where it is the best tool, provided it ships as a separate release, sits behind a wire contract and runs outside the binaries this project attests. On the analysis path it must also be optional or replaceable. Offline tooling that produces data for the Go service to load (prompt text, model weights, labels) is acceptable on the same terms.

### Consequences

- **Positive:**
  - A release is a set of bare static executables for Linux and macOS, on amd64 and arm64, with a checksum file, so an air-gapped install amounts to copying files.
  - The module has 42 direct Go dependencies on 2026-12-20. The container images carry an SPDX SBOM and build provenance.
  - The FIPS build uses BoringCrypto from the same source, and `tls.fips.enabled` enforces it at run time.
  - The API is proto and Connect, so `buf` can generate a client in any language it supports, Python included.
- **Negative:**
  - This project maintains code a framework would have supplied: the LLM client, structured extraction, the prompt registry and the evaluation harness (`pkg/llmclient`, `pkg/llmextract`, `pkg/prompt`, `test/eval/crosswalk`).
  - The contributor pool is smaller, because most people who build LLM applications write Python.
  - No Python client is published. Until one is, a Python user has to generate a client from the protos, and the Connect library for Python is still in beta.
  - Python is still present in a deployment. LiteLLM is on the path every prompt takes, ingestion runs Docling when it is enabled, and the compose tooling uses podman-compose. The claim here is only that the binaries the project ships and attests contain no Python.
  - FIPS container images are planned and not shipped (issue #17). Today the FIPS claim covers the build; there is no FIPS deployment recipe yet.
- **Triggers to revisit:**
  - Someone runs the crosswalk evaluation with another stack, on the same profiles, and holds every bar already met. A measured result like that outranks this record.
  - A regulated deployment refuses LiteLLM. The alternative gateway, Praxis, is experimental today and would need to be made supportable.
  - Integrators keep asking for a Python client. Publishing a generated one is cheap and changes no analysis defaults.

## Pros and Cons of the Options

### Option A: Go core, with Python only behind wire contracts

- Good, because the shipped artifact needs no interpreter and no package index on the target host
- Good, because the code that isolates tenants, hardens prompt values (`pkg/promptsafe`) and signs attestations runs in one process, in one language
- Good, because nothing measured so far has to be measured again
- Bad, because orchestration and evaluation are ours to maintain
- Bad, because a Python developer cannot change the analysis stages without writing Go

### Option B: Build on a Python LLM framework

- Good, because chains, retries and model adapters come prebuilt, and many developers already know them
- Good, because a visual builder such as Langflow lets a non-programmer adjust a pipeline
- Bad, because a framework covers orchestration only. Isolation, provenance, attestation and evaluation would still have to be written, this time in Python around the framework
- Bad, because the core becomes an interpreter plus a large tree of transitive packages, which is the portability problem the first driver names
- Bad, because a pipeline that someone edits as a flow is harder to pin to one result than versioned config with content hashes
- Bad, because every evaluation figure would have to be measured again on the new stack

### Option C: Python service with in-house orchestration

- Good, because the contributor pool is larger
- Good, because embedding and reranking libraries could run in process
- Bad, because it has the same portability problem as Option B
- Bad, because it rewrites working, tested code for no expected gain in mapping quality. The score depends on prompts, models and thresholds, and nothing suggests it depends on the language of the orchestrator

### Option D: Go core with a Python analysis sidecar

- Good, because isolation and audit stay in Go while the analysis stages could use Python frameworks
- Bad, because analysis is the product, so Python lands on the mandatory path. Unlike ingestion, which can be switched off, or the gateway, which can be swapped, the sidecar could be neither removed nor replaced
- Bad, because untrusted catalog text and its prompt hardening would cross a process boundary and need enforcing on both sides
- Bad, because one pipeline would have two release trains and a provenance chain that spans them

## More Information

| Tool | Where it fits |
| --- | --- |
| DSPy | Offline prompt optimisation against the crosswalk score. It tunes a prompt's instructions and few-shot examples, which would then be ported into `pkg/prompt`. Not tried. The held-out catalog pair stays out of it, and an adopted prompt needs a full evaluation run. |
| sentence-transformers | Offline fine-tuning of a reranker, with past evaluation runs as hard negatives. Not tried. |
| promptfoo, Inspect | General evaluation harnesses. The crosswalk evaluation scores things specific to crosswalks (label merging, references, canonical forms), which these would need custom code for. |
| Temporal | Durable workflows. It would replace the NATS job model, which is an architectural swap. Revisit if job durability becomes a recorded problem. |
| Neo4j and other graph databases | The graph is a view rebuilt from relational tables, and callers depend on `pkg/graphdb.GraphDB`. A second driver would not touch them. PostgreSQL with AGE keeps one datastore to operate. |
| NIST OLIR, OpenCRE, SCF | Human-made mappings. OLIR and SCF publish them for fixed pairs of standards, and OpenCRE links each standard to a shared set of common requirements. They are baselines to measure against and do not replace analysis of a new pair. Check each source's licence before using it as labels: on 2026-12-21 the SCF site named two different Creative Commons licences. |
| LiteLLM | In use as the default gateway. It is operator-owned, runs in its own container, and the daemon reaches it over the OpenAI-compatible HTTP API. |
| Docling | In use inside the ingestion service, which is optional and released separately. |

Related material:

- [The Premise](../design-principles.md#the-premise-beat-a-single-human-pass-measurably) in the design principles, for why measurement decides.
- README: [Evaluating crosswalk quality](../../../README.md#evaluating-crosswalk-quality), [Deployment Modes](../../../README.md#deployment-modes) and [FIPS 140 Support](../../../README.md#fips-140-support).
- AGENTS.md, "Cross-repo contract", for the wire compatibility rules between this repository and crosscodex-ingestion.
