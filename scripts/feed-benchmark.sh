#!/usr/bin/env bash
# Measures the latest feed (GET /feed) with and without the Redis timeline, on a disposable Compose
# project: MySQL, Redis, the API, and a second API without Redis (compose.bench.yaml). The worker and
# RabbitMQ are not started, so their queries stay out of the statement counts. feedbench seeds the
# data and runs the scenarios from a container on the project's network, which keeps Docker Desktop's
# port forwarding out of the latencies. Everything is removed afterwards, also when a step fails.
# The report goes to the terminal and to bench-results/feed-<time>.md, the TIME_WAIT counts sampled
# once a second to bench-results/feed-<time>-time-wait.txt (both ignored by Git).
#
# Needs Docker, the gostream-api:dev image (docker build -t gostream-api:dev .) and Go. Arguments go to
# "feedbench run", for example: scripts/feed-benchmark.sh -rate 100 -rounds 1
# The APIs' connection pool follows config.yaml unless GOSTREAM_DB_MAX_OPEN_CONNS, GOSTREAM_DB_MAX_IDLE_CONNS,
# GOSTREAM_DB_CONN_MAX_LIFETIME or GOSTREAM_DB_CONN_MAX_IDLE_TIME is set, for example database/sql's defaults:
#   GOSTREAM_DB_MAX_OPEN_CONNS=0 GOSTREAM_DB_MAX_IDLE_CONNS=2 GOSTREAM_DB_CONN_MAX_LIFETIME=0 \
#     GOSTREAM_DB_CONN_MAX_IDLE_TIME=0 scripts/feed-benchmark.sh
# The APIs' DSN has interpolateParams=true unless COMPOSE_MYSQL_INTERPOLATE_PARAMS=false is set, which
# makes the driver prepare, execute and close every query with arguments on the server again.
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"
bench_file=${BENCH_COMPOSE_FILE:-compose.bench.yaml}

hex() { head -c "$1" /dev/urandom | od -An -tx1 | tr -d ' \n'; }
project="gostream-bench-$(hex 6)"
work="bench-results/.work-$project"
mkdir -p "$work"
root_password=$(hex 16)
redis_password=$(hex 16)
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
  echo "JWT_SECRET=$(hex 32)"
  echo "GOSTREAM_FEED_CURSOR_SECRET=$(hex 32)"
} > "$work/compose.env"

compose() { docker compose --project-name "$project" --env-file "$work/compose.env" -f compose.yaml -f "$bench_file" "$@"; }
cleanup() {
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
echo "starting $project: mysql, redis, storage, api, api-nocache" >&2
compose up --detach --wait --wait-timeout 180 --no-build --pull never api api-nocache

host_path() { if command -v cygpath > /dev/null; then cygpath -w "$1"; else echo "$1"; fi; }
bench() {
  MSYS_NO_PATHCONV=1 docker run --rm --network "${project}_default" \
    -v "$(host_path "$PWD/$work"):/bench:ro" \
    -e "FEEDBENCH_MYSQL_DSN=root:${root_password}@tcp(mysql:3306)/" -e "FEEDBENCH_REDIS_PASSWORD=${redis_password}" \
    --entrypoint /bench/feedbench gostream-api:dev "$@"
}
bench seed

# While feedbench runs, the API containers and MySQL note once a second how many of their TCP
# connections are in TIME_WAIT (/proc/net/sockstat of the container's network namespace): the side
# that closes a connection first keeps it there for 60 seconds, and on the client side its local port
# with it. The notes go away with the containers.
for service in api api-nocache mysql; do
  MSYS_NO_PATHCONV=1 compose exec --detach "$service" sh -c \
    'while :; do echo "$(date +%T) $(sed -n "s/^TCP: .* tw \([0-9]*\).*/\1/p" /proc/net/sockstat)" >> /tmp/time-wait; sleep 1; done'
done

out="bench-results/feed-$(date +%Y%m%d-%H%M%S).md"
{
  echo "# Feed 首页缓存测量（$(date '+%Y-%m-%d %H:%M')）"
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
  echo "- API 的 DSN：interpolateParams=${COMPOSE_MYSQL_INTERPOLATE_PARAMS:-true}（true：参数由驱动转义后拼进 SQL；false：在 MySQL 上准备、执行、关闭）"
  echo
  bench run -api http://api:8080 -nocache http://api-nocache:8080 \
    -api-metrics http://api:6060/metrics -nocache-metrics http://api-nocache:6060/metrics -redis redis:6379 "$@"

  echo
  echo "## 连接：API 容器的 TIME_WAIT 和 MySQL 的连接数"
  echo
  echo "API 容器和 MySQL 在测量期间每秒看一次 /proc/net/sockstat，这里是 TIME_WAIT 状态的 TCP 连接最多的一次：先关闭连接的一方要在这个状态等 60 秒，在客户端（API）这边期间还占着一个本地端口。MySQL 的计数从启动开始累计，包括灌数据。"
  echo
  for service in api api-nocache; do
    peak="" low="" high="" reuse="" buckets=""
    read -r peak low high reuse buckets < <(MSYS_NO_PATHCONV=1 compose exec -T "$service" sh -c \
      'echo $(sort -k2 -n /tmp/time-wait | tail -n 1 | cut -d" " -f2) $(cat /proc/sys/net/ipv4/ip_local_port_range /proc/sys/net/ipv4/tcp_tw_reuse /proc/sys/net/ipv4/tcp_max_tw_buckets)' 2> /dev/null) || true
    ports="?"
    if [ -n "$high" ]; then ports=$((high - low + 1)); fi
    echo "- $service：TIME_WAIT 最多 ${peak:-?} 个；本地端口 ${low:-?}～${high:-?}，共 $ports 个；tcp_tw_reuse=${reuse:-?}，tcp_max_tw_buckets=${buckets:-?}"
  done
  peak=$(MSYS_NO_PATHCONV=1 compose exec -T mysql sh -c 'sort -k2 -n /tmp/time-wait | tail -n 1 | cut -d" " -f2' 2> /dev/null) || true
  echo "- mysql：TIME_WAIT 最多 ${peak:-?} 个（MySQL 先关的连接留在这边）"
  mysql_status=$(MSYS_NO_PATHCONV=1 compose exec -T mysql sh -c 'MYSQL_PWD="$MYSQL_ROOT_PASSWORD" mysql -uroot -N -B -e "SELECT CONCAT(\"max_connections=\", @@max_connections) UNION ALL SELECT CONCAT(VARIABLE_NAME, \"=\", VARIABLE_VALUE) FROM performance_schema.global_status WHERE VARIABLE_NAME IN (\"Connections\", \"Max_used_connections\", \"Connection_errors_max_connections\", \"Aborted_connects\")"' 2> /dev/null | tr '\n' ' ') || true
  echo "- MySQL 的连接计数：${mysql_status:-没读到}"

  echo
  echo "## API 日志里的错误"
  echo
  echo "带 error 字段的 ERROR 和 WARN 日志按消息和错误内容归类（最多 10 类）；不是 JSON 的行（比如 MySQL 驱动自己打的日志）去掉日期时间后归类（最多 5 类）。"
  echo
  for service in api api-nocache; do
    log="$work/$service.log"
    compose logs --no-log-prefix "$service" > "$log" 2> /dev/null || true
    failed=$(LC_ALL=C grep -cE '"msg":"request".*"route":"/feed".*"status":5[0-9]{2}' "$log") || true
    others=$(LC_ALL=C grep -E '"msg":"request".*"status":5[0-9]{2}' "$log" | LC_ALL=C grep -v '"route":"/feed"' \
      | LC_ALL=C sed -E 's/.*"path":"([^"]*)".*"status":([0-9]+).*/\1 \2/' \
      | LC_ALL=C sort | LC_ALL=C uniq -c | LC_ALL=C sort -rn \
      | sed -E 's/^ *([0-9]+) (.*)/  - 其他路径的 5xx：`\2` \1 个/') || true
    kinds=$(LC_ALL=C grep -E '"level":"(ERROR|WARN)"' "$log" | LC_ALL=C grep '"error":' \
      | LC_ALL=C sed -E 's/.*"msg":"([^"]*)".*"error":"(([^\\"]|[\\].)*)"[,}].*/\1：\2/' \
      | LC_ALL=C sort | LC_ALL=C uniq -c | LC_ALL=C sort -rn | head -n 10 \
      | sed -E 's/^ *([0-9]+) (.*)/  - `\2` \1 次/') || true
    other=$(LC_ALL=C grep -vE '^(\{|\s*$)' "$log" \
      | LC_ALL=C sed -E 's/^(\[[A-Za-z]+\] )?[0-9]{4}\/[0-9]{2}\/[0-9]{2} [0-9:.]+ /\1/' \
      | LC_ALL=C sort | LC_ALL=C uniq -c | LC_ALL=C sort -rn | head -n 5 \
      | sed -E 's/^ *([0-9]+) (.*)/  - 不是 JSON：`\2` \1 次/') || true
    echo "- $service：访问日志里 /feed 返回 5xx 的请求 ${failed:-0} 个（包括不计入结果的预热请求）"
    if [ -n "$others" ]; then echo "$others"; fi
    if [ -n "$kinds" ]; then echo "$kinds"; fi
    if [ -n "$other" ]; then echo "$other"; fi
  done
} | tee "$out"
# The samples themselves, to line up with the times of the rounds that feedbench printed above.
series="${out%.md}-time-wait.txt"
for service in api api-nocache mysql; do
  MSYS_NO_PATHCONV=1 compose exec -T "$service" cat /tmp/time-wait 2> /dev/null | sed "s/^/$service /" >> "$series" || true
done
echo "report: $out" >&2
echo "TIME_WAIT once a second (service, time, count): $series" >&2
