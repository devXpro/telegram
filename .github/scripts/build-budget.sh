#!/usr/bin/env bash
# The module image build under the limits of the Family Hub deployer's builder: a privileged BuildKit container
# (moby/buildkit, the deployer's pin) with 2 GiB of memory (swap = memory), 2 CPUs and 1024 pids, driven by buildx
# through its remote driver, with the deployer's frontend pin and flags. Fails above MAX_PEAK_MIB (1024) of memory
# or MAX_SECONDS (300) of wall time, and prints both numbers. The deployer's own limit is 2 GiB and 15 minutes.
#
# The memory figure is the builder's working set (cgroup memory.current minus the inactive page cache), sampled
# every 0.5 s; memory.peak (which counts page cache) is printed for information only.
# Usage: .github/scripts/build-budget.sh [context dir, default .]
set -euo pipefail

ctx=$(cd "${1:-.}" && pwd)
# The deployer's pins (family-hub internal/deployer/build: DefaultBuildKitImage, DefaultFrontend).
buildkit=moby/buildkit:v0.35.1@sha256:baf6138eb8c37644800c7c913fba051e840ebb9ba13eaf92d92ef9a1712d0b4c
frontend=docker/dockerfile:1@sha256:572cebbc2b15e6f84c077742952674889cb63cd5e9b80abdffcbe587b6f19183
max_mib=${MAX_PEAK_MIB:-1024}
max_sec=${MAX_SECONDS:-300}

name=tg-ci-builder-$$
tag=tg-ci-budget:$$
samples=$(mktemp)
sampler=""

cleanup() {
  [ -n "$sampler" ] && kill "$sampler" 2>/dev/null || true
  docker buildx rm "$name" >/dev/null 2>&1 || true
  docker rm -f "$name" >/dev/null 2>&1 || true
  docker volume rm -f "$name-state" >/dev/null 2>&1 || true
  docker rmi -f "$tag" >/dev/null 2>&1 || true
  rm -f "$samples"
}
trap cleanup EXIT

docker volume create "$name-state" >/dev/null
docker run -d --name "$name" --privileged --init \
  --memory 2g --memory-swap 2g --cpus 2 --pids-limit 1024 \
  --restart no -v "$name-state:/var/lib/buildkit" \
  "$buildkit" --oci-worker-net=host --cdi-disabled --oci-worker-gc-keepstorage=2000,0,10000 >/dev/null
docker buildx create --name "$name" --driver remote "docker-container://$name" >/dev/null
docker buildx inspect --bootstrap "$name" >/dev/null

# Working set of the builder's cgroup (its own namespace under cgroup v2), one number in bytes per sample.
(
  while true; do
    docker exec "$name" sh -c '
      cur=$(cat /sys/fs/cgroup/memory.current)
      inact=$(awk "/^inactive_file /{print \$2}" /sys/fs/cgroup/memory.stat)
      echo $((cur - inact))' >>"$samples" 2>/dev/null || true
    sleep 0.5
  done
) &
sampler=$!

start=$(date +%s)
status=0
timeout "$max_sec" docker buildx build --builder "$name" --progress=plain \
  --file "$ctx/Dockerfile" --tag "$tag" \
  --build-arg "BUILDKIT_SYNTAX=$frontend" --provenance=false --sbom=false --no-cache --load "$ctx" || status=$?
elapsed=$(( $(date +%s) - start ))

kill "$sampler" 2>/dev/null || true
sampler=""
peak_file=$(docker exec "$name" cat /sys/fs/cgroup/memory.peak 2>/dev/null || echo 0)
peak_ws=$(sort -n "$samples" | tail -1)
peak_ws=${peak_ws:-0}
peak_mib=$(( peak_ws / 1048576 ))
file_mib=$(( peak_file / 1048576 ))

echo "build-budget: wall ${elapsed}s (limit ${max_sec}s), working-set peak ${peak_mib} MiB (limit ${max_mib} MiB)," \
  "cgroup memory.peak incl. page cache ${file_mib} MiB (information), build exit ${status}"

if [ "$status" -ne 0 ]; then
  echo "build-budget: FAIL, the build failed or timed out (exit $status)" >&2
  exit 1
fi
if [ "$elapsed" -gt "$max_sec" ] || [ "$peak_mib" -gt "$max_mib" ]; then
  echo "build-budget: FAIL, over budget" >&2
  exit 1
fi
echo "build-budget: OK"
