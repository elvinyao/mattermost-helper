#!/usr/bin/env bash
set -euo pipefail

PROJECT_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
IMAGE="mattermost-helper-agent:go1.27"
E2E_NET="mattermost-helper-e2e-net"

ensure_image() {
  if [[ "${AGENT_REBUILD:-}" == "1" ]] || ! docker image inspect "${IMAGE}" >/dev/null 2>&1; then
    docker build -t "${IMAGE}" -f "${PROJECT_ROOT}/.agent/Dockerfile" "${PROJECT_ROOT}/.agent"
  fi
}

case "${1:-}" in
  mm-e2e-down)
    docker rm -f mm-e2e-server mm-e2e-pg >/dev/null 2>&1 || true
    docker network rm "${E2E_NET}" >/dev/null 2>&1 || true
    exit 0
    ;;
  mm-e2e-up)
    ensure_image
    docker network inspect "${E2E_NET}" >/dev/null 2>&1 || docker network create "${E2E_NET}" >/dev/null
    docker rm -f mm-e2e-server mm-e2e-pg >/dev/null 2>&1 || true

    docker run -d \
      --name mm-e2e-pg \
      --network "${E2E_NET}" \
      -e POSTGRES_USER=mmuser \
      -e POSTGRES_PASSWORD=mmuser_password \
      -e POSTGRES_DB=mattermost \
      postgres:16-alpine >/dev/null

    for _ in $(seq 1 30); do
      if docker exec mm-e2e-pg pg_isready -U mmuser -d mattermost >/dev/null 2>&1; then
        break
      fi
      sleep 1
    done

    docker run -d \
      --platform linux/amd64 \
      --name mm-e2e-server \
      --network "${E2E_NET}" \
      --network-alias mattermost \
      -p 127.0.0.1:18065:8065 \
      -e MM_SQLSETTINGS_DRIVERNAME=postgres \
      -e "MM_SQLSETTINGS_DATASOURCE=postgres://mmuser:mmuser_password@mm-e2e-pg:5432/mattermost?sslmode=disable&connect_timeout=10" \
      -e MM_SERVICESETTINGS_SITEURL=http://127.0.0.1:18065 \
      -e MM_SERVICESETTINGS_ENABLEUSERACCESSTOKENS=true \
      -e MM_TEAMSETTINGS_ENABLEOPENSERVER=true \
      -e MM_EMAILSETTINGS_REQUIREEMAILVERIFICATION=false \
      -e MM_SERVICESETTINGS_ENABLECUSTOMEMOJI=true \
      -e MM_SERVICESETTINGS_LISTENADDRESS=:8065 \
      -e MM_LOGSETTINGS_CONSOLELEVEL=WARN \
      mattermost/mattermost-team-edition:latest >/dev/null

    if ! docker run --rm --network "${E2E_NET}" "${IMAGE}" sh -c '
      for _ in $(seq 1 120); do
        if curl -fsS http://mattermost:8065/api/v4/system/ping 2>/dev/null | grep -q OK; then
          exit 0
        fi
        sleep 1
      done
      exit 1
    '; then
      echo "ERROR: Mattermost E2E server did not become ready within 120s" >&2
      docker logs --tail 50 mm-e2e-server >&2 || true
      exit 1
    fi

    echo "MM_E2E_READY http://mattermost:8065 (host: http://127.0.0.1:18065)"
    exit 0
    ;;
esac

ensure_image

DOCKER_ARGS=(
  --rm -i --init
  -v "${PROJECT_ROOT}:/workspace"
  -v "mattermost-helper-gomod:/go/pkg/mod"
  -v "mattermost-helper-gobuild:/root/.cache/go-build"
  -w /workspace
)

if [[ -n "${AGENT_PORT:-}" ]]; then
  DOCKER_ARGS+=(-p "127.0.0.1:${AGENT_PORT}:${AGENT_PORT}")
fi

if [[ -n "${AGENT_NETWORK:-}" ]]; then
  DOCKER_ARGS+=(--network "${AGENT_NETWORK}")
fi

exec docker run "${DOCKER_ARGS[@]}" "${IMAGE}" "$@"
