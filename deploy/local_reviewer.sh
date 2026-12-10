#!/usr/bin/env bash
# Give the running deploy:local stack a reviewer: issue a reviewer client
# certificate from the stack's CA, register the reviewer for the stack's
# tenant, and print the CLI flags that use it. Run by `task
# deploy:local:reviewer`, which sets the environment below.
#
# The certificate (CN <REVIEWER>, O CrossCodex, OU reviewer, clientAuth only)
# goes to <OUT_DIR>/reviewers, beside the PKI dir and never in it (a file in
# the PKI dir makes the next bring-up refuse to run). local.config.yaml, which
# compose.local.yaml mounts into the daemon, maps OU reviewer to the reviewer
# role only; the stack's admin client certificate keeps admin only. A valid
# certificate already issued is kept, one that cannot be kept (for example
# from a CA since replaced) is refused, never overwritten. Registering an
# already registered reviewer changes nothing, so the script is idempotent.
#
# Environment: COMPOSE_PROJECT_NAME, CERTS_DIR, OUT_DIR, GATEWAY_PORT,
# REVIEWER, REASON (required); BY (default: the OS user), ROOT_DIR,
# CONTAINER_ENGINE (optional).
set -euo pipefail

ROOT_DIR="${ROOT_DIR:-$(git rev-parse --show-toplevel)}"
: "${COMPOSE_PROJECT_NAME:?local_reviewer.sh needs COMPOSE_PROJECT_NAME: the deploy:local compose project}"
: "${CERTS_DIR:?local_reviewer.sh needs CERTS_DIR: the stack PKI dir}"
: "${OUT_DIR:?local_reviewer.sh needs OUT_DIR: the dir that holds the stack PKI dir}"
: "${GATEWAY_PORT:?local_reviewer.sh needs GATEWAY_PORT: the published gateway port}"
: "${REVIEWER:?Set REVIEWER to the reviewer ID, e.g. task deploy:local:reviewer REVIEWER=alice}"
# The operator registering the reviewer, recorded in the audit log.
BY="${BY:-$(id -un)}"
: "${REASON:?Set REASON to why the reviewer is added (recorded in the audit log)}"
engine="${CONTAINER_ENGINE:-podman}"

# REVIEWER becomes a file stem, the certificate CN and the reviewer ID: the
# same rule as a certificate file stem in the generator, checked here first so
# no other value reaches a command line.
if ! printf '%s' "${REVIEWER}" | grep -qE '^[a-z][a-z0-9]{0,62}$'; then
	echo "ERROR: REVIEWER='${REVIEWER}' is not a valid reviewer ID: use a lowercase letter followed by up to 62 lowercase letters or digits." >&2
	exit 1
fi
if [ "${REVIEWER}" = client ]; then
	echo "ERROR: REVIEWER=client is the stack's admin certificate name, and one certificate must not hold both roles. Choose another ID." >&2
	exit 1
fi

# Same podman runtime view as local_up.sh.
# shellcheck source=test/deploy/podman_env.sh
source "${ROOT_DIR}/test/deploy/podman_env.sh"

containers="$("${engine}" ps \
	--filter "label=com.docker.compose.project=${COMPOSE_PROJECT_NAME}" \
	--filter "label=com.docker.compose.service=crosscodexd" \
	--format '{{.Names}}')"
if [ -z "${containers}" ]; then
	echo "ERROR: no running crosscodexd in compose project ${COMPOSE_PROJECT_NAME}. Start the stack with 'task deploy:local', then rerun." >&2
	exit 1
fi
if [ "$(printf '%s\n' "${containers}" | wc -l)" -ne 1 ]; then
	echo "ERROR: more than one crosscodexd runs in compose project ${COMPOSE_PROJECT_NAME} (${containers//$'\n'/, }); stop the extra ones, then rerun." >&2
	exit 1
fi
daemon="${containers}"

# A stack brought up before deploy:local mounted local.config.yaml and set
# the tenant_admin DSN has neither; rerunning deploy:local adds both and keeps
# the data.
mounts="$("${engine}" inspect --format '{{range .Mounts}}{{.Destination}} {{end}}' "${daemon}")"
env_has_dsn="$("${engine}" inspect --format '{{range .Config.Env}}{{println .}}{{end}}' "${daemon}" | grep -cE '^CROSSCODEX_DATABASE_TENANT_ADMIN_DSN=.+' || true)"
if [[ " ${mounts} " != *" /etc/crosscodex/conf.d/40-local.yaml "* ]] || [ "${env_has_dsn}" -eq 0 ]; then
	echo "ERROR: ${daemon} was started without the reviewer mapping (local.config.yaml) or the tenant_admin DSN that registering a reviewer needs." >&2
	echo "Rerun 'task deploy:local' (its data is kept), then rerun this task." >&2
	exit 1
fi

tenant="$(awk '/^tenants:/ {t=1; next} t && /^[^ ]/ {t=0} t && $1 == "default_tenant:" {gsub(/"/, "", $2); print $2}' "${ROOT_DIR}/deploy/config.yaml")"
if [ -z "${tenant}" ]; then
	echo "ERROR: cannot read tenants.default_tenant from deploy/config.yaml; the reviewer is registered for that tenant." >&2
	exit 1
fi

clients_dir="${OUT_DIR}/reviewers"
go run "${ROOT_DIR}/deploy/certgen/gen.go" --issue-client "${CERTS_DIR}" "${clients_dir}" "${REVIEWER}" reviewer

"${engine}" exec "${daemon}" /crosscodexd admin reviewer add \
	--tenant "${tenant}" --reviewer "${REVIEWER}" --by "${BY}" --reason "${REASON}"

cat <<EOF

Reviewer ${REVIEWER} can vote and decide on tenant ${tenant}. Use its certificate with the CLI:

  ${OUT_DIR}/bin/crosscodex --endpoint https://localhost:${GATEWAY_PORT} --tls-ca ${CERTS_DIR}/ca.pem --tls-cert ${clients_dir}/${REVIEWER}.pem --tls-key ${clients_dir}/${REVIEWER}-key.pem results vote ...

It has the reviewer role only; keep using ${CERTS_DIR}/client.pem for admin commands.
EOF
