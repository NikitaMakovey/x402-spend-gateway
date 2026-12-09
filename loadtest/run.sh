#!/usr/bin/env bash
# Runs the gateway load test (k6) or the ledger benchmark against a
# throwaway Postgres in docker. Used by `make load` and `make bench-ledger`.
#
#   loadtest/run.sh load      k6: for each scenario (many, one) and each
#                             LOAD_VUS value: a fresh gateway, an unmeasured
#                             warm-up, then the measured run
#   loadtest/run.sh ledger    ledgerbench: -mode cycle and -mode fund on fresh
#                             wallets, then -mode cycle on one wallet with
#                             BENCH_HISTORY earlier deposits
#
# Environment (defaults):
#   LOAD_PG_PORT (55440)       Postgres port; the compose project is
#                              spendgate-load-<port>, so runs on other ports
#                              never share (or remove) each other's database
#   LOAD_VUS ("32")            virtual users; a list ("8 16 32 64") sweeps
#   LOAD_DURATION (60s), LOAD_WARMUP (10s), LOAD_POOL (32, pool_max_conns)
#   LOAD_AGENTS                agents per gateway (default: the largest
#                              LOAD_VUS when `many` runs, so each VU has its
#                              own agent; else 1)
#   LOAD_HISTORY (0)           earlier deposits per agent wallet (loadenv -history)
#   LOAD_SCENARIOS ("many one"), LOAD_GATEWAY_ADDR (127.0.0.1:18080),
#   LOAD_ADMIN_ADDR (127.0.0.1:18081), LOAD_KEEP=1 keeps the Postgres container
#   BENCH_WORKERS (16), BENCH_WALLETS (16), BENCH_DURATION (20s),
#   BENCH_PREFILL (0, history per wallet in the cycle/fund runs),
#   BENCH_HISTORY ("0 20000 100000 300000"; empty skips),
#   BENCH_HISTORY_DURATION (10s)
#   K6_IMAGE overrides the digest-pinned k6 image; K6_NATIVE=1 uses a k6
#   binary on PATH instead of docker. On Linux the k6 container uses the
#   host network (the gateway listens on loopback); with Docker Desktop it
#   reaches the host through host.docker.internal, shares the VM's CPUs with
#   Postgres and adds a host<->VM hop to every measured latency.
#   OTEL_* variables are passed to the gateway (make obs-up, then
#   OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:4318).
set -euo pipefail
cd "$(dirname "$0")/.."

mode=${1:-load}
PG_PORT=${LOAD_PG_PORT:-55440}
PROJECT=spendgate-load-$PG_PORT
POOL=${LOAD_POOL:-32}
VUS_LIST=${LOAD_VUS:-32}
SCENARIOS=${LOAD_SCENARIOS:-many one}
DURATION=${LOAD_DURATION:-60s}
WARMUP=${LOAD_WARMUP:-10s}
HISTORY=${LOAD_HISTORY:-0}
max_vus=0
for v in $VUS_LIST; do [ "$v" -gt "$max_vus" ] && max_vus=$v; done
case " $SCENARIOS " in *" many "*) default_agents=$max_vus ;; *) default_agents=1 ;; esac
AGENTS=${LOAD_AGENTS:-$default_agents}
DB="postgres://spendgate:spendgate@127.0.0.1:${PG_PORT}/spendgate?sslmode=disable&pool_max_conns=${POOL}"
GW_ADDR=${LOAD_GATEWAY_ADDR:-127.0.0.1:18080}
ADMIN_ADDR=${LOAD_ADMIN_ADDR:-127.0.0.1:18081}
K6_IMAGE=${K6_IMAGE:-grafana/k6:2.4.0@sha256:3d8e5c7f1d53ec59408c2ffbd9943602a0985ffcbd4a2430ec00f3ffca89796e}
OUT=loadtest/out
mkdir -p "$OUT" bin
compose() { LOAD_PG_PORT=$PG_PORT docker compose -p "$PROJECT" -f loadtest/compose.yaml "$@"; }
psql_q() { compose exec -T postgres psql -U spendgate -d spendgate -tAc "$1"; }

cleanup() {
  if [ -n "${sampler_pid:-}" ]; then kill "$sampler_pid" 2>/dev/null || true; fi
  if [ -n "${loadenv_pid:-}" ]; then kill "$loadenv_pid" 2>/dev/null || true; wait "$loadenv_pid" 2>/dev/null || true; fi
  if [ -z "${LOAD_KEEP:-}" ]; then compose down -v >/dev/null 2>&1 || true; fi
}
trap cleanup EXIT

echo "== Postgres (docker, port $PG_PORT, project $PROJECT)"
compose up -d --wait

hardware() {
  if command -v sysctl >/dev/null 2>&1 && sysctl -n machdep.cpu.brand_string >/dev/null 2>&1; then
    echo "host: $(sysctl -n machdep.cpu.brand_string), $(sysctl -n hw.ncpu) cores ($(sysctl -n hw.perflevel0.physicalcpu 2>/dev/null || echo ?) performance + $(sysctl -n hw.perflevel1.physicalcpu 2>/dev/null || echo ?) efficiency), $(( $(sysctl -n hw.memsize) / 1073741824 )) GiB RAM, $(sw_vers -productName) $(sw_vers -productVersion)"
  else
    echo "host: $(grep -m1 'model name' /proc/cpuinfo | cut -d: -f2 | xargs), $(nproc) cores, $(awk '/MemTotal/ {printf "%d GiB", $2/1048576}' /proc/meminfo) RAM, $(uname -sr)"
  fi
  echo "docker: $(docker info --format '{{.OperatingSystem}}, {{.NCPU}} CPUs, {{.MemTotal}} bytes')"
  echo "postgres: $(psql_q 'SHOW server_version'), data on tmpfs (no disk fsync cost)"
}

# cpu_seconds PID: user+system CPU time of a process ("[[dd-]hh:]mm:ss[.cc]").
cpu_seconds() { ps -o time= -p "$1" | awk -F: '{ s = 0; for (i = 1; i <= NF; i++) { sub(/^.*-/, "", $i); s = s * 60 + $i }; printf "%.2f", s }'; }
# pg_cpu_seconds: CPU time of the Postgres container (cgroup v2 cpu.stat).
pg_cpu_seconds() { compose exec -T postgres sh -c 'cat /sys/fs/cgroup/cpu.stat 2>/dev/null' | awk '/^usage_usec/ { printf "%.2f", $2 / 1e6 }'; }

if [ "$mode" = ledger ]; then
  go build -o bin/ledgerbench ./loadtest/ledgerbench
  hardware | tee "$OUT/ledger.txt"
  bench() {
    DATABASE_URL="postgres://spendgate:spendgate@127.0.0.1:${PG_PORT}/spendgate?sslmode=disable&pool_max_conns=$(( ${BENCH_WORKERS:-16} + 4 ))" \
      bin/ledgerbench -workers "${BENCH_WORKERS:-16}" "$@" | tee -a "$OUT/ledger.txt"
  }
  for m in cycle fund; do
    echo "== ledgerbench -mode $m, ${BENCH_WALLETS:-16} wallets, prefill ${BENCH_PREFILL:-0}"
    bench -mode "$m" -wallets "${BENCH_WALLETS:-16}" -duration "${BENCH_DURATION:-20s}" -prefill "${BENCH_PREFILL:-0}"
  done
  for h in ${BENCH_HISTORY-0 20000 100000 300000}; do
    echo "== ledgerbench -mode cycle, one wallet with $h earlier deposits"
    bench -mode cycle -wallets 1 -duration "${BENCH_HISTORY_DURATION:-10s}" -prefill "$h"
  done
  exit 0
fi

go build -o bin/loadenv ./loadtest/loadenv
k6run() { # tag scenario vus duration [warmup]
  local tag=$1 envs=(-e "SCENARIO=$2" -e "VUS=$3" -e "DURATION=$4")
  if [ -n "${5:-}" ]; then envs+=(-e WARMUP=1); fi
  if [ -n "${K6_NATIVE:-}" ]; then
    (cd loadtest/k6 && k6 run --summary-export "../out/k6-$tag.json" "${envs[@]}" -e ENV_FILE=../out/env.json fetch.js)
  elif [ "$(uname -s)" = Linux ]; then
    # host-gateway is the docker bridge on Linux, which cannot reach a
    # listener on the host's loopback: use the host network instead.
    docker run --rm --network host --user "$(id -u):$(id -g)" -v "$PWD/loadtest:/loadtest" -w /loadtest/k6 \
      -e "GATEWAY_URL=http://$GW_ADDR" "$K6_IMAGE" \
      run --summary-export "/loadtest/out/k6-$tag.json" "${envs[@]}" -e ENV_FILE=/loadtest/out/env.json fetch.js
  else
    docker run --rm --add-host=host.docker.internal:host-gateway -v "$PWD/loadtest:/loadtest" -w /loadtest/k6 \
      -e "GATEWAY_URL=http://host.docker.internal:${GW_ADDR##*:}" "$K6_IMAGE" \
      run --summary-export "/loadtest/out/k6-$tag.json" "${envs[@]}" -e ENV_FILE=/loadtest/out/env.json fetch.js
  fi
}

hardware | tee "$OUT/load.txt"
for scenario in $SCENARIOS; do
  for vus in $VUS_LIST; do
    tag="$scenario-vus$vus"
    if [ "$scenario" = one ]; then who="1 agent ($AGENTS registered)"; else who="$vus agents (one per VU; $AGENTS registered)"; fi
    echo "== $tag: fresh gateway, $who, history $HISTORY, closed loop with $vus VUs, warm-up $WARMUP, measured $DURATION"
    rm -f "$OUT/env.json"
    DATABASE_URL="$DB" LOAD_GATEWAY_ADDR="$GW_ADDR" LOAD_ADMIN_ADDR="$ADMIN_ADDR" \
      bin/loadenv -agents "$AGENTS" -history "$HISTORY" -out "$OUT/env.json" -log "$OUT/gateway-$tag.log" &
    loadenv_pid=$!
    for _ in $(seq 1 1200); do [ -f "$OUT/env.json" ] && break; kill -0 "$loadenv_pid" || exit 1; sleep 0.5; done
    [ -f "$OUT/env.json" ] || { echo "loadenv did not start" >&2; exit 1; }
    k6run "$tag-warmup" "$scenario" "$vus" "$WARMUP" warmup > "$OUT/k6-$tag-warmup.txt"
    # Idle backends flush their pg_stat counters within 10 s (PGSTAT_IDLE_INTERVAL).
    sleep 11
    tx0=$(psql_q "SELECT xact_commit FROM pg_stat_database WHERE datname = 'spendgate'")
    gw_cpu0=$(cpu_seconds "$loadenv_pid"); pg_cpu0=$(pg_cpu_seconds); t0=$(date +%s)
    k6run "$tag" "$scenario" "$vus" "$DURATION" | tee "$OUT/k6-$tag.txt"
    t1=$(date +%s); gw_cpu1=$(cpu_seconds "$loadenv_pid"); pg_cpu1=$(pg_cpu_seconds)
    sleep 11
    tx1=$(psql_q "SELECT xact_commit FROM pg_stat_database WHERE datname = 'spendgate'")
    curl -fsS "http://$ADMIN_ADDR/metrics" | grep -E '^spendgate_(intents|payments_total|fetch_outcomes_total|ledger_transactions_total)' \
      > "$OUT/metrics-$tag.txt" || true
    kill "$loadenv_pid"; wait "$loadenv_pid" || true; loadenv_pid=
    reqs=$(grep -E '^ +http_reqs\.' "$OUT/k6-$tag.txt" | awk '{print $2}')
    {
      echo "-- $scenario, $vus VUs closed loop, $who, history $HISTORY (mock facilitator; after a $WARMUP warm-up)"
      grep -E '^ +(http_req_duration|http_reqs|http_req_failed)\.' "$OUT/k6-$tag.txt" | sed 's/^ *//'
      if [ -n "$reqs" ] && [ "$reqs" -gt 0 ]; then
        echo "postgres xact_commit: $(( tx1 - tx0 )) ($(awk -v t=$(( tx1 - tx0 )) -v r="$reqs" 'BEGIN {printf "%.1f", t / r}') per paid request; read-only transactions included)"
      fi
      awk -v g0="$gw_cpu0" -v g1="$gw_cpu1" -v p0="${pg_cpu0:-0}" -v p1="${pg_cpu1:-0}" -v w=$(( t1 - t0 )) 'BEGIN {
        printf "cpu over %d s (k6 start-up included): loadenv process (gateway + demo seller + mock facilitator) %.2f cores", w, (g1 - g0) / w
        if (p1 > 0) printf ", postgres container %.2f cores", (p1 - p0) / w
        printf "\n" }'
    } | tee -a "$OUT/load.txt"
  done
done
echo "== results: $OUT/load.txt"
cat "$OUT/load.txt"
