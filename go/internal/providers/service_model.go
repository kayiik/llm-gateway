package providers

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"

	core "github.com/kayiik/llmgw-core"
	"github.com/kayiik/llmgw-core/catalog"
)

// ServiceModel is an operator's selection, never a credential. Keep the
// principal prefix and project suffix so existing invalidation reaches this
// entry without treating one key's evidence as a whole provider catalog.
type ServiceModel struct {
	Caller                 core.Caller
	KeyID, Provider, Model string
}

const selectionMarker = "#selection:"

func (rt *Runtime) selectionKey(s ServiceModel) (core.CatalogKey, bool) {
	id, kind := callerPrincipal(s.Caller)
	settings, _ := rt.settings.Snapshot()
	cfg := settings.Providers[s.Provider]
	if kind != "service" || id == "" || s.Caller.ProjectID == "" || s.KeyID == "" || s.Model == "" ||
		cfg == nil || cfg.Disabled || cfg.Type != "openai_compatible" || cfg.Extension != "" || cfg.RegistryID != "" || cfg.BaseURL == "" {
		return core.CatalogKey{}, false
	}
	// Anonymous automation has its own verified publication gate. An operator
	// selection can never substitute for it, even after enrollment changes.
	if managed, err := AutomationManagedAnonymousProvider(s.Provider); err != nil || managed {
		return core.CatalogKey{}, false
	}
	// A replacement instance at a different address must earn its own entry.
	hash := sha256.Sum256([]byte(s.KeyID + "\x00" + cfg.BaseURL + "\x00" + s.Model))
	return core.CatalogKey{Instance: s.Provider, CredentialKey: id + selectionMarker + fmt.Sprintf("%x", hash) + "#" + s.Caller.ProjectID}, true
}

// ServiceModelCached reads a single already-authorized model. This is only
// discovery evidence, never an input to inference, aliases or exports.
func (rt *Runtime) ServiceModelCached(ctx context.Context, s ServiceModel) bool {
	key, ok := rt.selectionKey(s)
	if !ok {
		return false
	}
	selected := rt.catalogService.Cached(ctx, key).Record.Evidence
	if len(selected.Models) != 1 || selected.Models[0].ID != s.Model {
		return false
	}
	// An authoritative later catalog, including a successful empty one,
	// supersedes the selection. Never resurrect a removed model.
	ordinary, _ := rt.cachedCatalogForPrincipal(s.Provider, s.Caller)
	return selected.ObservedAt.After(ordinary.Evidence.ObservedAt)
}

// SyncServiceModel reuses normal credential resolution, timeout and catalog
// invalidation fences. Filter before storing; upstream metadata and unrelated
// models must not enter this key's selection. A failed read keeps the old entry.
func (rt *Runtime) SyncServiceModel(ctx context.Context, s ServiceModel, remove bool, permitted func() bool) error {
	key, ok := rt.selectionKey(s)
	if !ok || !permitted() {
		return errors.New("invalid service selection")
	}
	if remove {
		return rt.catalogService.Invalidate(ctx, key, catalog.Hard)
	}
	if catalogRead(s.Provider, s.Caller).Err != nil {
		return errors.New("catalog unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, catalogDiscoveryTimeout)
	defer cancel()
	_, err := rt.catalogService.Refresh(ctx, catalog.Request{Key: key, Discover: func(ctx context.Context) ([]core.ModelInfo, error) {
		rows, _, err := rt.listProviderModels(ctx, s.Provider, s.Caller)
		if err != nil {
			return nil, err
		}
		matches := 0
		for _, row := range rows {
			if row.ID == s.Model {
				matches++
			}
		}
		current, eligible := rt.selectionKey(s)
		if matches != 1 || !eligible || current != key || !permitted() {
			return nil, errors.New("model absent, ambiguous or no longer permitted")
		}
		return []core.ModelInfo{{ID: s.Model}}, nil
	}})
	return err
}

func serviceSelection(key core.CatalogKey) bool {
	return strings.Contains(key.CredentialKey, selectionMarker)
}
