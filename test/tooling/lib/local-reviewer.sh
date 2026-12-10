#!/usr/bin/env bash
# Runs deploy/local_reviewer.sh against a real deploy PKI in a scratch dir and
# a stub podman, then prints what happened. The stub answers `ps` with
# $STUB_PS (container names, one per line), `inspect` with $STUB_MOUNTS (for a
# Mounts format) or $STUB_ENV (for an Env format), and records each `exec` as
# "exec=<args>" before exiting with $STUB_EXEC_EXIT (default 0).
# Usage: local-reviewer.sh <repo-root> <runs> [prepare]
#   runs     how many times to run the script (1 or 2)
#   prepare  "foreign-key": put an unrelated alice-key.pem in the reviewers dir
#            first
# Prints each run's output, "run<N>_exit=<code>", the reviewers dir listing
# ("reviewers=[...]") and whether the PKI dir is unchanged ("pki_unchanged=yes|no").
set -u
root="${1:?Usage: local-reviewer.sh <repo-root> <runs> [prepare]}"
runs="${2:?Usage: local-reviewer.sh <repo-root> <runs> [prepare]}"
prepare="${3:-}"
d=$(mktemp -d)
trap 'rm -rf "$d"' EXIT
mkdir -p "$d/bin" "$d/out"
cat >"$d/bin/podman" <<'STUB'
#!/usr/bin/env bash
case "$1" in
ps) [ -n "${STUB_PS:-}" ] && printf '%s\n' "$STUB_PS"; exit 0 ;;
inspect)
	case "$3" in
	*Mounts*) printf '%s\n' "${STUB_MOUNTS:-}" ;;
	*Env*) printf '%s\n' "${STUB_ENV:-}" ;;
	esac
	exit 0
	;;
exec) shift; echo "exec=$*"; exit "${STUB_EXEC_EXIT:-0}" ;;
*) echo "stub podman: unsupported: $*" >&2; exit 2 ;;
esac
STUB
chmod +x "$d/bin/podman"
(cd "$root" && go run ./deploy/certgen/gen.go "$d/out/pki" >/dev/null) || exit 1
if [ "$prepare" = foreign-key ]; then
	mkdir -p "$d/out/reviewers" && echo junk >"$d/out/reviewers/alice-key.pem"
fi
# pki_sum <dir>: one digest over every file in dir, names included.
pki_sum() { (cd "$1" && find . -type f -print0 | LC_ALL=C sort -z | xargs -0 sha256sum | sha256sum); }
pki_before=$(pki_sum "$d/out/pki")
export PATH="$d/bin:$PATH" ROOT_DIR="$root" CONTAINER_ENGINE=podman
export COMPOSE_PROJECT_NAME=stubproj CERTS_DIR="$d/out/pki" OUT_DIR="$d/out" GATEWAY_PORT=50999
for i in $(seq 1 "$runs"); do
	bash "$root/deploy/local_reviewer.sh" 2>&1 | sed "s#$d#SCRATCH#g"
	echo "run${i}_exit=${PIPESTATUS[0]}"
done
# shellcheck disable=SC2012 # generated names, C-sorted like the assertions
echo "reviewers=[$(LC_ALL=C ls -A "$d/out/reviewers" 2>/dev/null | tr '\n' ' ')]"
[ "$pki_before" = "$(pki_sum "$d/out/pki")" ] && echo "pki_unchanged=yes" || echo "pki_unchanged=no"
