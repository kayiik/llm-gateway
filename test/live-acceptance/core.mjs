export const schema = "llmgw.live-acceptance/v1";

export const classifications = Object.freeze({
  pass: "PASS",
  productRegression: "PRODUCT_REGRESSION",
  dependencyOutage: "DEPENDENCY_OUTAGE",
  providerContractDrift: "PROVIDER_CONTRACT_DRIFT",
  rateLimited: "RATE_LIMITED",
  modelDrift: "MODEL_DRIFT",
  authConfig: "AUTH_CONFIG",
  attributionInconclusive: "ATTRIBUTION_INCONCLUSIVE",
  noEvidence: "NO_EVIDENCE",
});

export const requiredChecks = Object.freeze({
  deterministic: ["docker-health", "model-sweep-completeness", "model-sweep-evidence", "api-evidence", "route-evidence", "playground-evidence", "restart-persistence", "restart-api-evidence", "cleanup"],
  live: ["docker-health", "anonymous-provider-automation", "model-sweep-completeness", "model-sweep-evidence", "api-evidence", "route-evidence", "playground-evidence", "claude-exact-evidence", "claude-four-turn-evidence", "claude-route-evidence", "claude-tool-evidence", "claude-evidence", "restart-persistence", "restart-api-evidence", "cleanup"],
});

export function isFreeModel(provider, model) {
  const id = String(model || "").trim().toLowerCase();
  if (!id) return false;
  if (provider === "opencode-zen") return id === "big-pickle" || id.endsWith("-free");
  if (provider === "kilo-code") {
    return id.endsWith(":free") || id.endsWith("/free") || id.endsWith("-free");
  }
  return false;
}

// The gateway under test must give up on a provider before the harness gives
// up on the gateway, so a slow upstream is recorded as the gateway's own
// outcome, an error or another member's answer, and not as the harness's
// abort. The gateway's default waits up to 300 seconds for an answer to
// begin; two thirds of the harness's limit leaves it time to answer.
// normalizeModelId trims, lower-cases, and strips a leading
// `<provider>/` qualifier from a served or requested model id, so a
// provider-qualified or differently-cased echo of the requested id still
// counts as an echo. Without a provider the qualifier cannot be told
// apart from a real path segment, so only case and whitespace are
// normalised.
export function normalizeModelId(value, provider) {
  const id = String(value ?? "").trim().toLowerCase();
  const prefix = String(provider ?? "").trim().toLowerCase();
  if (prefix && id.startsWith(`${prefix}/`)) return id.slice(prefix.length + 1);
  return id;
}

export function gatewayProviderTimeoutSeconds(modelTimeoutMs) {
  return Math.max(1, Math.floor((Number(modelTimeoutMs) * 2) / 3 / 1000));
}

export function classifyObservation({ status = 0, error = "", validEnvelope = false, timedOut = false }) {
  const message = String(error || "").toLowerCase();
  if (status >= 200 && status < 300 && validEnvelope) return classifications.pass;
  if (status >= 200 && status < 300) return classifications.productRegression;
  if (timedOut || status === 0 || status === 408 || status >= 500) return classifications.dependencyOutage;
  if (status === 429) return classifications.rateLimited;
  if (status === 401 || status === 403) return classifications.authConfig;
  if (status === 404 || ((status === 400 || status === 422) && /model|unavailable|not found|does not exist/.test(message))) {
    return classifications.modelDrift;
  }
  if (status >= 400 && status < 500) return classifications.productRegression;
  return classifications.noEvidence;
}

export function classifyPairedObservation(gateway, direct) {
  const gatewayClass = classifyObservation(gateway);
  if (gatewayClass === classifications.pass) return gatewayClass;
  const directClass = classifyObservation(direct);
  // A router/alias model answers under the name of the model it chose (or
  // with no model name at all), so a 200 answer with text from the gateway
  // for such a model is a served answer, not a product regression — even
  // though the served name differs from the requested id. The provider's
  // own direct answer proves the requested id is a router: it serves a
  // different model name (or none) for the same request, and the router may
  // pick a different model on each call, so the gateway's served name is
  // not compared against the direct probe's served name, only against the
  // requested id, on normalised ids. A concrete model the provider echoes exactly stays a
  // product regression when the gateway's served name differs.
  if (isRouterRelay(gateway, direct)) return classifications.pass;
  if (directClass === classifications.pass) {
	if (gatewayClass === classifications.dependencyOutage || gatewayClass === classifications.rateLimited) {
	  return gatewayClass;
	}
	return classifications.productRegression;
  }
  if (gatewayClass === directClass) {
    return directClass === classifications.productRegression ? classifications.providerContractDrift : directClass;
  }
  if (
    (gatewayClass === classifications.dependencyOutage && directClass === classifications.rateLimited) ||
    (gatewayClass === classifications.rateLimited && directClass === classifications.dependencyOutage)
  ) {
    return directClass;
  }
  if (directClass === classifications.authConfig && (gatewayClass === classifications.dependencyOutage || gatewayClass === classifications.rateLimited)) {
    return gatewayClass;
  }
  if (directClass === classifications.noEvidence) return classifications.attributionInconclusive;
  return classifications.attributionInconclusive;
}

// Keep the final paired verdict separate from a literal selector mismatch.
// Only a completed chat and two complete direct observations can clear the
// optional mismatch warning. Never promote reasoning, truncation or no ID.
export function completedRelayChat(observation) {
  const choice = observation?.json?.choices?.[0];
  return observation?.status === 200 && !observation.json?.error &&
    typeof observation.upstreamModel === "string" && Boolean(observation.upstreamModel.trim()) &&
    choice?.finish_reason === "stop" && typeof choice.message?.content === "string" &&
    Boolean(choice.message.content.trim());
}

export function pairedCheckStatus(name, classification, gateway, direct) {
  if (classification === classifications.productRegression) return { status: "failed", required: true };
  if (classification === classifications.attributionInconclusive) return { status: "inconclusive", required: true };
  if (/^(?:restart-)?chat:/.test(name) && classification === classifications.pass &&
      direct?.firstRelayComplete === true && isRouterRelay(gateway, direct) &&
      completedRelayChat(gateway) && completedRelayChat(direct)) {
    // A complete replay can establish a valid relay. An unusable first
    // reply still needs its own warning, just as for an exact model.
    if (gateway.firstEvidence && gateway.firstRelayComplete !== true) {
      return { status: "passed", required: false, replayWarning: true };
    }
    return { status: "passed", required: false };
  }
  return { status: "warning", required: false };
}

// isRouterRelay reports whether a gateway answer that failed the exact
// model-name check is nevertheless a faithful relay of a router/alias
// model. Both sides must have answered 200 with usable text. The requested
// id is a router when the provider's own direct answer does not echo it
// back — it serves another model name, or no model name at all (some
// providers omit `model` from the response). The gateway's served name is
// deliberately not compared with the direct probe's served name: a router
// may choose a different model on each call (live runs served, for example,
// reflection/beam-contributor one day and
// nvidia/nemotron-3-ultra-550b-a55b:free the next for kilo-auto/free).
// `upstreamModel` is the raw `model` from the response JSON, or null when
// the response carries none; `hasText` is whether the answer carried
// usable content. A concrete model the provider echoes exactly is never a
// relay: a differing gateway name for it is a real regression. Echoes are
// compared on normalised ids (trimmed, lower-cased, provider qualifier
// stripped), so a differently-cased or provider-qualified echo such as
// `Kilo-Auto/Free` or `kilo-code/kilo-auto/free` still counts as an echo
// and cannot be passed off as a relay. One probe is never enough to pass:
// run.mjs asks a second direct probe to agree before it lets a relay
// verdict through, so a single fluke answer cannot bless the gateway.
// `provider` (on either observation) names the provider whose qualifier
// is stripped.
export function isRouterRelay(gateway, direct) {
  if (!gateway || !direct) return false;
  if (!(gateway.status >= 200 && gateway.status < 300)) return false;
  if (!gateway.hasText) return false;
  if (!(direct.status >= 200 && direct.status < 300)) return false;
  if (!direct.validEnvelope) return false;
  const provider = gateway.provider ?? direct.provider;
  const requested = normalizeModelId(gateway.requestedModel ?? direct.requestedModel, provider);
  if (!requested) return false;
  if (normalizeModelId(gateway.upstreamModel, provider) === requested) return false;
  return normalizeModelId(direct.upstreamModel, provider) !== requested;
}

// directProviderObservation reads a provider's direct answer for attribution:
// whether the provider served the model at all. A router model, such as an
// "auto" or free-tier router, answers under the name of the model it chose, so
// the answer's model name is not compared; content and status decide.
export function directProviderObservation(result, text, model) {
	const transportStatus = result?.status || 0;
	const embeddedStatus = Number(result?.json?.error?.code ?? result?.json?.error?.status ?? 0);
	const status = transportStatus >= 200 && transportStatus < 300 &&
	  Number.isInteger(embeddedStatus) && embeddedStatus >= 400 && embeddedStatus <= 599
	  ? embeddedStatus : transportStatus;
  const error = result?.error || result?.json?.error?.message || result?.json?.error || result?.text || "";
  return { ...result, status, error, servedModel: result?.json?.model || model, upstreamModel: result?.json?.model ?? null, validEnvelope: status >= 200 && status < 300 && Boolean(text) };
}

export function chatCompletionPassed(result, model) {
  const text = result?.json?.choices?.[0]?.message?.content || "";
  const models = Array.isArray(model) ? model : [model];
  return result?.status >= 200 && result.status < 300 && Boolean(text) && models.includes(result?.json?.model);
}

// postRestartChatCounts reports whether one post-restart chat answer counts
// as served evidence for restart-api-evidence. The exact model-name check
// passes a concrete model served under its own id; a router relay counts
// when the paired classification passes it — a served answer under the
// router's chosen name is still a served answer after a restart, and
// restart-api-evidence is about the gateway serving after a restart, not
// about the model name matching. Any other outcome — a genuine regression,
// or a result that could not be attributed — does not count.
export function postRestartChatCounts(result, model, pairedClassification) {
  if (chatCompletionPassed(result, model)) return true;
  return pairedClassification === classifications.pass;
}

export function selectHealthyModels(observations, limit = 3) {
  const passed = observations.filter((item) => item.classification === classifications.pass && item.text);
  const selected = [];
  const providers = [...new Set(passed.map((item) => item.provider))];
  for (const provider of providers) {
    const match = passed.find((item) => item.provider === provider && !selected.includes(item));
    if (match) selected.push(match);
    if (selected.length === limit) return selected;
  }
  for (const item of passed) {
    if (!selected.includes(item)) selected.push(item);
    if (selected.length === limit) break;
  }
  return selected;
}

export function buildRoutePlans(healthyModels, faultProviders = [
  { provider: "fault-429", model: "fault-model" },
  { provider: "fault-503", model: "fault-model" },
]) {
  if (!healthyModels.length) return [];
  const healthy = healthyModels.slice(0, 3).map(({ provider, model }) => ({ provider, model }));
  const final = healthy[0];
  return [
    { name: "live-healthy", kind: "healthy", members: healthy, expectedAttempts: 1 },
    { name: "live-one-broken", kind: "one-broken", members: [faultProviders[0], final], expectedAttempts: 2 },
    { name: "live-two-broken", kind: "two-broken", members: [...faultProviders, final], expectedAttempts: 3 },
  ];
}

export function routeResultPassed(payload, members, minimumAttempts = 1) {
  const eligible = members.filter((member) => !member.provider.startsWith("fault-"));
  const served = payload?.served;
  const attempts = payload?.fallback_trace?.length || 0;
  return eligible.some((member) => member.provider === served?.provider && member.model === served?.model) &&
    attempts >= minimumAttempts && attempts <= members.length;
}

// playgroundPayload reads a Playground answer from its content type and
// body: the JSON a request that does not stream answers, or the data of the
// done event a streamed one ends with. Anything else is null.
export function playgroundPayload(contentType, body) {
  if (!String(contentType || "").includes("text/event-stream")) {
    try { return JSON.parse(body); } catch { return null; }
  }
  let payload = null;
  for (const record of String(body).replace(/\r\n/g, "\n").split("\n\n")) {
    const lines = record.split("\n");
    const event = lines.find((line) => line.startsWith("event:"))?.slice("event:".length).trim();
    const data = lines.filter((line) => line.startsWith("data:")).map((line) => line.slice("data:".length).trim()).join("\n");
    if (event !== "done" || !data) continue;
    try { payload = JSON.parse(data); } catch { payload = null; }
  }
  return payload;
}

// sendWithReplay sends a request and, when the answer is a 2xx that passed
// rejects, sends the same request once more. A free model answers one
// request at a time with no fixed output, so one unusable answer, such as a
// reasoning model spending its token budget before it writes any content, is
// evidence about that answer and not about the gateway; an error status is
// never replayed. first holds the unusable answer when a replay was sent.
export async function sendWithReplay(send, passed) {
  const result = await send();
  if (passed(result) || !(result?.status >= 200 && result.status < 300)) return { result, first: null };
  return { result: await send(), first: result };
}

// lastGatewayErrorText returns the last gateway error line the Claude
// CLI printed, if any. The CLI reports an upstream failure as `API Error:
// <status> <message>` on stderr; that line is the gateway's own error
// text, quoted verbatim so a failed lane can be told from a lane the
// harness killed. Anything the CLI printed in another shape stays in the
// lane's raw error excerpt.
export function lastGatewayErrorText(value) {
  let found = "";
  for (const line of String(value || "").split("\n")) {
    const match = line.match(/API Error: \d{3}\b.*$/);
    if (match) found = match[0].trim();
  }
  return found ? safeExcerpt(found) : "";
}

// classifyClaudeLaneEnd records how one Claude lane ended, so the report
// can tell a lane the gateway refused from a lane the harness killed. The
// harness's own timeout is authoritative: commandWithInput sets timedOut
// when its timer fires, and the CLI then exits 143 (128 + SIGTERM) —
// without that flag an exit 143 is a kill by something else, not the
// harness timeout, and is recorded as one. `timeoutMs` is the invoke
// timeout that fired, so the report names which timeout killed the lane;
// `gateway_error` is the last gateway error line when the CLI printed one.
export function classifyClaudeLaneEnd({ timedOut = false, code = null, signal = null, stderr = "", stdout = "", text = "", timeoutMs = null } = {}) {
  const gatewayError = lastGatewayErrorText(`${stderr}\n${stdout}`);
  const outcome = { exit_code: code ?? null, signal: signal ?? null, timeout_ms: timedOut ? timeoutMs : null, gateway_error: gatewayError || null };
  if (timedOut) return { ...outcome, termination: "harness_timeout" };
  if (code === 0) return { ...outcome, termination: text ? "success" : "empty_output" };
  if (gatewayError) return { ...outcome, termination: "gateway_error" };
  if (signal || code === 143) return { ...outcome, termination: "terminated_by_signal" };
  return { ...outcome, termination: "command_failed" };
}

export function evaluatePolicy(report) {
  const hardFailures = [];
  const warnings = [];
  if (report?.schema !== schema) hardFailures.push("invalid or missing report schema");
  if (!Object.hasOwn(requiredChecks, report?.mode)) hardFailures.push(`invalid acceptance mode: ${report?.mode ?? "missing"}`);
  const checks = Array.isArray(report?.checks) ? report.checks : [];
  if (!Array.isArray(report?.checks)) hardFailures.push("checks must be an array");
  const sweep = Array.isArray(report?.model_sweep) ? report.model_sweep : [];
  if (!Array.isArray(report?.model_sweep)) hardFailures.push("model_sweep must be an array");
  const names = new Set();
  for (const check of checks) {
    if (!check?.name || names.has(check.name)) hardFailures.push(`duplicate or missing check name: ${check?.name ?? "missing"}`);
    names.add(check?.name);
    if (!["passed", "warning", "failed", "inconclusive"].includes(check?.status)) hardFailures.push(`${check?.name ?? "check"}: invalid status ${check?.status}`);
	if (typeof check?.required !== "boolean") hardFailures.push(`${check?.name ?? "check"}: required must be boolean`);
    if (check.status === "warning") warnings.push(`${check.name}: ${check.detail || "warning"}`);
  }
  const knownClassifications = new Set(Object.values(classifications));
  for (const item of sweep) {
	if (!item || typeof item !== "object" || !knownClassifications.has(item.classification)) {
	  hardFailures.push(`invalid model observation classification: ${item?.classification ?? "missing"}`);
	}
  }
  // A malformed report fails closed even when it also never completed:
  // the report itself cannot be trusted, so there is no verdict to give.
  if (hardFailures.length) return { verdict: "fail", release_blocking: true, reasons: hardFailures, warnings };
  // An incomplete run is evidence of nothing about the product. A harness
  // death — a Playground timeout, a crashed runner — must never read as a
  // product failure, however green or red the evidence collected so far
  // looks: the honest signal is "no verdict". The runner still exits
  // non-zero on an incomplete run (see run.mjs), so no gate goes green on
  // a run that produced no verdict; only the release signal changes.
  if (report?.execution?.completed !== true) {
    const reasons = ["acceptance execution did not complete"];
    const harness = checks.find((check) => check.name === "harness" && check.status === "failed");
    if (harness?.detail) reasons.push(`harness: ${safeExcerpt(harness.detail)}`);
    return { verdict: "inconclusive", release_blocking: false, override_eligible: false, reasons, warnings };
  }
  for (const check of checks) {
	if (check.required && check.status === "warning") hardFailures.push(`${check.name}: required checks cannot be warnings`);
    if (check.required && check.status === "failed") hardFailures.push(`${check.name}: ${check.detail || "failed"}`);
  }
  if (report?.mode === "live" && sweep.length === 0) hardFailures.push("live acceptance produced no model observations");
  const productRegressions = sweep.filter((item) => item?.classification === classifications.productRegression);
  if (productRegressions.length) hardFailures.push(`${productRegressions.length} candidate-only live model regression(s)`);
  const healthy = sweep.filter((item) => item?.classification === classifications.pass);
  const externalFailures = sweep.filter((item) => [
    classifications.dependencyOutage,
    classifications.rateLimited,
    classifications.modelDrift,
    classifications.authConfig,
    classifications.providerContractDrift,
  ].includes(item?.classification));
  const overrideableExternalFailures = sweep.filter((item) => [
	classifications.dependencyOutage,
	classifications.rateLimited,
	classifications.modelDrift,
	classifications.providerContractDrift,
  ].includes(item?.classification));
  const attributionUnknown = sweep.filter((item) => item?.classification === classifications.attributionInconclusive);
  const modelEvidence = checks.find((check) => check.name === "model-sweep-evidence");
  const requiredPassed = (name) => checks.some((check) => check.name === name && check.required === true && check.status === "passed");
	const noHealthyExternalEvidence = report?.mode === "live" && sweep.length > 0 && healthy.length === 0 &&
	  overrideableExternalFailures.length === sweep.length && modelEvidence?.required === true && modelEvidence?.status === "inconclusive" &&
	  ["docker-health", "anonymous-provider-automation", "model-sweep-completeness", "cleanup"].every(requiredPassed);
  const required = noHealthyExternalEvidence
	? ["docker-health", "anonymous-provider-automation", "model-sweep-completeness", "model-sweep-evidence", "cleanup"]
    : (requiredChecks[report?.mode] ?? []);
  for (const name of required) {
    if (!checks.some((check) => check.name === name && check.required === true)) hardFailures.push(`required check missing: ${name}`);
  }
  if (!report?.execution?.commit) hardFailures.push("report is not bound to a source commit");
  const candidateImage = String(report?.execution?.candidate_image || "");
  const candidateDigest = String(report?.execution?.candidate_digest || "");
  const candidateRevision = String(report?.execution?.candidate_revision || "");
  if (candidateImage) {
	const match = candidateImage.match(/@(sha256:[0-9a-f]{64})$/);
	if (!match) hardFailures.push("candidate image is not pinned by a canonical sha256 digest");
	else if (candidateDigest !== match[1]) hardFailures.push("candidate digest does not match candidate image");
	if (!candidateRevision) hardFailures.push("candidate report is missing revision evidence");
	else if (candidateRevision !== report.execution.commit) hardFailures.push("candidate revision does not match report commit");
	} else if (candidateDigest || candidateRevision) {
	hardFailures.push("candidate evidence is present without a candidate image");
  }
  if (hardFailures.length) return { verdict: "fail", release_blocking: true, reasons: hardFailures, warnings };
  if (attributionUnknown.length) {
    return {
      verdict: "inconclusive",
      release_blocking: false,
      override_eligible: false,
      reasons: [`${attributionUnknown.length} candidate/control result(s) could not be attributed`],
      warnings,
    };
  }
  const inconclusiveChecks = checks.filter((check) => check.required === true && check.status === "inconclusive");
  if (inconclusiveChecks.length) {
    if (report?.mode === "deterministic") {
      return { verdict: "fail", release_blocking: true, reasons: inconclusiveChecks.map((check) => `${check.name}: ${check.detail || "no evidence"}`), warnings };
    }
    const overrideEligible = noHealthyExternalEvidence && inconclusiveChecks.length === 1 && inconclusiveChecks[0].name === "model-sweep-evidence";
    return {
      verdict: "inconclusive",
      release_blocking: false,
      override_eligible: overrideEligible,
      reasons: inconclusiveChecks.map((check) => `${check.name}: ${check.detail || "no evidence"}`),
      warnings,
    };
  }
  if (!healthy.length) {
	if (report?.mode === "deterministic") {
	  return { verdict: "fail", release_blocking: true, override_eligible: false, reasons: ["deterministic acceptance produced no passing model evidence"], warnings };
	}
    return {
      verdict: "inconclusive",
      release_blocking: false,
      override_eligible: noHealthyExternalEvidence,
      reasons: ["no anonymous live model produced usable release evidence"],
      warnings: [...warnings, `${externalFailures.length} external observation(s) were unavailable`],
    };
  }
  // A release pass needs breadth, not one lucky provider: a single healthy
  // provider proves only that provider, and a router on it could still be
  // blessing a gateway fault. Deterministic runs are exempt — their
  // fixture fleet is one provider by design.
  const healthyProviders = new Set(healthy.map((item) => item?.provider).filter(Boolean)).size;
  if (report?.mode === "live" && healthyProviders < 2) {
    return {
      verdict: "fail",
      release_blocking: true,
      override_eligible: false,
      reasons: [`live acceptance passed on only ${healthyProviders} healthy provider(s); a release pass needs at least 2 healthy providers`],
      warnings,
    };
  }
  if (warnings.length || externalFailures.length) {
    return {
      verdict: "pass_with_warnings",
      release_blocking: false,
      override_eligible: false,
      reasons: [`${healthy.length} live model observation(s) passed`],
      warnings: [...warnings, `${externalFailures.length} external observation(s) were unavailable`],
    };
  }
  return { verdict: "pass", release_blocking: false, override_eligible: false, reasons: [`${healthy.length} live model observation(s) passed`], warnings: [] };
}

export function safeExcerpt(value, limit = 240) {
  return String(value || "").replace(/\s+/g, " ").trim().slice(0, limit);
}
