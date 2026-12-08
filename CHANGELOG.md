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

### Changed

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

### Fixed

- The live-acceptance paired classification now builds the full
  observation (served model, text, requested id) at every call site —
  model sweep, API live checks and Playground — instead of only the
  sweep, and a router-relay pass needs a second direct probe to agree.
  Model ids are compared normalised (trimmed, lower-cased, provider
  qualifier stripped), so a differently-cased or provider-qualified echo
  still counts as an echo. No operator action; the gateway itself is
  unchanged.

### Changed

- Tag publication is now gated on live acceptance: the release workflow
  runs the live-acceptance workflow against the candidate image at the tag
  commit with enforcement on, and an inconclusive result cannot be
  overridden in the release path. The live verdict and the commit it ran
  on are recorded in the release notes before publication, and a pass
  needs at least two healthy providers. Outside a release, accepting an
  inconclusive live result now needs an open override issue as well as a
  reason, and the issue number is recorded on the report. No operator
  action; the gateway itself is unchanged.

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

[Unreleased]: https://github.com/kayiik/llm-gateway/compare/v0.0.11...HEAD
[0.0.11]: https://github.com/kayiik/llm-gateway/compare/v0.0.10...v0.0.11
[0.0.10]: https://github.com/kayiik/llm-gateway/compare/v0.0.9...v0.0.10
[0.0.9]: https://github.com/kayiik/llm-gateway/compare/v0.0.8...v0.0.9
