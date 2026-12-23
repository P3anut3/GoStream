#!/usr/bin/env bash
# Measures what several API instances behind the gateway bring and cost, on a disposable Compose project. Four
# parts; INSTANCES_PARTS picks some of them (default: all):
#
#   scale     the mixed load of scripts/capacity-benchmark.sh, raised step by step on 1, 2 and 3 instances that may
#             use one CPU each
#   gateway   the same requests sent to the API directly and through the gateway
#   release   a steady load while cmd/rollout releases new versions one after the other
#   upload    a file of 1 GiB in chunks while others read: through the API onto its disk, and straight to the object
#             storage; the API may use one CPU
#
# feedbench runs from a container on the project's network, cmd/rollout on this machine. Everything is removed
# afterwards, also when a step fails. The report goes to the terminal and to bench-results/instances-<time>.md (ignored
# by Git).
#
# Needs Docker, an API image and Go. BENCH_IMAGE picks the image (default gostream-api:dev). A short trial:
#   INSTANCES_PARTS=scale SCALE_ARGS="-steps 200,400 -step 3s -warmup 1s" bash scripts/instances-benchmark.sh
# Other variables: SCALE_COUNTS (default "1 2 3"), GATEWAY_ARGS, RELEASES (default 3), RELEASE_RATE (default 800),
# UPLOAD_ARGS, UPLOAD_ROUNDS (default 2).
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"
image=${BENCH_IMAGE:-gostream-api:dev}
parts=${INSTANCES_PARTS:-scale gateway release upload}
releases=${RELEASES:-3}
# compose.bench.yaml takes the size of the API's connection pool from this shell. The same as in compose.yaml: with the
# 50 of config.yaml, three instances and the worker would want more than the 151 connections MySQL gives.
export GOSTREAM_DB_MAX_OPEN_CONNS=40 GOSTREAM_DB_MAX_IDLE_CONNS=40

hex() { head -c "$1" /dev/urandom | od -An -tx1 | tr -d ' \n'; }
project="gostream-inst-$(hex 6)"
work="bench-results/.work-$project"
mkdir -p "$work"
root_password=$(hex 16)
redis_password=$(hex 16)
jwt_secret=$(hex 32)
{
  echo "COMPOSE_API_IMAGE=$project:current"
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
printf 'services:\n  api:\n    deploy:\n      resources:\n        limits:\n          cpus: "1"\n' > "$work/one-cpu.yaml"
printf 'services:\n  api:\n    environment:\n      GOSTREAM_S3_ENDPOINT: ""\n' > "$work/disk.yaml"

files=(-f compose.yaml -f compose.bench.yaml)
compose() { docker compose --project-name "$project" --env-file "$work/compose.env" "${files[@]}" "$@"; }
sampler=""
cleanup() {
  if [ -n "$sampler" ]; then kill "$sampler" 2> /dev/null || true; fi
  # The load runs in the background during the releases. When one of them fails, it is still there, and Docker does
  # not remove a network that a container uses.
  docker ps --quiet --filter "label=gostream.bench=$project" | xargs -r docker stop --timeout 2 > /dev/null 2>&1 || true
  compose down --volumes --remove-orphans --timeout 10 > /dev/null 2>&1 || true
  docker image rm "$project:current" "$project:running" "$project:previous" > /dev/null 2>&1 || true
  # --all: without it, Docker 29 does not list images that have lost their tag, such as the first of three releases.
  docker image ls --all --quiet --no-trunc --filter "label=gostream.bench=$project" | sort -u | xargs -r docker image rm > /dev/null 2>&1 || true
  rm -rf "$work"
}
trap cleanup EXIT

if ! docker image inspect "$image" > /dev/null 2>&1; then
  echo "no image $image: build it first, for example docker build -t gostream-api:dev ." >&2
  exit 1
fi
docker tag "$image" "$project:current"
case "$(docker info --format '{{.Architecture}}')" in
  aarch64 | arm64) arch=arm64 ;;
  *) arch=amd64 ;;
esac
CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -o "$work/feedbench" ./cmd/feedbench
go build -o "$work/rollout.exe" ./cmd/rollout

compose config --quiet
echo "starting $project: mysql, redis, rabbitmq, storage, api, gateway, worker ($image)" >&2
compose up --detach --wait --wait-timeout 240 --no-build --pull never > /dev/null 2>&1

host_path() { if command -v cygpath > /dev/null; then cygpath -w "$1"; else echo "$1"; fi; }
bench() {
  MSYS_NO_PATHCONV=1 docker run --rm --network "${project}_default" --label "gostream.bench=$project" \
    -v "$(host_path "$PWD/$work"):/bench:ro" \
    -e "FEEDBENCH_MYSQL_DSN=root:${root_password}@tcp(mysql:3306)/" -e "FEEDBENCH_REDIS_PASSWORD=${redis_password}" \
    -e "FEEDBENCH_JWT_SECRET=${jwt_secret}" \
    --entrypoint /bench/feedbench "$image" "$@"
}
common=(-redis redis:6379 -stats-file /bench/stats.txt)

# api_up COUNT [FILE]: so many API instances, all taking requests, with the settings of an extra Compose file.
api_up() {
  local count=$1
  files=(-f compose.yaml -f compose.bench.yaml ${2:+-f "$2"})
  compose up --detach --no-deps --no-build --wait --wait-timeout 120 --scale "api=$count" api > /dev/null 2>&1
  for _ in $(seq 1 60); do
    if [ "$(MSYS_NO_PATHCONV=1 compose exec -T gateway wget -qO- 'http://127.0.0.1:8404/;csv' 2> /dev/null | awk -F, '$1 == "api" && $2 != "BACKEND" && $18 ~ /^UP/' | wc -l)" = "$count" ]; then
      sleep 2
      return
    fi
    sleep 0.5
  done
  echo "the gateway does not have $count instances" >&2
  return 1
}

# usage: what the containers have used so far: the API's CPU (µs) and received bytes, the gateway's and the storage's CPU.
usage() {
  local cpu='awk "/^usage_usec/ { printf \"%s \", \$2 }" /sys/fs/cgroup/cpu.stat'
  MSYS_NO_PATHCONV=1 compose exec -T api sh -c "$cpu; tr ':' ' ' < /proc/net/dev | awk '/eth0/ { printf \"%s \", \$2 }'"
  MSYS_NO_PATHCONV=1 compose exec -T gateway sh -c "$cpu"
  MSYS_NO_PATHCONV=1 compose exec -T storage sh -c "$cpu"
  echo
}

bench seed
# The CPU of every container of the project, about every 2 seconds, as in scripts/capacity-benchmark.sh.
(
  while :; do
    now=$(date +%s)
    docker stats --no-stream --format '{{.Name}} {{.CPUPerc}}' $(compose ps -q) 2> /dev/null | sed "s/^/$now /" >> "$work/stats.txt" || true
  done
) &
sampler=$!

out="bench-results/instances-$(date +%Y%m%d-%H%M%S).md"
read -r -a scale_args <<< "${SCALE_ARGS:-}"
read -r -a gateway_args <<< "${GATEWAY_ARGS:-}"
read -r -a upload_args <<< "${UPLOAD_ARGS:-}"
{
  echo "# 多个 API 实例的测量（$(date '+%Y-%m-%d %H:%M')）"
  echo
  dirty=""
  git diff --quiet HEAD -- . 2> /dev/null || dirty="（工作区有未提交的改动）"
  echo "- 代码：$(git rev-parse --short HEAD)$dirty；镜像 $image $(docker image inspect "$image" --format '{{.Id}}' | cut -c8-19)"
  echo "- Docker $(docker version --format '{{.Server.Version}}')：$(docker info --format '{{.OperatingSystem}}，内核 {{.KernelVersion}}，{{.NCPU}} 个 CPU，内存 {{.MemTotal}} 字节')"
  echo "- 一次性的 Compose 项目，压测程序、网关、API、MySQL、Redis、RabbitMQ、对象存储和 worker 都在这一台机器上。"
  echo
  for part in $parts; do
    case "$part" in
      scale)
        echo "## 1、2、3 个实例，每个最多用 1 个 CPU"
        echo
        echo "混合负载，和容量测量的一样（读约 95%、写约 5%），经过网关，逐级加压，到撑不住为止。CPU 是每一级里的平均值。"
        echo
        for count in ${SCALE_COUNTS:-1 2 3}; do
          api_up "$count" "$work/one-cpu.yaml"
          bench scale -api http://gateway:8080 "${common[@]}" -instances "$count" ${scale_args[@]+"${scale_args[@]}"}
        done
        ;;
      gateway)
        api_up 1
        echo "## 经过网关要多花多少"
        echo
        bench gateway -api http://gateway:8080 -direct http://api:8080 "${common[@]}" ${gateway_args[@]+"${gateway_args[@]}"}
        ;;
      release)
        api_up 2
        seconds=$((releases * 40 + 10))
        echo "## 每秒 ${RELEASE_RATE:-800} 个请求，连续发布 $releases 次"
        echo
        bench scale -api http://gateway:8080 "${common[@]}" -instances 2 -title "发布期间" -steps "${RELEASE_RATE:-800}" -step "${seconds}s" > "$work/release.md" &
        load=$!
        sleep 20 # the visitors sign in and the load warms up
        release() {
          COMPOSE_PROJECT_NAME=$project COMPOSE_API_REPLICAS=2 COMPOSE_PATH_SEPARATOR=: COMPOSE_FILE=compose.yaml:compose.bench.yaml \
            "$work/rollout.exe" -env-file "$work/compose.env" -build=false -observe 3s
        }
        release > /dev/null # nothing to replace yet; it only gives the running version a tag of its own
        for n in $(seq 1 "$releases"); do
          printf 'FROM %s:current\nLABEL gostream.bench=%s\nLABEL release=%s\n' "$project" "$project" "$n" | docker build --quiet --tag "$project:current" - > /dev/null
          echo "第 $n 次发布："
          echo
          echo '```text'
          release
          echo '```'
          echo
        done
        if ! kill -0 "$load" 2> /dev/null; then echo "（发布还没做完，负载就已经结束了：下面的数字不包括最后一段）"; fi
        wait "$load"
        cat "$work/release.md"
        ;;
      upload)
        echo "## 上传一个大文件"
        echo
        echo "一个 API 实例，最多用 1 个 CPU；分片同时传 3 片，和页面一样；同时有人每秒打开 100 次首页，延迟的单位是毫秒。"
        echo
        echo "| 分片传到哪里 | 传完（秒） | 合并（秒） | 首页 p50 | 首页 p99 | 首页最慢 | 首页失败 | API 用的 CPU（秒） | API 收到（MiB） | 网关用的 CPU（秒） | 存储用的 CPU（秒） |"
        echo "| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |"
        cp "$work/one-cpu.yaml" "$work/one-cpu-disk.yaml"
        sed 1,2d "$work/disk.yaml" >> "$work/one-cpu-disk.yaml"
        for where in disk objects; do
          if [ "$where" = disk ]; then
            name="API 的磁盘"
            api_up 1 "$work/one-cpu-disk.yaml"
          else
            name="对象存储"
            api_up 1 "$work/one-cpu.yaml"
          fi
          for round in $(seq 1 "${UPLOAD_ROUNDS:-2}"); do
            read -r cpu received gateway storage < <(usage)
            cells=$(bench upload -api http://gateway:8080 -seed "$round" ${upload_args[@]+"${upload_args[@]}"})
            read -r cpu2 received2 gateway2 storage2 < <(usage)
            echo "| $name | $cells | $(awk -v a="$cpu" -v b="$cpu2" 'BEGIN { printf "%.1f", (b - a) / 1e6 }') | $(awk -v a="$received" -v b="$received2" 'BEGIN { printf "%.0f", (b - a) / 1048576 }') | $(awk -v a="$gateway" -v b="$gateway2" 'BEGIN { printf "%.1f", (b - a) / 1e6 }') | $(awk -v a="$storage" -v b="$storage2" 'BEGIN { printf "%.1f", (b - a) / 1e6 }') |"
          done
        done
        echo
        ;;
      *)
        echo "unknown part $part" >&2
        exit 2
        ;;
    esac
  done
} | tee "$out"
echo "report: $out" >&2
