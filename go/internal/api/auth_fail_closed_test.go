package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"llmgw/internal/config"
	"llmgw/internal/iam"
)

// The data plane fails closed. The gateway does not mount llmgw-core's
// Engine, so core's Config.AllowAnonymous opt-in never applies here;
// requireAPIKey is the only gate, and anonymous access exists solely
// when the operator explicitly sets AllowUnauthenticatedAPI. With no
// key configured at all the gateway refuses (500) instead of silently
// serving an anonymous principal, and with keys configured an absent
// or wrong token is a 401 while a static administrator key stays off
// the data plane by default.
func TestDataPlaneAuthFailsClosed(t *testing.T) {
	if config.Defaults().AllowUnauthenticatedAPI {
		t.Fatal("unauthenticated API access is on by default")
	}
	if config.Defaults().AdminKeysOnDataPlane {
		t.Fatal("static administrator keys are accepted on the data plane by default")
	}

	t.Setenv("LLMGW_STATE_DIR", t.TempDir())
	iam.ResetForTests()
	old := *config.Get()
	t.Cleanup(func() {
		config.Update(func(s *config.Settings) { *s = old })
		iam.ResetForTests()
	})

	request := func(token string) *http.Request {
		r := httptest.NewRequest("GET", "/v1/models", nil)
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		return r
	}

	// No static key, no minted key, no external key, and the
	// unauthenticated opt-in off: refuse rather than serve anonymous.
	config.Update(func(s *config.Settings) {
		s.APIKey, s.APIKeys = "", nil
		s.AllowUnauthenticatedAPI, s.AdminKeysOnDataPlane = false, false
	})
	for _, token := range []string{"", "fixture-bogus"} {
		principal, status, message := requireAPIKey(request(token))
		if principal != nil || status != http.StatusInternalServerError ||
			!strings.Contains(message, "No API key configured") {
			t.Fatalf("no keys configured, token %q: principal=%+v status=%d message=%q, want fail-closed 500",
				token, principal, status, message)
		}
	}

	// A static administrator key configured, still the default posture:
	// absent and wrong tokens are 401, the administrator key itself is
	// refused on the data plane.
	config.Update(func(s *config.Settings) { s.APIKey = "fixture-admin" })
	for _, c := range []struct {
		name, token string
		want        int
	}{
		{"no token", "", http.StatusUnauthorized},
		{"wrong token", "fixture-bogus", http.StatusUnauthorized},
		{"static administrator key", "fixture-admin", http.StatusForbidden},
	} {
		principal, status, message := requireAPIKey(request(c.token))
		if principal != nil || status != c.want {
			t.Errorf("%s: principal=%+v status=%d message=%q, want %d", c.name, principal, status, message, c.want)
		}
	}

	// Anonymous access only under the explicit operator opt-in.
	config.Update(func(s *config.Settings) { s.AllowUnauthenticatedAPI = true })
	principal, status, message := requireAPIKey(request(""))
	if status != 0 || principal == nil || principal.Project != "local" {
		t.Fatalf("explicit unauthenticated opt-in: principal=%+v status=%d message=%q, want local principal",
			principal, status, message)
	}
}
