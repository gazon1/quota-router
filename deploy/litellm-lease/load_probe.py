#!/usr/bin/env python3
"""Load/contention probe for the #146 lease store (no network I/O)."""
from __future__ import annotations

import json
import multiprocessing as mp
import os
import statistics
import tempfile
import time
from datetime import datetime, timedelta, timezone

from lease_store import Lease, LeaseStore


def _worker(db_path, n_ops, q):
    import random
    try:
        s = LeaseStore(db_path, busy_timeout_ms=15000)
        lat = []
        for i in range(n_ops):
            sid = f"sess-{random.randint(0, 49)}"
            t0 = time.perf_counter()
            # mix: get_live then save (renew/create)
            now = datetime.now(timezone.utc)
            got = s.get_live(sid, now)
            if got is None:
                s.save(Lease(sid, f"alias-{i%3}", now, now, now + timedelta(hours=24)))
            else:
                s.save(Lease(sid, got.alias, got.created_at, now, now + timedelta(hours=24)))
            lat.append((time.perf_counter() - t0) * 1000.0)
        q.put(("ok", lat))
    except Exception as e:
        q.put(("err", type(e).__name__, str(e)[:200]))


def main():
    td = tempfile.mkdtemp(prefix="lease-load-")
    db = os.path.join(td, "leases.db")
    # init
    LeaseStore(db).save(Lease("sess-0", "a0", datetime.now(timezone.utc), datetime.now(timezone.utc), datetime.now(timezone.utc) + timedelta(hours=24)))

    workers = 4
    ops_per_worker = 200
    ctx = mp.get_context("spawn")
    q = ctx.Queue()
    procs = []
    t_start = time.perf_counter()
    for _ in range(workers):
        p = ctx.Process(target=_worker, args=(db, ops_per_worker, q))
        procs.append(p)
        p.start()
    for p in procs:
        p.join(timeout=120)
    elapsed = time.perf_counter() - t_start
    all_lat = []
    errs = []
    while not q.empty():
        try:
            r = q.get_nowait()
        except Exception:
            break
        if r[0] == "ok":
            all_lat.extend(r[1])
        else:
            errs.append(r)
    report = {
        "workers": workers,
        "ops_per_worker": ops_per_worker,
        "total_ops": len(all_lat),
        "elapsed_s": round(elapsed, 4),
        "ops_per_s": round(len(all_lat) / elapsed, 2) if elapsed > 0 else None,
        "latency_ms_p50": round(statistics.median(all_lat), 4) if all_lat else None,
        "latency_ms_p95": round(sorted(all_lat)[int(0.95 * (len(all_lat)-1))], 4) if all_lat else None,
        "latency_ms_max": round(max(all_lat), 4) if all_lat else None,
        "errors": errs[:5],
        "note": "Local SQLite WAL, no network I/O for lease path (only file I/O).",
    }
    print(json.dumps(report, indent=2))


if __name__ == "__main__":
    main()
