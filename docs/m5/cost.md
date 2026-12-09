# M5 actual spend (task 8.5)

> Written by Claude Code on 2026-12-06, at the end of lab sessions 3 and 4, from CloudTrail,
> CloudFormation and Cost Explorer (read-only calls). Cost Explorer reaches part of
> 2026-12-05 at this point: session 1 is billed in it, sessions 2–4 are not yet, so their
> figures are estimates from hours and session 1's measured rates, marked as such. Prices as
> in the M1 budget and `docs/m4/cost.md`. Updated on 2026-12-08 with the lab page's
> budget figure, read by the author (see "Against the budget").

## What ran (from CloudTrail and the session evidence)

| # | When (UTC) | Hours | Instances | What |
| --- | --- | ---: | --- | --- |
| 1 | 2026-12-03 18:36 – 20:52 | 2.27 | coordinator t3.medium, 3 nodes, monitor, client t3.small; shard-3's three t3.small for under an hour | release, calibration, manual join/leave, workload B; `make down-app` (DeleteStack 20:52) |
| 2 | 2026-12-05 19:03 – 21:16 | 2.22 | the same 6; shard-3's three for about 1 hour (19:45 – 20:46) | CPU profile, comparison runs, autoscaling cycle; DeleteStack 21:16 |
| 3 | 2026-12-05 22:21 – about 01:15 | ≈ 2.9 | the same 6; shard-3's three for about 1.1 hours (14 + 23 + ≈ 30 minutes) | gradual and spike profiles with autoscaling ([`evidence/aws-session3.txt`](evidence/aws-session3.txt)) |
| 4 | 2026-12-06 01:22 – 02:19 | 0.95 | the same 6; shard-3's three for 0.7 hours (01:34 – 02:16) | sustained profile with autoscaling ([`evidence/aws-session4.txt`](evidence/aws-session4.txt)) |

**Total: ≈ 8.3 hours of app stack, ≈ 61 instance-hours** (6 instances, plus three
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

**Sessions 2–4, estimated** (not billed yet):

| | Session 2 | Session 3 | Session 4 | How estimated |
| --- | ---: | ---: | ---: | --- |
| Instances | ≈ $0.38 | ≈ $0.49 | ≈ $0.18 | hours × ($0.0416 + 5 × $0.0208), plus shard-3's three × $0.0208 for their hours |
| Data between AZs | ≈ $0.5–0.7 | ≈ $0.6–0.8 | ≈ $0.35–0.5 | session 1's $0.44 for about an hour of load, scaled by each session's load time (session 2: four unthrottled comparison runs and a 30-minute step at 1,500 ops/s; session 3: two 30-minute profiles and a partial one; session 4: one 30-minute run at 1,500 ops/s and the load) |
| Addresses, volumes, credits | ≈ $0.07 | ≈ $0.09 | ≈ $0.03 | as in session 1, by hours |
| **Total** | **≈ $1.0–1.2** | **≈ $1.2–1.4** | **≈ $0.6–0.7** | |

**M5: ≈ $3.7–4.2** (M4: ≈ $0.9–1.0; M3: ≈ $1.6). More instance-hours (longer
sessions, a t3.medium coordinator, shard-3's three) and more load, so more data between AZs.
Data transfer and instance time are still most of it.

## Against the budget

| | |
| --- | ---: |
| Course budget | $60.00 |
| Account usage, Cost Explorer, November (whole month) | $34.81 |
| Account usage, Cost Explorer, 2026-12-01 to part of 12-05 | $6.68 |
| Sessions 2–4, not billed yet (estimate) | ≈ $3.0 |
| The lab's NAT Gateway, addresses and our secrets for the rest of 12-05 and 12-06 (estimate) | ≈ $1.0 |
| **Used by the end of 12-06 (estimate)** | **≈ $45.5** |
| **Left (estimate)** | **≈ $14.5** |
| **Lab page, read by the author on 2026-12-08** | **Used $46.6 of $60** |
| **Left (lab page)** | **$13.4** |

- **The lab page agrees with the estimate.** The estimate was ≈ $45.5 by the end of 12-06;
  with one more day of the lab's NAT and our secrets (≈ $1.25) it is ≈ $46.75 by the end of
  12-07, against the page's $46.6. The page doesn't say which hour its figure is from, so
  this checks the total, not the split between sessions: sessions 2–4 stay estimates above.
- **December's usage shows as credited** in Cost Explorer (record type `Credit`, −$6.68,
  against `Usage`, $6.68), so the account's net cost for December reads $0. The lab page
  counts usage, not net cost: counting net cost, it would show about $35 (November only).
- **The lab's NAT Gateway still dominates:** $1.08 a day plus $0.12 for its address, about
  $5 of December's $6.68.
- **Secrets Manager** keeps counting between sessions: four `velmakina-kv/*` secrets
  (api-keys, ops-key, probe-key, monitoring), ≈ $0.05 a day.
- **Runway:** $13.4 at ≈ $1.25 a day (lab NAT and our secrets) lasts about 10 days from
  the reading, to about 2026-12-17 or 12-18. Still to come: one short lab session for task
  8.1 (a leader transfer through an approved agent proposal, ≈ $0.5–1 by session 4's
  rates), and perhaps one for the defense. Both fit, if done before about 12-15.
- **Not filled in:** Cost Explorer's per-session figures for sessions 2–4. Reading them
  needs lab credentials; the author chose the lab page's total instead, which is enough
  for the budget.
