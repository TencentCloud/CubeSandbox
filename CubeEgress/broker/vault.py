"""Operator API. The database and the key clients never enter the guest."""

import json
import re
import sqlite3
import time
from contextlib import contextmanager

from .identity import refresh
from .kms import credential_aad

HOST = re.compile(r"(?=.{1,253}$)(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z][a-z0-9-]{0,62}")
LIMITS = {"upload": 2 << 30, "download": 8 << 30}


def allowed(pattern, host):
    return (
        pattern == "*"
        or pattern == host
        or (pattern.startswith("*.") and host.endswith(pattern[1:]))
    )


class Vault:
    def __init__(self, path, envelope, issuer=None):
        self.path, self.envelope, self.issuer = path, envelope, issuer
        with self.transaction() as db:
            db.executescript("""
            CREATE TABLE IF NOT EXISTS credentials(
              workspace TEXT, name TEXT, version INTEGER, blob BLOB,
              PRIMARY KEY(workspace, name));
            CREATE TABLE IF NOT EXISTS sessions(
              sandbox TEXT PRIMARY KEY, generation TEXT UNIQUE, workspace TEXT,
              bindings TEXT, expires INTEGER, upload INTEGER DEFAULT 0, download INTEGER DEFAULT 0);
            CREATE TABLE IF NOT EXISTS events(
              ts INTEGER DEFAULT (unixepoch()), workspace TEXT, name TEXT,
              version INTEGER, operation TEXT, generation TEXT);
            """)

    @contextmanager
    def transaction(self):
        db = sqlite3.connect(self.path, timeout=15)
        try:
            with db:
                db.execute("BEGIN IMMEDIATE")
                yield db
        finally:
            db.close()

    def _store(self, db, workspace, name, version, record, operation):
        blob = (
            None
            if record is None
            else self.envelope.seal(
                json.dumps(record).encode(), credential_aad(workspace, name, version)
            )
        )
        db.execute(
            "INSERT OR REPLACE INTO credentials VALUES (?,?,?,?)", (workspace, name, version, blob)
        )
        db.execute(
            "INSERT INTO events(workspace,name,version,operation) VALUES(?,?,?,?)",
            (workspace, name, version, operation),
        )

    def put(self, workspace, name, record):
        """Create/rotate a credential; passing None archives it and removes bindings."""
        if not all(re.fullmatch(r"[\w.-]{1,128}", v) for v in (workspace, name)):
            raise ValueError("invalid credential identifier")
        if record is not None:
            hosts = record["allowed_hosts"]
            locations = record.get("injection_location", {"header": True})
            if (
                not isinstance(hosts, list)
                or not hosts
                or not all(h == "*" or HOST.fullmatch(h.removeprefix("*.")) for h in hosts)
                or not isinstance(locations, dict)
                or locations.keys() - {"header", "body"}
                or not all(type(v) is bool for v in locations.values())
                or not any(locations.values())
                or len(record.get("value", "").encode()) > 4096
                or record["kind"]
                not in ("wag", "mcp_oauth", "environment_variable", "github_repository")
            ):
                raise ValueError("invalid credential policy")
            if record["kind"] == "github_repository" and (
                hosts != ["github.com"] or not locations.get("header")
            ):
                raise ValueError("repository credentials require github.com and header access")
        with self.transaction() as db:
            row = db.execute(
                "SELECT version FROM credentials WHERE workspace=? AND name=?", (workspace, name)
            ).fetchone()
            if record is None:
                db.execute(
                    "DELETE FROM sessions WHERE workspace=? AND EXISTS "
                    "(SELECT 1 FROM json_each(bindings) WHERE value=?)",
                    (workspace, name),
                )
            self._store(
                db,
                workspace,
                name,
                row[0] + 1 if row else 1,
                record,
                "archive" if record is None else "rotate" if row else "create",
            )

    def archive(self, workspace):
        with self.transaction() as db:
            db.execute("DELETE FROM sessions WHERE workspace=?", (workspace,))
            for name, version in db.execute(
                "SELECT name,version FROM credentials WHERE workspace=?", (workspace,)
            ).fetchall():
                self._store(db, workspace, name, version + 1, None, "archive")

    def close(self, sandbox, generation):
        with self.transaction() as db:
            db.execute(
                "DELETE FROM sessions WHERE sandbox=? AND generation=?", (sandbox, generation)
            )

    def events(self, workspace, after=0):
        """Export only structured fields; never export request or provider text."""
        with self.transaction() as db:
            db.row_factory = sqlite3.Row
            return [
                dict(row)
                for row in db.execute(
                    "SELECT rowid AS id,ts,name,version,operation,generation FROM events "
                    "WHERE workspace=? AND rowid>? ORDER BY rowid LIMIT 500",
                    (workspace, after),
                )
            ]

    @staticmethod
    def session(db, sandbox, generation):
        row = db.execute(
            "SELECT workspace, bindings FROM sessions WHERE sandbox=? AND generation=? "
            "AND expires>?",
            (sandbox, generation, int(time.time())),
        ).fetchone()
        if not row:
            raise PermissionError("inactive session")
        return row[0], json.loads(row[1])

    def charge(self, sandbox, generation, direction, count):
        limit = LIMITS[direction]
        with self.transaction() as db:
            if (
                count < 0
                or not db.execute(
                    f"UPDATE sessions SET {direction}={direction}+? WHERE sandbox=? AND generation=? "
                    f"AND expires>? AND {direction}<=?",
                    (count, sandbox, generation, int(time.time()), limit - count),
                ).rowcount
            ):
                raise PermissionError("inactive session or transfer quota exceeded")

    @contextmanager
    def request(self, sandbox, generation, host):
        if not HOST.fullmatch(host):
            raise PermissionError("invalid destination")
        with self.transaction() as db:
            workspace, bindings = self.session(db, sandbox, generation)
            cache = {}
            issued = set()

            def resolve(token, location):
                name = bindings.get(token)
                if name is None:
                    return None
                if name not in cache:
                    version, blob = db.execute(
                        "SELECT version,blob FROM credentials WHERE workspace=? AND name=?",
                        (workspace, name),
                    ).fetchone()
                    cache[name] = (
                        version,
                        json.loads(
                            self.envelope.open(blob, credential_aad(workspace, name, version))
                        ),
                    )
                version, record = cache[name]
                if not any(allowed(h, host) for h in record["allowed_hosts"]):
                    return None
                if not record.get("injection_location", {"header": True}).get(location):
                    return None
                if (record["kind"] == "github_repository") != (token == "git"):
                    raise PermissionError("wrong credential kind")
                if token == "git" and record.get("expires_at", float("inf")) <= time.time():
                    raise PermissionError("expired repository credential")
                if token != "git" and name not in issued:
                    updated = refresh(
                        record,
                        now=int(time.time()),
                        subject=f"{workspace}:{generation}",
                        issue=self.issuer,
                    )
                    if record["kind"] != "wag" and updated != record:
                        version += 1
                        self._store(db, workspace, name, version, updated, "refresh")
                        # The issuer may already have invalidated the old refresh
                        # token. A later malformed field must not undo rotation.
                        db.commit()
                        db.execute("BEGIN IMMEDIATE")
                        self.session(db, sandbox, generation)
                        for key, (expected, _) in cache.items():
                            current = db.execute(
                                "SELECT version FROM credentials WHERE workspace=? AND name=?",
                                (workspace, key),
                            ).fetchone()
                            if current != (version if key == name else expected,):
                                raise PermissionError("credential changed during renewal")
                    cache[name] = (version, updated)
                    record = updated
                value = record["value"]
                if not 1 <= len(value.encode()) <= 4096:
                    raise PermissionError("invalid credential size")
                if name not in issued:
                    db.execute(
                        "INSERT INTO events(workspace,name,version,operation,generation) VALUES(?,?,?,?,?)",
                        (workspace, name, version, location, generation),
                    )
                    issued.add(name)
                return record if token == "git" else value

            yield resolve
