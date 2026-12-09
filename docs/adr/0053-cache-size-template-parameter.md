# ADR-0053: The cache size as a template parameter, for one AWS measurement

- Status: **Accepted** — 2026-12-09 by Iryna Velmakina (author) in chat ("Приймаю,
  коміть"). Drafted with Claude Code for Bonus 3, task 7.1, after the author chose to
  measure the cache in AWS, in the lab session shared with Bonus 1 ("Так, разом").
- Date: 2026-12-09
- Related: ADR-0049 (the cache, off by default, decision 5), ADR-0051 (the review's
  corrections, including the AWS prediction), ADR-0014 and ADR-0020 (how a release reaches
  the instances: user data and `node-boot.sh`), ADR-0035 (the coordinator is a t3.medium).

## Context

The cache is measured locally (`docs/bonus3/benchmark.md`). The coordinator container is
limited to 1 CPU there, so the gain is what one process can win. In AWS the instance also
runs Alloy and `dockerd`, which take about half a core (M5's profile). So the gain there
should be smaller: ADR-0051 predicts **≈ +13–15%** on workload B against ≈ +25–31% locally.
Only an AWS run can check that prediction.

How the coordinator gets its settings in AWS today:

- The app template's user data runs `node-boot.sh … coordinator <expected-shards> <w>`.
- `node-boot.sh` starts the container with fixed `-e KV_…` variables.
- Nothing passes `KV_CACHE_MB`, so in AWS the cache is always off (ADR-0049, decision 5).

To compare off and on, the coordinator has to run once with `KV_CACHE_MB=0` and once with a
size, on the same stack and the same instance type.

## Decision

1. **A template parameter `CacheMB`** in `infra/app.yaml`:
   - a number, **default 0** (off), allowed 0–1024;
   - the coordinator's user data passes it to `node-boot.sh` as `KV_CACHE_MB`, the same
     way `KV_MONITOR_IP` is passed;
   - `node-boot.sh` adds `-e KV_CACHE_MB="${KV_CACHE_MB:-0}"` to the coordinator's
     `docker run`. Nodes and replicas are unchanged.
2. **The Makefile passes it on every deploy:** `make up-app CACHE_MB=64`. Without
   `CACHE_MB` it sends 0, so a later deploy never leaves the cache on by accident.
3. **How the run switches the cache:** a stack update with a new `CacheMB` changes the
   coordinator's user data. CloudFormation then stops and starts the coordinator instance:
   - the EBS volume and the IP are kept, as for a new `AppVersion`;
   - the cache starts empty, and the benchmark's load phase warms it.
   - Order: deploy with 0 → B (and A, if time allows) → deploy with 64 → the same runs.
4. **The size: 64 MB**, as in the local runs. 100,000 items of ≈ 1 KB is about 100 MB, so
   the zipfian hot set fits and the whole key space does not, as locally.
5. **Scope of the run:** `RUNS=1 WORKLOADS=b` with the cache off and on. Workload A only if
   the lab clock allows. It goes in the lab session Bonus 1 uses, after Bonus 1's own runs,
   then `make down-app`.
6. **The cache stays off in the defended stack.** This parameter exists for the
   measurement. Whether to turn it on by default is decided from its numbers, in a later ADR
   if ever.

## Alternatives considered

- **Restart the container through SSM Run Command with the variable** (no template
  change):
  - faster, no instance stop and start;
  - but the running coordinator would differ from what the template and CloudFormation say
    (drift), and the setting would be lost at the next boot.
  - Runner-up.
- **Two images, one built with the cache on:** a second build and release for one flag, and
  the image would no longer equal the commit's code with its defaults. Rejected.
- **Read the size from Secrets Manager or SSM Parameter Store at boot:** one more AWS
  dependency and an IAM question for a number. Rejected.
- **No AWS run:** the write-up would give only the estimate and say how much the local
  figure overstates it. The author chose to measure.

## Consequences

- **Each switch costs a coordinator stop and start**, about 1–2 minutes. The replicas keep
  running. As on any restart, the coordinator reads its saved leaders and epochs from disk,
  and the replicas' next heartbeats re-register them (ADR-0020).
- **The lab session gets longer** by one B run per setting plus two restarts: about 30–40
  minutes, ≈ $0.3–0.5 at M5's rate, within the ≈ $13 left on 2026-12-08.
- **One run per setting is a single sample.** The write-up says so and compares it with
  the local medians and the ADR-0051 prediction rather than claiming a precise figure.
- **The template keeps working as before:** `CacheMB` defaults to 0, and every existing
  `make up-app` call deploys with the cache off.
