#!/bin/bash
# Builds fs-api from this checkout and deploys it on this server, rolling back by itself if the new binary isn't healthy.
# Usage: sudo ./dev-deploy.sh   (in the checkout, after git pull --ff-only origin main as the checkout's owner)
#
# The build runs while the old fs-api still serves; the restart is the only gap (SIGTERM sends the last live-call batch
# first). The binary is static (CGO_ENABLED=0), so it runs on any glibc, whichever release built it. The previous binary
# is kept as /usr/local/bin/fs-api.before-deploy.

set -euo pipefail

GO_BIN="/usr/local/go/bin/go"
BIN="/usr/local/bin/fs-api"
KEEP="/usr/local/bin/fs-api.before-deploy"
PORT=37274
HEALTH_URL="http://127.0.0.1:${PORT}/health"
HEALTH_WAIT_SEC=15

if [ ! -x "$GO_BIN" ]; then
    echo "✗ Go not found at $GO_BIN"
    exit 1
fi
WANT_GO=$(awk '$1 == "go" {print $2; exit}' go.mod)
echo "=== fs-api deploy: $(git rev-parse --short HEAD 2>/dev/null || echo unknown), $($GO_BIN version | awk '{print $3}') (go.mod wants $WANT_GO) ==="

echo "1. Testing and building (fs-api keeps serving meanwhile)..."
$GO_BIN vet ./...
$GO_BIN test -count=1 ./... > /tmp/fs-api-deploy-test.log 2>&1 || { tail -30 /tmp/fs-api-deploy-test.log; echo "✗ tests failed: nothing deployed"; exit 1; }
mkdir -p builds
CGO_ENABLED=0 $GO_BIN build -trimpath -o builds/fs-api
# ldd exits non-zero on a static binary, which pipefail would take for the pipe's own failure.
LDD_OUT=$(ldd builds/fs-api 2>&1 || true)
if ! grep -q "not a dynamic executable" <<< "$LDD_OUT"; then
    echo "✗ the binary isn't static: nothing deployed"
    exit 1
fi
sha256sum builds/fs-api

# The bearer token fs-api accepts, as systemd hands it to the service: the unit's Environment, then every
# EnvironmentFile in order, the last definition winning. The first FSAPI_AUTH_TOKENS entry, or nothing. Never printed.
service_token() {
    local value="" line file
    line=$(systemctl show fs-api -p Environment --value | tr ' ' '\n' | sed -n 's/^FSAPI_AUTH_TOKENS=//p' | tail -1)
    [ -n "$line" ] && value=$line
    while read -r file; do
        [ -r "$file" ] || continue
        line=$(sed -n -E 's/^[[:space:]]*(export[[:space:]]+)?FSAPI_AUTH_TOKENS=//p' "$file" | tail -1)
        [ -n "$line" ] && value=$line
    done < <(systemctl show fs-api -p EnvironmentFiles --value | grep -o '/[^ ]*')
    value=${value#\"}; value=${value%\"}; value=${value#\'}; value=${value%\'}
    printf '%s' "${value%%,*}"
}

# Healthy: the unit is active, and /health answers "healthy" with the service's token; with no token set (fs-api then
# authenticates nobody and serves openly), active and listening on its port.
healthy() {
    local token
    token=$(service_token)
    systemctl is-active --quiet fs-api || return 1
    if [ -n "$token" ]; then
        curl -sf -H "Authorization: Bearer ${token}" "$HEALTH_URL" | grep -q '"healthy"'
    else
        ss -Hltn "sport = :${PORT}" | grep -q .
    fi
}

wait_healthy() {
    for _ in $(seq "$HEALTH_WAIT_SEC"); do
        sleep 1
        if healthy; then
            return 0
        fi
    done
    return 1
}

echo "2. Installing (the previous binary kept as $KEEP)..."
# install writes a new file and renames it into place, so it replaces a running binary; cp onto one fails (text file busy).
install -m 755 "$BIN" "$KEEP"
install -m 755 builds/fs-api "$BIN"

echo "3. Restarting..."
systemctl restart fs-api
if wait_healthy; then
    echo "✓ healthy: $(sha256sum "$BIN" | cut -c1-16) deployed"
    journalctl -u fs-api --since "-30 sec" --no-pager | grep -E "\[LiveCall\] (Emitter|snapshot)" | tail -2 || true
    exit 0
fi

echo "✗ not healthy within ${HEALTH_WAIT_SEC} s: rolling back"
install -m 755 "$KEEP" "$BIN"
systemctl restart fs-api
if wait_healthy; then
    echo "✓ rolled back to $(sha256sum "$BIN" | cut -c1-16)"
else
    echo "✗ the previous binary isn't healthy either: check systemctl status fs-api"
fi
exit 1
