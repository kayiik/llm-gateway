import { lstat, mkdir, open, readFile, rename, rmdir, unlink } from "node:fs/promises";
import { dirname, join } from "node:path";
import { randomUUID } from "node:crypto";
import { setTimeout as wait } from "node:timers/promises";

export async function readCache(client) {
  let info;
  try { info = await lstat(client.cachePath); }
  catch (error) { if (error.code === "ENOENT") return null; throw error; }
  if (!info.isFile()) throw new Error("Offline cache must be a regular file");
  const value = JSON.parse(await readFile(client.cachePath, "utf8"));
  if (value?.version !== 1 || value.cache_owner !== client.cacheOwner)
    throw new Error("Saved snapshot belongs to a different gateway or key");
  return value;
}

// The other SDKs use the same atomic directory lock. Never steal a crashed
// writer's lock or silently switch to an in-memory counter.
async function update(client, fn) {
  const lock = client.cachePath + ".lock";
  const dir = dirname(client.cachePath);
  await mkdir(dir, { mode: 0o700, recursive: true });
  const until = performance.now() + 2000;
  for (;;) {
    try { await mkdir(lock, { mode: 0o700 }); break; }
    catch (error) {
      if (error.code !== "EEXIST" || performance.now() >= until) throw new Error("Offline cache unavailable");
      await wait(10);
    }
  }
  try {
    const next = fn(await readCache(client) ?? {});
    const temp = join(dir, ".snapshot-" + randomUUID());
    try {
      const file = await open(temp, "wx", 0o600);
      try { await file.writeFile(JSON.stringify(next)); }
      finally { await file.close(); }
      await rename(temp, client.cachePath);
    } catch (error) {
      if (next.revoked) await unlink(client.cachePath).catch(() => {});
      throw error;
    } finally { await unlink(temp).catch(() => {}); }
    client.snapshot = next;
    return next;
  } finally { await rmdir(lock); }
}

function object(value) { return value && typeof value === "object" && !Array.isArray(value); }

export async function replace(client, before, epoch, incoming) {
  const snapshot = { version: 1, cache_owner: client.cacheOwner, generation: randomUUID(),
    selectors: {}, targets: {}, attempts: 0 };
  if (incoming === undefined) {
    snapshot.revoked = true;
    client.revocations++;
    client.denied = true;
    client.snapshot = snapshot;
  } else {
    const now = Math.floor(Date.now() / 1000);
    const expires = incoming.expires_at ?? 0;
    if (incoming.version !== 1 || !object(incoming.selectors) || !object(incoming.targets) ||
        !Number.isSafeInteger(expires) || expires < 0) throw new Error("Unsupported client snapshot");
    Object.assign(snapshot, { fetched_unix: now, expires_at: Math.min(expires || now + 86400, now + 86400),
      selectors: incoming.selectors, targets: incoming.targets });
  }
  const saved = await update(client, current => {
    if (incoming !== undefined && (client.revocations !== epoch || current.generation !== before?.generation))
      throw new Error("Snapshot changed during refresh");
    return snapshot;
  });
  if (incoming !== undefined && epoch === client.revocations) client.denied = false;
  return saved;
}

export async function offlineSnapshot(client) {
  const value = await readCache(client);
  if (client.denied || !value?.generation || value.revoked) throw new Error("Offline access requires a successful snapshot refresh");
  return value;
}

export async function reserve(client, snapshot, id, stream) {
  const target = snapshot.targets[id], base = target.base_url;
  let url;
  try { url = new URL(base); } catch { throw new Error("Invalid direct endpoint"); }
  if (!url.hostname || url.username || url.password || /[\\?#\x00-\x20]/.test(base) ||
      !(url.protocol === "https:" || (url.protocol === "http:" && ["127.0.0.1", "[::1]", "localhost"].includes(url.hostname))))
    throw new Error("Invalid direct endpoint or insecure transport");
  if (client.allowDirect && client.allowDirect(id, target.model, base) !== true)
    throw new Error("Direct target denied by application policy");
  const { maxOfflineAgeSeconds: age, maxDirectAttempts: limit } = client;
  if (!Number.isSafeInteger(age) || age < 1 || age > 86400 || !Number.isSafeInteger(limit) || limit < 1 || limit > 32)
    throw new Error("Invalid offline limits");
  const reserved = await update(client, current => {
    const now = Date.now() / 1000, expiry = target.expires_at ?? 0;
    if (client.denied || current.revoked || current.generation !== snapshot.generation || !Number.isSafeInteger(current.fetched_unix) ||
        now < current.fetched_unix || now >= current.fetched_unix + age || !Number.isSafeInteger(current.expires_at) ||
        now >= current.expires_at || !Number.isSafeInteger(expiry) || (expiry !== 0 && now >= expiry))
      throw new Error("Offline authorization expired or changed");
    if (!Number.isSafeInteger(current.attempts) || current.attempts < 0 || current.attempts >= limit)
      throw new Error("Direct attempt limit reached");
    current.attempts++;
    return current;
  });
  if (client.onDirectAttempt) await client.onDirectAttempt({
    target: id, dialect: target.dialect, stream, attempt: reserved.attempts, limit });
}
