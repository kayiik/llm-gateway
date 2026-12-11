package providers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	core "github.com/kayiik/llmgw-core"

	"llmgw/internal/config"
)

// kiloCatalogFixture serves a Kilo-shaped catalog: one admitted free row and
// one paid row the anonymous filter drops. failures counts how many leading
// requests answer failureStatus instead.
type kiloCatalogFixture struct {
	requests      atomic.Int32
	failures      atomic.Int32
	failureStatus atomic.Int32
}

func (f *kiloCatalogFixture) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	f.requests.Add(1)
	if f.failures.Add(-1) >= 0 {
		http.Error(w, "unavailable", int(f.failureStatus.Load()))
		return
	}
	_, _ = w.Write([]byte(`{"data":[
		{"id":"free-model","isFree":true,"pricing":{"prompt":"0","completion":"0"},"architecture":{"output_modalities":["text"]}},
		{"id":"paid-model","isFree":false,"pricing":{"prompt":"1","completion":"1"},"architecture":{"output_modalities":["text"]}}]}`))
}

func installKiloCatalogFixture(t *testing.T, fixture *kiloCatalogFixture) *Runtime {
	t.Helper()
	upstream := httptest.NewServer(fixture)
	t.Cleanup(upstream.Close)
	rt := installAnonymousFixture(t, map[string]*config.ProviderConfig{
		"kilo-fixture": {Type: "openai_compatible", RegistryID: "kilo_code", BaseURL: upstream.URL},
	})
	rt.anonymousCatalogRetryDelays = []time.Duration{time.Millisecond, time.Millisecond}
	return rt
}

// A transient catalog failure must not end the automation's daily check with
// an empty, never-synced catalog: the check claims the provider for a day,
// so a single refused fetch would leave it unpublished until the next claim
// even though the upstream catalog is healthy moments later.
func TestAnonymousCatalogRetriesTransientFailures(t *testing.T) {
	fixture := &kiloCatalogFixture{}
	fixture.failures.Store(2)
	fixture.failureStatus.Store(http.StatusServiceUnavailable)
	rt := installKiloCatalogFixture(t, fixture)
	caller := core.Caller{Kind: core.CallerAnonymous}
	models, err := rt.AnonymousCatalog().Discover(context.Background(), caller, "kilo-fixture")
	if err != nil || len(models) != 1 || models[0].ID != "free-model" {
		t.Fatalf("models=%+v err=%v requests=%d", models, err, fixture.requests.Load())
	}
	if got := fixture.requests.Load(); got != 3 {
		t.Fatalf("requests=%d, want 3 (two transient failures, then success)", got)
	}
	cached := rt.ReadCachedCatalogForPrincipal("kilo-fixture", caller)
	if cached.Diagnostics.Status != "synced" || len(cached.Models) != 1 {
		t.Fatalf("cached=%+v models=%+v", cached.Diagnostics, cached.Models)
	}
}

// When every attempt fails transiently the failure still surfaces with its
// upstream status, and nothing is stored: the catalog reads not_synced with
// no rows, which is evidence of the failure, not of an empty upstream.
func TestAnonymousCatalogExhaustedRetriesSurfaceTheFailure(t *testing.T) {
	fixture := &kiloCatalogFixture{}
	fixture.failures.Store(10)
	fixture.failureStatus.Store(http.StatusBadGateway)
	rt := installKiloCatalogFixture(t, fixture)
	caller := core.Caller{Kind: core.CallerAnonymous}
	models, err := rt.AnonymousCatalog().Discover(context.Background(), caller, "kilo-fixture")
	if models != nil || err == nil || core.ClassifyError(err).StatusCode != http.StatusBadGateway {
		t.Fatalf("models=%+v err=%v", models, err)
	}
	if got := fixture.requests.Load(); got != 3 {
		t.Fatalf("requests=%d, want a bounded 3 attempts", got)
	}
	cached := rt.ReadCachedCatalogForPrincipal("kilo-fixture", caller)
	if cached.Diagnostics.Status != "not_synced" || len(cached.Models) != 0 {
		t.Fatalf("cached=%+v models=%+v", cached.Diagnostics, cached.Models)
	}
}

// A failed re-sync keeps the last good catalog instead of replacing it with
// an empty one.
func TestAnonymousCatalogFailureKeepsLastGoodCatalog(t *testing.T) {
	fixture := &kiloCatalogFixture{}
	fixture.failureStatus.Store(http.StatusServiceUnavailable)
	rt := installKiloCatalogFixture(t, fixture)
	caller := core.Caller{Kind: core.CallerAnonymous}
	if _, err := rt.AnonymousCatalog().Discover(context.Background(), caller, "kilo-fixture"); err != nil {
		t.Fatal(err)
	}
	fixture.failures.Store(10)
	if _, err := rt.AnonymousCatalog().Discover(context.Background(), caller, "kilo-fixture"); err == nil {
		t.Fatal("a refused catalog sync succeeded")
	}
	cached := rt.ReadCachedCatalogForPrincipal("kilo-fixture", caller)
	if cached.Diagnostics.Status != "synced" || len(cached.Models) != 1 || cached.Models[0].ID != "free-model" {
		t.Fatalf("cached=%+v models=%+v", cached.Diagnostics, cached.Models)
	}
}

// A refusal that retrying cannot fix is not retried.
func TestAnonymousCatalogDoesNotRetryAuthenticationFailures(t *testing.T) {
	fixture := &kiloCatalogFixture{}
	fixture.failures.Store(10)
	fixture.failureStatus.Store(http.StatusUnauthorized)
	rt := installKiloCatalogFixture(t, fixture)
	caller := core.Caller{Kind: core.CallerAnonymous}
	if _, err := rt.AnonymousCatalog().Discover(context.Background(), caller, "kilo-fixture"); err == nil ||
		core.ClassifyError(err).StatusCode != http.StatusUnauthorized {
		t.Fatalf("err=%v", err)
	}
	if got := fixture.requests.Load(); got != 1 {
		t.Fatalf("requests=%d, want 1", got)
	}
}

func TestRetryableCatalogFailureClassification(t *testing.T) {
	for _, testCase := range []struct {
		code   string
		status int
		want   bool
	}{
		{"catalog_transport_error", 0, true},
		{"catalog_invalid_json", http.StatusOK, true},
		{"catalog_invalid_shape", http.StatusOK, true},
		{"catalog_http_error", http.StatusTooManyRequests, true},
		{"catalog_http_error", http.StatusInternalServerError, true},
		{"catalog_http_error", http.StatusUnauthorized, false},
		{"catalog_http_error", http.StatusNotFound, false},
		{"catalog_authentication_failed", http.StatusForbidden, false},
		{"catalog_configuration_incomplete", 0, false},
		{"catalog_principal_required", 0, false},
		{"catalog_state_changed", 0, false},
		{"catalog_not_discoverable", http.StatusOK, false},
		{"catalog_failed", 0, false},
	} {
		if got := retryableCatalogFailure(testCase.code, testCase.status); got != testCase.want {
			t.Errorf("retryableCatalogFailure(%q, %d)=%v, want %v", testCase.code, testCase.status, got, testCase.want)
		}
	}
}
