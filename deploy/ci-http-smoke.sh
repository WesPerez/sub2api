#!/usr/bin/env bash
set -euo pipefail
[[ ${GITHUB_ACTIONS:-} == true && ${RUNNER_ENVIRONMENT:-} == github-hosted ]]
image=${1:?exact image digest required}
[[ $image == *@sha256:* ]]
fixture="sub2-http-${GITHUB_RUN_ID}-${GITHUB_RUN_ATTEMPT}"
cleanup() {
  docker rm -f "$fixture-app" "$fixture-pg" "$fixture-redis" >/dev/null 2>&1 || true
  docker network rm "$fixture" >/dev/null 2>&1 || true
}
trap cleanup EXIT
docker pull "$image"
docker pull postgres:18-alpine
docker pull redis:7-alpine
docker network create --internal "$fixture" >/dev/null
docker run -d --name "$fixture-pg" --network "$fixture" --network-alias postgres \
  -e POSTGRES_USER=sub2api -e POSTGRES_DB=sub2api -e POSTGRES_PASSWORD=isolated-ci-password postgres:18-alpine >/dev/null
docker run -d --name "$fixture-redis" --network "$fixture" --network-alias redis redis:7-alpine >/dev/null
for attempt in {1..60}; do
  docker exec "$fixture-pg" pg_isready -h 127.0.0.1 -U sub2api >/dev/null 2>&1 && break
  sleep 1
done
docker exec "$fixture-pg" pg_isready -h 127.0.0.1 -U sub2api >/dev/null
docker run -d --name "$fixture-app" --network "$fixture" \
  -e AUTO_SETUP=true -e SERVER_HOST=0.0.0.0 -e SERVER_PORT=8080 \
  -e DATABASE_HOST=postgres -e DATABASE_PORT=5432 -e DATABASE_USER=sub2api \
  -e DATABASE_PASSWORD=isolated-ci-password -e DATABASE_DBNAME=sub2api -e DATABASE_SSLMODE=disable \
  -e REDIS_HOST=redis -e REDIS_PORT=6379 \
  -e ADMIN_EMAIL=ci@example.invalid -e ADMIN_PASSWORD=Isolated-CI-password-12345 \
  "$image" >/dev/null
for attempt in {1..60}; do
  if docker exec "$fixture-app" wget -qO- http://127.0.0.1:8080/health > "$RUNNER_TEMP/sub2-health.json"; then break; fi
  test "$(docker inspect --format '{{.State.Running}}' "$fixture-app")" = true
  sleep 1
done
jq -e '.status == "ok"' "$RUNNER_TEMP/sub2-health.json"
docker exec "$fixture-app" wget -qO- http://127.0.0.1:8080/setup/status | jq -e '.data.needs_setup == false or .needs_setup == false'
docker exec "$fixture-app" wget -qO- http://127.0.0.1:8080/ > "$RUNNER_TEMP/sub2-index.html"
test -s "$RUNNER_TEMP/sub2-index.html"
echo 'Exact debug image: HTTP health, initialized database and frontend passed.'
