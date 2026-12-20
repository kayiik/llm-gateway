"""Shared-cache protocol. A lock directory coordinates all three SDKs."""
import json
import os
from contextlib import contextmanager
import stat
import tempfile
import time
from urllib.parse import urlsplit
import uuid


def read_cache(client):
    path = client.cache_path
    try:
        info = path.lstat()
    except FileNotFoundError:
        return None
    if not stat.S_ISREG(info.st_mode):
        raise ValueError("Offline cache must be a regular file")
    value = json.loads(path.read_text(encoding="utf-8"))
    if not isinstance(value, dict) or value.get("version") != 1 or value.get("cache_owner") != client._cache_owner:
        raise ValueError("Saved snapshot belongs to a different gateway or key")
    return value


@contextmanager
def locked(client):
    path = client.cache_path
    path.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
    lock = path.with_name(path.name + ".lock")
    deadline = time.monotonic() + 2
    while True:
        try:
            lock.mkdir(mode=0o700)
            break
        except FileExistsError as exc:
            if time.monotonic() >= deadline:
                raise RuntimeError("Offline cache unavailable") from exc
            time.sleep(0.01)
    try:
        yield read_cache(client) or {}
    finally:
        lock.rmdir()


def _write(client, snapshot):
    fd, name = tempfile.mkstemp(dir=client.cache_path.parent, prefix=".snapshot-")
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as file:
            json.dump(snapshot, file, separators=(",", ":"))
        os.replace(name, client.cache_path)
    finally:
        try:
            os.unlink(name)
        except FileNotFoundError:
            pass
    with client._lock:
        client._snapshot = snapshot


def replace(client, before, epoch, incoming=None):
    snapshot = dict(version=1, cache_owner=client._cache_owner, generation=uuid.uuid4().hex,
                    selectors={}, targets={}, attempts=0)
    if incoming is None:
        snapshot["revoked"] = True
        with client._lock:
            client._denied = True
            client._revocations += 1
            client._snapshot = snapshot
    else:
        now = int(time.time())
        expiry = incoming.get("expires_at", 0)
        if (incoming.get("version") != 1 or not isinstance(incoming.get("selectors"), dict)
                or not isinstance(incoming.get("targets"), dict) or type(expiry) is not int or expiry < 0):
            raise ValueError("Unsupported client snapshot")
        snapshot.update(fetched_unix=now, expires_at=min(expiry or now + 86400, now + 86400),
                        selectors=incoming["selectors"], targets=incoming["targets"])
    with locked(client) as current:
        # A response that raced an explicit denial must not resurrect old access.
        if incoming is not None and (epoch != client._revocations or current.get("generation") != before.get("generation")):
            raise RuntimeError("Snapshot changed during refresh")
        try:
            _write(client, snapshot)
        except OSError:
            if incoming is None:
                client.cache_path.unlink(missing_ok=True)
            raise
    with client._lock:
        if incoming is not None and epoch == client._revocations:
            client._denied = False
    return snapshot


def offline_snapshot(client):
    value = read_cache(client)
    if client._denied or not value or value.get("revoked") or not value.get("generation"):
        raise RuntimeError("Offline access requires a successful snapshot refresh")
    return value


def reserve(client, snapshot, target_id, stream):
    target = snapshot["targets"][target_id]
    base = target["base_url"]
    try:
        parsed = urlsplit(base)
        hostname = parsed.hostname
    except ValueError:
        raise ValueError("Invalid direct endpoint") from None
    if (not hostname or parsed.username is not None or any(c in base for c in "\\?#")
            or any(ord(c) < 33 for c in base) or
            not (parsed.scheme == "https" or parsed.scheme == "http" and hostname in {"localhost", "127.0.0.1", "::1"})):
        raise ValueError("Invalid direct endpoint or insecure transport")
    if client.allow_direct is not None and client.allow_direct(target_id, target["model"], base) is not True:
        raise RuntimeError("Direct target denied by application policy")
    age, limit = client.max_offline_age, client.max_direct_attempts
    if type(age) is not int or not 1 <= age <= 86400 or type(limit) is not int or not 1 <= limit <= 32:
        raise ValueError("Invalid offline limits")
    with locked(client) as current:
        now = time.time()
        expiry = target.get("expires_at", 0)
        if (client._denied or current.get("revoked") or current.get("generation") != snapshot.get("generation")
                or not 0 <= now - current.get("fetched_unix", 0) < age or not now < current.get("expires_at", 0)
                or type(expiry) is not int or expiry != 0 and now >= expiry):
            raise RuntimeError("Offline authorization expired or changed")
        attempts = current.get("attempts")
        if type(attempts) is not int or not 0 <= attempts < limit:
            raise RuntimeError("Direct attempt limit reached")
        current["attempts"] = attempts + 1
        _write(client, current)
    if client.on_direct_attempt is not None:
        client.on_direct_attempt(dict(target=target_id, dialect=target["dialect"], stream=stream,
                                     attempt=attempts + 1, limit=limit))
