#!/bin/bash
# Boot script for every capstone-kv instance (ADR-0009, ADR-0014, ADR-0020). The app
# stack's user data downloads it from the release folder in S3 and runs it as root on
# every boot:
#
#   node-boot.sh <bucket> <version> coordinator <expected-shards> <w>
#   node-boot.sh <bucket> <version> node <coordinator-private-ip> <w> <shard>=<replica>:<port>...
#   node-boot.sh <bucket> <version> node-from-tags <coordinator-private-ip> <w>
#
# node-from-tags (M5, ADR-0035): an instance of an extra replica set's Auto Scaling group
# reads its shard, replica ID and port from its instance tags (kv-shard, kv-replica,
# kv-port, set by the group) and runs that one replica, like "node".
#
# KV_MONITOR_IP (environment, M4): the monitor's private IP; when set, Grafana Alloy ships
# the containers' logs to its Loki (ADR-0029). Each container's /metrics is published on its
# own port: 9180 for the coordinator, the replica's port + 1100 (9181, 9182) for replicas.
#
# KV_CACHE_MB (environment, Bonus 3): the coordinator's read cache in MiB, from the
# template's CacheMB parameter (ADR-0053); unset or 0 keeps the cache off (ADR-0049).
#
# e.g. "node 10.20.0.10 2 shard-1=1a:8081 shard-2=2a:8082" runs two replica containers.
# It installs Docker, loads the image of <version> from S3 (through the S3 gateway
# endpoint, so private subnets need no internet) and runs each role as a container.
# Running it again is safe: an installed Docker or an already loaded image is reused.
set -euxo pipefail

BUCKET=$1 VERSION=$2 ROLE=$3
IMAGE=capstone-kv:$VERSION

# Instance metadata (IMDSv2: get a session token first, then ask with it).
TOKEN=$(curl -sf -X PUT http://169.254.169.254/latest/api/token -H 'X-aws-ec2-metadata-token-ttl-seconds: 300')
md() { curl -sf -H "X-aws-ec2-metadata-token: $TOKEN" "http://169.254.169.254/latest/meta-data/$1"; }
MY_IP=$(md local-ipv4)
REGION=$(md placement/region)

if [ "$ROLE" = node-from-tags ]; then
  SPEC="$(md tags/instance/kv-shard)=$(md tags/instance/kv-replica):$(md tags/instance/kv-port)"
  set -- "$1" "$2" node "$4" "$5" "$SPEC"
  ROLE=node
fi

# 1. Docker, from the Amazon Linux package repositories (hosted in S3).
command -v docker >/dev/null || dnf install -y docker
systemctl enable --now docker

# 2. Data directories (one per container) live on the instance's EBS volume, so they
#    survive container and instance restarts; owned by the container's non-root user
#    (distroless "nonroot" = 65532).
datadir() { mkdir -p "/var/lib/kv/$1"; chown 65532:65532 "/var/lib/kv/$1"; echo "/var/lib/kv/$1"; }

# 3. The image of this version, downloaded only if it isn't loaded yet.
if ! docker image inspect "$IMAGE" >/dev/null 2>&1; then
  aws s3 cp "s3://$BUCKET/releases/$VERSION/kvnode.tar.gz" /tmp/kvnode.tar.gz --region "$REGION"
  docker load -i /tmp/kvnode.tar.gz
  rm -f /tmp/kvnode.tar.gz
fi

# 4. (Re)start the containers. --restart always: Docker brings them back after a crash
#    or reboot. Every kv-* container (and M2's single "kvnode") is replaced.
for c in $(docker ps -aq --filter name='^kv-' --filter name='^kvnode$'); do docker rm -f "$c" >/dev/null; done
case "$ROLE" in
  coordinator)
    EXPECTED=$4 W=$5
    # API key hashes (ADR-0027) from Secrets Manager into the coordinator's data folder;
    # without them the boot stops here and the coordinator never serves an open API.
    # `make rotate-keys` refreshes the file the same way; the coordinator reloads it.
    KEYS=$(datadir coordinator)/keys
    mkdir -p "$KEYS"
    aws secretsmanager get-secret-value --secret-id velmakina-kv/api-keys --query SecretString \
      --output text --region "$REGION" > "$KEYS/api-keys.json.new"
    mv "$KEYS/api-keys.json.new" "$KEYS/api-keys.json"
    chown -R 65532:65532 "$KEYS"
    docker run -d --name kv-coordinator --restart always -p 8080:8080 -p 8090:8090 -p 9180:9180 -v "$(datadir coordinator)":/data \
      -e KV_ROLE=coordinator -e KV_EXPECTED_SHARDS="$EXPECTED" -e KV_REPLICAS=3 -e KV_W="$W" \
      -e KV_LEADERS=shard-1=1a,shard-2=2b -e KV_API_KEYS_FILE=/data/keys/api-keys.json \
      -e KV_CACHE_MB="${KV_CACHE_MB:-0}" "$IMAGE"
    ;;
  node)
    COORDINATOR_IP=$4 W=$5
    shift 5
    for spec in "$@"; do                      # shard-1=1a:8081
      SHARD=${spec%%=*} rest=${spec#*=}
      REPLICA=${rest%%:*} PORT=${rest#*:}
      docker run -d --name "kv-$REPLICA" --restart always -p "$PORT:8080" -p "$((PORT + 1100)):9180" -v "$(datadir "$REPLICA")":/data \
        -e KV_ROLE=shard -e KV_SHARD="$SHARD" -e KV_REPLICA="$REPLICA" -e KV_W="$W" \
        -e KV_COORDINATOR_URL="http://$COORDINATOR_IP:8090" \
        -e KV_ADVERTISE_URL="http://$MY_IP:$PORT" "$IMAGE"
    done
    ;;
  *)
    echo "unknown role $ROLE" >&2
    exit 1
    ;;
esac

# 5. Logs to the monitor (ADR-0029), when there is one: Grafana Alloy reads the kv-*
#    containers' logs from Docker and pushes them to Loki. Its image comes through S3, like
#    the app's (private subnets have no internet); its config from the release.
MONITOR_IP=${KV_MONITOR_IP:-none}
docker rm -f alloy >/dev/null 2>&1 || true
if [ "$MONITOR_IP" != none ]; then
  ALLOY=grafana/alloy:v1.5.1
  if ! docker image inspect "$ALLOY" >/dev/null 2>&1; then
    aws s3 cp "s3://$BUCKET/images/alloy-v1.5.1.tar.gz" /tmp/alloy.tar.gz --region "$REGION"
    docker load -i /tmp/alloy.tar.gz
    rm -f /tmp/alloy.tar.gz
  fi
  mkdir -p /opt/kvlogs
  aws s3 cp "s3://$BUCKET/releases/$VERSION/monitoring.tar.gz" /tmp/monitoring.tar.gz --region "$REGION"
  # `make release` packs monitoring/ with `-C monitoring .`, so members start with ./
  tar -xzf /tmp/monitoring.tar.gz -C /opt/kvlogs ./alloy.alloy
  docker run -d --name alloy --restart always --user 0 --hostname "$(hostname -s)" \
    -e LOKI_URL="http://$MONITOR_IP:3100" \
    -v /opt/kvlogs/alloy.alloy:/etc/alloy/config.alloy:ro -v /var/run/docker.sock:/var/run/docker.sock:ro \
    "$ALLOY" run /etc/alloy/config.alloy --storage.path=/tmp/alloy
fi

# Old images pile up with every deploy; keep only the running ones (Alloy's included).
docker image prune -af >/dev/null || true
echo "node-boot: $ROLE running $IMAGE: $(docker ps --format '{{.Names}}' | tr '\n' ' ')"
