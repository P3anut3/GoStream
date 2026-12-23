#!/usr/bin/env bash
# Why the following feed collapsed: the API's following query of that time run by c mysql clients at once, inside
# the MySQL container (no API in the way), with the server's time_zone SYSTEM (MySQL's default, which
# Compose used until 2026-12-16; MySQL runs with TZ=Asia/Shanghai) and then '+08:00' (what compose.yaml
# sets now: the same clock, but MySQL converts TIMESTAMPs itself instead of asking the C library, which
# takes a lock of the whole process). The script sets the time zone itself, whatever compose.yaml says.
#   A: the API's query until 2026-12-22 (migration 012): all the videos of the authors a visitor follows,
#      sorted by created_at (a TIMESTAMP), the first 11;
#   B: the same index entries counted, without created_at;
#   C: the first 11 ids sorted inside the index (author_id, created_at), then only those 11 rows fetched.
# A and B use the index of that time, on author_id alone, which exists only in this experiment's database.
# Every version is 300 statements for 300 visitors; each client runs them twice from its own place in
# the list. Before the runs, the script checks that SYSTEM and '+08:00' read the same times back.
# Runs on a disposable Compose project like scripts/capacity-benchmark.sh, removed afterwards, also when
# a step fails. The table goes to the terminal and to bench-results/timezone-<time>.md (ignored by Git).
#
# Needs Docker, the gostream-api:dev image (docker build -t gostream-api:dev .) and Go. Takes about
# 5 minutes; nothing else heavy should run meanwhile.
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"
bench_file=${BENCH_COMPOSE_FILE:-compose.bench.yaml}

hex() { head -c "$1" /dev/urandom | od -An -tx1 | tr -d ' \n'; }
project="gostream-tz-$(hex 6)"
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
CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -o "$work/feedbench" ./cmd/feedbench

compose config --quiet
echo "starting $project: mysql, redis, storage, api" >&2
compose up --detach --wait --wait-timeout 180 --no-build --pull never api > /dev/null 2>&1

host_path() { if command -v cygpath > /dev/null; then cygpath -w "$1"; else echo "$1"; fi; }
bench() {
  MSYS_NO_PATHCONV=1 docker run --rm --network "${project}_default" \
    -v "$(host_path "$PWD/$work"):/bench:ro" \
    -e "FEEDBENCH_MYSQL_DSN=root:${root_password}@tcp(mysql:3306)/" -e "FEEDBENCH_REDIS_PASSWORD=${redis_password}" \
    -e "FEEDBENCH_JWT_SECRET=${jwt_secret}" \
    --entrypoint /bench/feedbench gostream-api:dev "$@"
}
# Runs the SQL on stdin as root in the API's database: tab-separated, no column names.
sql() { MSYS_NO_PATHCONV=1 compose exec -T mysql sh -c 'MYSQL_PWD="$MYSQL_ROOT_PASSWORD" mysql -uroot --raw -N -B gostream'; }
# Copies stdin to a file in the MySQL container.
put() { MSYS_NO_PATHCONV=1 compose exec -T mysql sh -c "cat > $1"; }

# The same data as the capacity benchmark: the seed, then 10000 visitors following 20 authors each
# (a one-second ramp of the following feed adds them).
bench seed >&2
bench ramp -api http://api:8080 -redis redis:6379 -endpoints following -following-steps 50 -step 1s -warmup 0s -pause 0s > /dev/null

echo "ALTER TABLE videos ADD INDEX idx_videos_author_id (author_id); ANALYZE TABLE videos, follows;" | sql > /dev/null
echo "UPDATE performance_schema.setup_consumers SET ENABLED = 'YES' WHERE NAME = 'events_statements_cpu';" | sql
echo "SELECT id FROM users WHERE username LIKE 'visitor\\_%' ORDER BY id" | sql | awk 'NR % 33 == 1' | head -n 300 > "$work/picked.txt"
awk '{printf "SELECT v.id,v.author_id,v.title,v.play_url,v.cover_url,v.created_at FROM videos AS v JOIN follows AS f ON f.followee_id = v.author_id WHERE f.follower_id = %s ORDER BY v.created_at desc,v.id desc LIMIT 11;\n", $1}' "$work/picked.txt" | put /tmp/A.sql
awk '{printf "SELECT COUNT(*) FROM follows AS f JOIN videos AS v FORCE INDEX (idx_videos_author_id) ON v.author_id = f.followee_id WHERE f.follower_id = %s;\n", $1}' "$work/picked.txt" | put /tmp/B.sql
awk '{printf "SELECT v.id,v.author_id,v.title,v.play_url,v.cover_url,v.created_at FROM videos AS v JOIN (SELECT v2.id FROM follows AS f JOIN videos AS v2 FORCE INDEX (idx_videos_author_created) ON v2.author_id = f.followee_id WHERE f.follower_id = %s ORDER BY v2.created_at desc,v2.id desc LIMIT 11) AS t ON t.id = v.id ORDER BY v.created_at desc,v.id desc;\n", $1}' "$work/picked.txt" | put /tmp/C.sql

# c clients at once, each running the statements twice from its own place in the list; prints when
# they started and ended (Unix seconds) and the statements each ran.
put /tmp/clients.sh << 'EOF'
v=$1 c=$2
n=$(wc -l < /tmp/$v.sql)
for i in $(seq 0 $((c - 1))); do
  off=$((i * n / c))
  { tail -n +$((off + 1)) /tmp/$v.sql; head -n $off /tmp/$v.sql; tail -n +$((off + 1)) /tmp/$v.sql; head -n $off /tmp/$v.sql; } > /tmp/$v.$i.sql
done
start=$(date +%s.%N)
for i in $(seq 0 $((c - 1))); do
  MYSQL_PWD="$MYSQL_ROOT_PASSWORD" mysql -uroot -N -B gostream < /tmp/$v.$i.sql > /dev/null &
done
wait
end=$(date +%s.%N)
echo "$start $end $((2 * n))"
EOF

out="bench-results/timezone-$(date +%Y%m%d-%H%M%S).md"
{
  echo "# 关注流查询和 MySQL 时区（$(date '+%Y-%m-%d %H:%M')）"
  echo
  dirty=""
  git diff --quiet HEAD -- . || dirty="（工作区有未提交的改动）"
  echo "- 代码：$(git rev-parse --short HEAD)$dirty；镜像 gostream-api:dev $(docker image inspect gostream-api:dev --format '{{.Id}}' | cut -c8-19)"
  echo "- Docker $(docker version --format '{{.Server.Version}}')：$(docker info --format '{{.OperatingSystem}}，{{.NCPU}} 个 CPU')；同时在跑的其他容器：$(docker ps --format '{{.Names}}' | grep -v "^$project-" | tr '\n' ' ' || true)"
  read -r videos follows followers <<< "$(echo "SELECT (SELECT COUNT(*) FROM videos), (SELECT COUNT(*) FROM follows), (SELECT COUNT(DISTINCT follower_id) FROM follows)" | sql)"
  echo "- 数据：$videos 个视频，$follows 条关注（$followers 个访客，每人关注 20 个作者）"
  read -r version system_zone <<< "$(echo "SELECT @@version, @@system_time_zone" | sql)"
  echo "- MySQL $version，system_time_zone=$system_zone；每个客户端把 300 条语句跑两遍，各自从不同的位置开始"
  echo
  # The same rows read back the same under both time zones.
  check="SELECT id, created_at, UNIX_TIMESTAMP(created_at) FROM videos ORDER BY id LIMIT 5;"
  if [ "$(echo "SET time_zone = 'SYSTEM'; $check" | sql)" = "$(echo "SET time_zone = '+08:00'; $check" | sql)" ]; then
    echo "- 读回的时间：time_zone 是 SYSTEM 和 '+08:00' 时，同样的 5 行读出来的 created_at 和 UNIX_TIMESTAMP 完全一样"
  else
    echo "- 读回的时间：time_zone 是 SYSTEM 和 '+08:00' 时读出来的不一样，下面的对比不能直接当作修法"
  fi
  echo
  echo "| 时区 | 语句 | 同时几个客户端 | 每秒完成 | 每次平均（毫秒） | 其中 CPU（毫秒） | 每次扫描的行 |"
  echo "| --- | --- | --- | --- | --- | --- | --- |"
  for zone in SYSTEM "+08:00"; do
    echo "SET GLOBAL time_zone = '$zone';" | sql
    versions="A B C"
    if [ "$zone" != SYSTEM ]; then versions="A C"; fi
    for v in $versions; do
      for c in 1 2 4 8 16 32; do
        echo "TRUNCATE TABLE performance_schema.events_statements_summary_by_digest;" | sql
        timing=$(MSYS_NO_PATHCONV=1 compose exec -T mysql bash /tmp/clients.sh "$v" "$c")
        stats=$(echo "SELECT COUNT_STAR, ROUND(SUM_TIMER_WAIT/COUNT_STAR/1e9, 2), ROUND(SUM_CPU_TIME/COUNT_STAR/1e9, 2), ROUND(SUM_ROWS_EXAMINED/COUNT_STAR)
          FROM performance_schema.events_statements_summary_by_digest WHERE SCHEMA_NAME = 'gostream' AND DIGEST_TEXT LIKE 'SELECT%'
          ORDER BY COUNT_STAR DESC LIMIT 1" | sql)
        rate=$(echo "$timing" | awk -v c="$c" '{ printf "%.0f", c * $3 / ($2 - $1) }')
        echo "$zone $v $c $rate $stats" | awk '{ printf "| %s | %s | %s | %s | %s | %s | %s |\n", $1, $2, $3, $4, $6, $7, $8 }'
        echo "$zone $v c=$c: $rate/s" >&2
      done
    done
  done
  echo
  echo "A：2026-12-22 以前 API 的关注流查询，按 created_at（TIMESTAMP）排序取前 11 个；B：同样的索引项只数个数，不碰 created_at；C：在索引 (author_id, created_at) 里排好序，只回表取 11 行。A、B 用的索引 (author_id) 只加在实验的库里。"
} | tee "$out"
echo "report: $out" >&2
