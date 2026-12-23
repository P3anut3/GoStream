#!/usr/bin/env bash
# Runs the Go tests with a disposable MySQL 8.4.9, RabbitMQ 4.2 and object storage, as the CI integration job
# does, and removes the containers afterwards (also when the tests fail or are interrupted). The
# containers have random names, no named volumes and random ports on 127.0.0.1; nothing else is touched.
#
# Usage, from anywhere in the repository (bash; Git Bash on Windows):
#   scripts/integration-test.sh                     # all packages
#   scripts/integration-test.sh -run Feed ./cmd/server/
# Arguments go to go test, after -count=1 -p 1. -p 1 runs one package at a time because the
# RabbitMQ tests share queue names. -race needs cgo: it works on Linux, usually not on Windows.
set -euo pipefail
cd "$(dirname "$0")/.."

suffix="$RANDOM$RANDOM"
mysql_name="gostream-it-mysql-$suffix"
rabbit_name="gostream-it-rabbitmq-$suffix"
storage_name="gostream-it-storage-$suffix"
# -v: the images declare a volume, and docker rm -f leaves it behind although the containers run with --rm.
cleanup() { docker rm -f -v "$mysql_name" "$rabbit_name" "$storage_name" > /dev/null 2>&1 || true; }
trap cleanup EXIT

docker run -d --rm --name "$mysql_name" -e MYSQL_ALLOW_EMPTY_PASSWORD=yes -p 127.0.0.1::3306 mysql:8.4.9 > /dev/null
docker run -d --rm --name "$rabbit_name" -e RABBITMQ_DEFAULT_USER=test -e RABBITMQ_DEFAULT_PASS=test \
  -p 127.0.0.1::5672 rabbitmq:4.2-management > /dev/null

s3_port=$(bash scripts/start-test-storage.sh "$storage_name")

# MySQL answers over TCP only once its initialisation has finished, which takes a few seconds.
wait_for() {
  local what=$1; shift
  for _ in $(seq 1 120); do
    if "$@" > /dev/null 2>&1; then return 0; fi
    sleep 1
  done
  echo "$what was not ready after 120 seconds" >&2
  exit 1
}
wait_for MySQL docker exec "$mysql_name" mysql --protocol=tcp --host=127.0.0.1 -uroot -e "SELECT 1"
wait_for RabbitMQ docker exec "$rabbit_name" rabbitmq-diagnostics -q check_port_connectivity

mysql_port=$(docker port "$mysql_name" 3306/tcp | head -1 | sed 's/.*://')
amqp_port=$(docker port "$rabbit_name" 5672/tcp | head -1 | sed 's/.*://')
echo "MySQL on 127.0.0.1:$mysql_port, RabbitMQ on 127.0.0.1:$amqp_port, storage on 127.0.0.1:$s3_port" >&2

# interpolateParams as in compose.yaml: the tests send queries the way the API does.
export GOSTREAM_TEST_MYSQL_DSN="root@tcp(127.0.0.1:$mysql_port)/?parseTime=true&interpolateParams=true"
export GOSTREAM_TEST_AMQP_URL="amqp://test:test@127.0.0.1:$amqp_port/"
export GOSTREAM_TEST_S3_ENDPOINT="http://127.0.0.1:$s3_port"
export GOSTREAM_TEST_S3_ACCESS_KEY=test GOSTREAM_TEST_S3_SECRET_KEY=test-secret-of-ci
if [ "$#" -eq 0 ]; then set -- ./...; fi
go test -count=1 -p 1 "$@"
