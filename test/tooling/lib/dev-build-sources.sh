#!/usr/bin/env bash
# Run `task dev:build` twice in a scratch tree, changing one file in between,
# and print "first=<built|skipped> second=<built|skipped>".
# Usage: dev-build-sources.sh <repo-root> <file-to-change|none>
# UNREADABLE=1 adds a directory under .test-output that cannot be read.
set -euo pipefail

root="$(cd "$1" && pwd)"
change="$2"
d="$(mktemp -d)"
trap 'chmod -R u+rwx "$d"; rm -rf "$d"' EXIT

cp "${root}/Taskfile.yml" "$d/"
cp -r "${root}/.taskfiles" "$d/"
cd "$d"
mkdir -p stub cmd/crosscodexd internal/a pkg/a pkg/prompt/defaults pkg/db/migrations api/gen api/proto internal/testgrpc/proto .test-output/buildtmp/work
for f in cmd/crosscodexd/main.go internal/a/a.go pkg/a/a.go api/gen/a.go pkg/prompt/defaults/a.yaml pkg/db/migrations/a.sql go.mod go.sum; do
	echo one >"$f"
done
[ "${UNREADABLE:-}" != "1" ] || chmod 000 .test-output/buildtmp/work

# The stub records each binary dev:build asks for and creates it; every other
# go call succeeds and does nothing.
cat >stub/go <<'STUB'
#!/usr/bin/env bash
[ "$1" = build ] || exit 0
while [ $# -gt 0 ]; do
	if [ "$1" = -o ]; then
		mkdir -p "$(dirname "$2")"
		touch "$2"
		echo "$2" >>"${BUILD_LOG}"
	fi
	shift
done
STUB
chmod +x stub/go
export PATH="$d/stub:$PATH" BUILD_LOG="$d/build.log"

build() {
	: >"${BUILD_LOG}"
	task dev:build >task.log 2>&1 || {
		cat task.log >&2
		exit 1
	}
	if grep -q '/crosscodexd$' "${BUILD_LOG}"; then echo built; else echo skipped; fi
}

first="$(build)"
[ "${change}" = none ] || echo two >"${change}"
echo "first=${first} second=$(build)"
