import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import test from "node:test";
import { planLiveDispatch } from "./dispatch.mjs";
import {
  buildRoutePlans,
  chatCompletionPassed,
  classifications,
  classifyClaudeLaneEnd,
  classifyObservation,
  classifyPairedObservation,
  completedRelayChat,
  pairedCheckStatus,
  evaluatePolicy,
  directProviderObservation,
  gatewayProviderTimeoutSeconds,
  isFreeModel,
  isRouterRelay,
  lastGatewayErrorText,
  normalizeModelId,
  playgroundPayload,
  postRestartChatCounts,
  requiredChecks,
  routeResultPassed,
  schema,
  selectHealthyModels,
  sendWithReplay,
} from "./core.mjs";

function manualDispatch(overrides = {}) {
  return {
    GITHUB_SHA: "a".repeat(40),
    GITHUB_RUN_ID: "123",
    GITHUB_RUN_ATTEMPT: "1",
    GITHUB_REPOSITORY: "example/gateway",
    GITHUB_WORKFLOW_REF: "example/gateway/.github/workflows/live-acceptance.yml@refs/heads/main",
    GITHUB_EVENT_NAME: "workflow_dispatch",
    LLMGW_DISPATCH_REASON: "Recheck the provider after its outage ended",
    LLMGW_DISPATCH_ENFORCE: "true",
    LLMGW_DISPATCH_ALLOW_INCONCLUSIVE: "false",
    ...overrides,
  };
}

test("only overlapping manual runs of the exact candidate and policy share a group", () => {
  const original = planLiveDispatch(manualDispatch());
  const repeated = planLiveDispatch(manualDispatch({
    GITHUB_RUN_ID: "124",
    GITHUB_RUN_ATTEMPT: "2",
    LLMGW_DISPATCH_REASON: "Collect current evidence for the same candidate",
  }));
  assert.equal(original.manual, true);
  assert.equal(repeated.group, original.group);
  assert.equal(repeated.diagnostic_reason, "Collect current evidence for the same candidate");
  assert.equal(repeated.run_id, "124");
  assert.equal(repeated.run_attempt, "2");
  assert.equal(Object.hasOwn(repeated, "policy"), false, "request context is not acceptance evidence");
  assert.equal(Object.hasOwn(repeated, "verdict"), false);

  for (const change of [
    { GITHUB_SHA: "b".repeat(40) },
    { LLMGW_DISPATCH_IMAGE: `registry.example.invalid/gateway@sha256:${"c".repeat(64)}` },
    { LLMGW_DISPATCH_ENFORCE: "false" },
    { LLMGW_DISPATCH_ALLOW_INCONCLUSIVE: "true" },
    { LLMGW_DISPATCH_OVERRIDE_REASON: "Documented dependency outage" },
    { LLMGW_DISPATCH_OVERRIDE_ISSUE: "42" },
  ]) {
    assert.notEqual(planLiveDispatch(manualDispatch(change)).group, original.group, JSON.stringify(change));
  }
  const reasonCase = (reason) => planLiveDispatch(manualDispatch({ LLMGW_DISPATCH_OVERRIDE_REASON: reason })).group;
  assert.notEqual(reasonCase("dependency a"), reasonCase("dependency A"), "case-distinct inputs cannot collapse in Actions");
});

test("every direct manual request needs a bounded diagnostic reason", () => {
  for (const reason of ["", " \n\t", "x".repeat(501)]) {
    assert.throws(() => planLiveDispatch(manualDispatch({ LLMGW_DISPATCH_REASON: reason })), /diagnostic reason/);
  }
  assert.equal(planLiveDispatch(manualDispatch({ LLMGW_DISPATCH_REASON: " x " })).diagnostic_reason, "x");
  assert.equal(planLiveDispatch(manualDispatch({ LLMGW_DISPATCH_REASON: "x".repeat(500) })).diagnostic_reason.length, 500);
});

test("scheduled drift and reusable release calls cannot be cancelled by manual concurrency", () => {
  const manual = planLiveDispatch(manualDispatch());
  for (const caller of [
    { GITHUB_EVENT_NAME: "schedule" },
    { GITHUB_EVENT_NAME: "push", GITHUB_WORKFLOW_REF: "example/gateway/.github/workflows/release.yml@refs/tags/v0.0.0" },
    { GITHUB_EVENT_NAME: "workflow_dispatch", GITHUB_WORKFLOW_REF: "example/gateway/.github/workflows/release.yml@refs/heads/main" },
  ]) {
    const env = manualDispatch({ ...caller, LLMGW_DISPATCH_REASON: "" });
    const current = planLiveDispatch(env);
    assert.equal(current.manual, false);
    assert.notEqual(current.group, manual.group);
    assert.notEqual(planLiveDispatch({ ...env, GITHUB_RUN_ID: "124" }).group, current.group);
    assert.notEqual(planLiveDispatch({ ...env, GITHUB_RUN_ATTEMPT: "2" }).group, current.group);
  }
});

test("invalid candidate identity or policy cannot produce a concurrency plan", () => {
  for (const change of [
    { GITHUB_SHA: "main" },
    { GITHUB_RUN_ID: "" },
    { GITHUB_RUN_ATTEMPT: "0" },
    { GITHUB_REPOSITORY: "" },
    { GITHUB_WORKFLOW_REF: "" },
    { LLMGW_DISPATCH_ENFORCE: "yes" },
    { LLMGW_DISPATCH_ALLOW_INCONCLUSIVE: "yes" },
  ]) assert.throws(() => planLiveDispatch(manualDispatch(change)));
});

test("a Playground answer is read whether it streamed or not", () => {
  assert.deepEqual(playgroundPayload("application/json", '{"served":{"provider":"a"}}'), { served: { provider: "a" } });
  assert.equal(playgroundPayload("application/json", "not json"), null);
  const stream = 'event: route\ndata: {"served":{"provider":"a"}}\n\nevent: delta\ndata: {"text":"ok"}\n\nevent: done\r\ndata: {"served":{"provider":"a"},"project_id":"p"}\r\n\r\n';
  assert.deepEqual(playgroundPayload("text/event-stream", stream), { served: { provider: "a" }, project_id: "p" }, "a stream's payload is its done event");
  assert.equal(playgroundPayload("text/event-stream", 'event: route\ndata: {}\n\nevent: error\ndata: {"error":{"message":"failed"}}\n\n'), null, "a stream that failed has none");
});

test("the gateway gives up on a provider before the harness gives up on the gateway", () => {
  assert.equal(gatewayProviderTimeoutSeconds(180_000), 120);
  assert.equal(gatewayProviderTimeoutSeconds(5_000), 3);
  assert.equal(gatewayProviderTimeoutSeconds(1_000), 1);
  for (const limit of [5_000, 60_000, 180_000, 600_000]) {
    assert.ok(gatewayProviderTimeoutSeconds(limit) * 1000 < limit, `limit ${limit}`);
  }
});

test("an unusable 2xx answer is replayed once and errors never are", async () => {
  const passed = (result) => result.status === 200 && Boolean(result.text);
  const sender = (...answers) => {
    let calls = 0;
    const send = async () => answers[Math.min(calls++, answers.length - 1)];
    return { send, calls: () => calls };
  };

  let probe = sender({ status: 200, text: "hello" });
  let outcome = await sendWithReplay(probe.send, passed);
  assert.equal(probe.calls(), 1);
  assert.deepEqual(outcome, { result: { status: 200, text: "hello" }, first: null });

  probe = sender({ status: 200, text: "", finish_reason: "length" }, { status: 200, text: "hello" });
  outcome = await sendWithReplay(probe.send, passed);
  assert.equal(probe.calls(), 2);
  assert.equal(outcome.result.text, "hello");
  assert.equal(outcome.first.finish_reason, "length");

  probe = sender({ status: 200, text: "" }, { status: 200, text: "" });
  outcome = await sendWithReplay(probe.send, passed);
  assert.equal(probe.calls(), 2, "a replay is sent only once");
  assert.equal(passed(outcome.result), false);

  for (const status of [400, 429, 500, 0]) {
    probe = sender({ status, text: "" });
    outcome = await sendWithReplay(probe.send, passed);
    assert.equal(probe.calls(), 1, `status ${status} is not replayed`);
    assert.equal(outcome.first, null);
  }
});

test("chat evidence requires text from the expected served model", () => {
  const result = (content, model = "model") => ({
    status: 200,
    json: { model, choices: [{ message: { content } }] },
  });
  assert.equal(chatCompletionPassed(result("ok"), "model"), true);
  assert.equal(chatCompletionPassed(result(""), "model"), false);
  assert.equal(chatCompletionPassed(result(null), "model"), false);
  assert.equal(chatCompletionPassed(result("ok", "other"), "model"), false);
  assert.equal(chatCompletionPassed({ ...result("ok"), status: 502 }, "model"), false);
});

test("free model selection is provider-specific", () => {
  assert.equal(isFreeModel("opencode-zen", "deepseek-v4-flash-free"), true);
  assert.equal(isFreeModel("opencode-zen", "big-pickle"), true);
  assert.equal(isFreeModel("opencode-zen", "paid-model"), false);
  assert.equal(isFreeModel("kilo-code", "vendor/model:free"), true);
  assert.equal(isFreeModel("kilo-code", "kilo-auto/free"), true);
  assert.equal(isFreeModel("openai", "model:free"), false);
});

test("direct provider soft errors are never valid success envelopes", () => {
	const observation = directProviderObservation({ status: 200, json: { error: { message: "overloaded", code: 502 } }, text: '{"error":{"message":"overloaded","code":502}}' }, "", "model");
  assert.equal(observation.validEnvelope, false);
  assert.equal(observation.error, "overloaded");
	assert.equal(observation.status, 502);
	assert.equal(classifyObservation(observation), classifications.dependencyOutage);
});

test("a router model's direct answer under another model name is a served answer", () => {
  const routed = directProviderObservation(
    { status: 200, json: { model: "vendor/chosen-model", choices: [{ message: { content: "hi" } }] } },
    "hi", "router/auto",
  );
  assert.equal(routed.validEnvelope, true);
  assert.equal(routed.servedModel, "vendor/chosen-model");
  // A gateway timeout beside a provider that answers directly is an outage of
  // the gateway's attempt, not an unattributable result.
  assert.equal(
    classifyPairedObservation({ status: 0, timedOut: true, error: "timeout" }, routed),
    classifications.dependencyOutage,
  );
  const empty = directProviderObservation({ status: 200, json: { model: "vendor/chosen-model" } }, "", "router/auto");
  assert.equal(empty.validEnvelope, false);
});

test("a gateway answer for a router model is a faithful relay, not a regression", () => {
  // Live runs: kilo-auto/free served reflection/beam-contributor on Dec 5
  // and nvidia/nemotron-3-ultra-550b-a55b:free on Dec 6, and
  // openrouter/free served liquid/lfm-3-1.7b:free then
  // particle-ai/particle-1:free. The router picks a different model per
  // call, so the gateway's served name is not compared with the direct
  // probe's served name — only the provider's own failure to echo the
  // requested id proves the id is a router.
  const kiloGateway = { status: 200, validEnvelope: false, hasText: true, upstreamModel: "nvidia/nemotron-3-ultra-550b-a55b:free", requestedModel: "kilo-auto/free" };
  const kiloDirect = { status: 200, validEnvelope: true, upstreamModel: "reflection/beam-contributor", requestedModel: "kilo-auto/free" };
  assert.equal(isRouterRelay(kiloGateway, kiloDirect), true);
  assert.equal(classifyPairedObservation(kiloGateway, kiloDirect), classifications.pass);
  // Pollinations openai-fast: neither side carries a model name at all.
  const pollinationsGateway = { status: 200, validEnvelope: false, hasText: true, upstreamModel: null, requestedModel: "openai-fast" };
  const pollinationsDirect = { status: 200, validEnvelope: true, upstreamModel: null, requestedModel: "openai-fast" };
  assert.equal(isRouterRelay(pollinationsGateway, pollinationsDirect), true);
  assert.equal(classifyPairedObservation(pollinationsGateway, pollinationsDirect), classifications.pass);
  // A concrete model the provider echoes exactly: a differing gateway
  // name stays a product regression.
  const concreteGateway = { status: 200, validEnvelope: false, hasText: true, upstreamModel: "other-model", requestedModel: "real-model" };
  const concreteDirect = { status: 200, validEnvelope: true, upstreamModel: "real-model", requestedModel: "real-model" };
  assert.equal(isRouterRelay(concreteGateway, concreteDirect), false);
  assert.equal(classifyPairedObservation(concreteGateway, concreteDirect), classifications.productRegression);
  // No usable text from the gateway: not a relay even for a router.
  const emptyGateway = { status: 200, validEnvelope: false, hasText: false, upstreamModel: "nvidia/nemotron-3-ultra-550b-a55b:free", requestedModel: "kilo-auto/free" };
  assert.equal(isRouterRelay(emptyGateway, kiloDirect), false);
  assert.equal(classifyPairedObservation(emptyGateway, kiloDirect), classifications.productRegression);
  // Direct probe rate-limited: attribution stays unknown, never a pass.
  const limitedDirect = { status: 429, validEnvelope: false, upstreamModel: null, requestedModel: "kilo-auto/free" };
  assert.equal(isRouterRelay(kiloGateway, limitedDirect), false);
  assert.equal(classifyPairedObservation(kiloGateway, limitedDirect), classifications.attributionInconclusive);
});

test("model ids are normalised before an echo is judged", () => {
  assert.equal(normalizeModelId("  Kilo-Auto/Free ", "kilo-code"), "kilo-auto/free");
  assert.equal(normalizeModelId("kilo-code/kilo-auto/free", "kilo-code"), "kilo-auto/free");
  assert.equal(normalizeModelId("KILO-CODE/KILO-AUTO/FREE", "kilo-code"), "kilo-auto/free");
  assert.equal(normalizeModelId("vendor/chosen-model", "kilo-code"), "vendor/chosen-model");
  assert.equal(normalizeModelId(null, "kilo-code"), "");
  // A differently-cased echo from the gateway is an echo, not a relay:
  // the gateway serving the requested id under another case is a
  // mismatch only when the provider echoes it exactly.
  const casedGateway = { status: 200, validEnvelope: false, hasText: true, upstreamModel: "Kilo-Auto/Free", requestedModel: "kilo-auto/free", provider: "kilo-code" };
  const echoingDirect = { status: 200, validEnvelope: true, upstreamModel: "kilo-auto/free", requestedModel: "kilo-auto/free", provider: "kilo-code" };
  assert.equal(isRouterRelay(casedGateway, echoingDirect), false);
  assert.equal(classifyPairedObservation(casedGateway, echoingDirect), classifications.productRegression);
  // A provider-qualified echo is an echo too, even though the raw
  // strings differ: the provider serves the requested id under its own
  // qualifier, so the id is a concrete model, not a router.
  const qualifiedDirect = { status: 200, validEnvelope: true, upstreamModel: "kilo-code/kilo-auto/free", requestedModel: "kilo-auto/free", provider: "kilo-code" };
  assert.equal(isRouterRelay(casedGateway, qualifiedDirect), false);
  assert.equal(classifyPairedObservation(casedGateway, qualifiedDirect), classifications.productRegression);
  // A genuinely different served name on both sides is still a relay.
  const relayGateway = { status: 200, validEnvelope: false, hasText: true, upstreamModel: "other-model", requestedModel: "kilo-auto/free", provider: "kilo-code" };
  const relayDirect = { status: 200, validEnvelope: true, upstreamModel: "reflection/beam-contributor", requestedModel: "kilo-auto/free", provider: "kilo-code" };
  assert.equal(isRouterRelay(relayGateway, relayDirect), true);
  assert.equal(classifyPairedObservation(relayGateway, relayDirect), classifications.pass);
});

test("the API and Playground call sites classify with a full observation", () => {
  // recordLiveCheck (chat/messages) used to pass no hasText, upstreamModel
  // or requestedModel, so a router relay there could never pass and a
  // concrete mismatch could never be told from one. With the full
  // observation a router relay passes and an echoed concrete model stays
  // a product regression.
  const apiGateway = { status: 200, validEnvelope: false, hasText: true, upstreamModel: "nvidia/nemotron-3-ultra-550b-a55b:free", requestedModel: "kilo-auto/free", provider: "kilo-code" };
  const apiDirect = { status: 200, validEnvelope: true, upstreamModel: "reflection/beam-contributor", requestedModel: "kilo-auto/free", provider: "kilo-code" };
  assert.equal(classifyPairedObservation(apiGateway, apiDirect), classifications.pass);
  const apiEcho = { status: 200, validEnvelope: true, upstreamModel: "real-model", requestedModel: "real-model", provider: "kilo-code" };
  const apiMismatch = { status: 200, validEnvelope: false, hasText: true, upstreamModel: "other-model", requestedModel: "real-model", provider: "kilo-code" };
  assert.equal(classifyPairedObservation(apiMismatch, apiEcho), classifications.productRegression);
  // The Playground passes the served model from its payload instead of a
  // response `model` field; the shape is the same once built.
  const playgroundGateway = { status: 200, validEnvelope: false, hasText: true, upstreamModel: "liquid/lfm-3-1.7b:free", requestedModel: "openrouter/free", provider: "pollinations" };
  const playgroundDirect = { status: 200, validEnvelope: true, upstreamModel: "particle-ai/particle-1:free", requestedModel: "openrouter/free", provider: "pollinations" };
  assert.equal(classifyPairedObservation(playgroundGateway, playgroundDirect), classifications.pass);
  const playgroundEmpty = { ...playgroundGateway, hasText: false };
  assert.equal(classifyPairedObservation(playgroundEmpty, playgroundDirect), classifications.productRegression);
});

test("a router-substituted post-restart answer counts as served evidence", () => {
  // The live runs showed the quirk: Kilo's router served
  // nvidia/nemotron-3.5-super-vl:free for requested kilo-auto/free, the
  // exact model-name check failed, and restart-api-evidence went
  // inconclusive even though the gateway served a real answer after the
  // restart. The paired classification is the verdict that counts.
  const relayResult = { status: 200, json: { model: "nvidia/nemotron-3.5-super-vl:free", choices: [{ message: { content: "hi" } }] } };
  const relayGateway = { status: 200, validEnvelope: false, hasText: true, upstreamModel: "nvidia/nemotron-3.5-super-vl:free", requestedModel: "kilo-auto/free", provider: "kilo-code" };
  const relayDirect = { status: 200, validEnvelope: true, upstreamModel: "nvidia/nemotron-3-ultra-550b-a55b:free", requestedModel: "kilo-auto/free", provider: "kilo-code" };
  assert.equal(classifyPairedObservation(relayGateway, relayDirect), classifications.pass);
  assert.equal(postRestartChatCounts(relayResult, "kilo-auto/free", classifications.pass), true);
  // The same served answer does not count when the provider echoes the
  // requested id exactly — then it is a concrete mismatch, a product
  // regression, not a relay.
  const echoingDirect = { status: 200, validEnvelope: true, upstreamModel: "kilo-auto/free", requestedModel: "kilo-auto/free", provider: "kilo-code" };
  assert.equal(classifyPairedObservation(relayGateway, echoingDirect), classifications.productRegression);
  assert.equal(postRestartChatCounts(relayResult, "kilo-auto/free", classifications.productRegression), false);
  // Nor when the direct probe could not attribute it.
  assert.equal(postRestartChatCounts(relayResult, "kilo-auto/free", classifications.attributionInconclusive), false);
  // A concrete model served under its own id counts on the exact check
  // alone, whatever the paired verdict says.
  const exactResult = { status: 200, json: { model: "real-model", choices: [{ message: { content: "hi" } }] } };
  assert.equal(postRestartChatCounts(exactResult, "real-model", classifications.pass), true);
  // And a failed answer never counts.
  const failedResult = { status: 500, json: { model: "kilo-auto/free", choices: [] } };
  assert.equal(postRestartChatCounts(failedResult, "kilo-auto/free", classifications.dependencyOutage), false);
});

test("restart-api-evidence counts post-restart calls from the paired classification", async () => {
  const source = await readFile(new URL("./run.mjs", import.meta.url), "utf8");
  // The restart loop takes the served verdict from recordLiveCheck
  // instead of the exact model-name check alone.
  assert.match(source, /else ok = await recordLiveCheck\(`restart-chat:\$\{target\}`, false, result, healthy\[0\]\);/);
  assert.match(source, /if \(ok\) restartPasses\+\+;/);
  // And recordLiveCheck returns that verdict from the counting rule.
  assert.match(source, /return postRestartChatCounts\(result, finalModel\.model, classification\);/);
});

test("confirmed chat aliases report success while direct names and incomplete responses stay strict", () => {
  const observation = (model) => ({
    status: 200, requestedModel: "vendor/latest", upstreamModel: model, provider: "test",
    hasText: true, validEnvelope: true,
    json: { choices: [{ finish_reason: "stop", message: { content: "ok" } }] },
  });
  const gateway = { ...observation("vendor/v2"), validEnvelope: false };
  const direct = { ...observation("vendor/v3"), firstRelayComplete: completedRelayChat(observation("vendor/v1")) };
  const status = (name, g, d) => pairedCheckStatus(name, classifyPairedObservation(g, d), g, d);
  const checks = ["chat:direct", "chat:one", "chat:two", "chat:three", "restart-chat:direct", "restart-chat:three"]
    .map((name) => ({ name, ...status(name, gateway, direct) }));
  for (const check of checks) assert.equal(check.status, "passed");
  const policy = (extra, sweep = []) => evaluatePolicy({
    schema, mode: "live", execution: { completed: true, commit: "a".repeat(40) },
    checks: [...requiredChecks.live.map((name) => ({ name, required: true, status: "passed" })), ...extra],
    model_sweep: [...["a", "b"].map((provider) => ({ provider, classification: classifications.pass })), ...sweep],
  });
  assert.equal(policy(checks).verdict, "pass");
  assert.deepEqual(policy(checks).warnings, []);
  assert.equal(policy(checks, [{ classification: classifications.rateLimited }]).verdict, "pass_with_warnings");

  const replay = (first) => status("chat:replay", {
    ...gateway, firstEvidence: { status: first.status }, firstRelayComplete: completedRelayChat(first),
  }, direct);
  assert.deepEqual(replay(observation("vendor/v1")), { status: "passed", required: false });
  const truncated = observation("vendor/v1");
  truncated.json.choices[0].finish_reason = "length";
  for (const first of [truncated, observation(null), { status: 200, json: {} }]) {
    const result = replay(first);
    assert.deepEqual(result, { status: "passed", required: false, replayWarning: true });
    const replayCheck = { name: "replay:chat:replay", required: false, status: "warning" };
    assert.equal(policy([{ name: "chat:replay", ...result }, replayCheck]).verdict, "pass_with_warnings");
  }

  const mismatch = status("chat:wrong", gateway, { ...direct, upstreamModel: "test/VENDOR/LATEST" });
  assert.deepEqual(mismatch, { status: "failed", required: true });
  assert.equal(policy([{ name: "chat:wrong", ...mismatch }]).verdict, "fail");
  const missing = status("chat:unproven", gateway, { status: 429, validEnvelope: false });
  assert.deepEqual(missing, { status: "inconclusive", required: true });
  assert.equal(policy([{ name: "chat:unproven", ...missing }]).verdict, "inconclusive");
  assert.equal(status("chat:single", gateway, { ...direct, firstRelayComplete: false }).status, "warning");
  assert.equal(status("messages:one", gateway, direct).status, "warning");
  for (const json of [
    {}, { choices: [{ finish_reason: "length", message: { content: "partial" } }] },
    { choices: [{ finish_reason: "stop", message: { reasoning: "only reasoning" } }] },
    { choices: [{ finish_reason: "stop", message: { content: "   " } }] },
    { ...gateway.json, error: { code: 500 } },
  ]) {
    assert.equal(completedRelayChat({ ...direct, json }), false);
    assert.equal(status("chat:partial", { ...gateway, json }, direct).status, "warning");
    assert.equal(status("chat:partial", gateway, { ...direct, json }).status, "warning");
  }
  assert.equal(status("chat:no-id", { ...gateway, upstreamModel: null }, direct).status, "warning");
  assert.equal(status("chat:no-id", gateway, { ...direct, upstreamModel: null }).status, "warning");
  assert.equal(status("chat:no-text", { ...gateway, hasText: false }, direct).status, "failed");
});

test("a relay pass needs a second direct probe to agree", () => {
  // run.mjs only lets a relay through when a second probe agrees with the
  // first; these are the outcomes that decision produces.
  const gateway = { status: 200, validEnvelope: false, hasText: true, upstreamModel: "nvidia/nemotron-3-ultra-550b-a55b:free", requestedModel: "kilo-auto/free", provider: "kilo-code" };
  const firstProbe = { status: 200, validEnvelope: true, upstreamModel: "reflection/beam-contributor", requestedModel: "kilo-auto/free", provider: "kilo-code" };
  assert.equal(isRouterRelay(gateway, firstProbe), true, "first probe says router");
  // Second probe agrees: the relay passes.
  const agreeingProbe = { status: 200, validEnvelope: true, upstreamModel: "nvidia/nemotron-3-ultra-550b-a55b:free", requestedModel: "kilo-auto/free", provider: "kilo-code" };
  assert.equal(isRouterRelay(gateway, agreeingProbe), true);
  assert.equal(classifyPairedObservation(gateway, agreeingProbe), classifications.pass);
  // Second probe echoes the requested id: the id is a concrete model, so
  // the gateway's differing name is a product regression.
  const echoingProbe = { status: 200, validEnvelope: true, upstreamModel: "kilo-auto/free", requestedModel: "kilo-auto/free", provider: "kilo-code" };
  assert.equal(isRouterRelay(gateway, echoingProbe), false);
  assert.equal(classifyPairedObservation(gateway, echoingProbe), classifications.productRegression);
  // Second probe fails: one probe is not enough to pass, and the result
  // stays unattributed instead of passing or regressing on one probe.
  const limitedProbe = { status: 429, validEnvelope: false, upstreamModel: null, requestedModel: "kilo-auto/free", provider: "kilo-code" };
  assert.equal(isRouterRelay(gateway, limitedProbe), false);
  assert.equal(classifyPairedObservation(gateway, limitedProbe), classifications.attributionInconclusive);
});

test("live sweep records the served model name beside the requested id", async () => {
  const source = await readFile(new URL("./run.mjs", import.meta.url), "utf8");
  assert.match(source, /served_model: result\.json\?\.model \?\? null/);
});

test("every paired-classification call site builds its observation with the shared helper", async () => {
  const source = await readFile(new URL("./run.mjs", import.meta.url), "utf8");
  assert.match(source, /function buildPairedObservation\(result, \{ text, requestedModel, provider, validEnvelope, upstreamModel, error \}\)/);
  assert.match(source, /hasText: Boolean\(text\),\s+upstreamModel: upstreamModel \?\? result\?\.json\?\.model \?\? null,\s+requestedModel,/);
  // Three call sites (sweep, API live check, Playground) plus the
  // definition itself.
  assert.equal(source.match(/buildPairedObservation\(/g).length, 4);
  assert.equal(source.match(/classifyPairedObservation\(gatewayObservation, direct\)/g).length, 3);
  // No call site builds its observation inline any more.
  assert.doesNotMatch(source, /classifyPairedObservation\(\n?\s*\{ \.\.\.result/);
  assert.doesNotMatch(source, /classifyPairedObservation\(\{ status: response\.status\(\)/);
  // Every direct probe goes through the second-probe helper: the first
  // probe alone can no longer decide a relay pass.
  assert.match(source, /async function pairedDirectProbe\(provider, model, gatewayObservation\)/);
  assert.equal(source.match(/await directProviderProbe\(/g).length, 2);
  assert.equal(source.match(/await pairedDirectProbe\(/g).length, 3);
});

test("live results distinguish external availability from product regressions", () => {
  assert.equal(classifyObservation({ status: 200, validEnvelope: true }), classifications.pass);
  assert.equal(classifyObservation({ status: 200, validEnvelope: false }), classifications.productRegression);
  assert.equal(classifyObservation({ status: 429 }), classifications.rateLimited);
  assert.equal(classifyObservation({ status: 503 }), classifications.dependencyOutage);
  assert.equal(classifyObservation({ timedOut: true }), classifications.dependencyOutage);
  assert.equal(classifyObservation({ status: 400, error: "Model is unavailable" }), classifications.modelDrift);
  assert.equal(classifyObservation({ status: 401 }), classifications.authConfig);
  assert.equal(classifyObservation({ status: 400, error: "invalid messages array" }), classifications.productRegression);
  assert.equal(classifyPairedObservation(
    { status: 502, error: "gateway failed" },
    { status: 200, validEnvelope: true },
	), classifications.dependencyOutage);
	assert.equal(classifyPairedObservation(
	  { status: 200, validEnvelope: false },
	  { status: 200, validEnvelope: true },
	), classifications.productRegression);
  assert.equal(classifyPairedObservation(
    { status: 400, error: "Model is unavailable" },
    { status: 400, error: "Model is unavailable" },
  ), classifications.modelDrift);
  assert.equal(classifyPairedObservation(
    { status: 200, validEnvelope: false },
    { status: 200, validEnvelope: false },
  ), classifications.providerContractDrift);
  assert.equal(classifyPairedObservation(
    { status: 200, validEnvelope: false },
    { status: 429, validEnvelope: false },
  ), classifications.attributionInconclusive);
  assert.equal(classifyPairedObservation(
    { status: 503, error: "circuit breaker open" },
    { status: 429, error: "Rate limit exceeded" },
  ), classifications.rateLimited);
});

test("healthy cohort prefers distinct providers and builds required routes", () => {
  const observations = [
    { provider: "zen", model: "a", classification: classifications.pass, text: "ok" },
    { provider: "zen", model: "b", classification: classifications.pass, text: "ok" },
    { provider: "kilo", model: "c", classification: classifications.pass, text: "ok" },
  ];
  const healthy = selectHealthyModels(observations);
  assert.deepEqual(healthy.map((item) => item.provider), ["zen", "kilo", "zen"]);
  const routes = buildRoutePlans(healthy);
  assert.deepEqual(routes.map((route) => [route.name, route.members.length, route.expectedAttempts]), [
    ["live-healthy", 3, 1],
    ["live-one-broken", 2, 2],
    ["live-two-broken", 3, 3],
  ]);
  assert.equal(routeResultPassed({
    served: { provider: "zen", model: "b" },
    fallback_trace: [{}, {}],
  }, routes[0].members), true);
  assert.equal(routeResultPassed({
    served: { provider: "fault-429", model: "fault-model" },
    fallback_trace: [{}],
  }, routes[1].members, routes[1].expectedAttempts), false);
  assert.equal(routeResultPassed({
    served: { provider: "zen", model: "a" },
    fallback_trace: [{}],
  }, routes[1].members, routes[1].expectedAttempts), false);
});

test("browser acceptance selects the message composer rather than tool editors", async () => {
  const source = await import("node:fs/promises").then(({ readFile }) =>
    readFile(new URL("./run.mjs", import.meta.url), "utf8"),
  );
  assert.match(source, /textarea\[placeholder\^=\"Send a message\"\]/);
  assert.doesNotMatch(source, /locator\("\.chat-composer textarea"\)/);
  assert.match(source, /\/admin\/api\/playground\/v1\/chat\/completions/);
  assert.match(source, /commandWithInput\(claudeCommand/);
  assert.match(source, /child\.stdin\.end\(input\)/);
  assert.match(source, /CLAUDE_CODE_DISABLE_UNKNOWN_MODEL_WINDOW_ENFORCEMENT: "1"/);
  assert.match(source, /modelOverrides: \{ "claude-sonnet-4-6": model \}/);
  assert.match(source, /"--settings", JSON\.stringify\(settings\)/);
  assert.match(source, /alwaysThinkingEnabled: false/);
  assert.match(source, /autoCompactEnabled: false/);
});

test("human-like UAT uses a gateway-visible mock and syncs catalogs before routes", async () => {
  const source = await import("node:fs/promises").then(({ readFile }) =>
    readFile(new URL("../uat-browser-journey.mjs", import.meta.url), "utf8"),
  );
  assert.match(source, /LLMGW_UAT_MOCK_BASE_URL/);
  assert.match(source, /providers\/opencode-zen\/refresh/);
  assert.match(source, /textarea\[placeholder\^=\"Send a message\"\]/);
  assert.match(source, /Expected 404 non-disclosure for out-of-scope route/);
});

test("deterministic fixture declares its proven Chat surface", async () => {
	const source = await readFile(new URL("./fixture-server.mjs", import.meta.url), "utf8");
	assert.match(source, /supported_endpoints: \["\/v1\/chat\/completions"\]/);
});

test("live sweep excludes unpublished diagnostic catalog rows", async () => {
  const source = await readFile(new URL("./run.mjs", import.meta.url), "utf8");
  assert.match(source, /row\?\.disabled !== true && row\?\.published !== false/);
  assert.match(source, /const catalogResponse = page\.waitForResponse/);
  assert.match(source, /const catalog = await catalogResponse/);
  assert.match(source, /await option\.waitFor\(\{ state: "visible"/);
});

test("a live pass needs at least two healthy providers", () => {
  const checks = requiredChecks.live.map((name) => ({ name, required: true, status: "passed" }));
  const single = {
    schema, mode: "live",
    execution: { started: true, completed: true, commit: "abc" },
    model_sweep: [{ provider: "kilo-code", model: "a", classification: classifications.pass }],
    checks,
  };
  const oneProvider = evaluatePolicy(single);
  assert.equal(oneProvider.verdict, "fail");
  assert.equal(oneProvider.release_blocking, true);
  assert.equal(oneProvider.override_eligible, false);
  assert.match(oneProvider.reasons.join(" "), /only 1 healthy provider/);
  // Two providers pass, even with just one model each.
  const twoProviders = evaluatePolicy({
    ...single,
    model_sweep: [
      { provider: "kilo-code", model: "a", classification: classifications.pass },
      { provider: "pollinations", model: "b", classification: classifications.pass },
    ],
  });
  assert.equal(twoProviders.verdict, "pass");
  assert.equal(twoProviders.release_blocking, false);
  // Three models across two providers pass too.
  const deep = evaluatePolicy({
    ...single,
    model_sweep: [
      { provider: "kilo-code", model: "a", classification: classifications.pass },
      { provider: "kilo-code", model: "b", classification: classifications.pass },
      { provider: "pollinations", model: "c", classification: classifications.pass },
    ],
  });
  assert.equal(deep.verdict, "pass");
  // Deterministic runs are exempt: their fixture fleet is one provider.
  const deterministic = {
    schema, mode: "deterministic",
    execution: { started: true, completed: true, commit: "abc" },
    model_sweep: [{ provider: "kilo-code", model: "a", classification: classifications.pass }],
    checks: requiredChecks.deterministic.map((name) => ({ name, required: true, status: "passed" })),
  };
  assert.equal(evaluatePolicy(deterministic).verdict, "pass");
});

test("release policy requires execution but tolerates external outages", () => {
  const required = ["docker-health", "model-sweep-completeness", "model-sweep-evidence", "api-evidence", "route-evidence", "playground-evidence", "restart-persistence", "restart-api-evidence", "cleanup"];
  const base = { schema, mode: "deterministic", execution: { started: true, completed: true, commit: "abc" }, checks: required.map((name) => ({ name, required: true, status: "passed" })), model_sweep: [] };
	assert.equal(evaluatePolicy(base).verdict, "fail");
  const unavailable = {
    ...base,
    model_sweep: [{ classification: classifications.rateLimited }],
  };
	assert.equal(evaluatePolicy(unavailable).release_blocking, true);
  const passed = {
    ...base,
    model_sweep: [{ classification: classifications.pass }],
  };
  assert.equal(evaluatePolicy(passed).verdict, "pass");
  const regression = {
    ...base,
    model_sweep: [{ classification: classifications.productRegression }],
  };
  assert.equal(evaluatePolicy(regression).release_blocking, true);
  const failed = {
    ...base,
    checks: [{ name: "route", required: true, status: "failed", detail: "wrong served model" }],
  };
  assert.equal(evaluatePolicy(failed).release_blocking, true);
  const inconclusive = {
    ...passed,
    checks: [{ name: "route-evidence", required: true, status: "inconclusive", detail: "provider rate limited" }],
  };
  assert.equal(evaluatePolicy(inconclusive).verdict, "fail");
});

test("only external all-provider outages are override eligible", () => {
  const report = {
    schema,
    mode: "live",
    execution: { started: true, completed: true, commit: "abc" },
    model_sweep: [{ classification: classifications.rateLimited }],
    checks: [
      { name: "docker-health", required: true, status: "passed" },
	  { name: "anonymous-provider-automation", required: true, status: "passed" },
	  { name: "model-sweep-completeness", required: true, status: "passed" },
	  { name: "model-sweep-evidence", required: true, status: "inconclusive" },
      { name: "cleanup", required: true, status: "passed" },
    ],
  };
  const policy = evaluatePolicy(report);
  assert.equal(policy.verdict, "inconclusive");
  assert.equal(policy.override_eligible, true);
});

test("an empty live sweep is never override eligible", () => {
	const checks = requiredChecks.live.map((name) => ({
	  name, required: true, status: name === "model-sweep-evidence" ? "inconclusive" : "passed",
	}));
  const report = {
	  schema,
	  mode: "live",
	  execution: { started: true, completed: true, commit: "abc" },
	  model_sweep: [],
	  checks,
  };
  const policy = evaluatePolicy(report);
	assert.equal(policy.verdict, "fail");
	assert.equal(policy.release_blocking, true);
	assert.match(policy.reasons.join(" "), /no model observations/);
	assert.notEqual(policy.override_eligible, true);
});

test("unrelated inconclusive checks cannot authorize an outage override", () => {
	const checks = requiredChecks.live.map((name) => ({
	  name, required: true, status: name === "api-evidence" ? "inconclusive" : "passed",
	}));
	const policy = evaluatePolicy({
	  schema, mode: "live", execution: { started: true, completed: true, commit: "abc" },
	  model_sweep: [{ classification: classifications.pass }], checks,
	});
	assert.equal(policy.override_eligible, false);
});

test("candidate digest must match the digest-qualified image", () => {
	const checks = requiredChecks.deterministic.map((name) => ({ name, required: true, status: "passed" }));
	const policy = evaluatePolicy({
	  schema, mode: "deterministic",
	  execution: {
		started: true, completed: true, commit: "abc",
		candidate_image: `ghcr.io/example/repo@sha256:${"a".repeat(64)}`,
		candidate_digest: `sha256:${"b".repeat(64)}`, candidate_revision: "abc",
	  },
	  model_sweep: [{ classification: classifications.pass }], checks,
	});
	assert.equal(policy.release_blocking, true);
	assert.match(policy.reasons.join(" "), /digest does not match/);
});

test("an incomplete run is inconclusive, never fail+blocking", () => {
  // Run 48445699537: the harness died in testPlayground on a 70s
  // waitForResponse timeout; execution.completed stayed false and the
  // playground, Claude and restart checks were never recorded, yet the
  // policy said fail + release_blocking even though every completed API
  // check passed (Messages 4/4, api 8/8, route 3/3).
  const report = {
    schema, mode: "live",
    execution: { started: true, completed: false, commit: "89f13ca2e679b251492ace69d2f6a0338e225b00" },
    model_sweep: [
      { provider: "kilo-code", model: "a", classification: classifications.pass },
      { provider: "pollinations", model: "b", classification: classifications.pass },
    ],
    checks: [
      { name: "docker-health", required: true, status: "passed" },
      { name: "model-sweep-evidence", required: true, status: "passed" },
      { name: "api-evidence", required: true, status: "passed" },
      { name: "route-evidence", required: true, status: "passed" },
      { name: "harness", required: true, status: "failed", detail: 'page.waitForResponse: Timeout 70000ms exceeded while waiting for event "response" at testPlayground' },
    ],
  };
  const policy = evaluatePolicy(report);
  assert.equal(policy.verdict, "inconclusive");
  assert.equal(policy.release_blocking, false);
  assert.equal(policy.override_eligible, false);
  assert.match(policy.reasons.join(" "), /did not complete/);
  assert.match(policy.reasons.join(" "), /Timeout 70000ms/);
});

test("an incomplete run stays inconclusive even with a regression in partial evidence", () => {
  // The run produced no verdict: partial evidence of a product failure
  // stays in the report for a human to read, but it cannot promote an
  // incomplete run to a blocking product failure.
  const policy = evaluatePolicy({
    schema, mode: "live",
    execution: { started: true, completed: false, commit: "abc" },
    model_sweep: [{ provider: "kilo-code", model: "a", classification: classifications.productRegression }],
    checks: [{ name: "docker-health", required: true, status: "passed" }],
  });
  assert.equal(policy.verdict, "inconclusive");
  assert.equal(policy.release_blocking, false);
});

test("a malformed incomplete report still fails closed", () => {
  const noSchema = evaluatePolicy({ mode: "live", execution: { started: true, completed: false }, checks: [] });
  assert.equal(noSchema.verdict, "fail");
  assert.equal(noSchema.release_blocking, true);
  assert.match(noSchema.reasons.join(" "), /schema/);
  const badStatus = evaluatePolicy({
    schema, mode: "live",
    execution: { started: true, completed: false, commit: "abc" },
    model_sweep: [],
    checks: [{ name: "x", required: true, status: "skipped" }],
  });
  assert.equal(badStatus.verdict, "fail");
  assert.equal(badStatus.release_blocking, true);
  assert.match(badStatus.reasons.join(" "), /invalid status/);
});

test("a completed run with a real product failure still fails blocking", () => {
  const checks = requiredChecks.live.map((name) => ({ name, required: true, status: "passed" }));
  const policy = evaluatePolicy({
    schema, mode: "live",
    execution: { started: true, completed: true, commit: "abc" },
    model_sweep: [
      { provider: "kilo-code", model: "a", classification: classifications.productRegression },
      { provider: "pollinations", model: "b", classification: classifications.pass },
    ],
    checks,
  });
  assert.equal(policy.verdict, "fail");
  assert.equal(policy.release_blocking, true);
  assert.match(policy.reasons.join(" "), /live model regression/);
});

test("claude lanes record how they ended", () => {
  // Runs 48438462753 and 48449165060: lanes ended with nothing but
  // "command exited with 143" and no gateway error quoted, beside lanes
  // quoting the gateway 400 — the report could not tell a harness kill
  // from a gateway refusal.
  const timeout = classifyClaudeLaneEnd({ timedOut: true, code: 143, signal: null, stderr: "", stdout: "", text: "", timeoutMs: 120_000 });
  assert.equal(timeout.termination, "harness_timeout");
  assert.equal(timeout.exit_code, 143);
  assert.equal(timeout.signal, null);
  assert.equal(timeout.timeout_ms, 120_000);
  assert.equal(timeout.gateway_error, null);
  // The same exit code without the harness timer firing is a kill by
  // something else, not the harness timeout.
  const killed = classifyClaudeLaneEnd({ timedOut: false, code: 143, signal: null, stderr: "", stdout: "" });
  assert.equal(killed.termination, "terminated_by_signal");
  assert.equal(killed.timeout_ms, null);
  // The recorded timeout follows the lane timeout: a lane killed at the
  // current 420-second budget records 420 seconds, not the old 180.
  const slow = classifyClaudeLaneEnd({ timedOut: true, code: 143, signal: null, stderr: "", stdout: "", text: "", timeoutMs: 420_000 });
  assert.equal(slow.termination, "harness_timeout");
  assert.equal(slow.timeout_ms, 420_000);
  assert.equal(slow.gateway_error, null);
  const signalled = classifyClaudeLaneEnd({ timedOut: false, code: null, signal: "SIGTERM", stderr: "", stdout: "" });
  assert.equal(signalled.termination, "terminated_by_signal");
  // A gateway refusal quotes the gateway's error text.
  const refused = classifyClaudeLaneEnd({ timedOut: false, code: 1, signal: null, stderr: "API Error: 400 translation would lose choices.0.message.reasoning_details.0.data\n", stdout: "" });
  assert.equal(refused.termination, "gateway_error");
  assert.equal(refused.exit_code, 1);
  assert.equal(refused.gateway_error, "API Error: 400 translation would lose choices.0.message.reasoning_details.0.data");
  // The last gateway error wins when several are printed.
  assert.equal(lastGatewayErrorText("API Error: 400 first\nAPI Error: 429 second\n"), "API Error: 429 second");
  assert.equal(lastGatewayErrorText("no api error here"), "");
  // Success and empty output stay distinct from a failure.
  assert.equal(classifyClaudeLaneEnd({ code: 0, text: "hi" }).termination, "success");
  assert.equal(classifyClaudeLaneEnd({ code: 0, text: "" }).termination, "empty_output");
  assert.equal(classifyClaudeLaneEnd({ code: 2, stderr: "boom" }).termination, "command_failed");
});

test("claude lanes record how they ended in the report", async () => {
  const source = await readFile(new URL("./run.mjs", import.meta.url), "utf8");
  // commandWithInput records whether its own timer fired, so a 143 is
  // attributable to the harness timeout instead of only to an exit code.
  assert.match(source, /timedOut = true; child\.kill\(\)/);
  assert.match(source, /\{ code, signal, timedOut \}\)/);
  // Each lane records its ending beside the raw error excerpt.
  assert.match(source, /classifyClaudeLaneEnd\(\{ code: 0, signal: null, stderr, stdout, text, timeoutMs: claudeInvokeTimeoutMs \}\)/);
  assert.match(source, /classifyClaudeLaneEnd\(\{ timedOut: error\.timedOut === true, code: error\.code \?\? null, signal: error\.signal \?\? null, stderr: error\.stderr \|\| "", stdout: error\.stdout \|\| "", text: "", timeoutMs: claudeInvokeTimeoutMs \}\)/);
  assert.match(source, /termination: end\.termination, exit_code: end\.exit_code, signal: end\.signal, timeout_ms: end\.timeout_ms, gateway_error: end\.gateway_error/);
  // The invoke timeout is one named constant, so the recorded timeout is
  // the timeout that fired.
  assert.match(source, /const claudeInvokeTimeoutMs = 420_000;/);
  assert.equal(source.match(/claudeInvokeTimeoutMs/g).length, 4);
});

test("claude lanes fit the job budget on two tracks at the per-lane timeout", async () => {
  const source = await readFile(new URL("./run.mjs", import.meta.url), "utf8");
  const workflow = await readFile(new URL("../../.github/workflows/live-acceptance.yml", import.meta.url), "utf8");
  // The dispatch job gets 5 minutes; the live job gets the rest. The lane
  // budget is judged against the live job, not the smaller number.
  const jobMinutes = Math.max(...[...workflow.matchAll(/timeout-minutes: (\d+)/g)].map((match) => Number(match[1])));
  assert.equal(jobMinutes, 60);
  const value = Number(source.match(/const claudeInvokeTimeoutMs = ([\d_]+);/)[1].replaceAll("_", ""));
  assert.equal(value, 420_000);
  // Battle tests 3 and 4 lost lanes to 120- and 180-second kills while the
  // gateway was healthy, so the budget must clear three sequential
  // 120-second gateway calls plus CLI startup — and nine sequential lanes
  // at that budget (63 minutes) would not fit the live-job budget, which
  // is why the lanes run in two tracks: the four-turn session chain,
  // which must stay sequential, concurrent with the independent lanes.
  assert.ok(value > 3 * gatewayProviderTimeoutSeconds(180_000) * 1000, "lane budget must clear three sequential gateway calls");
  assert.ok(9 * value > jobMinutes * 60 * 1000, "nine sequential lanes at the new budget would not fit the live-job budget");
  assert.match(source, /const chainPromise = /);
  assert.match(source, /const independentPromise = /);
  assert.match(source, /await Promise\.all\(\[chainPromise, independentPromise\]\)/);
  assert.match(source, /await Promise\.all\(lanes\.map\(/);
  // The worst case is the four-turn chain alone: four lanes at the budget.
  assert.equal(4 * value, 28 * 60 * 1000);
  assert.ok(4 * value < jobMinutes * 60 * 1000, "four-turn chain worst case must fit the live-job budget");
  // Independent lanes get their own config and workspace, so concurrent
  // CLI processes never share either.
  assert.match(source, /const laneDirs = async \(name\) => \{/);
  assert.match(source, /CLAUDE_CONFIG_DIR: dirs\.config/);
  // The four-turn prompts live in the outer scope, not inside the chain
  // closure: the capability check below the tracks reads `turns`, and a
  // run once died with `turns is not defined` after the refactor moved
  // the declaration inside the chain.
  assert.ok(source.indexOf("const turns = [") < source.indexOf("const chainPromise = "), "turns must be declared before the chain that closes over it");
});

test("the api-stage call timeout matches the gateway timeout", async () => {
  const source = await readFile(new URL("./run.mjs", import.meta.url), "utf8");
  // Battle test 4 lost route/api counts to a 90-second harness budget
  // aborting calls the gateway would still have answered, so the
  // API-stage timeout is one named constant equal to the gateway's own
  // 120-second data-plane timeout, used at every API-stage call site.
  assert.match(source, /const apiStageTimeoutMs = 120_000;/);
  assert.equal(source.match(/timeout: apiStageTimeoutMs/g).length, 3);
  assert.ok(!source.includes("timeout: 90_000"), "no API-stage call keeps the old 90-second budget");
});

test("the playground wait clears the gateway timeout and retries once, briefly", async () => {
  const source = await readFile(new URL("./run.mjs", import.meta.url), "utf8");
  assert.match(source, /const playgroundResponseTimeoutMs = 180_000;/);
  assert.match(source, /const playgroundResponseRetryTimeoutMs = 60_000;/);
  // The first wait must outlast the gateway's own 120-second data-plane
  // timeout: battle test 3 lost five runs to a 70-second wait on slow
  // reasoning models the gateway would still have answered.
  assert.ok(180_000 > gatewayProviderTimeoutSeconds(180_000) * 1000);
  assert.match(source, /respond\(playgroundResponseTimeoutMs\)/);
  assert.match(source, /response = await respond\(playgroundResponseRetryTimeoutMs\);/);
  // The retry waits for the same in-flight response: Send is clicked
  // once per target, so a retried target cannot render a second
  // assistant turn and fail the turn count.
  assert.equal(source.match(/getByRole\("button", \{ name: \/\^Send\$\/ \}\)/g).length, 1);
});

test("a playground failure is isolated and the run still produces a verdict", async () => {
  const source = await readFile(new URL("./run.mjs", import.meta.url), "utf8");
  // One target records its failure and the loop continues to the next
  // target instead of throwing out of the stage.
  assert.match(source, /report\.playground\.push\(\{ target, status: "failed", http_status: 0/);
  assert.match(source, /check\(`playground:\$\{target\}`, "inconclusive", `playground harness error:/);
  // The stage call is wrapped so a failure outside any one target cannot
  // kill the run either, and the stage still records its evidence once.
  assert.match(source, /try \{\n\s+await testPlayground\(identity, healthy, plans\);/);
  assert.match(source, /if \(!report\.checks\.some\(\(item\) => item\.name === "playground-evidence"\)\) \{\n\s+check\("playground-evidence", "inconclusive", `playground harness error:/);
  // The run still reaches Claude and restart after the playground stage.
  const playgroundAt = source.indexOf("await testPlayground(identity, healthy, plans);");
  const claudeAt = source.indexOf("await testClaude(identity, healthy, plans);");
  const restartAt = source.indexOf("await restartAndCheck(identity, healthy, plans);");
  assert.ok(playgroundAt > 0 && playgroundAt < claudeAt && claudeAt < restartAt);
  // And a completed run whose only missing evidence is the playground
  // still produces a verdict — inconclusive, never fail+blocking.
  const checks = requiredChecks.live.map((name) => ({ name, required: true, status: "passed" }));
  checks.find((item) => item.name === "playground-evidence").status = "inconclusive";
  checks.push({ name: "playground:kilo-code/a", required: true, status: "inconclusive", detail: "playground harness error: TimeoutError" });
  const policy = evaluatePolicy({
    schema, mode: "live",
    execution: { started: true, completed: true, commit: "abc" },
    model_sweep: [
      { provider: "kilo-code", model: "a", classification: classifications.pass },
      { provider: "pollinations", model: "b", classification: classifications.pass },
    ],
    checks,
  });
  assert.equal(policy.verdict, "inconclusive");
  assert.equal(policy.release_blocking, false);
});

test("the runner still exits non-zero on an incomplete run", async () => {
  const source = await readFile(new URL("./run.mjs", import.meta.url), "utf8");
  assert.match(source, /if \(report\.policy\.release_blocking \|\| !report\.execution\.completed\) process\.exitCode = 1;/);
  assert.match(source, /process\.exitCode = policy\.release_blocking \|\| input\?\.execution\?\.completed !== true \? 1 : 0;/);
});

test("malformed reports fail closed", () => {
  const result = evaluatePolicy({ mode: "unknown", execution: { started: true, completed: true }, checks: [{ name: "x", required: true, status: "skipped" }] });
  assert.equal(result.release_blocking, true);
  assert.match(result.reasons.join(" "), /schema|mode|status/);
});
