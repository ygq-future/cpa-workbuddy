package workbuddy

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"
)

const (
	// freeQuotaAccountRefresh throttles reloading the enabled account snapshots
	// used by the paid-fallback decision. Cooldown expiry itself is checked
	// against the in-memory deadline on every request, so a recovered account
	// switches back to its free variant immediately.
	freeQuotaAccountRefresh = 30 * time.Second

	freeQuotaUpstreamCode = "6004"
)

// resolveSmartUpstreamModel maps an aggregated model request onto the upstream
// catalog model for one account.
//
// While the account's free variant has an open usage window the free variant is
// used. Once that window is exhausted (6004 with resetAt) the request may fall
// back to the same account's paid variant only when every enabled account on the
// site has exhausted its free variant. Otherwise a model-scoped 429 is returned
// so CPA cools this account/model and retries a peer that still has free quota.
// An explicit suffixed variant request (for example -sg) keeps exact routing.
func (s *Service) resolveSmartUpstreamModel(stored credential, authID string, chosen site, requestedModel string, call func(string, []byte) ([]byte, error)) (string, error) {
	set, ok := accountCatalogVariants(stored, authID, requestedModel)
	if !ok {
		return requestedModel, nil
	}
	if requestedModel != set.canonical {
		return resolveUpstreamCatalogModel(stored, authID, requestedModel), nil
	}
	if set.free == nil {
		if set.paid != nil {
			return set.paid.ID, nil
		}
		return requestedModel, nil
	}
	now := time.Now()
	resetAt, exhausted := s.freeQuotaResetAt(authID, set.canonical, now)
	if !exhausted {
		return set.free.ID, nil
	}
	if set.paid != nil && s.allFreeQuotaExhausted(chosen.id, set.canonical, authID, stored, call, now) {
		return set.paid.ID, nil
	}
	return "", freeQuotaExhaustedError(set.canonical, resetAt, now)
}

// freeQuotaExhaustedError reports a model-scoped free-quota cooldown so CPA
// cools only this credential/model pair and rotates to a peer with free quota.
func freeQuotaExhaustedError(canonicalModel string, resetAt, now time.Time) *Error {
	retryAfter := retryAfterUntil(resetAt, now)
	if retryAfter == "" {
		retryAfter = "60"
	}
	message := "WorkBuddy free quota for model " + canonicalModel + " is exhausted on this account"
	if !resetAt.IsZero() {
		message += "; usage resets at " + resetAt.UTC().Format(time.RFC3339)
	}
	return &Error{
		Code:         "transient_rate_limit",
		Message:      message + " (upstream code " + freeQuotaUpstreamCode + ")",
		HTTPStatus:   http.StatusTooManyRequests,
		UpstreamCode: freeQuotaUpstreamCode,
		RetryAfter:   retryAfter,
		modelResetAt: resetAt,
	}
}

// recordFreeQuotaCooldown remembers an account's free-variant 6004 refusal with
// a trustworthy reset deadline within chatQuotaResetLimit.
func (s *Service) recordFreeQuotaCooldown(authID, canonicalModel string, err *Error) bool {
	if s == nil || err == nil || err.CredentialScoped ||
		err.HTTPStatus != http.StatusTooManyRequests ||
		err.Code != "transient_rate_limit" ||
		strings.TrimSpace(err.UpstreamCode) != freeQuotaUpstreamCode ||
		strings.TrimSpace(authID) == "" || strings.TrimSpace(canonicalModel) == "" {
		return false
	}
	now := time.Now()
	resetAt := err.modelResetAt
	if resetAt.IsZero() || !resetAt.After(now) || resetAt.Sub(now) > chatQuotaResetLimit {
		return false
	}
	key := modelCooldownKey{owner: strings.TrimSpace(authID), model: strings.TrimSpace(canonicalModel)}
	s.freeQuotaMu.Lock()
	if s.freeQuotas == nil {
		s.freeQuotas = make(map[modelCooldownKey]time.Time)
	}
	s.freeQuotas[key] = resetAt.UTC()
	for existing, deadline := range s.freeQuotas {
		if !deadline.After(now) {
			delete(s.freeQuotas, existing)
		}
	}
	s.freeQuotaMu.Unlock()
	return true
}

// freeQuotaResetAt reports whether the account's free variant for the canonical
// model is still inside an exhausted usage window, and until when.
func (s *Service) freeQuotaResetAt(authID, canonicalModel string, now time.Time) (time.Time, bool) {
	key := modelCooldownKey{owner: strings.TrimSpace(authID), model: strings.TrimSpace(canonicalModel)}
	s.freeQuotaMu.Lock()
	defer s.freeQuotaMu.Unlock()
	resetAt, ok := s.freeQuotas[key]
	if !ok {
		return time.Time{}, false
	}
	if !resetAt.After(now) {
		delete(s.freeQuotas, key)
		return time.Time{}, false
	}
	return resetAt, true
}

// allFreeQuotaExhausted reports whether every enabled account on the site that
// offers a free variant of canonicalModel has an unexpired free-quota cooldown.
// Unknown account state (host callbacks unavailable) never authorizes paid use.
func (s *Service) allFreeQuotaExhausted(siteID, canonicalModel, selfAuthID string, selfStored credential, call func(string, []byte) ([]byte, error), now time.Time) bool {
	if !s.refreshFreeQuotaAccounts(call, now) {
		return false
	}
	s.freeGuardMu.Lock()
	accounts := make(map[string]freeGuardAccount, len(s.freeGuardAccounts)+1)
	for authID, acct := range s.freeGuardAccounts {
		accounts[authID] = acct
	}
	s.freeGuardMu.Unlock()
	if _, exists := accounts[selfAuthID]; !exists {
		if acct, ok := newFreeGuardAccount(selfAuthID, siteID, selfStored); ok {
			accounts[selfAuthID] = acct
		}
	}
	freeAccounts := 0
	for authID, acct := range accounts {
		if acct.siteID != siteID {
			continue
		}
		if !credentialHasFreeVariant(acct.stored, authID, siteID, canonicalModel) {
			continue
		}
		freeAccounts++
		if _, exhausted := s.freeQuotaResetAt(authID, canonicalModel, now); !exhausted {
			return false
		}
	}
	return freeAccounts > 0
}

func credentialHasFreeVariant(stored credential, authID, siteID, canonicalModel string) bool {
	if stored.ModelDiscoveryFailure != "" || !validModelSnapshot(stored.ModelSnapshot, authID, siteID) {
		return false
	}
	for i := range stored.ModelSnapshot.Models {
		m := &stored.ModelSnapshot.Models[i]
		if canonicalModelID(m.ID) == canonicalModel && catalogModelIsFree(m) {
			return true
		}
	}
	return false
}

// refreshFreeQuotaAccounts reloads the enabled WorkBuddy account snapshots from
// the CPA host at most once per freeQuotaAccountRefresh. It returns whether a
// complete account set is available in memory.
func (s *Service) refreshFreeQuotaAccounts(call func(string, []byte) ([]byte, error), now time.Time) bool {
	s.freeGuardMu.Lock()
	fresh := s.freeGuardHydrated && !s.freeGuardHydratedAt.IsZero() && now.Sub(s.freeGuardHydratedAt) < freeQuotaAccountRefresh
	s.freeGuardMu.Unlock()
	if fresh {
		return true
	}
	if call == nil {
		return s.freeGuardHydrated
	}
	s.freeGuardHydrateMu.Lock()
	defer s.freeGuardHydrateMu.Unlock()
	s.freeGuardMu.Lock()
	fresh = s.freeGuardHydrated && !s.freeGuardHydratedAt.IsZero() && now.Sub(s.freeGuardHydratedAt) < freeQuotaAccountRefresh
	s.freeGuardMu.Unlock()
	if fresh {
		return true
	}
	entries, err := hostAuthList(call)
	if err != nil {
		return s.freeGuardHydrated
	}
	loaded := make(map[string]freeGuardAccount, len(entries))
	enabled := make(map[string]struct{}, len(entries))
	complete := true
	for _, entry := range entries {
		if entry.Disabled {
			continue
		}
		rec, rErr := hostAuthGet(call, entry.AuthIndex)
		if rErr != nil {
			complete = false
			continue
		}
		enabled[rec.Auth.ID] = struct{}{}
		if acct, ok := newFreeGuardAccount(rec.Auth.ID, rec.Site.id, rec.Stored); ok {
			loaded[rec.Auth.ID] = acct
		}
	}
	s.freeGuardMu.Lock()
	defer s.freeGuardMu.Unlock()
	if s.freeGuardAccounts == nil {
		s.freeGuardAccounts = make(map[string]freeGuardAccount)
	}
	for id := range s.freeGuardAccounts {
		if _, ok := enabled[id]; !ok {
			delete(s.freeGuardAccounts, id)
		}
	}
	for id, acct := range loaded {
		if existing, ok := s.freeGuardAccounts[id]; ok &&
			existing.stored.ModelSnapshot != nil && acct.stored.ModelSnapshot != nil &&
			existing.stored.ModelSnapshot.CapturedAt.After(acct.stored.ModelSnapshot.CapturedAt) {
			continue
		}
		s.freeGuardAccounts[id] = acct
	}
	if complete {
		s.freeGuardHydrated = true
		s.freeGuardHydratedAt = now
	}
	return s.freeGuardHydrated
}

// switchToPaidWhenFreeExhausted retries the in-flight request with the same
// account's paid variant when its free variant just exhausted the last open
// free quota window across all accounts. It returns false when no switch is
// warranted or possible.
func (s *Service) switchToPaidWhenFreeExhausted(req executorRequest, prepared *preparedChat, call func(string, []byte) ([]byte, error)) (bool, error) {
	if prepared == nil || prepared.catalog == nil || !catalogModelIsFree(prepared.catalog) {
		return false, nil
	}
	if prepared.requestedModel != canonicalModelID(prepared.requestedModel) {
		return false, nil
	}
	canonical := canonicalModelID(prepared.upstreamModel)
	now := time.Now()
	if _, exhausted := s.freeQuotaResetAt(req.AuthID, canonical, now); !exhausted {
		return false, nil
	}
	if !s.allFreeQuotaExhausted(prepared.chosen.id, canonical, req.AuthID, prepared.stored, call, now) {
		return false, nil
	}
	set, ok := accountCatalogVariants(prepared.stored, req.AuthID, prepared.requestedModel)
	if !ok || set.paid == nil {
		return false, nil
	}
	if err := prepared.switchUpstreamModel(set.paid); err != nil {
		return false, err
	}
	return true, nil
}

// switchUpstreamModel rewrites the prepared request to another variant of the
// same model on the same account (free -> paid fallback).
func (prepared *preparedChat) switchUpstreamModel(next *CatalogModel) error {
	if prepared == nil || next == nil || next.ID == "" || prepared.body == nil {
		return failure("internal_error", "cannot rewrite the request for the paid model variant", 500)
	}
	encoded, err := json.Marshal(next.ID)
	if err != nil {
		return failure("internal_error", "cannot encode the paid model variant", 500)
	}
	prepared.body["model"] = encoded
	prepared.upstreamModel = next.ID
	prepared.catalog = next
	return prepared.encodeBody()
}

// noteChatFailure records a chat refusal for the panel cooldown view and, when
// the refused upstream model was the account's free variant, marks that
// account's free usage window as exhausted.
func (s *Service) noteChatFailure(authID, requestedModel string, prepared *preparedChat, err *Error) *Error {
	s.noteModelCooldown(authID, requestedModel, err)
	if prepared != nil && prepared.catalog != nil && catalogModelIsFree(prepared.catalog) {
		s.recordFreeQuotaCooldown(authID, canonicalModelID(prepared.upstreamModel), err)
	}
	return err
}
