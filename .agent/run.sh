#!/usr/bin/env bash
set -euo pipefail

PROJECT_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
IMAGE="mattermost-helper-agent:go1.27"
E2E_NET="mattermost-helper-e2e-net"

ensure_image() {
  if [[ "${AGENT_REBUILD:-}" == "1" ]] || ! docker image inspect "${IMAGE}" >/dev/null 2>&1; then
    BUILD_ARGS=()
    for var in HTTP_PROXY HTTPS_PROXY NO_PROXY http_proxy https_proxy no_proxy; do
      if [[ -n "${!var:-}" ]]; then
        BUILD_ARGS+=(--build-arg "${var}")
      fi
    done
    docker build ${BUILD_ARGS[@]+"${BUILD_ARGS[@]}"} -t "${IMAGE}" -f "${PROJECT_ROOT}/.agent/Dockerfile" "${PROJECT_ROOT}/.agent"
  fi
}

case "${1:-}" in
  cleanup)
    CONTAINERS="$(
      {
        docker ps -aq --filter "label=agent.project=mattermost-helper" 2>/dev/null || true
        docker ps -aq --filter "ancestor=mattermost-helper-agent:py3.13" 2>/dev/null || true
        docker ps -aq --filter "ancestor=${IMAGE}" 2>/dev/null || true
        docker ps -aq --filter "name=^/mm-helper-dev-" 2>/dev/null || true
        docker ps -aq --filter "name=^/mm-e2e-server$" 2>/dev/null || true
        docker ps -aq --filter "name=^/mm-e2e-pg$" 2>/dev/null || true
      } | awk 'NF && !seen[$0]++'
    )"

    removed_containers=0
    if [[ -n "${CONTAINERS}" ]]; then
      # shellcheck disable=SC2086
      removed_containers="$({ docker rm -f ${CONTAINERS} 2>/dev/null || true; } | awk 'NF { n++ } END { print n + 0 }')"
    fi

    removed_network="no"
    if docker network inspect "${E2E_NET}" >/dev/null 2>&1; then
      if docker network rm "${E2E_NET}" >/dev/null 2>&1; then
        removed_network="yes"
      fi
    fi

    removed_image="no"
    if docker image inspect "mattermost-helper-agent:py3.13" >/dev/null 2>&1; then
      if docker image rm -f "mattermost-helper-agent:py3.13" >/dev/null 2>&1; then
        removed_image="yes"
      fi
    fi

    removed_volume="no"
    if docker volume inspect "mattermost-helper-uv-cache" >/dev/null 2>&1; then
      if docker volume rm -f "mattermost-helper-uv-cache" >/dev/null 2>&1; then
        removed_volume="yes"
      fi
    fi

    summary="removed ${removed_containers} container(s)"
    if [[ "${removed_network}" == "yes" ]]; then summary+=", network ${E2E_NET}"; fi
    if [[ "${removed_image}" == "yes" ]]; then summary+=", image mattermost-helper-agent:py3.13"; fi
    if [[ "${removed_volume}" == "yes" ]]; then summary+=", volume mattermost-helper-uv-cache"; fi
    echo "Cleanup complete: ${summary}."
    exit 0
    ;;
  mm-e2e-down)
    docker rm -f mm-e2e-server mm-e2e-pg >/dev/null 2>&1 || true
    DEV_CONTAINERS="$(docker ps -aq --filter "network=${E2E_NET}" --filter "name=^/mm-helper-dev-" 2>/dev/null || true)"
    if [[ -n "${DEV_CONTAINERS}" ]]; then
      # shellcheck disable=SC2086
      docker rm -f ${DEV_CONTAINERS} >/dev/null 2>&1 || true
    fi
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
      -e MM_SERVICESETTINGS_ENABLEINCOMINGWEBHOOKS=true \
      -e MM_SERVICESETTINGS_ENABLEPOSTUSERNAMEOVERRIDE=true \
      -e MM_SERVICESETTINGS_ENABLEBOTACCOUNTCREATION=true \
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
  --label "agent.project=mattermost-helper"
  --label "agent.ephemeral=true"
  -v "${PROJECT_ROOT}:/workspace"
  -v "mattermost-helper-gomod:/go/pkg/mod"
  -v "mattermost-helper-gobuild:/root/.cache/go-build"
  -w /workspace
  -e "GIT_CONFIG_COUNT=1"
  -e "GIT_CONFIG_KEY_0=safe.directory"
  -e "GIT_CONFIG_VALUE_0=/workspace"
)

# Forward proxy & Go module env vars by name only (values never appear in argv).
for var in HTTP_PROXY HTTPS_PROXY NO_PROXY http_proxy https_proxy no_proxy GOPROXY GONOSUMDB GOPRIVATE GOINSECURE; do
  if [[ -n "${!var:-}" ]]; then
    DOCKER_ARGS+=(-e "${var}")
  fi
done

# Mount host CA bundle read-only when explicitly configured or present at the standard Linux/WSL2 path.
CA_BUNDLE=""
if [[ -n "${AGENT_CA_BUNDLE:-}" ]]; then
  if [[ ! -r "${AGENT_CA_BUNDLE}" ]]; then
    echo "ERROR: AGENT_CA_BUNDLE is not readable: ${AGENT_CA_BUNDLE}" >&2
    exit 1
  fi
  CA_BUNDLE="${AGENT_CA_BUNDLE}"
elif [[ -r "/etc/ssl/certs/ca-certificates.crt" ]]; then
  CA_BUNDLE="/etc/ssl/certs/ca-certificates.crt"
fi
if [[ -n "${CA_BUNDLE}" ]]; then
  DOCKER_ARGS+=(
    -v "${CA_BUNDLE}:/etc/ssl/certs/agent-host-ca.crt:ro"
    -e "SSL_CERT_FILE=/etc/ssl/certs/agent-host-ca.crt"
  )
fi

if [[ -n "${AGENT_PORT:-}" ]]; then
  DOCKER_ARGS+=(-p "127.0.0.1:${AGENT_PORT}:${AGENT_PORT}")
fi

if [[ -n "${AGENT_NETWORK:-}" ]]; then
  DOCKER_ARGS+=(--network "${AGENT_NETWORK}")
elif [[ -z "${AGENT_PORT:-}" ]]; then
  DOCKER_ARGS+=(--network host)
fi

CONTAINER_NAME="${AGENT_NAME:-}"
if [[ -z "${CONTAINER_NAME}" && -n "${AGENT_PORT:-}" ]]; then
  CONTAINER_NAME="mm-helper-dev-${AGENT_PORT}"
fi

if [[ -n "${CONTAINER_NAME}" ]]; then
  docker rm -f "${CONTAINER_NAME}" >/dev/null 2>&1 || true
  DOCKER_ARGS+=(--name "${CONTAINER_NAME}")

  CHILD_PID=""
  cleanup_container() {
    local sig="$1"
    trap - HUP INT TERM
    docker rm -f "${CONTAINER_NAME}" >/dev/null 2>&1 || true
    if [[ -n "${CHILD_PID}" ]]; then
      kill "${CHILD_PID}" 2>/dev/null || true
      wait "${CHILD_PID}" 2>/dev/null || true
    fi
    exit $((128 + sig))
  }
  trap 'cleanup_container 1' HUP
  trap 'cleanup_container 2' INT
  trap 'cleanup_container 15' TERM

  docker run "${DOCKER_ARGS[@]}" "${IMAGE}" "$@" &
  CHILD_PID=$!
  rc=0
  wait "${CHILD_PID}" || rc=$?
  exit "${rc}"
fi

exec docker run "${DOCKER_ARGS[@]}" "${IMAGE}" "$@"
