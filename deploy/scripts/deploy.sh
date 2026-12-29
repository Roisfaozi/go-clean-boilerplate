#!/usr/bin/env bash
set -euo pipefail

DOCKER_COMPOSE_FILE="${DOCKER_COMPOSE_FILE:-docker-compose.prod.yml}"
NGINX_CONTAINER="${NGINX_CONTAINER:-nginx_gateway}"
UPSTREAM_CONF="${UPSTREAM_CONF:-./deploy/nginx/upstream.conf}"

APP_IMAGE="${APP_IMAGE:-go-clean-boilerplate}"
IMAGE_TAG="${IMAGE_TAG:-}"
APP_IMAGE_REF="${APP_IMAGE_REF:-}"
BUILD_LOCAL="${BUILD_LOCAL:-false}"
SKIP_PULL="${SKIP_PULL:-false}"
ALLOW_LATEST="${ALLOW_LATEST:-false}"

MAX_RETRIES="${MAX_RETRIES:-30}"
HEALTH_INTERVAL_SECONDS="${HEALTH_INTERVAL_SECONDS:-2}"
SMOKE_RETRIES="${SMOKE_RETRIES:-5}"
SMOKE_INTERVAL_SECONDS="${SMOKE_INTERVAL_SECONDS:-2}"
SMOKE_TEST_URL="${SMOKE_TEST_URL:-http://127.0.0.1:80/api/v1/health/ready}"
DRAIN_SECONDS="${DRAIN_SECONDS:-15}"

usage() {
    cat <<'EOF'
Usage: deploy/scripts/deploy.sh [options]

Options:
  --image-ref <ref>   Full immutable image reference (e.g. repo/app@sha256:... or repo/app:v1.2.3)
  --image-tag <tag>   Immutable release image tag combined with APP_IMAGE
  --build             Explicitly build the image locally (sets BUILD_LOCAL=true)
  --skip-pull         Skip docker compose pull (use pre-loaded local image)
  --drain <seconds>   Seconds to drain traffic before stopping old instance (default: 15)
  -h, --help          Show this help message

Environment variables:
  APP_IMAGE_REF, APP_IMAGE, IMAGE_TAG, BUILD_LOCAL, SKIP_PULL, ALLOW_LATEST,
  DOCKER_COMPOSE_FILE, NGINX_CONTAINER, UPSTREAM_CONF, MAX_RETRIES,
  HEALTH_INTERVAL_SECONDS, SMOKE_RETRIES, SMOKE_INTERVAL_SECONDS,
  SMOKE_TEST_URL, DRAIN_SECONDS
EOF
}

while [[ $# -gt 0 ]]; do
    case "$1" in
        --image-ref)
            APP_IMAGE_REF="${2:?--image-ref requires a value}"
            shift 2
            ;;
        --image-tag)
            IMAGE_TAG="${2:?--image-tag requires a value}"
            shift 2
            ;;
        --build)
            BUILD_LOCAL="true"
            shift
            ;;
        --skip-pull)
            SKIP_PULL="true"
            shift
            ;;
        --drain)
            DRAIN_SECONDS="${2:?--drain requires a value}"
            shift 2
            ;;
        -h|--help)
            usage
            exit 0
            ;;
        *)
            echo "Unknown argument: $1" >&2
            usage >&2
            exit 1
            ;;
    esac
done

resolve_image_ref() {
    if [[ -n "$APP_IMAGE_REF" ]]; then
        if [[ "$APP_IMAGE_REF" == *:latest && "$ALLOW_LATEST" != "true" && "$BUILD_LOCAL" != "true" ]]; then
            echo "Refusing floating ':latest' image reference ($APP_IMAGE_REF). Pass an immutable tag or @sha256 digest." >&2
            exit 1
        fi
        RESOLVED_IMAGE="$APP_IMAGE_REF"
    elif [[ -n "$IMAGE_TAG" ]]; then
        if [[ "$IMAGE_TAG" == "latest" && "$ALLOW_LATEST" != "true" && "$BUILD_LOCAL" != "true" ]]; then
            echo "Refusing floating IMAGE_TAG=latest. Pass an immutable release tag or APP_IMAGE_REF digest." >&2
            exit 1
        fi
        RESOLVED_IMAGE="${APP_IMAGE}:${IMAGE_TAG}"
    elif [[ "$BUILD_LOCAL" == "true" ]]; then
        if command -v git >/dev/null 2>&1 && git rev-parse --short HEAD >/dev/null 2>&1; then
            IMAGE_TAG="local-$(git rev-parse --short HEAD)"
        else
            IMAGE_TAG="local-$(date -u +%Y%m%d%H%M%S)"
        fi
        RESOLVED_IMAGE="${APP_IMAGE}:${IMAGE_TAG}"
    else
        echo "Missing immutable image reference. Set APP_IMAGE_REF or IMAGE_TAG (or pass --build for local builds)." >&2
        exit 1
    fi

    export APP_IMAGE IMAGE_TAG APP_IMAGE_REF
}

if [[ ! -f "$UPSTREAM_CONF" ]]; then
    echo "Upstream configuration file not found: $UPSTREAM_CONF" >&2
    exit 1
fi

resolve_image_ref

if grep -q "app-blue" "$UPSTREAM_CONF"; then
    CURRENT="blue"
    NEW="green"
else
    CURRENT="green"
    NEW="blue"
fi

BACKUP_CONF=""
cleanup() {
    if [[ -n "$BACKUP_CONF" && -f "$BACKUP_CONF" ]]; then
        rm -f "$BACKUP_CONF"
    fi
}
trap cleanup EXIT

rollback_upstream() {
    echo "Rolling back Nginx upstream to app-$CURRENT..." >&2
    if [[ -n "$BACKUP_CONF" && -f "$BACKUP_CONF" ]]; then
        # Write in-place to preserve the file inode bound into nginx_gateway.
        cat "$BACKUP_CONF" > "$UPSTREAM_CONF"
        if docker exec "$NGINX_CONTAINER" nginx -t >/dev/null 2>&1; then
            docker exec "$NGINX_CONTAINER" nginx -s reload || echo "Warning: rollback Nginx reload failed" >&2
        else
            echo "Warning: restored upstream.conf failed nginx -t" >&2
        fi
    fi
    docker compose -f "$DOCKER_COMPOSE_FILE" stop "app-$NEW" >/dev/null 2>&1 || true
}

echo "Current active environment: $CURRENT"
echo "Deploying target environment: $NEW"
echo "Release image: $RESOLVED_IMAGE"

if [[ "$BUILD_LOCAL" == "true" ]]; then
    echo "Building local image for app-$NEW ($RESOLVED_IMAGE)..."
    docker compose -f "$DOCKER_COMPOSE_FILE" build "app-$NEW"
else
    if [[ "$SKIP_PULL" != "true" ]]; then
        echo "Pulling immutable release image for app-$NEW..."
        docker compose -f "$DOCKER_COMPOSE_FILE" pull "app-$NEW"
    fi
    if ! docker image inspect "$RESOLVED_IMAGE" >/dev/null 2>&1; then
        echo "Release image '$RESOLVED_IMAGE' is not present locally; aborting to avoid server-side build." >&2
        exit 1
    fi
fi

# 1. Run explicit database migrations from the new release image.
echo "Running database migrations from release image..."
if ! docker compose -f "$DOCKER_COMPOSE_FILE" run --rm --no-deps --pull never "app-$NEW" ./main -migrate=up; then
    echo "Database migration failed. Aborting deployment." >&2
    exit 1
fi

# 2. Start the new container without rebuilding.
echo "Starting app-$NEW..."
docker compose -f "$DOCKER_COMPOSE_FILE" up -d --no-build --no-deps "app-$NEW"

# 3. Wait for /api/v1/health/ready on the new instance.
echo "Waiting for app-$NEW readiness (/api/v1/health/ready)..."
READY="false"
for ((attempt = 1; attempt <= MAX_RETRIES; attempt++)); do
    HEALTH_STATUS="$(docker inspect --format='{{if .State.Health}}{{.State.Health.Status}}{{else}}none{{end}}' "app-$NEW" 2>/dev/null || echo "unknown")"
    if [[ "$HEALTH_STATUS" == "healthy" ]] && docker exec "app-$NEW" wget -q --tries=1 --timeout=5 -O /dev/null "http://localhost:8080/api/v1/health/ready" >/dev/null 2>&1; then
        echo "app-$NEW is ready!"
        READY="true"
        break
    fi
    echo "   ...attempt ${attempt}/${MAX_RETRIES} (health: ${HEALTH_STATUS}); retrying in ${HEALTH_INTERVAL_SECONDS}s..."
    sleep "$HEALTH_INTERVAL_SECONDS"
done

if [[ "$READY" != "true" ]]; then
    echo "Deployment failed: app-$NEW did not become ready. Stopping app-$NEW." >&2
    docker compose -f "$DOCKER_COMPOSE_FILE" stop "app-$NEW" >/dev/null 2>&1 || true
    exit 1
fi

# 4. Back up upstream.conf and switch traffic in-place (preserves Docker bind-mount inode).
BACKUP_CONF="$(mktemp "${TMPDIR:-/tmp}/upstream.conf.bak.XXXXXX")"
cp "$UPSTREAM_CONF" "$BACKUP_CONF"

echo "Switching Nginx upstream to app-$NEW..."
printf 'upstream backend {\n    server app-%s:8080;\n}\n' "$NEW" > "$UPSTREAM_CONF"

# 5. Validate Nginx configuration before reload.
echo "Validating Nginx configuration..."
if ! docker exec "$NGINX_CONTAINER" nginx -t; then
    echo "Nginx configuration check failed." >&2
    rollback_upstream
    exit 1
fi

# 6. Reload Nginx and verify exit code.
echo "Reloading Nginx..."
if ! docker exec "$NGINX_CONTAINER" nginx -s reload; then
    echo "Nginx reload failed." >&2
    rollback_upstream
    exit 1
fi

# 7. Smoke test through Nginx to confirm live routing to the new instance.
echo "Running smoke test through Nginx ($SMOKE_TEST_URL)..."
SMOKE_OK="false"
for ((attempt = 1; attempt <= SMOKE_RETRIES; attempt++)); do
    if docker exec "$NGINX_CONTAINER" wget -q --tries=1 --timeout=5 -O /dev/null "$SMOKE_TEST_URL" >/dev/null 2>&1; then
        echo "Nginx smoke test passed."
        SMOKE_OK="true"
        break
    fi
    echo "   ...smoke attempt ${attempt}/${SMOKE_RETRIES} failed; retrying in ${SMOKE_INTERVAL_SECONDS}s..."
    sleep "$SMOKE_INTERVAL_SECONDS"
done

if [[ "$SMOKE_OK" != "true" ]]; then
    echo "Smoke test through Nginx failed." >&2
    rollback_upstream
    exit 1
fi

# 8. Drain in-flight requests on old instance before stopping it.
if [[ "$DRAIN_SECONDS" -gt 0 ]]; then
    echo "Draining connections on app-$CURRENT for ${DRAIN_SECONDS}s..."
    sleep "$DRAIN_SECONDS"
fi

echo "Stopping old environment: app-$CURRENT..."
docker compose -f "$DOCKER_COMPOSE_FILE" stop "app-$CURRENT"

echo "Deployment complete. Active environment: $NEW ($RESOLVED_IMAGE)"
