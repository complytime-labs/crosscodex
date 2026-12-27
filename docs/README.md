# Documentation

Start with the [project README](../README.md): what CrossCodex is, the Quick Start and the configuration reference.

## Using CrossCodex

| Guide                                                          | What it covers                                                                                     |
|----------------------------------------------------------------|----------------------------------------------------------------------------------------------------|
| [Quick Start](../README.md#quick-start)                        | Install, bring up a local stack, import catalogs, run an analysis, read and export mappings        |
| [Deploying the compose stack](../deploy/README.md)             | Setup, TLS certificates, LLM gateway choice, backups, tenants, troubleshooting                     |
| [Checking your results](validating-results.md)                 | Test your models against known answers, what scores to expect, and how to sample your own mappings |
| [OSCAL mapping export](oscal-mapping-export.md)                | What `results export --format oscal-mapping` writes, leaves out and refuses                        |
| [Mapping feedback](mapping-feedback.md)                        | Reviewers vote on mappings and record determinations                                               |
| [Edge cleaning](edge-cleaning.md)                              | Find and retire redundant, contradictory and stale verdicts                                        |
| [Data retention and legal holds](retention-and-legal-holds.md) | Retention scans, purges, legal holds and their settings                                            |
| [Daemon administration](daemon-administration.md)              | `crosscodexd migrate` and `crosscodexd admin`: migrations, retention, backups, tenants, scheduling |
| [Development history before v0.0.1](pre-0.0.1-history.md)      | What changed during development, before the first release                                          |

## Maintaining CrossCodex

How it works and why. These are for contributors; start with the [contributing guide](../CONTRIBUTING.md) and [AGENTS.md](../AGENTS.md).

| Document                                                                     | What it covers                                                                       |
|------------------------------------------------------------------------------|--------------------------------------------------------------------------------------|
| [Design principles](dev/design-principles.md)                                | Graph model, result reuse, panels, identity and the defensive rules the code follows |
| [Service runtime](dev/service-runtime.md)                                    | Roles, startup preconditions, health checks, document ingestion                      |
| [Database migrations](dev/migrations.md)                                     | The baseline schema and how to author a migration                                    |
| [Cryptographic attestation](dev/attestation.md)                              | What is signed, and how a result is verified                                         |
| [Audit streams](dev/audit-streams.md)                                        | NATS JetStream audit trails and provenance headers                                   |
| [Telemetry](dev/telemetry.md)                                                | OpenTelemetry traces, metrics and logs                                               |
| [Embedding storage](dev/embeddings.md)                                       | Model-agnostic vector storage                                                        |
| [Catalog document versions](dev/catalog-versions.md)                         | The version lineage model and its limits                                             |
| [Retention lifecycle](dev/retention.md)                                      | How the retention engine works                                                       |
| [Backup and restore](dev/backup.md)                                          | The capture pipeline, manifest and consistency model                                 |
| [Edge cleaning internals](dev/cleaning.md)                                   | Signals, finding lifecycle and write order                                           |
| [Mapping feedback internals](dev/feedback.md)                                | Tables and rules behind votes and determinations                                     |
| [Feedback, cleaning and results spec](dev/feedback-cleaning-results-spec.md) | Design record with the rejected alternatives                                         |
| [Stage progress](dev/stage-progress.md)                                      | How `run status` counts finished tasks                                               |
| [Prompt rendering](dev/prompt-render.md)                                     | How `prompt render` rebuilds a job's prompt                                          |
| [Sources of test material](dev/test-sources.md)                              | Where evals and smoke runs get catalogs and documents                                |
| [Releasing](dev/releasing.md)                                                | The release workflow, the order to tag in, and what to do when a run fails           |
| [Running the smoke stack in a dev container](dev/podman-dev-container.md)    | Fixes for systemd-less containers                                                    |
| [Architectural decision records](dev/adr/index.md)                           | Decisions with their alternatives                                                    |
| [Crosswalk evaluation package](../test/eval/crosswalk/README.md)             | How the eval works and how to add a profile                                          |
