#!/usr/bin/env bash
# Failure drills on a disposable Compose project: MySQL, Redis, RabbitMQ, the API and the worker, with
# a random project name, random passwords and random ports on 127.0.0.1 only. cmd/faultdrill runs on
# this machine: it sends requests to the published ports, stops, pauses and kills services with
# docker compose, and reads MySQL as root through its published port. Everything is removed
# afterwards, volumes included, also when a step fails; the dev stack (gostream-dev) is never touched,
# and faultdrill refuses any project whose name does not start with gostream-drill-.
# The report goes to the terminal and to drill-results/drill-<time>.md (ignored by Git). The script
# exits with faultdrill's status: 1 when a check did not hold.
#
# Needs Docker, an API image and Go. DRILL_IMAGE picks the image of the API and the worker (default
# gostream-api:dev). Arguments go to faultdrill, for example a short try of two drills:
#   scripts/fault-drill.sh -quick -drills redis-stop,mysql-lock
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"
image=${DRILL_IMAGE:-gostream-api:dev}

hex() { head -c "$1" /dev/urandom | od -An -tx1 | tr -d ' \n'; }
project="gostream-drill-$(hex 6)"
work="drill-results/.work-$project"
mkdir -p "$work"
root_password=$(hex 16)
{
  for port in API API_DEBUG MYSQL REDIS AMQP RABBITMQ_UI; do echo "COMPOSE_${port}_PORT=0"; done
  echo "COMPOSE_RABBITMQ_USER=gostream"
  echo "COMPOSE_MYSQL_ROOT_PASSWORD=$root_password"
  echo "COMPOSE_MYSQL_PASSWORD=$(hex 16)"
  echo "COMPOSE_REDIS_PASSWORD=$(hex 16)"
  echo "COMPOSE_RABBITMQ_PASSWORD=$(hex 16)"
  echo "JWT_SECRET=$(hex 32)"
  echo "GOSTREAM_FEED_CURSOR_SECRET=$(hex 32)"
} > "$work/compose.env"
cat > "$work/image.yaml" << EOF
services:
  api:
    image: $image
  worker:
    image: $image
EOF

compose() { docker compose --project-name "$project" --env-file "$work/compose.env" -f compose.yaml -f "$work/image.yaml" "$@"; }
cleanup() {
  compose down --volumes --remove-orphans --timeout 10 > /dev/null 2>&1 || true
  rm -rf "$work"
}
trap cleanup EXIT

if ! docker image inspect "$image" > /dev/null 2>&1; then
  echo "no image $image: build it first, for example docker build -t gostream-api:dev ." >&2
  exit 1
fi
drill="$work/faultdrill$(go env GOEXE)"
go build -o "$drill" ./cmd/faultdrill

compose config --quiet
echo "starting $project: mysql, redis, rabbitmq, api, worker ($image)" >&2
compose up --detach --wait --wait-timeout 240 --no-build --pull never

# The ports Docker picked on 127.0.0.1.
port() { compose port "$1" "$2" | tail -n 1 | sed 's/.*://'; }
api_port=$(port api 8080)
debug_port=$(port api 6060)
mysql_port=$(port mysql 3306)

out="drill-results/drill-$(date +%Y%m%d-%H%M%S).md"
set +e
{
  echo "# 故障演练（$(date '+%Y-%m-%d %H:%M')）"
  echo
  dirty=""
  git diff --quiet HEAD -- . || dirty="（工作区有未提交的改动）"
  echo "- 代码：$(git rev-parse --short HEAD)$dirty；镜像 $image $(docker image inspect "$image" --format '{{.Id}}' | cut -c8-19)"
  echo "- Docker $(docker version --format '{{.Server.Version}}')：$(docker info --format '{{.OperatingSystem}}，内核 {{.KernelVersion}}，{{.NCPU}} 个 CPU，内存 {{.MemTotal}} 字节')"
  echo "- 一次性的 Compose 项目，5 个服务都在。faultdrill 在本机运行，经 127.0.0.1 上的端口访问 API，所以延迟里含 Docker 的端口转发。"
  echo
  MSYS_NO_PATHCONV=1 FAULTDRILL_MYSQL_DSN="root:${root_password}@tcp(127.0.0.1:${mysql_port})/" "$drill" \
    -project "$project" -env-file "$work/compose.env" -compose-files "compose.yaml,$work/image.yaml" \
    -api "http://127.0.0.1:$api_port" -metrics "http://127.0.0.1:$debug_port/metrics" "$@"
} | tee "$out"
status=${PIPESTATUS[0]}
set -e
echo "report: $out" >&2
exit "$status"
