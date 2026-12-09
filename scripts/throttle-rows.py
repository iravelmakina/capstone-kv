#!/usr/bin/env python3
"""Rows for Bonus 1's AWS runs, from the monitor's Prometheus (task 8.2, 8.3).

    make prometheus            # in another terminal: the monitor's Prometheus on :9090
    python3 scripts/throttle-rows.py bench-results/<sha>/<time>.txt > docs/bonus1/evidence/aws-rows.tsv

Reads the "run <name> <from> <to> <note>" lines that scripts/throttle-aws.sh printed (in the
file make bench-aws saved) and, for each run's window, prints one row per key that sent
requests: accepted requests per second, the share refused with 429, and for the run the
coordinator's CPU (cores), the highest shard leader write p99 (a disk stall shows there) and
the highest client instance count per key. Same queries as throttle-bench.sh's rows.
PROM=http://... points elsewhere (default http://localhost:9090).
"""
import json
import os
import sys
import urllib.parse
import urllib.request

PROM = os.environ.get("PROM", "http://localhost:9090")


def query(q, t):
    """An instant query at time t: {principal or "": value}."""
    u = PROM + "/api/v1/query?" + urllib.parse.urlencode({"query": q, "time": t})
    r = json.load(urllib.request.urlopen(u))["data"]["result"]
    return {x["metric"].get("principal", ""): float(x["value"][1]) for x in r}


def fmt(v):
    return "" if v is None else ("%.4f" % v).rstrip("0").rstrip(".")


def main(path):
    print("run\tsecs\tprincipal\taccepted_per_s\tshare_429\tinstances_max\tcoord_cores\tleader_write_p99_max_s\tnote")
    for line in open(path):
        if not line.startswith("run "):
            continue
        _, name, frm, to, *note = line.split()
        frm, to = int(frm), int(to)
        secs = to - frm
        w = "%ds" % secs
        acc = query('sum by (principal) (increase(kv_requests_total{code!="429"}[%s]))' % w, to)
        ref = query('sum by (principal) (increase(kv_requests_total{code="429"}[%s]))' % w, to)
        inst = query("max by (principal) (max_over_time(kv_quota_client_instances[%s]))" % w, to)
        cores = query('rate(process_cpu_seconds_total{job="coordinator"}[%s])' % w, to).get("")
        stall = query("max_over_time(max(kv:leader_write_seconds:p99_2m)[%s:15s])" % w, to).get("")
        for p in sorted(set(acc) | set(ref)):
            a, r = acc.get(p, 0.0), ref.get(p, 0.0)
            if (a + r) / secs < 1:  # the monitor's probe (0.2/s), not a client of the run
                continue
            print("\t".join([name, str(secs), p, fmt(a / secs), fmt(r / (a + r)), fmt(inst.get(p)),
                             fmt(cores), fmt(stall), " ".join(note)]))


if __name__ == "__main__":
    if len(sys.argv) != 2:
        sys.exit(__doc__)
    main(sys.argv[1])
