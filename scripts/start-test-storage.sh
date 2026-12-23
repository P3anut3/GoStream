#!/usr/bin/env bash
# Starts a disposable object storage for the tests: the server and the options of compose.yaml, with a key that
# only the tests know. scripts/integration-test.sh and the CI integration job use it.
#
#   scripts/start-test-storage.sh NAME [PORT]     prints the port on 127.0.0.1 (a random one without PORT)
#
# It has no named volume: "docker rm -f -v NAME" removes everything. Then set
#   GOSTREAM_TEST_S3_ENDPOINT=http://127.0.0.1:PORT
#   GOSTREAM_TEST_S3_ACCESS_KEY=test GOSTREAM_TEST_S3_SECRET_KEY=test-secret-of-ci
set -euo pipefail
name=$1
# Git Bash on Windows would make a Windows path of /data, and the server would stop at once.
MSYS_NO_PATHCONV=1 docker run -d --rm --name "$name" -p "127.0.0.1:${2:-}:8333" -e AWS_ACCESS_KEY_ID=test -e AWS_SECRET_ACCESS_KEY=test-secret-of-ci \
  chrislusf/seaweedfs:4.59 server -dir=/data -ip=127.0.0.1 -s3 -s3.ip.bind=0.0.0.0 -s3.iam=false -s3.port.iceberg=0 -s3.port.lance=0 \
  -filer.disableHttp -master.telemetry=false -master.electionTimeout=1s -master.volumeSizeLimitMB=256 -volume.max=0 -volume.preStopSeconds=0 > /dev/null
for _ in $(seq 1 60); do
  if docker exec "$name" curl --fail --silent --max-time 2 http://127.0.0.1:8333/healthz > /dev/null 2>&1; then
    docker port "$name" 8333/tcp | head -1 | sed 's/.*://'
    exit 0
  fi
  [ -n "$(docker ps --quiet --filter "name=^$name\$")" ] || { echo "the storage stopped right after its start" >&2; exit 1; }
  sleep 1
done
echo "the storage was not ready after 60 seconds" >&2
exit 1
