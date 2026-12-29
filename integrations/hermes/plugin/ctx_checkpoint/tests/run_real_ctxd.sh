#!/usr/bin/env bash
# tests/test_s3_real_ctxd.py against a ctxd of this checkout (GottZ/ctx#599): builds ctxd, starts it on a free
# port of 127.0.0.1 in front of a throwaway TimescaleDB container, runs the module and removes both, the
# container with its data. ctxd runs as a process of this host and not in a container because the module's
# embedding stub listens on 127.0.0.1.
#
#   HERMES_REPO=/path/to/hermes-agent bash run_real_ctxd.sh /path/to/venv/bin/python [pytest arguments]
#
# CTX_S3_CTXD: an already built ctxd to use instead. CTX_S3_WORK: where the log, the binary and pytest's files
# go (default: a new temporary folder, removed at the end). Needs docker, curl and go.
set -euo pipefail

python=$1
shift
: "${HERMES_REPO:?HERMES_REPO has to name a hermes-agent checkout}"
tests=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
repo=$(cd "$tests/../../../../.." && pwd)
image=timescale/timescaledb-ha:pg18.6-ts2.31.0-r598.1 # TESTDB_IMAGE of .github/workflows/ci.yml
db="ctx-s3-db-$$"
pid=""
own_work=""
if [ -z "${CTX_S3_WORK:-}" ]; then
  CTX_S3_WORK=$(mktemp -d)
  own_work=$CTX_S3_WORK
fi
mkdir -p "$CTX_S3_WORK/home" "$CTX_S3_WORK/tmp"

cleanup() {
  status=$?
  if [ -n "$pid" ]; then
    kill "$pid" 2>/dev/null || true
    wait "$pid" 2>/dev/null || true
  fi
  if [ "$status" -ne 0 ] && [ -f "$CTX_S3_WORK/ctxd.log" ]; then
    echo "--- the last lines of ctxd's log"
    tail -n 60 "$CTX_S3_WORK/ctxd.log"
  fi
  docker rm -fv "$db" >/dev/null 2>&1 || true
  if [ -n "$own_work" ]; then rm -rf "$own_work"; fi
  exit "$status"
}
trap cleanup EXIT

random() { od -An -N32 -tx1 /dev/urandom | tr -d ' \n'; }

ctxd=${CTX_S3_CTXD:-}
if [ -z "$ctxd" ]; then
  ctxd=$CTX_S3_WORK/ctxd
  (cd "$repo/go" && CGO_ENABLED=0 go build -o "$ctxd" ./cmd/ctxd)
fi

password=$(random)
docker run -d --name "$db" -p 127.0.0.1::5432 --memory 2g \
  -e POSTGRES_DB=context_store -e POSTGRES_USER=context_user -e POSTGRES_PASSWORD="$password" \
  -v "$repo/go/web/e2e/live/initdb.sql:/docker-entrypoint-initdb.d/00-extensions.sql:ro" "$image" >/dev/null
# The image's first init restarts the server: ready is the one that answers over TCP.
ready=""
for _ in $(seq 90); do
  if docker exec "$db" pg_isready -h 127.0.0.1 -U context_user -d context_store >/dev/null 2>&1; then
    ready=1
    break
  fi
  sleep 1
done
[ -n "$ready" ] || { echo "the database did not come up" >&2; docker logs --tail 40 "$db" >&2; exit 1; }
db_port=$(docker port "$db" 5432/tcp | head -n 1 | sed 's/.*://')

port=$("$python" -c 'import socket; s = socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1])')
url="http://127.0.0.1:$port"
admin=$(random)
env -i PATH="$PATH" HOME="$CTX_S3_WORK/home" TMPDIR="$CTX_S3_WORK/tmp" \
  CONTEXT_DB=context_store CONTEXT_DB_USER=context_user CONTEXT_DB_PASSWORD="$password" \
  CONTEXT_DB_HOST=127.0.0.1 CONTEXT_DB_PORT="$db_port" LISTEN_ADDR="127.0.0.1:$port" \
  CTX_BOOTSTRAP_ADMIN_KEY="$admin" CTX_BOOTSTRAP_RUN_ID="s3-$$" \
  "$ctxd" >"$CTX_S3_WORK/ctxd.log" 2>&1 &
pid=$!
up=""
for _ in $(seq 120); do
  kill -0 "$pid" 2>/dev/null || { echo "ctxd ended during its start" >&2; exit 1; }
  # Any status means that it serves: migrations and the bootstrap run before the listener.
  if [ "$(curl -s --noproxy '*' -o /dev/null -w '%{http_code}' "$url/api/whoami" || true)" != 000 ]; then
    up=1
    break
  fi
  sleep 1
done
[ -n "$up" ] || { echo "ctxd did not serve within 120 s" >&2; exit 1; }

cd "$CTX_S3_WORK/tmp"
env -u HERMES_HOME CTX_S3_URL="$url" CTX_S3_ADMIN_KEY="$admin" HOME="$CTX_S3_WORK/home" TMPDIR="$CTX_S3_WORK/tmp" \
  PYTHONPATH="$HERMES_REPO:$(dirname "$(dirname "$tests")")" PYTHONDONTWRITEBYTECODE=1 \
  "$python" -m pytest "$tests/test_s3_real_ctxd.py" -p no:cacheprovider -q -rfEs --durations=5 \
  --basetemp="$CTX_S3_WORK/pytest" "$@"
