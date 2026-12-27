#!/usr/bin/env bash
# bluegreen.sh — Zero-downtime blue/green deploy for the single chimney server.
#
# Usage (run on chimney-nbg1 by the deploy job):
#   IMAGE=ghcr.io/atvirokodosprendimai/chimney:sha-abc12345 bash bluegreen.sh
#
# What it does:
#   1. Detects which slot (blue/green) is currently active
#   2. Records the old state (active slot, its image, upstream.conf) in a
#      backup directory before anything changes
#   3. Pulls the new image into the inactive slot and starts it
#   4. Waits for the new slot's /healthz to return 200
#   5. Atomically writes upstream.conf pointing to the new slot
#   6. Reloads Caddy through its admin API (localhost:2019 only)
#   7. Stops the old slot (graceful shutdown, 30s drain)
#   8. Updates /opt/chimney/active-slot so the next deploy knows the new active
#
# When the health check fails (step 4), the old state is put back:
#   - the inactive slot is stopped and the compose override for it removed
#   - upstream.conf is restored from the backup
#   - Caddy is reloaded (or, if the reload itself fails, the whole stack is
#     restarted from the backup compose file)
#   - the old active slot was never stopped, so it keeps serving
#
# Prerequisites (on host):
#   - Docker Compose stack running at /opt/chimney from deploy/compose.yml
#   - Caddy admin API on localhost:2019
#   - /opt/chimney/active-slot file: "blue" or "green"
#   - /opt/chimney/upstream.conf: `reverse_proxy localhost:8081` or `:8082`
set -euo pipefail

DEPLOY_DIR="${DEPLOY_DIR:-/opt/chimney}"
STATE_DIR="${STATE_DIR:-$DEPLOY_DIR}"     # where upstream.conf / active-slot live
CADDYFILE="${CADDYFILE:-$DEPLOY_DIR/Caddyfile}"
CADDY_ADMIN="${CADDY_ADMIN:-http://localhost:2019}"
HEALTH_HOST="${HEALTH_HOST:-localhost}"   # where the slot ports are reachable
HEALTH_TIMEOUT="${HEALTH_TIMEOUT:-60}"    # seconds to wait for the new slot to be healthy
ACTIVE_SLOT_FILE="$STATE_DIR/active-slot"
UPSTREAM_FILE="$STATE_DIR/upstream.conf"
COMPOSE_FILE="$DEPLOY_DIR/compose.yml"
OVERRIDE_FILE="$DEPLOY_DIR/docker-compose.override.yml"
BACKUP_DIR="$DEPLOY_DIR/rollback"
IMAGE="${IMAGE:-}"

if [ -z "$IMAGE" ] || [[ "$IMAGE" != *":sha-"* ]]; then
    echo "ERROR: IMAGE must be an exact sha- tag (got '$IMAGE')" >&2
    exit 1
fi

# ── Determine current active and inactive slots ──
if [ -f "$ACTIVE_SLOT_FILE" ]; then
    ACTIVE=$(cat "$ACTIVE_SLOT_FILE" | tr -d '[:space:]')
else
    ACTIVE="blue"
fi

case "$ACTIVE" in
    blue)  INACTIVE="green"; INACTIVE_PORT=8082; ACTIVE_PORT=8081 ;;
    green) INACTIVE="blue";  INACTIVE_PORT=8081; ACTIVE_PORT=8082 ;;
    *)
        echo "ERROR: unknown active slot '$ACTIVE' in $ACTIVE_SLOT_FILE" >&2
        exit 1
        ;;
esac

echo "=== Blue/Green Deploy ==="
echo "Active slot:   $ACTIVE (port $ACTIVE_PORT)"
echo "Deploying to:  $INACTIVE (port $INACTIVE_PORT)"
echo "New image:     $IMAGE"

# ── Back up the old state ──
# Everything needed to put the old state back if anything below fails.
echo ""
echo "Backing up old state to $BACKUP_DIR ..."
rm -rf "$BACKUP_DIR"
mkdir -p "$BACKUP_DIR"
echo "$ACTIVE" > "$BACKUP_DIR/active-slot"
printf 'reverse_proxy localhost:%s\n' "$ACTIVE_PORT" > "$BACKUP_DIR/upstream.conf"
if [ -f "$UPSTREAM_FILE" ]; then
    cp "$UPSTREAM_FILE" "$BACKUP_DIR/upstream.conf.before"
fi
if [ -f "$OVERRIDE_FILE" ]; then
    cp "$OVERRIDE_FILE" "$BACKUP_DIR/docker-compose.override.yml.before"
fi
docker inspect --format='{{.Config.Image}}' "chimney-chimney-${ACTIVE}-1" \
    > "$BACKUP_DIR/active-image" 2>/dev/null || true

# put_old_state_back stops the failed inactive slot and restores the old
# upstream + Caddy config. The old active slot is never stopped before the
# switch has succeeded, so this is all that is needed.
put_old_state_back() {
    echo "Rolling back to old state (active slot: $ACTIVE, port $ACTIVE_PORT)..."
    docker compose \
        -f "$COMPOSE_FILE" \
        --project-directory "$DEPLOY_DIR" \
        --env-file "$DEPLOY_DIR/.env" \
        rm -sf "chimney-${INACTIVE}" >/dev/null 2>&1 || true
    rm -f "$OVERRIDE_FILE"
    # Restore the upstream.conf that was there before this deploy (the backup
    # taken just now); the saved active-slot is the fallback if it was absent.
    if [ -f "$BACKUP_DIR/upstream.conf.before" ]; then
        cp "$BACKUP_DIR/upstream.conf.before" "$UPSTREAM_FILE"
    else
        cp "$BACKUP_DIR/upstream.conf" "$UPSTREAM_FILE"
    fi
    if ! curl -sf -X POST "${CADDY_ADMIN}/load" \
        -H "Content-Type: text/caddyfile" \
        --data-binary @"$CADDYFILE" >/dev/null 2>&1; then
        echo "WARNING: Caddy admin reload failed during rollback — restarting the Caddy container"
        docker logs chimney-caddy-1 --tail=20 2>&1 || true
        docker compose \
            -f "$COMPOSE_FILE" \
            --project-directory "$DEPLOY_DIR" \
            --env-file "$DEPLOY_DIR/.env" \
            restart caddy || true
    fi
    echo "$ACTIVE" > "$ACTIVE_SLOT_FILE"
    echo "Old state restored: upstream.conf -> $ACTIVE (port $ACTIVE_PORT)"
}

# ── Pull new image ──
echo ""
echo "Pulling new image..."
if ! docker pull "$IMAGE"; then
    echo "ERROR: docker pull $IMAGE failed — nothing was changed"
    exit 1
fi

# ── Bring Caddy and the cache to what compose.yml says ──
# On a server that still runs the old stack this replaces its Caddy (which read another
# Caddyfile) and removes the services that are gone (wgmesh, watchtower, coroot). When nothing
# changed it does nothing. The app slots are not named here, so the live one keeps running.
echo ""
echo "Bringing caddy and dragonfly up to date..."
if ! docker compose \
    -f "$COMPOSE_FILE" \
    --project-directory "$DEPLOY_DIR" \
    --env-file "$DEPLOY_DIR/.env" \
    up -d --no-deps --remove-orphans caddy dragonfly; then
    echo "ERROR: caddy or dragonfly did not start — the slots were not changed"
    exit 1
fi
CADDY_UP=false
for _ in $(seq 1 20); do
    if curl -sf "${CADDY_ADMIN}/config/" >/dev/null 2>&1; then CADDY_UP=true; break; fi
    sleep 1
done
if [ "$CADDY_UP" != "true" ]; then
    echo "ERROR: caddy does not answer on its admin address — the slots were not changed"
    docker logs chimney-caddy-1 --tail=30 2>&1 || true
    exit 1
fi

# ── Pin the inactive slot to the new image ──
cat > "$OVERRIDE_FILE" <<EOF
services:
  chimney-${INACTIVE}:
    image: ${IMAGE}
EOF

# ── Start the inactive slot with the new image ──
echo ""
echo "Starting inactive slot: chimney-${INACTIVE}..."
if ! docker compose \
    -f "$COMPOSE_FILE" \
    -f "$OVERRIDE_FILE" \
    --project-directory "$DEPLOY_DIR" \
    --env-file "$DEPLOY_DIR/.env" \
    up -d --no-deps --force-recreate "chimney-${INACTIVE}"; then
    echo "ERROR: chimney-${INACTIVE} failed to start"
    put_old_state_back
    exit 1
fi

# ── Wait for the new slot to be healthy ──
echo ""
echo "Waiting for chimney-${INACTIVE} to be healthy (up to ${HEALTH_TIMEOUT}s)..."
DEADLINE=$((SECONDS + HEALTH_TIMEOUT))
HEALTHY=false
while [ $SECONDS -lt $DEADLINE ]; do
    if curl -sf "http://${HEALTH_HOST}:${INACTIVE_PORT}/healthz" >/dev/null 2>&1; then
        HEALTHY=true
        break
    fi
    echo "  waiting..."
    sleep 3
done

if [ "$HEALTHY" != "true" ]; then
    echo "ERROR: chimney-${INACTIVE} failed health check after ${HEALTH_TIMEOUT}s — rolling back"
    echo "Logs from failing slot:"
    docker logs "chimney-chimney-${INACTIVE}-1" --tail=30 2>&1 || true
    put_old_state_back
    exit 1
fi
echo "chimney-${INACTIVE} is healthy"

# ── Switch Caddy upstream ──
echo ""
echo "Switching Caddy upstream → ${INACTIVE} (port ${INACTIVE_PORT})..."
printf 'reverse_proxy localhost:%s\n' "$INACTIVE_PORT" > "$UPSTREAM_FILE"

# Reload Caddy config atomically via admin API
if curl -sf -X POST "${CADDY_ADMIN}/load" \
    -H "Content-Type: text/caddyfile" \
    --data-binary @"$CADDYFILE" >/dev/null 2>&1; then
    # Recorded at once: a run cut off after this must not take the live slot for the idle one.
    echo "$INACTIVE" > "$ACTIVE_SLOT_FILE"
    echo "Caddy reloaded via admin API"
else
    echo "ERROR: Caddy admin reload failed — rolling back"
    put_old_state_back
    exit 1
fi

# Give Caddy a moment to drain connections from old slot
sleep 5

# ── Stop old active slot ──
# After this point the new slot is live; the old state backup is no longer
# used for automatic rollback.
echo ""
echo "Stopping old slot: chimney-${ACTIVE}..."
docker compose \
    -f "$COMPOSE_FILE" \
    --project-directory "$DEPLOY_DIR" \
    --env-file "$DEPLOY_DIR/.env" \
    stop --timeout 30 "chimney-${ACTIVE}" || true


# ── Clean up override ──
rm -f "$OVERRIDE_FILE"

echo ""
echo "=== Blue/Green Deploy Complete ==="
echo "Active slot: $INACTIVE (port $INACTIVE_PORT)"
echo "Image: $IMAGE"

# Final check: the new slot still answers directly
if ! curl -sf "http://${HEALTH_HOST}:${INACTIVE_PORT}/healthz" >/dev/null 2>&1; then
    echo "WARNING: chimney-${INACTIVE} is not answering on port ${INACTIVE_PORT} after the switch"
fi
echo "Live slot: chimney-${INACTIVE} (port ${INACTIVE_PORT})"
