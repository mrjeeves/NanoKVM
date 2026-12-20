#!/usr/bin/env bash
# Verify this bridge against the pinned AMS Rust wire types. No device required.
set -euo pipefail
root="$(cd "$(dirname "$0")/.." && pwd)"
ams="${1:?usage: check-ams-contract.sh /path/to/AllMyStuff}"
rev="$(tr -d '[:space:]' < "$root/.allmystuff-rev")"
if [[ "$(git -C "$ams" rev-parse HEAD)" != "$(git -C "$ams" rev-parse --verify "$rev^{commit}")" ]] ||
   ! git -C "$ams" diff --quiet HEAD --; then
    echo "Use a clean AllMyStuff checkout at $rev." >&2
    exit 1
fi
tmp="$(mktemp -d)"
trap 'rm -rf -- "$tmp"' EXIT
(cd "$ams" && cargo run --locked --quiet -p allmystuff-session --example dump_kvm_fixtures -- "$tmp")
diff -ru "$root/server/service/mesh/testdata/contract" "$tmp"
echo "KVM wire fixtures match AllMyStuff $rev."
