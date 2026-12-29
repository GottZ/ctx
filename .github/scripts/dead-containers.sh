#!/usr/bin/env bash
#
# The last words of the test containers that died.
#   dead-containers.sh <image>   (in the background, for the job's lifetime)
#
# The reaper of a package removes the package's container 10 s after its test
# binary is gone, so a step at the end of the job finds the container of the
# last package only. This writes down what the end of the job would have asked
# (exit code, docker's OOM flag, the last log lines) when a container of the
# image dies. A container the reaper ends is removed with it and leaves
# nothing here; one that died by itself is still there a second later.
set -uo pipefail
image=${1:?image}
docker events --filter type=container --filter event=die --filter "image=$image" --format '{{.Actor.ID}}' |
  while read -r id; do
    sleep 1
    state=$(docker inspect "$id" --format 'state={{.State.Status}} exit={{.State.ExitCode}} oom_killed={{.State.OOMKilled}} started={{.State.StartedAt}} finished={{.State.FinishedAt}}' 2>/dev/null) || continue
    echo "=== container ${id:0:12} died: ${state} ==="
    docker logs --tail 60 "$id" 2>&1
  done
