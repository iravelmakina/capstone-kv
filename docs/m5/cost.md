# M5 actual spend (task 8.5)

> Written by Claude Code on 2026-12-06, at the end of lab session 3, from CloudTrail,
> CloudFormation and Cost Explorer (read-only calls). Cost Explorer reaches part of
> 2026-12-05 at this point: session 1 is billed in it, sessions 2 and 3 are not yet, so their
> figures are estimates from hours and session 1's measured rates, marked as such. Prices as
> in the M1 budget and `docs/m4/cost.md`. Session 4 (the sustained profile) is still to come.

## What ran (from CloudTrail and the session evidence)

| # | When (UTC) | Hours | Instances | What |
| --- | --- | ---: | --- | --- |
| 1 | 2026-12-03 18:36 – 20:52 | 2.27 | coordinator t3.medium, 3 nodes, monitor, client t3.small; shard-3's three t3.small for under an hour | release, calibration, manual join/leave, workload B; `make down-app` (DeleteStack 20:52) |
| 2 | 2026-12-05 19:03 – 21:16 | 2.22 | the same 6; shard-3's three for about 1 hour (19:45 – 20:46) | CPU profile, comparison runs, autoscaling cycle; DeleteStack 21:16 |
| 3 | 2026-12-05 22:21 – about 01:15 | ≈ 2.9 | the same 6; shard-3's three for about 1.1 hours (14 + 23 + ≈ 30 minutes) | gradual and spike profiles with autoscaling ([`evidence/aws-session3.txt`](evidence/aws-session3.txt)) |

**Total so far: ≈ 7.4 hours of app stack, ≈ 53 instance-hours** (6 instances, plus three
during scale-outs). M4: 3.6 hours, about 21 instance-hours.

## The bill

**Session 1, billed** (Cost Explorer, usage on 2026-12-03 beyond the daily baseline):

| Usage type | Cost |
| --- | ---: |
| `DataTransfer-Regional-Bytes` (between AZs: replication and benchmark traffic) | $0.44 |
| `BoxUsage:t3.small` (≈ 14 h) | $0.29 |
| `BoxUsage:t3.medium` (coordinator, ≈ 2.6 h) | $0.11 |
| `PublicIPv4:InUseAddress` (above the lab's own $0.12 a day) | $0.04 |
| `EBS:VolumeUsage.gp3` | $0.02 |
| `CPUCredits:t3` (unlimited mode, surplus credits during load) | $0.01 |
| **Session 1** | **$0.91** |

**Sessions 2 and 3, estimated** (not billed yet):

| | Session 2 | Session 3 | How estimated |
| --- | ---: | ---: | --- |
| Instances | ≈ $0.38 | ≈ $0.49 | hours × ($0.0416 + 5 × $0.0208), plus shard-3's three × $0.0208 for their hours |
| Data between AZs | ≈ $0.5–0.7 | ≈ $0.6–0.8 | session 1's $0.44 for about an hour of load, scaled by each session's load time (session 2: four unthrottled comparison runs and a 30-minute step at 1,500 ops/s; session 3: two 30-minute profiles and a partial one) |
| Addresses, volumes, credits | ≈ $0.07 | ≈ $0.09 | as in session 1, by hours |
| **Total** | **≈ $1.0–1.2** | **≈ $1.2–1.4** | |

**M5 so far: ≈ $3.1–3.5** (M4: ≈ $0.9–1.0; M3: ≈ $1.6). More instance-hours (longer
sessions, a t3.medium coordinator, shard-3's three) and more load, so more data between AZs.
Data transfer and instance time are still most of it.

## Against the budget

| | |
| --- | ---: |
| Course budget | $60.00 |
| Account usage, Cost Explorer, November (whole month) | $34.81 |
| Account usage, Cost Explorer, 2026-12-01 to part of 12-05 | $6.68 |
| Sessions 2 and 3, not billed yet (estimate) | ≈ $2.4 |
| The lab's NAT Gateway, addresses and our secrets for the rest of 12-05 and 12-06 (estimate) | ≈ $1.0 |
| **Used by the end of 12-06 (estimate)** | **≈ $45** |
| **Left (estimate)** | **≈ $15** |

- **December's usage shows as credited** in Cost Explorer (record type `Credit`, −$6.68,
  against `Usage`, $6.68), so the account's net cost for December reads $0. Whether the lab
  page's budget counts usage or net cost wasn't checked: the lab page's own figure (read by
  the author) is the authority. The table counts usage, the cautious reading.
- **The lab's NAT Gateway still dominates:** $1.08 a day plus $0.12 for its address, about
  $5 of December's $6.68.
- **Secrets Manager** keeps counting between sessions: four `velmakina-kv/*` secrets
  (api-keys, ops-key, probe-key, monitoring), ≈ $0.05 a day.
- **Runway:** ≈ $15 at ≈ $1.25 a day (lab NAT and our secrets) lasts until about
  2026-12-18, minus session 4 (≈ $1.2 for a 30-minute sustained profile and its setup).
- **To fill in later:** Cost Explorer's figures for sessions 2–4 once billed, and the lab
  page's figure.
