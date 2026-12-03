# ADR-0039: The coordinator's CPU metric

- Status: **Accepted** — 2026-12-04 by Iryna Velmakina (author) in chat ("Accept and
  commit"). Drafted with Claude Code at her request ("Yes, draft it").
- Date: 2026-12-04
- Supersedes in part ADR-0037: which value the coordinator exports as its CPU time.
  The rest of ADR-0037 (no read scale-out, `CoordinatorBound` on writes, reads and CPU over
  85% of its CPUs) stays.

## Context

ADR-0037 has the coordinator export its CPU time as `go_cpu_seconds_total`, "read from Go's
`runtime/metrics` (`/cpu/classes/total:cpu-seconds`)", so a `CoordinatorBound` condition can
say "the coordinator's CPU is above 85% of its 2 vCPUs over 2 minutes". Before coding it,
the Go documentation (`go doc runtime/metrics`, Go 1.24) says of that metric:

- `/cpu/classes/total:cpu-seconds`: "Estimated total available CPU time for user Go code or
  the Go runtime, as defined by GOMAXPROCS. In other words, GOMAXPROCS integrated over the
  wall-clock duration this process has been executing for."
- Every `/cpu/classes` metric "is an overestimate, and not directly comparable to system CPU
  time measurements. Compare only with other /cpu/classes metrics."

So its rate is always GOMAXPROCS (2.0 on a t3.medium): the condition would read 100% at
all times. The mistake is in ADR-0037's text; nothing was built on it (task 10.2 is open).

What the condition needs: CPU time the process **used**, comparable with what CloudWatch
showed in lab session 1 (`CPUUtilization` 98.8% on the coordinator under workload B), so
the threshold means the same thing in both places.

## Options

| | 1. `/cpu/classes/total` (ADR-0037 as written) | 2. `/cpu/classes/total` minus `/cpu/classes/idle` | **3. The OS's count: user + system time from `getrusage(RUSAGE_SELF)`** | 4. Read `/proc/self/stat` |
| --- | --- | --- | --- | --- |
| Measures used CPU | **no**: available | yes, as the runtime estimates it | **yes, as the kernel counts it** | yes |
| Comparable with CloudWatch / `top` | no | no (Go's docs: overestimate, compare only within /cpu/classes) | **yes** (includes system time: syscalls, network, fsync) | yes |
| Works on the laptop (macOS) for local tests | yes | yes | **yes** (`syscall.Getrusage` on Linux and Darwin) | no (Linux only) |
| Dependency | none | none | **none** (standard library) | none |
| Name | `go_cpu_seconds_total` | same | **`process_cpu_seconds_total`**, the name Prometheus' own clients use | same |

## Decision

**Option 3.**

- Every process (coordinator and replicas, through the shared `metrics.AddRuntime`)
  exports **`process_cpu_seconds_total`**: user plus system CPU time from
  `syscall.Getrusage(RUSAGE_SELF)`, read on every scrape, as a counter. And
  **`go_gomaxprocs`** (`runtime.GOMAXPROCS(0)`) as a gauge, so a rule can divide by the
  CPUs the process may use without hard-coding 2.
- `CoordinatorBound`'s CPU condition (ADR-0037) becomes
  `rate(process_cpu_seconds_total{job="coordinator"}[2m]) / go_gomaxprocs{job="coordinator"} > 0.85`
  for 3 minutes, at ≥ 100 requests/s, labelled `cause: cpu`. Reported, never scaled on.
- Nothing named `go_cpu_seconds_total` is exported.

## Accepted downsides

- System time is included, so CPU spent in the kernel for our sockets and fsync counts. It
  does in CloudWatch too, and it is load the coordinator carries.
- GOMAXPROCS equals the instance's vCPUs here (2); if it were limited lower, the ratio
  would be against that limit, which is what the Go scheduler can use anyway.

## Risks

| Risk | Severity | Mitigation |
| --- | --- | --- |
| The condition disagrees with CloudWatch in session 2 | Low | Session 2 compares the two over workload B and records both |
| t3 credit throttling makes 85% unreachable (standard mode) | Low | The instances run in unlimited mode (session 1); the condition only explains, it doesn't act |

## Related

- ADR-0037 (superseded in part), ADR-0025 (metrics), ADR-0035 (coordinator size).
