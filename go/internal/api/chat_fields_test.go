package api

import (
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"llmgw/internal/config"
	"llmgw/internal/iam"
	"llmgw/internal/providers"
	"llmgw/internal/router"

	core "github.com/kayiik/llmgw-core"
)

// chatFieldUpstream serves an OpenAI-compatible provider under /o and a
// native Anthropic provider under /n, and keeps the last body each path
// received.
type chatFieldUpstream struct {
	mu     sync.Mutex
	bodies map[string]map[string]any
}

// take returns the last body received at path and forgets it, so a case
// never passes on a request an earlier one sent.
func (u *chatFieldUpstream) take(path string) map[string]any {
	u.mu.Lock()
	defer u.mu.Unlock()
	body := u.bodies[path]
	delete(u.bodies, path)
	return body
}

func (u *chatFieldUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var body map[string]any
	if r.Method == http.MethodPost {
		_ = json.Unmarshal(raw, &body)
		u.mu.Lock()
		u.bodies[r.URL.Path] = body
		u.mu.Unlock()
	}
	switch r.URL.Path {
	case "/o/models":
		writeJSON(w, http.StatusOK, map[string]any{"data": []any{
			map[string]any{"id": "chat-model", "supported_endpoints": []string{"/chat/completions"}},
		}})
	case "/o/chat/completions":
		if body["stream"] == true {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"id":"chatcmpl_fixture","object":"chat.completion.chunk","model":"chat-model","choices":[{"index":0,"delta":{"role":"assistant","content":"ok"},"finish_reason":null}]}`+"\n\n"+
				`data: {"id":"chatcmpl_fixture","object":"chat.completion.chunk","model":"chat-model","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`+"\n\n"+
				"data: [DONE]\n\n")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"id": "chatcmpl_fixture", "object": "chat.completion", "model": body["model"],
			"choices": []any{map[string]any{"index": 0, "finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "ok"}}},
			"usage":   map[string]any{"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2},
		})
	case "/n/v1/messages":
		writeJSON(w, http.StatusOK, map[string]any{
			"id": "msg_fixture", "type": "message", "role": "assistant", "model": body["model"],
			"content":     []any{map[string]any{"type": "text", "text": "ok"}},
			"stop_reason": "end_turn", "usage": map[string]any{"input_tokens": 1, "output_tokens": 1},
		})
	default:
		http.NotFound(w, r)
	}
}

func setupChatFieldFixture(t *testing.T) (http.Handler, *chatFieldUpstream) {
	t.Helper()
	t.Setenv("LLMGW_STATE_DIR", t.TempDir())
	old := *config.Get()
	iam.ResetForTests()
	router.ResetSavingsState()
	router.ResetTelemetryState()
	upstream := &chatFieldUpstream{bodies: map[string]map[string]any{}}
	server := httptest.NewServer(upstream)
	t.Cleanup(func() {
		server.Close()
		providers.ResetProviders()
		iam.ResetForTests()
		router.ResetSavingsState()
		router.ResetTelemetryState()
		config.Update(func(s *config.Settings) { *s = old })
	})
	config.Update(func(s *config.Settings) {
		*s = *config.Defaults()
		s.APIKey = "fixture-gateway-token"
		s.AllowUnauthenticatedAPI = false
		// These tests authenticate /v1 with the static key and issue far
		// more than the default rate limit in one minute, so this setup
		// opts into the old permissive posture explicitly. See
		// permitLegacyDataPlane.
		permitLegacyDataPlane(s)
		s.Providers = map[string]*config.ProviderConfig{
			"openai": {Type: "openai_compatible", BaseURL: server.URL + "/o", APIKey: "fixture-upstream-token"},
			"native": {Type: "anthropic", BaseURL: server.URL + "/n", APIKey: "fixture-upstream-token"},
		}
		s.Endpoints = map[string]*config.EndpointConfig{"mixed": {Failover: []config.EndpointMember{
			{Provider: "native", Model: "claude-fixture"}, {Provider: "openai", Model: "chat-model"},
		}}}
		s.Policies.Defaults.RetryMaxAttempts = 1
		s.Policies.Defaults.CircuitFailureThreshold = 0
	})
	providers.InstallForTests(t)
	return NewServer(Runtime{}), upstream
}

// chatFields are fields a Chat client sets that the gateway does not read
// itself, a vendor's own top_k among them.
func chatFields() map[string]any {
	return map[string]any{
		"response_format": map[string]any{"type": "json_schema", "json_schema": map[string]any{
			"name": "answer", "schema": map[string]any{"type": "object"},
		}},
		"seed": 7.0, "n": 2.0, "parallel_tool_calls": false, "logprobs": true, "top_logprobs": 2.0,
		"user": "fixture-user", "top_k": 40.0,
	}
}

func chatFieldRequest(model string, stream bool, fields map[string]any) map[string]any {
	payload := map[string]any{
		"model": model, "stream": stream, "messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}
	maps.Copy(payload, fields)
	return payload
}

// assertChatFieldsSent checks that body carries every field as the client
// set it and none of the gateway's own.
func assertChatFieldsSent(t *testing.T, body, fields map[string]any) {
	t.Helper()
	if body == nil {
		t.Fatal("the request did not reach the upstream")
	}
	for name, value := range fields {
		if !reflect.DeepEqual(body[name], value) {
			t.Errorf("%s=%#v, want %#v", name, body[name], value)
		}
	}
	for name := range body {
		switch {
		case strings.HasPrefix(name, "_"), name == "fallback_timeout_ms", name == "affinity_key", name == "force_api_support":
			t.Errorf("the gateway's own %q reached the upstream", name)
		}
	}
}

// errorMessage is the message of an OpenAI-shaped error body.
func errorMessage(body string) string {
	var envelope struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal([]byte(body), &envelope)
	return envelope.Error.Message
}

func TestChatFieldsReachANativeOpenAICompatibleUpstream(t *testing.T) {
	handler, upstream := setupChatFieldFixture(t)
	for _, stream := range []bool{false, true} {
		payload := chatFieldRequest("openai/chat-model", stream, chatFields())
		payload["fallback_timeout_ms"], payload["affinity_key"], payload["force_api_support"] = 30000, "fixture", false
		w := apiSmokeRequest(handler, "/v1/chat/completions", payload)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "ok") {
			t.Fatalf("stream=%v: status=%d body=%s", stream, w.Code, w.Body.String())
		}
		assertChatFieldsSent(t, upstream.take("/o/chat/completions"), chatFields())
	}
}

// Transparent mode serves an exact target whose catalog row confirms the
// surface with trusted evidence, and forwards the fields as the client set
// them as well.
func TestChatFieldsReachTheUpstreamInTransparentMode(t *testing.T) {
	handler, upstream := setupChatFieldFixture(t)
	trustCatalog(t, "openai")
	body, _ := json.Marshal(chatFieldRequest("openai/chat-model", false, chatFields()))
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(string(body)))
	request.Header.Set("Authorization", "Bearer fixture-gateway-token")
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set(transportModeHeader, "transparent")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, request)
	if w.Code != http.StatusOK || w.Header().Get(transportModeHeader) != "transparent" {
		t.Fatalf("status=%d mode=%q body=%s", w.Code, w.Header().Get(transportModeHeader), w.Body.String())
	}
	assertChatFieldsSent(t, upstream.take("/o/chat/completions"), chatFields())
}

// trustCatalog discovers provider's catalog and stores its rows as reported
// by the upstream with high confidence, the evidence transparent mode needs,
// then installs a Runtime that reads them.
func trustCatalog(t *testing.T, provider string) {
	t.Helper()
	if rows := providers.RefreshCatalog(provider); len(rows) == 0 {
		t.Fatalf("%s catalog is empty", provider)
	}
	path := filepath.Join(config.StateDir(), "catalog.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var entries map[string]map[string]json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil || entries[provider] == nil {
		t.Fatalf("catalog entries=%s err=%v", raw, err)
	}
	var rows []providers.ModelInfo
	if err := json.Unmarshal(entries[provider]["models"], &rows); err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.TypedCapabilities == nil {
			t.Fatalf("row %s has no typed capabilities", row.ID)
		}
		row.TypedCapabilities.Provenance = core.ModelCapabilityProvenance{
			Source: core.ModelCapabilitySourceUpstreamReported, Confidence: core.ModelCapabilityConfidenceHigh,
		}
	}
	entries[provider]["models"], _ = json.Marshal(rows)
	raw, _ = json.Marshal(entries)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	providers.InstallForTests(t)
}

// A field the Anthropic facade does not carry into Messages is refused
// before anything is sent, with a 400 naming it, while a value that asks
// for nothing is served.
func TestChatFieldsAnthropicCannotSendAreRefused(t *testing.T) {
	handler, upstream := setupChatFieldFixture(t)
	for _, tc := range []struct {
		field string
		value any
	}{
		{"response_format", map[string]any{"type": "json_object"}},
		{"logprobs", true},
		{"n", 2},
	} {
		for _, stream := range []bool{false, true} {
			w := apiSmokeRequestWithCompatibility(handler, "/v1/chat/completions", chatFieldRequest("native/claude-fixture", stream, map[string]any{tc.field: tc.value}), "allow")
			if w.Code != http.StatusBadRequest || !strings.Contains(errorMessage(w.Body.String()), tc.field) {
				t.Fatalf("%s stream=%v: status=%d body=%s", tc.field, stream, w.Code, w.Body.String())
			}
			if sent := upstream.take("/n/v1/messages"); sent != nil {
				t.Fatalf("%s stream=%v: a refused request reached the upstream: %v", tc.field, stream, sent)
			}
		}
	}

	nothing := map[string]any{"n": 1, "logprobs": false, "response_format": map[string]any{"type": "text"}, "parallel_tool_calls": true}
	w := apiSmokeRequestWithCompatibility(handler, "/v1/chat/completions", chatFieldRequest("native/claude-fixture", false, nothing), "allow")
	sent := upstream.take("/n/v1/messages")
	if w.Code != http.StatusOK || sent == nil {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	for name := range nothing {
		if _, found := sent[name]; found {
			t.Fatalf("%s reached the Messages body: %v", name, sent)
		}
	}
}

// A field whose loss leaves the answer as asked does not refuse a request:
// the Anthropic target serves it without those fields, and reads the output
// limit current OpenAI clients send as max_completion_tokens.
func TestChatFieldsAnthropicServesAdvisoryFieldsAndTheCompletionLimit(t *testing.T) {
	handler, upstream := setupChatFieldFixture(t)
	advisory := map[string]any{
		"max_completion_tokens": 64, "user": "fixture-user",
	}
	for _, stream := range []bool{false, true} {
		w := apiSmokeRequestWithCompatibility(handler, "/v1/chat/completions", chatFieldRequest("native/claude-fixture", stream, advisory), "allow")
		sent := upstream.take("/n/v1/messages")
		if w.Code != http.StatusOK || sent == nil {
			t.Fatalf("stream=%v: status=%d body=%s", stream, w.Code, w.Body.String())
		}
		if limit, _ := sent["max_tokens"].(float64); limit != 64 {
			t.Fatalf("stream=%v: max_tokens=%v, want the request's max_completion_tokens", stream, sent["max_tokens"])
		}
		for name := range advisory {
			if _, found := sent[name]; found {
				t.Fatalf("stream=%v: %s reached the Messages body: %v", stream, name, sent)
			}
		}
	}
}

func TestChatFieldsAnthropicRejectsUnmappedGenerationAndBillingControls(t *testing.T) {
	handler, upstream := setupChatFieldFixture(t)
	for name, value := range map[string]any{"store": true, "service_tier": "auto", "reasoning_effort": "high", "presence_penalty": 0.5, "seed": 7} {
		response := apiSmokeRequestWithCompatibility(handler, "/v1/chat/completions", chatFieldRequest("native/claude-fixture", false, map[string]any{name: value}), "allow")
		if response.Code != http.StatusBadRequest || !strings.Contains(errorMessage(response.Body.String()), name) || upstream.take("/n/v1/messages") != nil {
			t.Fatalf("unmapped control %s status=%d body=%s", name, response.Code, response.Body.String())
		}
	}
}

// An endpoint member that cannot send a field the request sets is skipped,
// as one capability filtering excludes is, and the next member serves.
func TestChatFieldsSkipAnEndpointMemberThatCannotSendThem(t *testing.T) {
	handler, upstream := setupChatFieldFixture(t)
	config.Update(func(s *config.Settings) {
		s.Endpoints["mixed"].Ingress = []string{"/v1/chat/completions"}
		s.Endpoints["mixed"].AllowAdaptation = true
	})
	fields := map[string]any{"response_format": map[string]any{"type": "json_object"}}
	for _, stream := range []bool{false, true} {
		w := apiSmokeRequest(handler, "/v1/chat/completions", chatFieldRequest("mixed", stream, fields))
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"model":"chat-model"`) {
			t.Fatalf("stream=%v: status=%d body=%s", stream, w.Code, w.Body.String())
		}
		if sent := upstream.take("/n/v1/messages"); sent != nil {
			t.Fatalf("stream=%v: the skipped member was called: %v", stream, sent)
		}
		assertChatFieldsSent(t, upstream.take("/o/chat/completions"), fields)
	}

	w := apiSmokeRequest(handler, "/v1/chat/completions", chatFieldRequest("mixed", false, nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"model":"claude-fixture"`) || upstream.take("/n/v1/messages") == nil {
		t.Fatalf("without the field the first member serves: status=%d body=%s", w.Code, w.Body.String())
	}
}

// A name that begins with an underscore is the gateway's own kwarg, so a
// client's field with one is refused rather than taken as the gateway's.
func TestChatFieldsWithReservedNamesAreRefused(t *testing.T) {
	handler, upstream := setupChatFieldFixture(t)
	w := apiSmokeRequest(handler, "/v1/chat/completions", chatFieldRequest("openai/chat-model", false, map[string]any{"_affinity_key": "fixture"}))
	if w.Code != http.StatusBadRequest || !strings.Contains(errorMessage(w.Body.String()), `"_affinity_key"`) {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if sent := upstream.take("/o/chat/completions"); sent != nil {
		t.Fatalf("a refused request reached the upstream: %v", sent)
	}
}

// GitHub Copilot is sent a Chat request's response_format through the
// companion daemon, which forwards it, so a request for a JSON answer is
// served rather than refused, streamed or not.
func TestChatFieldsReachGitHubCopilotThroughTheDaemon(t *testing.T) {
	bodies := make(chan map[string]any, 2)
	record := func(r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		bodies <- body
	}
	daemon := http.NewServeMux()
	daemon.HandleFunc("GET /extension/v1/github_copilot/models", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"models": []any{map[string]any{"id": "model-a", "supported_apis": []string{"/chat/completions"}}}})
	})
	daemon.HandleFunc("POST /extension/v1/github_copilot/invoke", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		writeJSON(w, http.StatusOK, map[string]any{
			"id": "chatcmpl_fixture", "object": "chat.completion", "model": "model-a",
			"choices": []any{map[string]any{"index": 0, "finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "{}"}}},
		})
	})
	daemon.HandleFunc("POST /extension/v1/github_copilot/stream", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		w.Header().Set("Content-Type", core.ContentTypeEventStream)
		_, _ = io.WriteString(w, `data: {"id":"chatcmpl_fixture","object":"chat.completion.chunk","model":"model-a","choices":[{"index":0,"delta":{"role":"assistant","content":"{}"},"finish_reason":"stop"}]}`+"\n\n"+
			"data: [DONE]\n\n")
	})
	serveExtensionDaemon(t, daemon)
	setupProviderCredentialAPI(t, t.TempDir())
	providers.InstallForTests(t)
	config.Update(func(s *config.Settings) {
		s.Providers = map[string]*config.ProviderConfig{"copilot": {Type: "github_copilot"}}
		s.Endpoints = map[string]*config.EndpointConfig{}
		s.AnthropicDiscoveryAliases = false
	})
	providers.ResetProviders()
	t.Cleanup(providers.ResetProviders)
	credential, err := iam.PutGatewayProviderCredential("copilot", "github_oauth", "shared-secret")
	if err != nil {
		t.Fatal(err)
	}
	token, principal := issueProviderTestKey(t, "structured", "service:structured", "service", credential.ID, true)
	if rows := providers.RefreshCatalogForPrincipal("copilot", callerOf(principal)); len(rows) != 1 {
		t.Fatalf("catalog = %+v", rows)
	}
	server := httptest.NewServer(NewServer(Runtime{}))
	defer server.Close()

	format := map[string]any{"type": "json_schema", "json_schema": map[string]any{"name": "verdict", "schema": map[string]any{"type": "object"}}}
	for _, stream := range []bool{false, true} {
		status, answer := jsonRequest(t, server.URL+"/v1/chat/completions", http.MethodPost, token, map[string]any{
			"model": "copilot/model-a", "stream": stream, "response_format": format,
			"messages": []map[string]any{{"role": "user", "content": "Reply in JSON."}},
		})
		if status != http.StatusOK {
			t.Fatalf("stream=%v: status=%d answer=%+v", stream, status, answer)
		}
		select {
		case body := <-bodies:
			if !reflect.DeepEqual(body["response_format"], format) {
				t.Fatalf("stream=%v: the daemon received response_format=%#v, want %#v", stream, body["response_format"], format)
			}
		default:
			t.Fatalf("stream=%v: the request did not reach the daemon", stream)
		}
	}
}

// The OpenAI registry declares native Responses, unlike this Chat-only fixture.
func useChatOnlyFixture(t *testing.T) {
	t.Helper()
	config.Update(func(s *config.Settings) {
		s.Providers["chat-only"] = s.Providers["openai"]
		delete(s.Providers, "openai")
		s.Endpoints["mixed"].Failover[1].Provider = "chat-only"
		s.Endpoints["mixed"].Ingress = []string{"/v1/responses"}
		s.Endpoints["mixed"].AllowAdaptation = true
	})
	providers.ResetProviders()
}

// Preparation selects a declared Chat mapping before I/O, preserving the schema
// in both the upstream request and the caller's response metadata.
func TestResponsesPreparedConversionCarriesTextFormatAsResponseFormat(t *testing.T) {
	handler, upstream := setupChatFieldFixture(t)
	useChatOnlyFixture(t)
	format := map[string]any{"type": "json_schema", "name": "verdict", "schema": map[string]any{"type": "object"}, "strict": true}
	wantChat := map[string]any{"type": "json_schema", "json_schema": map[string]any{"name": "verdict", "schema": map[string]any{"type": "object"}, "strict": true}}
	for _, stream := range []bool{false, true} {
		w := apiSmokeRequestWithCompatibility(handler, "/v1/responses", map[string]any{
			"model": "chat-only/chat-model", "input": "verdict?", "stream": stream, "text": map[string]any{"format": format},
		}, "allow")
		if w.Code != http.StatusOK {
			t.Fatalf("stream=%v: status=%d body=%s", stream, w.Code, w.Body.String())
		}
		sent := upstream.take("/o/chat/completions")
		if sent == nil || !reflect.DeepEqual(sent["response_format"], wantChat) {
			t.Fatalf("stream=%v: the upstream received %v, want response_format %v", stream, sent, wantChat)
		}
		if !strings.Contains(w.Body.String(), `"name":"verdict"`) {
			t.Errorf("stream=%v: the answer does not carry the requested format: %s", stream, w.Body.String())
		}
		if !stream {
			var response struct {
				Usage struct {
					Input  int `json:"input_tokens"`
					Output int `json:"output_tokens"`
					Total  int `json:"total_tokens"`
				} `json:"usage"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			if response.Usage.Input != 1 || response.Usage.Output != 1 || response.Usage.Total != 2 {
				t.Errorf("reported native counts changed in the converted wire: %+v", response.Usage)
			}
		}
	}

	w := apiSmokeRequestWithCompatibility(handler, "/v1/responses", map[string]any{
		"model": "native/claude-fixture", "input": "verdict?", "text": map[string]any{"format": format},
	}, "allow")
	if w.Code != http.StatusBadRequest || (!strings.Contains(w.Body.String(), "text.format") && !strings.Contains(w.Body.String(), "response_format")) {
		t.Fatalf("status=%d body=%s, want an unsupported schema refusal", w.Code, w.Body.String())
	}
	if sent := upstream.take("/n/v1/messages"); sent != nil {
		t.Fatalf("a refused request reached the upstream: %v", sent)
	}

	w = apiSmokeRequestWithCompatibility(handler, "/v1/responses", map[string]any{
		"model": "native/claude-fixture", "input": "hi", "text": map[string]any{"format": map[string]any{"type": "text"}},
	}, "allow")
	if w.Code != http.StatusOK || upstream.take("/n/v1/messages") == nil {
		t.Fatalf("baseline Responses-to-Messages text mapping failed: status=%d body=%s", w.Code, w.Body.String())
	}
}

// An endpoint member the Responses fallback cannot send a text.format through
// is skipped, as a Chat request skips one that cannot send its
// response_format, and the next member serves the request, streamed or not.
// The request fails with the refusal only when no member can serve it.
func TestResponsesPreparedConversionSkipsAnEndpointMemberThatCannotSendTextFormat(t *testing.T) {
	handler, upstream := setupChatFieldFixture(t)
	useChatOnlyFixture(t)
	format := map[string]any{"type": "json_schema", "name": "verdict", "schema": map[string]any{"type": "object"}}
	wantChat := map[string]any{"type": "json_schema", "json_schema": map[string]any{"name": "verdict", "schema": map[string]any{"type": "object"}}}
	for _, stream := range []bool{false, true} {
		w := apiSmokeRequest(handler, "/v1/responses", map[string]any{
			"model": "mixed", "input": "verdict?", "stream": stream, "text": map[string]any{"format": format},
		})
		if w.Code != http.StatusOK {
			t.Fatalf("stream=%v: status=%d body=%s", stream, w.Code, w.Body.String())
		}
		if sent := upstream.take("/n/v1/messages"); sent != nil {
			t.Fatalf("stream=%v: the skipped member was called: %v", stream, sent)
		}
		if sent := upstream.take("/o/chat/completions"); sent == nil || !reflect.DeepEqual(sent["response_format"], wantChat) {
			t.Fatalf("stream=%v: the next member received %v, want response_format %v", stream, sent, wantChat)
		}
	}

	config.Update(func(s *config.Settings) {
		s.Endpoints["refusing"] = &config.EndpointConfig{Failover: []config.EndpointMember{
			{Provider: "native", Model: "claude-fixture"}, {Provider: "native", Model: "claude-other"},
		}, Ingress: []string{"/v1/responses"}, AllowAdaptation: true}
	})
	for _, stream := range []bool{false, true} {
		w := apiSmokeRequest(handler, "/v1/responses", map[string]any{
			"model": "refusing", "input": "verdict?", "stream": stream, "text": map[string]any{"format": format},
		})
		if w.Code != http.StatusBadRequest || (!strings.Contains(w.Body.String(), "text.format") && !strings.Contains(w.Body.String(), "response_format")) {
			t.Fatalf("stream=%v: status=%d body=%s, want an unsupported schema refusal", stream, w.Code, w.Body.String())
		}
		if sent := upstream.take("/n/v1/messages"); sent != nil {
			t.Fatalf("stream=%v: a refused request reached the upstream: %v", stream, sent)
		}
	}
}
