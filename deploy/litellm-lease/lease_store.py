"""Durable route lease store (stdlib sqlite3), for the #146 LiteLLM Proxy lease proof.

Mirrors the Go lease contract in docs/session-affinity.md and internal/store:
- One row per session in session_leases (schema below).
- expires_at required and strictly after updated_at (Validate equivalent).
- TTL is 24h from last renewal (applied by caller, like Go RouteService).
- Re-pin/upsert keeps created_at, moves alias/updated_at/expires_at (same as
  SaveSessionAffinity ON CONFLICT UPDATE keeping created_at).
- Delete is idempotent.

Concurrency/reliability choices (to match Go SQLite posture as closely as practical):
- WAL mode, synchronous NORMAL, foreign_keys ON, busy_timeout set.
- Writes use explicit transactions (BEGIN IMMEDIATE for write ops).
- Upsert is atomic via INSERT ... ON CONFLICT(session_id) DO UPDATE.

Capacity policy (issue #146: "no live lease evicted silently"):
- If max_leases > 0, creating a NEW lease (no existing row) is refused when
  the number of live leases (expires_at > now) >= max_leases. Re-pinning an
  existing session is allowed (renews/updates that row). Expired leases do not
  count as live; use delete_expired() to reclaim space explicitly if desired.
- A storage error must never be converted into an arbitrary route choice by
  callers; callers fail closed.

This is proof code (deploy/litellm-lease), not production code.
"""
from __future__ import annotations

import os
import sqlite3
from dataclasses import dataclass
from datetime import datetime, timezone
from typing import Optional


DEFAULT_TTL_SECONDS = 24 * 60 * 60
# 0 means unlimited (no capacity cap).
DEFAULT_MAX_LEASES = 0


SCHEMA_SQL = """
PRAGMA journal_mode=WAL;
PRAGMA synchronous=NORMAL;
PRAGMA foreign_keys=ON;

CREATE TABLE IF NOT EXISTS session_leases (
    session_id TEXT PRIMARY KEY,
    alias      TEXT NOT NULL,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    expires_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS session_leases_expires_at ON session_leases (expires_at);
"""


@dataclass
class Lease:
    session_id: str
    alias: str
    created_at: datetime
    updated_at: datetime
    expires_at: datetime

    def validate(self) -> None:
        if not self.session_id or not self.session_id.strip():
            raise ValueError("session_id is required")
        if not self.alias or not self.alias.strip():
            raise ValueError("alias is required")
        for name in ("created_at", "updated_at", "expires_at"):
            val = getattr(self, name)
            if val.tzinfo is None:
                raise ValueError(f"{name} must be timezone-aware (UTC)")
        if not self.expires_at > self.updated_at:
            raise ValueError("expires_at must be after updated_at")
        if self.created_at > self.updated_at:
            raise ValueError("created_at must be <= updated_at")


class LeaseStore:
    """SQLite-backed durable lease store with Go-like semantics."""

    def __init__(self, path: str, busy_timeout_ms: int = 5000, max_leases: int = DEFAULT_MAX_LEASES):
        self.path = path
        self.busy_timeout_ms = busy_timeout_ms
        self.max_leases = max_leases
        self._init_db()

    def _connect(self) -> sqlite3.Connection:
        conn = sqlite3.connect(self.path, timeout=self.busy_timeout_ms / 1000.0, isolation_level=None)
        conn.row_factory = sqlite3.Row
        conn.execute(f"PRAGMA busy_timeout={int(self.busy_timeout_ms)}")
        conn.execute("PRAGMA journal_mode=WAL")
        conn.execute("PRAGMA synchronous=NORMAL")
        conn.execute("PRAGMA foreign_keys=ON")
        return conn

    def _init_db(self) -> None:
        d = os.path.dirname(os.path.abspath(self.path))
        if d and not os.path.exists(d):
            os.makedirs(d, exist_ok=True)
        conn = self._connect()
        try:
            conn.executescript(SCHEMA_SQL)
        finally:
            conn.close()

    @staticmethod
    def _ts(dt: datetime) -> str:
        if dt.tzinfo is None:
            dt = dt.replace(tzinfo=timezone.utc)
        return dt.astimezone(timezone.utc).isoformat().replace("+00:00", "Z")

    @staticmethod
    def _parse_ts(s: str) -> datetime:
        s2 = s.replace("Z", "+00:00")
        dt = datetime.fromisoformat(s2)
        if dt.tzinfo is None:
            dt = dt.replace(tzinfo=timezone.utc)
        return dt.astimezone(timezone.utc)

    def _count_live_leases(self, conn: sqlite3.Connection, now: datetime) -> int:
        cur = conn.execute(
            "SELECT COUNT(*) AS c FROM session_leases WHERE expires_at > ?",
            (self._ts(now),),
        )
        row = cur.fetchone()
        return int(row["c"]) if row else 0

    def get(self, session_id: str, now: Optional[datetime] = None) -> Optional[Lease]:
        """Return stored lease row (even if expired); caller decides liveness."""
        conn = self._connect()
        try:
            cur = conn.execute(
                "SELECT session_id, alias, created_at, updated_at, expires_at FROM session_leases WHERE session_id = ?",
                (session_id,),
            )
            row = cur.fetchone()
            if not row:
                return None
            return Lease(
                session_id=row["session_id"],
                alias=row["alias"],
                created_at=self._parse_ts(row["created_at"]),
                updated_at=self._parse_ts(row["updated_at"]),
                expires_at=self._parse_ts(row["expires_at"]),
            )
        finally:
            conn.close()

    def get_live(self, session_id: str, now: Optional[datetime] = None) -> Optional[Lease]:
        now = now or datetime.now(timezone.utc)
        lease = self.get(session_id)
        if lease is None:
            return None
        if lease.expires_at <= now:
            return None
        return lease

    def save(self, lease: Lease, allow_new: bool = True, now: Optional[datetime] = None) -> None:
        """Upsert lease. New rows refused when max_leases reached (no silent eviction of live leases)."""
        lease.validate()
        now = now or datetime.now(timezone.utc)
        conn = self._connect()
        try:
            conn.execute("BEGIN IMMEDIATE")
            cur = conn.execute("SELECT created_at FROM session_leases WHERE session_id = ?", (lease.session_id,))
            existing = cur.fetchone()
            if existing is None:
                if not allow_new:
                    conn.execute("ROLLBACK")
                    raise ValueError("lease creation not allowed (allow_new=False)")
                if self.max_leases and self.max_leases > 0:
                    live = self._count_live_leases(conn, now)
                    if live >= self.max_leases:
                        conn.execute("ROLLBACK")
                        raise RuntimeError(
                            f"lease capacity exceeded: {live} live >= max_leases={self.max_leases} "
                            "(refusing to create new lease; no live lease evicted)"
                        )
                conn.execute(
                    "INSERT INTO session_leases (session_id, alias, created_at, updated_at, expires_at) VALUES (?, ?, ?, ?, ?)",
                    (lease.session_id, lease.alias, self._ts(lease.created_at), self._ts(lease.updated_at), self._ts(lease.expires_at)),
                )
            else:
                # Keep original created_at (match Go SaveSessionAffinity)
                conn.execute(
                    "UPDATE session_leases SET alias = ?, updated_at = ?, expires_at = ? WHERE session_id = ?",
                    (lease.alias, self._ts(lease.updated_at), self._ts(lease.expires_at), lease.session_id),
                )
            conn.execute("COMMIT")
        except Exception:
            try:
                conn.execute("ROLLBACK")
            except Exception:
                pass
            raise
        finally:
            conn.close()

    def release(self, session_id: str) -> bool:
        """Delete lease. Returns True if a row was deleted (idempotent if False)."""
        conn = self._connect()
        try:
            conn.execute("BEGIN IMMEDIATE")
            cur = conn.execute("DELETE FROM session_leases WHERE session_id = ?", (session_id,))
            deleted = cur.rowcount > 0
            conn.execute("COMMIT")
            return deleted
        except Exception:
            try:
                conn.execute("ROLLBACK")
            except Exception:
                pass
            raise
        finally:
            conn.close()

    def delete_expired(self, now: Optional[datetime] = None) -> int:
        now = now or datetime.now(timezone.utc)
        conn = self._connect()
        try:
            conn.execute("BEGIN IMMEDIATE")
            cur = conn.execute("DELETE FROM session_leases WHERE expires_at <= ?", (self._ts(now),))
            n = cur.rowcount
            conn.execute("COMMIT")
            return int(n)
        except Exception:
            try:
                conn.execute("ROLLBACK")
            except Exception:
                pass
            raise
        finally:
            conn.close()

    def list_all(self) -> list[Lease]:
        conn = self._connect()
        try:
            cur = conn.execute("SELECT session_id, alias, created_at, updated_at, expires_at FROM session_leases ORDER BY session_id")
            out = []
            for row in cur.fetchall():
                out.append(Lease(
                    session_id=row["session_id"],
                    alias=row["alias"],
                    created_at=self._parse_ts(row["created_at"]),
                    updated_at=self._parse_ts(row["updated_at"]),
                    expires_at=self._parse_ts(row["expires_at"]),
                ))
            return out
        finally:
            conn.close()


import os as _os  # for _init_db
if False:
    pass
