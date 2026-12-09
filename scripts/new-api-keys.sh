#!/usr/bin/env bash
# Makes a fresh set of API keys (ADR-0027) in secrets/, which git ignores:
#   secrets/api-keys.json   hashes, names and scopes: what the coordinator loads
#   secrets/<name>.key      each key's value, for the clients that use it
#
#   name        scopes                       quota (rate/s, burst)  used by
#   ops         read, write, delete, admin   none                   smoke tests, failure tests, benchmark
#   probe       read                         none                   the monitor's probe (ADR-0029)
#   mcp         read, write                  20, 20                 the MCP server's default key
#   mcp-delete  read, write, delete          20, 20                 the MCP demo of a delete
#   ops-agent   status                       none                   the ops agent: cluster state only (M5, ADR-0034)
#   tenant-a    read, write                  100, 50                Bonus 1's demo tenants: the noisy
#   tenant-b    read, write                  400, 100               neighbour and the one it shouldn't hurt
#   quota-big   read, write                  100000, 100000         Bonus 1's A2: a quota far above the load,
#                                                                   so every request takes the limiter's path
#
# A key with a quota is limited by the coordinator (Bonus 1, ADR-0046): the MCP keys so an
# agent that loops can't flood the store; ops, probe and ops-agent never are. The analyst's
# key (Bonus 2) is not made here: `make analyst-key` adds it to an existing file.
#
# Values are random (32 bytes, hex) and never printed. In AWS the secrets are made from
# these files (`make secrets`, in a lab session): velmakina-kv/api-keys (the hashes),
# velmakina-kv/ops-key, velmakina-kv/probe-key, and the bench client's tenant-a-key,
# tenant-b-key and quota-big-key (one value each). Refuses to overwrite
# existing keys unless FORCE=1, so a running cluster's keys aren't replaced by accident.
set -euo pipefail
DIR=${1:-secrets}
if [ -e "$DIR/api-keys.json" ] && [ "${FORCE:-0}" != 1 ]; then
  echo "$DIR/api-keys.json exists; FORCE=1 to make new keys"
  exit 0
fi
mkdir -p "$DIR"
chmod 700 "$DIR"
umask 077

entries=()
# name:scopes[:rate:burst]
for spec in "ops:read,write,delete,admin" "probe:read" "mcp:read,write:20:20" "mcp-delete:read,write,delete:20:20" \
            "ops-agent:status" "tenant-a:read,write:100:50" "tenant-b:read,write:400:100" \
            "quota-big:read,write:100000:100000"; do
  IFS=: read -r name scopes rate burst <<< "$spec"
  value=$(openssl rand -hex 32)
  printf '%s' "$value" > "$DIR/$name.key"
  hash=$(printf '%s' "$value" | openssl dgst -sha256 -r | cut -d' ' -f1)
  quota=""
  if [ -n "$rate" ]; then quota=",\"quota\":{\"rate\":$rate,\"burst\":$burst}"; fi
  entries+=("{\"name\":\"$name\",\"sha256\":\"$hash\",\"scopes\":[\"${scopes//,/\",\"}\"]$quota}")
done
( IFS=,; printf '[%s]\n' "${entries[*]}" ) > "$DIR/api-keys.json"
chmod 644 "$DIR/api-keys.json"   # hashes only: readable by the coordinator's container
echo "made keys ops, probe, mcp, mcp-delete, ops-agent, tenant-a, tenant-b, quota-big in $DIR/ (values not shown)"
