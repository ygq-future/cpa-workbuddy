package workbuddy

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	quotaGuardRetryAfter     = "60"
	quotaGuardRefreshTimeout = 15 * time.Second
	quotaGuardFailureQuiet   = 30 * time.Second
	quotaGuardErrorCode      = "credit_below_threshold"
	quotaGuardFallbackName   = "requested model"
)

func catalogModelIsFree(model *CatalogModel) bool {
	if model == nil {
		return false
	}
	if model.Free != nil && *model.Free {
		return true
	}
	return isFreeCatalogModel(*model)
}

func quotaSnapshotFresh(snap *QuotaSnapshot, ttl time.Duration, now time.Time) bool {
	if snap == nil || snap.FetchedAt.IsZero() || ttl <= 0 {
		return false
	}
	age := now.Sub(snap.FetchedAt)
	return age >= 0 && age < ttl
}

// enforceCreditGuard rejects requests for credit-consuming models when the
// selected credential's remaining credits fall below the configured threshold.
// It returns a model-scoped 429 so CPA cools only this credential/model pair and
// can retry another credential, while free models on this credential stay usable.
func (s *Service) enforceCreditGuard(ctx context.Context, req executorRequest, call func(string, []byte) ([]byte, error), prepared preparedChat) error {
	cfg := s.Config()
	if cfg.MinCreditThreshold <= 0 {
		return nil
	}
	if catalogModelIsFree(prepared.catalog) {
		return nil
	}
	key := strings.TrimSpace(req.AuthID)
	if key == "" {
		return nil
	}
	ttl := time.Duration(cfg.QuotaGuardTTLSeconds) * time.Second
	if ttl <= 0 {
		ttl = time.Duration(DefaultQuotaGuardTTLSeconds) * time.Second
	}
	if snap, ok := s.freshGuardQuota(key, ttl, time.Now()); ok {
		return quotaGuardRejection(snap, cfg.MinCreditThreshold, prepared.upstreamModel)
	}

	mu := s.accountLock("quota-guard:" + key)
	mu.Lock()
	defer mu.Unlock()
	now := time.Now()
	if snap, ok := s.freshGuardQuota(key, ttl, now); ok {
		return quotaGuardRejection(snap, cfg.MinCreditThreshold, prepared.upstreamModel)
	}
	if s.guardRefreshSuppressed(key, now) {
		return nil
	}

	refreshCtx, cancel := context.WithTimeout(ctx, quotaGuardRefreshTimeout)
	snap, err := s.fetchGuardQuota(refreshCtx, key, req, call)
	cancel()
	if err != nil {
		if ctx.Err() != nil {
			return failure("request_cancelled", "WorkBuddy request was cancelled or expired", 408)
		}
		s.noteGuardRefreshFailure(key, time.Now())
		emitHostLog(call, req.HostCallbackID, "warn", "WorkBuddy quota guard could not refresh credit balance; allowing request", map[string]any{
			"auth_id": key,
			"model":   prepared.upstreamModel,
			"error":   err.Error(),
		})
		return nil
	}
	s.cacheQuota(key, snap)
	return quotaGuardRejection(&snap, cfg.MinCreditThreshold, prepared.upstreamModel)
}

func (s *Service) freshGuardQuota(key string, ttl time.Duration, now time.Time) (*QuotaSnapshot, bool) {
	cached := s.cachedBilling(key)
	if cached.Quota == nil || !quotaSnapshotFresh(cached.Quota, ttl, now) {
		return nil, false
	}
	return cached.Quota, true
}

func quotaGuardRejection(snap *QuotaSnapshot, threshold float64, model string) error {
	if snap == nil || (snap.Scope == "enterprise" && snap.Total <= 0) || !(snap.Remaining < threshold) {
		return nil
	}
	model = strings.TrimSpace(model)
	if model == "" {
		model = quotaGuardFallbackName
	}
	message := fmt.Sprintf("WorkBuddy remaining credits %s are below the configured minimum %s; credit-consuming model %s is skipped for this account",
		formatGuardCredits(snap.Remaining), formatGuardCredits(threshold), model)
	if reset := strings.TrimSpace(snap.ResetsAt); reset != "" {
		message += "; credits reset at " + reset
	}
	return &Error{
		Code:       quotaGuardErrorCode,
		Message:    message,
		HTTPStatus: http.StatusTooManyRequests,
		RetryAfter: quotaGuardRetryAfter,
	}
}

func formatGuardCredits(value float64) string {
	return strconv.FormatFloat(value, 'f', -1, 64)
}

func (s *Service) guardRefreshSuppressed(key string, now time.Time) bool {
	s.guardMu.Lock()
	defer s.guardMu.Unlock()
	until, ok := s.guardFailures[key]
	return ok && now.Before(until)
}

func (s *Service) noteGuardRefreshFailure(key string, now time.Time) {
	s.guardMu.Lock()
	defer s.guardMu.Unlock()
	if s.guardFailures == nil {
		s.guardFailures = make(map[string]time.Time)
	}
	s.guardFailures[key] = now.Add(quotaGuardFailureQuiet)
}

func (s *Service) fetchGuardQuota(ctx context.Context, key string, req executorRequest, call func(string, []byte) ([]byte, error)) (QuotaSnapshot, error) {
	if entries, err := hostAuthList(call); err == nil {
		for _, entry := range entries {
			if strings.TrimSpace(entry.ID) != key && strings.TrimSpace(entry.AuthIndex) != key {
				continue
			}
			if authIndex := strings.TrimSpace(entry.AuthIndex); authIndex != "" {
				return s.FetchAccountQuota(ctx, req.HostCallbackID, call, authIndex, nil)
			}
		}
	}
	return s.FetchAccountQuota(ctx, req.HostCallbackID, call, key, req.StorageJSON)
}
