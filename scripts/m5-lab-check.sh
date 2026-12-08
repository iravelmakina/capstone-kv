#!/usr/bin/env bash
# M5: checks in AWS of what changed after lab session 4, against the release now deployed:
#   S  make smoke-aws (it reads the set list on the coordinator's internal port now)
#   I  ADR-0040, task 11.6: the coordinator's internal API answers only the replicas.
#      From the monitor and the benchmark client: the internal routes on 8080 are 404 and
#      port 8090 doesn't connect. The replicas reach 8090: every replica is available and
#      heard from within 10 s (their heartbeats go only to 8090; the nodes have no SSM, ADR-0005,
#      so this is read from the cluster state with the status key). From this laptop: 8090
#      doesn't connect, forgetting a set without a key is 401. The sets the coordinator knows
#      are the same before and after.
#   R  task 10.8: the coordinator container restarted three times; leaders and epochs kept
#      each time (before the fix, followers reporting first got a new leader).
# The ops-agent part of task 8.1 (a leader transfer through an approved proposal) is not
# here: it calls the model and runs with `make ops-agent` / `make ops-approve` separately.
#
# Before: the author runs `make release` and `CONFIRM=yes make up-app MONITORING=true
# BENCH=true` (Claude Code's auto-mode checker refuses those for it). After: `make down-app`.
# Run from the repo root:  bash scripts/m5-lab-check.sh
# It writes SSM commands (curl on the monitor and the client; `docker restart
# kv-coordinator` on the coordinator) and nothing else. Output goes to the terminal and to
# bench-results/<version>/<time>-m5-lab-check.txt, with the account ID masked. Key values
# are never printed. About 10 minutes.
set -uo pipefail
export PATH=$HOME/.local/bin:$PATH
cd "$(dirname "$0")/.."
A() { aws --profile academy --region us-east-1 "$@"; }

ACC=$(A sts get-caller-identity --query Account --output text) || { echo "no AWS credentials (profile academy)"; exit 1; }
STACK=velmakina-kv-app
ST=$(A cloudformation describe-stacks --stack-name $STACK --query 'Stacks[0].StackStatus' --output text 2>/dev/null || echo NONE)
case $ST in CREATE_COMPLETE|UPDATE_COMPLETE) ;; *) echo "app stack is $ST: run make release, then CONFIRM=yes make up-app MONITORING=true BENCH=true"; exit 1;; esac
out() { A cloudformation describe-stacks --stack-name $STACK --query "Stacks[0].Outputs[?OutputKey=='$1'].OutputValue" --output text; }
V=$(out AppVersion); MON=$(out MonitorInstanceId); CLIENT=$(out BenchmarkClientInstanceId)
COORD=$(out CoordinatorInstanceId); PUBLIC=$(out CoordinatorPublicIp)
PRIVATE=$(out CoordinatorPrivateUrl); PRIVATE=${PRIVATE#http://}; PRIVATE=${PRIVATE%%:*}   # the coordinator's private IP
test -s secrets/ops-agent.key || { echo "secrets/ops-agent.key missing: make ops-key, then make secrets && make rotate-keys"; exit 1; }
for v in MON CLIENT COORD; do case ${!v} in i-*) ;; *) echo "no $v instance in the stack (deploy with MONITORING=true BENCH=true)"; exit 1;; esac; done

mkdir -p "bench-results/$V"
LOG=bench-results/$V/$(date -u +%Y%m%dT%H%M%SZ)-m5-lab-check.txt
exec > >(sed -u "s/$ACC/<ACCOUNT_ID>/g" | tee "$LOG") 2>&1
TMP=$(mktemp -d); trap 'rm -rf "$TMP"' EXIT

ts() { date -u +%T; }
section() { printf '\n===== [%s] %s (%s UTC) =====\n' "$1" "$2" "$(ts)"; }
RESULTS=()
verdict() { RESULTS+=("$1 $2"); echo "   => $1 $2"; }

# on INSTANCE 'shell commands' -> their stdout (SSM Run Command, waits up to 2 minutes)
on() {
  local id status
  id=$(A ssm send-command --instance-ids "$1" --document-name AWS-RunShellScript --comment "m5-lab-check" \
    --parameters "$(python3 -c 'import json,sys; print(json.dumps({"commands": [sys.argv[1]]}))' "$2")" \
    --query Command.CommandId --output text) || { echo "send-command failed"; return 1; }
  for _ in $(seq 60); do
    sleep 2
    status=$(A ssm get-command-invocation --command-id "$id" --instance-id "$1" --query Status --output text 2>/dev/null) || continue
    case $status in Pending|InProgress|Delayed) ;; *) break;; esac
  done
  A ssm get-command-invocation --command-id "$id" --instance-id "$1" --query StandardOutputContent --output text
}
# HTTP status of a request (000: no connection within 5 s), for use inside `on`.
code() { echo "curl -s -o /dev/null -m 5 -w '%{http_code}' $*"; }
FORGED='{"shard":"shard-9","replica":"9a","address":"http://127.0.0.1:1","epoch":0,"last":{"epoch":0,"lsn":0}}'
sets() { on "$COORD" "curl -s -m 5 localhost:8090/internal/v1/shards | python3 -c 'import json,sys; print(json.dumps(sorted((s[\"id\"], s[\"leader\"], s[\"epoch\"]) for s in json.load(sys.stdin))))'"; }

echo "release $V; coordinator $COORD ($PRIVATE, public $PUBLIC); monitor $MON; client $CLIENT"

section S "smoke test (waits for the nodes)"
for try in 1 2 3; do
  make smoke-aws VERSION="$V" > "$TMP/smoke.log" 2>&1 && break
  echo "   smoke try $try failed; the nodes may still be booting: again in 60 s"; sleep 60
done
grep -E 'version|passed|FAIL|SSM status' "$TMP/smoke.log" | sed 's/^/   /'
grep -q 'smoke test passed' "$TMP/smoke.log" && verdict PASS "smoke-aws (set list on 8090)" || verdict FAIL "smoke-aws"

section I "ADR-0040: who reaches the coordinator's internal API"
BEFORE=$(sets); echo "   sets before: $BEFORE"
for who in MON CLIENT; do
  r=$(on "${!who}" "echo \$($(code -X POST -d "'$FORGED'" http://$PRIVATE:8080/internal/v1/replicas)) \$($(code http://$PRIVATE:8080/internal/v1/shards)) \$($(code http://$PRIVATE:8090/internal/v1/shards))")
  echo "   from $who: heartbeat on 8080, set list on 8080, set list on 8090 = $r"
  [ "$r" = "404 404 000" ] && verdict PASS "$who: internal routes 404 on 8080, 8090 unreachable" || verdict FAIL "$who: got '$r', want '404 404 000'"
done
# The replicas' side: no SSM on the nodes (private subnets, S3 endpoint only), so read the
# cluster state (status key, on 8080 from this laptop): every replica available and heard
# from within 10 s. Heartbeats have no route on 8080 (404 above), so they reach 8090.
r=$(curl -s -m 10 -K - "http://$PUBLIC:8080/v1/admin/cluster" <<<"header = \"Authorization: Bearer $(cat secrets/ops-agent.key)\"" | python3 -c '
import json, re, sys
def secs(d):  # Go duration, e.g. "3.2s", "450ms", "1m5s"
    t = 0.0
    for n, u in re.findall(r"([0-9.]+)(ms|us|µs|ns|h|m|s)", d):
        t += float(n) * {"h": 3600, "m": 60, "s": 1, "ms": 1e-3, "us": 1e-6, "µs": 1e-6, "ns": 1e-9}[u]
    return t
try:
    reps = [r for s in json.load(sys.stdin)["sets"] for r in s["replicas"]]
except Exception:
    print("no cluster state"); sys.exit()
bad = [r["id"] for r in reps if not r.get("available") or secs(r.get("silentFor", "1h")) > 10]
print(len(reps), "replicas, not heard from within 10 s:", " ".join(bad) or "none")')
echo "   replicas (cluster state, status key): $r"
case $r in "6 replicas, not heard from within 10 s: none"|"9 replicas, not heard from within 10 s: none")
  verdict PASS "replicas reach 8090 (all heard from within 10 s)";; *) verdict FAIL "replicas: $r";; esac
r1=$(curl -s -o /dev/null -m 5 -w '%{http_code}' "http://$PUBLIC:8090/internal/v1/shards")
r2=$(curl -s -o /dev/null -m 5 -w '%{http_code}' -X DELETE "http://$PUBLIC:8080/v1/admin/shards/shard-3")
echo "   from this laptop: set list on 8090 = $r1, forget without a key = $r2"
[ "$r1" = 000 ] && [ "$r2" = 401 ] && verdict PASS "laptop: 8090 unreachable, forget needs a key" || verdict FAIL "laptop: got $r1 / $r2, want 000 / 401"
AFTER=$(sets); echo "   sets after:  $AFTER"
[ -n "$BEFORE" ] && [ "$BEFORE" = "$AFTER" ] && verdict PASS "membership unchanged" || verdict FAIL "membership changed"

section R "task 10.8: coordinator restarts keep leaders and epochs"
for n in 1 2 3; do
  before=$(sets)
  on "$COORD" "docker restart kv-coordinator >/dev/null; for i in \$(seq 60); do curl -s -m 2 localhost:8080/health | grep -q '\"ready\":true' && break; sleep 1; done" >/dev/null
  sleep 20   # longer than the heartbeat timeout (15 s): a wrong promotion would have happened by now
  after=$(sets)
  echo "   restart $n: before $before"
  echo "              after  $after"
  [ -n "$before" ] && [ "$before" = "$after" ] && verdict PASS "restart $n kept leaders and epochs" || verdict FAIL "restart $n changed leaders or epochs"
done

section summary "results"
printf '   %s\n' "${RESULTS[@]}"
echo "   log: $LOG"
