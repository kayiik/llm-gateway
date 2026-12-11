package providers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"time"

	core "github.com/kayiik/llmgw-core"
	"github.com/kayiik/llmgw-core/anonymous"
	coreproviders "github.com/kayiik/llmgw-core/providers"
)

// The anonymous-provider automation runs on llmgw-core's anonymous
// orchestrator (see internal/api/anonymous_provider_automation.go), which
// reads catalogs and sends probes through the Catalog and Invoker here.

// usesApplicationAnonymousAdapter reports the profiles probed through their
// instance's own provider: core's keyless client posts to /chat/completions,
// which OpenCode Zen and Pollinations do not serve as the gateway does.
func usesApplicationAnonymousAdapter(registryID string) bool {
	return registryID == "opencode_zen" || registryID == "pollinations"
}

// AnonymousCatalog is the Catalog of llmgw-core's anonymous orchestrator on
// the gateway's catalog path. It refreshes the instance's catalog, so a check
// reports the models the instance's transport admits now. A fetch that fails
// transiently is repeated after the Runtime's retry delays: a check claims
// its provider for a day before it fetches, so one transient refusal — a
// throttled or briefly unavailable catalog endpoint — would otherwise end
// the check with no catalog stored and the provider unpublished until the
// next claim, even when the upstream catalog is healthy moments later. The
// waits are short against the check's probe budget and bounded, so a
// genuinely down provider still fails its check promptly; a refusal
// retrying cannot fix is never repeated.
func (rt *Runtime) AnonymousCatalog() anonymous.Catalog {
	return anonymous.CatalogFunc(func(ctx context.Context, caller core.Caller, instance string) ([]core.ModelInfo, error) {
		attempts := len(rt.anonymousCatalogRetryDelays) + 1
		for attempt := 1; ; attempt++ {
			rows, _, err := rt.RefreshCatalogForPrincipalWithError(instance, caller)
			if err == nil {
				models := make([]core.ModelInfo, 0, len(rows))
				for _, row := range rows {
					models = append(models, core.ModelInfo{
						ID: row.ID, Object: "model", OwnedBy: row.Vendor, Description: row.Label,
					})
				}
				return models, nil
			}
			code, detail, status := CatalogFailure(err)
			// The check's recorded result keeps only a generic failure
			// code, so the log is where why the catalog did not sync —
			// and that it was retried — stays visible.
			log.Printf("anonymous provider automation: catalog sync of %s attempt %d/%d failed: %s (HTTP %d): %s",
				instance, attempt, attempts, code, status, detail)
			if attempt >= attempts || !retryableCatalogFailure(code, status) {
				// A CatalogError does not classify itself, so its status
				// reaches the orchestrator in an operation error.
				return nil, core.NewProviderOperationError("provider catalog", status, "", err)
			}
			if err := waitForRetry(ctx, rt.anonymousCatalogRetryDelays[attempt-1]); err != nil {
				return nil, core.NewProviderOperationError("provider catalog", status, "", err)
			}
		}
	})
}

// retryableCatalogFailure reports a catalog failure a repeated fetch can
// plausibly outlive: the request never reached the upstream or its answer
// could not be read, the upstream throttled or failed the request, or its
// answer was not the catalog document it serves when healthy. Configuration,
// authentication and state-change failures end the check at once.
func retryableCatalogFailure(code string, status int) bool {
	switch code {
	case "catalog_transport_error", "catalog_invalid_json", "catalog_invalid_shape":
		return true
	case "catalog_http_error":
		return status == http.StatusTooManyRequests || status >= 500
	}
	return false
}

// AnonymousInvoker is the anonymous orchestrator's Invoker for profiles. It
// sends each probe on the path the gateway has always probed the profile on:
// OpenCode Zen and Pollinations through the instance's own provider, whose
// transport serves their bespoke APIs, and every other profile with
// llmgw-core's keyless OpenAI-compatible client at the profile's base URL.
func (rt *Runtime) AnonymousInvoker(profiles []AnonymousProviderProfile) anonymous.Invoker {
	probes := make(map[string]anonymousProbe, len(profiles))
	for _, profile := range profiles {
		probes[profile.ProviderID] = keylessProbe(profile.BaseURL)
		if usesApplicationAnonymousAdapter(profile.RegistryID) {
			probes[profile.ProviderID] = rt.applicationProbe
		}
	}
	return anonymous.InvokerFunc(func(ctx context.Context, caller core.Caller, instance string, request core.Request) (core.Response, error) {
		probe, ok := probes[instance]
		if !ok {
			return core.Response{}, fmt.Errorf("provider %q has no anonymous profile", instance)
		}
		// The orchestrator encodes the connector's payload with the model and
		// streaming off. Both paths were handed the payload alone, and both
		// complete without streaming, so each gets the payload it always got.
		var payload map[string]any
		if err := json.Unmarshal(request.Body, &payload); err != nil {
			return core.Response{}, fmt.Errorf("decode the probe: %w", err)
		}
		delete(payload, "model")
		delete(payload, "stream")
		answer, err := probe(ctx, caller, instance, request.Model, payload)
		if err != nil {
			return core.Response{}, probeError(err)
		}
		body, err := json.Marshal(answer)
		if err != nil {
			return core.Response{}, fmt.Errorf("encode the probe's answer: %w", err)
		}
		return core.Response{Body: body, ContentType: core.ContentTypeJSON}, nil
	})
}

// anonymousProbe completes one probe of model on instance for caller.
type anonymousProbe func(ctx context.Context, caller core.Caller, instance, model string, payload map[string]any) (map[string]any, error)

// anonymousProbeTimeout bounds one anonymous-provider verify probe. The
// gateway's data-plane timeout is 120 seconds, and slow reasoning models
// need most of it: Kilo's nano reasoning model takes ~70 seconds to answer
// a trivial probe, so the 30-second client the keyless probe used to get
// timed it out and unpublished a working model (battle test 3, F-1). A
// probe that hangs still fails, just after this budget instead of 30
// seconds; the automation probes models sequentially, so this budget also
// bounds the automation's total run (see the live-acceptance wait).
const anonymousProbeTimeout = 120 * time.Second

// keylessProbe probes with llmgw-core's keyless OpenAI-compatible client,
// which posts to baseURL's /chat/completions without a credential, a retry or
// a circuit. Core deprecates the client as the orchestrator's adapter, which
// it no longer is; it remains the probe of the profiles whose API it speaks.
func keylessProbe(baseURL string) anonymousProbe {
	//lint:ignore SA1019 still the keyless probe of the profiles whose API it speaks; internal/architecture confines this use to this file
	client := coreproviders.NewAnonymousOpenAICompatibleAdapter(baseURL, &http.Client{Timeout: anonymousProbeTimeout})
	return func(ctx context.Context, _ core.Caller, instance, model string, payload map[string]any) (map[string]any, error) {
		connection := core.ProviderConnection{
			ProviderID: instance, Kind: core.ProviderConnectionAnonymous, AuthKind: core.ProviderAuthAnonymous,
		}
		return client.Complete(ctx, connection, core.Target{Provider: instance, Model: model}, payload)
	}
}

// applicationProbe probes through the instance's own provider, so the probe
// takes the instance's request path, retries and circuit.
func (rt *Runtime) applicationProbe(
	ctx context.Context, caller core.Caller, instance, model string, payload map[string]any,
) (map[string]any, error) {
	provider, err := rt.GetProviderForPrincipal(instance, caller)
	if err != nil {
		return nil, core.NewProviderOperationError("provider initialization", 0, "", err)
	}
	messages := []Message{}
	for _, raw := range anySlice(payload["messages"]) {
		if message, ok := raw.(map[string]any); ok {
			messages = append(messages, message)
		}
	}
	kwargs := Kwargs{}
	for key, value := range payload {
		if key != "messages" {
			kwargs[key] = value
		}
	}
	response, err := CompleteProviderContext(ctx, provider, model, messages, kwargs)
	if err != nil {
		return nil, core.NewProviderOperationError(
			"provider completion", UpstreamStatus(err), InvocationRetryAfter(err), err,
		)
	}
	return response, nil
}

// probeError is err as the orchestrator is to read a failed probe: by the
// status and the Retry-After of the probe's operation error. The orchestrator
// reads a failure only through core.ClassifyError, and an operation error
// classifies without its Retry-After, which the automation reports. The
// orchestrator rounds the delay up to whole seconds, so an HTTP-date's is cut
// to whole seconds first and reads as the gateway read it.
func probeError(err error) error {
	var operation *core.ProviderOperationError
	if !errors.As(err, &operation) {
		return err
	}
	classification := operation.ProviderErrorClassification()
	classification.RetryAfter = retryAfterDelay(operation.Failure.RetryAfter, time.Now()).Truncate(time.Second)
	return &core.ProviderError{Message: operation.Error(), Classification: classification, Cause: err}
}

func anySlice(value any) []any {
	items, _ := value.([]any)
	return items
}
