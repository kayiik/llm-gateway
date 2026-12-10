package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kayiik/llmgw-core/anonymous"

	"llmgw/internal/config"
	"llmgw/internal/iam"
	"llmgw/internal/providers"
)

func setupAnonymousAutomationAPITest(t *testing.T) {
	t.Helper()
	t.Setenv("LLMGW_STATE_DIR", t.TempDir())
	t.Setenv("LLMGW_CONFIG", config.StateDir()+"/config.yaml")
	iam.ResetForTests()
	t.Cleanup(iam.ResetForTests)
	if _, err := iam.Initialize(); err != nil {
		t.Fatal(err)
	}
	old := *config.Get()
	t.Cleanup(func() { config.Update(func(s *config.Settings) { *s = old }); providers.ResetProviders() })
	config.Update(func(s *config.Settings) {
		s.APIKey = "admin"
		s.Providers = map[string]*config.ProviderConfig{}
		s.Endpoints = map[string]*config.EndpointConfig{}
		s.Policies = config.BackendPolicies{Defaults: config.ProviderPolicy{}, Overrides: map[string]config.ProviderPolicy{}, OverrideFields: map[string]map[string]any{}}
	})
	providers.ResetProviders()
}

// runAnonymousAutomation runs the automation once over profiles, as each of
// its scheduled runs does, and returns the result items it reports.
func runAnonymousAutomation(t *testing.T, profiles []providers.AnonymousProviderProfile) []map[string]any {
	t.Helper()
	orchestrator, err := newAnonymousOrchestrator(providers.Current(), profiles)
	if err != nil {
		t.Fatal(err)
	}
	items := []map[string]any{}
	for _, result := range orchestrator.RunOnce(context.Background()) {
		items = append(items, anonymousResultItem(result))
	}
	return items
}

func TestAnonymousProviderAutomationSettingPrecedence(t *testing.T) {
	setupAnonymousAutomationAPITest(t)
	t.Setenv(anonymousProviderAutomationEnv, "true")
	state, err := anonymousProviderAutomationState()
	if err != nil || !state.Effective || state.EffectiveSource != "environment" {
		t.Fatalf("environment state=%+v err=%v", state, err)
	}
	if err := iam.SetAnonymousProviderAutomationOverride("off"); err != nil {
		t.Fatal(err)
	}
	state, err = anonymousProviderAutomationState()
	if err != nil || state.Effective || state.EffectiveSource != "console_override" {
		t.Fatalf("override state=%+v err=%v", state, err)
	}
	if err := iam.SetAnonymousProviderAutomationOverride("inherit"); err != nil {
		t.Fatal(err)
	}
	t.Setenv(anonymousProviderAutomationEnv, "invalid")
	state, err = anonymousProviderAutomationState()
	if err != nil || state.Effective || state.EnvironmentValid {
		t.Fatalf("invalid environment state=%+v err=%v", state, err)
	}
}

func TestAnonymousProviderAutomationAdminAPI(t *testing.T) {
	setupAnonymousAutomationAPITest(t)
	server := NewServer(Runtime{})
	request := httptest.NewRequest(http.MethodPost, "/admin/api/settings/anonymous-provider-automation", jsonBody(map[string]any{"override": "on"}))
	request.Header.Set("Authorization", "Bearer admin")
	response := httptest.NewRecorder()
	server.ServeHTTP(response, request)
	if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("status=%d headers=%v body=%s", response.Code, response.Header(), response.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil || payload["effective"] != true || payload["reconcile_requested"] != true {
		t.Fatalf("payload=%+v err=%v", payload, err)
	}

	request = httptest.NewRequest(http.MethodPost, "/admin/api/settings/anonymous-provider-automation", jsonBody(map[string]any{"override": "invalid"}))
	request.Header.Set("Authorization", "Bearer admin")
	response = httptest.NewRecorder()
	server.ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("invalid status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestEnsureAnonymousProviderDoesNotOverwriteOrEnable(t *testing.T) {
	setupAnonymousAutomationAPITest(t)
	profile := providers.AnonymousProviderProfile{
		RegistryID: "llm7", ProviderID: "llm7", RuntimeType: "openai_compatible", BaseURL: "https://api.llm7.io/v1",
	}
	if id, status := ensureAnonymousProvider(providers.Current(), profile); id != "llm7" || status != "managed" {
		t.Fatalf("first ensure id=%q status=%q", id, status)
	}
	config.Update(func(s *config.Settings) { s.Providers["llm7"].Disabled = true })
	if _, status := ensureAnonymousProvider(providers.Current(), profile); status != "disabled" {
		t.Fatalf("disabled status=%q", status)
	}
	if !config.Get().Providers["llm7"].Disabled {
		t.Fatal("automation re-enabled a disabled provider")
	}
	config.Update(func(s *config.Settings) {
		s.Providers["collision"] = &config.ProviderConfig{Type: "openai_compatible", BaseURL: "https://custom.example/v1"}
	})
	profile.ProviderID = "collision"
	if _, status := ensureAnonymousProvider(providers.Current(), profile); status != "collision" {
		t.Fatalf("collision status=%q", status)
	}
	if config.Get().Providers["collision"].BaseURL != "https://custom.example/v1" {
		t.Fatal("automation overwrote a colliding provider")
	}
	config.Update(func(s *config.Settings) {
		s.Providers["runtime-mismatch"] = &config.ProviderConfig{
			Type: "anthropic", RegistryID: "llm7", BaseURL: profile.BaseURL,
		}
	})
	profile.ProviderID = "runtime-mismatch"
	if _, status := ensureAnonymousProvider(providers.Current(), profile); status != "collision" {
		t.Fatalf("runtime mismatch status=%q", status)
	}
}

func TestEnsureAnonymousProviderRejectsEndpointNameCollision(t *testing.T) {
	setupAnonymousAutomationAPITest(t)
	config.Update(func(settings *config.Settings) {
		settings.Endpoints = map[string]*config.EndpointConfig{
			"LLM7": {Failover: []config.EndpointMember{{Provider: "echo", Model: "echo-default"}}},
		}
	})
	profile := providers.AnonymousProviderProfile{
		RegistryID: "llm7", ProviderID: "llm7", RuntimeType: "openai_compatible", BaseURL: "https://api.llm7.io/v1",
	}
	if _, status := ensureAnonymousProvider(providers.Current(), profile); status != "collision" {
		t.Fatalf("status=%q", status)
	}
	if _, exists := config.Provider("llm7"); exists {
		t.Fatal("automation created a provider colliding with an endpoint")
	}
}

func TestEnsureAnonymousProviderRefusesRetainedPersonalConnection(t *testing.T) {
	setupAnonymousAutomationAPITest(t)
	config.Update(func(s *config.Settings) {
		s.CredentialEncryptionKey = base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{0x42}, 32))
	})
	human, err := iam.CreatePrincipal("human", "fixture:retained", "", "Retained")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := iam.PutProviderConnection(iam.ProviderConnectionCreate{
		PrincipalID: human.ID, ProviderID: "llm7", Kind: "api_key", Secret: "retained-secret", MakeDefault: true,
	}); err != nil {
		t.Fatal(err)
	}
	profile := providers.AnonymousProviderProfile{RegistryID: "llm7", ProviderID: "llm7", RuntimeType: "openai_compatible", BaseURL: "https://api.llm7.io/v1"}
	if _, status := ensureAnonymousProvider(providers.Current(), profile); status != "credential_collision" {
		t.Fatalf("status=%q", status)
	}
	if _, exists := config.Provider("llm7"); exists {
		t.Fatal("automation recreated a provider ID with a retained credential")
	}
}

func TestDeleteProviderClearsAutomationOwnership(t *testing.T) {
	setupAnonymousAutomationAPITest(t)
	profile := providers.AnonymousProviderProfiles()[0]
	config.Update(func(s *config.Settings) {
		s.Providers[profile.ProviderID] = &config.ProviderConfig{
			Type: profile.RuntimeType, RegistryID: profile.RegistryID, BaseURL: profile.BaseURL,
		}
	})
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	if err := iam.MarkAnonymousProviderManaged(profile.ProviderID); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodDelete, "/admin/api/providers/"+profile.ProviderID, nil)
	request.SetPathValue("id", profile.ProviderID)
	request.Header.Set("Authorization", "Bearer admin")
	response := httptest.NewRecorder()
	handleDeleteProvider(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	managed, err := iam.AnonymousProviderManaged(profile.ProviderID)
	if err != nil || managed {
		t.Fatalf("managed=%v err=%v", managed, err)
	}
}

func TestDeleteProviderSaveFailurePreservesSystemCredential(t *testing.T) {
	setupAnonymousAutomationAPITest(t)
	t.Setenv("LLMGW_CONFIG", filepath.Join(t.TempDir(), "missing", "config.yaml"))
	config.Update(func(settings *config.Settings) {
		settings.CredentialEncryptionKey = base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{0x42}, 32))
		settings.Providers["fixture"] = &config.ProviderConfig{Type: "openai_compatible"}
	})
	if stored, err := iam.PutSystemProviderConnection("fixture", "api_key", "fixture-secret"); err != nil || !stored {
		t.Fatalf("store credential: stored=%v err=%v", stored, err)
	}
	request := httptest.NewRequest(http.MethodDelete, "/admin/api/providers/fixture", nil)
	request.SetPathValue("id", "fixture")
	request.Header.Set("Authorization", "Bearer admin")
	response := httptest.NewRecorder()
	handleDeleteProvider(response, request)
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	if config.Get().Providers["fixture"] == nil {
		t.Fatal("failed save removed provider from memory")
	}
	secret, _, ok, err := iam.SystemProviderConnectionSecret("fixture")
	if err != nil || !ok || secret != "fixture-secret" {
		t.Fatalf("credential changed: ok=%v secret=%q err=%v", ok, secret, err)
	}
}

func TestDeleteProviderRejectsEndpointReference(t *testing.T) {
	setupAnonymousAutomationAPITest(t)
	config.Update(func(settings *config.Settings) {
		settings.Providers["fixture"] = &config.ProviderConfig{Type: "echo"}
		settings.Endpoints = map[string]*config.EndpointConfig{
			"route": {Failover: []config.EndpointMember{{Provider: "fixture", Model: "echo-default"}}},
		}
	})
	request := httptest.NewRequest(http.MethodDelete, "/admin/api/providers/fixture", nil)
	request.SetPathValue("id", "fixture")
	request.Header.Set("Authorization", "Bearer admin")
	response := httptest.NewRecorder()
	handleDeleteProvider(response, request)
	if response.Code != http.StatusConflict || config.Get().Providers["fixture"] == nil {
		t.Fatalf("status=%d providers=%+v body=%s", response.Code, config.Get().Providers, response.Body.String())
	}
}

func TestDisabledAutomationDoesNotChangeProviders(t *testing.T) {
	setupAnonymousAutomationAPITest(t)
	config.Update(func(s *config.Settings) {
		s.Providers["keep"] = &config.ProviderConfig{Type: "echo"}
	})
	if err := iam.SetAnonymousProviderAutomationOverride("off"); err != nil {
		t.Fatal(err)
	}
	if results := runAnonymousAutomation(t, providers.AnonymousProviderProfiles()); len(results) != 0 {
		t.Fatalf("results=%+v", results)
	}
	if config.Get().Providers["keep"] == nil || len(config.Get().Providers) != 1 {
		t.Fatalf("providers=%+v", config.Get().Providers)
	}
}

func TestAnonymousProviderAutomationRunsOncePerDay(t *testing.T) {
	setupAnonymousAutomationAPITest(t)
	t.Setenv(anonymousProviderAutomationEnv, "true")
	var catalogs, completions atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/models":
			catalogs.Add(1)
			_, _ = w.Write([]byte(`{"data":[{"id":"codestral-latest","tier":"turbo","usage_based_only":false,"model_type":"chat","schema_endpoints":["openai"]}]}`))
		case "/chat/completions":
			completions.Add(1)
			var request map[string]any
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Fatal(err)
			}
			if request["max_tokens"] != float64(16) {
				t.Fatalf("shared orchestrator probe request=%+v", request)
			}
			_, _ = w.Write([]byte(`{"id":"chat_1","model":"codestral-latest","choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	profiles := []providers.AnonymousProviderProfile{{
		RegistryID: "llm7", ProviderID: "daily-fixture",
		RuntimeType: "openai_compatible", BaseURL: upstream.URL,
	}}
	results := runAnonymousAutomation(t, profiles)
	if len(results) != 1 || results[0]["success"] != true || catalogs.Load() != 1 || completions.Load() != 1 {
		t.Fatalf("results=%+v catalogs=%d completions=%d", results, catalogs.Load(), completions.Load())
	}
	configured, found := config.Provider("daily-fixture")
	if !found || configured.RegistryID != "llm7" {
		t.Fatalf("configured=%+v found=%v", configured, found)
	}
	checks, err := iam.LastProviderChecks("")
	if err != nil || len(checks["daily-fixture"]) != 2 {
		t.Fatalf("checks=%+v err=%v", checks, err)
	}
	results = runAnonymousAutomation(t, profiles)
	if len(results) != 0 || catalogs.Load() != 1 || completions.Load() != 1 {
		t.Fatalf("daily claim repeated work: results=%+v catalogs=%d completions=%d", results, catalogs.Load(), completions.Load())
	}
}

func TestAnonymousProviderAutomationPreservesSharedFailureEvidence(t *testing.T) {
	setupAnonymousAutomationAPITest(t)
	t.Setenv(anonymousProviderAutomationEnv, "true")
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"codestral-latest","tier":"turbo","usage_based_only":false,"model_type":"chat","schema_endpoints":["openai"]}]}`))
		case "/chat/completions":
			w.Header().Set("Retry-After", "17")
			http.Error(w, "limited", http.StatusTooManyRequests)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	profile := providers.AnonymousProviderProfile{
		RegistryID: "llm7", ProviderID: "shared-failure-fixture",
		RuntimeType: "openai_compatible", BaseURL: upstream.URL,
	}
	results := runAnonymousAutomation(t, []providers.AnonymousProviderProfile{profile})
	if len(results) != 1 {
		t.Fatalf("results=%+v", results)
	}
	result := results[0]
	if result["status"] != "failed" || result["success"] != false ||
		result["authentication_state"] != "accepted" || result["catalog_evidence"] != "discovered" ||
		result["completion_evidence"] != "failed" || result["failure_code"] != "verification_failed" ||
		result["retryable"] != true || result["retry_after"] != "17" {
		t.Fatalf("result=%+v", result)
	}
	checks, err := iam.LastProviderChecks("")
	providerChecks := checks[profile.ProviderID]
	if err != nil || len(providerChecks) != 2 {
		t.Fatalf("checks=%+v err=%v", checks[profile.ProviderID], err)
	}
	for _, check := range providerChecks {
		if check.Operation == iam.CheckVerify && check.Success {
			t.Fatalf("verification check=%+v", check)
		}
	}
}

// The port of the gateway orchestrator's registration test: the orchestrator
// vets profiles against the effective registry, so only reviewed anonymous
// profiles enter it.
func TestAnonymousOrchestratorAdmitsOnlyReviewedProfiles(t *testing.T) {
	if _, err := newAnonymousOrchestrator(providers.Current(), providers.AnonymousProviderProfiles()); err != nil {
		t.Fatalf("reviewed profiles: %v", err)
	}
	for _, profile := range []providers.AnonymousProviderProfile{
		{RegistryID: "openai_codex", ProviderID: "codex", RuntimeType: "openai_compatible"},
		{RegistryID: "custom_openai", ProviderID: "custom", RuntimeType: "openai_compatible"},
	} {
		if _, err := newAnonymousOrchestrator(providers.Current(), []providers.AnonymousProviderProfile{profile}); err == nil {
			t.Fatalf("profile %q entered anonymous orchestration", profile.RegistryID)
		}
	}
}

// The ports of the probe selector's tests: every model the catalog lists is
// probed once, and each is published on its own answer alone.
func TestAnonymousProviderAutomationProbesEveryDiscoveredModel(t *testing.T) {
	setupAnonymousAutomationAPITest(t)
	t.Setenv(anonymousProviderAutomationEnv, "true")
	var mu sync.Mutex
	probed := []string{}
	row := func(id string) string {
		return `{"id":"` + id + `","tier":"turbo","usage_based_only":false,"model_type":"chat","schema_endpoints":["openai"]}`
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/models":
			_, _ = w.Write([]byte(`{"data":[` + row("working") + `,` + row("broken") + `,` + row("working") + `]}`))
		case "/chat/completions":
			var request map[string]any
			_ = json.NewDecoder(r.Body).Decode(&request)
			model, _ := request["model"].(string)
			mu.Lock()
			probed = append(probed, model)
			mu.Unlock()
			if model == "broken" {
				http.Error(w, "unsupported", http.StatusBadRequest)
				return
			}
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	profile := providers.AnonymousProviderProfile{
		RegistryID: "llm7", ProviderID: "every-model-fixture", RuntimeType: "openai_compatible", BaseURL: upstream.URL,
	}
	results := runAnonymousAutomation(t, []providers.AnonymousProviderProfile{profile})
	mu.Lock()
	defer mu.Unlock()
	if len(results) != 1 || len(probed) != 2 || probed[0] != "working" || probed[1] != "broken" {
		t.Fatalf("results=%+v probed=%v", results, probed)
	}
	result := results[0]
	targets, _ := result["targets"].([]map[string]string)
	if result["success"] != true || result["status"] != "passed" || result["failure_code"] != "" ||
		result["probed"] != 2 || result["verified"] != 1 || result["failed"] != 1 || result["published"] != 1 ||
		result["completion_evidence"] != "failed" || len(targets) != 1 || targets[0]["model"] != "working" {
		t.Fatalf("result=%+v", result)
	}
	evidence, err := iam.ProviderModelEvidenceFor(profile.ProviderID, "")
	if err != nil || evidence["working"].State != "verified" || evidence["broken"].State != "failed" {
		t.Fatalf("evidence=%+v err=%v", evidence, err)
	}
}

// The orchestrator has no second enrollment check, so the claim reads the
// provider again and declines one that changed since its enrollment. The
// declined claim still consumes the day.
func TestAnonymousAutomationDeclinesTheClaimOfAChangedProvider(t *testing.T) {
	setupAnonymousAutomationAPITest(t)
	profile := providers.AnonymousProviderProfile{
		RegistryID: "llm7", ProviderID: "claim-fixture", RuntimeType: "openai_compatible", BaseURL: "https://fixture.invalid/v1",
	}
	automation := newAnonymousAutomation(providers.Current(), []providers.AnonymousProviderProfile{profile})
	ctx, now := context.Background(), time.Now()
	if _, status := automation.Enroll(ctx, profile); status != anonymous.StatusManaged {
		t.Fatalf("status=%q", status)
	}
	setBaseURL := func(baseURL string) {
		config.Update(func(s *config.Settings) { s.Providers[profile.ProviderID].BaseURL = baseURL })
	}
	setBaseURL("https://changed.invalid/v1")
	if claimed, err := automation.Claim(ctx, profile.ProviderID, now, anonymousProviderAutomationInterval); claimed || err != nil {
		t.Fatalf("a changed provider was claimed: claimed=%v err=%v", claimed, err)
	}
	setBaseURL(profile.BaseURL)
	if claimed, err := automation.Claim(ctx, profile.ProviderID, now, anonymousProviderAutomationInterval); claimed || err != nil {
		t.Fatalf("the declined claim left the day: claimed=%v err=%v", claimed, err)
	}
	next := now.Add(anonymousProviderAutomationInterval)
	if claimed, err := automation.Claim(ctx, profile.ProviderID, next, anonymousProviderAutomationInterval); !claimed || err != nil {
		t.Fatalf("the next day's claim: claimed=%v err=%v", claimed, err)
	}
}

func TestAnonymousVerificationClassifiesPermanentAuthFailureWithoutRetry(t *testing.T) {
	setupAnonymousAutomationAPITest(t)
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			http.NotFound(w, r)
			return
		}
		calls.Add(1)
		http.Error(w, "denied", http.StatusUnauthorized)
	}))
	defer upstream.Close()
	config.Update(func(s *config.Settings) {
		s.Providers["auth-fixture"] = &config.ProviderConfig{
			Type: "openai_compatible", RegistryID: "llm7", BaseURL: upstream.URL,
		}
		s.Policies.Defaults.RetryMaxAttempts = 3
	})
	providers.ResetProviders()
	t.Cleanup(providers.ResetProviders)

	result := runProviderVerifyContext(context.Background(), "auth-fixture", "fixture-model", nil)
	if result["success"] != false || result["failure_code"] != "authentication_rejected" ||
		result["authentication_state"] != "rejected" || result["completion_evidence"] != "failed" ||
		result["retryable"] != false || result["upstream_status"] != http.StatusUnauthorized || calls.Load() != 1 {
		t.Fatalf("result=%+v calls=%d", result, calls.Load())
	}
}

func TestAnonymousVerificationPreservesRetryAfterClassification(t *testing.T) {
	setupAnonymousAutomationAPITest(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "17")
		http.Error(w, "slow down", http.StatusTooManyRequests)
	}))
	defer upstream.Close()
	config.Update(func(s *config.Settings) {
		s.Providers["throttle-fixture"] = &config.ProviderConfig{
			Type: "openai_compatible", RegistryID: "llm7", BaseURL: upstream.URL,
		}
		s.Policies.Defaults.RetryMaxAttempts = 1
	})
	providers.ResetProviders()
	t.Cleanup(providers.ResetProviders)

	result := runProviderVerifyContext(context.Background(), "throttle-fixture", "fixture-model", nil)
	if result["retryable"] != true || result["upstream_status"] != http.StatusTooManyRequests || result["retry_after"] != "17" {
		t.Fatalf("result=%+v", result)
	}
}

func TestAutoConnectFreeProvidersAPI(t *testing.T) {
	setupAnonymousAutomationAPITest(t)
	// This checks authentication and result enumeration, not the availability of
	// public anonymous providers. Keep their catalog/probe failures local.
	original := http.DefaultTransport
	transport := original.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(address)
		if err != nil || !net.ParseIP(host).IsLoopback() {
			return nil, fmt.Errorf("offline auto-connect fixture: external network disabled")
		}
		return (&net.Dialer{Timeout: time.Second}).DialContext(ctx, network, address)
	}
	http.DefaultTransport = transport
	t.Cleanup(func() { http.DefaultTransport = original; transport.CloseIdleConnections() })
	server := httptest.NewServer(NewServer(Runtime{}))
	defer server.Close()

	// Anonymous request rejected
	req, _ := http.NewRequest(http.MethodPost, server.URL+"/admin/api/providers/auto-connect-free", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 unauthorized, got %d", resp.StatusCode)
	}

	// Authed request runs and returns ok
	req, _ = http.NewRequest(http.MethodPost, server.URL+"/admin/api/providers/auto-connect-free", nil)
	req.Header.Set("Authorization", "Bearer admin")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 ok, got %d", resp.StatusCode)
	}

	var payload struct {
		OK      bool             `json:"ok"`
		Total   int              `json:"total"`
		Results []map[string]any `json:"results"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	if !payload.OK || payload.Total != 4 || len(payload.Results) != 4 {
		t.Fatalf("unexpected payload: %+v", payload)
	}
}

func jsonBody(value any) *bytes.Reader {
	raw, _ := json.Marshal(value)
	return bytes.NewReader(raw)
}

// A check interrupted mid-verify — the shutdown that killed the gateway
// while Kilo was being probed — must leave no failed record, consume no
// daily claim, and allow a re-probe after restart, while a check that
// completes with genuine failures keeps its claim and its evidence.
func TestInterruptedAnonymousCheckIsDiscardedAndReprobed(t *testing.T) {
	setupAnonymousAutomationAPITest(t)
	t.Setenv(anonymousProviderAutomationEnv, "true")
	var probes atomic.Int32
	probeStarted := make(chan struct{})
	probeRelease := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"slow-model","tier":"turbo","usage_based_only":false,"model_type":"chat","schema_endpoints":["openai"]}]}`))
		case "/chat/completions":
			// The first probe blocks until its context ends, as a probe
			// in flight when the process is stopped does; later probes
			// answer, as the upstream does once it is reachable again.
			// The probe's client may abandon the request without closing
			// the connection, so the handler also ends when the test
			// releases it, or the server would never close.
			if probes.Add(1) == 1 {
				close(probeStarted)
				select {
				case <-r.Context().Done():
				case <-probeRelease:
				}
				return
			}
			_, _ = w.Write([]byte(`{"id":"chat_1","model":"slow-model","choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	// Closed explicitly at the end, after releasing the blocked probe: a
	// deferred close would run before the cleanup that releases it.
	profile := providers.AnonymousProviderProfile{
		RegistryID: "llm7", ProviderID: "interrupted-fixture",
		RuntimeType: "openai_compatible", BaseURL: upstream.URL,
	}
	orchestrator, err := newAnonymousOrchestrator(providers.Current(), []providers.AnonymousProviderProfile{profile})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan []anonymous.Result, 1)
	go func() { done <- orchestrator.RunOnce(ctx) }()
	select {
	case <-probeStarted:
	case <-time.After(30 * time.Second):
		t.Fatal("probe never started")
	}
	// The shutdown lands mid-verify.
	cancel()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("interrupted run did not end after cancel")
	}
	if probes.Load() != 1 {
		t.Fatalf("probes=%d", probes.Load())
	}
	// No failed record: the cancelled probe is not evidence the model is
	// dead. Discover reconciled the model as unverified before probing;
	// that is not a failure either.
	evidence, err := iam.ProviderModelEvidenceFor(profile.ProviderID, "")
	if err != nil {
		t.Fatal(err)
	}
	if evidence["slow-model"].State == "failed" {
		t.Fatalf("interrupted probe recorded as failed: %+v", evidence["slow-model"])
	}
	checks, err := iam.LastProviderChecks("")
	if err != nil {
		t.Fatal(err)
	}
	for _, check := range checks[profile.ProviderID] {
		if check.Operation == iam.CheckVerify {
			t.Fatalf("interrupted check recorded a verify outcome: %+v", check)
		}
	}
	// The claim is consumed until recovery: a fresh run right now must not
	// re-probe, so the recovery below is what releases it.
	if results := orchestrator.RunOnce(context.Background()); len(results) != 0 || probes.Load() != 1 {
		t.Fatalf("run before recovery re-probed: results=%+v probes=%d", results, probes.Load())
	}
	// Recovery, as the next process start does: the claim is released, the
	// partial evidence is invalidated, and the mark is cleared.
	recoverInterruptedAnonymousProviderChecks([]providers.AnonymousProviderProfile{profile})
	if interrupted, err := iam.AnonymousProviderCheckInProgress(profile.ProviderID); err != nil || interrupted {
		t.Fatalf("in-progress mark after recovery=%v err=%v", interrupted, err)
	}
	if claimed, err := iam.ClaimAnonymousProviderCheck(profile.ProviderID, time.Now(), anonymousProviderAutomationInterval); err != nil || !claimed {
		t.Fatalf("claim after recovery=%v err=%v", claimed, err)
	}
	// The re-probe now verifies the model that the shutdown had failed.
	// (The claim above consumed the day again, so release it once more for
	// the re-probe run.)
	if err := iam.ReleaseAnonymousProviderCheck(profile.ProviderID); err != nil {
		t.Fatal(err)
	}
	results := orchestrator.RunOnce(context.Background())
	if len(results) != 1 || results[0].Success != true {
		t.Fatalf("re-probe results=%+v", results)
	}
	evidence, err = iam.ProviderModelEvidenceFor(profile.ProviderID, "")
	if err != nil || evidence["slow-model"].State != "verified" {
		t.Fatalf("evidence after re-probe=%+v err=%v", evidence, err)
	}
	close(probeRelease)
	upstream.Close()
}

// A check that completes with genuine failures keeps its claim and its
// failed evidence: recovery must not rescue a dead provider.
func TestCompletedFailedCheckKeepsClaimAndEvidence(t *testing.T) {
	setupAnonymousAutomationAPITest(t)
	t.Setenv(anonymousProviderAutomationEnv, "true")
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"dead-model","tier":"turbo","usage_based_only":false,"model_type":"chat","schema_endpoints":["openai"]}]}`))
		case "/chat/completions":
			http.Error(w, "unsupported", http.StatusBadRequest)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	profile := providers.AnonymousProviderProfile{
		RegistryID: "llm7", ProviderID: "dead-fixture",
		RuntimeType: "openai_compatible", BaseURL: upstream.URL,
	}
	results := runAnonymousAutomation(t, []providers.AnonymousProviderProfile{profile})
	if len(results) != 1 || results[0]["success"] != false {
		t.Fatalf("results=%+v", results)
	}
	evidence, err := iam.ProviderModelEvidenceFor(profile.ProviderID, "")
	if err != nil || evidence["dead-model"].State != "failed" {
		t.Fatalf("evidence=%+v err=%v", evidence, err)
	}
	// Recovery must be a no-op for a completed check: no mark was left.
	recoverInterruptedAnonymousProviderChecks([]providers.AnonymousProviderProfile{profile})
	if claimed, err := iam.ClaimAnonymousProviderCheck(profile.ProviderID, time.Now(), anonymousProviderAutomationInterval); err != nil || claimed {
		t.Fatalf("completed failed check lost its claim: claimed=%v err=%v", claimed, err)
	}
	evidence, err = iam.ProviderModelEvidenceFor(profile.ProviderID, "")
	if err != nil || evidence["dead-model"].State != "failed" {
		t.Fatalf("evidence after recovery=%+v err=%v", evidence, err)
	}
}
