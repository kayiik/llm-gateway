# Live acceptance harness

This harness builds or pulls an exact llm-gateway candidate, starts it with an
empty Docker volume, configures anonymous providers, sweeps their free models,
creates representative routes, exercises Chat and Messages, drives the
Playground with Playwright, runs Claude Code, restarts the container, and writes
a structured report.

## Modes

- `deterministic`: local fixture providers prove the harness, route order,
  Playground, and restart behavior without external dependencies. CI requires
  this mode.
- `live`: the gateway's anonymous provider automation connects Kilo Code,
  LLM7, OVH AI Endpoints and Pollinations without credentials. Every free model
  is called through the gateway; failed observations get a direct-provider
  comparison before classification.
- `policy`: evaluate an existing report with `node policy.mjs <report.json>`.

Fixture catalogs are explicitly refreshed for the scoped acceptance owner before
the Playground reads them; catalog reads do not initiate provider discovery.
The test routes declare Chat and Messages ingress with adaptation enabled, and
exact-model Messages calls explicitly allow compatibility. This preserves
Messages-to-Chat translation coverage without relying on implicit adaptation.

Each model call waits `LLMGW_ACCEPTANCE_MODEL_TIMEOUT_MS`, 180 seconds by
default. The candidate gateway is started with a provider timeout of two thirds
of that, so a slow upstream is recorded as the gateway's own outcome rather
than as the harness giving up first.

Run locally:

```powershell
cd test/live-acceptance
npm ci --ignore-scripts --no-audit --no-fund
npx playwright install chromium
$env:LLMGW_ACCEPTANCE_MODE = "deterministic" # or live
$env:LLMGW_ACCEPTANCE_REPORT = "$PWD/report.json"
node run.mjs
```

Live mode uses the installed `claude` command by default. CI resolves the pinned
platform binary from `@anthropic-ai/claude-code` with `claude-bin.mjs`.
Set `LLMGW_ACCEPTANCE_CLAUDE=1` to exercise that real client against the controlled
deterministic fixtures too. The report records its actual version. Supply
`LLMGW_ACCEPTANCE_IMAGE` to test an existing exact candidate; source identity then
comes from its inspected image metadata without inspecting workspace Git. An
unknown image revision remains unknown.

## Separate live qualification

Tag publication gates on live mode: the release workflow calls this workflow
against the candidate image at the tag commit with `enforce`, and an
inconclusive result cannot be overridden in the release path. The workflow
retains its scheduled, manual and reusable entrypoints. For explicit
qualification of an immutable image outside a release, supply
`candidate_image` and enable `enforce`; the report is separate from publication.

The qualification job must execute and produce a report. Candidate-only
regressions and required deterministic failures block qualification. A pass
also needs at least two healthy providers; a single healthy provider fails
the policy. Provider outages, rate limits, catalog drift, and provider-side
invalid envelopes remain visible but do not become product passes. If every
live provider is unavailable, the result is `inconclusive`; accepting that
result requires an explicit `allow_inconclusive` choice, a reason, and an
open override issue, whose number is recorded on the report. No live result
is inferred from a successful release or a deterministic fixture run.

Reports and local Claude state are ignored. The workflows upload reports as
artifacts. No provider credential is required for the anonymous matrix.
