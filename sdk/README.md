# Gateway client SDKs: JSON and text streaming

The source clients under `node/`, `python/`, and `go/` implement bounded JSON
calls and SSE text streaming from the [SDK design](../docs/SDK_DESIGN.md).
Node.js requires 20+, Python requires 3.10+, and Go requires 1.23+.

## Install a release

Choose the SDK release on the [releases page](https://github.com/kayiik/llm-gateway/releases).
SDK tags have the form `sdk/go/vX.Y.Z`. Their version is independent of the
gateway binary version. Verify each downloaded archive against the release's
`SHA256SUMS` before installing. Replace `X.Y.Z` with the selected SDK version.

| Runtime | Install | Import |
| --- | --- | --- |
| Node.js | `npm install ./kayiik-llmgw-client-X.Y.Z.tgz` | `import { Client } from "@kayiik/llmgw-client"` |
| Python | `python -m pip install ./llmgw_client-X.Y.Z-py3-none-any.whl` | `from llmgw_client import Client` |
| Go | `go get github.com/kayiik/llm-gateway/sdk/go@vX.Y.Z` | `import llmgwclient "github.com/kayiik/llm-gateway/sdk/go"` |

For a local checkout use `npm install ./sdk/node` or
`python -m pip install ./sdk/python` at the repository root.
The Go client is a nested module in `sdk/go`.

## Connect to the gateway

1. In the administrator console, create a project key and select **Allow offline
   access**. Configure a named route and connect API-key providers with explicit
   upstream URLs. Synchronize each provider's catalog so the gateway knows its
   native Chat, Responses, or Messages surface.
2. Configure the SDK with the gateway URL, the project key, a cache-file path,
   and application code that names local target IDs for each route and caller
   dialect. The target IDs are `provider/model`; URLs and upstream credentials
   arrive in the snapshot, not in application code.
3. Call `refresh()` once while online to prime the local file. Later calls
   check the last successful fetch and refresh nonblockingly when it is over
   one hour old. If the gateway cannot be dialed, the SDK tries targets in
   the application's order; `shouldTryNext` decides whether a local failure
   advances to the next target.

Python: instantiate `llmgw_client.Client(url, key, cache_path, local_targets,
should_try_next)` and call `client.call("chat", "coding", {"messages": [...]})`.
Node.js: `await new Client({ url, key, cachePath, localTargets, shouldTryNext
}).load()`, followed by `await client.refresh()` and
`await client.call("chat", "coding", { messages: [...] })`.
Go: `llmgwclient.New(url, key, cachePath, localTargets)`, then
`client.Refresh(ctx)` and `client.Call(ctx, "chat", "coding", body)`.

Streaming has a separate interface: Python `with client.stream("chat", "coding",
body) as stream: ...` iterates `StreamEvent(event, data)` and closes on exit;
Node.js `const stream = await client.stream("chat", "coding", body)` exposes
`stream.events` as an async iterable and `stream.cancel()`; Go
`client.Stream(ctx, "chat", "coding", body)` returns a stream with `Next()`
(`io.EOF` only after a valid terminal) and `Close()`. Each also reports `source`
and the local target ID. The caller should close/cancel an unfinished stream.
Consume a stream from one reader at a time; Go `Close` can interrupt a blocked
`Next`. Use `call`/`Call` for completed JSON and `stream`/`Stream` for SSE.
Stream opening is bounded, and stalled SSE reads time out after 30 seconds by
default. Set Python `stream_idle_timeout` (seconds), Node.js
`streamIdleTimeoutMs` (milliseconds), or Go `Client.StreamIdleTimeout` to change
the idle bound for long-running models. Python applies its bound to opening as
well; Node.js and Go use a 30-second response-header bound.

For a result with provenance, use Python `call_with_info`, Node.js
`callWithInfo`, or Go `CallWithInfo`: each returns `data`, `source` (`gateway`
or `direct`), and the direct target ID when applicable.

Gateway connection failures such as refused connections or failed DNS lookups
can enter direct mode. HTTP responses, timeouts after dispatch, connection
resets and interrupted streams cannot. Only a health probe can authorize direct use
behind an unavailable reverse proxy.

To opt in, enable Python `probe_gateway`, Node.js `probeGateway` or Go
`ProbeGateway` and supply the corresponding `is_gateway_unavailable`,
`isGatewayUnavailable` or `IsGatewayUnavailable` callback. The SDK first
issues an unauthenticated GET to `/health` with a five-second timeout.
Only a 502, 503 or 504 **from this GET** is eligible for the callback.
Returning true selects authorized direct targets before any inference POST.
Without a callback the SDK probes but accepts no HTTP outage status.
Other failed health responses stop the call. Successful health checks
proceed to the gateway. Existing callers with only the legacy callback
make no extra requests. A 502, 503 or 504 from an inference POST can
follow actual work, so it never authorizes replay.

A native tool-bearing request can go directly to a permitted target when the
gateway could not be reached. After a direct POST the only HTTP responses
eligible for `shouldTryNext` are explicit 401, 403 and 429 refusals for the
qualified stateless text subset. Conversion failures before dispatch and
connection refusals can also advance. A callback cannot replay an accepted
tool request, a malformed completion or an opened stream. Redirects are
disabled for gateway, snapshot and provider requests.

All three retain native JSON and native SSE events for same-dialect calls.
Cross-dialect conversions among Chat, Responses, and Messages preserve the
qualified stateless plain-text subset, including incremental text deltas and
successful terminal events. Only text turns and an output-token limit can be
converted; tool/media/opaque events and unqualified targets fail closed rather
than being dropped. A stream opened by a provider is never silently replayed
on another target, even if a later event fails or the source closes early.
Converted Messages SSE uses zero in protocol-required usage placeholders when
upstream counts have not arrived; these are **not measured usage** and should
not be billed. Local event errors are raised, never replaced by a success
terminal.

## Offline authorization and limits

Refresh every installation online when upgrading. Older caches must be
replaced by a successful refresh before direct use. The refreshed grant lasts
at most 24 hours and ends earlier at the expiry of its issuing project key or
selected credential. An older gateway may omit expiry, in which case only the
SDK age and available credential deadlines apply. Keep the system clock
accurate. A disconnected application cannot learn about a remote revocation
immediately.

An HTTP 401 or 403 from the gateway on refresh, JSON or stream opening
replaces the cached credentials
with a denial shared by all clients using that file.
After a gateway denial, explicitly refresh the client online to restore
eligible direct use. A rejection by a direct provider does not withdraw
the entire grant. A late response from an
earlier refresh cannot reauthorize it. A transient failure preserves the
previous grant within its remaining limits. Successful refresh starts a new
grant and resets the local counter. Calls already in flight cannot be recalled.

Each grant allows at most 32 direct attempts across JSON and SSE. A failed
attempt also counts. SDKs sharing the same local file coordinate reservations
before sending. Configure the same limits on every reader. Independent files
have independent limits. The application can lower both limits.

| Control | Python | Node.js | Go |
| --- | --- | --- | --- |
| Age in seconds, or a Go duration | `max_offline_age` | `maxOfflineAgeSeconds` | `MaxOfflineAge` |
| Direct attempts | `max_direct_attempts` | `maxDirectAttempts` | `MaxDirectAttempts` |
| Endpoint policy | `allow_direct` | `allowDirect` | `AllowDirect` |
| Reservation observer | `on_direct_attempt` | `onDirectAttempt` | `OnDirectAttempt` |

Use positive whole seconds and attempts. Go zero-valued options use the
defaults. The synchronous policy receives the target ID, native model and
base URL. Return true only for an approved combination. Direct transport
requires HTTPS except for loopback development servers. Keep unapproved
providers out of the key's offline scope as well. An application policy
restricts dispatch but does not prevent an authorized snapshot from including
other credentials. Provider retention terms must be verified independently.

The observer receives only the target ID, native dialect, stream flag,
attempt number and limit. Use it to record direct attempts locally. It
does not confirm provider execution or reconcile upstream charges. Direct
requests bypass online accounting and quota enforcement. Enforce spend caps
with provider-side controls.

## Protect the cache

Use a private local directory for one gateway URL and project key. The file
contains provider credentials. On Unix use an owner-only directory (0700)
and file (0600). On Windows use the folder's Advanced Security settings to
disable inherited broad access and grant access only to the runtime identity
and required system administrators. Verify the folder and child ACLs with
`icacls` before refreshing. Keep the file out of source control, logs,
shared folders and unprotected backups.

A crashed writer can leave a sibling `.lock` directory. Writers fail closed
if they cannot acquire it. A client that saw a denial blocks its own direct
access even if it could not persist the change. Other processes cannot rely
on that denial after a storage failure. Stop the readers, repair permissions
or storage, discard the affected cache and abandoned lock, then refresh
online. Removing a cached credential does not revoke it at the provider.

## Tests

Run `npm test` in `node/`, `python -m unittest` in `python/`, and `go test ./...`
in `go/`. A local end-to-end contract check can be run from `../go/` with
`LLMGW_SDK_E2E=1 go test ./internal/api -run TestClientSnapshotHTTPProvidesUsableDirectConnection -count=1`
(set `LLMGW_SDK_E2E=1` in the shell's environment first on Windows). It tests
the real gateway HTTP handler, cached JSON fallback, and converted SSE streams
in all three SDKs against an isolated upstream fixture; no provider account is
needed.
