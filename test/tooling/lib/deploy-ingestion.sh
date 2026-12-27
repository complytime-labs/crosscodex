#!/usr/bin/env bash
# Runs one deploy task in a scratch copy of the repo with the real
# deploy/local_up.sh and the real deploy:up and deploy:down tasks, against stub
# podman, podman-compose, go and curl. Nothing is built or started: the stub
# podman prints "podman: <args>" for a build or run and exits 0, the stub go
# exits 0, the stub curl answers the gateway health probe, and the stub
# podman-compose prints "compose: <args>" for every call, then for `up`
# "compose_images: prefix=<CROSSCODEX_IMAGE_PREFIX> tag=<TAG>" as it received
# them. Paths under the scratch copy are printed as ROOT.
# deploy/.env starts as a copy of deploy/.env.example with the three database
# passwords replaced by fresh hex, as an operator fills it in.
# Usage: deploy-ingestion.sh <repo-root> <task args...>
# Env:   ENV_PLACEHOLDERS  non-empty: keep the example's change-me passwords
#        ENV_EXTRA         a line appended to deploy/.env
# Prints the stubs' output, then "task_exit=<code>" and "env_unchanged=yes|no"
# (whether the run left deploy/.env byte-for-byte as it was).
set -u
root="${1:?Usage: deploy-ingestion.sh <repo-root> <task args...>}"
shift
task_bin="$(command -v task)"
d=$(mktemp -d)
trap 'rm -rf "$d"' EXIT
mkdir -p "$d/scripts" "$d/test/deploy" "$d/deploy" "$d/bin"
cp "${root}/Taskfile.yml" "$d/"
cp -r "${root}/.taskfiles" "$d/"
cp "${root}"/deploy/*.yaml "${root}/deploy/.env.example" "${root}/deploy/local_up.sh" "${root}/deploy/local_roles.sh" "$d/deploy/"
cp -r "${root}/deploy/litellm" "$d/deploy/"
cp "${root}/deploy/.env.example" "$d/deploy/.env"
if [ -z "${ENV_PLACEHOLDERS:-}" ]; then
	for k in POSTGRES_PASSWORD APP_USER_PASSWORD GRAPH_USER_PASSWORD; do
		sed -i -E "s/^${k}=.*/${k}=$(openssl rand -hex 24)/" "$d/deploy/.env"
	done
fi
if [ -n "${ENV_EXTRA:-}" ]; then printf '%s\n' "${ENV_EXTRA}" >>"$d/deploy/.env"; fi
env_before=$(sha256sum "$d/deploy/.env")
cp "${root}/test/deploy/podman_env.sh" "$d/test/deploy/"
cp "${root}/scripts/in-container.sh" "${root}/scripts/generate-llm-gateway-config.sh" "$d/scripts/"
# shellcheck disable=SC2016 # the $ must reach the stub unexpanded
printf '#!/bin/sh\ncase "$1" in build | run) echo "podman: $*" | sed "s#${SCRATCH}#ROOT#g" ;; esac\nexit 0\n' >"$d/bin/podman"
printf '#!/bin/sh\nexit 0\n' >"$d/bin/go"
printf '#!/bin/sh\nexit 0\n' >"$d/bin/curl"
# shellcheck disable=SC2016 # the $ must reach the stub unexpanded
printf '#!/bin/sh\necho "compose: $*" | sed "s#${SCRATCH}#ROOT#g"\ncase " $* " in *" up "*) echo "compose_images: prefix=${CROSSCODEX_IMAGE_PREFIX-<unset>} tag=${TAG-<unset>}" ;; esac\n' >"$d/bin/podman-compose"
chmod +x "$d/bin/podman" "$d/bin/go" "$d/bin/curl" "$d/bin/podman-compose"
(cd "$d" && SCRATCH="$d" PATH="$d/bin:$PATH" "$task_bin" "$@" 2>&1)
echo "task_exit=$?"
if [ "$(sha256sum "$d/deploy/.env")" = "${env_before}" ]; then echo "env_unchanged=yes"; else echo "env_unchanged=no"; fi
