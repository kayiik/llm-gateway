package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"llmgw/internal/config"
	"llmgw/internal/iam"
	"llmgw/internal/providers"
)

// The existing probes take selectors only in the query. A misdirected
// service-model POST must not silently perform a gateway-wide refresh.
func providerProbeAdmin(w http.ResponseWriter, r *http.Request) bool {
	if !adminAuthed(w, r) {
		return false
	}
	if r.Body == nil {
		return true
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	var fields map[string]any
	err := dec.Decode(&fields)
	if err == io.EOF || (err == nil && len(fields) == 0 && dec.Decode(new(any)) == io.EOF) {
		return true
	}
	writeError(w, 400, "Provider probes do not accept body selectors.")
	return false
}

// Keep service selection separate from the human and shared admin probes.
// Accept each required field once. Never accept a bearer token as a selector.
func serviceSelectionBody(w http.ResponseWriter, r *http.Request) (map[string]string, bool) {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	tok, err := dec.Token()
	if r.URL.RawQuery != "" || err != nil || tok != json.Delim('{') {
		return nil, false
	}
	fields := map[string]string{}
	for dec.More() {
		field, err := dec.Token()
		if err != nil || (field != "project_id" && field != "service_key_id" && field != "service_model") {
			return nil, false
		}
		name := field.(string)
		var value string
		if fields[name] != "" || dec.Decode(&value) != nil || value == "" || strings.TrimSpace(value) != value || strings.ContainsRune(value, 0) {
			return nil, false
		}
		fields[name] = value
	}
	end, err := dec.Token()
	return fields, len(fields) == 3 && err == nil && end == json.Delim('}') && dec.Decode(new(any)) == io.EOF
}

// A policy permitting all models or a bare alias is insufficient to select
// a model on behalf of a service. Require a direct, explicit grant.
func serviceGrant(p *config.Principal, project iam.ProjectPolicy, provider, model string) bool {
	name := provider + "/" + model
	return p != nil && p.PrincipalKind == "service" && !p.RoutesOnly &&
		containsStr(p.AllowedProviders, provider) && containsStr(p.AllowedModels, name) &&
		providerAllowed(p, project, provider) && modelAllowed(p, project, name, model) &&
		!hasEndpointCaseFold(config.Get().Endpoints, name)
}

func serviceModelAllowed(actor adminActor, selection providers.ServiceModel) bool {
	caller := selection.Caller
	key, found, err := iam.APIKeyByID(selection.KeyID)
	if err != nil || !found || key.ProjectID != caller.ProjectID || key.PrincipalID != caller.ID ||
		key.Kind != "service" || key.Status != "active" || key.IsExpired() {
		return false
	}
	owner, found, err := iam.PrincipalByID(caller.ID)
	if err != nil || !found || owner.Kind != "service" || owner.Status != "active" {
		return false
	}
	project, found, err := iam.ProjectByID(caller.ProjectID)
	if err != nil || !found || project.Status != "active" {
		return false
	}
	if _, member, err := iam.MembershipRole(project.ID, owner.ID); err != nil || !member {
		return false
	}
	if actor.Source != "static-admin-key" {
		role, member, err := iam.MembershipRole(project.ID, actor.PrincipalID)
		if err != nil || !member || (role != "owner" && role != "admin") {
			return false
		}
	}
	policy, err := iam.GetProjectPolicy(project.ID)
	if err != nil {
		return false
	}
	p := &config.Principal{PrincipalKind: owner.Kind, AllowedModels: key.Policy.AllowedModels, AllowedProviders: key.Policy.AllowedProviders, RoutesOnly: key.Policy.RoutesOnly}
	return serviceGrant(p, policy, selection.Provider, selection.Model)
}

func handleServiceModel(w http.ResponseWriter, r *http.Request) {
	if !adminAuthed(w, r) {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	fields, valid := serviceSelectionBody(w, r)
	provider, model, ok := strings.Cut(fields["service_model"], "/")
	if !valid || !ok || provider != r.PathValue("id") || model == "" || strings.TrimSpace(model) != model {
		writeError(w, 400, "An exact provider/model, service key ID and project ID are required.")
		return
	}
	key, found, err := iam.APIKeyByID(fields["service_key_id"])
	if err != nil || !found || key.Kind != "service" || key.ProjectID != fields["project_id"] {
		writeError(w, 403, "Service selection is not permitted.")
		return
	}
	selected := providers.ServiceModel{
		Caller: callerOf(&config.Principal{PrincipalID: key.PrincipalID, PrincipalKind: key.Kind, ProjectID: key.ProjectID}),
		KeyID:  key.ID, Provider: provider, Model: model,
	}
	actor := getAdminActor(r)
	generation := config.Generation()
	permitted := func() bool {
		return serviceModelAllowed(actor, selected) && config.Generation() == generation
	}
	if !permitted() {
		writeError(w, 403, "Service selection is not permitted.")
		return
	}
	remove := r.Method == http.MethodDelete
	if err := providers.Current().SyncServiceModel(r.Context(), selected, remove, permitted); err != nil {
		writeError(w, 409, "Could not verify or update the selected service model.")
		return
	}
	auditAdmin(r, "catalog.service_model", "provider", provider, map[string]any{"selected": !remove})
	writeJSON(w, 200, map[string]any{"success": true, "selected": !remove})
}

// Append only identifiers explicitly listed on this key. Never present an
// upstream's untrusted metadata, synthesize a chat alias or export credentials.
func appendServiceModels(data []any, seen, eligible map[string]bool, p *config.Principal, project iam.ProjectPolicy) []any {
	if p == nil || p.PrincipalKind != "service" || p.RoutesOnly || p.KeyID == "" {
		return data
	}
	for _, name := range p.AllowedModels {
		provider, model, ok := strings.Cut(name, "/")
		if !ok || seen[name] || !eligible[provider] || !containsStr(p.AllowedProviders, provider) {
			continue
		}
		selected := providers.ServiceModel{Caller: callerOf(p), KeyID: p.KeyID, Provider: provider, Model: model}
		if providers.Current().ServiceModelCached(context.Background(), selected) && serviceGrant(p, project, provider, model) {
			data = append(data, map[string]any{"id": name, "object": "model", "owned_by": provider})
			seen[name] = true
		}
	}
	return data
}
