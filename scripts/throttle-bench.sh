#!/usr/bin/env bash
# Bonus 1, group 7: the throttling runs L0-L6 on the local cluster (design.md, "How it is
# demonstrated and measured"). kvbench (go-ycsb) runs on this machine against the
# coordinator on :8080; rates and 429 shares come from Prometheus, latencies from kvbench.
#
#   bash scripts/throttle-bench.sh calibrate                 # L0
#   FLOOD_THREADS=64 bash scripts/throttle-bench.sh l2 l5    # L2, then L5
#   bash scripts/throttle-bench.sh l3 l3b l4                 # the horizontal client
#   bash scripts/throttle-bench.sh l6                        # the limiter's cost
#
# Writes bench-results/bonus1-<commit>/<time>/: one kvbench output per process, results.tsv
# (one row per run), and 5-second series for L4 and L5. Changes quotas only through the
# keys file, in place (cp, not mv: the coordinator's single-file mount), and puts them back.
# Key values go into private properties files, never onto a command line; kvbench prints
# its properties, so the kv.apikey line is removed from every output. Local only.
set -uo pipefail
cd "$(dirname "$0")/.."
SECS=${SECS:-180}   # one L3/L3b run
PROM=http://localhost:9090
BASE=http://localhost:8080
KEYS=secrets/api-keys.json

V=$(git describe --always --dirty --abbrev=12)
OUT=bench-results/bonus1-$V/$(date -u +%Y%m%dT%H%M%SZ)
mkdir -p "$OUT"
TMP=$(mktemp -d)
PIDS=()
trap 'kill -INT ${PIDS[@]+"${PIDS[@]}"} 2>/dev/null; rm -rf "$TMP"' EXIT  # bash 3.2: empty array
for k in ops tenant-a tenant-b; do
  (umask 077; printf 'kv.apikey=%s\n' "$(cat "secrets/$k.key")" > "$TMP/$k.properties")
done
KB=${KVBENCH:-$TMP/kvbench}   # KVBENCH: a kvbench already built, to reuse
[ -x "$KB" ] || (cd bench && go build -o "$KB" .) || { echo "build kvbench failed"; exit 1; }
echo "commit $V, output $OUT"
# The disk can also fill during a run, not only between runs: macOS adds 1 GB swap files under
# memory pressure, on the same disk (an L6 attempt went from 4.3 GB free to none in 10
# minutes on 2026-12-09). Every 5 s: under 2 GB free, stop the kvbench processes and the script.
MAIN=$$
( while sleep 5; do
    kill -0 "$MAIN" 2>/dev/null || exit 0
    [ "$(df -k /System/Volumes/Data | awk 'NR==2 {print $4}')" -lt 2097152 ] || continue
    echo "under 2 GB free on the disk during a run: stopping"
    pkill -INT -f "$KB run"
    kill "$MAIN"
    exit 0
  done ) &
printf 'run\tsecs\tb_accepted_per_s\tb_429_share\ta_accepted_per_s\ta_429_share\tb_read_p99_ms\tb_update_p99_ms\tb_ops\tother_ops\tcoord_cores\tnote\n' > "$OUT/results.tsv"

# --- helpers -----------------------------------------------------------------------------

q() { # PromQL at time $2 -> one number (empty if no data)
  curl -sG "$PROM/api/v1/query" --data-urlencode "query=$1" --data-urlencode "time=$2" |
    python3 -c 'import json,sys; r=json.load(sys.stdin)["data"]["result"]; print(round(float(r[0]["value"][1]),4) if r else "")'
}
series() { # file, from, to, query...: one column per query, one row per 5 s
  local f=$1 from=$2 to=$3; shift 3
  python3 - "$PROM" "$from" "$to" "$@" > "$f" <<'EOF'
import json,sys,urllib.parse,urllib.request
prom,frm,to,qs=sys.argv[1],int(sys.argv[2]),int(sys.argv[3]),sys.argv[4:]
cols=[]
for q in qs:
    u=prom+"/api/v1/query_range?"+urllib.parse.urlencode({"query":q,"start":frm,"end":to,"step":5})
    r=json.load(urllib.request.urlopen(u))["data"]["result"]
    cols.append({int(float(t)):float(v) for t,v in (r[0]["values"] if r else [])})
print("t\t"+"\t".join(qs))
for t in range(frm,to+1,5):
    print(str(t-frm)+"\t"+"\t".join(("%.2f"%c[t]) if t in c else "" for c in cols))
EOF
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
    v=float(m.get(field,"nan"))
    print(round(v/1000,2) if field.endswith("(us)") else v)
EOF
}
diskcheck() { # stop before a run if the Mac has under 2 GB free (it filled up once, 2026-12-09)
  local free=$(df -k /System/Volumes/Data | awk 'NR==2 {print $4}')
  if [ "$free" -lt 2097152 ]; then
    echo "only $((free / 1024)) MB free on the disk: stopping before the next run"
    stop
    exit 3
  fi
}
start() { # key, outfile, kvbench args...: one kvbench process in the background
  diskcheck
  local key=$1 f=$2; shift 2
  "$KB" run -P bench/workloads/common -P "$TMP/$key.properties" "$@" \
    -p operationcount=100000000 -p "kv.url=$BASE" > "$f" 2>&1 &
  PIDS+=($!)
}
stop() { # stop every kvbench started; each prints its summary on SIGINT
  [ ${#PIDS[@]} -gt 0 ] || return 0
  kill -INT "${PIDS[@]}" 2>/dev/null
  wait "${PIDS[@]}" 2>/dev/null
  PIDS=()
  sed -i '' '/kv.apikey/d' "$OUT"/*.txt
}
quota() { # name, rate, burst | name, "none": the key's quota, in place; the coordinator reloads in 5 s
  local new
  if [ "$2" = none ]; then
    new=$(jq --arg n "$1" '(.[] | select(.name==$n)) |= del(.quota)' "$KEYS")
  else
    new=$(jq --arg n "$1" --argjson r "$2" --argjson b "$3" '(.[] | select(.name==$n) | .quota) = {"rate":$r,"burst":$b}' "$KEYS")
  fi
  printf '%s\n' "$new" > "$KEYS.new" && cp "$KEYS.new" "$KEYS" && rm "$KEYS.new"
  sleep 7
  echo "  quota $1: $2 ${3:-}"
}
fresh_logs() { # Loki grows by about 1 GB an hour at these rates (Bonus 3): start each phase empty
  docker compose -p capstone-kv up -d --force-recreate loki alloy > /dev/null 2>&1
  sleep 5
}
row() { # name, secs, end time, b-file or "", note
  local name=$1 secs=$2 t=$3 bf=$4 note=${5:-} w=$(( $2 - 5 ))s
  local acc='code!="429"'
  local ba=$(q "sum(increase(kv_requests_total{principal=\"tenant-b\",$acc}[$w])) / $(( secs - 5 ))" "$t")
  local bs=$(q "sum(increase(kv_requests_total{principal=\"tenant-b\",code=\"429\"}[$w])) / sum(increase(kv_requests_total{principal=\"tenant-b\"}[$w]))" "$t")
  local aa=$(q "sum(increase(kv_requests_total{principal=\"tenant-a\",$acc}[$w])) / $(( secs - 5 ))" "$t")
  local as=$(q "sum(increase(kv_requests_total{principal=\"tenant-a\",code=\"429\"}[$w])) / sum(increase(kv_requests_total{principal=\"tenant-a\"}[$w]))" "$t")
  local cores=$(q "rate(process_cpu_seconds_total{job=\"coordinator\"}[$w])" "$t")
  local rp="" up="" bo="" xo=""
  [ -n "$bf" ] && rp=$(ycsb "$bf" READ '99th(us)') && up=$(ycsb "$bf" UPDATE '99th(us)') && bo=$(ycsb "$bf" TOTAL OPS)
  [ -f "$OUT/$name-a.txt" ] && xo=$(ycsb "$OUT/$name-a.txt" TOTAL OPS)
  printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n' "$name" "$secs" "$ba" "$bs" "$aa" "$as" "$rp" "$up" "$bo" "$xo" "$cores" "$note" | tee -a "$OUT/results.tsv"
  # Docker's disk stalled when the Mac's disk filled: a run where a shard leader's write p99
  # passed STALL seconds (0.15; normally about 10 ms, and every shard at once when the disk
  # stalls) measures the disk, not the limiter. The unlimited flood (l2-noquota) sets it higher.
  local stall=$(q "max_over_time(max(kv:leader_write_seconds:p99_2m)[$w:15s])" "$t")
  if python3 -c "import sys; sys.exit(0 if '$stall' and float('$stall') > ${STALL:-0.15} else 1)"; then
    note "STALLED: leader write p99 up to ${stall}s"
    echo "a shard leader's write p99 reached ${stall}s during $name: stopping"
    exit 4
  fi
}
note() { # text: appended to the last row's note
  python3 - "$OUT/results.tsv" "$1" <<'EOF2'
import sys
p,t=sys.argv[1],sys.argv[2]
l=open(p).read().rstrip("\n").split("\n")
l[-1]+=" "+t
open(p,"w").write("\n".join(l)+"\n")
EOF2
}
droplast() { python3 -c 'import sys; p=sys.argv[1]; l=open(p).read().rstrip("\n").split("\n"); open(p,"w").write("\n".join(l[:-1])+"\n")' "$OUT/results.tsv"; }
run() { # name, secs, note: wait secs, stop everything, then a row for tenant-b's first output
  local name=$1 secs=$2 note=${3:-}
  sleep "$secs"
  local t=$(date +%s)
  stop
  sleep 6 # one more scrape
  row "$name" "$secs" "$t" "$OUT/$name-b.txt" "$note"
}
B300=(-P bench/workloads/workloada -p target=300 -p threadcount=16)  # the well-behaved tenant
# L3, L3b, L4 and L6 read only (workload C): a 429 costs the same for a read,
# and the replicas' logs, which grow with every write and are never compacted, stop growing
# (the Mac's disk filled once during these runs).
WL=${WL:-bench/workloads/workloadc}
C300=(-P "$WL" -p target=300 -p threadcount=16)

# --- L0: how many flooder threads hurt tenant-b ---------------------------------------------

calibrate() {
  echo "L0 calibration"
  fresh_logs
  start tenant-b "$OUT/l0-alone-b.txt" "${B300[@]}"
  run l0-alone 60 "tenant-b alone"
  for th in ${CAL_THREADS:-16 64 128 256}; do
    start tenant-b "$OUT/l0-$th-b.txt" "${B300[@]}"
    start ops "$OUT/l0-$th-a.txt" -P bench/workloads/workloada -p threadcount="$th"
    run "l0-$th" 60 "ops flooder (other_ops), $th threads, unpaced"
  done
}

# --- L2: the noisy neighbour, with its quota, without it, and absent ------------------------

l2() { l2quota; l2rest; }

l2quota() {
  local ft=${FLOOD_THREADS:?set FLOOD_THREADS from L0}
  echo "L2 noisy neighbour, $ft flooder threads"
  fresh_logs
  quota tenant-a 100 50
  local from=$(date +%s)
  start tenant-b "$OUT/l2-quota-b.txt" "${B300[@]}"
  start tenant-a "$OUT/l2-quota-a.txt" -P bench/workloads/workloada -p threadcount="$ft"
  sleep 590
  local firing=$(q 'count(ALERTS{alertname="ClientThrottled",alertstate="firing",principal="tenant-a"})' "$(date +%s)")
  local others=$(q 'count(ALERTS{alertname="ClientThrottled",alertstate="firing",principal!="tenant-a"})' "$(date +%s)")
  run l2-quota 10
  droplast # the row for the run's whole 600 s, not its last 10:
  row l2-quota 600 "$(( from + 600 ))" "$OUT/l2-quota-b.txt" "ClientThrottled firing at 590 s: tenant-a ${firing:-0}, other keys ${others:-0}"
  series "$OUT/l2-quota-series.tsv" "$from" "$(( from + 600 ))" \
    'sum(rate(kv_requests_total{principal="tenant-a",code!="429"}[10s]))' \
    'sum(rate(kv_requests_total{principal="tenant-a",code="429"}[10s]))' \
    'count(ALERTS{alertname="ClientThrottled",alertstate="firing"})'
}

l2rest() {
  local ft=${FLOOD_THREADS:?set FLOOD_THREADS from L0}
  fresh_logs
  quota tenant-a none
  start tenant-b "$OUT/l2-noquota-b.txt" "${B300[@]}"
  start tenant-a "$OUT/l2-noquota-a.txt" -P bench/workloads/workloada -p threadcount="$ft"
  STALL=10 run l2-noquota 300 "tenant-a without a quota (the stall guard off: this run is meant to hurt)"
  quota tenant-a 100 50

  start tenant-b "$OUT/l2-alone-b.txt" "${B300[@]}"
  run l2-alone 300 "tenant-b alone"
}

# The check behind L2's reading: the same neighbour, but tenant-b's own quota far above its
# load, so none of its requests can wait for a token or be refused. If its p99 then matches
# l2-alone, the tail in l2-quota is tenant-b's own bucket (go-ycsb's catch-up bursts), not
# the neighbour.
l2bigquota() {
  local ft=${FLOOD_THREADS:?set FLOOD_THREADS from L0}
  echo "L2 check: tenant-b's quota raised to 4000/s, burst 1000"
  quota tenant-a 100 50
  quota tenant-b 4000 1000
  start tenant-b "$OUT/l2-bbig-b.txt" "${B300[@]}"
  start tenant-a "$OUT/l2-bbig-a.txt" -P bench/workloads/workloada -p threadcount="$ft"
  run l2-bbig 180 "tenant-b's quota 4000/s, burst 1000; tenant-a flooding at 100/s"
  quota tenant-b 400 100
}

# --- L5: a quota raised while the neighbour floods -------------------------------------------

l5() {
  local ft=${FLOOD_THREADS:?set FLOOD_THREADS from L0}
  echo "L5 tenant-a's rate 100 -> 200 at 60 s"
  quota tenant-a 100 50
  local from=$(date +%s)
  start tenant-b "$OUT/l5-b.txt" "${B300[@]}"
  start tenant-a "$OUT/l5-a.txt" -P bench/workloads/workloada -p threadcount="$ft"
  sleep 60
  local changed=$(date +%s)
  quota tenant-a 200 50
  run l5 113 "rate changed at +$(( changed - from )) s"
  series "$OUT/l5-series.tsv" "$from" "$(( from + 180 ))" \
    'sum(rate(kv_requests_total{principal="tenant-a",code!="429"}[10s]))' \
    'kv_quota_rate{principal="tenant-a"}' \
    'sum(rate(kv_requests_total{code=~"5.."}[10s]))'
  echo "  coordinator restarts during L5: $(docker inspect -f '{{.RestartCount}} {{.State.StartedAt}}' capstone-kv-coordinator-1)"
  quota tenant-a 100 50
}

# --- L3: four processes on tenant-b, demand twice the quota ----------------------------------

four() { # name, mode, threads, targets...: one tenant-b process per target
  local name=$1 mode=$2 th=$3 i=0; shift 3
  for target in "$@"; do
    i=$((i + 1))
    local f="$OUT/$name-b.txt"
    [ $i -gt 1 ] && f="$OUT/$name-b$i.txt"
    start tenant-b "$f" -P "$WL" -p threadcount="$th" -p target="$target" -p kv.ratelimit="$mode"
  done
}
summaries() { # name: each process's throttling line, joined
  grep -h '^throttling:' "$OUT/$1"-b*.txt | sed 's/^throttling: //' | paste -sd '|' -
}

l3() {
  echo "L3 four processes, target 200 each, on tenant-b (400/s)"
  fresh_logs
  for mode in off 100 200 auto; do
    four "l3-$mode" "$mode" 16 200 200 200 200
    run "l3-$mode" "$SECS" "kv.ratelimit=$mode, 16 threads"
    note "[$(summaries "l3-$mode")]"
    sleep 15 # the instance count forgets the processes
  done
  four l3-auto96 auto 96 200 200 200 200
  run l3-auto96 "$SECS" "kv.ratelimit=auto, 96 threads"
  note "[$(summaries l3-auto96)]"
  sleep 15
}

l3b() {
  echo "L3b uneven demand: one process at 400, three at 20"
  fresh_logs
  for mode in auto off; do
    four "l3b-$mode" "$mode" 16 400 20 20 20
    run "l3b-$mode" "$SECS" "kv.ratelimit=$mode; utilisation = b_accepted_per_s / 400"
    note "[$(summaries "l3b-$mode")]"
    sleep 15
  done
}

# --- L4: instances join and leave -------------------------------------------------------------

l4() {
  echo "L4 auto: 2 processes, 2 more after 120 s, back to 2 after 300 s, stop at 420 s"
  fresh_logs
  local from=$(date +%s) keep joined
  four l4 auto 16 200 200
  keep=("${PIDS[@]}")
  sleep 120
  start tenant-b "$OUT/l4-b3.txt" -P "$WL" -p threadcount=16 -p target=200 -p kv.ratelimit=auto
  start tenant-b "$OUT/l4-b4.txt" -P "$WL" -p threadcount=16 -p target=200 -p kv.ratelimit=auto
  joined=("${PIDS[@]:${#keep[@]}}")
  sleep 180
  local left=$(date +%s)
  # Only the two that joined leave. PIDS keeps every process, so a stop (the disk guard
  # included) still reaches all of them: an earlier version left two running for 20 minutes.
  kill -INT "${joined[@]}" 2>/dev/null
  wait "${joined[@]}" 2>/dev/null
  PIDS=("${keep[@]}")
  run l4 120
  droplast
  row l4 420 "$(( from + 420 ))" "$OUT/l4-b.txt" "whole run; joined at +120 s, left at +$(( left - from )) s [$(summaries l4)]"
  series "$OUT/l4-series.tsv" "$from" "$(( from + 440 ))" \
    'kv_quota_client_instances{principal="tenant-b"}' \
    'sum(rate(kv_requests_total{principal="tenant-b",code!="429"}[10s]))' \
    'sum(rate(kv_requests_total{principal="tenant-b",code="429"}[10s]))'
}

# --- L6: the limiter's cost on a coordinator with one CPU -------------------------------------

coord() { # cpu1 | normal: recreate the coordinator
  local files=(-f docker-compose.yml)
  [ "$1" = cpu1 ] && files+=(-f docker-compose.cache-bench.yml)
  KV_CACHE_MB=0 GOMAXPROCS=1 docker compose -p capstone-kv "${files[@]}" up -d --force-recreate coordinator > /dev/null 2>&1
  for _ in $(seq 120); do
    [ "$(curl -s -o /dev/null -w '%{http_code}' "$BASE/health/ready")" = 200 ] && break
    sleep 1
  done
  sleep 5
  echo "  coordinator: $1"
}
profile() { # seconds, file: a CPU profile of the coordinator through Prometheus' container
  docker exec capstone-kv-prometheus-1 wget -qO- "http://coordinator:9180/debug/pprof/profile?seconds=$1" > "$2"
}

# Reads only ($WL, workload C), like L3 and L4: workload B's 5% writes at about 4,000 ops/s
# grew the replicas' logs while the disk was filling (2026-12-09). A read takes the same
# authenticate-quota-scope path as a write, so the limiter's share is measured either way.
l6() {
  echo "L6 the limiter's cost (coordinator on one CPU, GOMAXPROCS=1)"
  fresh_logs
  coord cpu1
  start ops "$OUT/l6-noquota-b.txt" -P "$WL" -p threadcount=64
  run l6-noquota 120 "ops key, no quota (b_ops)"
  quota ops 100000 100000   # far above the load: every request takes the limiter's path
  start ops "$OUT/l6-quota-b.txt" -P "$WL" -p threadcount=64
  run l6-quota 120 "ops key, quota 100000/s (b_ops)"
  # The CPU profile gets a run of its own: profiling costs the one CPU too, so the two runs
  # compared above stay unprofiled and equally long (an earlier version profiled a 45 s run).
  start ops "$OUT/l6-prof-b.txt" -P "$WL" -p threadcount=64
  sleep 15
  profile 30 "$OUT/l6-quota.pprof"
  stop
  quota ops none
  (go tool pprof -top -cum "$OUT/l6-quota.pprof" 2>/dev/null | head -8
   go tool pprof -top -cum "$OUT/l6-quota.pprof" 2>/dev/null | grep -E 'quota\.|\.admit|authorize') > "$OUT/l6-quota-pprof.txt"
  cat "$OUT/l6-quota-pprof.txt"

  # 429s at rising rates: tenant-b at 300 ops/s while tenant-a floods.
  start tenant-b "$OUT/l6-flood0-b.txt" "${C300[@]}"
  run l6-flood0 60 "no flood"
  for th in ${FLOOD_LEVELS:-4 16 64 256}; do
    start tenant-b "$OUT/l6-flood$th-b.txt" "${C300[@]}"
    start tenant-a "$OUT/l6-flood$th-a.txt" -P "$WL" -p threadcount="$th"
    run "l6-flood$th" 60 "tenant-a flooding with $th threads"
    note "429/s $(q 'sum(rate(kv_requests_total{principal="tenant-a",code="429"}[50s]))' "$(( $(date +%s) - 8 ))")"
  done
  coord normal
}

[ $# -gt 0 ] || { echo "usage: $0 calibrate|l2|l2quota|l2rest|l2bigquota|l5|l3|l3b|l4|l6 ..."; exit 2; }
for phase in "$@"; do "$phase"; done
echo "done: $OUT"
