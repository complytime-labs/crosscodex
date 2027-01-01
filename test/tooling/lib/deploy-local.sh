#!/usr/bin/env bash
# Runs one deploy task in a scratch copy of the repo whose bring-up scripts and
# nested `task` are stubs, and prints the identity each stub received. Nothing
# is built or started: deploy/local_up.sh and test/deploy/smoke_up.sh print
# "ran=<script>" and the identity, then exit 3 (deploy/local_reviewer.sh too); a nested `task` (deploy:local:down
# runs `task deploy:down`) prints "nested_task=<args>" and the identity, then
# exits with $STUB_TASK_EXIT (default 0). podman and docker are stubs too, so
# no real container or volume is touched; the commands they were given are
# printed after the run as "engine=<args>". Before the run, .local/crosscodex holds
# a marker; after it, "pki=present|removed" says whether the task deleted it.
# Paths under the scratch copy are printed as ROOT.
# Env: FOREIGN_STACK  non-empty: run the task as from a shell that exports
#                     another stack's identity, every value starting "foreign"
# Usage: deploy-local.sh <repo-root> <with deploy/.env: yes|no> <task args...>
# Prints the stubs' output, then "task_exit=<code>".
set -u
root="${1:?Usage: deploy-local.sh <repo-root> <yes|no> <task args...>}"
with_env="${2:?Usage: deploy-local.sh <repo-root> <yes|no> <task args...>}"
shift 2
task_bin="$(command -v task)"
d=$(mktemp -d)
trap 'rm -rf "$d"' EXIT
mkdir -p "$d/scripts" "$d/test/deploy" "$d/deploy" "$d/bin"
cp "${root}/Taskfile.yml" "$d/"
cp -r "${root}/.taskfiles" "$d/"
cp "${root}"/deploy/*.yaml "${root}/deploy/.env.example" "${root}/deploy/local_roles.sh" "$d/deploy/"
cp "${root}/test/deploy/podman_env.sh" "$d/test/deploy/"
cp "${root}/scripts/in-container.sh" "$d/scripts/"
if [ "$with_env" = yes ]; then
	cp "${root}/deploy/.env.example" "$d/deploy/.env"
fi
cat >"$d/bin/identity" <<'STUB'
#!/usr/bin/env bash
for k in COMPOSE_PROJECT_NAME CROSSCODEX_CERTS_VOLUME CROSSCODEX_CLIENT_CERTS_VOLUME \
	CROSSCODEX_ATTESTATION_KEYS_VOLUME CROSSCODEX_GATEWAY_PORT GATEWAY_PORT CERTS_DIR OUT_DIR \
	LLM_GATEWAY COMPOSE_OVERLAY CROSSCODEX_GATEWAY_CONFIG_DIR LOCAL_OVERLAYS REPLACE_PKI; do
	echo "$k=${!k-<unset>}" | sed "s#${SCRATCH}#ROOT#g"
done
# The role DSNs carry passwords: print only the role they name.
for k in CROSSCODEX_DATABASE_TENANT_ADMIN_DSN CROSSCODEX_DATABASE_PURGE_DSN; do
	v="${!k-}"
	echo "$k=${v:+$(printf '%s' "$v" | sed -E 's#^postgres://([a-z_]+):[0-9a-f]{48}@db:5432/.*#role:\1#')}"
done
STUB
printf '#!/bin/sh\necho "ran=local_up.sh"\nidentity\nexit 3\n' >"$d/deploy/local_up.sh"
printf '#!/bin/sh\necho "ran=smoke_up.sh"\nidentity\nexit 3\n' >"$d/test/deploy/smoke_up.sh"
printf '#!/bin/sh\necho "ran=local_reviewer.sh"\nidentity\nexit 3\n' >"$d/deploy/local_reviewer.sh"
# shellcheck disable=SC2016 # the $ must reach the stub unexpanded
printf '#!/bin/sh\necho "nested_task=$*"\nidentity\nexit "${STUB_TASK_EXIT:-0}"\n' >"$d/bin/task"
# The Taskfiles read some engine output, so the stub logs to a file instead.
# shellcheck disable=SC2016 # the $ must reach the stub unexpanded
printf '#!/bin/sh\necho "engine=$*" >>"$SCRATCH/engine.log"\n' >"$d/bin/podman"
cp "$d/bin/podman" "$d/bin/docker"
chmod +x "$d/bin/identity" "$d/bin/task" "$d/bin/podman" "$d/bin/docker"
mkdir -p "$d/.local/crosscodex"
if [ -n "${FOREIGN_STACK:-}" ]; then
	for k in COMPOSE_PROJECT_NAME CROSSCODEX_CERTS_VOLUME CROSSCODEX_CLIENT_CERTS_VOLUME \
		CROSSCODEX_ATTESTATION_KEYS_VOLUME CROSSCODEX_GATEWAY_PORT GATEWAY_PORT CERTS_DIR OUT_DIR \
		COMPOSE_OVERLAY CROSSCODEX_GATEWAY_CONFIG_DIR; do
		export "$k=foreign-$k"
	done
fi
(cd "$d" && SCRATCH="$d" PATH="$d/bin:$PATH" "$task_bin" "$@" 2>&1)
echo "task_exit=$?"
if [ -f "$d/engine.log" ]; then cat "$d/engine.log"; fi
if [ -d "$d/.local/crosscodex" ]; then echo "pki=present"; else echo "pki=removed"; fi
