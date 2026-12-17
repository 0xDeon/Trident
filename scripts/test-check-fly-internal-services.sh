#!/usr/bin/env bash
# Tests for scripts/check-fly-internal-services.py (issue #778).
set -euo pipefail

check="$(cd "$(dirname "$0")" && pwd)/check-fly-internal-services.py"
workdir="$(mktemp -d)"
trap 'rm -rf "$workdir"' EXIT
failures=0

# expect <pass|fail> <description> — reads the TOML fixture from stdin.
expect() {
    local want=$1 name=$2 got=pass out
    cat > "$workdir/app.toml"
    if ! out=$(python3 "$check" "$workdir" 2>&1); then
        # A crash also exits non-zero; only a reported FAIL line is a rejection.
        if [[ $out == *"FAIL "* ]]; then got=fail; else got="crash: $out"; fi
    fi
    if [[ $got == "$want" ]]; then
        echo "ok   $name"
    else
        echo "FAIL $name: expected $want, got $got" >&2
        failures=$((failures + 1))
    fi
}

expect fail "internal app with services.ports" <<'TOML'
app = "trident-grpc-api"
[[services]]
  internal_port = 50051
  [[services.ports]]
    port = 50051
TOML

expect fail "internal app with http_service" <<'TOML'
app = "trident-indexer"
[http_service]
  internal_port = 9090
TOML

expect fail "unlisted app is internal by default" <<'TOML'
app = "trident-new-worker"
[[services]]
  internal_port = 1234
  [[services.ports]]
    port = 1234
TOML

expect fail "unparsable config" <<'TOML'
app = "trident-indexer
TOML

expect pass "internal app with only top-level checks" <<'TOML'
app = "trident-grpc-api"
[checks.grpc]
  type = "tcp"
  port = 50051
TOML

expect pass "public REST API" <<'TOML'
app = "trident-api"
[http_service]
  internal_port = 3000
TOML

exit "$((failures > 0))"
