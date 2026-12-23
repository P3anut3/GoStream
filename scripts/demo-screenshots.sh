#!/usr/bin/env bash
# Rehearses the demo of docs/learning/18_demo.md on a disposable Compose project and refreshes its
# screenshots in docs/learning/images/ (demo-*.png). The project has a random name, random passwords and
# random ports on 127.0.0.1 only, and is removed afterwards with its volumes, also when a step fails;
# the dev stack (gostream-dev) is never touched. frontend/scripts/demo-screenshots.mjs drives Chromium
# with Playwright: two accounts, three videos, a like, a comment and a follow, and it fails when a step
# of the demo does not work. At the end the script prints a few lines of the API's /metrics, as seen
# in the demo.
#
# Needs Docker, the gostream-api:dev image (docker build -t gostream-api:dev .), Node with the frontend's
# packages (npm --prefix frontend ci) and Playwright's Chromium (npx playwright install chromium, in frontend/).
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"

hex() { head -c "$1" /dev/urandom | od -An -tx1 | tr -d ' \n'; }
project="gostream-demo-$(hex 6)"
work="drill-results/.work-$project"
mkdir -p "$work"
{
  echo "COMPOSE_API_REPLICAS=1"
  echo "COMPOSE_API_DEBUG_PORTS=0"
  for port in API GATEWAY_ADMIN MYSQL REDIS AMQP RABBITMQ_UI; do echo "COMPOSE_${port}_PORT=0"; done
  echo "COMPOSE_RABBITMQ_USER=gostream"
  echo "COMPOSE_MYSQL_ROOT_PASSWORD=$(hex 16)"
  echo "COMPOSE_MYSQL_PASSWORD=$(hex 16)"
  echo "COMPOSE_REDIS_PASSWORD=$(hex 16)"
  echo "COMPOSE_RABBITMQ_PASSWORD=$(hex 16)"
  echo "COMPOSE_STORAGE_SECRET_KEY=$(hex 16)"
  echo "JWT_SECRET=$(hex 32)"
  echo "GOSTREAM_FEED_CURSOR_SECRET=$(hex 32)"
} > "$work/compose.env"

compose() { docker compose --project-name "$project" --env-file "$work/compose.env" -f compose.yaml "$@"; }
cleanup() {
  compose down --volumes --remove-orphans --timeout 10 > /dev/null 2>&1 || true
  rm -rf "$work"
}
trap cleanup EXIT

if ! docker image inspect gostream-api:dev > /dev/null 2>&1; then
  echo "build the API image first: docker build -t gostream-api:dev ." >&2
  exit 1
fi
if [ ! -d frontend/node_modules/@playwright/test ]; then
  echo "install the frontend's packages first: npm --prefix frontend ci" >&2
  exit 1
fi

compose config --quiet
echo "starting $project: mysql, redis, rabbitmq, storage, api, gateway, worker" >&2
compose up --detach --wait --wait-timeout 240 --no-build --pull never
port() { compose port "$1" "$2" | tail -n 1 | sed 's/.*://'; }
api="http://127.0.0.1:$(port gateway 8080)"
metrics="http://127.0.0.1:$(port api 6060)/metrics"

node frontend/scripts/demo-screenshots.mjs "$api" docs/learning/images

echo "== a few lines of $metrics after the demo" >&2
curl --silent --fail --max-time 5 "$metrics" \
  | grep -E '^(gostream_http_requests_total\{method="(GET|PUT|POST)",route="/(feed|videos/:id/like|videos/:id/comments|uploads/sessions)",status=|gostream_feed_timeline_reads_total|gostream_http_requests_in_flight )' \
  | grep -v ' 0$' || true
