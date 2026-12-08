# Compatibility and upgrading

## Moving an existing installation

Releases and images now come from
[github.com/kayiik/llm-gateway](https://github.com/kayiik/llm-gateway) and
`ghcr.io/kayiik/llm-gateway`. Release numbering restarted with the move, so
builds from before it carry higher version numbers than current releases: take
the current one from the
[latest release](https://github.com/kayiik/llm-gateway/releases/latest), not by
comparing numbers.

State, keys and credentials carry over unchanged. The optional companion daemon
is no longer paired through environment variables: add it as an extension after
the upgrade, as [companion daemon extensions](#companion-daemon-extensions)
describes. Follow the
upgrade for your installation below, offline backup included, and remove
`LLMGW_PROVIDER_ROSTER_URL` wherever it points at a previous feed, such as the
environment, `.env` or `deploy/.env`. Take `deploy/docker-compose.prod.yml` from
a current checkout too, because one from before the move defaults to a previous
feed. The built-in default names the current feed.

The provider roster's revisions restarted with the move. Current releases
record which feed their roster cache came from, and replace a cache written for
another feed on their next refresh, so the cache needs no cleanup. If the
provider roster reports "Roster rollback or conflicting revision rejected."
after the move, the release predates this: update to the latest release.

## Before an upgrade

### Native API policy migration

The prepared-inference implementation changes implicit conversion to explicit
permission. Before adopting a build containing this change, check the actual
upstream API behind each selector and each client entrypoint:

- Exact targets and bare aliases default native-only. For an intended direct
  cross-API call, send `X-LLMGW-Compatibility: allow` on that request.
- For clients sharing a named route, configure its canonical `ingress` list and
  `allow_adaptation: true` only where conversion is intended. Include all needed
  paths, such as Messages token counting. Existing routes without these fields
  remain native-only; a client header cannot broaden them.
- `force_api_support` no longer grants compatibility authorization. Transparent
  mode remains stronger and cannot be combined with adaptation permission.
- A native member is assessed independently of other route members. A mixed
  chain does not force its native member through a lossy translation.

Use the playground and hermetic client checks to validate the declared route.
A conversion refusal requires a compatible request/target or a deliberate route
policy change, rather than automatic field removal. See the
[API contract](API.md#native-and-compatible-execution) and
[endpoint configuration](CONFIGURATION.md#endpoints).

### Upgrade preparation

1. Schedule maintenance, drain traffic, and stop all gateway writers.
2. Check the installed binary's `llmgw --help` and use its built-in backup if
   it lists one. Otherwise archive the entire stopped state volume, including
   SQLite WAL/SHM, configuration, secrets and caches.
3. Record the current image digest or binary checksum.
4. Keep `LLMGW_CREDENTIAL_ENCRYPTION_KEY` available from the secret store.
5. Read the release notes for storage and compatibility changes.

Retain the same deployment environment, state mounts and any configured external
config/database/cache paths. Preserve the original snapshot unchanged and test
extraction separately. Do not start the new binary on original state to make a
backup. The operations runbook details [backups](OPERATIONS.md#backup-contents)
and [rollback](OPERATIONS.md#rollback).

Database migrations are idempotent and recorded in `schema_migrations` and
`control_metadata`. A binary refuses to inspect/restore a backup whose schema is
newer than it supports, and refuses to open a `gateway.db` that a newer release
has migrated: run that release, or [roll back](#rollback) to the pre-upgrade
snapshot.

Source-usage evidence adds a nullable column to recorded requests. Existing rows
remain without evidence rather than gaining synthetic measured zeros. The
migration is additive, but an older binary may refuse the newer database schema;
retain the pre-upgrade backup for rollback as described above.

## Standalone image installation

Use this for the [published-image quickstart](QUICKSTART.md#docker-compose),
not the repository's source-build Compose file. The quickstart pins an exact
image version, `ghcr.io/kayiik/llm-gateway:<VERSION>`; select the next one from
the [release notes](https://github.com/kayiik/llm-gateway/releases/latest).

1. Complete the offline backup checklist above with the **installed** image.
   Keep the original snapshot outside the state volume and automatic retention.
2. Preserve the installation folder, `compose.yaml`, `.env`, project name and
   `state:/state` volume. Keep the original administrator and encryption keys;
   do not run the key generator again. Remove stale shell overrides.
3. Change only `image:` in `compose.yaml` to the chosen published version/digest.
4. From that same installation folder (POSIX or PowerShell):

```bash
docker compose pull gateway
docker compose up -d gateway
```

No clone, `--build`, image override file or `LLMGW_IMAGE` variable is involved.
The standalone recipe reads `.env` automatically. Check startup logs, the
running version, `/health`, authenticated administrator state and intended
provider access before restoring traffic. Keep the prior image and snapshot
until acceptance; [rollback](#rollback) restores the matching old state as well.

## Native binary installation

After the same offline backup, download and verify the replacement archive from
the selected release. Stop the old process before replacing its executable.
Start with the same saved keys and absolute state/config paths, using
`llmgw serve` (or `.\llmgw.exe serve` on Windows). Do not accidentally start
against the maintenance user's default `~/.llmgw`. Preserve the old binary and
original snapshot together for rollback.

## Production Compose deployment

The TLS starting point in [`deploy/`](../deploy/DEPLOY.md) runs the image that
`LLMGW_IMAGE` names; Compose stops with an error while it is unset. After the
same offline backup, keep the Compose project, `deploy/.env`, state directory
and any private overrides, and record the current `LLMGW_IMAGE` value for
rollback. Change only that value in `deploy/.env` to the selected published
version or digest, then from the repository root:

```bash
docker compose -f deploy/docker-compose.prod.yml pull gateway
docker compose -f deploy/docker-compose.prod.yml up -d gateway
```

Check the running version and run `deploy/smoke.sh` before restoring traffic.
[Rollback](#rollback) restores the snapshot and the recorded image.

## Developers: source installation

For the [root source Compose recipe](QUICKSTART.md#developers-from-source), back
up offline first, select the intended source tag in the **same clone**, and
preserve its private `.env`, `config.local.yaml`, project name and `llmgw-state`
volume. Do not copy the example config over existing configuration. Its port
variable is `LLMGW_HOST_PORT=127.0.0.1:8787`, not standalone `LLMGW_PORT`.
After clearing stale shell overrides, rebuild from that clone:

```bash
docker compose --env-file .env up -d --build
```

## Companion daemon extensions

The gateway no longer reads `LLMGW_EXTENSION_URL` or `LLMGW_EXTENSION_SECRET`.
An optional companion daemon is added as an **extension** instead: an address and a shared secret that the
gateway stores encrypted. Until it is added, the providers it serves report that
no extension serves them, and while either variable is still set the gateway
logs a startup warning.

An installation that used the daemon, after the offline backup and the upgrade
above:

1. Note the two values; an unset `LLMGW_EXTENSION_URL` meant
   `http://127.0.0.1:18888`. Then remove both variables wherever they are set:
   the environment, `.env`, `deploy/.env`, and any Compose file that passes them
   through.
2. Keep `LLMGW_CREDENTIAL_ENCRYPTION_KEY` set; the gateway stores the secret
   only encrypted.
3. Add the daemon on the console's **Providers** page, under **Extensions → Add
   extension**, with that address and secret, or with the admin API:

```bash
curl -fsS https://<gateway-host>/admin/api/extensions \
  -H "Authorization: Bearer <administrator key>" \
  -H 'Content-Type: application/json' \
  -d '{"name": "Companion daemon", "url": "<the old LLMGW_EXTENSION_URL>", "secret": "<the old LLMGW_EXTENSION_SECRET>"}'
```

4. Check the extension. Its `/extension/v1/info` declaration reports its actual
   providers, native APIs and sign-in methods. Implementation release numbers
   are informational and are not compared across independently built extensions.

With one extension, every provider the daemon serves uses it. With several, each
provider names the extension that serves it, and adding a second extension keeps
the existing providers with the first. A rollback to a release from before
extensions needs the two variables again.

## Current compatibility aliases

| Deprecated | Replacement |
| --- | --- |
| `categories:` YAML key | `endpoints:` |
| `POST /admin/api/categories` | `POST /admin/api/endpoints` |
| `DELETE /admin/api/categories/{name}` | `DELETE /admin/api/endpoints/{name}` |
| `categories` in admin state | `endpoints` |
| `supported_endpoints` on model rows | `supported_surfaces` |

No removal release is scheduled. New integrations should use the replacement.
When both `endpoints` and `categories` exist in YAML, `endpoints` wins and they
are not merged.

## Deprecated behavior

The static administrator keys, `LLMGW_API_KEY` and `LLMGW_API_KEYS`, are
refused on `/v1/*` by default; when accepted they carry no key or project
policy and quotas. That use is deprecated: give every client a gateway-issued
project key. The first `/v1` request each static key authenticates logs a
warning naming the key's fingerprint, and with `LLMGW_ACCESS_LOG=json` every
such request is logged with `caller` `admin_key` and that `key_fingerprint`.
Set `LLMGW_ADMIN_KEYS_ON_DATA_PLANE=true` to keep accepting them while
clients move. The per-caller rate limit also defaults on now:
`LLMGW_RATE_LIMIT_PER_MINUTE=120` admits 120 data-plane requests per minute
from one caller; set `0` to turn it off, or raise it if a single client
legitimately bursts past it.

## Breaking compatibility already in effect

Endpoint pseudo-model rows use `owned_by: "endpoint"`. Clients that previously
matched `owned_by: "category"` must accept the new value.

Catalog cache entries carry a schema version. Entries from an incompatible cache
schema are discarded and rediscovered rather than reinterpreted.

The Copilot device-login routes, `POST /admin/api/copilot/login/start`,
`/login/poll` and `/logout`, and the `login/start` and `login/poll` routes under
`/admin/api/principals/{id}/copilot` and `/user/api/copilot`, are removed, as is
the `copilot` object of the admin state. They only answered that Copilot signs
in through the companion daemon, which the OAuth connection routes reach.
`DELETE /admin/api/principals/{id}/copilot` and `DELETE /user/api/copilot` still
revoke a Copilot connection.

`GET /admin/api/state` no longer lists `keys` and `principals`. It reports how
many there are in `counts`, and names the first active person by name as
`default_owner`. Read keys from `GET /admin/api/keys` and principals from
`GET /admin/api/principals`, which now answers a page at a time, 50 by default
and at most 200, with the `total` its filters select; step `offset` to read
every principal.

## Legacy state migration

On startup, applicable old state is migrated:

- plaintext legacy `keys.json` imports into hashed gateway keys and is removed
  only after a successful transaction;
- legacy `usage.db` history can be copied into `gateway.db` and current quota
  counters rebuilt;
- older provider-credential structures migrate into named connections;
- configured system credentials seed missing encrypted connections and replace
  the connections they seeded when the configured key changes; a connection
  saved through the console or API is never overwritten;
- with credential encryption configured, `secrets.json` entries move into
  encrypted system connections as described in
  [persistence](CONFIGURATION.md#persistence-and-console-saves), and the file is
  deleted once empty.

Without credential encryption, `secrets.json` remains a plaintext
compatibility/config seed and must be protected.

## Console compatibility

`/admin` redirects to `/console`. `/portal` serves owner mode. The old documents
at `/admin-legacy` and `/portal-legacy` have been removed and those paths now
return `404`; use `/console` and `/portal` instead. The old admin document kept
the administrator key in the browser's local storage as `llmgw_key`. Nothing
reads it any more: clear the gateway site's data in browsers that used it.

## Rollback

Storage rollback means restoring the original pre-upgrade snapshot to an empty
replacement volume/directory and running the matching previous binary/image.
Include original WAL files and external state, ownership/permissions, deployment
environment and encryption key. Never overlay the snapshot onto migrated state
or run the old image against the migrated database. There is no supported database
downgrade; rollback loses writes made after the snapshot.

Use exact image versions/digests; the release workflow does not depend on a
floating `latest` tag.
