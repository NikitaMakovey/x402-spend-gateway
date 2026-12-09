#!/usr/bin/env bash
# make demo: the narrated money-invariants demo (I8), on a local stack.
#
#   scripts/demo.sh          build what is missing, start the stack, run the demo, tear down
#   scripts/demo.sh down     remove the stack (after DEMO_KEEP=1)
#
# The stack is deploy/e2e-batch/compose.yaml as compose project $DEMO_PROJECT
# (default x402-demo; give each clone or worktree its own, with its own ports):
# anvil (MockUSDC3009 + the official batch-settlement contracts), Postgres and
# the Rust hub (x402-batch-settlement-rs). The demo program (demo/) runs the
# gateway as a child process plus the exact sellers and facilitator.
#
# Offline: nothing below touches the network once these exist locally:
#   - the Go module cache for this module (go mod download);
#   - the images postgres:17.12 (by digest) and foundry (FOUNDRY_IMAGE);
#   - the hub image HUB_IMAGE (built once, see below).
# DEMO_OFFLINE=1 enforces it (GOPROXY=off, GOFLAGS=-mod=readonly,
# compose --pull never, no clone, no hub build): the run fails instead of
# downloading.
#
# The hub image (HUB_IMAGE) is built once and tagged with what it was built
# from: x402-hub:$(git describe --tags --always --dirty) of the checkout, so
# a checkout at another commit, or with local changes, gets its own image.
#   - from HUB_REPO_DIR if it is an x402-batch-settlement-rs checkout
#     (default: the sibling directory ../x402-batch-settlement-rs), or
#   - from a clone of https://github.com/NikitaMakovey/x402-batch-settlement-rs
#     at tag HUB_REF (default v0.0.2) into .cache/ (needs the network once;
#     the Rust build needs its base images and crates: ~3 min on an M1 Pro
#     with the base images present, plus the 1.5 GB rust image on first use).
# DEMO_REBUILD_HUB=1 rebuilds it (not with DEMO_OFFLINE).
#
# Environment (defaults): DEMO_PROJECT (x402-demo), DEMO_PG_PORT (55450), DEMO_ANVIL_PORT (8555),
# DEMO_HUB_PORT (8412), DEMO_HUB_ADMIN_PORT (8413), DEMO_GATEWAY_ADDR
# (127.0.0.1:18480), DEMO_OUT (demo/out), DEMO_VOUCHERS (1000), DEMO_PACE
# (0s; e.g. 1s for a recording), DEMO_KEEP (unset: tear down afterwards),
# FOUNDRY_IMAGE (the digest pin; if only the tag is loaded locally, the tag).
set -euo pipefail
cd "$(dirname "$0")/.."

HUB_REF=${HUB_REF:-v0.0.2}
HUB_REPO_URL=${HUB_REPO_URL:-https://github.com/NikitaMakovey/x402-batch-settlement-rs}
HUB_REPO_DIR=${HUB_REPO_DIR:-$(cd .. && pwd)/x402-batch-settlement-rs}
PROJECT=${DEMO_PROJECT:-x402-demo}
# The hub source: the checkout, else the clone (made below when missing).
HUB_SRC=$HUB_REPO_DIR
[ -f "$HUB_SRC/crates/x402-batch-settlement-hub/Dockerfile" ] || HUB_SRC=.cache/x402-batch-settlement-rs
if [ -z "${HUB_IMAGE:-}" ]; then
  if [ -f "$HUB_SRC/crates/x402-batch-settlement-hub/Dockerfile" ]; then
    HUB_IMAGE=x402-hub:$(git -C "$HUB_SRC" describe --tags --always --dirty 2>/dev/null || echo "$HUB_REF")
  else
    HUB_IMAGE=x402-hub:$HUB_REF
  fi
fi
FOUNDRY_PIN=ghcr.io/foundry-rs/foundry:v1.10.1@sha256:477ed6a2574fcec250633915433201994a92dc7476697cda02adf684d9b42092
FOUNDRY_TAG=ghcr.io/foundry-rs/foundry:v1.10.1
PG_PORT=${DEMO_PG_PORT:-55450}
ANVIL_PORT=${DEMO_ANVIL_PORT:-8555}
HUB_PORT=${DEMO_HUB_PORT:-8412}
HUB_ADMIN_PORT=${DEMO_HUB_ADMIN_PORT:-8413}
ADMIN_TOKEN=demo-admin-token
OUT=${DEMO_OUT:-demo/out}

note() { printf '\033[2m[demo.sh] %s\033[0m\n' "$*" >&2; }

compose() {
  HUB_IMAGE=$HUB_IMAGE FOUNDRY_IMAGE=${FOUNDRY_IMAGE:-$FOUNDRY_PIN} HUB_REPO_DIR=$HUB_REPO_DIR \
    E2E_BATCH_PG_PORT=$PG_PORT E2E_BATCH_ANVIL_PORT=$ANVIL_PORT E2E_BATCH_HUB_PORT=$HUB_PORT \
    E2E_BATCH_HUB_ADMIN_PORT=$HUB_ADMIN_PORT E2E_BATCH_HUB_ADMIN_TOKEN=$ADMIN_TOKEN \
    E2E_BATCH_HUB_FACILITATOR_TOKEN=demo-facilitator-token \
    docker compose -p "$PROJECT" -f deploy/e2e-batch/compose.yaml "$@"
}

if [ "${1:-}" = down ]; then
  compose down -v
  exit 0
fi

command -v docker >/dev/null || { echo "docker is required" >&2; exit 1; }
command -v go >/dev/null || { echo "go is required" >&2; exit 1; }
offline=${DEMO_OFFLINE:-}
if [ -n "$offline" ]; then
  export GOPROXY=off GOFLAGS=-mod=readonly
  note "DEMO_OFFLINE=1: no downloads (GOPROXY=off, compose --pull never, no clone, no hub build)"
fi
t0=$(date +%s)

# 0. The demo program first: a build failure leaves nothing running.
mkdir -p bin "$OUT"
go build -o bin/demo ./demo

# 1. Foundry image: the digest pin, or the same tag loaded without its repo digest.
if [ -z "${FOUNDRY_IMAGE:-}" ] && ! docker image inspect "$FOUNDRY_PIN" >/dev/null 2>&1 \
  && docker image inspect "$FOUNDRY_TAG" >/dev/null 2>&1; then
  FOUNDRY_IMAGE=$FOUNDRY_TAG
  note "foundry: the digest-pinned image is not present, using the local $FOUNDRY_TAG"
fi

# 2. Hub image, built once (the Rust build fetches base images and crates).
if [ -n "${DEMO_REBUILD_HUB:-}" ] || ! docker image inspect "$HUB_IMAGE" >/dev/null 2>&1; then
  if [ -n "$offline" ]; then
    echo "hub image $HUB_IMAGE is missing (or DEMO_REBUILD_HUB is set) and building it needs the network;" \
      "run once without DEMO_OFFLINE, or set HUB_IMAGE to an image that is present" >&2
    exit 1
  fi
  src=$HUB_SRC
  if [ ! -f "$src/crates/x402-batch-settlement-hub/Dockerfile" ]; then
    note "cloning $HUB_REPO_URL at $HUB_REF into $src"
    mkdir -p .cache
    git clone --quiet --depth 1 --branch "$HUB_REF" "$HUB_REPO_URL" "$src"
  fi
  note "building $HUB_IMAGE from $src"
  docker build -q -t "$HUB_IMAGE" -f "$src/crates/x402-batch-settlement-hub/Dockerfile" "$src" >/dev/null
fi

# 3. Stack (fresh every run: chain, Postgres and hub state start empty).
# From here on, whatever happens (a failure, Ctrl-C), the stack is removed
# unless DEMO_KEEP is set.
cleanup() {
  status=$?
  trap - EXIT INT TERM
  if [ "$status" -ne 0 ]; then
    compose logs --no-color hub > "$OUT/hub.log" 2>&1 || true
    note "failed: logs in $OUT/gateway.log and $OUT/hub.log"
  fi
  if [ -z "${DEMO_KEEP:-}" ]; then
    compose down -v >/dev/null 2>&1 || true
  else
    note "DEMO_KEEP: stack left up (make demo-down removes it)"
  fi
  note "total $(( $(date +%s) - t0 ))s"
  exit "$status"
}
trap cleanup EXIT
trap 'exit 130' INT TERM
note "starting the stack (compose project $PROJECT: anvil :$ANVIL_PORT, Postgres :$PG_PORT, hub :$HUB_PORT/:$HUB_ADMIN_PORT, image $HUB_IMAGE)"
compose down -v >/dev/null 2>&1 || true
pull=missing
[ -z "$offline" ] || pull=never
if ! compose up -d --no-build --pull "$pull" --wait >"$OUT/compose.log" 2>&1; then
  cat "$OUT/compose.log" >&2
  compose logs --no-color >&2 || true
  exit 1
fi

# 4. The demo program.
note "demo built and stack up in $(( $(date +%s) - t0 ))s"
status=0
DEMO_RPC_URL=http://127.0.0.1:$ANVIL_PORT \
  DEMO_DATABASE_URL="postgres://spendgate:spendgate@127.0.0.1:$PG_PORT/spendgate?sslmode=disable" \
  DEMO_HUB_URL=http://127.0.0.1:$HUB_PORT DEMO_HUB_ADMIN_URL=http://127.0.0.1:$HUB_ADMIN_PORT \
  DEMO_HUB_ADMIN_TOKEN=$ADMIN_TOKEN DEMO_OUT=$OUT bin/demo || status=$?
exit "$status"
