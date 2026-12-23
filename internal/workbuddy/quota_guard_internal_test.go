package workbuddy

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestQuotaSnapshotFreshBoundaries(t *testing.T) {
	now := time.Now()
	ttl := 5 * time.Minute
	cases := []struct {
		name  string
		snap  *QuotaSnapshot
		ttl   time.Duration
		fresh bool
	}{
		{"fresh", &QuotaSnapshot{FetchedAt: now.Add(-time.Minute)}, ttl, true},
		{"expired", &QuotaSnapshot{FetchedAt: now.Add(-ttl)}, ttl, false},
		{"future", &QuotaSnapshot{FetchedAt: now.Add(time.Minute)}, ttl, false},
		{"zero-time", &QuotaSnapshot{}, ttl, false},
		{"disabled-ttl", &QuotaSnapshot{FetchedAt: now}, 0, false},
		{"nil", nil, ttl, false},
	}
	for _, tc := range cases {
		if got := quotaSnapshotFresh(tc.snap, tc.ttl, now); got != tc.fresh {
			t.Fatalf("%s: fresh=%v, want %v", tc.name, got, tc.fresh)
		}
	}
}

func TestQuotaGuardRefreshesExpiredSnapshotAndRejectsFreshLowSnapshot(t *testing.T) {
	s := New()
	defer s.Close()
	if err := s.UpdateConfig(PluginConfig{
		CNModelPrefix: true, IntlModelPrefix: true, SmartModelAggregation: true, ExcludeAutoModels: true,
		AutoCheckinEnabled: true, AutoCheckinTime: "09:00",
		MinCreditThreshold: 5, QuotaGuardTTLSeconds: 300,
	}); err != nil {
		t.Fatal(err)
	}
	prepared := preparedChat{upstreamModel: "paid-model", catalog: &CatalogModel{ID: "paid-model"}}
	req := executorRequest{AuthID: "workbuddy-low", HostCallbackID: "guard-internal"}

	// Fresh low snapshot rejects without touching host callbacks.
	s.cacheQuota(req.AuthID, QuotaSnapshot{Remaining: 2, FetchedAt: time.Now()})
	called := 0
	call := func(method string, raw []byte) ([]byte, error) {
		called++
		return nil, errors.New("unexpected host callback")
	}
	err := s.enforceCreditGuard(context.Background(), req, call, prepared)
	detail, ok := errors.AsType[*Error](err)
	if !ok || detail.Code != quotaGuardErrorCode || detail.HTTPStatus != 429 || detail.RetryAfter != quotaGuardRetryAfter || called != 0 {
		t.Fatalf("fresh snapshot error=%+v called=%d", detail, called)
	}

	// Expired snapshot triggers a refresh; an unavailable host fails open.
	s.cacheQuota(req.AuthID, QuotaSnapshot{Remaining: 2, FetchedAt: time.Now().Add(-time.Hour)})
	if err := s.enforceCreditGuard(context.Background(), req, call, prepared); err != nil {
		t.Fatalf("expired snapshot fail-open expected, got %v", err)
	}
	if called == 0 {
		t.Fatal("expired snapshot did not attempt a quota refresh")
	}
	if !s.guardRefreshSuppressed(req.AuthID, time.Now()) {
		t.Fatal("failed refresh must enter the quiet window")
	}
}

func TestQuotaGuardCancelledContextDoesNotSuppressRefresh(t *testing.T) {
	s := New()
	defer s.Close()
	if err := s.UpdateConfig(PluginConfig{
		CNModelPrefix: true, IntlModelPrefix: true, SmartModelAggregation: true, ExcludeAutoModels: true,
		AutoCheckinEnabled: true, AutoCheckinTime: "09:00",
		MinCreditThreshold: 5, QuotaGuardTTLSeconds: 300,
	}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	prepared := preparedChat{upstreamModel: "paid-model", catalog: &CatalogModel{ID: "paid-model"}}
	req := executorRequest{AuthID: "workbuddy-cancel", HostCallbackID: "guard-cancel"}
	call := func(method string, raw []byte) ([]byte, error) {
		return nil, context.Canceled
	}
	err := s.enforceCreditGuard(ctx, req, call, prepared)
	detail, ok := errors.AsType[*Error](err)
	if !ok || detail.Code != "request_cancelled" || detail.HTTPStatus != 408 {
		t.Fatalf("cancelled context error=%+v, want request_cancelled 408", err)
	}
	if s.guardRefreshSuppressed(req.AuthID, time.Now()) {
		t.Fatal("cancelled caller context must not enter the failure quiet window")
	}
}

func TestQuotaGuardEnterpriseUnlimitedAllowed(t *testing.T) {
	unlimited := &QuotaSnapshot{Scope: "enterprise", Total: 0, Remaining: 0}
	if err := quotaGuardRejection(unlimited, 5, "paid-model"); err != nil {
		t.Fatalf("unlimited enterprise account must not be blocked: %v", err)
	}
	cappedLow := &QuotaSnapshot{Scope: "enterprise", Total: 100, Remaining: 2}
	if detail, ok := errors.AsType[*Error](quotaGuardRejection(cappedLow, 5, "paid-model")); !ok || detail.Code != quotaGuardErrorCode {
		t.Fatalf("capped low enterprise account error=%v", detail)
	}
	personalEmpty := &QuotaSnapshot{Scope: "personal", Total: 0, Remaining: 0}
	if detail, ok := errors.AsType[*Error](quotaGuardRejection(personalEmpty, 5, "paid-model")); !ok || detail.Code != quotaGuardErrorCode {
		t.Fatalf("empty personal account error=%v", detail)
	}
}
