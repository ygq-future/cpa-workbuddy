package workbuddy

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
)

const freeModelGuardErrorCode = "paid_model_blocked"

type freeGuardAccount struct {
	authID string
	siteID string
	stored credential
}

func cloneModelFreeHistory(history *modelFreeHistory) *modelFreeHistory {
	if history == nil {
		return nil
	}
	return &modelFreeHistory{
		Canonical:        slices.Clone(history.Canonical),
		Exact:            slices.Clone(history.Exact),
		AllowedCanonical: slices.Clone(history.AllowedCanonical),
		AllowedExact:     slices.Clone(history.AllowedExact),
	}
}

func cloneModelSnapshotForGuard(snap *modelSnapshot) *modelSnapshot {
	if snap == nil {
		return nil
	}
	return &modelSnapshot{
		AuthID:      snap.AuthID,
		Site:        snap.Site,
		CapturedAt:  snap.CapturedAt,
		Models:      slices.Clone(snap.Models),
		FreeHistory: cloneModelFreeHistory(snap.FreeHistory),
	}
}

func newFreeGuardAccount(authID, siteID string, stored credential) (freeGuardAccount, bool) {
	authID = strings.TrimSpace(authID)
	if authID == "" || stored.ModelDiscoveryFailure != "" || !validModelSnapshot(stored.ModelSnapshot, authID, siteID) {
		return freeGuardAccount{}, false
	}
	return freeGuardAccount{
		authID: authID,
		siteID: siteID,
		stored: credential{
			Site:          siteID,
			ModelSnapshot: cloneModelSnapshotForGuard(stored.ModelSnapshot),
		},
	}, true
}

func (s *Service) recordFreeGuardAccount(authID, siteID string, stored credential) {
	authID = strings.TrimSpace(authID)
	if authID == "" {
		return
	}
	acct, ok := newFreeGuardAccount(authID, siteID, stored)
	s.freeGuardMu.Lock()
	defer s.freeGuardMu.Unlock()
	if !ok {
		delete(s.freeGuardAccounts, authID)
		return
	}
	if s.freeGuardAccounts == nil {
		s.freeGuardAccounts = make(map[string]freeGuardAccount)
	}
	s.freeGuardAccounts[authID] = acct
}

func (s *Service) replaceFreeGuardAccounts(accounts map[string]freeGuardAccount) {
	s.freeGuardMu.Lock()
	s.freeGuardAccounts = accounts
	s.freeGuardHydrated = true
	s.freeGuardHydratedAt = time.Now()
	s.freeGuardMu.Unlock()
}

func (s *Service) ensureFreeGuardHydrated(call func(string, []byte) ([]byte, error)) {
	s.freeGuardMu.Lock()
	hydrated := s.freeGuardHydrated
	s.freeGuardMu.Unlock()
	if hydrated || call == nil {
		return
	}
	s.freeGuardHydrateMu.Lock()
	defer s.freeGuardHydrateMu.Unlock()
	s.freeGuardMu.Lock()
	hydrated = s.freeGuardHydrated
	s.freeGuardMu.Unlock()
	if hydrated {
		return
	}
	entries, err := hostAuthList(call)
	if err != nil {
		return
	}
	loaded := make(map[string]freeGuardAccount, len(entries))
	for _, entry := range entries {
		if entry.Disabled {
			continue
		}
		rec, rErr := hostAuthGet(call, entry.AuthIndex)
		if rErr != nil {
			continue
		}
		if acct, ok := newFreeGuardAccount(rec.Auth.ID, rec.Site.id, rec.Stored); ok {
			loaded[rec.Auth.ID] = acct
		}
	}
	s.freeGuardMu.Lock()
	if s.freeGuardAccounts == nil {
		s.freeGuardAccounts = make(map[string]freeGuardAccount, len(loaded))
	}
	for authID, acct := range loaded {
		if _, exists := s.freeGuardAccounts[authID]; !exists {
			s.freeGuardAccounts[authID] = acct
		}
	}
	s.freeGuardHydrated = true
	s.freeGuardHydratedAt = time.Now()
	s.freeGuardMu.Unlock()
}

func freeGuardCrossSite(chosen site, rawModel string, cfg PluginConfig) bool {
	return !strings.HasPrefix(rawModel, chosen.modelPrefix) && !cfg.CNModelPrefix && !cfg.IntlModelPrefix
}

func accountBlocksRequestedModel(stored credential, authID, requestedModel string, cfg PluginConfig) bool {
	if stored.ModelDiscoveryFailure != "" || !validModelSnapshot(stored.ModelSnapshot, authID, stored.Site) {
		return false
	}
	history := stored.ModelSnapshot.FreeHistory
	if !modelFreeHistoryMatches(history, cfg.SmartModelAggregation, requestedModel) ||
		modelFreeHistoryAllowed(history, requestedModel) {
		return false
	}
	// The free marker is still present when the account keeps offering a free
	// variant; routing to the paid variant is then only a free-quota-exhaustion
	// fallback, not a silent downgrade. For an explicit suffixed variant the
	// exact model must remain free.
	if requestedModel == canonicalModelID(requestedModel) {
		if set, ok := accountCatalogVariants(stored, authID, requestedModel); ok && set.free != nil {
			return false
		}
	} else if exact := accountChatModel(stored, authID, requestedModel); exact != nil && catalogModelIsFree(exact) {
		return false
	}
	upstream := requestedModel
	if cfg.SmartModelAggregation {
		upstream = resolveUpstreamCatalogModel(stored, authID, requestedModel)
	}
	model := accountChatModel(stored, authID, upstream)
	if model == nil || catalogModelIsFree(model) {
		return false
	}
	return true
}

func (s *Service) peerBlocksRequestedModel(authID string, chosen site, rawModel, requestedModel string, cfg PluginConfig, call func(string, []byte) ([]byte, error)) bool {
	s.ensureFreeGuardHydrated(call)
	crossSite := freeGuardCrossSite(chosen, rawModel, cfg)
	s.freeGuardMu.Lock()
	defer s.freeGuardMu.Unlock()
	for peerID, peer := range s.freeGuardAccounts {
		if peerID == authID || (!crossSite && peer.siteID != chosen.id) {
			continue
		}
		if accountBlocksRequestedModel(peer.stored, peerID, requestedModel, cfg) {
			return true
		}
	}
	return false
}

// enforceFreeModelGuard blocks a paid request when the selected account or any
// enabled peer sharing the same exposed model pool previously observed the
// requested model as free and no longer marks it free. This prevents both
// single-account silent fallback and CPA 429 failover onto paid peers when a
// free promotion disappears. Free variants remain routed normally while available.
func (s *Service) enforceFreeModelGuard(stored credential, authID string, chosen site, rawModel, requestedModel, upstreamModel string, catalog *CatalogModel, call func(string, []byte) ([]byte, error)) error {
	cfg := s.Config()
	if !cfg.BlockPaidAfterFree {
		return nil
	}
	s.recordFreeGuardAccount(authID, chosen.id, stored)
	if catalogModelIsFree(catalog) {
		return nil
	}
	blocked := accountBlocksRequestedModel(stored, authID, requestedModel, cfg) ||
		s.peerBlocksRequestedModel(authID, chosen, rawModel, requestedModel, cfg, call)
	if !blocked {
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
