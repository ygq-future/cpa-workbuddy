package workbuddy

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
)

const freeModelGuardErrorCode = "paid_model_blocked"

// enforceFreeModelGuard blocks a request when the selected account previously
// observed the requested model as free and the current catalog no longer marks
// it free. This prevents a silent fallback to a paid variant when the free
// promotion disappears. Free variants remain routed normally while available.
func (s *Service) enforceFreeModelGuard(stored credential, authID, requestedModel, upstreamModel string, catalog *CatalogModel) error {
	cfg := s.Config()
	if !cfg.BlockPaidAfterFree {
		return nil
	}
	if stored.ModelDiscoveryFailure != "" || !validModelSnapshot(stored.ModelSnapshot, authID, stored.Site) {
		return nil
	}
	if catalogModelIsFree(catalog) {
		return nil
	}
	if !modelFreeHistoryMatches(stored.ModelSnapshot.FreeHistory, cfg.SmartModelAggregation, requestedModel) ||
		modelFreeHistoryAllowed(stored.ModelSnapshot.FreeHistory, requestedModel) {
		return nil
	}
	model := strings.TrimSpace(upstreamModel)
	if model == "" {
		model = strings.TrimSpace(requestedModel)
	}
	return &Error{
		Code:       freeModelGuardErrorCode,
		Message:    fmt.Sprintf("WorkBuddy model %s was previously free but is no longer free; request blocked to avoid paid credit usage", model),
		HTTPStatus: http.StatusTooManyRequests,
		RetryAfter: "60",
	}
}

// BlockedModel identifies a model currently blocked by the paid-after-free
// guard. Model is the key the panel sends back to clear the marker; RawIDs are
// the raw catalog IDs displayed in the account models modal.
type BlockedModel struct {
	Model  string   `json:"model"`
	RawIDs []string `json:"raw_ids,omitempty"`
}

func mergeBlockedModels(lists [][]BlockedModel) []BlockedModel {
	byModel := make(map[string][]string)
	for _, list := range lists {
		for _, item := range list {
			if item.Model == "" {
				continue
			}
			byModel[item.Model] = append(byModel[item.Model], item.RawIDs...)
		}
	}
	if len(byModel) == 0 {
		return nil
	}
	out := make([]BlockedModel, 0, len(byModel))
	for model, rawIDs := range byModel {
		out = append(out, BlockedModel{Model: model, RawIDs: uniqueModelIDs(rawIDs)})
	}
	slices.SortFunc(out, func(a, b BlockedModel) int { return strings.Compare(a.Model, b.Model) })
	return out
}

func freeBlockedModels(stored credential, authID, siteID string, exposed []CatalogModel, cfg PluginConfig) []BlockedModel {
	if !cfg.BlockPaidAfterFree || stored.ModelDiscoveryFailure != "" ||
		!validModelSnapshot(stored.ModelSnapshot, authID, siteID) {
		return nil
	}
	history := stored.ModelSnapshot.FreeHistory
	if history == nil {
		return nil
	}
	freeExact := make(map[string]bool)
	freeCanonical := make(map[string]bool)
	for _, model := range stored.ModelSnapshot.Models {
		canonical := canonicalModelID(model.ID)
		if catalogModelIsFree(&model) {
			freeExact[model.ID] = true
			freeCanonical[canonical] = true
		}
	}
	exposedByCanonical := make(map[string][]string)
	exposedExact := make(map[string]bool)
	for _, model := range exposed {
		canonical := canonicalModelID(model.ID)
		exposedByCanonical[canonical] = append(exposedByCanonical[canonical], model.ID)
		exposedExact[model.ID] = true
	}
	var out []BlockedModel
	add := func(model string, rawIDs []string) {
		for _, existing := range out {
			if existing.Model == model {
				return
			}
		}
		out = append(out, BlockedModel{Model: model, RawIDs: uniqueModelIDs(rawIDs)})
	}
	if cfg.SmartModelAggregation {
		blockedCanonical := make(map[string]bool)
		for _, canonical := range history.Canonical {
			rawIDs := exposedByCanonical[canonical]
			if len(rawIDs) == 0 || freeCanonical[canonical] || modelFreeHistoryAllowed(history, canonical) {
				continue
			}
			add(canonical, rawIDs)
			blockedCanonical[canonical] = true
		}
		for _, exact := range history.Exact {
			canonical := canonicalModelID(exact)
			if !exposedExact[exact] || freeExact[exact] || blockedCanonical[canonical] || modelFreeHistoryAllowed(history, exact) {
				continue
			}
			add(exact, []string{exact})
		}
	} else {
		for _, exact := range history.Exact {
			if !exposedExact[exact] || freeExact[exact] || modelFreeHistoryAllowed(history, exact) {
				continue
			}
			add(exact, []string{exact})
		}
	}
	slices.SortFunc(out, func(a, b BlockedModel) int { return strings.Compare(a.Model, b.Model) })
	return out
}
