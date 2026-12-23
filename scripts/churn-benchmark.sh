#!/usr/bin/env bash
# Measures the latest feed while videos are being published, on a disposable Compose project with
# MySQL, Redis and the API only, through the real publish endpoint. Two commands of feedbench:
#   churn (the default): guests read the first page at a fixed rate while videos are published at
#     rising rates, one step each. It shows what publishing does to the Redis timeline: how many reads
#     it answered directly, how many waited for a rebuild, and how many rebuilds ran.
#   churn-limits (CHURN_COMMAND=churn-limits): the reads go up step by step at fixed publish rates, and
#     the publishes go up step by step at a fixed read rate, each ladder until a step is more than the
#     API can take. It gives the limits that two builds are compared by.
# Like the other benchmark scripts, feedbench runs from a container on the project's network, and the
# host reads docker stats about every 2 seconds for the CPU columns of churn-limits. Everything is
# removed afterwards, also when a step fails. The report goes to the terminal and to
# bench-results/<command>-<time>[-<label>].md, the CPU readings next to it as -cpu.txt (ignored by Git).
#
# Needs Docker, an API image and Go. CHURN_IMAGE picks the API image (default gostream-api:dev), so that
# two builds can be compared on the same steps; CHURN_LABEL names the run in the report. Flags for
# feedbench go in CHURN_ARGS; short trials, for example:
#   CHURN_ARGS="-read-rate 500 -publish-rates 0,5 -step 3s -warmup 1s" bash scripts/churn-benchmark.sh
#   CHURN_COMMAND=churn-limits CHURN_ARGS="-read-ladders 0,20 -read-steps 500,1000 -publish-ladders 500 -publish-steps 20,40 -step 3s -warmup 1s" \
#     bash scripts/churn-benchmark.sh
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"
image=${CHURN_IMAGE:-gostream-api:dev}
label=${CHURN_LABEL:-}
command=${CHURN_COMMAND:-churn}
case "$command" in
  churn) title="边发布边读" ;;
  churn-limits) title="边发布边读：两种做法各自的极限" ;;
  *) echo "CHURN_COMMAND must be churn or churn-limits, not $command" >&2; exit 2 ;;
esac

hex() { head -c "$1" /dev/urandom | od -An -tx1 | tr -d ' \n'; }
project="gostream-churn-$(hex 6)"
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
# The API runs the image under test; everything else is compose.yaml with the benchmark's override.
printf 'services:\n  api:\n    image: %s\n' "$image" > "$work/image.yaml"

compose() { docker compose --project-name "$project" --env-file "$work/compose.env" -f compose.yaml -f compose.bench.yaml -f "$work/image.yaml" "$@"; }
sampler=""
cleanup() {
  if [ -n "$sampler" ]; then kill "$sampler" 2> /dev/null || true; fi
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
echo "starting $project: mysql, redis, storage, api ($image)" >&2
compose up --detach --wait --wait-timeout 180 --no-build --pull never api

host_path() { if command -v cygpath > /dev/null; then cygpath -w "$1"; else echo "$1"; fi; }
bench() {
  MSYS_NO_PATHCONV=1 docker run --rm --network "${project}_default" \
    -v "$(host_path "$PWD/$work"):/bench:ro" \
    -e "FEEDBENCH_MYSQL_DSN=root:${root_password}@tcp(mysql:3306)/" -e "FEEDBENCH_REDIS_PASSWORD=${redis_password}" \
    -e "FEEDBENCH_JWT_SECRET=${jwt_secret}" \
    --entrypoint /bench/feedbench "$image" "$@"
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

common=(-api http://api:8080 -api-metrics http://api:6060/metrics -redis redis:6379)
if [ "$command" = churn-limits ]; then common+=(-stats-file /bench/stats.txt); fi
read -r -a churn_args <<< "${CHURN_ARGS:-}"
out="bench-results/$command-$(date +%Y%m%d-%H%M%S)${label:+-$label}.md"
{
  echo "# $title（$(date '+%Y-%m-%d %H:%M')）${label:+：$label}"
  echo
  dirty=""
  git diff --quiet HEAD -- . || dirty="（工作区有未提交的改动）"
  echo "- 代码：$(git rev-parse --short HEAD)$dirty；API 镜像 $image $(docker image inspect "$image" --format '{{.Id}}' | cut -c8-19)"
  echo "- Docker $(docker version --format '{{.Server.Version}}')：$(docker info --format '{{.OperatingSystem}}，内核 {{.KernelVersion}}，{{.NCPU}} 个 CPU，内存 {{.MemTotal}} 字节')"
  echo "- 同时在跑的其他容器：$(docker ps --format '{{.Names}}' | grep -v "^$project-" | tr '\n' ' ' || true)"
  echo "- 数据：feedbench seed 的默认值（1000 个用户、200 个作者、10000 个视频、30000 个赞）；时间线窗口 500 个，1 分钟过期；API 的连接池最多 50 个连接"
  echo

  bench "$command" "${common[@]}" ${churn_args[@]+"${churn_args[@]}"}

  echo "## API 的错误和时间线的更新"
  echo
  # Answers other than 2xx by method, route and status, from the API's own request counter: all of them
  # since it started, the warm-ups included.
  statuses=$(MSYS_NO_PATHCONV=1 compose exec -T api curl -fsS http://127.0.0.1:6060/metrics 2> /dev/null \
    | LC_ALL=C grep -E '^gostream_http_requests_total\{' | LC_ALL=C grep -v 'status="2' \
    | LC_ALL=C sed -E 's/.*method="([^"]*)".*route="([^"]*)".*status="([^"]*)"\} (.*)/\4 \1 \2 \3/' \
    | awk '{ printf "%d %s %s %s\n", $1, $2, $3, $4 }' | LC_ALL=C sort -rn \
    | sed -E 's/^([0-9]+) (.*) (.*) (.*)$/- API 的请求计数：`\2 \3` 回了 \4，\1 个/') || true
  if [ -n "$statuses" ]; then echo "$statuses"; else echo "- API 的请求计数里没有 4xx、5xx（从启动开始累计，包括预热）"; fi
  # The warnings of a timeline update that did not happen in place, from what Docker still keeps of the
  # log (the access log of a run is large, so older lines may be missing).
  log="$work/api.log"
  compose logs --no-log-prefix api > "$log" 2> /dev/null || true
  for message in 把新作品加进最新流时间线失败 从最新流时间线删除作品失败 删除最新流时间线失败 读取新作品的发布时间失败 读取最新流时间线失败; do
    echo "- API 日志里\"$message\"：$(LC_ALL=C grep -c "$message" "$log" || true) 条"
  done
  echo "- 日志只看得到 Docker 还留着的部分（这次一共留了 $(wc -l < "$log") 行），更早的可能已经被轮转掉了"
  echo
} | tee "$out"
cp "$work/stats.txt" "${out%.md}-cpu.txt" 2> /dev/null || true
echo "report: $out" >&2
