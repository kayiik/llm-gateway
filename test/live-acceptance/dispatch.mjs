import { createHash } from "node:crypto";
import { appendFile, writeFile } from "node:fs/promises";
import { pathToFileURL } from "node:url";

function booleanInput(value, name) {
  if (value === "true") return true;
  if (value === "false" || value === "" || value === undefined) return false;
  throw new Error(`${name} must be a boolean`);
}

export function planLiveDispatch(env) {
  const commit = env.GITHUB_SHA ?? "";
  const runId = env.GITHUB_RUN_ID ?? "";
  const runAttempt = env.GITHUB_RUN_ATTEMPT ?? "";
  if (!/^[0-9a-f]{40}$/.test(commit)) throw new Error("a source commit SHA is required");
  if (!/^[1-9][0-9]*$/.test(runId) || !/^[1-9][0-9]*$/.test(runAttempt)) {
    throw new Error("a workflow run ID and attempt are required");
  }

  // Reusable workflows inherit their caller's context, including manual releases.
  const workflowRef = env.GITHUB_WORKFLOW_REF ?? "";
  const workflowPrefix = `${env.GITHUB_REPOSITORY}/.github/workflows/`;
  if (!env.GITHUB_REPOSITORY || !workflowRef.startsWith(workflowPrefix) || !workflowRef.includes("@")) {
    throw new Error("the caller workflow identity is required");
  }
  const directWorkflow = `${workflowPrefix}live-acceptance.yml@`;
  const manual = env.GITHUB_EVENT_NAME === "workflow_dispatch" &&
    workflowRef.startsWith(directWorkflow);
  const diagnosticReason = (env.LLMGW_DISPATCH_REASON ?? "").trim();
  if (manual && (diagnosticReason.length === 0 || diagnosticReason.length > 500)) {
    throw new Error("manual live runs require a diagnostic reason of 1–500 characters (no secrets)");
  }

  const configuration = {
    commit,
    candidate_image: env.LLMGW_DISPATCH_IMAGE ?? "",
    enforce: booleanInput(env.LLMGW_DISPATCH_ENFORCE, "enforce"),
    allow_inconclusive: booleanInput(env.LLMGW_DISPATCH_ALLOW_INCONCLUSIVE, "allow_inconclusive"),
    override_reason: env.LLMGW_DISPATCH_OVERRIDE_REASON ?? "",
    override_issue: env.LLMGW_DISPATCH_OVERRIDE_ISSUE ?? "",
  };
  // Hash exact inputs: Actions treats raw concurrency group strings as case-insensitive.
  const fingerprint = createHash("sha256").update(JSON.stringify(configuration)).digest("hex");
  const group = manual ? `live-manual-${fingerprint}` : `live-isolated-${runId}-${runAttempt}-${fingerprint}`;
  return {
    schema: "llmgw-live-dispatch/v1",
    group,
    manual,
    configuration,
    configuration_sha256: fingerprint,
    diagnostic_reason: diagnosticReason,
    event: env.GITHUB_EVENT_NAME ?? "",
    workflow_ref: workflowRef,
    run_id: runId,
    run_attempt: runAttempt,
  };
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  const plan = planLiveDispatch(process.env);
  if (process.argv[2] === "plan") {
    if (!process.env.GITHUB_OUTPUT) throw new Error("GITHUB_OUTPUT is required");
    await appendFile(process.env.GITHUB_OUTPUT, `group=${plan.group}\nmanual=${plan.manual}\n`);
  } else if (process.argv[2] === "record") {
    await writeFile(new URL("./dispatch.json", import.meta.url), `${JSON.stringify(plan, null, 2)}\n`);
  } else {
    throw new Error("usage: dispatch.mjs plan|record");
  }
}
