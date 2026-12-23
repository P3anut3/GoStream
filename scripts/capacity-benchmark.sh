#!/usr/bin/env bash
# Measures how much load GoStream takes, on a disposable Compose project: first one endpoint at a
# time ("feedbench ramp": the latest feed, the following feed, video details, likes), with MySQL, Redis
# and the API only; then RabbitMQ and the worker start, and many kinds of request are mixed ("feedbench
# mix"). Both raise the load step by step until a step is more than the API can take, and report the
# most requests per second whose p99 stays within each latency objective. Like the other benchmark
# scripts, feedbench runs from a container on the project's network, and the host reads docker stats
# about every 2 seconds for the CPU columns. Everything is removed afterwards, also when a step fails.
# The report goes to the terminal and to bench-results/capacity-<time>.md, the CPU readings to
# bench-results/capacity-<time>-cpu.txt (both ignored by Git).
#
# Needs Docker, the gostream-api:dev image (docker build -t gostream-api:dev .) and Go. Flags for the two
# parts go in CAPACITY_RAMP_ARGS and CAPACITY_MIX_ARGS; a short trial, for example:
#   CAPACITY_RAMP_ARGS="-visitors 500 -read-steps 500,1000 -following-steps 500,1000 -like-steps 100,200 -step 3s -warmup 1s" \
#   CAPACITY_MIX_ARGS="-visitors 500 -steps 500,1000 -step 3s -warmup 1s" bash scripts/capacity-benchmark.sh
# CAPACITY_SKIP_RAMP=1 or CAPACITY_SKIP_MIX=1 leaves out a part. The APIs' pool settings and
# interpolateParams follow the same variables as in scripts/feed-benchmark.sh; COMPOSE_MYSQL_TIME_ZONE
# starts MySQL with another time zone than compose.yaml's +08:00 (SYSTEM measures MySQL's default).
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"
bench_file=${BENCH_COMPOSE_FILE:-compose.bench.yaml}

hex() { head -c "$1" /dev/urandom | od -An -tx1 | tr -d ' \n'; }
project="gostream-cap-$(hex 6)"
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
# a percentage out), as "<Unix seconds> <container> <CPU>%" lines that feedbench lines up with its steps.
(
  while :; do
    now=$(date +%s)
    docker stats --no-stream --format '{{.Name}} {{.CPUPerc}}' $(compose ps -q) 2> /dev/null | sed "s/^/$now /" >> "$work/stats.txt" || true
  done
) &
sampler=$!

common=(-api http://api:8080 -api-metrics http://api:6060/metrics -redis redis:6379 -stats-file /bench/stats.txt)
read -r -a ramp_args <<< "${CAPACITY_RAMP_ARGS:-}"
read -r -a mix_args <<< "${CAPACITY_MIX_ARGS:-}"
out="bench-results/capacity-$(date +%Y%m%d-%H%M%S).md"
{
  echo "# 容量测量（$(date '+%Y-%m-%d %H:%M')）"
  echo
  dirty=""
  git diff --quiet HEAD -- . || dirty="（工作区有未提交的改动）"
  echo "- 代码：$(git rev-parse --short HEAD)$dirty；镜像 gostream-api:dev $(docker image inspect gostream-api:dev --format '{{.Id}}' | cut -c8-19)"
  echo "- Docker $(docker version --format '{{.Server.Version}}')：$(docker info --format '{{.OperatingSystem}}，内核 {{.KernelVersion}}，{{.NCPU}} 个 CPU，内存 {{.MemTotal}} 字节')"
  echo "- 同时在跑的其他容器：$(docker ps --format '{{.Names}}' | grep -v "^$project-" | tr '\n' ' ' || true)"
  pool=""
  for name in GOSTREAM_DB_MAX_OPEN_CONNS GOSTREAM_DB_MAX_IDLE_CONNS GOSTREAM_DB_CONN_MAX_LIFETIME GOSTREAM_DB_CONN_MAX_IDLE_TIME; do
    if value=$(printenv "$name"); then pool="$pool $name=$value"; fi
  done
  if [ -n "$pool" ]; then
    echo "- API 的连接池：环境变量$pool，没设的用 config.yaml 的值"
  else
    echo "- API 的连接池：config.yaml 的值（最多 50 个连接、留 50 个空闲、3 分钟换新、空闲 1 分钟关闭）"
  fi
  echo "- API 的 DSN：interpolateParams=${COMPOSE_MYSQL_INTERPOLATE_PARAMS:-true}；MySQL 启动时的时区：${COMPOSE_MYSQL_TIME_ZONE:-+08:00}"
  echo

  if [ "${CAPACITY_SKIP_RAMP:-0}" = 0 ]; then
    echo "# 第一部分：单接口（只有 MySQL、Redis 和 API；对象存储也开着，没有用到）"
    echo
    bench ramp "${common[@]}" ${ramp_args[@]+"${ramp_args[@]}"}
  fi

  if [ "${CAPACITY_SKIP_MIX:-0}" = 0 ]; then
    echo "starting rabbitmq and worker" >&2
    compose up --detach --wait --wait-timeout 180 --no-build --pull never worker >&2
    echo "# 第二部分：混合负载（加上 RabbitMQ 和 worker）"
    echo
    bench mix "${common[@]}" ${mix_args[@]+"${mix_args[@]}"}
  fi

  echo "## MySQL 的连接和 API 的错误"
  echo
  mysql_status=$(MSYS_NO_PATHCONV=1 compose exec -T mysql sh -c 'MYSQL_PWD="$MYSQL_ROOT_PASSWORD" mysql -uroot -N -B -e "SELECT CONCAT(\"max_connections=\", @@max_connections) UNION ALL SELECT CONCAT(VARIABLE_NAME, \"=\", VARIABLE_VALUE) FROM performance_schema.global_status WHERE VARIABLE_NAME IN (\"Connections\", \"Max_used_connections\", \"Connection_errors_max_connections\", \"Aborted_connects\")"' 2> /dev/null | tr '\n' ' ') || true
  echo "- MySQL 的连接计数（从启动开始累计，包括灌数据）：${mysql_status:-没读到}"
  # Answers other than 2xx by method, route and status, from the API's own request counter: all of them
  # since it started, the warm-ups included. (The access log cannot tell: a run writes millions of
  # lines, and Docker keeps only the last part of a container's log.)
  statuses=$(MSYS_NO_PATHCONV=1 compose exec -T api curl -fsS http://127.0.0.1:6060/metrics 2> /dev/null \
    | LC_ALL=C grep -E '^gostream_http_requests_total\{' | LC_ALL=C grep -v 'status="2' \
    | LC_ALL=C sed -E 's/.*method="([^"]*)".*route="([^"]*)".*status="([^"]*)"\} (.*)/\4 \1 \2 \3/' \
    | awk '{ printf "%d %s %s %s\n", $1, $2, $3, $4 }' | LC_ALL=C sort -rn \
    | sed -E 's/^([0-9]+) (.*) (.*) (.*)$/- API 的请求计数：`\2 \3` 回了 \4，\1 个/') || true
  if [ -n "$statuses" ]; then echo "$statuses"; else echo "- API 的请求计数里没有 4xx、5xx（从启动开始累计，包括预热）"; fi
  # The ERROR and WARN lines that carry an error, grouped by message and error: only from what Docker
  # still keeps of the log, so older lines may be missing.
  log="$work/api.log"
  compose logs --no-log-prefix api > "$log" 2> /dev/null || true
  kinds=$(LC_ALL=C grep -E '"level":"(ERROR|WARN)"' "$log" | LC_ALL=C grep '"error":' \
    | LC_ALL=C sed -E 's/.*"msg":"([^"]*)".*"error":"(([^\\"]|[\\].)*)"[,}].*/\1：\2/' \
    | LC_ALL=C sort | LC_ALL=C uniq -c | LC_ALL=C sort -rn | head -n 10 \
    | sed -E 's/^ *([0-9]+) (.*)/- API 的错误日志：`\2` \1 次/') || true
  if [ -n "$kinds" ]; then echo "$kinds"; fi
  echo "- 错误日志只看得到 Docker 还留着的部分（这次一共留了 $(wc -l < "$log") 行），更早的可能已经被轮转掉了"
} | tee "$out"
cp "$work/stats.txt" "${out%.md}-cpu.txt" 2> /dev/null || true
echo "report: $out" >&2
echo "docker stats readings (Unix seconds, container, CPU): ${out%.md}-cpu.txt" >&2
