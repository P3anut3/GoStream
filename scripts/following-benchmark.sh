#!/usr/bin/env bash
# Measures the following feed for readers who follow few and many authors ("feedbench following"), on a
# disposable Compose project with everything the real stack runs: MySQL, Redis, RabbitMQ, the worker and the
# API. Like the other benchmark scripts, feedbench runs from a container on the project's network. Everything
# is removed afterwards, also when a step fails. The report goes to the terminal and to
# bench-results/following-<time>[-<label>].md (ignored by Git).
#
# The site is large on purpose: 5000 authors with about 200 videos each. On a small one, where a reader follows
# most of the authors, MySQL finds a page fastest by reading all the newest videos and leaving out the rest.
# A million videos do not fit in MySQL's default 128 MB of memory, so it gets 1 GB here.
#
# Needs Docker, an API image and Go. FOLLOWING_IMAGE picks the image of the API and the worker (default
# gostream-api:dev), so that two builds can be compared; FOLLOWING_LABEL names the run in the report. Flags go
# in FOLLOWING_ARGS, those for the data (feedbench seed) in FOLLOWING_SEED_ARGS. FOLLOWING_SQL is run on the
# API's database before the data goes in, to measure an older schema, for example the one before migration 012:
#   FOLLOWING_SQL="ALTER TABLE videos ADD KEY idx_videos_author_id (author_id), DROP KEY idx_videos_author_created"
# A short trial:
#   FOLLOWING_SEED_ARGS="-users 300 -authors 200 -videos 5000" \
#   FOLLOWING_ARGS="-groups 20,100 -readers 20 -rounds 1 -duration 1s" bash scripts/following-benchmark.sh
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"
image=${FOLLOWING_IMAGE:-gostream-api:dev}
label=${FOLLOWING_LABEL:-}

hex() { head -c "$1" /dev/urandom | od -An -tx1 | tr -d ' \n'; }
project="gostream-following-$(hex 6)"
work="bench-results/.work-$project"
mkdir -p "$work"
root_password=$(hex 16)
redis_password=$(hex 16)
jwt_secret=$(hex 32)
{
  echo "COMPOSE_API_REPLICAS=1"
  echo "COMPOSE_API_DEBUG_PORTS=0"
  for port in API GATEWAY_ADMIN MYSQL REDIS AMQP RABBITMQ_UI; do echo "COMPOSE_${port}_PORT=0"; done
  echo "COMPOSE_RABBITMQ_USER=gostream"
  echo "COMPOSE_MYSQL_ROOT_PASSWORD=$root_password"
  echo "COMPOSE_MYSQL_PASSWORD=$(hex 16)"
  echo "COMPOSE_REDIS_PASSWORD=$redis_password"
  echo "COMPOSE_RABBITMQ_PASSWORD=$(hex 16)"
  echo "COMPOSE_STORAGE_SECRET_KEY=$(hex 16)"
  echo "JWT_SECRET=$jwt_secret"
  echo "GOSTREAM_FEED_CURSOR_SECRET=$(hex 32)"
} > "$work/compose.env"
# The API and the worker run the image under test, and MySQL gets more memory; everything else is compose.yaml
# with the benchmark's override.
cat > "$work/image.yaml" << EOF
services:
  api:
    image: $image
  worker:
    image: $image
  mysql:
    command: ["--default-time-zone=+08:00", "--innodb-buffer-pool-size=1G"]
EOF

compose() { docker compose --project-name "$project" --env-file "$work/compose.env" -f compose.yaml -f compose.bench.yaml -f "$work/image.yaml" "$@"; }
cleanup() {
  compose down --volumes --remove-orphans --timeout 10 > /dev/null 2>&1 || true
  rm -rf "$work"
}
trap cleanup EXIT

if ! docker image inspect "$image" > /dev/null 2>&1; then
  echo "no image $image: build it first, for example docker build -t gostream-api:dev ." >&2
  exit 1
fi
case "$(docker info --format '{{.Architecture}}')" in
  aarch64 | arm64) arch=arm64 ;;
  *) arch=amd64 ;;
esac
# A static Linux binary runs in the API image itself: no Go toolchain is needed inside Docker.
CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -o "$work/feedbench" ./cmd/feedbench

compose config --quiet
echo "starting $project: mysql, redis, rabbitmq, storage, worker, api ($image)" >&2
compose up --detach --wait --wait-timeout 180 --no-build --pull never api worker

host_path() { if command -v cygpath > /dev/null; then cygpath -w "$1"; else echo "$1"; fi; }
bench() {
  MSYS_NO_PATHCONV=1 docker run --rm --network "${project}_default" \
    -v "$(host_path "$PWD/$work"):/bench:ro" \
    -e "FEEDBENCH_MYSQL_DSN=root:${root_password}@tcp(mysql:3306)/" -e "FEEDBENCH_REDIS_PASSWORD=${redis_password}" \
    -e "FEEDBENCH_JWT_SECRET=${jwt_secret}" \
    --entrypoint /bench/feedbench "$image" "$@"
}
# Runs the SQL on stdin as root in the API's database: tab-separated, no column names.
sql() { MSYS_NO_PATHCONV=1 compose exec -T mysql sh -c 'MYSQL_PWD="$MYSQL_ROOT_PASSWORD" mysql -uroot --raw -N -B gostream'; }
if [ -n "${FOLLOWING_SQL:-}" ]; then echo "$FOLLOWING_SQL" | sql; fi
read -r -a seed_args <<< "${FOLLOWING_SEED_ARGS:--users 5000 -authors 5000 -videos 1000000 -days 200}"
bench seed "${seed_args[@]}"

read -r -a following_args <<< "${FOLLOWING_ARGS:-}"
out="bench-results/following-$(date +%Y%m%d-%H%M%S)${label:+-$label}.md"
{
  echo "# 关注流：关注的人从少到多（$(date '+%Y-%m-%d %H:%M')）${label:+：$label}"
  echo
  dirty=""
  git diff --quiet HEAD -- . || dirty="（工作区有未提交的改动）"
  echo "- 代码：$(git rev-parse --short HEAD)$dirty；API 和 worker 的镜像 $image $(docker image inspect "$image" --format '{{.Id}}' | cut -c8-19)"
  echo "- Docker $(docker version --format '{{.Server.Version}}')：$(docker info --format '{{.OperatingSystem}}，内核 {{.KernelVersion}}，{{.NCPU}} 个 CPU，内存 {{.MemTotal}} 字节')"
  echo "- 同时在跑的其他容器：$(docker ps --format '{{.Names}}' | grep -v "^$project-" | tr '\n' ' ' || true)"
  echo "- videos 的索引：$(echo "SELECT GROUP_CONCAT(name ORDER BY name SEPARATOR '；') FROM (SELECT CONCAT(INDEX_NAME, ' (', GROUP_CONCAT(COLUMN_NAME ORDER BY SEQ_IN_INDEX SEPARATOR ', '), ')') AS name FROM information_schema.STATISTICS WHERE TABLE_SCHEMA = 'gostream' AND TABLE_NAME = 'videos' GROUP BY INDEX_NAME) AS i" | sql)"
  echo "- videos 表连索引占 $(echo "SELECT ROUND((DATA_LENGTH + INDEX_LENGTH) / 1048576) FROM information_schema.TABLES WHERE TABLE_SCHEMA = 'gostream' AND TABLE_NAME = 'videos'" | sql) MB"
  echo
  bench following -api http://api:8080 -api-metrics http://api:6060/metrics -redis redis:6379 ${following_args[@]+"${following_args[@]}"}
} | tee "$out"
echo "report: $out" >&2
