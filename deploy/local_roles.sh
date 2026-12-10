#!/usr/bin/env bash
# Print `export` lines giving the deploy:local stack the optional database
# role DSNs it needs, for the caller to eval before deploy/local_up.sh:
#   * CROSSCODEX_DATABASE_TENANT_ADMIN_DSN (tenant_admin), always, so
#     `task deploy:local:reviewer` can register reviewers;
#   * CROSSCODEX_DATABASE_PURGE_DSN (purge_user), only when RETENTION is 1,
#     for retention purges and catalog retire (compose.retention.yaml).
# `crosscodexd migrate` sets each role's password from its DSN on every start
# of the stack. The passwords are generated once (openssl rand -hex 24) into
# <out-dir>/role-passwords.env (mode 0600, never printed), so they stay the
# same across runs. A DSN the operator already set, in the environment or
# uncommented in deploy/.env, wins: nothing is printed for it, so the
# operator's own password is never overwritten.
#
# Usage: local_roles.sh <out-dir> <retention: 0|1>
set -euo pipefail

out_dir="${1:?Usage: local_roles.sh <out-dir> <retention: 0|1>}"
retention="${2:?Usage: local_roles.sh <out-dir> <retention: 0|1>}"
case "${retention}" in
0 | 1) ;;
*)
	echo "local_roles.sh: retention must be 0 or 1, got '${retention}'" >&2
	exit 1
	;;
esac
ROOT_DIR="${ROOT_DIR:-$(git rev-parse --show-toplevel)}"
env_file="${ROOT_DIR}/deploy/.env"
secrets="${out_dir}/role-passwords.env"

mkdir -p "${out_dir}"
if [ ! -f "${secrets}" ]; then
	(
		umask 077
		tmp="$(mktemp "${secrets}.XXXXXX")"
		printf 'TENANT_ADMIN_PASSWORD=%s\nPURGE_USER_PASSWORD=%s\n' \
			"$(openssl rand -hex 24)" "$(openssl rand -hex 24)" >"${tmp}"
		mv "${tmp}" "${secrets}"
	)
fi
tenant_admin_password="$(sed -n 's/^TENANT_ADMIN_PASSWORD=//p' "${secrets}")"
purge_user_password="$(sed -n 's/^PURGE_USER_PASSWORD=//p' "${secrets}")"
for p in "${tenant_admin_password}" "${purge_user_password}"; do
	if ! printf '%s' "${p}" | grep -qE '^[0-9a-f]{48}$'; then
		echo "local_roles.sh: ${secrets} is damaged (each password must be 48 hex digits). Remove it and rerun to generate new passwords; migrate then sets them." >&2
		exit 1
	fi
done

# operator_set <name>: the operator set <name> in the environment or in deploy/.env.
operator_set() {
	[ -n "${!1:-}" ] && return 0
	[ -f "${env_file}" ] && grep -qE "^(export[[:space:]]+)?$1=.+" "${env_file}"
}

# Same certificate parameters as the DSNs in compose.yaml.
params='sslmode=verify-full&sslrootcert=/certs/ca.pem&sslcert=/certs/client.pem&sslkey=/certs/client-key.pem'
if ! operator_set CROSSCODEX_DATABASE_TENANT_ADMIN_DSN; then
	printf "export CROSSCODEX_DATABASE_TENANT_ADMIN_DSN='postgres://tenant_admin:%s@db:5432/crosscodex?%s'\n" "${tenant_admin_password}" "${params}"
fi
if [ "${retention}" = 1 ] && ! operator_set CROSSCODEX_DATABASE_PURGE_DSN; then
	printf "export CROSSCODEX_DATABASE_PURGE_DSN='postgres://purge_user:%s@db:5432/crosscodex?%s'\n" "${purge_user_password}" "${params}"
fi
