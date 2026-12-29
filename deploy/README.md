# CrossCodex Production Deployment (compose)

Single-host production stack running all CrossCodex services with full mutual TLS authentication.

## Prerequisites

- **Container engine**: podman (recommended) or docker with compose support
- **Go**: for generating TLS certificates via `task deploy:certs`
- **Task**: build orchestration (install via `go install github.com/go-task/task/v3/cmd/task@latest`)
- **curl**: `task deploy:up` polls the gateway's health with it
- **openssl** (or any other source of random hex) to make the passwords in `deploy/.env`

## Setup

### 1. Configure environment variables

```bash
cp deploy/.env.example deploy/.env
```

Edit `deploy/.env` and fill in these required values:

| Variable                         | Purpose                                                                                            | Example                    |
|----------------------------------|----------------------------------------------------------------------------------------------------|----------------------------|
| `POSTGRES_PASSWORD`              | Password of the `crosscodex` owner (superuser); only `db` and the `migrate` service receive it (hex: `openssl rand -hex 24`) | `9b4d...` (48 hex chars)   |
| `APP_USER_PASSWORD`              | Password for `app_user`, the role crosscodexd uses for relational data (hex: `openssl rand -hex 24`) | `3f9c...` (48 hex chars)   |
| `GRAPH_USER_PASSWORD`            | Password for `graph_user`, the role crosscodexd uses for the AGE graph (hex: `openssl rand -hex 24`) | `a71e...` (48 hex chars)   |
| `OPENAI_API_KEY`                 | Upstream model provider key (OpenAI, Azure, etc.) that the LLM gateway uses to reach the real model API | `sk-proj-...`              |
| `CROSSCODEX_LLM_API_KEY`         | The key CrossCodex presents to the LLM gateway (checked by LiteLLM only; see [LLM gateway](#llm-gateway-llm_gateway)). Must match a virtual key in `deploy/litellm/config.yaml`  | `sk-crosscodex-to-litellm` |
| `CROSSCODEX_LLM_DEFAULT_MODEL`   | Model alias the daemon requests for general inference (must exist in the gateway config: `deploy/litellm/config.yaml` or `deploy/praxis/config.yaml`) | `default`                  |
| `CROSSCODEX_LLM_EMBEDDING_MODEL` | Model alias the daemon requests for embeddings (must exist in the gateway config: `deploy/litellm/config.yaml` or `deploy/praxis/config.yaml`)        | `embed`                    |
| `CROSSCODEX_IMAGE_PREFIX`        | Registry path the images come from, ending in `/` (optional; empty builds them here, see [Run a published release](#run-a-published-release)) | `ghcr.io/complytime-labs/` |
| `TAG`                            | Image tag to run (optional; a release such as `v0.0.1` when the prefix is set, else the tag of the images built here) | `latest`                   |

**Security note**: Never commit real secrets. The `.env` file is gitignored by default.

`task deploy:up` also refuses to start while any uncommented value in `deploy/.env` contains `change-me` (any case), in a password or inside a DSN: that placeholder ships in `.env.example`, so it is public. Replace each with a fresh secret, for example `openssl rand -hex 24`; inside a DSN replace only the password after the user name. Commented-out lines are not checked, so an optional DSN you leave commented out is fine.

`POSTGRES_PASSWORD` and the role passwords are embedded in `postgres://` URLs, so they must be URL-safe: use hex. `task deploy:up` refuses any of the three that contains a character other than `A-Z a-z 0-9 . _ ~ -`. The `migrate` service sets them on every start of the stack, so changing one in `.env` and running `task deploy:up` again rotates it.

### Run a published release

By default `task deploy:up` builds the images from your checkout (`crosscodexd`, `crosscodex-cli`, `crosscodex-db` and `crosscodex-litellm-tls`, tagged `latest`). To run a release instead, set these in `deploy/.env` (or the environment) before `deploy:up`:

```bash
CROSSCODEX_IMAGE_PREFIX=ghcr.io/complytime-labs/   # the trailing slash is required
TAG=v0.0.1
```

Check out the same release first (`git checkout v0.0.1`). The compose files and `deploy/config.yaml` come from the checkout and the images from `TAG`, so a newer checkout can give an older daemon settings it does not know. To try a release without an LLM provider, see [Try a release offline](#try-a-release-offline).

Nothing is built: compose pulls `<prefix>crosscodexd:<TAG>`, `crosscodex-db` and `crosscodex-litellm-tls`. Releases publish only version tags, and there is no `:latest`, so a prefix with `TAG` unset or `latest` is refused with a message saying so, as is a prefix that is not a lowercase registry path ending in `/`. With the prefix empty (the default) the local build described below applies. Every release image carries a provenance attestation you can verify; see [Verify a release](../README.md#verify-a-release). `crosscodex-db` is published for `linux/amd64` only; the other images also have `linux/arm64`.

### Database roles

crosscodexd runs as the restricted roles `app_user` (relational data, subject to row-level security) and `graph_user` (the AGE graph). At startup it refuses a superuser, a `BYPASSRLS` role or the schema owner, and a schema that is not at the latest migration version.

The one-shot `migrate` service runs `crosscodexd migrate` before the daemon starts, as the `crosscodex` owner. It applies the schema migrations, sets the password of each restricted role from the password in that role's DSN (`app_user`, `graph_user`, and `tenant_admin` and `backup_user` when their DSNs are set in `.env`), and provisions the default tenant. The DSNs are assembled in `deploy/compose.yaml`'s `environment:`; `deploy/config.yaml` holds none. Only `db` and `migrate` receive `POSTGRES_PASSWORD`.

podman-compose waits for `migrate` to exit but does not check its exit code. If `migrate` fails, crosscodexd still refuses to start (the schema is not at the latest version, its role password is not set, or the default tenant is missing), so when the daemon will not come up, check `task deploy:logs -- migrate` first.

### 2. Generate TLS certificates

The production stack enforces mutual TLS across all services (PostgreSQL, NATS, the LLM gateway, and the CrossCodex gateway). Each TLS server has its own key and a certificate that names only that service. Generate the PKI and load it into the per-service volumes (`crosscodex-certs-<service>`), `crosscodex-client-certs` and `crosscodex-attestation-keys`:

```bash
task deploy:certs
```

This creates:
- `deploy/certs/ca.pem` — Certificate Authority root
- `deploy/certs/client.pem` + `deploy/certs/client-key.pem` — client certificate and key (client authentication only)
- `deploy/certs/<service>.pem` + `deploy/certs/<service>-key.pem` for each of `db`, `nats`, `litellm`, `praxis` and `crosscodexd` — that service's server certificate and key (server authentication only)
- `deploy/certs/attestation-key.pem` + `deploy/certs/attestation-pub.pem` — ECDSA P-256 keypair the pipeline uses to sign in-toto attestations

Each server certificate's Subject Alternative Names (SANs) name only its own service, as the other services dial it on the compose network:

| Certificate | SANs |
|---|---|
| `db` | `db` |
| `nats` | `nats` |
| `litellm` (the `litellm-tls` stunnel sidecar) | `litellm` |
| `praxis` | `praxis`, `localhost`, `127.0.0.1` |
| `crosscodexd` (the gateway listener) | `crosscodexd`, `localhost`, `127.0.0.1` |

`localhost` and `127.0.0.1` appear only on the two services a host process dials: the gateway (the CLI, `curl`) and Praxis (the smoke test's direct probes of its published port). A certificate is therefore rejected for every other service's hostname. The list is `services` in `deploy/certgen/gen.go`.

`deploy/certs/` holds only generated material. A valid set is kept. Concurrent runs are safe: one generates, the rest reuse its set. `go run deploy/certgen/gen.go --verify deploy/certs` reports the first problem and why.

- **A file the generator does not manage** in `deploy/certs/` (a client certificate you issued yourself, a note) makes `task deploy:certs` fail, naming the file, and change nothing, whether or not the set is valid. Move the file to a sibling directory and rerun. Regenerating would otherwise discard it, and an extra `*.pem` breaks the fingerprint.
- **A set that fails verification** (a file missing, a key that doesn't match its certificate, a SAN missing or one naming another service, a server certificate that also permits client authentication, a key shared by two certificates, the shared `server.pem` of earlier releases, or less than a day of validity left) is not replaced unless you pass `REPLACE_PKI=1` (`task deploy:up REPLACE_PKI=1`, `task deploy:certs REPLACE_PKI=1`, or `go run deploy/certgen/gen.go --replace deploy/certs`). Without it the run fails, says why the set fails and what a replacement loses, and changes nothing. If the set was damaged, restoring `deploy/certs/` from a backup avoids the replacement.

A replacement mints a new CA, so most of the set changes:
- **New client certificates.** `client.pem` and `client-key.pem` are reissued under the new CA, and the old pair is rejected. Every other client certificate issued from the old CA (for example reviewer certificates) stops working too and must be issued again. Point the CLI at the new files (`--tls-cert`/`--tls-key`, or `crosscodex config set tls.cert` and `tls.key`), and replace any copies of the old ones. Trust the new `ca.pem` wherever the old one was pinned.
- **The attestation keypair is kept** when it is valid, so cached analysis results stay reusable and earlier attestation bundles still verify against `attestation-pub.pem`. Only a missing, damaged or mismatched keypair is replaced; the refusal message says so before you pass `REPLACE_PKI=1`. Copy `attestation-pub.pem` out first if it exists, to keep verifying bundles signed with the old key; results the old key signed are then recomputed rather than reused.

A SAN change after an upgrade needs this: a release that adds or changes a name in `services` makes the existing set fail verification, and `task deploy:up` (which depends on `certs`) refuses until you run it with `REPLACE_PKI=1`.

### Upgrading from a shared server key (issue #298)

Releases before per-service keys issued one `server.pem` and `server-key.pem` (SANs for every service) that `db`, `nats`, the LLM gateway and the `crosscodexd` listener all shared. Any one of them could present a valid certificate for any other. After upgrading:

1. Back up `deploy/certs/attestation-pub.pem` if you need to verify attestations signed so far.
2. Run `task deploy:up REPLACE_PKI=1` (or `task deploy:certs REPLACE_PKI=1`). `--verify` fails on the old set with an error naming the shared `server.pem`; without `REPLACE_PKI=1` the run stops there and changes nothing. With it the generator replaces the whole directory: it prints a `NOTICE` first, then mints a new CA, a client certificate and the per-service keys, keeps a valid attestation keypair (or writes a new one), and loads each into its own volume.
3. Re-point every client at the new `ca.pem`, `client.pem` and `client-key.pem` (see above).
4. Remove the volume the old layout used, which still holds the old shared key: `podman volume rm crosscodex-certs` (or `docker volume rm`). `task deploy:down VOLUMES=1` removes it too, along with the data volumes. The old key is no longer trusted by the new CA, but removing it leaves no copy of it on the host.

The `CROSSCODEX_CERTS_VOLUME` variable is now the prefix of the per-service volumes (`<prefix>-db`, `<prefix>-nats`, `<prefix>-litellm`, `<prefix>-praxis`, `<prefix>-crosscodexd`, `<prefix>-ingestion`). It no longer names a volume itself.

The files are split across separate docker/podman volumes so each service can read only the keys it uses:

| Volume | Files | Mounted by |
|---|---|---|
| `crosscodex-certs-db` | `ca.pem`, `server.pem`, `server-key.pem` (the `db` certificate and key) | `db` (at `/certs`) |
| `crosscodex-certs-nats` | `ca.pem`, `server.pem`, `server-key.pem` (the `nats` certificate and key) | `nats` (at `/certs`) |
| `crosscodex-certs-litellm` | `ca.pem`, `server.pem`, `server-key.pem` (the `litellm` certificate and key) | `litellm-tls` (at `/certs`) |
| `crosscodex-certs-praxis` | `ca.pem`, `server.pem`, `server-key.pem` (the `praxis` certificate and key) | `praxis` (at `/certs`) |
| `crosscodex-certs-crosscodexd` | `ca.pem`, `server.pem`, `server-key.pem` (the `crosscodexd` certificate and key) | `crosscodexd` (at `/server-certs`, for its HTTPS listener) |
| `crosscodex-certs-ingestion` | `ca.pem`, `server.pem`, `server-key.pem` (the `ingestion` certificate and key) | `ingestion` (at `/certs`), only with [document ingestion](#document-ingestion-ingestion) |
| `crosscodex-client-certs` | `ca.pem`, `client.pem`, `client-key.pem` | `migrate` and `crosscodexd` (at `/certs`) |
| `crosscodex-attestation-keys` | `attestation-key.pem`, `attestation-pub.pem` | `crosscodexd` (at `/attestation`) |

Inside a service volume the certificate and key are named `server.pem` and `server-key.pem` whichever service they belong to, so every service reads the same path. All six service volumes are loaded whichever LLM gateway runs and whether or not ingestion runs; only the services running mount their own.

The CA private key `ca-key.pem` is in none of them; it stays in `deploy/certs/`. A compromised `db`, `nats` or LLM gateway container therefore cannot connect to PostgreSQL or NATS as a client: the daemon's client key is not in its volume, and every server certificate is issued for server authentication only, so PostgreSQL and NATS refuse it as a client certificate. Nor can it sign attestations, and `migrate` cannot sign attestations either. It holds only its own server key, so it cannot pose as another service: that service's key is not in its volume, and its own certificate is rejected for every other service's hostname. (`deploy:smoke` asserts all three.) NATS still lets any client certificate the CA signed publish and subscribe: see [the NATS authorization decision](../docs/dev/adr/0002-nats-client-authorization.md). Each volume holds exactly its listed files plus a `.fingerprint` of the host set: `task deploy:certs` (run by `task deploy:up`) reloads a volume when the fingerprint differs, the volume holds anything else, or any file's content differs from its source (so another service's key under this volume's file names is replaced too). Files are owned by root, group 10001 (keys mode 0640), so every service can read them despite running as different users (postgres, nats=root with every capability dropped, stunnel=nobody, praxis=praxis, crosscodexd=nonroot; see [Container hardening and resource limits](#container-hardening-and-resource-limits)). Set `CROSSCODEX_CERTS_VOLUME` (the per-service prefix), `CROSSCODEX_CLIENT_CERTS_VOLUME` or `CROSSCODEX_ATTESTATION_KEYS_VOLUME` to use other volume names.

**Rotate the keys if `db`, `nats` or the LLM gateway may have been compromised.** Before per-service keys, those services could read the one shared server key (and, before the key split, `client-key.pem` and `attestation-key.pem`; Praxis too, if a compose tool that ignores `subpath`, such as podman-compose before 1.6.0, started it), and could therefore impersonate each other. Removing the files from the volume does not revoke copies taken earlier. Upgrading to this release rotates once, because the older set fails verification (above). To rotate later, back up `deploy/certs/attestation-pub.pem` (it verifies attestations signed so far), remove `deploy/certs/`, and run `task deploy:up` with no analysis jobs running (a job still running when the attestation key changes fails when it resumes): that mints a new CA, server and client certificates and attestation keypair and reloads every volume.

## Bring up the stack

```bash
task deploy:up
```

This command:
1. Builds container images (`task deploy:build` via dependency), or, with `CROSSCODEX_IMAGE_PREFIX` set, builds nothing and lets compose pull the [published release](#run-a-published-release)
2. Starts all services with `compose up -d`
3. Polls `https://localhost:50051/healthz` until the gateway is healthy (up to 5 minutes)

Success output:

```
Waiting for gateway /healthz ...
Gateway healthy at https://localhost:50051
Next: crosscodex config set cli.endpoint https://localhost:50051
```

The gateway is now reachable at `https://localhost:50051` with mutual TLS required.

### Faster builds during development

By default the images are built hermetically: the daemon and CLI are compiled inside a `golang` builder stage (`deploy/Dockerfile`), which pins the Go version and regenerates protobuf code, so the result is reproducible and CI-identical.

For a faster inner loop, pass `LOCAL=1` to any `deploy:*` task:

```bash
task deploy:up LOCAL=1      # also works with deploy:build and deploy:smoke
```

This builds the binaries on your host (`task dev:build`, with `CGO_ENABLED=0` and `GOOS/GOARCH` pinned to the container target) and copies them into thin `distroless/static` images (`deploy/Dockerfile.local`), skipping the in-container Go build. It's safe here specifically because the production binaries are static — there is no libc or dynamic-linkage mismatch to worry about.

Trade-off: `LOCAL=1` uses your host Go toolchain and the protobuf code generated on your host (`api/gen/` is not committed), so it is not hermetic. Keep the default (hermetic) path for any images you deploy and for CI; use `LOCAL=1` only for local iteration. `LOCAL=1` has no effect once `CROSSCODEX_IMAGE_PREFIX` is set, because nothing is built.

## First use: connect the CLI from the host

The `crosscodex` CLI running on your host machine needs the client certificate to dial the production gateway. The gateway grants it `admin` through the `auth.x509_mappings` entry in `config.yaml` (CN `client`, O `CrossCodex`); a certificate no mapping matches is refused. Use the `--endpoint`, `--tls-ca`, `--tls-cert`, and `--tls-key` flags to authenticate via mutual TLS:

```bash
# Import a catalog
crosscodex \
  --endpoint https://localhost:50051 \
  --tls-ca deploy/certs/ca.pem \
  --tls-cert deploy/certs/client.pem \
  --tls-key deploy/certs/client-key.pem \
  catalog import catalogs/NIST_SP-800-53_rev5_catalog.json

# List imported catalogs
crosscodex \
  --endpoint https://localhost:50051 \
  --tls-ca deploy/certs/ca.pem \
  --tls-cert deploy/certs/client.pem \
  --tls-key deploy/certs/client-key.pem \
  catalog list
```

**Tip**: Set these flags once in your user config (`~/.config/crosscodex/config.yaml`) or via `crosscodex config set` to avoid repeating them:

```bash
crosscodex config set cli.endpoint https://localhost:50051
crosscodex config set tls.ca deploy/certs/ca.pem
crosscodex config set tls.cert deploy/certs/client.pem
crosscodex config set tls.key deploy/certs/client-key.pem
crosscodex config set tls.mode mutual
```

Set `tls.mode` last: `config set` refuses a change that stops a working configuration loading, and `mutual` needs the CA, certificate and key in place. `crosscodex config unset <key>` removes a key again. If the configuration already fails to load, set and unset write only a change that fixes one of its problems without adding another, and say which problems remain.

## What an analysis runs, and what it costs

`deploy/config.yaml` turns mapping on. A job (`crosscodex run start --source <id> --target <id>`) classifies and embeds both catalogs' controls, generates candidate pairs with the `semantic` generator (each source control's 10 most similar target controls), then runs both pair analyzers over those pairs, all through the gateway's `default` and `embed` aliases:

- `relationship` produces the job's mappings. Its panel is `panel-1`, `panel-2` and `panel-3`, one sample each (`samples_per_model: 1`), so each mapping's confidence reflects whether three different models agree.
- `requires` produces REQUIRES (prerequisite) edges, which are not mappings. Its panel is the same three aliases, so an edge needs a majority of the votes (`consensus_threshold`), not one answer.
- `critique` re-reads every verdict those two accepted with one critic, the `critic` alias, whose reasoning the gateway configs leave on. It judges each pair from the two requirements alone, reasons, and vetoes the verdicts it rejects (`analysis.critique.veto: true`): a vetoed pair is not a mapping and writes no edge, but `crosscodex results export <job-id> --stage analyzer --include-vetoed` still lists it with the critic's reason. With `veto: false` a rejected pair stays a mapping, flagged with critique outcome `rejected`.

So pair calls ≤ source controls × `max_per_source` (10) × 6 (3 relationship + 3 requires), plus 1 critique call for each accepted pair, plus one classify and one embed call per control of both catalogs; `--bidirectional` adds the reverse direction. For example, a 100-control source catalog costs about 6,000 pair calls, plus up to 1 per accepted pair for the critique. A critique call takes longer than a pair call, because the critic reasons before it answers. Results are reused across your tenant's jobs, so re-running an unchanged job costs little. The top-level README's "Cost" note has the full formula.

Wall time is a separate matter. `crosscodexd` sends at most `worker.max_in_flight` LLM calls at once (default 1), across every job it runs, so by default a job takes about calls × the average call time: 600 relationship calls at about 4 s each take 40 minutes. A model server that batches requests (llama.cpp with `--parallel`, vLLM) answers several at once in little more time than one. On one llama.cpp server, four concurrent calls generated 1.8× the tokens per second of one. Setting `worker.max_in_flight` to the server's parallel slots cuts the wall time by up to that factor. The number of calls, and so the cost on a paid API, stays the same. Requests beyond the server's slots queue at the server, so `llm.timeout` must cover that wait as well as the reply.

Jobs that run at the same time share those calls: the worker takes turns between tenants, and between each tenant's jobs, starting up to `worker.tasks_per_turn` (8) tasks of one job per turn. A small job started while a large one runs waits at most one turn of each other job between its own turns, so it finishes soon after its own calls are done rather than after the large job; the large job takes that much longer. `crosscodex run status` lists a stage under "Waiting for workers" while its tasks wait for workers busy with other work.

To change this, edit `analysis.relationship` / `analysis.requires` in `deploy/config.yaml` and restart `crosscodexd`: `enabled: false` turns an analyzer off (with both pair analyzers off, a job classifies and embeds but produces no mappings, and `critique` is not registered), `analysis.critique.enabled: false` skips the critique, and `samples_per_model` sets the panel size. If you rename a panel alias in the gateway config, rename it in the `models` lists of `relationship` and `requires` too, and likewise `critic` in `critique`'s.

## Architecture: mutual TLS and LiteLLM via stunnel

The production stack runs all inter-service communication over mutual TLS:

- **PostgreSQL**: TLS-enabled with client-cert verification via `pg_hba.conf`
- **NATS**: TLS with `--tlsverify`
- **LiteLLM gateway** (`LLM_GATEWAY=litellm`, the default): LiteLLM's native TLS mode is server-only, so a `litellm-tls` stunnel sidecar terminates mutual TLS on port 4443 and forwards to LiteLLM's plaintext backend on port 4000. This provides end-to-end mTLS for the entire stack.
- **Praxis gateway** (`LLM_GATEWAY=praxis`): Praxis requires the client certificate on its own listener (`praxis:4443`), so it needs no sidecar.
- **CrossCodex gateway**: Serves mTLS at `:50051`, published as `localhost:50051` on the host

All services share one CA. Each TLS server has its own key and certificate, in its own volume (`crosscodex-certs-<service>`), alongside the `crosscodex-client-certs` and `crosscodex-attestation-keys` volumes (see [Generate TLS certificates](#2-generate-tls-certificates)).

## Container hardening and resource limits

Every compose service, in every compose file, runs with:

- `cap_drop: [ALL]`. Only `backup-init` (backups, `compose.backup.yaml`) adds capabilities back: `CHOWN`, `DAC_OVERRIDE`, `FOWNER` and `FSETID`, the minimum its one-time `chown`/`chmod` of the backup volume needs (without `FSETID` the kernel silently drops the setgid bit on `/backup`). The `certs` task's copy container keeps only `CHOWN` and `DAC_READ_SEARCH`.
- `security_opt: [no-new-privileges:true]`.
- A memory limit (overridable, below) and a fixed pids limit.
- A read-only root filesystem with a tmpfs at `/tmp` (and at `/run/postgresql`, the socket directory, for `db`, and at `/logs`, its log directory, for `rustfs`), except `db-restore`, which keeps a writable root filesystem.

`nats` still runs as root because existing JetStream volumes hold root-owned files. Without capabilities, root cannot bypass file permissions, change ownership or regain privileges, but it still owns every root-owned file it can reach. Every file in the certs volume it mounts (`crosscodex-certs-nats`) is owned by root (group 10001), so `nats` can read all of them, including its own `server-key.pem`, just as every service in group 10001 can. That volume holds no key of another service and no client or attestation key: those are in `crosscodex-client-certs` (mounted only by `migrate` and `crosscodexd`) and `crosscodex-attestation-keys` (mounted only by `crosscodexd`). The CA private key (`ca-key.pem`) stays in `deploy/certs/` on the host and is never copied into a volume, so no container can mint certificates. Every service mounts its certs volumes read-only, so none can change the PKI; `nats` can write only its JetStream volume and `/tmp`.

Set any of these in `deploy/.env` to change a memory limit (compose size syntax, e.g. `512m`, `4g`):

| Variable                            | Service                              | Default |
|-------------------------------------|--------------------------------------|---------|
| `CROSSCODEX_DB_MEM_LIMIT`           | `db`                                 | `2g`    |
| `CROSSCODEX_NATS_MEM_LIMIT`         | `nats`                               | `512m`  |
| `CROSSCODEX_MIGRATE_MEM_LIMIT`      | `migrate`                            | `256m`  |
| `CROSSCODEX_DAEMON_MEM_LIMIT`       | `crosscodexd`                        | `2g`    |
| `CROSSCODEX_LITELLM_MEM_LIMIT`      | `litellm`                            | `2g`    |
| `CROSSCODEX_LITELLM_TLS_MEM_LIMIT`  | `litellm-tls`                        | `64m`   |
| `CROSSCODEX_PRAXIS_MEM_LIMIT`       | `praxis`                             | `512m`  |
| `CROSSCODEX_BACKUP_INIT_MEM_LIMIT`  | `backup-init`                        | `64m`   |
| `CROSSCODEX_DB_RESTORE_MEM_LIMIT`   | `db-restore`                         | `1g`    |
| `CROSSCODEX_OLLAMA_MEM_LIMIT`       | `ollama` (smoke test only)           | `4g`    |
| `CROSSCODEX_INGESTION_MEM_LIMIT`    | `ingestion` (`INGESTION=1` or `rustfs`) | `8g`  |
| `CROSSCODEX_RUSTFS_MEM_LIMIT`       | `rustfs` (`INGESTION=rustfs`)        | `1g`    |
| `CROSSCODEX_RUSTFS_INIT_MEM_LIMIT`  | `rustfs-init` (`INGESTION=rustfs`)   | `64m`   |

Files written to a tmpfs count against the service's memory limit. Backups therefore do not use `crosscodexd`'s `/tmp`: `compose.backup.yaml` sets its `TMPDIR` to `/backup/tmp` on the backup volume, where each object and the JetStream snapshot are spooled on disk.

Limits need a container engine that can apply cgroup limits: a rootless podman host needs cgroup v2 with the `memory` and `pids` controllers delegated to the user. `podman inspect` shows the configured value even where the engine cannot apply it; `cat /sys/fs/cgroup/memory.max` inside the container shows whether it is in force.

`task deploy:smoke` checks this baseline on every running container of the smoke stack and fails naming the service and the missing setting.

## LLM gateway (`LLM_GATEWAY`)

The daemon reaches the model provider through an OpenAI-compatible gateway. Pick it with `LLM_GATEWAY` on any `deploy:*` task; the default is `litellm`.

| `LLM_GATEWAY` | Compose fragment | mTLS | Daemon auth to gateway | Config |
|---|---|---|---|---|
| `litellm` (default) | `compose.gateway-litellm.yaml` | `litellm-tls` stunnel sidecar | client certificate **and** `CROSSCODEX_LLM_API_KEY` (LiteLLM `master_key`) | `litellm/config.yaml` |
| `praxis` (spike) | `compose.gateway-praxis.yaml` (plus `compose.gateway-praxis-models.yaml` with `PRAXIS_MODELS_ENDPOINT=true`) | Praxis itself | client certificate only | `praxis/config.yaml` (`praxis/config.models.yaml` with `PRAXIS_MODELS_ENDPOINT=true`) |

```bash
task deploy:up LLM_GATEWAY=praxis
task deploy:smoke LLM_GATEWAY=praxis
```

### Persisting the choice

Set `LLM_GATEWAY` and `PRAXIS_MODELS_ENDPOINT` in `deploy/.env` and `deploy:up` and `deploy:logs` use them on every later run (`deploy:down` removes both gateways whatever is set), so a plain `task deploy:up` keeps the gateway you deployed. Precedence: command-line variable, then environment, then `deploy/.env`, then the default. Write the values unquoted with no spaces around `=` (`LLM_GATEWAY=praxis`); an `export` prefix is allowed. `deploy:smoke` ignores `deploy/.env`: it uses only the command-line or environment value, and `litellm` if neither is set.

### Switching gateways

1. Change `deploy/.env`, or pass the variable on the command line.
2. `task deploy:down`. It removes both gateways' containers whichever one is selected, and prints "no container ... found" errors for the gateway that isn't running. Those are expected.
3. `task deploy:up`.

Switching to Praxis may regenerate the certificates (see below).

### Praxis gateway

Praxis AI support is a spike: Praxis is alpha software (v0.8.0, configuration may change before v1.0). Known differences from LiteLLM:

- `CROSSCODEX_LLM_API_KEY` is sent but not checked (Praxis has no stable bearer-key filter); the client certificate is the only credential. The value is replaced with `OPENAI_API_KEY` before the provider hop.
- Compose requirement: `LLM_GATEWAY=praxis` needs podman-compose 1.6.0 or later. `deploy:up` refuses older versions and other compose tools, and says why. Praxis is a third-party image, so it mounts only `ca.pem`, `server.pem` and `server-key.pem` from the `crosscodex-certs-praxis` volume (compose `subpath` mounts). The daemon's client key and the attestation signing key are in `crosscodex-client-certs` and `crosscodex-attestation-keys`, which Praxis never mounts. A compose tool that ignores `subpath` would mount the whole `crosscodex-certs-praxis` volume, which holds only those three files today; the check keeps Praxis pinned to exactly them if the volume ever gains a file. Upgrade with `pip install --user --upgrade podman-compose`, or use `LLM_GATEWAY=litellm`.
- Only `POST` reaches the provider. Any other method gets 405, including `GET /v1/models` unless the opt-in below is on.
- Client headers `OpenAI-*`, `X-Forwarded-*`, `Forwarded`, `Cookie`, `X-Real-IP`, `x-api-key` and `api-key` are stripped before the provider hop. This is a denylist, so any other client header is forwarded.
- `GET /v1/models` is off by default. `PRAXIS_MODELS_ENDPOINT=true` turns it on: for example, `task deploy:up LLM_GATEWAY=praxis PRAXIS_MODELS_ENDPOINT=true` (or set both in `deploy/.env`, and pass the same values to `deploy:logs` if you don't). Praxis then starts on `praxis/config.models.yaml`. The endpoint drops query strings and refuses (HTTP 400) a request that carries a body. To serve `/v1/models` there, that config disables Praxis's startup check for conflicting cluster selectors (`insecure_options.skip_pipeline_checks.conflicting_cluster_selectors`), so a later config edit that introduces a real conflict won't be caught at startup. Keep `config.models.yaml` in sync with `config.yaml`. The flag has no effect with `litellm` (which always serves the endpoint) or with `deploy:smoke`.
- Retries and double billing: `retry_policy` retries only 429, 503 and connection failures before the request was sent, with jittered backoff (up to 1 s, then up to 2 s); it does not retry resets or other 5xx, and it ignores `Retry-After`. Praxis does still replay a request that fails on a stale pooled upstream connection, so a POST can be billed twice. `idle_timeout_ms: 1` in `praxis/config.yaml` narrows that window at the cost of about one TLS handshake per request, but under concurrent load a replay (and a second charge) remains possible. The daemon's analysis engine also re-dispatches failed tasks (`analysis.engine.max_retries`), which multiplies upstream attempts (tracked in issue #237). The comments in `praxis/config.yaml` are the source of truth for the proxy side.
- A request for a model not in the Praxis config fails with an empty HTTP 500 (LiteLLM returns a 4xx). See [Troubleshooting](#empty-http-500-from-praxis).
- The server certificate must name `praxis`. Certificates generated before Praxis support don't; `deploy:up` detects that and refuses to replace them without consent, so run `task deploy:down`, then `task deploy:up LLM_GATEWAY=praxis REPLACE_PKI=1`. Data volumes are kept. The consequences of a regeneration (new CA and client certificates; the attestation keypair is kept while valid) are described under [Generate TLS certificates](#2-generate-tls-certificates).
- The smoke test on Praxis supports only the local baked Ollama (no `OLLAMA_HOST` override). It also probes the Praxis listener directly, published on `127.0.0.1:${SMOKE_PRAXIS_PORT}` (default 54443): a trusted client certificate must be served, and no certificate, an untrusted-CA certificate and an unmapped model must all be refused. The unmapped-model probe sends a model that Ollama serves but Praxis doesn't map, so a pass-through regression would fail the smoke.
- The image is amd64 only.

### Startup check

Whichever gateway you use, crosscodexd sends one request to `llm.gateway_url` at startup and refuses to start if it can't connect (DNS, connect, TLS or mTLS failure, or a timeout). Any HTTP response counts as reachable, whatever its status. See [Troubleshooting](#crosscodexd-exits-with-cannot-reach-llm-gateway).

Running compose by hand always needs the gateway fragment, e.g. `podman-compose -f compose.yaml -f compose.gateway-litellm.yaml ps`.

## Operations

### View logs

Tail logs from all services:

```bash
task deploy:logs
```

Or tail a specific service (pass service names via `CLI_ARGS`):

```bash
task deploy:logs -- crosscodexd
```

### Try it locally

To try CrossCodex on one machine without an API key, bring up a persistent, offline copy of the stack:

```bash
cp deploy/.env.example deploy/.env   # then set the three passwords: openssl rand -hex 24
task deploy:local
```

`deploy:local` runs the stack the smoke test runs (the baked-model Ollama container behind LiteLLM, see [Run smoke test](#run-smoke-test)), under its own identity: compose project `crosscodex-local`, key volumes `crosscodex-local-certs-<service>`, `crosscodex-local-client-certs` and `crosscodex-local-attestation-keys`, gateway port `50251`, and its PKI in `.local/crosscodex/pki`. Neither the production stack (port `50051`) nor `deploy:smoke` uses any of them, so the smoke test's teardown never drops its data. `OPENAI_API_KEY` and `CROSSCODEX_LLM_API_KEY` may stay placeholders. The offline provider knobs of the smoke test apply too (`OLLAMA_HOST`, `OPENAI_COMPAT_HOST` and their model variables, `LOCAL=1`); `LLM_GATEWAY=praxis` is refused. Without `deploy/.env` it stops before building or starting anything and prints the copy instruction. Inside a container with no systemd, the [smoke stack's dev-container fixes](../docs/dev/podman-dev-container.md) apply here too.

When the gateway is healthy, the task builds the CLI into `.local/crosscodex/bin/crosscodex` and prints the command to reach the stack with the stack's client certificate. From the repository root it is:

```bash
.local/crosscodex/bin/crosscodex --endpoint https://localhost:50251 \
  --tls-ca .local/crosscodex/pki/ca.pem \
  --tls-cert .local/crosscodex/pki/client.pem \
  --tls-key .local/crosscodex/pki/client-key.pem \
  catalog list
```

`.local/crosscodex/pki` also holds the stack's CA private key, which can mint client certificates the stack accepts as `admin` or, with OU `reviewer`, as `reviewer`; it is gitignored, keep it to yourself. Put nothing else in it: the next `task deploy:local` refuses to run while it holds a file the generator does not manage, and names the file (see [Generate TLS certificates](#2-generate-tls-certificates)). A PKI that fails verification is replaced only with `task deploy:local REPLACE_PKI=1`. CPU-only inference on the baked model is slow: expect an analysis of a small catalog to take minutes.

`deploy:local` also gives the daemon two things the production stack does not get by default: `compose.local.yaml` mounts `local.config.yaml` as a `conf.d` drop-in, which maps client certificates with O `CrossCodex` and OU `reviewer` to the `reviewer` role, and the `tenant_admin` DSN is set, with a password generated once into `.local/crosscodex/role-passwords.env` (mode 0600) unless you set `CROSSCODEX_DATABASE_TENANT_ADMIN_DSN` yourself in `deploy/.env` or the environment.

#### Try a release offline

`deploy:local` builds the images from the checkout unless `deploy/.env` names a release. To try the published images, check out the release and set the same two values as for [`deploy:up`](#run-a-published-release):

```bash
git checkout v0.0.1
# in deploy/.env:
#   CROSSCODEX_IMAGE_PREFIX=ghcr.io/complytime-labs/
#   TAG=v0.0.1
task deploy:local
```

`crosscodexd`, `crosscodex-db` and `crosscodex-litellm-tls` are then pulled. The offline model image is not published, so it is still built here, and Go is still needed for the certificates and the CLI. `crosscodex-db` is `linux/amd64` only.

Either CLI works with the stack. `.local/crosscodex/bin/crosscodex` is built from the checkout, so with the release checked out it is the release's code, though `crosscodex version` calls it `dev`. To use the binary you downloaded, put its path in place of `.local/crosscodex/bin/crosscodex` in the command above and keep the same flags.

#### A reviewer identity

Votes (`crosscodex results vote`) need a client certificate mapped to `reviewer`, which `admin` does not include; determinations (`crosscodex results determine`) and cleaning decisions (`crosscodex admin cleaning decide`) also need the reviewer registered. With the stack running:

```bash
task deploy:local:reviewer REVIEWER=alice        # optional: BY=<operator> REASON="<text>"
```

It issues a certificate with CN `alice`, O `CrossCodex`, OU `reviewer` and client authentication only, from the stack's CA, into `.local/crosscodex/reviewers/alice.pem` and `alice-key.pem` (beside the PKI, never in it), registers `alice` as a reviewer of the stack's tenant (`tenants.default_tenant` in `config.yaml`) with `crosscodexd admin reviewer add`, recording `BY` (default: your OS user) and `REASON`, and prints the CLI flags that use the certificate. That certificate has `reviewer` only; keep using `client.pem` for admin commands. The task is idempotent: a valid certificate is kept and re-registering changes nothing. It never overwrites a reviewer key: if the files exist but cannot be kept (for example the PKI was replaced since), it stops and tells you to remove both. `REVIEWER` must be a lowercase letter followed by lowercase letters or digits, and not `client`. A stack started before this task existed lacks the drop-in and the DSN; the task says so, and rerunning `task deploy:local` adds both and keeps the data.

#### Retention purges and catalog retire (`RETENTION`)

`crosscodex catalog retire` and a non-dry-run `crosscodex admin retention scan` need the `purge_user` connection and a retention archive. They are off by default, on `deploy:local` too, because `retention scan` purges unless given `--dry-run` and the local stack keeps its data across runs. Turn them on with:

```bash
task deploy:local RETENTION=1
task deploy:local:down RETENTION=1   # loads the same overlay, so VOLUMES=1 also drops the archive volume
```

That loads `compose.retention.yaml`, with a `purge_user` DSN whose password is generated into `.local/crosscodex/role-passwords.env` unless you set `CROSSCODEX_DATABASE_PURGE_DSN`; see [Retention purges](#retention-purges-and-catalog-retire) for what it adds.

#### Trust the local-stack additions add

Each addition widens who or what the stack trusts. None is in the production stack (`compose.yaml` plus `config.yaml`) unless you copy it there.

| Addition | Trust it adds | Scope |
| --- | --- | --- |
| `gen.go --issue-client <output-dir> <client-dir> <name> <org-unit>` | Mints a client certificate from the stack's CA with a caller-chosen CN and OU (O is always `CrossCodex`), valid for 365 days. Whether the stack accepts it depends only on the role mappings: `config.yaml` maps CN `client` plus O `CrossCodex` to `admin` whatever the OU, so `--issue-client ... client <any-ou>` yields an admin certificate. The generator does not refuse that name; `local_reviewer.sh` does. | Needs the CA private key, which exists only in the PKI directory (gitignored `.local/crosscodex/pki` for `deploy:local`). Whoever can read that directory can already mint any certificate. It only issues from a PKI that verifies, and never overwrites a key it cannot keep. |
| `local.config.yaml` reviewer mapping | Any certificate from the stack's CA with O `CrossCodex` and OU `reviewer` gets the `reviewer` role (records votes and cleaning decisions), whatever its CN. | A `conf.d` drop-in mounted only by `compose.local.yaml`, so only `deploy:local`. It restates the admin mapping because a drop-in replaces a list; `test/tooling/deploy-config-copies.venom.yml` fails if the two copies differ. |
| `task deploy:local:reviewer` (`local_reviewer.sh`) | Issues a reviewer-only certificate (clientAuth) and registers the reviewer, using the generated `tenant_admin` DSN. | Local trial stack only: it needs the running `deploy:local` containers, refuses an ID that is not plain lowercase letters and digits and refuses `client`, so no certificate holds both roles. Keys go to `.local/crosscodex/reviewers/`, outside the PKI. |
| `purge_user` DSN (`CROSSCODEX_DATABASE_PURGE_DSN`) | A database credential for `purge_user`, which holds SELECT and DELETE grants for purges and catalog retire (no INSERT or UPDATE). | Absent unless set; `deploy:local` generates it only with `RETENTION=1`, into `.local/crosscodex/role-passwords.env` (mode 0600). The daemon refuses to start with it if the role is superuser, BYPASSRLS or an owner, like the other roles. |
| `compose.retention.yaml` | Enables purges and `catalog retire`, which are irreversible in the database and object store: data is copied to the archive volume first, but nothing restores it into the stack. | Opt-in overlay: loaded only with `COMPOSE_OVERLAY=compose.retention.yaml` or `RETENTION=1`, and compose refuses it while the DSN is unset. Nothing is purged until an admin runs a non-dry-run `retention scan` or a retire. |

Do not carry the reviewer mapping, a CA-signed certificate with an arbitrary OU, or the purge DSN into a shared or production deployment without a decision on who holds the CA key and who may run purges.

Stop the stack and keep its data for the next `task deploy:local`:

```bash
task deploy:local:down
```

To drop the data, key volumes and PKI too:

```bash
task deploy:local:down VOLUMES=1
```

It runs `deploy:down VOLUMES=1` on the local stack, then removes `.local/crosscodex` (the PKI) only if that succeeded, so a failed teardown keeps the CA key that matches the volumes still there.

#### Document ingestion (`INGESTION`)

`INGESTION` adds the [crosscodex-ingestion](https://github.com/complytime-labs/crosscodex-ingestion) (Docling) service to the local stack, so a catalog import that is not OSCAL JSON (a PDF or HTML control catalog, for example) is converted by it instead of being refused. OSCAL JSON is still stored unchanged.

| `INGESTION` | Adds | Object storage |
|---|---|---|
| `0` (default) | nothing | `crosscodex-objects` volume |
| `1` | `compose.ingestion.yaml` | `crosscodex-objects` volume, shared by `crosscodexd` and `ingestion` |
| `rustfs` | `compose.ingestion.yaml`, then `compose.rustfs.yaml` | bucket `crosscodex-objects` on a local RustFS server, for both |

```bash
task deploy:local INGESTION=1
task deploy:local:down                  # always removes the ingestion service
task deploy:local:down INGESTION=rustfs # also needed to remove RustFS and its volume
```

Any other value is refused before anything is built. Only `deploy:local` and `deploy:local:down` take it; `deploy:up` and `deploy:smoke` ignore it. `deploy:local:down` loads `compose.ingestion.yaml` whatever the value, so the ingestion service is always removed; it loads `compose.rustfs.yaml` only with `INGESTION=rustfs`, because that overlay needs the RustFS keys, so a stack brought up with `INGESTION=rustfs` must be stopped with it too or `rustfs` keeps running (and, with `VOLUMES=1`, `crosscodex-rustfs-data` stays).

- **Image.** Compose pulls the published release, `ghcr.io/complytime-labs/crosscodex-ingestion:v0.0.1` by default. It is several GB (torch and the Docling models), so the first pull takes a while. `CROSSCODEX_INGESTION_IMAGE` (in `deploy/.env` or the environment) replaces the whole reference: another release, a mirror, a digest. To run an unreleased ingestion, set `CROSSCODEX_INGESTION_SOURCE` to a git URL with `#<ref>` or an absolute path to a checkout, together with `INGESTION=1` or `INGESTION=rustfs`: `task deploy:local INGESTION=1 CROSSCODEX_INGESTION_SOURCE='https://github.com/complytime-labs/crosscodex-ingestion.git#main'`. It is then built (`compose.ingestion-source.yaml`, tagged `crosscodex-ingestion:source`) instead of pulled, which downloads the Docling models and takes a while the first time; a value without `INGESTION` is refused rather than ignored.
- **Compatibility.** crosscodex and crosscodex-ingestion are released separately, so any ingestion release works that meets the [compatibility requirements](../README.md#which-ingestion-service-to-run): a wire-compatible gRPC API and output schema 1.4 or later. An ingestion that writes another schema major is refused with `FailedPrecondition`, a message naming the accepted versions, and nothing stored.
- **Cost.** The service is capped at 8g (`CROSSCODEX_INGESTION_MEM_LIMIT`) and converts one document at a time; ingestion's own documentation allows 6 GB or more per conversion and a 492-page PDF at over 13 minutes on CPU.
- **mTLS.** `ingestion` serves gRPC on port 8080 inside the compose network (not published) with its own certificate from `crosscodex-local-certs-ingestion`, and accepts only the daemon's client certificate (CN `client`). `crosscodexd` gets `CROSSCODEX_INGESTION_ADDRESS=ingestion:8080` and dials with its global `tls` settings.
- **Shared volume.** Ingestion writes each conversion under `/var/lib/crosscodex/objects/<tenant>/documents/` and returns its `file://` path; `crosscodexd` reads it from the same volume at the same path (its `storage.objects.base_path`). Both run as uid and gid 65532.
- **RustFS.** `INGESTION=rustfs` needs `RUSTFS_ACCESS_KEY` and `RUSTFS_SECRET_KEY` in `deploy/.env` (or the environment), for `up` and for `down`; otherwise compose refuses the overlay and names the missing key (podman-compose: `required variable RUSTFS_ACCESS_KEY is missing a value`). Generate each with `openssl rand -hex 24`. A one-shot `rustfs-init` creates the bucket if it is missing. Both services address RustFS path-style at `http://rustfs:9000`; `crosscodexd` receives the keys as `AWS_ACCESS_KEY_ID` / `AWS_SECRET_ACCESS_KEY`, so an S3 backup destination cannot use other credentials in the same stack.

`task test:integration:ingestion` tests both layouts end to end: it brings the stack up with each overlay set under its own project (`crosscodex-ingestion-test`, port 50351), imports a real PDF through the gateway, checks the stored catalog and that an oversize document is refused with nothing stored, and tears the stack down. It needs `deploy/.env` as `deploy:smoke` does, and generates fresh RustFS keys per run.

These overlays are for trying ingestion locally and for CI, not for production: ingestion's own in-toto attestation is off (`ATTESTATION_ENABLED=false`; `crosscodexd`'s attestations are unaffected), RustFS traffic is plain HTTP inside the compose network, and the RustFS keys are its root credentials.

### Run smoke test

Container-driven end-to-end smoke test (bring up the stack, import a catalog and run its analysis over mTLS, tear down):

```bash
task deploy:smoke
```

Running inside a container with no systemd (an agent or CI sandbox)? See [Running the smoke stack in a systemd-less dev container](../docs/dev/podman-dev-container.md) for healthcheck, `TMPDIR`/`STORAGE_DRIVER` and shared-network fixes.

**Offline by default — no API key required.** Unlike `deploy:up` (which routes the gateway to real OpenAI), the smoke test backs the stack with a local Ollama provider so it runs self-contained. It builds a baked-model image (`llama3.2:1b` + `granite-embedding:30m`, reused from the integration stack), renders a smoke-only gateway config that points the `default`/`embed` aliases at Ollama, and layers an offline overlay onto `compose.yaml` plus the gateway fragment (`deploy/compose.offline.yaml` for LiteLLM, `deploy/compose.offline-praxis.yaml` for Praxis). Production `deploy/compose.yaml` is untouched and stays OpenAI-backed. Your `deploy/.env` still needs `CROSSCODEX_LLM_DEFAULT_MODEL=default` and `CROSSCODEX_LLM_EMBEDDING_MODEL=embed`, but `OPENAI_API_KEY` / `CROSSCODEX_LLM_API_KEY` may be any non-empty placeholder (Ollama ignores them). Without deploy/.env, deploy:smoke stops before building or starting anything and prints the copy instruction.

The smoke test waits up to `SMOKE_JOB_TIMEOUT` seconds (default `120`) for the analysis job to finish, which suits a GPU or remote model. CPU-only inference on the baked model takes several minutes, so raise it there, for example `task deploy:smoke SMOKE_JOB_TIMEOUT=600`. A value that is not a whole number of seconds from 1 to 999999 is rejected before anything starts.

To point the smoke test at an existing Ollama instead of the baked container, pass `OLLAMA_HOST` (and optionally the model names):

```bash
task deploy:smoke OLLAMA_HOST=http://your-host:11434 \
  OLLAMA_CHAT_MODEL=llama3.2:1b OLLAMA_EMBED_MODEL=granite-embedding:30m
```

The `OLLAMA_HOST` override works with `LLM_GATEWAY=litellm` only. The host is probed and its models pulled before the stack starts, so an unreachable provider or missing model fails fast. `OLLAMA_HOST` may omit the scheme (`your-host:11434`); `http://` is assumed.

To use an Ollama running on your **host machine**, point at loopback — `OLLAMA_HOST=localhost:11435` (any port other than the baked default `11434`). LiteLLM runs in the compose bridge network, so `deploy/local_up.sh` rewrites a `localhost`/`127.0.0.1` host to `host.containers.internal` when rendering the LiteLLM config, and the `compose.offline-remote.yaml` overlay maps that name to the host gateway. This needs podman ≥ 4.1 (or a docker-compose that supports `host-gateway`). A `localhost` override is reachable from the host for the pre-flight probe but only reachable from the container via this rewrite — without it, `localhost` inside the container is the container itself.

#### llama.cpp, vLLM or another OpenAI-compatible server

To back the smoke test with any server that speaks the OpenAI API (`/v1/models`, `/v1/chat/completions`, `/v1/embeddings`), such as `llama-server`, pass `OPENAI_COMPAT_HOST` instead of `OLLAMA_HOST`:

```bash
task deploy:smoke OPENAI_COMPAT_HOST=http://localhost:18080 \
  OPENAI_COMPAT_CHAT_MODEL=qwen4-35b-a3b OPENAI_COMPAT_EMBED_MODEL=qwen3-embedding-8b
```

- **Model IDs** are the ones the server lists at `GET /v1/models` (for llama.cpp's router mode, the preset names). The defaults are `qwen4-35b-a3b` and `qwen3-embedding-8b`. Before anything starts, the host is probed and both IDs must be listed; nothing is pulled, so the server must already be configured to serve them. A missing model fails with the IDs the server does list.
- **The chat model must answer without thinking first.** Each analyzer gives the model an answer budget (`max_tokens`: compiled defaults classification 20, the others 200 to 300; `deploy/config.yaml` sets 4096 for `relationship` and `requires`, and 8192 for `critique`). A reasoning model spends that budget thinking and can return an empty answer. The smoke gateway config (`deploy/litellm/config.openai-compat.yaml.tmpl`) sends `chat_template_kwargs: {enable_thinking: false, reasoning_effort: "low"}` on every chat alias except `critic` (`default`, `panel-1..3`), which llama.cpp passes to the model's chat template; most templates ignore the kwargs they do not use. Qwen3-family models honor `enable_thinking` and stop thinking. `gpt-oss` ignores it and reasons at `reasoning_effort` (default medium), so `low` caps it, but it still reasons a little: the 4096 budget covers its long tail. A budget is a ceiling: a model that answers directly stops sooner and is billed only for the tokens it used. Changing a budget changes the result-cache keys.
- **Some models reject the default thinking kwargs.** A chat template can treat `enable_thinking: false` together with `reasoning_effort` as a conflict (Qwen4-family templates do) and fail every call with HTTP 500; the job then stops at the panel probe with `llm_unavailable`, before any analysis call. List such a model in `OPENAI_COMPAT_THINKING_KWARGS` as comma-separated `<model>=<kwargs>` entries, where `<kwargs>` is `enable_thinking`, `reasoning_effort`, `both` or `none`:

  ```bash
  task deploy:smoke OPENAI_COMPAT_HOST=http://localhost:18080 \
    OPENAI_COMPAT_CHAT_MODEL=<model> OPENAI_COMPAT_THINKING_KWARGS=<model>=enable_thinking
  ```

  The entry applies to every alias that resolves to that model (`default` and any of `panel-1..3`), never to `critic`, which sends no thinking kwargs; a model that is not listed gets both. Unset or empty selects the default, `qwen4-35b-a3b=enable_thinking`, which applies only while that model is the chat model or a panel model; write `qwen4-35b-a3b=both` to send it both anyway. The renderer refuses an entry that is malformed, repeats a model, or names a model that is neither the chat model nor a panel model, and refuses the variable without `OPENAI_COMPAT_HOST`; nothing is written in those cases. To see which kwargs a model accepts, send it one `/v1/chat/completions` request with each combination. A model that keeps reasoning whatever it is sent returns empty content at the 20-token classification budget, so use it for a panel alias rather than as the chat model.
- **Embedding size** doesn't matter: embeddings are stored without a fixed dimension (`qwen3-embedding-8b` returns 4096).
- **First calls are slow.** A server that loads models on demand (llama.cpp router mode, llama-swap) takes tens of seconds to load a model, and longer for bigger ones. That can exceed crosscodex's request and probe timeouts (`deploy/config.yaml` sets `llm.timeout: 600` and `llm.probe_timeout: 180`; the compiled defaults are 30 seconds for both) and fail the job as `llm_unavailable` with a message saying the model may still be loading; see [Tuning a self-hosted model server](#tuning-a-self-hosted-model-server).
- **Gateway and address:** it works with `LLM_GATEWAY=litellm` only, and refuses to run together with a non-default `OLLAMA_HOST`. A loopback host is rewritten to `host.containers.internal` the same way as for Ollama, and `http://` is assumed when no scheme is given.

#### Panel aliases

The relationship and requires panels each ask three models, through the gateway aliases `panel-1`, `panel-2` and `panel-3` (`analysis.*.models` in `deploy/config.yaml`). The critique asks one, the `critic` alias (see [Critic alias](#critic-alias)). Point them at three different providers or model families for independent votes; the daemon refuses a panel whose aliases resolve to the same model, or that lists fewer than two distinct aliases, unless that stage sets `allow_shared_panel_models`. `default` stays the classification alias and `embed` the embedding alias.

The daemon checks this before a job's analysis calls, by sending each panel alias one minimal request and comparing the upstream model behind it. A gateway that names the model in its reply is used as is. A LiteLLM gateway replies with the alias itself, so the daemon reads the model from `GET /v1/model/info` (the entry whose deployment ID and alias match the reply; the key must be allowed to read it). Two aliases are shared when their models are equal ignoring case or a provider prefix (`openai/m` and `hosted_vllm/m`). When the model cannot be found (no deployment ID, no `/v1/model/info`, no matching entry) the stage is refused as unknown unless `allow_shared_panel_models` is set; a catalog read that fails (the key is refused, the gateway is down) fails the stage, or with the allowance is recorded as that alias's fault and the stage runs. A failed probe call fails the stage whatever that setting is. Only the model name is read from the catalog, never its base URLs or keys. `crosscodex run status` lists, for every panel stage, the model each alias reported and whether the allowance was in effect (stored with the stage when the check runs, so a resumed job still shows it; a completed stage from before this check reads "panel independence not recorded"). The signed attestation link of each panel analyzer records the same (`panel.models`, `panel.allow_shared`, `panel.independence`).

The check is a snapshot taken when the job's panel stages start, from the one deployment that served each probe. It cannot see two ways to defeat it: a gateway that load-balances one alias over several deployments can pass the check and later route calls to a model another alias also uses, and the same weights served under different names (a quantization or version suffix, say) read as different models. Give each alias a single deployment, and name the models behind the aliases so the names differ only when the weights do.

- **Production** (`deploy/litellm/config.yaml`, `deploy/praxis/config.yaml`, `deploy/praxis/config.models.yaml`): edit the three entries to name your provider's models. The shipped OpenAI example uses `gpt-6.1-terra`, `gpt-5.4-mini` and `gpt-5.6-terra`, current OpenAI API models that serve Chat Completions. They pass the check because they are different models, but one provider cannot give three model families, so point the aliases at different providers or families for real independence. Keep the two Praxis files in sync.
- **Smoke stack:** the renderer takes a comma-separated list of exactly three model names, in `panel-1..3` order. Names may contain only letters, digits and `. - _ : /`; two or four names, an empty element or a space fails with an error naming the variable and value.

  | Variable | Used with | Default when unset or empty |
  |---|---|---|
  | `OPENAI_COMPAT_PANEL_MODELS` | `OPENAI_COMPAT_HOST` (LiteLLM) | `qwen4-35b-a3b,inkling-2-mini,qwen3.8-27b` (the server must serve them) |
  | `OLLAMA_PANEL_MODELS` | Ollama (LiteLLM or Praxis) | the chat model three times |

  ```bash
  task deploy:smoke OPENAI_COMPAT_HOST=http://localhost:18080 \
    OPENAI_COMPAT_PANEL_MODELS=qwen4-35b-a3b,inkling-2-mini,qwen3.8-27b
  ```

  With the Ollama default all three aliases are one model, so `deploy/compose.offline.yaml` and `deploy/compose.offline-praxis.yaml` set `CROSSCODEX_ANALYSIS_{RELATIONSHIP,REQUIRES,CRITIQUE}_ALLOW_SHARED_PANEL_MODELS=true` on `crosscodexd`. `deploy/compose.offline-remote.yaml` (a remote Ollama or an OpenAI-compatible server) passes the same variables through, as `false` by default for relationship and requires and `true` for critique (its default). `deploy/local_up.sh` sets them to `true` only for an Ollama run without `OLLAMA_PANEL_MODELS`, so an explicit three-model list and the OpenAI-compatible path stay checked by the daemon. The single-model Ollama smoke stack therefore does not exercise the diversity check; production never sets these.

#### Critic alias

The critique stage asks one model, through the gateway alias `critic` (`analysis.critique.models` in `deploy/config.yaml`). It re-reads each verdict the panels accepted from the two requirements alone and reasons before its verdict, so its alias keeps the model's reasoning on, while the panel aliases turn it off because they answer far more calls. A single alias is deliberate: `analysis.critique.allow_shared_panel_models` defaults to `true`, and the critic may be the same model as a panel alias. The critique makes one call per accepted verdict, each slower than a panel call; `deploy/config.yaml` gives it `max_tokens: 8192` for the reasoning and the answer, and `llm.timeout: 600`.

- **Production** (`deploy/litellm/config.yaml`, `deploy/praxis/config.yaml`, `deploy/praxis/config.models.yaml`): `critic` maps to the same model as `panel-3`. Point it at the model you want to review with; leave its reasoning on (no `reasoning_effort: none` or `enable_thinking: false` for it). Keep the two Praxis files in sync.
- **Smoke and local stacks:** the renderer takes one model name, with the same character rule as the panel lists; an invalid value fails with an error naming the variable and value, and nothing is written.

  | Variable | Used with | Default when unset or empty |
  |---|---|---|
  | `OPENAI_COMPAT_CRITIC_MODEL` | `OPENAI_COMPAT_HOST` (LiteLLM) | the third model of `OPENAI_COMPAT_PANEL_MODELS` (the server must serve it) |
  | `OLLAMA_CRITIC_MODEL` | Ollama (LiteLLM or Praxis) | the third model of `OLLAMA_PANEL_MODELS`, so the chat model by default |

  ```bash
  task deploy:smoke OPENAI_COMPAT_HOST=http://localhost:18080 \
    OPENAI_COMPAT_CRITIC_MODEL=qwen3.8-27b
  ```

  The openai-compat template sends the critic no `chat_template_kwargs`, so its model reasons at its chat template's default. `OPENAI_COMPAT_THINKING_KWARGS` never changes the critic, even when the critic's model is also a panel model.

#### Tuning a self-hosted model server

Which models you run is your choice. For a starting point, the [2026-12-20 evaluation record](../test/eval/crosswalk/results/2026-12-20-typed-judges-and-held-out-pair.md#models) lists the models, quantizations, reasoning settings and answer budgets the project's published scores were measured with. Other models or quantizations can score differently, so [check your setup](../docs/validating-results.md).

Changing how a model is served (quantization, inference settings, server version) can change its answers without changing its name, and the result cache can't see that. After such a change, set a new `llm.model_revisions` label for every alias that uses the model, or run once with `--no-cache`, so a job doesn't mix old and new answers.

These settings apply to the smoke stack and to a production stack pointed at your own server (see [LLM gateway configuration](#llm-gateway-configuration)). Gateway settings are per alias, in `deploy/litellm/config.yaml` (the smoke stack renders `deploy/litellm/config.openai-compat.yaml.tmpl` instead). crosscodex settings are in `deploy/config.yaml`; restart `crosscodexd` after changing them.

| Setting | Where | Default | Change it when |
|---|---|---|---|
| Thinking on or off | Gateway alias: `extra_body: {chat_template_kwargs: {enable_thinking: …, reasoning_effort: …}}` (`enable_thinking` for Qwen3-family templates, `reasoning_effort` for gpt-oss; a template ignores the one it does not use) | `false` and `"low"` on every chat alias except `critic` in the smoke template; otherwise the model's own default | You want reasoning for one analyzer (see below). |
| Which alias each analyzer uses | `analysis.classification.model` (empty means `llm.default_model`), and the `models` list of `analysis.relationship`, `analysis.requires`, `analysis.critique`, `analysis.artifacts` and `analysis.artifact_adjudication` | `default`; `critic` for `analysis.critique` | You want one analyzer on a different alias, such as one with thinking on. |
| Answer budget per analyzer | `analysis.classification.max_tokens` (20), `analysis.relationship.max_tokens` (300), `analysis.requires.max_tokens` (300), `analysis.critique.max_tokens` (300), `analysis.artifact_adjudication.max_tokens` (200), `analysis.artifacts.max_tokens` (no default; set it when you enable artifacts) | as listed (compiled); `deploy/config.yaml` sets 4096 for relationship and requires, and 8192 for critique | The model reasons before answering: the budget must hold the reasoning and the answer. It can't be raised in the gateway: crosscodex always sends its own `max_tokens`, and the request's value wins over an alias's. Global only (no tenant override). A new value changes the requests, so earlier cached results for that analyzer are not reused. |
| Truncated answers a stage tolerates | `analysis.engine.max_truncated_rate`; global only | 0.05 | A model whose reasoning can't be turned off runs out of budget now and then at random. A stage stops only when more than this share of its tasks got no answer within `max_tokens`; at or below it, those tasks are failed tasks like timed-out ones and the stage completes without them. Set 0 to stop on any truncated answer. If most answers truncate, raise the budget instead. |
| crosscodex request timeout | `llm.timeout` (seconds); per tenant `llm.tenant_overrides.<tenant>.timeout` | 30; `deploy/config.yaml` sets 600 | It must cover the slowest reply, and a cold model load if a model can unload mid-job. Size it for the slowest model's full answer budget: the budget divided by that model's tokens per second, since a reasoning model can spend most of its budget (4096 tokens for a panel, 8192 for the critique critic) before answering. Keep it below `analysis.engine.task_timeout` (`deploy/config.yaml` sets 15m): a stage whose workers send nothing for that long re-sends every pending task as lost. A call that completes but spends the whole budget reasoning fails differently, as `output_truncated`, which stops the stage with error class `llm_output_truncated` once more than `analysis.engine.max_truncated_rate` of its tasks do: raising this timeout without the budget can turn tolerated timeouts into that. The compose stack sets `llm.gateway_mode: true`, which turns crosscodex's own retries off, so a timeout fails the call outright. |
| Tasks in flight | `worker.max_in_flight`; global only | 1 | The server answers requests in parallel (llama.cpp `--parallel N`, vLLM): set it to N so crosscodex keeps every slot busy. Higher values only queue at the server, so `llm.timeout` must cover that wait. |
| Stages of a job one at a time | `analysis.engine.sequential_stages`; global only | `true` | Stages that depend on the same earlier stage (relationship and requires both follow embedding) could run together, but their tasks share one queue, so the server would be asked for both stages' models at once. On, they run one after another, so a server that holds one large model at a time keeps one model loaded per batch of tasks; a failed stage still lets the next run. Set `false` if the server can hold every stage's models at once: the stages then share its capacity and the job finishes sooner. |
| Sharing between jobs | `worker.tasks_per_turn`; global only | 8 | Jobs running at once take turns on the worker slots, this many tasks per turn, so a small job does not wait for a large one to finish. If the jobs use different models and the server loads models on demand, each change of turn can swap models: raise it to swap less often, lower it to let small jobs through sooner. |
| crosscodex model probe timeout | `llm.probe_timeout` (seconds); global only | 0 (uses `llm.timeout`); `deploy/config.yaml` sets 180 | Each job first sends every model alias one minimal request, the probe, which is the call that triggers a cold load. Set it to cover your slowest cold load, so the load finishes without raising `llm.timeout` for every analysis call; a hung gateway is then still detected after `llm.timeout`. A probe that times out fails the job as `llm_unavailable`, saying the model may still be loading. |
| Gateway's wait on the server | Gateway alias: `timeout` in `litellm_params` (LiteLLM's setting, in seconds) | LiteLLM's default | Keep it at least the larger of `llm.timeout` and `llm.probe_timeout`, so the gateway doesn't give up first. |
| Keeping models loaded | The model server, for example a longer idle `ttl` or preloading presets at startup in llama-swap | Server-specific | You want to avoid a cold load at the start of each job. Keeping the chat and embedding models resident avoids it; `llm.probe_timeout` should still cover a cold load after the server restarts. |

**Thinking is off for a reason.** Measured on a Ryzen AI Max+ 395 (128 GB) with llama.cpp and `qwen3.8-flash-next`:

- **Thinking off:** a classification took 5 tokens (0.2 s), and a relationship pair 58 tokens (3.5 s).
- **Thinking on:** the same calls took 670 to over 4,000 tokens, at about 26 tokens per second for one call, or 46 in total for four at once. That's 45 to 225 seconds per call. Half of them were still thinking at 4,096 tokens and returned no answer.

So a crosswalk that takes hours without thinking would take days with it. The critique's `critic` alias is the deliberate exception: it makes one call per accepted verdict rather than one per candidate pair and model, and the critic judges better when it reasons, so the shipped gateway configs leave its reasoning on (see [Critic alias](#critic-alias)). Memory wasn't the limit: the chat and embedding models stayed loaded together. The limit is generation speed. A model whose reasoning can't be turned off, such as `gpt-oss`, is a poor fit for the default budgets: its stages fail with error class `llm_output_truncated` once more than `analysis.engine.max_truncated_rate` of their answers run out of budget (see [Troubleshooting](#a-stage-stops-tasks-got-no-answer-from-the-model-within-their-max_tokens-budget)).

To use thinking where it pays, on an analyzer with few calls such as `artifact_adjudication`:

1. Add a second alias with thinking on, next to `default`:
   ```yaml
   - model_name: default-thinking
     litellm_params:
       model: openai/qwen3.8-flash-next
       api_base: http://host.containers.internal:18080/v1
       api_key: "sk-unused"
       timeout: 900
       extra_body:
         chat_template_kwargs:
           enable_thinking: true
   ```
2. Point only that analyzer at it, give it a budget for its reasoning, and raise the timeout to cover the slowest reply:
   ```yaml
   llm:
     timeout: 900
   analysis:
     artifact_adjudication:
       models: [default-thinking]
       max_tokens: 8192
   ```

The other analyzers keep the fast `default` alias. A larger `max_tokens` also costs more on a paid API: every reasoning token is billed.

The smoke test is fully isolated and ephemeral, so it can run alongside a live production stack:

- It runs under its own compose project (`crosscodex-smoke`), with its own data volumes, its own key volumes (`crosscodex-smoke-certs`, `crosscodex-smoke-client-certs` and `crosscodex-smoke-attestation-keys`) generated from a throwaway host cert dir, and its own published gateway port (`50151`, leaving production's `50051` untouched).
- Everything — containers, data volumes, all three key volumes, and the temporary PKI dir — is torn down on exit, whether the test passes, fails, or is interrupted. Nothing survives the run.

The same `deploy:*` tasks and `compose.yaml` serve every stack. They read which one to act on from `COMPOSE_PROJECT_NAME`, `CROSSCODEX_CERTS_VOLUME`, `CROSSCODEX_CLIENT_CERTS_VOLUME`, `CROSSCODEX_ATTESTATION_KEYS_VOLUME`, `CROSSCODEX_GATEWAY_PORT` and `CERTS_DIR`, whose defaults are the production stack's. `deploy:smoke*` and `deploy:local*` set all of them themselves, so values exported in your shell do not redirect them. In v0.0.1 they did, and a teardown could drop another stack's volumes: with v0.0.1, unset these variables before running either.

`deploy:smoke` is a thin wrapper over two tasks you can also run on their own to debug a failing run:

```bash
task deploy:smoke:up     # bring up the isolated stack + run the round-trip, then LEAVE it running
task deploy:smoke:down   # tear the isolated stack down: drop its volumes and throwaway PKI
```

`deploy:smoke` runs `smoke:up` and always runs `smoke:down` afterward (via a deferred command), so the stack is cleaned up whether the run passes, fails, or is interrupted. Run `smoke:up` alone to keep the stack up for inspection (`task deploy:logs`, exec into a container), then `smoke:down` when finished. Both act on the same isolated project (`crosscodex-smoke`), so `smoke:down` never touches a live production stack.

### Stop the stack

Stop all services but preserve data volumes:

```bash
task deploy:down
```

To stop **and** delete data volumes (PostgreSQL data, NATS JetStream, object storage):

```bash
task deploy:down VOLUMES=1
```

**Warning**: `VOLUMES=1` is destructive and deletes all catalogs, analysis results, and objects.

## Backups

CrossCodex backs up PostgreSQL (WAL-G base backups plus continuous WAL archiving, which enables point-in-time recovery), every tenant's object store, and the three JetStream audit streams into versioned backup points on a local or S3 destination. Backup requires an external NATS server (`nats.url` set); it refuses in embedded mode.

### Enable

1. Copy the WAL-G env file (used by the `db` service and the restore one-shot) and edit it for your destination:

   ```bash
   cp backup.env.example backup.env
   ```

2. Uncomment `CROSSCODEX_BACKUP_DSN` in `.env` (see `.env.example`) and replace `change-me` with a real hex password; it is a `postgres://` URL for `backup_user`.

   The `migrate` service sets `backup_user`'s password from that DSN when the stack starts; no manual `ALTER ROLE` is needed.

3. Bring the stack up with the compose files. Every backup and restore command below names the LiteLLM fragment; if you run `LLM_GATEWAY=praxis`, use `compose.gateway-praxis.yaml` in its place (add `-f compose.gateway-praxis-models.yaml` after it if you also use `PRAXIS_MODELS_ENDPOINT=true`):

   ```bash
   docker compose -f compose.yaml -f compose.gateway-litellm.yaml -f compose.backup.yaml up -d
   ```

`backup.config.yaml` (mounted into `crosscodexd`) and `backup.env` (WAL-G's settings on `db`) must name the **same destination** — keep both in step when switching between local and S3.

### Encryption requirement (security)

Backups hold a second copy of all tenant evidence; protect the destination like primary data:

- **S3**: enable SSE-KMS on the bucket and attach a bucket policy that denies unencrypted `PutObject` and non-TLS requests.
- **Local**: the volume layout is group 10001 only, mode `2770`; keep the host directory backing the volume at mode `0700`.
- Client-side encryption is **not implemented yet** — destination-side encryption (above) is the only protection today.

### Run and verify

```bash
docker compose -f compose.yaml -f compose.gateway-litellm.yaml -f compose.backup.yaml exec crosscodexd /crosscodexd admin backup run
docker compose -f compose.yaml -f compose.gateway-litellm.yaml -f compose.backup.yaml exec crosscodexd /crosscodexd admin backup list
docker compose -f compose.yaml -f compose.gateway-litellm.yaml -f compose.backup.yaml exec crosscodexd /crosscodexd admin backup verify [--point ID]
```

Exit codes: `0` ok, `1` failure or stale, `2` usage error. `verify` reports a store stale once its newest backup point is older than `backup.max_age.postgres` / `.objects` / `.nats` (default `26h` each).

There is no in-daemon scheduler yet (sub-project 2 of issue #36); run `backup run` from cron or a systemd timer until it lands.

`backup run` and a non-dry-run `retention scan` share one global advisory lock and exclude each other — the lock is global, so two non-dry-run retention scans (any tenants) also exclude each other. Whichever side loses the race exits `1` with `backup/retention in progress, retry later`; retry it once the winner finishes. A `retention scan --all-tenants` scans tenants one at a time, so it never contends with itself, but a tenant whose scan loses the race to a backup is reported as failed and the run exits `1` after the remaining tenants.

### Restore

1. Stop crosscodexd:

   ```bash
   docker compose -f compose.yaml -f compose.gateway-litellm.yaml -f compose.backup.yaml stop crosscodexd
   ```

2. Pick a backup point:

   ```bash
   docker compose -f compose.yaml -f compose.gateway-litellm.yaml -f compose.backup.yaml run --rm --no-deps crosscodexd admin backup list
   ```

   For point-in-time recovery, pick a target time `T` and use the newest point whose objects/NATS capture windows end at or before `T` (Postgres itself recovers to the exact time `T` via `--target-time` below).

3. Recreate an empty pgdata volume. podman-compose has no `rm` command, so remove the containers with the engine, selected by their compose labels (`<project>` is the compose project: `deploy` for `task deploy:up`, or `COMPOSE_PROJECT_NAME`). Podman refuses to remove `db` while the containers that depend on it exist, so `crosscodexd` and `migrate` go too; step 7 recreates them. With podman, replace `docker` with `podman`:

   ```bash
   docker compose -f compose.yaml -f compose.gateway-litellm.yaml -f compose.backup.yaml stop db
   for svc in crosscodexd migrate db; do
     docker ps -aq --filter label=com.docker.compose.project=<project> --filter label=com.docker.compose.service=$svc | xargs -r docker rm -f
   done
   docker volume rm <project>_crosscodex-pgdata
   ```

4. Restore Postgres from the point's `base_...` backup name (see it in the `list` output):

   ```bash
   docker compose -f compose.yaml -f compose.gateway-litellm.yaml -f compose.backup.yaml --profile restore run --rm db-restore <base_...> [--target-time T]
   ```

5. Start the database and wait for recovery to finish:

   ```bash
   docker compose -f compose.yaml -f compose.gateway-litellm.yaml -f compose.backup.yaml up -d db
   ```

   Poll `SELECT pg_is_in_recovery();` (as the `crosscodex` superuser) until it returns `f`.

6. Restore objects and audit streams:

   ```bash
   docker compose -f compose.yaml -f compose.gateway-litellm.yaml -f compose.backup.yaml run --rm --no-deps crosscodexd admin backup restore --point <id>
   ```

7. Start crosscodexd and confirm:

   ```bash
   docker compose -f compose.yaml -f compose.gateway-litellm.yaml -f compose.backup.yaml up -d crosscodexd
   docker compose -f compose.yaml -f compose.gateway-litellm.yaml -f compose.backup.yaml exec crosscodexd /crosscodexd admin backup verify
   ```

### Consistency model

Postgres is captured first and is authoritative. The objects and JetStream steps that follow it may end up slightly ahead — never behind — because the backup/retention advisory lock blocks purges for the whole run, so nothing a completed Postgres capture already references can disappear before the later steps copy it. The AGE graph needs no separate backup: it is a materialized view rebuilt from Postgres.

### Troubleshooting

| Message                                                     | Meaning                                                                                                                                                                                                                                                                                                                                                                                                                             |
|-------------------------------------------------------------|-------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `refusing to restore: ... is not empty`                     | Restore refuses to write over an existing target, so a refusal changes nothing: `crosscodex-db-restore` checks that PGDATA is empty; `admin backup restore` checks that each tenant's object store is empty (`already holds N object(s)`) and that no target JetStream stream already exists (`already exists on the NATS server`). Recreate the pgdata volume, empty the tenant's object prefix, or delete the stream, then retry. |
| `JetStream backup and restore need an external NATS server` | `nats.url` is empty (embedded mode). Point it at an external NATS server; backup and restore do not support the embedded server.                                                                                                                                                                                                                                                                                                    |
| `verify` reports `FAILURE` under WAL CHECK                  | An archived WAL segment is missing: point-in-time recovery across the gap is impossible. Take a new `backup run` to restart the WAL chain. A gap within the newest `WALG_UPLOAD_CONCURRENCY` segments (default 16) instead reports `WARNING` ("probably uploading") and does not fail verify.                                                                                                                                       |
| `backup is disabled`                                        | `backup.destination.backend` is empty. Set it to `local` or `s3` and set `backup.dsn` (or `CROSSCODEX_BACKUP_DSN`), then retry.                                                                                                                                                                                                                                                                                                     |

## Retention purges and catalog retire

The stack has no purge credential and no retention archive unless you load `compose.retention.yaml`, so `crosscodex catalog retire` and a `crosscodex admin retention scan` without `--dry-run` fail with `FailedPrecondition`; dry-run scans, stats and legal holds work either way. To enable both:

1. Set `CROSSCODEX_DATABASE_PURGE_DSN` in `deploy/.env` (see `.env.example`; a hex password from `openssl rand -hex 24`). `migrate` sets `purge_user`'s password from it.
2. Load the overlay on every compose call, e.g. `task deploy:up COMPOSE_OVERLAY=compose.retention.yaml` and `task deploy:down COMPOSE_OVERLAY=compose.retention.yaml`. Compose refuses the overlay while the DSN is unset.

The overlay passes the DSN to `migrate` and `crosscodexd` (`database.purge_dsn`), mounts `retention.config.yaml` as a `conf.d` drop-in that sets `retention.archive` to the local backend at `/var/lib/crosscodex/archive`, and adds the `crosscodex-archive` volume there. Tiers and the scan schedule keep their defaults, so nothing is purged until an admin runs a scan or a retire. A purge copies the data into the archive and then deletes it from the database and object store; [Data Retention & Legal Holds](../docs/retention-and-legal-holds.md) describes the tiers. `task deploy:local RETENTION=1` does all of this for the local stack.

## Tenant administration

`crosscodexd admin tenant` creates, lists, suspends, resumes, deletes and restores tenants, and `crosscodexd admin reviewer` registers the people who record verdicts, as the `tenant_admin` role. That role holds no table privileges; it can only call the `SECURITY DEFINER` tenant administration functions of the initial schema.

1. Uncomment `CROSSCODEX_DATABASE_TENANT_ADMIN_DSN` in `.env` (see `.env.example`) and replace `change-me` with a real hex password, then run `task deploy:up` again. The `migrate` service sets `tenant_admin`'s password from that DSN, and the recreated `crosscodexd` container picks up the variable.

2. Run the commands inside the container, from `deploy/`. They name the LiteLLM fragment; for `LLM_GATEWAY=praxis` use the Praxis fragments as in [Backups](#enable):

   ```bash
   docker compose -f compose.yaml -f compose.gateway-litellm.yaml exec crosscodexd /crosscodexd admin tenant list
   docker compose -f compose.yaml -f compose.gateway-litellm.yaml exec crosscodexd /crosscodexd admin tenant create --tenant acme --display-name "Acme Corp"
   docker compose -f compose.yaml -f compose.gateway-litellm.yaml exec crosscodexd /crosscodexd admin tenant suspend --tenant acme
   ```

A suspended tenant's requests are refused with `PermissionDenied` until `admin tenant resume`.

Tenants and reviewers are never removed; they are soft-deleted, and a deleted one can be hidden behind a pseudonym. `adjudicate artifacts decide` accepts only registered reviewers. The identity commands (`admin tenant delete|restore|hide|unhide`, `admin reviewer add|list|delete|restore|hide|unhide`, `admin identity trace|export`) run the same way. All but `reviewer list` and `identity export` need `--by` and `--reason` and are signed with the attestation keypair in `deploy/certs/` (`attestation.private_key_path` and `attestation.public_key_path` in `deploy/config.yaml`), plus the same `CROSSCODEX_DATABASE_TENANT_ADMIN_DSN`. For example:

```bash
docker compose -f compose.yaml -f compose.gateway-litellm.yaml exec crosscodexd /crosscodexd admin reviewer add --tenant acme --reviewer jdoe --by alice --reason "joined review team"
docker compose -f compose.yaml -f compose.gateway-litellm.yaml exec crosscodexd /crosscodexd admin tenant delete --tenant acme --by alice --reason "contract ended"
docker compose -f compose.yaml -f compose.gateway-litellm.yaml exec crosscodexd /crosscodexd admin tenant restore --tenant acme --by alice --reason "contract renewed"
```

`admin identity export` writes the whole identity audit log as JSON Lines to a new file (mode `0600`; an existing file is never overwritten). The file holds the real IDs of hidden tenants and reviewers, so treat it as sensitive. Write it to the container's `/tmp` and copy it out; the container copy is discarded when the container is removed (for example by a compose `down`):

```bash
docker compose -f compose.yaml -f compose.gateway-litellm.yaml exec crosscodexd /crosscodexd admin identity export --out /tmp/identity-audit.jsonl
docker compose -f compose.yaml -f compose.gateway-litellm.yaml cp crosscodexd:/tmp/identity-audit.jsonl ./identity-audit.jsonl
chmod 600 ./identity-audit.jsonl
```

A deleted tenant is refused like a suspended one, and also by every service. `tenant restore` brings it back as `suspended`; run `admin tenant resume` to reactivate it. See [Tenant administration](../docs/daemon-administration.md#tenant-administration) for what each command does.

The gateway checks tenant status with one uncached database query per request or stream, on the same pool as application queries (`database.max_conns`, default 10). Suspension therefore takes effect on the next request. Under heavy concurrency, raise `database.max_conns`: an exhausted pool refuses requests with `Unavailable`.

## Decommissioning

The identity audit log (`identity_events`) is permanent: no command deletes it, and the schema teardown (`001_initial_schema.down.sql`) refuses while it holds any record. To retire a deployment:

1. Export the audit log as shown in [Tenant administration](#tenant-administration) and store the file securely; it holds the real IDs of hidden tenants and reviewers. Each line keeps the signed `request` and `attestation` bytes, so events stay verifiable with the attestation public key, which you should keep alongside it.
2. Take a final backup if you need the rest of the data (see [Backups](#backups)).
3. Remove the database with its volume: `docker compose -f compose.yaml -f compose.gateway-litellm.yaml down -v` (run from `deploy/`; use the Praxis fragments instead if you ran `LLM_GATEWAY=praxis`), or `DROP DATABASE` on an external server. Dropping the database never runs the schema teardown.

## What's next

The single-host compose stack is suitable for evaluation and small-scale production use. For multi-host deployments, distributed role assignment, or FIPS 140 container images, see issue [#17](https://github.com/complytime-labs/crosscodex/issues/17).

## Troubleshooting

### Gateway health check fails

If `task deploy:up` times out waiting for `/healthz`:

1. Check recent logs: `task deploy:logs -- crosscodexd`
   `/healthz` returns 503 until every dependency the gateway reports (the database, NATS and the graph database) is healthy. In the JSON body `status` fields are numeric enum values; each `services.<name>.message` carries the reason (e.g. `database unreachable`, `nats unreachable`). To read it, run `curl -s --cacert deploy/certs/ca.pem https://localhost:50051/healthz`.
2. Verify the `.env` file is populated (especially `POSTGRES_PASSWORD`, `APP_USER_PASSWORD`, `GRAPH_USER_PASSWORD` and `CROSSCODEX_LLM_API_KEY`), and that `migrate` succeeded: `task deploy:logs -- migrate`
3. Ensure no other service is bound to port 50051 on the host: `ss -lntp | grep 50051`
4. Verify the certs volumes exist and are populated: `podman volume inspect crosscodex-certs-db crosscodex-certs-nats crosscodex-certs-litellm crosscodex-certs-praxis crosscodex-certs-crosscodexd crosscodex-certs-ingestion crosscodex-client-certs crosscodex-attestation-keys` (or `docker volume inspect`)

### CLI connection refused

If the CLI fails to connect from the host:

- Verify the gateway container is running: `podman ps | grep crosscodexd` (or `docker ps`)
- Check that the published port is bound: `ss -lntp | grep 50051`
- Confirm the CA and client certificate paths are correct (relative to your current directory)
- Use `--verbose` or `--debug` on the CLI command for detailed connection logs

### crosscodexd exits with `cannot reach LLM gateway`

The daemon could not connect to `llm.gateway_url` at startup. Likely causes:

- The gateway fragment wasn't loaded. This happens with hand-run compose commands that name only `compose.yaml`; add `-f compose.gateway-litellm.yaml` or `-f compose.gateway-praxis.yaml` (plus `-f compose.gateway-praxis-models.yaml` with `PRAXIS_MODELS_ENDPOINT=true`). `task deploy:*` loads the right fragment itself.
- The server certificate doesn't name the gateway (`praxis` or `litellm`). `task deploy:up REPLACE_PKI=1` regenerates such certificates; if you started the stack another way, run `task deploy:certs REPLACE_PKI=1` first (see [Praxis gateway](#praxis-gateway)).
- The gateway is down or failed to start: `task deploy:logs -- praxis` (or `litellm`, `litellm-tls`).

### A stage stops: "tasks got no answer from the model within their max_tokens budget"

The chat model spent the analyzer's answer budget (`max_tokens`: compiled defaults classification 20, the others 200 to 300; `deploy/config.yaml` sets 4096 for `relationship` and `requires`, and 8192 for `critique`) before writing an answer, as reasoning models do, for more than `analysis.engine.max_truncated_rate` (default 0.05) of the stage's tasks. The job fails with error class `llm_output_truncated`; the message names how many tasks truncated, of how many, and the rate. Answers reused from an earlier attempt count as answered, so a retry is judged on the whole stage. At or below the rate, the stage completes without those tasks instead, and `run status` lists them as `output_truncated` under "Failed tasks". Either fix works:

- Turn the model's reasoning off in the gateway alias. For llama.cpp, add `extra_body: {chat_template_kwargs: {enable_thinking: false, reasoning_effort: "low"}}` to the alias (Qwen3-family templates read `enable_thinking`; gpt-oss cannot turn reasoning off but `low` caps it) in `deploy/litellm/config.yaml` (see [llama.cpp, vLLM or another OpenAI-compatible server](#llamacpp-vllm-or-another-openai-compatible-server)), then restart the gateway.
- Raise the setting the message names (for example `analysis.classification.max_tokens`) in `deploy/config.yaml` and restart `crosscodexd`. This costs more tokens per call, and it changes the requests, so earlier cached results for that analyzer are not reused.

If the model's reasoning can't be turned off and only a few answers run out of budget at random, you can instead raise `analysis.engine.max_truncated_rate` and restart `crosscodexd`; the stage then completes without those answers, as it does with timed-out tasks.

Then resume the job with `crosscodex run retry --from-failure <job-id>`, which keeps its completed stages.

### Some tasks failed: `run status` shows `failed N`

A stage can finish, and a job complete, with failed tasks: a task that still fails after its retries is left out, and the stage builds its results from the others (a panel stage judges those pairs on the other votes; classify leaves those controls unclassified). A stage that stops instead (every task failed, more truncated answers than `analysis.engine.max_truncated_rate` allows, or no success for `analysis.engine.success_timeout`) produces no results, and the job fails; see the entries below. `crosscodex run status <job-id>` lists every stage with failed tasks under "Failed tasks", counted by reason and by the model alias the task was sent to, for example `requires  2 timeout (model panel-2)`; `--json` has the same under `stages[].progress.failures`. You do not need the daemon log to find the cause, except for a stage whose row reads `breakdown unavailable`: the daemon could not read its stored breakdown (written by an older `crosscodexd`, or changed outside it) and logs why. The reasons are listed under [Seeing progress](../README.md#7-start-an-analysis).

- **`timeout`**: the model behind that alias did not answer within `llm.timeout`. Size the timeout for that model, as [Tuning a self-hosted model server](#tuning-a-self-hosted-model-server) describes, or point the alias at a faster model. By default a timed-out task is not re-sent (`analysis.engine.retry_on_timeout`).
- **`output_truncated`**: the model behind that alias spent the analyzer's `max_tokens` before answering. A stage stops when more than `analysis.engine.max_truncated_rate` of its tasks do; below that it completes without them. Either way, see [the max_tokens entry](#a-stage-stops-tasks-got-no-answer-from-the-model-within-their-max_tokens-budget).
- **`rate_limited`**: the provider kept refusing the alias's calls; lower `worker.max_in_flight` or raise the provider's limit.
- **`llm_error`**: the call to the alias failed outright (a refused connection, an HTTP error from the gateway or provider, an unusable response). Check that the gateway answers from where crosscodexd runs and that the alias points at a working model; the crosscodexd log's `task failed` lines have each call's error.
- **Anything else** (`other`, `invalid_result`, `redispatch_failed`, ...): the crosscodexd log has each task's error; the `task failed` line carries its `error_category`.

To get the missing votes, start a new job after fixing the cause: the result cache answers the tasks that succeeded, so only the failed ones call the model again.

### A stage stops: "it received only failed task results"

For `analysis.engine.success_timeout` (default 10m), counted from the first failure after the stage's last success (or its start), the stage received only failed task results (timeouts, refused connections, unparseable answers) and no successful one, while its failures kept arriving. It stopped rather than fail its remaining tasks one by one until `pipeline.stage_timeout`. The job fails with error class `llm_unavailable`. The message names the stage, how many results failed since the last success (or since the stage started), and the last error category. The stage's queued tasks are abandoned, so the workers stop calling the model for it. If the last failure was an answer cut off at `max_tokens` and more than `analysis.engine.max_truncated_rate` of the results received were, the stage fails as `llm_output_truncated` instead; see [the max_tokens entry](#a-stage-stops-tasks-got-no-answer-from-the-model-within-their-max_tokens-budget).

There are three causes, and the message cannot tell them apart:

- **The gateway or model server is not answering** (last error `task_timeout`, `task_rate_limited` or `task_failed`, typically). Check that the gateway answers from where crosscodexd runs: `curl` its health endpoint from the crosscodexd container, and check the model server behind it. A rootless container network restart can cut this route while the host still reaches the gateway.
- **The model answers, but its answers fail** (last error `task_invalid` or `task_failed`, typically). The crosscodexd log for the job, found by the trace ID in the message, has each task's error. Fix the model or its gateway alias.
- **One panel model fails every call** (`relationship` or `requires`, or `critique` when its `models` lists several aliases), while the others answer. A panel stage sends its tasks grouped by model, so that model's failures arrive back to back with no success between them, and the stage stops with that model's error class once they span the window, instead of finishing on the remaining two models' votes. `crosscodex run status <job-id>` names that model: its "Failed tasks" section counts the stage's failed tasks by reason and model alias (see [Some tasks failed](#some-tasks-failed-run-status-shows-failed-n)). In the crosscodexd log, each `task error received` line carries its `task_id`, which ends in the model alias and sample (for example `…-panel-2-s0`). Fix that model or its gateway alias (for `llm_output_truncated`, see [the max_tokens entry](#a-stage-stops-tasks-got-no-answer-from-the-model-within-their-max_tokens-budget)), or replace it in the panel's `models` with a working alias of a different model family. Raising `analysis.engine.success_timeout` only delays the stop when the model never answers.

Then resume the job with `crosscodex run retry --from-failure <job-id>`, which keeps its completed stages and the results it already paid for.

If the model server is healthy but legitimately takes longer than the window between successful answers, raise `analysis.engine.success_timeout` in `deploy/config.yaml` (at least `analysis.engine.task_timeout`, at most `pipeline.stage_timeout`) and restart `crosscodexd`. Keep it well above `llm.timeout` × (`llm.max_retries` + 1), the longest one call can take before its error arrives (2m with the defaults).

### Empty HTTP 500 from Praxis

Praxis answers an empty 500 when the requested model isn't in its config. Check that `CROSSCODEX_LLM_DEFAULT_MODEL` and `CROSSCODEX_LLM_EMBEDDING_MODEL` in `deploy/.env` name aliases listed under `model_to_provider` in `deploy/praxis/config.yaml` (`deploy/praxis/config.models.yaml` with `PRAXIS_MODELS_ENDPOINT=true`; the defaults are `default` and `embed`).

### LLM gateway configuration

The model aliases (`default`, `embed`, `panel-1..3`, `critic`) and upstream provider keys are configured in `deploy/litellm/config.yaml` or `deploy/praxis/config.yaml`, depending on `LLM_GATEWAY`. If you need to change the backing model or add a new provider, edit that file and restart the stack with the same `LLM_GATEWAY` (`task deploy:down LLM_GATEWAY=<gateway> && task deploy:up LLM_GATEWAY=<gateway>`).

To serve the aliases from a self-hosted OpenAI-compatible server (llama.cpp, vLLM, ...) instead of OpenAI, point each alias at it in `deploy/litellm/config.yaml`, using the model IDs it lists at `/v1/models`. Use an address the `litellm` container can reach. A server on the Docker/podman host needs `extra_hosts: ["host.containers.internal:host-gateway"]` on the `litellm` service, as `compose.offline-remote.yaml` adds for the smoke stack. Turn the chat model's thinking off, for the reasons given under [llama.cpp, vLLM or another OpenAI-compatible server](#llamacpp-vllm-or-another-openai-compatible-server), but leave it on for `critic` (see [Critic alias](#critic-alias)), and set the timeouts in [Tuning a self-hosted model server](#tuning-a-self-hosted-model-server):

```yaml
model_list:
  - model_name: default
    litellm_params:
      model: openai/qwen3.8-flash-next
      api_base: http://host.containers.internal:18080/v1
      api_key: "sk-unused"
      extra_body:
        chat_template_kwargs:
          enable_thinking: false
  - model_name: embed
    litellm_params:
      model: openai/qwen3-embedding-8b
      api_base: http://host.containers.internal:18080/v1
      api_key: "sk-unused"
```

This traffic is plain HTTP, so keep the server on the same host or a trusted network. The stack's mTLS covers the daemon-to-gateway hop, not gateway-to-model.
