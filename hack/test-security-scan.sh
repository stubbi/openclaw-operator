#!/usr/bin/env bash
# Checks that the policy in trivy.yaml fails on HIGH and CRITICAL findings. The
# fixture is written outside the repository, so the scan of the repository
# itself does not see it. Needs trivy in PATH.
set -euo pipefail

cd "$(dirname "$0")/.."
fixture="$(mktemp -d)"
trap 'rm -rf "$fixture"' EXIT

# CVE-2023-39325 (HIGH, fixed in x/net 0.17.0) and CVE-2024-45337 (CRITICAL,
# fixed in x/crypto 0.31.0).
cat > "$fixture/go.mod" <<'MOD'
module example.test/vulnerable

go 1.26.0

require (
	golang.org/x/crypto v0.30.0
	golang.org/x/net v0.16.0
)
MOD

status=0
report="$(trivy fs --config trivy.yaml "$fixture" 2>&1)" || status=$?

for finding in CVE-2023-39325 CVE-2024-45337; do
	if ! grep -q "$finding" <<<"$report"; then
		echo "$report"
		echo "ERROR: the scan does not report $finding" >&2
		exit 1
	fi
done
if [ "$status" -ne 1 ]; then
	echo "$report"
	echo "ERROR: the scan exits $status with HIGH and CRITICAL findings, want 1" >&2
	exit 1
fi
echo "ok: HIGH and CRITICAL findings fail the scan"
