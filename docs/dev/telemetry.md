# Telemetry

This document covers configuring, reading, and extending OpenTelemetry instrumentation in CrossCodex.

## Overview

CrossCodex uses [OpenTelemetry](https://opentelemetry.io/) for distributed tracing, metrics, and structured log correlation. The `pkg/telemetry` package provides initialization, instrument factories, and correlation helpers. All signals export via OTLP (OpenTelemetry Protocol, gRPC or HTTP) to a collector such as Jaeger, Grafana Tempo, or the OpenTelemetry Collector.

An empty endpoint disables the signal entirely (no-op provider, no error). This means a local development setup with no collector configured runs without telemetry overhead.

## Configuration

Add an `observability` section to your CrossCodex config file:

```yaml
observability:
  endpoint: "localhost:4317"     # Shared OTLP endpoint for all signals
  protocol: grpc                 # grpc | http

  tracing:
    endpoint: ""                 # Per-signal override; empty = use shared endpoint
    protocol: ""                 # Per-signal override; empty = use shared protocol
    sample_rate: 1.0             # 0.0 to 1.0; defaults to 1.0 when endpoint is set

  metrics:
    endpoint: ""                 # Per-signal override
    protocol: ""                 # Per-signal override
    interval: "30s"              # Collection interval (Go duration format)
```

The resolution logic mirrors `pkg/tlsconfig`: per-signal fields override the shared default when non-empty. This lets you send traces to one backend and metrics to another if needed.

### Validation Rules

- `sample_rate` must be between 0.0 and 1.0 (inclusive).
- `protocol` must be `grpc` or `http`.
- `interval` must parse as a Go `time.Duration` (e.g., `30s`, `1m`, `500ms`).
- An invalid config causes `telemetry.Init` to return an error. The service will not start with a misconfigured telemetry pipeline.

## Initialization

Services call `telemetry.Init` at startup. This registers a global `TracerProvider`, `MeterProvider` and W3C TraceContext + Baggage propagator, wraps the default `slog` handler to inject trace IDs, and returns a shutdown function. `crosscodexd` calls it (service name `crosscodexd`) before building any resource, refuses to start if it fails, and runs the shutdown last so spans emitted while stopping are flushed. The `crosscodex` CLI does the same (service name `crosscodex`) before starting its embedded gateway, and flushes when the embedded daemon stops or fails to start:

```go
shutdown, err := telemetry.Init(ctx, cfg.Observability,
    telemetry.WithServiceName("crosscodex-catalog"),
    telemetry.WithServiceVersion(version.Version),
)
if err != nil {
    log.Fatalf("telemetry init: %v", err)
}
defer shutdown(ctx)
```

After `Init` returns, `otel.GetTracerProvider()` and `otel.GetMeterProvider()` return the configured providers. Package-level tracers created via `otel.GetTracerProvider().Tracer("crosscodex/pkg/mypackage")` produce real spans when an endpoint is configured and no-op spans otherwise.

### Service Instrumentation

Most packages only emit their own spans and metrics when their telemetry option is passed at construction. `crosscodexd`'s bootstrap (`cmd/crosscodexd/bootstrap.go`, `resources.go`) and the CLI's embedded mode (`cmd/crosscodex/embedded.go`) pass one to every service they build:

- Options that take providers (`WithTelemetry(tp, mp)` in `internal/*`, `pkg/analyzer`, `pkg/llmclient`) get `otel.GetTracerProvider()` and `otel.GetMeterProvider()`. Each package names its own tracer `crosscodex/<pkg path>` and uses the `crosscodex` meter.
- Options that take a `(trace.Tracer, metric.Meter)` pair (gateway, catalog, authn, attestation, db, natsbus, vectordb, graphdb, storage, the OSCAL parser) get `telemetry.Instrumentation("<pkg path>")`, which follows the same naming.
- `pipeline.NewProductionRegistry` and `pipeline.BuildCandidateRegistry` take providers and forward them to the analyzers, candidate providers and builtin candidate generators they construct.

A span's instrumentation scope therefore tells you which package produced it. Paths that are not instrumented, and why:

| Path                                                                       | Reason                                                               |
|----------------------------------------------------------------------------|----------------------------------------------------------------------|
| `db.NewMigrator`, `db.NewTenantPool`                                       | No telemetry option; they trace through the global provider directly |
| `storage.NewFromConfig`, `storage.NewArchiveFromConfig` (retention engine) | No option parameter                                                  |
| `prompt.NewRegistry`                                                       | Accepts providers but never uses them                                |
| `pipeline.NewCandidateGenerator` and its PG readers                        | No instrumentation                                                   |
| `pkg/analyzer/consensus` inside the requires analyzer                      | `Compute` takes no context, so its spans would be disconnected roots |
| `crosscodexd admin retention scan`                                         | One-shot command that does not call `telemetry.Init`                 |
| `crosscodexd admin reconcile artifacts`                                    | One-shot command that does not call `telemetry.Init`                 |
| `crosscodexd admin adjudicate artifacts`                                   | Passes the global providers to the adjudicator and verdict store but does not call `telemetry.Init`, so they stay no-op |
| `crosscodexd admin backup *`                                               | One-shot command that does not call `telemetry.Init`                 |
| `crosscodexd admin tenant *`                                               | One-shot command that does not call `telemetry.Init`                 |

## Traces

### How Spans Are Created

Each instrumented package creates spans on public method calls:

```go
var tracer = otel.GetTracerProvider().Tracer("crosscodex/pkg/mypackage")

func (s *Service) DoWork(ctx context.Context) error {
    ctx, span := tracer.Start(ctx, "mypackage.DoWork")
    defer span.End()

    span.SetAttributes(
        attribute.String("tenant.id", tenantID),
        attribute.String("operation.type", "classify"),
    )

    if err != nil {
        span.RecordError(err)
        span.SetStatus(codes.Error, err.Error())
        return err
    }
    span.SetStatus(codes.Ok, "")
    return nil
}
```

### Reading Traces in Jaeger

1. Start the Jaeger container from the integration test compose file:

   ```bash
   podman-compose -f test/compose.yaml --profile telemetry up -d jaeger
   ```

   This starts Jaeger all-in-one with OTLP gRPC on port 14317, OTLP HTTP on port 14318, and the query UI on port 16686.

2. Configure CrossCodex to export to Jaeger:

   ```yaml
   observability:
     endpoint: "localhost:14317"
     protocol: grpc
   ```

3. Open the Jaeger UI at `http://localhost:16686`.

4. Select the service name (e.g., `crosscodex-catalog`) from the service dropdown.

5. Each trace shows the full call chain. Key attributes to look for:

   | Attribute           | Meaning                                     |
   |---------------------|---------------------------------------------|
   | `tenant.id`         | Which tenant the operation belongs to       |
   | `messaging.subject` | NATS subject (for natsbus operations)       |
   | `storage.key`       | Object storage key (for storage operations) |
   | `db.operation`      | Database operation type                     |
   | `auth.method`       | Authentication method used (for authn)      |
   | `auth.success`      | Whether authentication succeeded            |

### Cross-Service Trace Propagation

Connect RPCs carry trace context in the W3C `traceparent` header. The gateway and pipeline servers install the `otelconnect` interceptor, which reads the global propagator registered by `telemetry.Init`.

NATS messages carry trace context in provenance headers instead. When a service publishes a message, `pkg/natsbus` injects the current trace and span IDs as `X-Trace-Id` and `X-Span-Id` headers. The subscriber reconstructs a remote `SpanContext` from these headers, so new spans created during message processing appear as children of the publishing span.

See [Audit Streams](audit-streams.md) for details on the provenance header system.

## Metrics

### Instrument Factories

`pkg/telemetry` provides thin wrappers that enforce the `crosscodex` meter namespace:

```go
counter, _ := telemetry.NewCounter("mypackage.operations.total")
histogram, _ := telemetry.NewHistogram("mypackage.duration_ms")
gauge, _ := telemetry.NewGauge("mypackage.pool.utilization")
intCounter, _ := telemetry.NewIntCounter("mypackage.errors.total")
```

All instruments are created under the `crosscodex` meter name, so they group together in metric backends.

For components whose telemetry option takes a `(trace.Tracer, metric.Meter)` pair rather than a provider pair (e.g. `gateway.WithTelemetry`, `db.WithTelemetry`), `telemetry.Instrumentation(component)` returns both: a tracer named `crosscodex/<component>` and the shared `crosscodex` meter, matching the naming convention provider-style packages use for their own tracer.

### Registered Metrics

| Metric                                  | Type             | Package            | Description                                                                                                                                                                                                                                                                                                                                                                                |
|-----------------------------------------|------------------|--------------------|--------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `natsbus.publish.total`                 | Int64Counter     | pkg/natsbus        | Total messages published, including worker progress ticks                                                                                                                                                                                                                                                                                                                                  |
| `natsbus.publish.duration_ms`           | Int64Histogram   | pkg/natsbus        | Publish latency in ms                                                                                                                                                                                                                                                                                                                                                                      |
| `natsbus.process.total`                 | Int64Counter     | pkg/natsbus        | Messages processed by subscriber handlers                                                                                                                                                                                                                                                                                                                                                  |
| `natsbus.process.duration_ms`           | Int64Histogram   | pkg/natsbus        | Subscriber handler execution duration                                                                                                                                                                                                                                                                                                                                                      |
| `db.queries.total`                      | Int64Counter     | pkg/db             | Total queries executed                                                                                                                                                                                                                                                                                                                                                                     |
| `db.query.duration_ms`                  | Int64Histogram   | pkg/db             | Query latency in ms                                                                                                                                                                                                                                                                                                                                                                        |
| `db.transactions.total`                 | Int64Counter     | pkg/db             | Total transactions started                                                                                                                                                                                                                                                                                                                                                                 |
| `db.pool.open_connections`              | Int64Gauge       | pkg/db             | Current open connections                                                                                                                                                                                                                                                                                                                                                                   |
| `authn.attempts.total`                  | Int64Counter     | pkg/authn          | Authentication attempts                                                                                                                                                                                                                                                                                                                                                                    |
| `authn.duration_ms`                     | Int64Histogram   | pkg/authn          | Authentication latency                                                                                                                                                                                                                                                                                                                                                                     |
| `graphdb.queries.total`                 | Int64Counter     | pkg/graphdb        | Graph driver calls by operation, status (ok or error) and result (ok, exists, not_found or error)                                                                                                                                                                                                                                                                                          |
| `graphdb.query.duration_ms`             | Int64Histogram   | pkg/graphdb        | Graph driver call duration in milliseconds by operation, status and result                                                                                                                                                                                                                                                                                                                 |
| `graph.events.total` | Int64Counter | internal/graph | Events the graph role handled, by `analyzer` (an analyzer name, or `catalog` for Control projection from `crosscodex.catalog.<tenant>.<catalog>.parsed`) and `status` (`ok`, `error`, or `skipped` for a stage event the graph has no handler for, such as the pipeline's own `synthesis` and `graph` stages, or `deferred` for a `relationship` or `requires` event of a job that runs the critique stage: the job's `critique` event writes the edges that survive its vetoes, since an edge cannot be deleted). `retry` is an event redelivered because an edge's endpoint node is not projected yet, `failed` an event that failed on its last delivery (a `failed` graph outcome was stored), `skipped` also a malformed subject or payload or a payload without an analyzer (terminated, logged at debug), and `rejected` an event whose subject tenant is not its provenance tenant (terminated, logged as a warning). For `catalog`, `error` covers a controls reader failure, zero stored controls and a node or edge write failure; the event is redelivered up to `nats.materialize.max_deliver` times, after which re-import the catalog. For `barrier` (a job's materialization barrier), `status` is `waiting` (the job still has events queued), `materialized` or `failed` (the outcome published), `expired` (dropped past its deadline), `error` (a count or publish failed; retried), `skipped` or `rejected` |
| `graph.materialize.duration_ms` | Float64Histogram | internal/graph | Time to materialize one event in milliseconds, by `analyzer` (including `catalog`) |
| `graph.materialize.edges_skipped.total` | Int64Counter     | internal/graph     | Edges the NATS subscriber skipped because an endpoint node was missing on the event's last delivery (earlier deliveries retry the event instead; a catalog projection skips at once), by `analyzer` (an analyzer name, or `catalog` for Control projection) and `edge.label`. Nonzero means the graph lacks edges until it is rebuilt; the warning log names the tenant, edge and endpoint IDs, and the `edge skipped: endpoint node missing` span event (on the `graph.materialize.<analyzer>` span, including `graph.materialize.catalog`, which carries `tenant.id`) names the edge and endpoint IDs |
| `graph.controls.list.total` | Int64Counter | internal/graph | Catalog controls reads by the graph role's `PGControlsReader` (the `controls` rows a `catalog` event projects into Control nodes), by `status` (`ok` or `error`). Each read is a `graph.controls.list` span carrying `catalog.id`, `tenant.id` (once the ctx tenant is resolved) and, on success, `controls.count` |
| `graph.controls.list.duration_ms` | Float64Histogram | internal/graph | Time to read one catalog's controls in milliseconds |
| `crosscodex.ingestion.conversions.total` | Int64Counter | internal/gateway/backend | Document conversions through the ingestion service, by `outcome`: `completed` (output stored and verified), `rejected` (refused before any RPC for size, source kind or tenant; or ingestion refused a mapped request; or ingestion failed the input as invalid or over one of its limits, `ERROR_CODE_INVALID_ARGUMENT` or `ERROR_CODE_RESOURCE_EXHAUSTED`), `failed` (ingestion reported any other terminal non-success status), `timeout` (`ingestion.convert_timeout` elapsed), `canceled` (the caller's context ended first), `error` (RPC, URI resolution or storage failure). Recorded only when `ingestion.address` is set |
| `crosscodex.ingestion.conversion.duration_ms` | Int64Histogram | internal/gateway/backend | Time from request to verified output in milliseconds, by the same `outcome`. Recorded only when `ingestion.address` is set |
| `crosscodex.catalog.llm_extraction.calls.total` | Int64Counter | pkg/llmextract | LLM calls made to find the controls of a document with no recognisable structure (`catalog.llm_extraction`), by `result`: `ok` (the response was accepted), `malformed` (it was not; the chunk is asked once more, and a second `malformed` fails the extraction) or `error` (the LLM call failed, including a call that outlasted `llm.timeout` and is then re-sent under `catalog.llm_extraction.timeout_retries`). Recorded only when the extractor is built with `llmextract.WithTelemetry`. The `llmextract.Extract` span carries `tenant.id`, `operation`, `llm.model` and the chunk, call, timeout-retry (`llm_extraction.timeout_retries`) and control counts, never document text |
| `crosscodex.catalog.llm_extraction.timeout_retries.total` | Int64Counter | pkg/llmextract | LLM extraction calls re-sent because the previous call for the same chunk outlasted `llm.timeout`, at most `catalog.llm_extraction.timeout_retries` per chunk (0, never, by default). Each is also one call in `calls.total`. A rising rate means the model server is too busy for `llm.timeout` |
| `crosscodex.catalog.llm_extraction.call.duration_ms` | Int64Histogram | pkg/llmextract | Duration of one LLM extraction call in milliseconds |
| `crosscodex.catalog.llm_extraction.inflight` | Int64UpDownCounter | pkg/llmextract | LLM extraction calls in flight, at most `catalog.llm_extraction.concurrency`; an up-down counter so concurrent calls add and subtract atomically |
| `crosscodex.catalog.structured.total` | Int64Counter | internal/catalog | Converted documents structured into controls, by `tier` (`source-ids` for output with roles below schema 1.4, `ingestion_mapping`, `ingestion_heading`, `ingestion_table` or `ingestion_pattern` for schema 1.4 output (named by its `metadata.structure_method`), or `none` before a structure was taken) and `result`: `structured` (a tree was built, before validation and storage), `roleless` (output below schema 1.4 with no element roles; refused with `FAILED_PRECONDITION`, nothing stored), `invalid_output` (the ingestion output could not be read), `invalid_items` (the items do not form a catalog tree), `mapping_mismatch` (the converted output names a different mapping than the import asked for; nothing stored). Unstructured schema 1.8 output (`structure_method` `none`), whose controls an LLM extracts, is counted under tier `llm_extract` with result `structured` (extracted and stored), `reused` (a stored extraction of the same recipe was used, no LLM call), `disabled` (no extractor wired, or `catalog.llm_extraction.enabled` false for the tenant), `refused` (the import asked for no extraction), `unnamed` (no catalog name), `too_many_chunks` (over `catalog.llm_extraction.max_chunks`), `no_controls`, `malformed` (the model's answer was unusable twice), `timeout` (`catalog.llm_extraction.timeout`), `call_timeout` (one call outlasted `llm.timeout`), `canceled` or `error`; every result but `structured` and `reused` stores nothing. The `catalog.ParseCatalog` span then carries `structure.tier` `llm_extract` |
| `crosscodex.catalog.llm_extraction.evicted.total` | Int64Counter | internal/catalog | Stored LLM extraction records evicted to keep a tenant within `catalog.llm_extraction.max_stored`, by `result`: `evicted` (a record was deleted) or `error` (the List or a Delete failed; the import still succeeded and the failure is logged once at warn level). A pass that deleted records also logs one INFO line (`tenant`, `evicted`, `max_stored`) |
| `storage.operations.total`              | Int64Counter     | pkg/storage        | Storage operations                                                                                                                                                                                                                                                                                                                                                                         |
| `storage.operation.duration_ms`         | Int64Histogram   | pkg/storage        | Storage operation latency                                                                                                                                                                                                                                                                                                                                                                  |
| `vectordb.searches.total`               | Int64Counter     | pkg/vectordb       | Vector similarity searches                                                                                                                                                                                                                                                                                                                                                                 |
| `vectordb.search.duration_ms`           | Int64Histogram   | pkg/vectordb       | Search latency                                                                                                                                                                                                                                                                                                                                                                             |
| `vectordb.embeddings.stored.total`      | Int64Counter     | pkg/vectordb       | Embeddings stored                                                                                                                                                                                                                                                                                                                                                                          |
| `vectordb.store.duration_ms`            | Int64Histogram   | pkg/vectordb       | Store latency                                                                                                                                                                                                                                                                                                                                                                              |
| `llmclient.completions.total`           | Int64Counter     | pkg/llmclient      | Completion requests                                                                                                                                                                                                                                                                                                                                                                        |
| `llmclient.completion.duration_ms`      | Int64Histogram   | pkg/llmclient      | Completion request duration                                                                                                                                                                                                                                                                                                                                                                |
| `llmclient.embeddings.total`            | Int64Counter     | pkg/llmclient      | Embedding requests                                                                                                                                                                                                                                                                                                                                                                         |
| `llmclient.embedding.duration_ms`       | Int64Histogram   | pkg/llmclient      | Embedding request duration                                                                                                                                                                                                                                                                                                                                                                 |
| `llmclient.errors.total`                | Int64Counter     | pkg/llmclient      | LLM client errors                                                                                                                                                                                                                                                                                                                                                                          |
| `llmclient.model_catalog.total`         | Int64Counter     | pkg/llmclient      | Gateway model catalog reads (`GET /v1/model/info`), by `success` |
| `crosscodex.pipeline.panel_checks`      | Int64Counter     | internal/pipeline  | Panel diversity checks by stage and `outcome`: `independent`, `shared`, `allowed` (shared or unknown, `allow_shared_panel_models` set), `unknown` (an alias's model is not named), `failed` (a probe call failed) |
| `pipeline.graph_materialize.waits.total` | Int64Counter | internal/pipeline | Graph stage waits for the graph role to confirm a job's graph is written, by `tenant.id` and `outcome`: `materialized`, `failed`, `timeout`, `not_sent` (the barrier could not be sent), `interrupted` (cancel or shutdown) |
| `pipeline.graph_materialize.wait.duration_ms` | Float64Histogram | internal/pipeline | Graph stage wait for the graph role's answer, by `tenant.id` and `outcome` |
| `crosscodex.critique.verdicts`          | Int64Counter     | internal/analyzer/critique | Critiqued verdicts by `outcome`: `upheld`, `split`, `rejected`, `vetoed`, `failed` |
| `crosscodex.critique.duration_ms`       | Float64Histogram | internal/analyzer/critique | Time to build the critique tasks or aggregate their votes, by phase |
| `analysis.tasks.retried`                | Int64Counter     | internal/analysis  | Task re-sends by the collector, by `cause`: `timeout` (only with `analysis.engine.retry_on_timeout`), `rate_limit`, `other`, or `lost_result` (a task re-sent because the whole pool was silent for `analysis.engine.task_timeout` while its result was missing, see [audit-streams.md](audit-streams.md#task-results-lost-messages-and-re-sends)). Truncated answers and invalid payloads are never re-sent, so never counted |
| `analysis.tasks.failed`                 | Int64Counter     | internal/analysis  | Tasks that failed for good, after any retries, by `reason` (`analysis.FailureReason`: `timeout`, `output_truncated`, `rate_limited`, `invalid_payload`, `audit_failed`, `tenant_mismatch`, `llm_error`, `invalid_result`, `redispatch_failed`, `other`) and `model` (the alias the task was sent to; `""` for the default model). Both are bounded: reasons by the closed set, models by the configured aliases. The same counts per stage are in `run status` ("Failed tasks") |
| `analysis.progress.flushes.total`       | Int64Counter     | internal/analysis  | Writes of a stage's task progress to `job_stage_progress`, by `outcome` (`ok`, `failed`). One every `analysis.engine.progress_flush_interval` while a stage has new events, and one when it ends. A failed write keeps its counts for the next one; a failed final write marks the completed stage's output `progress_stale` |
| `analysis.progress.flush.duration_ms`   | Float64Histogram | internal/analysis  | Duration of one stage progress write |
| `analysis.collections.no_success`       | Int64Counter     | internal/analysis  | Collections failed because their tasks kept failing with no successful result for `analysis.engine.success_timeout`, by `task_type`. Each one also counts in `analysis.collections.abandoned`, and its stage fails with error class `llm_unavailable` |
| `analysis.collections.abandoned`        | Int64Counter     | internal/analysis  | Collections that ended without every expected result (idle timeout, `pipeline.stage_timeout`, job cancellation, failed dispatch), or completed after re-sending a lost task, by `task_type` and `outcome`: `published` when the abandon control message went out, `publish_failed` when it did not, in which case workers still run the collection's queued LLM tasks (see [audit-streams.md](audit-streams.md#control-messages-abandoned-collections)) |
| `worker.errors`                         | Int64Counter     | internal/worker    | Worker errors by `task_type` and `error_category`. `invalid_control_message` counts abandon control messages the worker dropped as malformed (`task_type` is `unknown`). `progress_publish_error` counts worker progress ticks (`crosscodex.workers.progress`) that failed to publish: the task result was published, but collections waiting on the pool can hit `analysis.engine.task_timeout` while it is busy (see [audit-streams.md](audit-streams.md#exception-the-worker-progress-signal)). `publish_error` counts task results (success or error) that failed to publish, or that the NATS server did not confirm twice; the stage re-sends such a task once the pool is silent                |
| `worker.tasks.dropped`                  | Int64Counter     | internal/worker    | Tasks a worker dropped before any LLM call, by `reason` and `task_type`. `abandoned`: the task's collection was abandoned (see [audit-streams.md](audit-streams.md#control-messages-abandoned-collections)); the task got no result and no progress tick. `worker_stopping`: the task was queued for one of the `worker.max_in_flight` slots when the worker stopped, so it never ran and got no result from this worker |
| `worker.abandoned_collections`          | Int64Gauge       | internal/worker    | Abandoned collections the worker remembers, recorded whenever the count changes (an abandon added, the oldest evicted, or expired entries removed when a task or abandon is checked); at most `worker.max_abandoned_collections`, each kept for `pipeline.stage_timeout` |
| `worker.queue.tasks`                    | Int64Gauge       | internal/worker    | Tasks the worker has received and not yet started, recorded on every change. They wait in one queue per (tenant, job) and start by turns (`worker.tasks_per_turn`); see the package doc of internal/worker, "Sharing the Worker Between Jobs" |
| `worker.queue.bytes`                    | Int64Gauge       | internal/worker    | Message bytes (subject, headers, payload) of those tasks, at most `worker.max_queued_bytes` unless one task alone exceeds it. At the bound, further tasks wait unshared in the NATS client's pending queue: raise the bound if it stays there while small jobs wait |
| `synthesis.executions.total`            | Int64Counter     | internal/synthesis | Synthesis executions                                                                                                                                                                                                                                                                                                                                                                       |
| `synthesis.errors.total`                | Int64Counter     | internal/synthesis | Synthesis errors by category                                                                                                                                                                                                                                                                                                                                                               |
| `synthesis.duration_ms`                 | Float64Histogram | internal/synthesis | Synthesis execution duration                                                                                                                                                                                                                                                                                                                                                               |
| `synthesis.pairs.ranked.total`          | Int64Counter     | internal/synthesis | Pairs ranked                                                                                                                                                                                                                                                                                                                                                                               |
| `synthesis.viability.updates.total`     | Int64Counter     | internal/synthesis | Viability database updates                                                                                                                                                                                                                                                                                                                                                                 |
| `backup.operations.total`               | Int64Counter     | pkg/backup         | Backup commands by `operation` (`run`, `list`, `verify`, `restore`) and `result` (`ok`, `error`)                                                                                                                                                                                                                                                                                           |
| `backup.step.duration_ms`               | Float64Histogram | pkg/backup         | Duration of each store's capture during `backup run`, by `store` (`postgres`, `objects`, `nats`)                                                                                                                                                                                                                                                                                           |
| `backup.bytes.total`                    | Int64Counter     | pkg/backup         | Bytes captured per store during `backup run`, by `store`; recorded only on that step's success                                                                                                                                                                                                                                                                                             |
| `backup.verify.failures.total`          | Int64Counter     | pkg/backup         | Integrity problems found by `backup verify` (manifest issues plus WAL `FAILURE` checks), summed per call; not recorded when zero                                                                                                                                                                                                                                                           |
| `backup.staleness_seconds`              | Float64Gauge     | pkg/backup         | Age of each store's newest backup point in seconds, by `store`; absent (not zero) when no complete point exists                                                                                                                                                                                                                                                                            |
| `db.tenant_admin.operations.total`      | Int64Counter     | pkg/db             | Tenant administration calls by `operation` (`provision`, `set_status`, `list`, `get`, `import`, `list_retention_tenants`, `delete_tenant`, `restore_tenant`, `hide_tenant`, `unhide_tenant`, `add_reviewer`, `delete_reviewer`, `restore_reviewer`, `hide_reviewer`, `unhide_reviewer`, `list_reviewers`, `trace`, `export_identity_events`) and `result` (`ok`, `error`) |
| `db.tenant_admin.duration_ms`           | Float64Histogram | pkg/db             | Duration of each tenant administration call in milliseconds, by `operation` |
| `artifacts.adjudications.total` | Int64Counter | internal/analyzer/artifacts | Adjudicated SAME_AS pairs by `outcome` (`confirmed`, `rejected`, `undecided`, `failed`, `abandoned`, `expired`, `dissent`, `stale`, and for projections `fenced` and `busy`). Totals of the other outcomes equal leased pairs only for runs that finish; a run that stops early (LLM outage or cancellation) leaves its in-progress pair uncounted |
| `artifacts.adjudicate.panel.duration_ms` | Int64Histogram | internal/analyzer/artifacts | LLM panel duration per pair in milliseconds |
| `artifacts.adjudicate.completions.in_flight` | Int64UpDownCounter | internal/analyzer/artifacts | LLM completions in flight |
| `artifacts.verdictstore.operations.total` | Int64Counter | internal/analyzer/artifacts | Verdict store calls by `operation` and `status` (`ok`, `error`) |
| `artifacts.verdictstore.operation.duration_ms` | Int64Histogram | internal/analyzer/artifacts | Verdict store call duration in milliseconds, by `operation` and `status` |
| `cleaning.findings.total` | Int64Counter | pkg/cleaning | Findings an edge-cleaning apply wrote, by `signal` and `action` |
| `cleaning.operation.duration_ms` | Float64Histogram | pkg/cleaning | Cleaning engine call duration in milliseconds, by `operation` (`preview`, `apply`, `resume`, `list_findings`, `get_finding`, `decide`, `reproject`) and `outcome` (`ok`, `error`); its count is the operations counter |
| `cleaning.findings.pending` | Int64Gauge | pkg/cleaning | Findings in the tenant's review queue (status `pending`), by `tenant.id`; set after a successful apply or decision |
| `cleaning.findingstore.operations.total` | Int64Counter | pkg/cleaning | Finding store calls by `operation` and `status` (`ok`, `error`) |
| `cleaning.findingstore.operation.duration_ms` | Int64Histogram | pkg/cleaning | Finding store call duration in milliseconds, by `operation` and `status` |
| `feedback.votes.total` | Int64Counter | internal/feedback | Mapping votes recorded, by `vote_type` |
| `feedback.operation.duration_ms` | Float64Histogram | internal/feedback | Feedback service call duration in milliseconds, by `operation` (`submit_vote`, `review_queue`, `record_determination`, `reproject`) and `outcome` (`ok`, `error`); its count is the operations counter |
| `feedback.reviews.unprojected` | Int64Gauge | internal/feedback | Mapping determinations recorded but not yet applied to the graph, by `tenant.id`; set after each projection |
| `feedback.store.operations.total` | Int64Counter | internal/feedback | Feedback store calls by `operation` and `status` (`ok`, `error`) |
| `feedback.store.operation.duration_ms` | Int64Histogram | internal/feedback | Feedback store call duration in milliseconds, by `operation` and `status` |
| `crosscodex.gateway.auth.failures.total` | Int64Counter     | internal/gateway   | Rejected requests by `reason`: `no_tls`, `auth_failed`, `tenant_inactive` (suspended or not provisioned), `tenant_status_error` (status lookup failed) |

`crosscodexd admin backup *` does not call `telemetry.Init` (see the uninstrumented-paths table above), so these instruments exist but are never exported today. The same holds for `db.tenant_admin.*` under `crosscodexd admin tenant *`, and for the `artifacts.adjudicat*` and `artifacts.verdictstore.*` instruments under `crosscodexd admin adjudicate artifacts`.

A failed `db.TenantAdmin.*` span carries only a coarse status description: a sentinel name (`tenant_not_found`, `reviewer_not_found`, `pseudonym_not_found`, `identity_state`, `invalid_tenant`), else `sqlstate <code>`, else `error`. The error message stays in the returned error and out of the trace, because it embeds reviewer IDs and other operator input.

### Graph Driver Metric Attributes

`pkg/graphdb/agedriver` records `graphdb.queries.total` and `graphdb.query.duration_ms` once per call, with the same three attributes on both:

| Attribute   | Values |
|-------------|--------|
| `operation` | `create_graph`, `ensure_label`, `create_node`, `upsert_node`, `create_edge`, `create_requires_edge`, `bulk_create_edges`, `query_relationships`, `query_as_of`, `traverse`, `get_node`, `get_edge`, `execute_query`, `supersede_fact` |
| `status`    | `ok`, `error` |
| `result`    | `ok`, `exists`, `not_found`, `error` |

Counting rules:

- A call that returns no error records `status=ok`, `result=ok`.
- Domain sentinels are outcomes, not faults, and record `status=ok`: `ErrNodeExists` and `ErrEdgeExists` give `result=exists`; `ErrNodeNotFound` and `ErrEdgeNotFound` give `result=not_found`. Idempotent materializer re-runs meet "already exists" for every rebuilt fact, so counting them as errors would turn rebuild volume into error-rate alerts.
- A write rejected because an endpoint node is missing (`CreateEdge`, `BulkCreateEdges`, `CreateRequiresEdge`) also records `status=ok`, `result=not_found`: it is a caller-input outcome, not a driver fault. Dashboards for write failures should filter on `result!=ok`, not only `status=error`.
- Every other error, including a tenant or query rejected after the span starts, records `status=error`, `result=error`.
- Spans follow the same classification. A domain sentinel marks the span `Ok` and sets the span attribute `graphdb.result` to `exists` or `not_found`, because OpenTelemetry discards the description of an `Ok` status. Every other error marks the span `Error` with the error message, except tenant errors, whose fixed status is set when the tenant is rejected so the rejected value never reaches the trace.
- Argument checks that run before the span starts (for example a node without an ID) record no metrics and no span.
- A call that panics is recorded as `status=ok`; the driver does not recover panics to count them.
- Tenant IDs are never metric attributes; the span carries `tenant.id`.

## Logs

### Automatic Trace Correlation

After `telemetry.Init` runs, the default `slog` handler is wrapped with a `traceHandler` that automatically injects `trace_id` and `span_id` attributes into every log record when a span with a valid trace or span ID is present in the context. This includes remote span contexts. No code changes are needed in logging call sites.

A log line with trace correlation looks like:

```json
{
  "time": "2026-06-03T15:30:00Z",
  "level": "INFO",
  "msg": "migration applied",
  "trace_id": "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4",
  "span_id": "1a2b3c4d5e6f7a8b"
}
```

To correlate a log entry with its trace in Jaeger, copy the `trace_id` value and search for it in the Jaeger UI.

`Init` wraps whatever handler `slog.Default()` has when it runs, so each binary installs its own handler first: `crosscodexd` builds one from `logging.level` and `logging.format`, and `crosscodex` builds one from its verbosity flags and `logging.level`. Wrapping slog's built-in handler is not an option: that handler writes through the `log` package, and `slog.SetDefault` points `log`'s output back at the wrapper, so the first log call deadlocks on `log`'s mutex.

### Correlation Helpers

For code that needs the trace or span ID as a string value (for example, to populate audit metadata or attestation records):

```go
traceID := telemetry.TraceIDFromContext(ctx)  // hex string or ""
spanID := telemetry.SpanIDFromContext(ctx)    // hex string or ""
```

These return empty strings when no valid trace context is present.

## Testing

### In-Memory Test Provider

`pkg/telemetry/telemetrytest` provides an in-memory provider that captures spans and metrics without network I/O:

```go
import "github.com/complytime-labs/crosscodex/pkg/telemetry/telemetrytest"

tp, err := telemetrytest.NewTestProvider()
Expect(err).NotTo(HaveOccurred())
// Use tp.TracerProvider() and tp.MeterProvider() in your test setup

// After exercising the code under test:
spans := tp.GetSpans()    // captured spans
metrics := tp.GetMetrics() // captured metrics
tp.Reset()                 // clear between test cases

defer func() { _ = tp.Shutdown(context.Background()) }()
```

### Integration Tests

The Jaeger container in `test/compose.yaml` (profile: `telemetry`) receives real OTLP data during integration tests. To run the telemetry integration tests:

```bash
task test:integration:telemetry
```

This starts the Jaeger container on port 14317, runs the integration test suite, and validates that spans and metrics arrive at the collector.

## Instrumentation Status

| Package            | Traces  | Metrics | Status                                                                                                                     |
|--------------------|---------|---------|----------------------------------------------------------------------------------------------------------------------------|
| pkg/vectordb       | Full    | Full    | Reference implementation                                                                                                   |
| pkg/storage        | Full    | Full    | Complete                                                                                                                   |
| pkg/graphdb        | Full    | Full    | Complete                                                                                                                   |
| pkg/authn          | Full    | Full    | Complete                                                                                                                   |
| pkg/db             | Partial | Full    | Transaction wrapper (`pgTx`) has no spans                                                                                  |
| pkg/natsbus        | Full    | Full    | Per-message consumer spans (natsbus.process), subscriber metrics (process counter, duration histogram)                     |
| pkg/llmclient      | Full    | Full    | Spans on Complete/Embed; 5 instruments (completions, embeddings, errors counters; completion/embedding latency histograms) |
| pkg/oscal          | Partial | None    | `oscal.Parse` span with `WithParserTracer`; binaries build only the parser  |
| internal/synthesis | Full    | Full    | Span on Service.Execute; 5 instruments (executions/errors/pairs/updates counters; duration histogram)                      |

When implementing new packages or extending existing ones, follow `pkg/vectordb` as the reference for span structure, attribute naming, and metric registration.
