# Configuration reference

llm-gateway combines built-in defaults, a YAML configuration file, and
`LLMGW_*` environment overrides.

## Precedence

Configuration resolves in this order:

1. built-in defaults;
2. `LLMGW_CONFIG`, or `<state>/config.yaml` when unset;
3. environment overrides.

Anonymous-provider automation is the deliberate exception: the environment is
the deployment default, and an administrator can persist an explicit On or Off
override in `gateway.db`. Selecting **Use deployment default** removes that UI
override.

`LLMGW_STATE_DIR` defaults to `~/.llmgw`. `LLMGW_CONFIG_SEED` is copied to the
configured path only when that path does not yet exist. Local Compose uses this
to turn a read-only repository example into writable volume state.

A missing configuration file means the built-in defaults, while a file that
cannot be read or parsed, or a seed that cannot be read, parsed, or copied, stops
startup with an error naming the file and YAML line, and administration saves
refuse to overwrite such a file.

## YAML structure

### Providers

Each configured provider instance has an operator-chosen ID:

```yaml
providers:
  local-chat:
    type: ollama
    base_url: http://127.0.0.1:11434

  hosted-chat:
    type: openai_compatible
    registry_id: openrouter
    base_url: https://openrouter.ai/api/v1
    api_key: ${ENV:OPENROUTER_API_KEY}
    timeout: 120
    force_api_support: false
```

Supported fields depend on the runtime type:

| Field | Meaning |
| --- | --- |
| `type` | Built-in transport such as `openai_compatible`, `anthropic`, `ollama`, or `vertex_ai`; with `extension`, the exact provider ID advertised by that extension. |
| `registry_id` | Optional curated integration whose defaults and onboarding metadata describe this instance. |
| `extension` | ID of a saved extension. Its discovery declaration supplies this provider's transport, native APIs and credential requirements. |
| `base_url` | Provider API base URL. Private/LAN addresses are allowed by design. |
| `api_key` | Literal or `${ENV:NAME}` reference. Environment references are recommended; never commit literal secrets. |
| `timeout` | Seconds a provider request waits for its response to begin, and then between two reads of the response. An answer that keeps arriving is never cut, however long it runs; one that sends nothing for this long fails. A provider the optional companion daemon serves passes it to the daemon, which applies it to the provider's answer; without one, such a provider waits 300 seconds, and a `github_copilot` provider `LLMGW_GITHUB_COPILOT_TIMEOUT_SECONDS`. |
| `region` | Provider region, used by Bedrock. |
| `project` | Cloud project, used by Vertex AI. |
| `location` | Cloud location, used by Vertex AI. |
| `vertex_request_type` | Optional Vertex invocation mode: `default`, `paygo`, or `dedicated`. Unset preserves Google's default routing; `dedicated` requires matching provisioned throughput and does not fall back. |
| `vertex_openai_chat` | Set to `true` on a Vertex service-account provider to use Google's OpenAI-compatible endpoint for Chat Completions. Defaults to `false`. |
| `default_voice` | Default voice for speech providers. |
| `disabled` | Keep the instance configured while removing it from routing. |
| `force_api_support` | Legacy narrow catalog-driven endpoint rewrite. Does not authorize compatibility or override a native-only request/route. |
| `usage_limits` | Optional local dispatch RPM and observed daily/monthly token thresholds, with additional exact model-ID limits below. |

With credential encryption configured, startup copies a provider's `api_key`
into an encrypted system connection, which resolution then prefers. When the
value changes, in YAML or in the variable an `${ENV:NAME}` reference names, the
next start replaces that copy, so a rotated key takes effect after a restart.
Removing the value leaves the copy in place. A key saved for the provider through
the console or API is never replaced from configuration, and a revoked system
connection is not restored.

The curated integration matrix is in [`PROVIDERS.md`](PROVIDERS.md).

#### Local provider/model usage limits

```yaml
providers:
  hosted-chat:
    type: openai_compatible
    base_url: https://provider.example.invalid/v1
    usage_limits:
      rpm: 60
      daily_tokens: 1000000
      monthly_tokens: 20000000
      models:
        example-model:
          rpm: 20
          daily_tokens: 250000
```

All thresholds are non-negative integers; zero/omission is unlimited. Provider
thresholds cover the instance across callers/models; model thresholds additionally
apply to that exact upstream model ID, not a route name. Both must admit a dispatch.
The admin provider upsert accepts the same `usage_limits` object. Omitting it
preserves saved limits; `{}` clears them. In the administrator console, open a
configured provider and expand **Usage limits** to edit provider-wide and exact-model
thresholds. This uses `PATCH /admin/api/providers/{id}/usage-limits` with a
`{"usage_limits": {...}}` body; it does not repost credentials or provider bindings.

This first increment gates **prepared inference** (Chat, Responses, Messages and
other operations using the prepared execution pipeline). Separate legacy media,
video-job polling and realtime/session transports are not covered by these counters.
It is not a provider-account or billing ceiling.

Each admitted target dispatch attempt, including retries and upstream refusals, consumes a
request slot atomically before dispatch. An exhausted target returns a local 429
and can advance an eligible ordered route, without another logical product-key
request debit, same-target retry or provider-health penalty. Storage failures are
terminal rather than an excuse to replay inference. Existing selected-stream
commitment is unchanged.
Admission is not proof that the upstream received the request.

Daily/monthly token thresholds settle qualified source totals (or available
input/output components), including observed failed attempts, once after completion
or stream termination. Invalid, synthetic and unknown counts are not measured zero;
unobserved usage is not estimated for enforcement. These are observed lower-bound
counters, not complete upstream balance reports. In-flight requests can overshoot
token thresholds. Windows are UTC calendar minutes/days/months, attributed to
admission time, and persist in the gateway SQLite state. Enabling limits begins
local tracking; it does not import historical provider usage. No upstream allowance
collector is required or automatically invoked.

The configured provider page also shows **Upstream allowance**, separately from
Gateway-enforced limits. **Refresh allowance** reads the selected account's optional
control-plane evidence. The first reader supports Antigravity's best-effort model
fractions/reset times through its configured extension; it does not call inference,
refresh tokens, or turn a fraction into a token balance. Unsupported or failed
collection stays unknown and does not change inference or local limit enforcement.
Cached observations expire after at most 15 minutes, or an earlier reported reset.
The model, source, confidence and observation/reset times remain visible; a reported
zero is distinct from missing data. No automatic polling is enabled.

Administrator refresh uses `POST /admin/api/connections/{id}/quota/refresh`; signed-in
users can refresh their own active connection through
`POST /user/api/connections/{id}/quota/refresh`. The response contains
`status: observed|unknown|unsupported` and the existing authorized `quota_advisories`.
Requests use the stored connection and credential revision; the body cannot select
another owner or supply a replacement credential. Revocation/rotation during a
request discards its result. Unknown/failed collection preserves existing cache age.

### Endpoints

`endpoints` is the canonical name for ordered failover chains:

```yaml
endpoints:
  coding:
    failover:
      - { provider: hosted-chat, model: <hosted-model-id> }
      - { provider: local-chat, model: <local-model-id> }
```

The deprecated `categories` key still loads when `endpoints` is absent. When both
are present, `endpoints` wins and the maps are not merged.

A member can instead reference another route's ordered model list:

```yaml
endpoints:
  coding:
    failover:
      - { provider: hosted-chat, model: <hosted-model-id> }
  coding-with-local:
    failover:
      - { route: coding }
      - { provider: local-chat, model: <local-model-id> }
```

References expand in place, preserving order, duplicates and each leaf's
`allow_unverified` flag. Child edits take effect on subsequent requests; references
remain references when saved. The requested **outer route** supplies the API
contract and route grant. Referencing a child neither grants direct access to it
nor inherits its ingress/adaptation policy. Provider and credential checks still
apply to every expanded target.

Use either `route` or `provider`/`model` in a member, never both. Missing references,
cycles and ambiguous case-insensitive names are rejected. Exact names take
precedence; otherwise a unique case-insensitive match is accepted. Expansion is
bounded to 4,096 leaves and 128 nested routes. A referenced route cannot be deleted
until its references are removed. Console editing supports both member kinds.

Administration saves reject known, disjoint operation families such as chat and
video generation. Tools/streaming differences and unknown capabilities produce
advice instead of blocking the save. Route discovery presents the first eligible
member's capabilities; that is not a guarantee that every fallback can handle
them. Request-time checks remain authoritative and never strip requested features.

An endpoint without an API contract admits matching actual-native members only.
To permit assessed adaptation, declare both the accepted entrypoints and the
permission explicitly:

```yaml
endpoints:
  compatible-coding:
    ingress:
      - /v1/chat/completions
      - /v1/responses
      - /v1/messages
    allow_adaptation: true
    failover:
      - { provider: hosted-chat, model: <hosted-model-id> }
```

Nonempty `ingress` restricts native and adapted calls to those canonical paths.
An omitted/false `allow_adaptation` grants no conversion permission, even with a
matching ingress. Request compatibility `allow` cannot broaden the route;
`deny` removes adapting candidates. Unknown or duplicate paths, invalid types,
and adaptation without an ingress declaration are rejected on load/save.

Other accepted paths are `/v1/messages/count_tokens`, `/v1/embeddings`,
`/v1/audio/transcriptions`, `/v1/audio/speech`, `/v1/images/generations`, and
`/v1/videos/generations`, `/v1/realtime/calls`, and `/v1/realtime`. WebRTC signaling
and WebSocket ingress are independent permissions. Include token counting when
a client's route needs it;
a Chat-only declaration does not permit it. Declaring a path does not add that
operation to an otherwise incapable provider. Console route editing and both
endpoint administration API aliases retain these fields.

### Provider resilience

The configuration loader applies the YAML `policies` block at startup. Defaults
apply to every provider unless an exact provider ID has an entry under
`policies.overrides`. Administration saves persist these values without exposing
credentials. Supported fields include `retry_max_attempts`, retry backoff values,
`circuit_failure_threshold`, and `circuit_cooldown_seconds`. Each retry waits a
random time up to the configured exponential backoff. Circuit counters and
cooldown state remain process-local and reset on restart.

Use the supported provider and endpoint fields in the
[released example configuration](../llmgw.config.example.yaml). Endpoint failover
is separate from retries within a provider; see [routing](ROUTING.md).

### Legacy savings ledger

`gateway.db` is the authoritative usage store. The older synchronous savings
ledger is disabled by default:

```yaml
savings:
  enabled: false
  # db_path: /absolute/path/to/usage.db
  # baseline_model: provider/model
```

Enable it only for compatibility. Its configured database is included in built-in
backups and pruned with the usage-retention window.

`savings.price_catalog` prices models the built-in price table gets wrong or
does not know. It applies to every usage record, including the cost counted
against cost quotas in `gateway.db`, whether or not the ledger is enabled:

```yaml
savings:
  price_catalog:
    <served-model-id>:   # model ID as the provider served it, without the provider prefix
      input: 0.15        # US dollars per million input tokens
      output: 0.60       # US dollars per million output tokens
```

An entry replaces the built-in price for exactly that model ID. Both prices are
required and must be numbers of zero or more; a catalog that breaks this stops
startup with an error naming the model.

## Environment variables

### Server and state

| Variable | Default | Purpose |
| --- | --- | --- |
| `LLMGW_HOST` | `127.0.0.1` | Listen host. Containers set `0.0.0.0` and publish loopback or place a proxy in front. |
| `LLMGW_PORT` | `8787` | Listen port. |
| `LLMGW_MAX_REQUEST_BODY_BYTES` | `67108864` | Largest request body accepted, in bytes; a larger one is refused with `413`. Values below `1048576` are raised to it, and invalid values use the default. |
| `LLMGW_SHUTDOWN_TIMEOUT_SECONDS` | `25` | Whole seconds a stop (SIGINT or SIGTERM) gives requests in flight, streams included, to finish before closing them; `0` closes them at once. A second signal exits immediately. |
| `LLMGW_RATE_LIMIT_PER_MINUTE` | `120` | Most data-plane requests one caller may start in a UTC minute on this process: a gateway-issued or external key, the static administrator key, or local mode. A request over it is refused with `429` and a `Retry-After` until the next minute. It applies on top of [key and project quotas](MULTI_USER.md#policy-and-quotas), is kept in memory, and counts per process. `0` turns it off. Also YAML `rate_limit_per_minute`. |
| `LLMGW_STATE_DIR` | `~/.llmgw` | Writable state directory. |
| `LLMGW_CONFIG` | `<state>/config.yaml` | Writable runtime configuration path. |
| `LLMGW_CONFIG_SEED` | unset | Read-once seed copied only when `LLMGW_CONFIG` is missing. |
| `LLMGW_API_KEY` | unset | Static recovery/administrator key for the console and `/admin/api/*`. `/v1/*` refuses it by default; see `LLMGW_ADMIN_KEYS_ON_DATA_PLANE`. When accepted it carries no key or project allowlists and quotas; give clients gateway-issued project keys instead. |
| `LLMGW_API_KEYS` | unset | Comma-separated additional administrator keys, each with the same powers as `LLMGW_API_KEY`. Entries are used verbatim, so do not add spaces. When any are set, the gateway logs a startup warning with their count, never their values. |
| `LLMGW_ADMIN_KEYS_ON_DATA_PLANE` | `false` | Whether `/v1/*` accepts the static administrator keys. Accepting them is deprecated and off by default; set `true` only while clients still need to move to project keys. The first `/v1` request each key authenticates logs a warning naming the key's fingerprint, so its clients can be moved to project keys first. `false` refuses them there with `403`; the console and `/admin/api/*` still accept them. Also YAML `admin_keys_on_data_plane`. |
| `LLMGW_EXTERNAL_KEYS_FILE` | unset | Opt in to a reloadable version-1 JSON gateway-key document. |
| `LLMGW_EXTERNAL_KEYS_URL` | unset | Opt in to a reloadable version-1 JSON gateway-key endpoint; supports ETag/304. |
| `LLMGW_EXTERNAL_KEYS_HTTP_TOKEN` | unset | Optional bearer credential for the external key endpoint. |
| `LLMGW_EXTERNAL_KEYS_REFRESH_INTERVAL` | `30s` | File/HTTP key snapshot refresh interval. |
| `LLMGW_EXTERNAL_KEYS_HTTP_TIMEOUT` | `5s` | Per-request deadline for the external key endpoint. |
| `LLMGW_EXTERNAL_KEYS_MAX_STALENESS` | `0` | Optional duration after which an unrefreshed source is excluded (fail closed); zero keeps last-known-good indefinitely. |
| `LLMGW_ALLOW_UNAUTHENTICATED_API` | `0` | Disable data-plane authentication for deliberate local use only; never disables admin authentication. See [unauthenticated local mode](#unauthenticated-local-mode). |
| `LLMGW_GATEWAY_PREAMBLE` | unset | Optional gateway-owned system preamble. |
| `LLMGW_ANONYMOUS_PROVIDER_AUTOMATION` | `false` | Deployment default for connecting and checking reviewed no-key providers. Admin Settings can override it. |

An Antigravity provider may instead declare a caller-owned public OAuth client:

```yaml
providers:
  antigravity:
    type: google_antigravity
    public_oauth_client_id: <registered-public-client-id>
```

This selects `public_pkce` and sends no client secret. Without this provider
setting, the runtime client ID and secret select `client_secret_post`. The
gateway stores the selected nonsecret profile identity with the OAuth token so
refresh continues to use the same client and mode.

Antigravity also supports the explicit `consumer_manual` profile for OAuth
clients whose registered redirect cannot call the gateway. Configure it at
runtime with the variables below, or enter the same values in the administrator
OAuth dialog to store them encrypted. The gateway always generates PKCE, opens
the authorization URL, and accepts a pasted code or full redirect URL. A full
URL must carry the flow's matching state. The redirect URI is fixed by the
configured profile and is reused exactly for exchange and refresh binding.

### Unauthenticated local mode

`LLMGW_ALLOW_UNAUTHENTICATED_API=1` serves `/v1/*` without a gateway key, as a
local principal that can use every configured provider. Any token, or none, is
accepted, because CLIs and SDKs often insist on sending a placeholder key. A
token that is an active gateway-issued key is still served as that key, with its
policy and quotas. Admin and portal APIs keep their own authentication.

Browsers add an `Origin` header to the requests web pages make. In local mode a
request whose `Origin` host is not `localhost`, a name under `.localhost`, an
address in `127.0.0.0/8`, or `::1` is refused with `403` unless it carries a
gateway-issued key, so a web page open in the operator's browser cannot use the
gateway. Requests without `Origin`, as CLIs and SDKs send them, are unaffected.

At startup the gateway logs a warning when local mode is on and `LLMGW_HOST` is
not a loopback address, because every client that can reach the listener can
then use the data plane. A container listens on `0.0.0.0`, so publish its port
on loopback only.

### Credential and identity boundary

| Variable | Purpose |
| --- | --- |
| `LLMGW_CREDENTIAL_ENCRYPTION_KEY` | Base64 or hex encoding of exactly 32 bytes. Required for private provider connections and revealable gateway keys. The gateway refuses to start with a key other than the one `gateway.db` was encrypted with; see [the credential encryption key](OPERATIONS.md#credential-encryption-key), which also describes rotating it. |
| `LLMGW_NEW_CREDENTIAL_ENCRYPTION_KEY` | Read only by `llmgw credentials rekey`: the key, encoded the same way, that it re-encrypts the stored credentials with. Remove it once `LLMGW_CREDENTIAL_ENCRYPTION_KEY` holds the new key; see [rotate the key](OPERATIONS.md#rotate-the-key). |
| `LLMGW_SSO_ENABLED` | Enable trusted reverse-proxy identity assertions. |
| `LLMGW_SSO_SHARED_SECRET` | Secret that must be overwritten by the trusted proxy. |
| `LLMGW_SSO_ADMIN_GROUP` | SSO group allowed to call admin APIs. |
| `LLMGW_SSO_AUTO_PROVISION` | Provision verified human identities automatically. |
| `LLMGW_OPENAI_CODEX_CLIENT_ID` | Optional OAuth client ID for owner-private Codex sign-in, which runs through the companion daemon. When unset, the daemon signs in with its own client. When set, the gateway forwards it to the daemon with every Codex sign-in; a daemon that does not support a forwarded client ignores it. Set only a client you are authorized to use. |
| `LLMGW_GOOGLE_ANTIGRAVITY_CLIENT_ID` | Confidential OAuth client ID used with explicit `client_secret_post` for experimental owner-private Antigravity connections. |
| `LLMGW_GOOGLE_ANTIGRAVITY_CLIENT_SECRET` | Matching confidential-client secret; runtime-only and never written to gateway config. |
| `LLMGW_GOOGLE_ANTIGRAVITY_OAUTH_PROFILE` | Set to `consumer_manual` to enable the manual-code profile from runtime configuration. |
| `LLMGW_GOOGLE_ANTIGRAVITY_CLIENT_MODE` | Required manual profile mode: `public` or `confidential`. |
| `LLMGW_GOOGLE_ANTIGRAVITY_REDIRECT_URI` | Exact registered redirect URI used by the manual profile. |
| `LLMGW_OAUTH_PUBLIC_BASE_URL` | Public HTTP(S) origin used for browser OAuth callbacks; required outside loopback. Register `<origin>/oauth/callback/google_antigravity` as the exact redirect URI. |
| `LLMGW_GITHUB_COPILOT_OAUTH_TOKEN` | Optional GitHub OAuth token that an administrator can import as the shared credential of a `github_copilot` provider (`source: configured`). |
| `LLMGW_GITHUB_COPILOT_CACHE_DIR` | Copilot session-cache location. |

### Providers and discovery

| Variable | Default | Purpose |
| --- | --- | --- |
| `LLMGW_OPENAI_COMPATIBLE_BASE_URL` | `https://api.openai.com/v1` | Base URL for `openai_compatible`, `openai`, and `litellm` providers that set no `base_url`. |
| `LLMGW_OPENAI_COMPATIBLE_TIMEOUT_SECONDS` | `300` | Default `timeout` for `openai_compatible`, `openai`, `litellm`, `azure_openai`, `elevenlabs`, and `mimo` providers that set none. |
| `LLMGW_OLLAMA_BASE_URL` | `http://127.0.0.1:11434` | Base URL for `ollama` providers that set no `base_url`. |
| `LLMGW_OLLAMA_TIMEOUT_SECONDS` | `30` | Default `timeout` for `ollama` providers that set none. |
| `LLMGW_GITHUB_COPILOT_TIMEOUT_SECONDS` | `300` | Default `timeout` for `github_copilot` providers that set none. |
| `LLMGW_EXTENSION_URL` | — | No longer read: add the companion daemon as an extension instead, on the console's **Providers** page or with `POST /admin/api/extensions`; see [Companion daemon](PROVIDERS.md#companion-daemon). While it is set, the gateway logs a startup warning. |
| `LLMGW_EXTENSION_SECRET` | — | No longer read: an extension's shared secret is given when the extension is added, and stored encrypted. While it is set, the gateway logs a startup warning. |
| `LLMGW_ANTHROPIC_DISCOVERY_ALIASES` | `true` | `GET /v1/models` also lists chat models whose IDs start with `claude` or `anthropic` under their bare ID, so Claude Code's gateway model discovery shows them. Affects listing only, not routing. |
| `LLMGW_ANTHROPIC_DISCOVERY_ALL_MODELS` | `false` | Lets every other model be requested as `claude-<model-id>`, and lists chat models that way while discovery aliases are on. |
| `LLMGW_AUTODISCOVER_LOCAL` | `0` | When `1`, `true`, `yes`, or `on`, `serve` adds every reachable [local model server](PROVIDERS.md#local-detection) that is not configured yet and saves it to the configuration. When the configuration cannot be saved, `serve` adds none of them and logs a warning. |

### Provider roster

| Variable | Default | Purpose |
| --- | --- | --- |
| `LLMGW_PROVIDER_ROSTER_URL` | `https://kayiik.github.io/llm-gateway/roster/payload.json` | Discovery feed; must be a public HTTPS URL. `serve` applies the default only when `LLMGW_PROVIDER_ROSTER_DISABLE` is unset. |
| `LLMGW_PROVIDER_ROSTER_DISABLE` | unset | Any non-empty value stops `serve` from applying the default feed URL; an explicit `LLMGW_PROVIDER_ROSTER_URL` still applies. |
| `LLMGW_PROVIDER_ROSTER_AUTO_REFRESH` | `true` | `true` or `false`: refresh the feed in the background. |
| `LLMGW_PROVIDER_ROSTER_PUBLIC_KEY` | unset | Optional base64 Ed25519 public key; when set, the feed must be a signed envelope. |
| `LLMGW_PROVIDER_ROSTER_KEY_ID` | `staging` | Expected envelope key ID; used only with a public key. |

See the [provider roster guide](PROVIDER_ROSTER.md#gateway-environment-and-refresh)
for refresh and trust behavior.

### Logging and retention

| Variable | Default | Purpose |
| --- | --- | --- |
| `LLMGW_LOG_REQUESTS` | `0` | Append metadata for `POST /v1/*` requests. |
| `LLMGW_LOG_REQUEST_BODIES` | `0` | Unsafe explicit opt-in for prompt and response bodies. |
| `LLMGW_LOG_REQUESTS_MAX_BYTES` | `104857600` | Rotate the active request log at this size and keep one `.1` generation. |
| `LLMGW_ACCESS_LOG` | off | `json` writes one JSON line per request to standard output; see [the access log](OPERATIONS.md#access-log). |
| `LLMGW_METRICS_TOKEN` | unset | Serves Prometheus metrics at `GET /metrics` to a scraper sending it as a bearer token; unset, the endpoint answers `404`. See [metrics](OPERATIONS.md#metrics). |
| `LLMGW_RETENTION_USAGE_DAYS` | `90` | Usage, failover telemetry, and optional savings history. |
| `LLMGW_RETENTION_AUDIT_DAYS` | `365` | Audit-history window. |
| `LLMGW_RETENTION_DELIVERED_OUTBOX_DAYS` | `400` | Delivered notification tombstones; lower values fall back to 400. |
| `LLMGW_BACKUP_KEEP` | `7` | Verified archives retained only in the built-in default backup directory. |

Retention runs after startup and then every 24 hours. Current quota periods,
pending/failed outbox work, identities, credentials, provider state, and policies
are not age-pruned.

### Variables without effect

These variables currently have no effect:

- `LLMGW_ALLOW_COPILOT_PROXY` and `LLMGW_EXPERIMENTAL_COPILOT_PROVIDER`.
- `LLMGW_OPENAI_COMPATIBLE_API_KEY`.
- `LLMGW_GITHUB_COPILOT_USE_GH_CLI`, `LLMGW_GITHUB_COPILOT_EDITOR_VERSION`, and
  `LLMGW_GITHUB_COPILOT_INTEGRATION_ID`. GitHub Copilot is served by the
  companion daemon, which never uses its host's GitHub CLI login unless it is
  started with `-copilot-gh-cli` or `LLMGW_EXTENSION_COPILOT_GH_CLI=true`.

## Persistence and console saves

The administration console writes providers, endpoints, provider policies,
savings configuration, and the Codex client ID. A save rewrites only the entries
in those sections that changed: every other key, the comments on unchanged
entries, each provider's `api_key`, and a `base_url` `${ENV:NAME}` reference that
still resolves to the saved URL stay as written. The loader reapplies those
values at startup (see [Provider resilience](#provider-resilience)).
Environment-only secrets are not written to YAML. Prefer environment variables
for other process settings so an administration save cannot turn a runtime
secret into file content.

External key documents are opt-in and replace their source atomically after a
successful refresh. File documents use `{"version":1,"keys":[...]}`; HTTP
documents also require `count` equal to the number of keys. A key record requires
`name`, an existing active `project` slug, and exactly one of `key` or `key_sha256`, and may set
`expires_at` (RFC3339), `allowed_models`, `allowed_routes`, and
`allowed_providers`. Failed refreshes retain the last accepted snapshot unless
`LLMGW_EXTERNAL_KEYS_MAX_STALENESS` excludes it. Existing administrator and IAM
keys keep precedence and behavior.

Provider keys entered in the administration UI create an encrypted authoritative
connection when credential encryption is configured and are not written to
`secrets.json`. Without credential encryption they are kept in plaintext in the
owner-only `secrets.json`.

At startup with credential encryption configured, a `secrets.json` entry for a
provider without a system connection becomes an encrypted system connection,
every entry whose key the active system connection already holds is removed, and
the file is deleted once empty. An entry stays where the provider's system
connection holds a different key or was revoked, because resolution can still
fall back to it. Protect the state directory and its backups accordingly.

## State files

| Path | Purpose |
| --- | --- |
| `config.yaml` | Provider instances, endpoints, resilience policies, and operational configuration. Real runtime config is private and must not be committed. |
| `gateway.db` | IAM, hashed/recoverable keys, encrypted connections, usage, quotas, audit, alerts, and outbox. |
| `catalog.json` | Regenerable provider/model catalog with schema versioning. Each change replaces the file whole through a temporary file in the same directory. |
| `catalog.json.corrupt-<timestamp>` | A `catalog.json` that could not be read or parsed when the gateway loaded it, moved aside with a logged warning instead of being overwritten. The gateway discovers its catalogs again; remove the copy once inspected. |
| `telemetry.db` | Interesting failover-chain events. |
| `usage.db` | Optional legacy savings ledger. |
| `secrets.json` | Plaintext provider keys saved without credential encryption; owner-only permissions. See [persistence](#persistence-and-console-saves) for how entries move into `gateway.db`. |
| `cache/` | Copilot OAuth/session cache. |
| `requests.jsonl` | Optional request metadata or unsafe body log. |
| `backups/` | Built-in retention-managed backup directory. |
