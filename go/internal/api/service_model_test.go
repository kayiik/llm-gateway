package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"llmgw/internal/config"
	"llmgw/internal/iam"
	"llmgw/internal/providers"
)

const selectionPath = "/admin/api/providers/diagnostic/service-model"

type serviceFixture struct {
	t            *testing.T
	project      iam.Project
	service      iam.Principal
	key          iam.IssuedKey
	server       http.Handler
	requestCount atomic.Int32
	payload      atomic.Value
	duringSync   atomic.Pointer[func()]
}

func newServiceFixture(t *testing.T) *serviceFixture {
	t.Helper()
	f := &serviceFixture{t: t}
	f.payload.Store(`{"data":[{"id":"vector","display_name":"private-label"},{"id":"text"},{"id":"ungranted"}]}`)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/models" {
			t.Error("not a catalog request")
			w.WriteHeader(400)
			return
		}
		f.requestCount.Add(1)
		if call := f.duringSync.Swap(nil); call != nil {
			(*call)()
		}
		_, _ = w.Write([]byte(f.payload.Load().(string)))
	}))
	t.Cleanup(upstream.Close)
	setupCatalogDiagnosticAPI(t, upstream.URL)
	providers.InstallForTests(t)
	var err error
	f.project, err = iam.CreateProject("fixture-service", "Fixture")
	if err != nil {
		t.Fatal(err)
	}
	f.service, err = iam.CreatePrincipal("service", "fixture:selector", "", "Fixture")
	if err != nil {
		t.Fatal(err)
	}
	if err = iam.SetMembership(f.project.ID, f.service.ID, "member"); err != nil {
		t.Fatal(err)
	}
	f.key = f.issue(iam.KeyPolicy{AllowedProviders: []string{"diagnostic"}, AllowedModels: []string{"diagnostic/vector", "diagnostic/text"}})
	f.server = NewServer(Runtime{})
	return f
}

func (f *serviceFixture) issue(policy iam.KeyPolicy) iam.IssuedKey {
	f.t.Helper()
	key, err := iam.IssueKey(iam.KeyCreate{ProjectID: f.project.ID, PrincipalID: f.service.ID, Policy: policy})
	if err != nil {
		f.t.Fatal(err)
	}
	return key
}
func (f *serviceFixture) body(keyID, model string) string {
	return fmt.Sprintf(`{"project_id":%q,"service_key_id":%q,"service_model":%q}`, f.project.ID, keyID, model)
}
func (f *serviceFixture) call(method, path, token, body string, want int) string {
	f.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	f.server.ServeHTTP(rec, req)
	if rec.Code != want {
		f.t.Fatalf("HTTP status %d, want %d", rec.Code, want)
	}
	for _, s := range []string{token, f.key.Token, f.key.ID, f.project.ID, "private-label", "fixture-key", "ungranted"} {
		if strings.Contains(rec.Body.String(), s) {
			f.t.Fatal("unexpected disclosure in service catalog response")
		}
	}
	return rec.Body.String()
}
func (f *serviceFixture) list(token string, want ...string) {
	f.t.Helper()
	raw := f.call("GET", "/v1/models", token, "", 200)
	var result struct{ Data []map[string]any }
	if err := json.Unmarshal([]byte(raw), &result); err != nil || len(result.Data) != len(want) {
		f.t.Fatalf("got %d models, want %d", len(result.Data), len(want))
	}
	for i, name := range want {
		row := result.Data[i]
		if len(row) != 3 || row["object"] != "model" || row["owned_by"] != "diagnostic" || row["id"] != "diagnostic/"+name {
			f.t.Fatal("unexpected model or unverified capabilities")
		}
	}
}

func TestServiceModelPersistenceAndIsolation(t *testing.T) {
	f := newServiceFixture(t)
	sibling := f.issue(f.key.Policy)
	vector := f.body(f.key.ID, "diagnostic/vector")
	f.list(f.key.Token)
	f.call("POST", selectionPath, "admin-secret", vector, 200)
	f.list(f.key.Token, "vector")
	f.list(sibling.Token)
	if rows, _ := providers.CatalogSnapshot("diagnostic"); len(rows) != 0 {
		t.Fatal("provider snapshot exposed a private selection")
	}
	if f.requestCount.Load() != 1 {
		t.Fatal("catalog read contacted upstream")
	}
	raw, err := os.ReadFile(filepath.Join(config.StateDir(), "catalog.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{f.key.Token, f.key.ID, "fixture-key", "ungranted", "private-label"} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatal("stored data outside requested model")
		}
	}
	// A fresh runtime reads the disk file, not the original in-memory record.
	providers.InstallForTests(t)
	f.server = NewServer(Runtime{})
	f.list(f.key.Token, "vector")
	f.list(sibling.Token)
	f.call("POST", selectionPath, "admin-secret", f.body(f.key.ID, "diagnostic/text"), 200)
	f.list(f.key.Token, "text", "vector")
	f.call("POST", selectionPath, "admin-secret", vector, 200)
	f.list(f.key.Token, "text", "vector")
	f.call("DELETE", selectionPath, "admin-secret", vector, 200)
	f.list(f.key.Token, "text")
	if f.requestCount.Load() != 3 {
		t.Fatal("unexpected provider request count")
	}
	providers.ForgetCatalogForProject("diagnostic", f.project.ID)
	f.list(f.key.Token)
}

func TestServiceModelRejectsInvalidSelections(t *testing.T) {
	f := newServiceFixture(t)
	valid := f.body(f.key.ID, "diagnostic/vector")
	f.call("POST", selectionPath, f.key.Token, valid, 401)
	for _, s := range []string{`{}`, valid + valid, strings.Replace(valid, `{"project_id"`, `{"service_key_id":"other","project_id"`, 1), f.body(f.key.ID, "another/vector"), f.body(f.key.ID, "vector")} {
		f.call("POST", selectionPath, "admin-secret", s, 400)
	}
	for _, action := range []string{"test", "repair", "refresh"} {
		path := "/admin/api/providers/diagnostic/" + action
		f.call("POST", path, "admin-secret", valid, 400)
		f.call("POST", path+"?service_key_id=other", "admin-secret", "", 400)
	}
	f.call("POST", selectionPath, "admin-secret", strings.Replace(valid, f.project.ID, "wrong", 1), 403)
	f.call("POST", selectionPath, "admin-secret", f.body(f.key.ID, "diagnostic/ungranted"), 403)
	for _, policy := range []iam.KeyPolicy{
		{}, {AllowedProviders: []string{"diagnostic"}, AllowedModels: []string{"vector"}},
		{AllowedProviders: []string{"other"}, AllowedModels: []string{"diagnostic/vector"}},
		{AllowedProviders: []string{"diagnostic"}, AllowedModels: []string{"diagnostic/vector"}, RoutesOnly: true, AllowedRoutes: []string{"alias"}},
	} {
		f.call("POST", selectionPath, "admin-secret", f.body(f.issue(policy).ID, "diagnostic/vector"), 403)
	}
	config.Update(func(s *config.Settings) { s.Providers["diagnostic"].Disabled = true })
	f.call("POST", selectionPath, "admin-secret", valid, 409)
	if f.requestCount.Load() != 0 {
		t.Fatal("invalid selection reached provider")
	}
}

func TestServiceModelFailedSyncPreservesSelectionAndPolicyWins(t *testing.T) {
	f := newServiceFixture(t)
	valid := f.body(f.key.ID, "diagnostic/vector")
	f.call("POST", selectionPath, "admin-secret", valid, 200)
	for _, payload := range []string{`{"data":[]}`, `{"data":[{"id":"vector"},{"id":"vector"}]}`, `{"error":"fixture-key"}`} {
		f.payload.Store(payload)
		f.call("POST", selectionPath, "admin-secret", valid, 409)
		f.list(f.key.Token, "vector")
	}
	if _, err := iam.SetProjectPolicy(f.project.ID, iam.KeyPolicy{AllowedModels: []string{"diagnostic/text"}}); err != nil {
		t.Fatal(err)
	}
	f.list(f.key.Token)
	f.call("POST", selectionPath, "admin-secret", valid, 403)
	if _, err := iam.SetProjectPolicy(f.project.ID, iam.KeyPolicy{}); err != nil {
		t.Fatal(err)
	}
	f.list(f.key.Token, "vector")
	if err := iam.RevokeAPIKey(f.key.ID); err != nil {
		t.Fatal(err)
	}
	f.call("POST", selectionPath, "admin-secret", valid, 403)
	f.call("GET", "/v1/models", f.key.Token, "", 401)
	f.list(f.issue(f.key.Policy).Token)
}

func TestServiceModelConcurrentChanges(t *testing.T) {
	for _, change := range []string{"revoke", "project", "settings", "invalidate"} {
		t.Run(change, func(t *testing.T) {
			f := newServiceFixture(t)
			update := func() {
				var err error
				switch change {
				case "revoke":
					err = iam.RevokeAPIKey(f.key.ID)
				case "project":
					_, err = iam.SetProjectPolicy(f.project.ID, iam.KeyPolicy{AllowedProviders: []string{"other"}})
				case "settings":
					config.Update(func(s *config.Settings) { s.Providers["diagnostic"].Disabled = true })
				case "invalidate":
					providers.ForgetCatalogForProject("diagnostic", f.project.ID)
				}
				if err != nil {
					t.Error(err)
				}
			}
			f.duringSync.Store(&update)
			f.call("POST", selectionPath, "admin-secret", f.body(f.key.ID, "diagnostic/vector"), 409)
			if f.requestCount.Load() != 1 {
				t.Fatal("did not exercise a concurrent change")
			}
			config.Update(func(s *config.Settings) { s.Providers["diagnostic"].Disabled = false })
			if _, err := iam.SetProjectPolicy(f.project.ID, iam.KeyPolicy{}); err != nil {
				t.Fatal(err)
			}
			providers.InstallForTests(t)
			if change != "revoke" {
				f.list(f.key.Token)
			}
			raw, err := os.ReadFile(filepath.Join(config.StateDir(), "catalog.json"))
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if strings.Contains(string(raw), "vector") {
				t.Fatal("stale discovery committed to disk")
			}
		})
	}
}

func TestServiceModelRequiresActiveMembership(t *testing.T) {
	for _, change := range []string{"expired", "disabled", "project", "principal", "membership", "alias"} {
		t.Run(change, func(t *testing.T) {
			f := newServiceFixture(t)
			var err error
			switch change {
			case "expired":
				db, dbErr := iam.DB()
				if dbErr != nil {
					t.Fatal(dbErr)
				}
				_, err = db.Exec("UPDATE api_keys SET expires_at=1 WHERE id=?", f.key.ID)
			case "disabled":
				status := "disabled"
				err = iam.UpdateAPIKey(f.key.ID, iam.KeyUpdate{Status: &status, Admin: true})
			case "project":
				err = iam.SetProjectStatus(f.project.ID, "disabled")
			case "principal":
				err = iam.SetPrincipalStatus(f.service.ID, "disabled")
			case "membership":
				err = iam.RemoveMembership(f.project.ID, f.service.ID)
			case "alias":
				config.Update(func(s *config.Settings) { s.Endpoints["diagnostic/vector"] = &config.EndpointConfig{} })
			}
			if err != nil {
				t.Fatal(err)
			}
			f.call("POST", selectionPath, "admin-secret", f.body(f.key.ID, "diagnostic/vector"), 403)
			if f.requestCount.Load() != 0 {
				t.Fatal("invalid service reached upstream")
			}
		})
	}
}

func TestServiceModelNewerCatalogWins(t *testing.T) {
	for _, payload := range []string{`{"data":[]}`, `{"data":[{"id":"ungranted"}]}`} {
		f := newServiceFixture(t)
		f.call("POST", selectionPath, "admin-secret", f.body(f.key.ID, "diagnostic/vector"), 200)
		f.list(f.key.Token, "vector")
		f.payload.Store(payload)
		p, found, err := iam.ResolveAPIKey(f.key.Token)
		if err != nil || !found {
			t.Fatal("fixture key unavailable")
		}
		if _, _, err := providers.RefreshCatalogForPrincipalWithError("diagnostic", callerOf(p)); err != nil {
			t.Fatal(err)
		}
		f.list(f.key.Token)
		providers.InstallForTests(t)
		f.list(f.key.Token)
	}
}

func TestServiceModelCannotPublishManagedProvider(t *testing.T) {
	f := newServiceFixture(t)
	profile := providers.AnonymousProviderProfiles()[0]
	config.Update(func(s *config.Settings) {
		s.Providers[profile.ProviderID] = &config.ProviderConfig{Type: profile.RuntimeType, RegistryID: profile.RegistryID, BaseURL: profile.BaseURL}
	})
	if err := iam.MarkAnonymousProviderManaged(profile.ProviderID); err != nil {
		t.Fatal(err)
	}
	if active, err := providers.AutomationManagedAnonymousProvider(profile.ProviderID); err != nil || !active {
		t.Fatal("expected managed profile")
	}
	name := profile.ProviderID + "/vector"
	key := f.issue(iam.KeyPolicy{AllowedModels: []string{name}, AllowedProviders: []string{profile.ProviderID}})
	f.call("POST", "/admin/api/providers/"+profile.ProviderID+"/service-model", "admin-secret", f.body(key.ID, name), 409)
	f.list(key.Token)
}
