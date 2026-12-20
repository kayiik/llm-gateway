# Changelog

Operator-facing changes to llm-gateway. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow
[Semantic Versioning](https://semver.org/spec/v2.0.0.html). Each release says
whether an operator must change configuration; the detailed upgrade path stays
in [Compatibility and upgrading](docs/UPGRADING.md), and provider settings in
[Provider integrations](docs/PROVIDERS.md).

Release artifacts, image digests and published notes remain on the
[releases page](https://github.com/kayiik/llm-gateway/releases).

## [Unreleased]

## [0.0.20]

### Added

- Administrators can sync or remove one [explicit service model](docs/API.md#service-model-discovery)
  for a single key without refreshing a shared catalog. No configuration change
  is required.

### Fixed

- Live acceptance now reports a completed chat relay as passed when two
  direct observations confirm that the provider resolves the requested alias.
  An incomplete first answer still raises a replay warning. A genuine model
  mismatch remains a failure.
- The pinned release checker now follows both names of a rename or copy
  and includes the changes that follow it in the source review.

## [0.0.19]

### Changed

- Gateway snapshots now include an offline deadline bounded by the issuing
  project key's expiration. Existing state, configuration and keys carry over.
- The provider directory reader supports combined signup and key columns.
  Stale inputs now produce explicit warnings. Transient source reads have a
  bounded retry.

### SDK migration

- [Node.js, Python and Go clients](sdk/README.md) ship separately. Refresh
  cached grants online after upgrading. Explicit gateway denials revoke the
  local grant. A grant lasts at most 24 hours and permits up to 32 direct
  attempts. Stricter limits and destination filters are available.
- SDKs no longer replay ambiguous inference failures. To select direct mode
  when a reverse proxy reports an outage, explicitly enable the unauthenticated
  health check and configure its decision callback.

## [0.0.18] - 2026-12-11

### Changed

- Bump `github.com/kayiik/llmgw-core` v0.0.8 to v0.0.9. Core v0.0.9
  adds the opt-in `Config.RequestBodyTimeout` for its embeddable
  `Engine`; zero remains the default, and the gateway does not mount
  that Engine or configure the new field, so gateway request-body
  handling is unchanged. Core's `llm-provider-auth` pin also moves to
  v0.0.3, which the gateway already used. No operator action; no
  configuration change.

## [0.0.17] - 2026-12-11

### Fixed

- Anonymous provider automation no longer ends a provider's daily check
  unpublished when its catalog fetch fails transiently: a throttled,
  unavailable or unreadable catalog answer is retried a bounded number of
  times with backoff before the check records a catalog failure, and each
  failed attempt is logged with its failure code and upstream status. A
  failed sync still keeps the last good catalog. No operator action.
- A request body must now arrive within five minutes of its headers. A
  client that stalls or trickles its body past that is cut off and answered
  as an invalid body, instead of holding its connection and handler
  indefinitely under the size cap alone. The deadline is cleared once the
  body is in, so streamed answers and websocket sessions are not cut.
  Raising `LLMGW_MAX_REQUEST_BODY_BYTES` does not raise the deadline.

### Changed

- Bump `github.com/kayiik/llmgw-core` v0.0.7 to v0.0.8 and
  `github.com/kayiik/llm-provider-auth` v0.0.2 to v0.0.3. Core v0.0.8
  makes its embeddable `Engine` fail closed without an authenticator
  (anonymous access is now the explicit `Config.AllowAnonymous`
  opt-in) and caps Engine request bodies; the gateway does not mount
  that Engine — its data plane keeps authenticating through
  `requireAPIKey`, where anonymous access remains solely the explicit
  `LLMGW_ALLOW_UNAUTHENTICATED_API` opt-in and static administrator
  keys stay off `/v1` by default, now pinned by a fail-closed test.
  Provider-auth v0.0.3 requires `https` browser-OAuth authorize/token
  URLs (plain `http` only for a loopback host) and no longer follows
  redirects on token requests. No operator action; no configuration
  change.

## [0.0.16] - 2026-12-11

A pipeline-proof patch release: it exists to prove the release
pipeline publishes unattended end to end, after the wiring defects
that getting v0.0.12–v0.0.15 out exposed were fixed. It contains no
gateway behaviour changes.

### Fixed

- The release publish step now binds the tag in the same call that
  clears the draft flag, and accepts the staged draft reading back
  with an `untagged-*` tag name: a draft staged with generated
  release notes reads back untagged, and editing its body resets it
  to a fresh untagged name, so the old pre-publish tag check could
  never pass. The v0.0.15 gate passed and its release was published
  after a manual repair of exactly this step (#53). No operator action;
  the gateway itself is unchanged.
- The release pipeline can now see the staged draft it is resuming: a
  minimal probe job holds `contents: write` for the draft query,
  because draft releases are invisible to a read-only token, so a
  resume after `main` moved always failed the main-head check. Validate and stage also match a resumable draft by
  release name when it reads back `untagged-*`, and recording the live
  acceptance verdict in the release notes no longer duplicates the
  section on a rerun. CI now runs semantic workflow-wiring checks
  (reusable-workflow inputs per trigger, caller/callee permissions,
  draft visibility and readback, resumable uploads, Go/Node pin
  consistency) with self-tests against the pre-fix shapes, so this
  defect class fails on the pull request instead of at tag time. No
  operator action; the gateway itself is unchanged.

## [0.0.15] - 2026-12-11

Tags `v0.0.12`, `v0.0.13` and `v0.0.14` were pushed but never
released. The first two release runs failed at startup before any
job ran, on two gate-wiring defects from the live-acceptance gate
(#28) — the live-acceptance workflow referenced a
`diagnostic_reason` input declared only for manual dispatch, not for
the release workflow's reusable-workflow call, and it requested
`packages: read` while the calling job granted only `contents: read`,
which startup validation refuses. The third run started, staged a
draft release and published the candidate image, then failed
attesting the image on a transparency-log outage; resuming it then
exposed a third wiring defect — the validate job's read-only token
cannot see draft releases, so the resume path never recognised its
own staged draft. All three fixes are in this release (#45, #49,
#51); the three tags and their failed runs are left in place and
explained here, and this release ships as 0.0.15 instead of
rewriting any tag. Everything below was prepared for 0.0.12 and
ships unchanged in 0.0.15, plus the entries that cite #45, #46, #49
and #51.

### Changed

- Builds and release images use Go 1.27.5, including the pinned Alpine builder,
  from 1.27.4, and golang.org/x/net v0.64.0, from v0.26.0, for the security
  fixes in those releases (GO-2026-7037, GO-2026-7038, GO-2026-7039,
  GO-2026-7049, GO-2026-7051, GO-2026-7052) (#46).

- Static administrator keys are refused on `/v1/*` by default
  (`LLMGW_ADMIN_KEYS_ON_DATA_PLANE` now defaults to `false`); the console
  and `/admin/api/*` still accept them. Operators whose clients still use
  the static key on `/v1` must give those clients gateway-issued project
  keys, or set `LLMGW_ADMIN_KEYS_ON_DATA_PLANE=true` until they do. The
  shipped compose files now default the same way. See
  [Compatibility and upgrading](docs/UPGRADING.md#deprecated-behavior).
- The per-caller rate limit is on by default: one caller may start 120
  data-plane requests per minute (`LLMGW_RATE_LIMIT_PER_MINUTE` now
  defaults to `120`, was unlimited). A caller over it is refused with
  `429` and a `Retry-After`; set `0` to turn it off.
- Tag publication is now gated on live acceptance: the release workflow
  runs the live-acceptance workflow against the candidate image at the tag
  commit with enforcement on, and an inconclusive result cannot be
  overridden in the release path. The live verdict and the commit it ran
  on are recorded in the release notes before publication, and a pass
  needs at least two healthy providers. Outside a release, accepting an
  inconclusive live result now needs an open override issue as well as a
  reason, and the issue number is recorded on the report. No operator
  action; the gateway itself is unchanged.

### Fixed

- The live-acceptance paired classification now builds the full
  observation (served model, text, requested id) at every call site —
  model sweep, API live checks and Playground — instead of only the
  sweep, and a router-relay pass needs a second direct probe to agree.
  Model ids are compared normalised (trimmed, lower-cased, provider
  qualifier stripped), so a differently-cased or provider-qualified echo
  still counts as an echo. No operator action; the gateway itself is
  unchanged.
- The live-acceptance restart-api-evidence check now counts a
  post-restart answer the router relayed under a different model name,
  instead of marking the check inconclusive when the served model
  differs from the requested one (#30). No operator action; the gateway
  itself is unchanged.
- An incomplete live-acceptance run is now inconclusive instead of a
  release-blocking failure: when the runner dies part-way (for example
  a Playground timeout) the policy verdict is `inconclusive` with
  `release_blocking: false`, however green or red the evidence collected
  so far looks. The runner still exits non-zero on an incomplete run, so
  no gate goes green on a run that produced no verdict (#34). No operator
  action; the gateway itself is unchanged.
- Every Claude lane in a live-acceptance report now records how it
  ended — a gateway refusal with the gateway's error text, a harness
  timeout kill with the timeout that fired, or a plain success —
  instead of leaving only an exit code behind (#34). A lane killed by the
  harness invoke timeout is recorded as `harness_timeout` with
  exit code 143; the same exit code from anything else is recorded as
  `terminated_by_signal`. No operator action; the gateway itself is
  unchanged.

- The anonymous-provider verify probe now waits up to 120 seconds per
  model instead of 30, so slow reasoning models that answer inside the
  gateway's data-plane timeout are verified and published instead of
  silently dropped: Kilo's nano reasoning model takes ~70 seconds to
  answer a trivial probe and was unpublished although it works. A
  provider that never answers still fails verification after the
  budget, and unverified models stay unpublished. The live-acceptance
  automation wait is 20 minutes instead of 10, because sequential
  probes at the new budget can take ~15 minutes for a full check (#38).
- A Playground failure in live acceptance no longer kills the run: one
  target that fails — for example a browser wait that times out — is
  recorded as failed and the run continues to the Claude and restart
  evidence, and a failure of the stage itself is recorded the same way.
  The Playground answer wait is 180 seconds with one short retry,
  clearing the gateway's 120-second data-plane timeout; the old
  70-second wait timed out on slow reasoning models the gateway would
  still have answered (#38). No operator action; the gateway itself is
  unchanged.
- Manual live-acceptance requests now need a diagnostic reason, and a new
  manual request supersedes an overlapping equivalent one still in
  progress, so two identical live runs can no longer overlap and cancel
  each other's evidence; scheduled runs and reusable release
  qualification are unaffected (#36). No operator action; the gateway
  itself is unchanged.
- The live-acceptance job timeout is 60 minutes instead of 45: the
  verify probe now publishes slow reasoning models, so a run whose
  cohort is one of them is legitimately slow, and the old budget
  killed a healthy run mid-Claude with no report (#39). No operator
  action; the gateway itself is unchanged.
- The Claude lane timeout in live acceptance is 420 seconds instead of
  180, and the lanes run in two tracks — the four-turn session chain
  concurrent with the independent lanes — because lanes were still
  killed while the gateway was healthy: a slow reasoning model takes
  61–115 seconds a gateway call and one CLI invocation makes more than
  one sequential call, so a lane legitimately needs 300 seconds or more
  (#40). Lanes still record how they ended, with the timeout that fired.
  No operator action; the gateway itself is unchanged.
- The live-acceptance API-stage call timeout is 120 seconds instead of
  90, matching the gateway's own data-plane timeout: the shorter budget
  aborted calls the gateway would still have answered, which cost
  route and API evidence on slow reasoning models (#40). No operator
  action; the gateway itself is unchanged.
- A check of the anonymous providers that a shutdown or crash interrupts
  mid-verify no longer stands as a day-long failure: the interrupted
  check's evidence is discarded, its daily claim is released, and the
  next process start re-probes the provider instead. A check that
  completes keeps its claim and its evidence, however it ended, so a
  genuinely dead model still fails verification and stays unpublished
  (#40).
- The live-acceptance four-turn prompts now live outside the chain
  closure: the two-track Claude refactor had moved the `turns` array
  inside it while the capability check below the tracks still read it,
  so a verification run died with `turns is not defined` after all nine
  lanes had passed. The harness tests pin that the declaration precedes
  the chain (#41). No operator action; the gateway itself is unchanged.
- The release workflow's live-acceptance gate call now starts: the
  live-acceptance workflow declares the `diagnostic_reason` input for
  reusable-workflow calls as well as manual dispatch, and the release
  workflow passes its gate reason through it and grants the call the
  `packages: read` permission the called workflow declares. The
  missing declaration failed the `v0.0.12` release run at startup and
  the missing grant failed the `v0.0.13` run the same way, both
  before any job ran (#45, #49). No operator action; the gateway
  itself is unchanged.
- A release run that fails part-way can now resume: the stage job
  decides draft reuse from its own query instead of the validate
  job's report, whose read-only token cannot see draft releases, and
  an already-published candidate image is reused without that
  report. The `v0.0.14` run staged its draft and candidate image,
  failed attesting the image on a transparency-log outage, and then
  could not resume past its own staged draft (#51). No operator
  action; the gateway itself is unchanged.

### Dependencies

- `llm-translate` 0.0.7 → 0.0.8 (#31): Kilo's `kilo-auto/free` router
  serves `reflection/beam-contributor` responses carrying a top-level
  `generationId` field, which the response-fidelity assessment now
  knows as display metadata. `POST /v1/messages` is no longer refused
  with `response_semantics_unassessed at generationId` when Beam serves.
- `llm-translate` 0.0.8 → 0.0.9 (#32): Pollinations Chat responses
  carry a top-level `user_tier` field, which the assessment now knows
  as display metadata, so `/v1/messages` via `pollinations/openai-fast`
  is no longer refused with `response_semantics_unassessed at
  user_tier`; and `tool_calls` is no longer sent as `null` on text-only
  assistant messages, so multi-turn `/v1/messages` sessions no longer
  fail on Beam with `param=messages.2.tool_calls`.
- `llm-translate` 0.0.9 → 0.0.10 (#35): the response assessment now
  knows Chat `reasoning_details` as opaque provider metadata, so
  `POST /v1/messages` via Kilo's `meta/muse-ember-1.1:free` — which
  returns encrypted opaque blobs on ordinary replies — is no longer
  refused with `translation would lose
  choices.0.message.reasoning_details.N.data`.

### Operator action for 0.0.15

- Operators whose clients still use the static administrator key on
  `/v1` must give those clients gateway-issued project keys, or set
  `LLMGW_ADMIN_KEYS_ON_DATA_PLANE=true` until they do.
- Callers that start more than 120 data-plane requests per minute need
  a higher `LLMGW_RATE_LIMIT_PER_MINUTE`, or `0` to turn the limit off.
- No state or key migration; state and keys carry over.

### Added

- Nothing yet.

## [0.0.11] - 2026-12-07

### Fixed

- The scheduled `live acceptance` workflow no longer fails on router/alias
  models (`kilo-auto/free`, `openrouter/free`, `openai-fast`): a served
  answer under the name of the model the router chose is now treated as a
  served answer instead of a product regression. No operator action; the
  gateway itself is unchanged.

### Added

- Administrators can delete disabled projects through the admin API
  (`DELETE /admin/api/projects/{id}`), with the deletion recorded in the
  audit log. Projects are soft-deleted; their slugs stay reserved.
- A feature-request issue template for the repository.
- This operator-facing changelog.

### Dependencies

- Dependency updates via Dependabot (#8, #10, #16, #18, #19).

### Operator action for 0.0.11

- None required. No configuration, API or state change; state and keys
  carry over.

## [0.0.10] - 2026-11-26

### Added

- A `vertex_openai_chat` provider setting for `vertex_ai` providers. Set to
  `true`, it sends authorized Chat Completions requests to Google's
  OpenAI-compatible endpoint when the caller's selected connection is a Google
  service account. Routes keep the Vertex catalog model IDs; the gateway
  qualifies them with the Google publisher for the upstream request. The
  setting defaults to `false`. API-key connections and other Vertex operations
  keep their existing transport. See
  [Provider integrations](docs/PROVIDERS.md#google-integrations).
- The transport preserves function-call metadata across turns, and carries JSON
  response format, completion limits, image detail and streamed token usage.
  Responses requests still pass through the gateway's translation checks and
  can be refused when a Google-specific field cannot be preserved.

### Changed

- Vertex request authentication reuses the existing OAuth token cache, validates
  the token destination before use, and restricts inference to Google's
  standard Vertex endpoint. (`dd5d6c1`)

### Security

- Updated the WebSocket masking dependency to address the advisory reported by
  the Go vulnerability check; `govulncheck` reported no known vulnerabilities
  for the release build. (`fb36b1c`)

### Operator action for 0.0.10

- None required. The new transport is opt-in. To adopt it, set
  `vertex_openai_chat: true` on a `vertex_ai` provider whose connection is a
  service account in the configured project, and keep the standard Google
  endpoint. Installations that do not change configuration keep current
  behaviour. See [Compatibility and upgrading](docs/UPGRADING.md).
- Live-behaviour caveat: the scheduled `live acceptance` workflow has not
  passed since 2026-10-22, before this release, so this transport is covered by
  the pull request's synthetic and separately authorized live Vertex checks
  rather than by a green scheduled run. Treat live compatibility as unverified
  until that workflow is green; it is tracked as a separate CI item.

## [0.0.9] - 2026-11-23

### Changed

- Builds and release images use Go 1.27.4, including the pinned Alpine builder,
  from 1.27.3, for the security fixes in that patch release. (`c779976`)

### Operator action for 0.0.9

- None. No configuration, API or state change; state and keys carry over.

## Earlier releases

Releases before 0.0.9 are documented on the
[releases page](https://github.com/kayiik/llm-gateway/releases). Version
numbering restarted when the project moved to this repository, so compare
release dates and the
[latest release](https://github.com/kayiik/llm-gateway/releases/latest) rather
than version numbers. See
[Compatibility and upgrading](docs/UPGRADING.md#moving-an-existing-installation).

[Unreleased]: https://github.com/kayiik/llm-gateway/compare/v0.0.20...HEAD
[0.0.20]: https://github.com/kayiik/llm-gateway/compare/v0.0.19...v0.0.20
[0.0.19]: https://github.com/kayiik/llm-gateway/compare/v0.0.18...v0.0.19
[0.0.12]: https://github.com/kayiik/llm-gateway/compare/v0.0.11...v0.0.12
[0.0.11]: https://github.com/kayiik/llm-gateway/compare/v0.0.10...v0.0.11
[0.0.10]: https://github.com/kayiik/llm-gateway/compare/v0.0.9...v0.0.10
[0.0.9]: https://github.com/kayiik/llm-gateway/compare/v0.0.8...v0.0.9
