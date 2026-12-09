#!/bin/bash
# Bonus 1's AWS runs (tasks 8.2 and 8.3: A1 = L2 and L3, A2 = L6's throughput and 429 floods),
# on the bench client, started through SSM by
#
#   make bench-aws BENCH_SCRIPT=throttle-aws.sh BENCH_DESC="Bonus 1 throttling" \
#     BENCH_ARGS="load l2 l3 a2 floods"
#
#   throttle-aws.sh <bucket> <bench-version> <coordinator-url> [phase ...]
#
# The local script (throttle-bench.sh) reads Prometheus and edits the keys file as it goes;
# here neither is possible from the client, so this script only makes the load and prints,
# for each run, its UTC start and end ("run <name> <from> <to> <note>") and one compact
# line per kvbench process. scripts/throttle-rows.py turns those windows into the same
# result rows from the monitor's Prometheus afterwards (make prometheus). No quota changes
# during the session: the unlimited neighbour is the ops key (no quota), as in L0, and A2's
# "quota above the load" is the quota-big key (100000/s). SSM returns at most 24,000
# characters, so kvbench's full output stays in /opt/kvbench/throttle/ on the instance.
set -uo pipefail

BUCKET=$1 VERSION=$2 URL=$3; shift 3
PHASES=${*:-load l2 l3 a2 floods}
REGION=us-east-1
WORK=${KV_WORK:-/opt/kvbench}   # KV_WORK, DIV: a short local dry run (DIV divides every duration)
DIV=${DIV:-1}
FT=16   # the flooder's threads, as in the local L2 (L0's calibration)

mkdir -p "$WORK/throttle"
cd "$WORK" || exit 1
aws s3 cp --recursive "s3://$BUCKET/bench/$VERSION/" . --region "$REGION" --quiet || exit 1
chmod +x kvbench

# Each key's value from Secrets Manager into a private properties file, off command lines.
for k in ops tenant-a tenant-b quota-big; do
  ( umask 077
    v=$(aws secretsmanager get-secret-value --secret-id "velmakina-kv/$k-key" --query SecretString \
      --output text --region "$REGION") || { echo "secret velmakina-kv/$k-key missing: run make secrets"; exit 1; }
    printf 'kv.apikey=%s\n' "$v" > "throttle/$k.properties" ) || exit 1
done

PIDS=()
trap 'kill -INT ${PIDS[@]+"${PIDS[@]}"} 2>/dev/null' EXIT

start() { # key, name, kvbench args...: one kvbench process in the background
  local key=$1 name=$2; shift 2
  ./kvbench run -P workloads/common -P "throttle/$key.properties" "$@" \
    -p operationcount=100000000 -p "kv.url=$URL" > "throttle/$name.txt" 2>&1 &
  PIDS+=($!)
  NAMES+=("$name")
}
# summary <name>: one line from a stopped process's last go-ycsb summary and its throttling
# line: ops, rate and p99 per operation (ms), and the 429 counts.
summary() {
  awk -v n="$1" '
    /Takes\(s\)/ { split($0, a, " - "); op=a[1]; gsub(/ /, "", op); last[op]=$0 }
    /^throttling:/ { t=$0 }
    END { line=n ":"
          for (op in last) { s=last[op]
            match(s, /Count: [0-9]+/); c=substr(s, RSTART+7, RLENGTH-7)
            match(s, /OPS: [0-9.]+/); o=substr(s, RSTART+5, RLENGTH-5)
            match(s, /99th\(us\): [0-9]+/); p=substr(s, RSTART+10, RLENGTH-10)
            line=line sprintf(" %s %s ops %s/s p99 %.1fms;", op, c, o, p/1000) }
          print line " " t }' "throttle/$1.txt"
}
# run <name> <secs> <note>: let the started processes run, stop them (each prints its
# summary on SIGINT), then print the window and one line per process.
run() {
  local name=$1 secs=$2 note=${3:-} from=$(date +%s)
  sleep $(( secs / DIV ))
  local to=$(date +%s)
  kill -INT "${PIDS[@]}" 2>/dev/null
  wait "${PIDS[@]}" 2>/dev/null
  echo "run $name $from $to $note"
  for n in "${NAMES[@]}"; do summary "$n"; done
  PIDS=() NAMES=()
}
NAMES=()

A300=(-P workloads/workloada -p target=300 -p threadcount=16)  # tenant-b, as in the local L2
C300=(-P workloads/workloadc -p target=300 -p threadcount=16)  # tenant-b, reads only

load() {
  echo "== load ($(date -u +%T))"
  ./kvbench load -P workloads/common -P throttle/ops.properties -P workloads/workloada \
    -p "kv.url=$URL" > throttle/load.txt 2>&1 || { echo "load failed:"; tail -n 20 throttle/load.txt; exit 1; }
  sed -n '/finished, takes/,$p' throttle/load.txt | grep -E 'finished|^INSERT ' | cut -c1-200
}

l2() { # A1: the noisy neighbour, held to its quota, unlimited, and absent
  start tenant-b l2-quota-b "${A300[@]}"
  start tenant-a l2-quota-a -P workloads/workloada -p threadcount=$FT
  run l2-quota 600 "tenant-a ($FT threads, quota 100/s burst 50) next to tenant-b"
  start tenant-b l2-noquota-b "${A300[@]}"
  start ops l2-noquota-a -P workloads/workloada -p threadcount=$FT
  run l2-noquota 300 "the same flooder on ops (no quota) next to tenant-b"
  start tenant-b l2-alone-b "${A300[@]}"
  run l2-alone 300 "tenant-b alone"
}

l3() { # A1: four processes on tenant-b (400/s), 200 each, reads only
  for mode in auto off; do
    for i in 1 2 3 4; do
      start tenant-b "l3-$mode-b$i" -P workloads/workloadc -p threadcount=16 -p target=200 -p kv.ratelimit=$mode
    done
    run "l3-$mode" 180 "kv.ratelimit=$mode, 4 processes x 16 threads, target 200 each"
    sleep $(( 15 / DIV + 1 )) # the instance count forgets the processes
  done
}

a2() { # A2: maximum throughput without and with the limiter's path (workload B, 64 threads)
  start ops a2-noquota -P workloads/workloadb -p threadcount=64
  run a2-noquota 120 "ops key, no quota"
  start quota-big a2-quota -P workloads/workloadb -p threadcount=64
  run a2-quota 120 "quota-big key, quota 100000/s"
  start ops a2-noquota2 -P workloads/workloadb -p threadcount=64
  run a2-noquota2 120 "ops key, no quota, again (the order's effect)"
}

floods() { # A2: tenant-b at 300 reads/s while tenant-a floods with 429s at rising rates
  start tenant-b flood0-b "${C300[@]}"
  run flood0 60 "no flood"
  for th in 4 16 64 256; do
    start tenant-b "flood$th-b" "${C300[@]}"
    start tenant-a "flood$th-a" -P workloads/workloadc -p threadcount="$th"
    run "flood$th" 60 "tenant-a flooding with $th threads"
  done
}

echo "== throttle-aws $VERSION -> $URL, phases: $PHASES ($(date -u +%T))"
for p in $PHASES; do
  case $p in load|l2|l3|a2|floods) "$p" ;; *) echo "unknown phase $p"; exit 2 ;; esac
done
echo "== done ($(date -u +%T))"
