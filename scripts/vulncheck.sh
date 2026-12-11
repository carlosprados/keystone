#!/usr/bin/env bash
# Scan the three shipped binaries for known vulnerabilities with govulncheck.
#
#   scripts/vulncheck.sh [source-dir]    # default: the repository root
#
# Binary mode, not source mode: the linker has already dropped the code no
# binary can reach, so a vulnerable symbol found here is one the shipped
# executable contains. It is cheap, and it judges what we release rather than
# what go.mod mentions. Standard-library findings follow the Go that builds the
# binary, which is why go.mod pins the toolchain and CI reads it from there.
#
# Every binary is scanned before the script exits, so one run shows every
# finding. Any finding fails it (govulncheck exits 3). There is no ignore list:
# a vulnerability is fixed, or the decision to ship with it is written down
# outside this tool. Needs the network, for the vulnerability database.

set -euo pipefail

GOVULNCHECK="golang.org/x/vuln/cmd/govulncheck@v1.11.0"
BINARIES=(keystone keystonectl keystoneserver)

src="${1:-$(git rev-parse --show-toplevel)}"
out="$(mktemp -d)"
trap 'rm -rf "$out"' EXIT

cd "$src"
status=0
for b in "${BINARIES[@]}"; do
	echo "==> $b"
	CGO_ENABLED=0 go build -trimpath -o "$out/$b" "./cmd/$b"
	# The scan of a large binary can take a few GB; cap it below the machine.
	if ! GOMEMLIMIT=4GiB go run "$GOVULNCHECK" -mode binary "$out/$b"; then
		status=1
	fi
done

if [ "$status" -ne 0 ]; then
	echo "error: govulncheck found vulnerabilities in a shipped binary (see above)" >&2
fi
exit "$status"
