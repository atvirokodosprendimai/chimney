#!/usr/bin/env bash
# setup-origin.sh — Bootstrap the single chimney server (chimney-nbg1).
#
# Usage (run on first boot by cloud-init, or by hand after a rebuild):
#   GITHUB_TOKEN="..." GITHUB_ORG="..." \
#   OTEL_EXPORTER_OTLP_TRACES_ENDPOINT="" OTEL_EXPORTER_OTLP_LOGS_ENDPOINT="" \
#   bash setup-origin.sh
#
# Idempotent — safe to re-run. On first run installs Docker and starts
# the full stack (Caddy, Dragonfly, chimney-blue, chimney-green). On
# subsequent runs it keeps the existing upstream.conf / active-slot and
# simply updates the config files and brings the stack up (without
# recreating running services).
#
# After initial bootstrap, deployments run via bluegreen.sh.
set -euo pipefail

DEPLOY_DIR="/opt/chimney"

echo "=== chimney setup (single server) ==="

# ── Docker ──
if ! command -v docker &>/dev/null; then
    echo "Installing Docker..."
    curl -fsSL https://get.docker.com | sh
    systemctl enable docker
    systemctl start docker
    echo "Docker installed: $(docker --version)"
else
    echo "Docker: $(docker --version)"
fi

# ── Deploy directory ──
mkdir -p "$DEPLOY_DIR"

# ── Copy config files from /tmp (cloud-init writes them there) ──
[ -f /tmp/compose.yml ]    && cp /tmp/compose.yml    "$DEPLOY_DIR/compose.yml"
[ -f /tmp/Caddyfile ]      && cp /tmp/Caddyfile      "$DEPLOY_DIR/Caddyfile"
[ -f /tmp/bluegreen.sh ]   && cp /tmp/bluegreen.sh   "$DEPLOY_DIR/bluegreen.sh" && chmod +x "$DEPLOY_DIR/bluegreen.sh"

# ── Write .env ──
# OTEL endpoints are optional: empty means no traces/logs are sent and the
# app runs normally (OTLP exporters just use their defaults / fail silently).
cat > "$DEPLOY_DIR/.env" <<EOF
GITHUB_TOKEN=${GITHUB_TOKEN:-}
GITHUB_ORG=${GITHUB_ORG:-}
GITHUB_REPOS_EXCLUDE=${GITHUB_REPOS_EXCLUDE:-}
OTEL_EXPORTER_OTLP_TRACES_ENDPOINT=${OTEL_EXPORTER_OTLP_TRACES_ENDPOINT:-}
OTEL_EXPORTER_OTLP_LOGS_ENDPOINT=${OTEL_EXPORTER_OTLP_LOGS_ENDPOINT:-}
EOF
chmod 600 "$DEPLOY_DIR/.env"

# ── Initialize upstream.conf (point to blue on first boot) ──
if [ ! -f "$DEPLOY_DIR/upstream.conf" ]; then
    echo "reverse_proxy localhost:8081" > "$DEPLOY_DIR/upstream.conf"
fi

# ── Initialize active-slot ──
if [ ! -f "$DEPLOY_DIR/active-slot" ]; then
    echo "blue" > "$DEPLOY_DIR/active-slot"
fi

# ── Start the stack ──
# On an existing server do not disrupt running services: up without
# --force-recreate leaves them alone and only starts what is missing.
# Never `down -v`: the Dragonfly data volume is kept.
echo "Starting chimney stack..."
docker compose \
    -f "$DEPLOY_DIR/compose.yml" \
    --project-directory "$DEPLOY_DIR" \
    --env-file "$DEPLOY_DIR/.env" \
    up -d --no-recreate 2>&1 || {
    echo "ERROR: docker compose up failed — diagnostics:"
    sleep 5
    docker compose -f "$DEPLOY_DIR/compose.yml" --project-directory "$DEPLOY_DIR" logs --tail=40 2>&1 || true
    exit 1
}

# ── Wait for the live slot to be healthy ──
# The slot in active-slot is the one Caddy proxies to; a freshly provisioned
# server has blue as the active slot listening on 8081.
ACTIVE=$(cat "$DEPLOY_DIR/active-slot" | tr -d '[:space:]')
case "$ACTIVE" in
    green) LIVE_PORT=8082 ;;
    *)     LIVE_PORT=8081 ;;
esac

echo "Waiting for chimney-${ACTIVE} healthy on port ${LIVE_PORT} (up to 60s)..."
for i in $(seq 1 20); do
    if curl -sf "http://localhost:${LIVE_PORT}/healthz" >/dev/null 2>&1; then
        echo "chimney-${ACTIVE} healthy after $((i * 3))s"
        break
    fi
    if [ "$i" = "20" ]; then
        echo "WARNING: chimney-${ACTIVE} not healthy after 60s"
        docker compose -f "$DEPLOY_DIR/compose.yml" --project-directory "$DEPLOY_DIR" logs --tail=30
    fi
    sleep 3
done

echo "=== setup complete ==="
docker compose -f "$DEPLOY_DIR/compose.yml" --project-directory "$DEPLOY_DIR" --env-file "$DEPLOY_DIR/.env" ps
echo "--- caddy logs (last 20) ---"
sleep 3
docker logs chimney-caddy-1 --tail=20 2>&1 || true
