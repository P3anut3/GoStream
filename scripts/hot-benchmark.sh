#!/usr/bin/env bash
# Measures one hot video on a disposable Compose project: MySQL, Redis and the API, with RabbitMQ and
# the worker joining for the last part. feedbench seeds the data, adds the fans and the hot video, and
# runs the read, write and replay phases ("feedbench hot"); then it watches the worker catch up with the
# notifications the replay left ("feedbench drain"). Like scripts/feed-benchmark.sh, it runs from a
# container on the project's network, which keeps Docker Desktop's port forwarding out of the latencies.
# Meanwhile the host reads docker stats about every 2 seconds, for the CPU columns. Everything is
# removed afterwards, also when a step fails. The report goes to the terminal and to
# bench-results/hot-<time>.md, the CPU readings to bench-results/hot-<time>-cpu.txt (both ignored by Git).
#
# Needs Docker, the gostream-api:dev image (docker build -t gostream-api:dev .) and Go. Arguments go to
# "feedbench hot"; a short trial, for example:
#   scripts/hot-benchmark.sh -fans 3000 -levels 0,1000,3000 -rounds 1 -duration 3s -replay-likes 3000 -replay-duration 10s
# HOT_DRAIN=0 leaves out the worker part; HOT_DRAIN_TIMEOUT (10m by default) is how long it waits for the
# worker before it estimates the rest from the pace so far. Without RabbitMQ the API writes every like to
# MySQL itself. HOT_WORKER=1 starts RabbitMQ and the worker before the phases instead: the likes go through
# RabbitMQ, the worker writes and counts them meanwhile, and the report says how far the like count stays
# behind; it leaves out the drain. The APIs' pool settings and interpolateParams follow the same variables
# as in scripts/feed-benchmark.sh.
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"
bench_file=${BENCH_COMPOSE_FILE:-compose.bench.yaml}

hex() { head -c "$1" /dev/urandom | od -An -tx1 | tr -d ' \n'; }
project="gostream-hot-$(hex 6)"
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

compose() { docker compose --project-name "$project" --env-file "$work/compose.env" -f compose.yaml -f "$bench_file" "$@"; }
sampler=""
cleanup() {
  if [ -n "$sampler" ]; then kill "$sampler" 2> /dev/null || true; fi
  compose down --volumes --remove-orphans --timeout 10 > /dev/null 2>&1 || true
  rm -rf "$work"
}
trap cleanup EXIT

if ! docker image inspect gostream-api:dev > /dev/null 2>&1; then
  echo "build the API image first: docker build -t gostream-api:dev ." >&2
  exit 1
fi
case "$(docker info --format '{{.Architecture}}')" in
  aarch64 | arm64) arch=arm64 ;;
  *) arch=amd64 ;;
esac
# A static Linux binary runs in the API image itself: no Go toolchain is needed inside Docker.
CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -o "$work/feedbench" ./cmd/feedbench

compose config --quiet
echo "starting $project: mysql, redis, storage, api" >&2
compose up --detach --wait --wait-timeout 180 --no-build --pull never api

host_path() { if command -v cygpath > /dev/null; then cygpath -w "$1"; else echo "$1"; fi; }
bench() {
  MSYS_NO_PATHCONV=1 docker run --rm --network "${project}_default" \
    -v "$(host_path "$PWD/$work"):/bench:ro" \
    -e "FEEDBENCH_MYSQL_DSN=root:${root_password}@tcp(mysql:3306)/" -e "FEEDBENCH_REDIS_PASSWORD=${redis_password}" \
    -e "FEEDBENCH_JWT_SECRET=${jwt_secret}" \
    --entrypoint /bench/feedbench gostream-api:dev "$@"
}
bench seed

# The CPU of every container of the project, about every 2 seconds (docker stats takes a moment to work
# a percentage out), as "<Unix seconds> <container> <CPU>%" lines. feedbench lines them up with its
# rounds by time. Containers that start later, RabbitMQ and the worker, are picked up as they come.
(
  while :; do
    now=$(date +%s)
    docker stats --no-stream --format '{{.Name}} {{.CPUPerc}}' $(compose ps -q) 2> /dev/null | sed "s/^/$now /" >> "$work/stats.txt" || true
  done
) &
sampler=$!

out="bench-results/hot-$(date +%Y%m%d-%H%M%S).md"
{
  echo "# 热点视频测量（$(date '+%Y-%m-%d %H:%M')）"
  echo
  dirty=""
  git diff --quiet HEAD -- . || dirty="（工作区有未提交的改动）"
  echo "- 代码：$(git rev-parse --short HEAD)$dirty；镜像 gostream-api:dev $(docker image inspect gostream-api:dev --format '{{.Id}}' | cut -c8-19)"
  echo "- Docker $(docker version --format '{{.Server.Version}}')：$(docker info --format '{{.OperatingSystem}}，内核 {{.KernelVersion}}，{{.NCPU}} 个 CPU，内存 {{.MemTotal}} 字节')"
  pool=""
  for name in GOSTREAM_DB_MAX_OPEN_CONNS GOSTREAM_DB_MAX_IDLE_CONNS GOSTREAM_DB_CONN_MAX_LIFETIME GOSTREAM_DB_CONN_MAX_IDLE_TIME; do
    if value=$(printenv "$name"); then pool="$pool $name=$value"; fi
  done
  if [ -n "$pool" ]; then
    echo "- API 的连接池：环境变量$pool，没设的用 config.yaml 的值"
  else
    echo "- API 的连接池：config.yaml 的值（最多 50 个连接、留 50 个空闲、3 分钟换新、空闲 1 分钟关闭）"
  fi
  echo "- API 的 DSN：interpolateParams=${COMPOSE_MYSQL_INTERPOLATE_PARAMS:-true}（true 时 API 发的都是文本语句，每条语句的扫描行数和 CPU 才统计得到）"
  echo
  worker=()
  if [ "${HOT_WORKER:-0}" != 0 ]; then
    echo "starting rabbitmq and worker" >&2
    compose up --detach --wait --wait-timeout 180 --no-build --pull never worker >&2
    worker=(-worker)
  fi
  bench hot -api http://api:8080 -api-metrics http://api:6060/metrics -redis redis:6379 -stats-file /bench/stats.txt ${worker[@]+"${worker[@]}"} "$@"

  if [ "${HOT_DRAIN:-1}" != 0 ] && [ "${HOT_WORKER:-0}" = 0 ]; then
    # Watch first, then start RabbitMQ and the worker, so that the watch sees the worker begin.
    bench drain -timeout "${HOT_DRAIN_TIMEOUT:-10m}" -stats-file /bench/stats.txt > "$work/drain.md" &
    drain=$!
    echo "starting rabbitmq and worker" >&2
    compose up --detach --wait --wait-timeout 180 --no-build --pull never worker >&2
    wait "$drain"
    cat "$work/drain.md"
  fi

  echo "## MySQL 的连接和 API 日志里的错误"
  echo
  mysql_status=$(MSYS_NO_PATHCONV=1 compose exec -T mysql sh -c 'MYSQL_PWD="$MYSQL_ROOT_PASSWORD" mysql -uroot -N -B -e "SELECT CONCAT(\"max_connections=\", @@max_connections) UNION ALL SELECT CONCAT(VARIABLE_NAME, \"=\", VARIABLE_VALUE) FROM performance_schema.global_status WHERE VARIABLE_NAME IN (\"Connections\", \"Max_used_connections\", \"Connection_errors_max_connections\", \"Aborted_connects\")"' 2> /dev/null | tr '\n' ' ') || true
  echo "- MySQL 的连接计数（从启动开始累计，包括灌数据）：${mysql_status:-没读到}"
  log="$work/api.log"
  compose logs --no-log-prefix api > "$log" 2> /dev/null || true
  # Answers other than 2xx by route and status (the warm-up requests count too), then the ERROR and WARN
  # lines that carry an error, grouped by message and error.
  statuses=$(LC_ALL=C grep -E '"msg":"request".*"status":[45][0-9]{2}' "$log" \
    | LC_ALL=C sed -E 's/.*"route":"([^"]*)".*"status":([0-9]+).*/\1 \2/' \
    | LC_ALL=C sort | LC_ALL=C uniq -c | LC_ALL=C sort -rn \
    | sed -E 's/^ *([0-9]+) (.*)/- API 的访问日志：`\2` \1 个/') || true
  kinds=$(LC_ALL=C grep -E '"level":"(ERROR|WARN)"' "$log" | LC_ALL=C grep '"error":' \
    | LC_ALL=C sed -E 's/.*"msg":"([^"]*)".*"error":"(([^\\"]|[\\].)*)"[,}].*/\1：\2/' \
    | LC_ALL=C sort | LC_ALL=C uniq -c | LC_ALL=C sort -rn | head -n 10 \
    | sed -E 's/^ *([0-9]+) (.*)/- API 的错误日志：`\2` \1 次/') || true
  if [ -z "$statuses$kinds" ]; then echo "- API 的访问日志里没有 4xx、5xx，也没有带 error 的 ERROR、WARN 日志"; fi
  if [ -n "$statuses" ]; then echo "$statuses"; fi
  if [ -n "$kinds" ]; then echo "$kinds"; fi
} | tee "$out"
cp "$work/stats.txt" "${out%.md}-cpu.txt" 2> /dev/null || true
echo "report: $out" >&2
echo "docker stats readings (Unix seconds, container, CPU): ${out%.md}-cpu.txt" >&2
