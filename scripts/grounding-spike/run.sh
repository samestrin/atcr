#!/usr/bin/env bash
# On-demand runner for the grounding spike (epic 115).
#
#   run.sh --host orchestrator|gauntlet [--dry-run] [-- <score.py args>...]
#   run.sh --dry-run                      # print the steps for both hosts
#
# orchestrator: the GPU host (a Pascal sm_61 card). Refuses to start with less
#   than 4096 MiB free on the GPU, builds Dockerfile.gpu, runs a one-line GPU
#   smoke test, then the scorer with --gpus, a 0.25 memory fraction and fp32.
#   If the smoke test fails, rerun with --host gauntlet.
# gauntlet: the CPU host shared with CI runners. Refuses to start while more
#   than 4 runner jobs (Runner.Worker processes) are active, builds
#   Dockerfile.cpu, and runs the scorer under nice -n 19 with --cpus=8 and
#   --memory=16g.
#
# The scorer gets the repository read-only at /work and writes its results to
# benchmarks/grounding-v1/results (override with GROUNDING_RESULTS_DIR). It
# reads GROUNDING_DEVICE, GROUNDING_DTYPE, GROUNDING_GPU_MEMORY_FRACTION and
# GROUNDING_THREADS; the image sets GROUNDING_MODEL and
# GROUNDING_MODEL_REVISION. Probe settings (GROUNDING_PROBE_*) are passed
# through from the caller's environment and never committed.
#
# Every container is named and removed by the EXIT trap, whatever the exit:
# success, failure, Ctrl-C or SIGTERM. No restart policy, no published port.
#
# Exit codes: 2 usage, 3 not enough free GPU memory (or unreadable),
# 4 too many runner jobs (or uncountable), 5 smoke test failed; otherwise the
# failing step's own code.
set -euo pipefail

readonly MIN_FREE_MIB=4096
readonly GPU_MEMORY_FRACTION=0.25
readonly MAX_RUNNER_JOBS=4
readonly SMOKE_PY="import torch; x=torch.ones(1,device='cuda'); print(torch.cuda.get_device_capability(), (x*2).item())"
readonly SMOKE_WANT="(6, 1) 2.0"

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
repo_root="$(cd "$script_dir/../.." && pwd)"
results_dir="${GROUNDING_RESULTS_DIR:-$repo_root/benchmarks/grounding-v1/results}"
gpu_index="${GROUNDING_GPU_INDEX:-0}"
name_prefix="atcr-grounding-spike-$$"

usage() {
  sed -n '2,6p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//' >&2
  exit 2
}

host="" dry_run=0
scorer_args=()
while [ $# -gt 0 ]; do
  case "$1" in
    --host)
      [ $# -ge 2 ] || usage
      host=$2
      shift 2
      ;;
    --host=*) host=${1#--host=}; shift ;;
    --dry-run) dry_run=1; shift ;;
    --) shift; scorer_args=("$@"); break ;;
    -h | --help) usage ;;
    *) echo "run.sh: unknown argument: $1" >&2; usage ;;
  esac
done
case "$host" in
  orchestrator | gauntlet) ;;
  "") [ "$dry_run" = 1 ] || { echo "run.sh: --host is required" >&2; usage; } ;;
  *) echo "run.sh: --host must be orchestrator or gauntlet, not '$host'" >&2; usage ;;
esac

# --- cleanup -----------------------------------------------------------------

containers=()
child=""
cleanup() {
  local rc=$?
  trap - EXIT INT TERM
  if [ -n "$child" ]; then
    kill "$child" 2>/dev/null || true
    wait "$child" 2>/dev/null || true
  fi
  local c
  for c in "${containers[@]+"${containers[@]}"}"; do
    docker rm -f "$c" >/dev/null 2>&1 || true
  done
  exit "$rc"
}

# run_container NAME DOCKER-RUN-ARGS...: docker run in the background, so a
# signal reaches the trap at once instead of after the container exits.
run_container() {
  local name=$1
  shift
  containers+=("$name")
  docker run --rm --name "$name" --pull never "$@" &
  child=$!
  local rc=0
  wait "$child" || rc=$?
  child=""
  return "$rc"
}

# --- per-host steps ------------------------------------------------------------

image_for() { if [ "$1" = orchestrator ]; then echo atcr-grounding-spike:gpu; else echo atcr-grounding-spike:cpu; fi; }
dockerfile_for() { if [ "$1" = orchestrator ]; then echo Dockerfile.gpu; else echo Dockerfile.cpu; fi; }

# docker run arguments for the scorer on host $1, minus the name.
scorer_run_args() {
  local h=$1
  local -a a=(
    --user "$(id -u):$(id -g)"
    -e HOME=/tmp
    -v "$repo_root:/work:ro"
    -v "$results_dir:/work/benchmarks/grounding-v1/results"
    -w /work
  )
  local v
  for v in $(compgen -e GROUNDING_PROBE_ || true); do a+=(-e "$v"); done
  if [ "$h" = orchestrator ]; then
    a+=(
      --gpus "device=$gpu_index"
      -e GROUNDING_DEVICE=cuda
      -e GROUNDING_DTYPE=float32
      -e "GROUNDING_GPU_MEMORY_FRACTION=$GPU_MEMORY_FRACTION"
      "$(image_for "$h")"
      python scripts/grounding-spike/score.py
    )
  else
    a+=(
      --cpus=8
      --memory=16g
      -e GROUNDING_DEVICE=cpu
      -e GROUNDING_DTYPE=float32
      -e GROUNDING_THREADS=8
      -e OMP_NUM_THREADS=8
      "$(image_for "$h")"
      nice -n 19 python scripts/grounding-spike/score.py
    )
  fi
  printf '%s\n' "${a[@]}"
}

print_steps() {
  local h=$1 n=1
  local -a args
  mapfile -t args < <(scorer_run_args "$h")
  args+=("${scorer_args[@]+"${scorer_args[@]}"}")
  echo "host: $h"
  if [ "$h" = orchestrator ]; then
    echo "  $((n++)). check free GPU memory: nvidia-smi --query-gpu=memory.free --format=csv,noheader,nounits -i $gpu_index; refuse (exit 3) below $MIN_FREE_MIB MiB"
  else
    echo "  $((n++)). count runner jobs: pgrep -c -x Runner.Worker; refuse (exit 4) above $MAX_RUNNER_JOBS"
  fi
  echo "  $((n++)). build: docker build -f $script_dir/$(dockerfile_for "$h") -t $(image_for "$h") $script_dir"
  if [ "$h" = orchestrator ]; then
    echo "  $((n++)). smoke test: docker run --rm --name $name_prefix-smoke --pull never --gpus device=$gpu_index $(image_for "$h") python -c \"$SMOKE_PY\"; must print $SMOKE_WANT, else exit 5 and rerun with --host gauntlet"
  fi
  echo "  $((n++)). repeat check 1, then score: mkdir -p $results_dir; docker run --rm --name $name_prefix-score --pull never ${args[*]}"
  echo "  $((n++)). on any exit (trap): docker rm -f each container started above"
}

preflight() {
  local h=$1
  if [ "$h" = orchestrator ]; then
    local free
    if ! free=$(nvidia-smi --query-gpu=memory.free --format=csv,noheader,nounits -i "$gpu_index" 2>&1); then
      echo "run.sh: cannot read free GPU memory: $free" >&2
      exit 3
    fi
    free=$(printf '%s' "$free" | head -n1 | tr -d '[:space:]')
    if ! [[ "$free" =~ ^[0-9]+$ ]]; then
      echo "run.sh: cannot read free GPU memory (nvidia-smi said '$free')" >&2
      exit 3
    fi
    if [ "$free" -lt "$MIN_FREE_MIB" ]; then
      echo "run.sh: only $free MiB free on GPU $gpu_index; need $MIN_FREE_MIB MiB. Not starting." >&2
      exit 3
    fi
    echo "run.sh: $free MiB free on GPU $gpu_index"
  else
    local jobs
    jobs=$(pgrep -c -x Runner.Worker 2>/dev/null || true)
    jobs=$(printf '%s' "$jobs" | head -n1 | tr -d '[:space:]')
    if ! [[ "$jobs" =~ ^[0-9]+$ ]]; then
      echo "run.sh: cannot count runner jobs (pgrep said '$jobs')" >&2
      exit 4
    fi
    if [ "$jobs" -gt "$MAX_RUNNER_JOBS" ]; then
      echo "run.sh: $jobs runner jobs active; the limit is $MAX_RUNNER_JOBS. Not starting." >&2
      exit 4
    fi
    echo "run.sh: $jobs runner jobs active"
  fi
}

smoke_test() {
  local out rc=0
  out=$(mktemp)
  run_container "$name_prefix-smoke" --gpus "device=$gpu_index" "$(image_for orchestrator)" \
    python -c "$SMOKE_PY" >"$out" 2>&1 || rc=$?
  local got
  got=$(tail -n1 "$out" | tr -d '\r')
  if [ "$rc" -ne 0 ] || [ "$got" != "$SMOKE_WANT" ]; then
    echo "run.sh: GPU smoke test failed (exit $rc); want '$SMOKE_WANT', got:" >&2
    sed 's/^/  /' "$out" >&2
    echo "run.sh: this GPU cannot run the image; use --host gauntlet instead." >&2
    rm -f "$out"
    exit 5
  fi
  rm -f "$out"
  echo "run.sh: GPU smoke test passed: $got"
}

# --- main ------------------------------------------------------------------------

if [ "$dry_run" = 1 ]; then
  if [ -n "$host" ]; then
    print_steps "$host"
  else
    print_steps orchestrator
    print_steps gauntlet
  fi
  exit 0
fi

trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

preflight "$host"
docker build -f "$script_dir/$(dockerfile_for "$host")" -t "$(image_for "$host")" "$script_dir"
if [ "$host" = orchestrator ]; then smoke_test; fi

# The build can take minutes; check the neighbours again before the long run.
preflight "$host"
# The results mount sits inside the read-only /work mount, so its mountpoint
# must already exist in the checkout even when GROUNDING_RESULTS_DIR is elsewhere.
mkdir -p "$results_dir" "$repo_root/benchmarks/grounding-v1/results"
mapfile -t run_args < <(scorer_run_args "$host")
run_container "$name_prefix-score" "${run_args[@]}" "${scorer_args[@]+"${scorer_args[@]}"}"
echo "run.sh: results in $results_dir"
