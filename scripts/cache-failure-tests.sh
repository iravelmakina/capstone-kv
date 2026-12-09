#!/usr/bin/env bash
# Bonus 3, tasks 6.3a and 6.4: the read cache under failures, on the local cluster.
#   S  stalecheck (bench/stalecheck) for 150 s with the cache on, while shard-1's leader is
#      transferred, a follower of shard-2 is stopped and started, and shard-2's leader is
#      transferred: no read may return a value older than an acknowledged write.
#   F  the design's failure test (design.md, "Failure test"): 100 keys warm in the cache;
#      both followers of shard-1 stopped: its cached keys still answer 200 from the cache,
#      uncached reads 503, a write 504 and that key then "bypass"; followers back, every
#      key rewritten reads back its new value (miss, then hit; the key of the 504 write
#      "bypass" both times, for one TTL: spec "Uncertain writes keep the key out of the
#      cache"); a planned transfer of shard-2 makes its keys miss once.
# Run from the repo root after scripts/cache-bench.sh (it restarts the coordinator):
#   bash scripts/cache-failure-tests.sh [all|S|F]
# Output: the terminal and docs/bonus3/evidence/failure-tests-<time>.txt. Local only.
set -uo pipefail
cd "$(dirname "$0")/.."
WHAT=${1:-all}
BASE=http://localhost:8080
mkdir -p docs/bonus3/evidence
LOG=docs/bonus3/evidence/failure-tests-$(date -u +%Y%m%dT%H%M%SZ).txt
exec > >(tee "$LOG") 2>&1
TMP=$(mktemp -d); trap 'rm -rf "$TMP"' EXIT
(umask 077; printf 'header = "Authorization: Bearer %s"\n' "$(cat secrets/ops.key)" > "$TMP/curlrc")
(cd bench && go build -o "$TMP/stalecheck" ./stalecheck) || exit 1

ts() { date -u +%T; }
RESULTS=()
verdict() { RESULTS+=("$1 $2"); echo "   => $1 $2"; }
# kv METHOD PATH [BODY] [extra curl args] -> "status cache-header"
kv() {
  local m=$1 p=$2 b=${3:-}; shift 3 2>/dev/null || shift $#
  curl -s -m 10 -K "$TMP/curlrc" -o /dev/null -w '%{http_code} %header{x-kv-cache}' -X "$m" \
    -H 'Content-Type: application/json' ${b:+--data "$b"} "$@" "$BASE$p"
}
leader() { curl -s -m 10 localhost:8090/internal/v1/shards | python3 -c "import json,sys; print([s['leader'] for s in json.load(sys.stdin) if s['id']=='$1'][0])"; }
followers() { local l; l=$(leader "$1"); for x in a b c; do [ "${1#shard-}$x" != "$l" ] && echo "${1#shard-}$x"; done; }
transfer() { # shard -> the first follower
  local to; to=$(followers "$1" | head -1)
  echo "   [$(ts)] transfer $1: $(leader "$1") -> $to: $(curl -s -m 10 -K "$TMP/curlrc" -o /dev/null -w '%{http_code}' \
    -X POST -H 'Content-Type: application/json' --data "{\"to\":\"$to\"}" "$BASE/v1/admin/shards/$1/leader")"
}
coord() { # cache MB, TTL
  KV_CACHE_MB=$1 KV_CACHE_TTL=$2 docker compose -f docker-compose.yml -f docker-compose.cache-bench.yml \
    up -d --force-recreate coordinator > "$TMP/up.log" 2>&1 || { cat "$TMP/up.log"; exit 1; }
  for _ in $(seq 120); do [ "$(curl -s -o /dev/null -w '%{http_code}' $BASE/health/ready)" = 200 ] && break; sleep 1; done
  sleep 5
  echo "   [$(ts)] coordinator: cache $1 MB, TTL $2"
}

if [ "$WHAT" != F ]; then
echo "== [S] stalecheck under transfers and a stopped follower ($(ts) UTC)"
coord 64 30s
"$TMP/stalecheck" -url "$BASE" -key-file secrets/ops.key -duration 150s > "$TMP/stale.txt" 2>&1 &
SC=$!
sleep 30; transfer shard-1
sleep 30; f=$(followers shard-2 | tail -1); echo "   [$(ts)] stop follower $f of shard-2"; docker stop "capstone-kv-r$f-1" >/dev/null
sleep 40; echo "   [$(ts)] start $f"; docker start "capstone-kv-r$f-1" >/dev/null
sleep 20; transfer shard-2
wait $SC; rc=$?
sed 's/^/   /' "$TMP/stale.txt"
[ $rc = 0 ] && verdict PASS "no stale read under transfers and a stopped follower" || verdict FAIL "stale reads (see above)"
fi

if [ "$WHAT" != S ]; then
echo
echo "== [F] the design's failure test ($(ts) UTC)"
coord 64 5m
kv POST /v1/tables '{"name":"failtest","partitionKey":"k"}' >/dev/null
for i in $(seq 100); do kv PUT "/v1/tables/failtest/items/k$i" "{\"v\":1}" >/dev/null; kv GET "/v1/tables/failtest/items/k$i" >/dev/null; done
warm=0; for i in $(seq 100); do [ "$(kv GET "/v1/tables/failtest/items/k$i")" = "200 hit" ] && warm=$((warm + 1)); done
echo "   100 keys written and read: $warm answer from the cache"
[ $warm = 100 ] && verdict PASS "warm: 100/100 hits" || verdict FAIL "warm: $warm/100 hits"

F1=$(followers shard-1 | tr '\n' ' ')
echo "   [$(ts)] stop both followers of shard-1: $F1"
for f in $F1; do docker stop "capstone-kv-r$f-1" >/dev/null; done
sleep 2
S1=()  # keys of shard-1: their uncached read can't reach R = 2 replicas now
for i in $(seq 100); do
  [ "$(kv GET "/v1/tables/failtest/items/k$i" '' -H 'Cache-Control: no-cache')" = "503 bypass" ] && S1+=("$i")
done
echo "   keys on shard-1 (no-cache read 503): ${#S1[@]}"
hits=0; for i in "${S1[@]}"; do [ "$(kv GET "/v1/tables/failtest/items/k$i")" = "200 hit" ] && hits=$((hits + 1)); done
echo "   their cached reads: $hits of ${#S1[@]} answer 200 hit"
[ ${#S1[@]} -gt 0 ] && [ $hits = ${#S1[@]} ] && verdict PASS "cached keys of a set without quorum still answer (200 hit)" || verdict FAIL "cached keys during the outage: $hits/${#S1[@]}"
r=$(kv GET /v1/tables/failtest/items/never-written)
echo "   an uncached key: $r (503 if it is on shard-1, else 404)"
k=${S1[0]:-1}
w=$(kv PUT "/v1/tables/failtest/items/k$k" '{"v":2}')
after=$(kv GET "/v1/tables/failtest/items/k$k")
echo "   write k$k during the outage: $w; then its read: $after"
[ "${w%% *}" = 504 ] && [ "$after" = "503 bypass" ] && verdict PASS "a 504 write takes its key out of the cache (bypass)" || verdict FAIL "504 write: '$w', then '$after'"

echo "   [$(ts)] start $F1"
for f in $F1; do docker start "capstone-kv-r$f-1" >/dev/null; done
for _ in $(seq 60); do [ "$(kv GET "/v1/tables/failtest/items/k$k" '' -H 'Cache-Control: no-cache' | cut -d' ' -f1)" = 200 ] && break; sleep 1; done
sleep 3
ok=0
for i in $(seq 100); do
  kv PUT "/v1/tables/failtest/items/k$i" "{\"v\":3}" >/dev/null
  a=$(curl -s -m 10 -K "$TMP/curlrc" -w ' %header{x-kv-cache}' "$BASE/v1/tables/failtest/items/k$i")
  b=$(curl -s -m 10 -K "$TMP/curlrc" -w ' %header{x-kv-cache}' "$BASE/v1/tables/failtest/items/k$i")
  if [ "$i" = "$k" ]; then  # the 504 write's key: still in its window (one TTL), not cached
    echo "   k$k (its write was uncertain): '$a', then '$b'"
    [ "$a" = '{"v":3} bypass' ] && [ "$b" = '{"v":3} bypass' ] && ok=$((ok + 1))
  else
    [ "$a" = '{"v":3} miss' ] && [ "$b" = '{"v":3} hit' ] && ok=$((ok + 1))
  fi
done
echo "   followers back, every key rewritten: $ok of 100 read the new value (miss then hit; k$k bypass twice)"
[ $ok = 100 ] && verdict PASS "rewrites after the outage: 100/100" || verdict FAIL "rewrites after the outage: $ok/100"

transfer shard-2
miss=0 hit=0
for i in $(seq 100); do
  case $(kv GET "/v1/tables/failtest/items/k$i") in "200 miss") miss=$((miss + 1));; "200 hit") hit=$((hit + 1));; esac
done
again=0; for i in $(seq 100); do [ "$i" != "$k" ] && [ "$(kv GET "/v1/tables/failtest/items/k$i")" = "200 hit" ] && again=$((again + 1)); done
echo "   after the transfer of shard-2: $miss miss (its keys), $hit hit (other sets); read again: $again of 99 hit (k$k is still in its window)"
[ $miss -gt 0 ] && [ $again = 99 ] && verdict PASS "a transfer makes its set's keys miss once" || verdict FAIL "transfer: $miss miss, then $again/99 hit"
fi

coord 0 30s
echo
echo "== summary"
printf '   %s\n' "${RESULTS[@]}"
echo "   log: $LOG"
