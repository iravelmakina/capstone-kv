# M5: the lab's instance limit (task 1.3)

> Written by Claude Code on 2026-12-05 from lab session 1 (`evidence/aws-session1.txt`),
> at the author's request ("Yes, record it"). Account ID masked as `<ACCOUNT_ID>`.

**Why it matters:** with shard-3 up the store needs **9 instances at once**: the
coordinator, nodes A–C, the monitor, the benchmark client and shard-3's three (ADR-0035).
The task's stop condition: if the lab allows fewer than 9, a new ADR for the scaling unit.

## What was checked

| Source | Result |
| --- | --- |
| EC2 quota "Running On-Demand Standard (A, C, D, H, I, M, R, T, Z) instances" (`aws service-quotas get-service-quota --quota-code L-1216C47A`, read-only, 2026-12-03) | 256 vCPUs; 9 × t3 (2 vCPUs each) = 18 |
| **Lab session 1, 2026-12-03, 20:33–20:52 UTC** | **9 instances of ours running at once, none refused:** Coordinator (t3.medium), NodeA, NodeB, NodeC, MonitorInstance, BenchmarkClientInstance (t3.small), and one instance in each of `velmakina-kv-app-shard-3a`, `-3b`, `-3c` (t3.small; shard-3's replicas `3a`, `3b`, `3c` all registered and served the join at 20:33:41) |
| The lab page's own stated limit | not read: the AWS Academy page wasn't opened in this check |

## Result

The lab runs at least 9 instances at once, which is what M5 needs, so the stop
condition doesn't apply and ADR-0035's unit stands. ADR-0035's "the lab's instance cap is
unknown; we have run 6 at once" is now 9.

What this doesn't establish: the lab's actual cap (only that it is 9 or more), nor how many
the lab's other resources would take from it: no other instances were running in the
account at the session's start (`aws ec2 describe-instances` returned none). Neither
matters for M5, which never needs more than 9.
