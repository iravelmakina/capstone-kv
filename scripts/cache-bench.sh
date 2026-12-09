#!/usr/bin/env bash
# Bonus 3, tasks 6.2-6.3: measures the coordinator's read cache on the local cluster
# (docs/bonus3/benchmark.md, "Method"). The coordinator is limited to one CPU
# (docker-compose.cache-bench.yml) and restarted with each cache setting; kvbench (go-ycsb)
# runs on this machine; the numbers come from kvbench, Prometheus and Loki.
#
#   bash scripts/cache-bench.sh [all|setup|main|sweeps|bracket|big|coldstart|transfer|gc|extra|coalesce|procs|procsgc]...
#   SECS=60 WARM=10 REPS=2 bash scripts/cache-bench.sh sweeps gc   # shorter runs
#
# Writes bench-results/bonus3-<commit>/<time>/: one kvbench output per run, results.tsv
# (one row per run) and, for coldstart and transfer, 10-second series. Local only: no
# AWS calls. Takes about two hours for "all". The ops key is read from secrets/ops.key
# into a private properties file, never onto a command line.
set -uo pipefail
cd "$(dirname "$0")/.."
SECS=${SECS:-120}       # one run
WARM=${WARM:-20}        # unrecorded warm-up after each coordinator restart
THREADS=${THREADS:-64}
REPS=${REPS:-3}
PROM=http://localhost:9090
LOKI=http://localhost:3000/api/datasources/proxy/uid/loki
BASE=http://localhost:8080

V=$(git describe --always --dirty --abbrev=12)  # "-dirty": scripts or kvbench not yet committed
OUT=bench-results/bonus3-$V/$(date -u +%Y%m%dT%H%M%SZ)
mkdir -p "$OUT"
TMP=$(mktemp -d); trap 'rm -rf "$TMP"' EXIT
(umask 077; printf 'kv.apikey=%s\n' "$(cat secrets/ops.key)" > "$TMP/key.properties"
 printf 'header = "Authorization: Bearer %s"\n' "$(cat secrets/ops.key)" > "$TMP/curlrc")
KB=$TMP/kvbench
(cd bench && go build -o "$KB" .) || { echo "build kvbench failed"; exit 1; }
echo "commit $V, output $OUT"
printf 'run\tcache_mb\tttl\tops\tread_p50_ms\tread_p99_ms\tcoord_cores\tcpu_s_per_1k_reads\thit_ratio\tmiss_per_s\tbypass_per_s\treplica_reads_per_s\tskipped_per_s\thit_p99_ms\tmiss_p99_ms\tcoalesced_share\n' > "$OUT/results.tsv"

# --- the coordinator ---------------------------------------------------------------------

COMPOSE=(docker compose -f docker-compose.yml -f docker-compose.cache-bench.yml)
MB=0 TTL=30s
coord() { # MB TTL [bracket]: recreate the coordinator (and Alloy) with these settings.
  # Loki is recreated too: it grows by ~1 GB an hour at this log rate, and in the Docker
  # VM (7.6 GB, nine replicas) that ended in out-of-memory kills and 10-second stalls
  MB=$1 TTL=$2
  local files=("${COMPOSE[@]}")
  [ "${3:-}" = bracket ] && files+=(-f docker-compose.cache-bracket.yml)
  KV_CACHE_MB=$MB KV_CACHE_TTL=$TTL GOGC=${GOGC:-100} GOMAXPROCS=${GOMAXPROCS:-0} "${files[@]}" up -d --force-recreate coordinator alloy loki > "$TMP/up.log" 2>&1 \
    || { cat "$TMP/up.log"; exit 1; }
  for _ in $(seq 120); do
    [ "$(curl -s -o /dev/null -w '%{http_code}' "$BASE/health/ready")" = 200 ] && break
    sleep 1
  done
  sleep 5
  echo "  coordinator: cache ${MB} MB, TTL $TTL ${3:-} GOGC ${GOGC:-100} GOMAXPROCS ${GOMAXPROCS:-default}"
}

# --- measurements --------------------------------------------------------------------------

q() { # PromQL at time $2 -> one number (empty if no data)
  curl -sG "$PROM/api/v1/query" --data-urlencode "query=$1" --data-urlencode "time=$2" |
    python3 -c 'import json,sys; r=json.load(sys.stdin)["data"]["result"]; print(round(float(r[0]["value"][1]),4) if r else "")'
}
lq() { # LogQL at time $2 -> one number
  curl -sG "$LOKI/loki/api/v1/query" --data-urlencode "query=$1" --data-urlencode "time=$2" |
    python3 -c 'import json,sys; r=json.load(sys.stdin).get("data",{}).get("result",[]); print(round(float(r[0]["value"][1]),2) if r else "")'
}
ycsb() { # kvbench output, op, field -> value (ms for latency fields)
  python3 - "$1" "$2" "$3" <<'EOF'
import re,sys
f,op,field=sys.argv[1:]
last=None
for l in open(f):  # go-ycsb prints running totals; the last line is the summary
    if l.startswith(op+" ") and "Takes(s)" in l:
        last=l
if last:
    m=dict(re.findall(r"([\w.]+(?:\(\w+\))?): ([\d.]+)",last))
    v=float(m[field])
    print(round(v/1000,2) if field.endswith("(us)") else v)
EOF
}

# kvrun SECONDS OUTFILE kvbench-args...: kvbench stops on SIGINT and prints its summary
# (bench/main.go), as scripts/m5-bench.sh uses it; macOS has no `timeout`.
kvrun() {
  local secs=$1 f=$2; shift 2
  "$KB" run -P bench/workloads/common -P "$TMP/key.properties" "$@" -p "threadcount=$THREADS" \
    -p operationcount=100000000 -p "kv.url=$BASE" > "$f" 2>&1 &
  local pid=$!
  sleep "$secs"
  kill -INT $pid 2>/dev/null
  wait $pid
}

bench() { # name, kvbench args...: one run of SECS seconds, then a row in results.tsv
  local name=$1; shift
  local f=$OUT/$name.txt
  kvrun "$SECS" "$f" "$@"
  local t=$(($(date +%s) - 3))
  sleep 8 # one more scrape
  local w=$((SECS * 3 / 4))s c='job="coordinator"'
  local ops cores reads
  ops=$(ycsb "$f" TOTAL OPS)
  cores=$(q "rate(process_cpu_seconds_total{$c}[$w])" $t)
  reads=$(q "sum(rate(kv_requests_total{op=~\"read|exists\"}[$w]))" $t)
  local per1k=""
  [ -n "$cores" ] && [ -n "$reads" ] && per1k=$(python3 -c "print(round($cores/$reads*1000,4) if $reads else '')")
  local sel='{container="capstone-kv-coordinator-1"} | json | op="read"'
  # A miss that waited for another read of its key (coalesced) logs no replica calls.
  local leaders waiters share=""
  leaders=$(lq "sum(count_over_time($sel | cache=\"miss\" | replicas!=\"\" [$w]))" $t)
  waiters=$(lq "sum(count_over_time($sel | cache=\"miss\" | replicas=\"\" [$w]))" $t)
  [ -n "$leaders" ] && share=$(python3 -c "print(round(${waiters:-0}/($leaders+${waiters:-0}),4))")
  printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n' "$name" "$MB" "$TTL" "$ops" \
    "$(ycsb "$f" READ '50th(us)')" "$(ycsb "$f" READ '99th(us)')" "$cores" "$per1k" \
    "$(q "sum(rate(kv_cache_requests_total{result=\"hit\"}[$w])) / sum(rate(kv_cache_requests_total[$w]))" $t)" \
    "$(q "sum(rate(kv_cache_requests_total{result=\"miss\"}[$w]))" $t)" \
    "$(q "sum(rate(kv_cache_requests_total{result=\"bypass\"}[$w]))" $t)" \
    "$(q "sum(rate(kv_replica_reads_total[$w]))" $t)" \
    "$(q "sum(rate(kv_cache_fills_skipped_total[$w]))" $t)" \
    "$(lq "max(quantile_over_time(0.99, $sel | cache=\"hit\" | unwrap duration_ms [$w]))" $t)" \
    "$(lq "max(quantile_over_time(0.99, $sel | cache!=\"hit\" | unwrap duration_ms [$w]))" $t)" \
    "$share" | tee -a "$OUT/results.tsv"
}

warm() { kvrun "$WARM" /dev/null -P bench/workloads/workloadb; }

series() { # name, from, to: hit ratio and reads/s per 10 s from Prometheus
  for qq in 'sum(rate(kv_cache_requests_total{result="hit"}[10s])) / sum(rate(kv_cache_requests_total[10s]))' \
            'sum(rate(kv_requests_total{op="read"}[10s]))'; do
    curl -sG "$PROM/api/v1/query_range" --data-urlencode "query=$qq" --data-urlencode "start=$2" \
      --data-urlencode "end=$3" --data-urlencode step=10 |
      python3 -c 'import json,sys; r=json.load(sys.stdin)["data"]["result"]; print("\n".join(f"{int(float(t))-int(sys.argv[1])}\t{float(v):.3f}" for t,v in (r[0]["values"] if r else [])))' "$2"
    echo
  done > "$OUT/$1-series.tsv"
}

B=(-P bench/workloads/workloadb)

# --- the plan ------------------------------------------------------------------------------

gc() { # the GC control: the cache off with GOGC raised so the heap (and so the GC rate)
  # matches the 64 MB cache's (about 110 MB against about 7 MB); separates what the cache
  # saves in replica calls from what its large heap saves in collections
  for rep in $(seq "$REPS"); do
    GOGC=100 coord 0 30s; warm
    bench "gc-B-100-r$rep" "${B[@]}"
    GOGC=1600 coord 0 30s; warm
    bench "gc-C-1600-r$rep" -P bench/workloads/workloadc
    bench "gc-B-1600-r$rep" "${B[@]}"
    bench "gc-A-1600-r$rep" -P bench/workloads/workloada
    bench "gc-Bu-1600-r$rep" "${B[@]}" -p requestdistribution=uniform
  done
}

procs() { # the GOMAXPROCS control: Go 1.24 sets GOMAXPROCS to the CPUs it sees (12), not
  # to the 1-CPU limit, so the main runs' coordinator schedules 12 Ps on one CPU's quota;
  # here it gets 1, as on a 1-CPU machine. B twice and C once, off and on
  for rep in 1 2; do
    GOMAXPROCS=1 coord 0 30s; warm
    bench "procs-B-0-r$rep" "${B[@]}"
    [ $rep = 1 ] && bench "procs-C-0-r$rep" -P bench/workloads/workloadc
    GOMAXPROCS=1 coord 64 30s; warm
    bench "procs-B-64-r$rep" "${B[@]}"
    [ $rep = 1 ] && bench "procs-C-64-r$rep" -P bench/workloads/workloadc
  done
}

procsgc() { # the GC control again, with GOMAXPROCS=1: the cache off, GOGC=1600, B twice
  GOMAXPROCS=1 GOGC=1600 coord 0 30s; warm
  bench "procs-gc-B-1600-r1" "${B[@]}"
  bench "procs-gc-B-1600-r2" "${B[@]}"
}

coalesce() { # the share of misses that waited for another read of their key (ADR-0051
  # decision 4), with the fixed kvbench; Loki keeps no data across a recreate, so it is
  # measured at the end of each run (column coalesced_share)
  coord 64 30s; warm
  bench "co-C-64" -P bench/workloads/workloadc
  bench "co-B-64" "${B[@]}"
  bench "co-D-64" -P bench/workloads/workloadd
  coord 8 30s; warm
  bench "co-Bu-8" "${B[@]}" -p requestdistribution=uniform
}

extra() { # one more run of C and B, off and on: r4 replaces a run the Docker VM's
  # out-of-memory stalls spoiled (docs/bonus3/benchmark.md, "Method")
  for mb in 0 64; do
    coord $mb 30s; warm
    bench "C-$mb-r4" -P bench/workloads/workloadc
    bench "B-$mb-r4" "${B[@]}"
  done
}

setup() {
  echo "== build the image with this commit and recreate the cluster"
  KV_CACHE_MB=0 "${COMPOSE[@]}" --profile shard3 up -d --build > "$TMP/up.log" 2>&1 || { tail -20 "$TMP/up.log"; exit 1; }
  coord 0 30s
  echo "== load usertable (100,000 records of ~1 KB)"
  "$KB" load -P bench/workloads/common -P "$TMP/key.properties" -P bench/workloads/workloada \
    -p threadcount=64 -p "kv.url=$BASE" > "$OUT/load.txt" 2>&1
  grep -E '^TOTAL' "$OUT/load.txt" | tail -1
}

main() { # C, B, A, D with the cache off and on (64 MB), REPS times, alternating
  for rep in $(seq "$REPS"); do
    for mb in 0 64; do
      coord $mb 30s; warm
      bench "C-$mb-r$rep" -P bench/workloads/workloadc
      bench "B-$mb-r$rep" "${B[@]}"
      bench "A-$mb-r$rep" -P bench/workloads/workloada
      bench "D-$mb-r$rep" -P bench/workloads/workloadd
    done
  done
}

sweeps() { # cache size (zipfian and uniform B) and TTL (B)
  coord 0 30s; warm
  bench "Bu-0" "${B[@]}" -p requestdistribution=uniform
  for mb in 4 8 16 64; do
    coord $mb 30s; warm
    bench "B-size$mb" "${B[@]}"
    bench "Bu-size$mb" "${B[@]}" -p requestdistribution=uniform
  done
  for ttl in 1s 5s 30s; do
    coord 64 $ttl; warm
    bench "B-ttl$ttl" "${B[@]}"
  done
}

bracket() { # coordinator and Alloy on one CPU, B, off and on, REPS times
  for rep in $(seq "$REPS"); do
    for mb in 0 64; do
      coord $mb 30s bracket; warm
      bench "B-bracket-$mb-r$rep" "${B[@]}"
    done
  done
  coord 0 30s
}

big() { # items of ~60 KB, 2,000 of them (~120 MB), cache 16 MB
  local BIG=(-p table=bigtable -p recordcount=2000 -p fieldcount=1 -p fieldlength=60000)
  coord 0 30s
  "$KB" load -P bench/workloads/common -P "$TMP/key.properties" -P bench/workloads/workloadb "${BIG[@]}" \
    -p threadcount=32 -p "kv.url=$BASE" > "$OUT/load-big.txt" 2>&1
  bench "Bbig-0" "${B[@]}" "${BIG[@]}"
  coord 16 30s
  bench "Bbig-16" "${B[@]}" "${BIG[@]}"
}

coldstart() { # B right after a restart, hit ratio and throughput per 10 s
  coord 64 30s
  local from; from=$(date +%s)
  bench "B-coldstart" "${B[@]}"
  series B-coldstart "$from" "$(date +%s)"
}

transfer() { # B with the cache warm, a planned leader transfer of shard-1 halfway
  coord 64 30s; warm
  local from; from=$(date +%s)
  (sleep $((SECS / 2))
   local leader to
   leader=$(curl -s localhost:8090/internal/v1/shards | python3 -c 'import json,sys; print([s["leader"] for s in json.load(sys.stdin) if s["id"]=="shard-1"][0])')
   to=$([ "$leader" = 1a ] && echo 1b || echo 1a)
   echo "  transfer shard-1: $leader -> $to at $(($(date +%s) - from)) s: $(curl -s -K "$TMP/curlrc" -o /dev/null -w '%{http_code}' \
     -X POST -H 'Content-Type: application/json' --data "{\"to\":\"$to\"}" "$BASE/v1/admin/shards/shard-1/leader")") &
  bench "B-transfer" "${B[@]}"
  wait
  series B-transfer "$from" "$(date +%s)"
}

# One or more modes, run in order into one output directory.
for WHAT in "${@:-all}"; do
  case $WHAT in
    all) setup; main; sweeps; bracket; big; coldstart; transfer ;;
    setup) setup ;;
    main|sweeps|bracket|big|coldstart|transfer|gc|extra|coalesce|procs|procsgc) coord 0 30s; $WHAT ;;
    *) echo "usage: $0 [all|setup|main|sweeps|bracket|big|coldstart|transfer|gc|extra|coalesce|procs|procsgc]..."; exit 1 ;;
  esac
done
coord 0 30s
echo "done: $OUT/results.tsv"
